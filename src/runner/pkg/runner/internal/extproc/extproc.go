// Package extproc runs one runner-extension process and supervises it. It
// mirrors the spawn/try_wait fast-fail pattern of the coordinator's
// plugin_client.rs, but additionally implements the SIGTERM -> grace ->
// SIGKILL shutdown that the Rust side leaves as a TODO.
//
// Wiring: the child inherits fd 3 (requests, runner -> extension) and fd 4
// (responses, extension -> runner). Its stdin is /dev/null and its
// stdout/stderr are the runner's stderr, so stdout is NOT the protocol.
package extproc

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/runner/pkg/runner/internal/hook"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/wire"
)

// shutdownGrace is how long Shutdown waits after SIGTERM before SIGKILL.
const shutdownGrace = 5 * time.Second

// exitDrainWait is how long call() waits, after seeing the child exit, for a
// response that was already written to the pipe before the process died.
// Bytes written to fd 4 before the child exits stay readable from the kernel
// pipe buffer even after the writer closes, so the read goroutine normally
// completes in microseconds; this only bounds pathological scheduler
// starvation. Do not remove the drain select thinking the exit "wins" — a
// valid final response would be dropped.
const exitDrainWait = 500 * time.Millisecond

// Extension is one running runner-extension process.
type Extension struct {
	Name     string
	Consumes []string // Bazel-declared; authoritative for dispatch
	PerTest  bool

	log hook.Logger
	cmd *exec.Cmd

	reqW  *os.File      // runner -> child fd 3
	respR *os.File      // child fd 4 -> runner
	resp  *bufio.Reader // wraps respR

	mu     sync.Mutex // serializes calls; guards reqID and broken
	reqID  uint64
	broken error // set when the stream may be desynchronized

	exited  chan struct{} // closed after cmd.Wait returns (the "died" broadcast)
	waitErr error         // valid once exited is closed
	pgid    int           // process group id (== child pid), set at spawn

	shutdownOnce sync.Once
}

// Spawn starts the extension binary with the fd-3/fd-4 pipes wired up.
func Spawn(ctx context.Context, binPath string, args []string, name string, consumes []string, perTest bool, log hook.Logger) (*Extension, error) {
	reqR, reqW, err := os.Pipe()
	if err != nil {
		return nil, fmt.Errorf("extension %q: pipe: %w", name, err)
	}
	respR, respW, err := os.Pipe()
	if err != nil {
		reqR.Close()
		reqW.Close()
		return nil, fmt.Errorf("extension %q: pipe: %w", name, err)
	}

	// Deliberately not CommandContext: cancellation must go through
	// Shutdown so the process group gets SIGTERM and a grace period.
	cmd := exec.Command(binPath, args...)
	cmd.ExtraFiles = []*os.File{reqR /* child fd 3 */, respW /* child fd 4 */}
	cmd.Stdin = nil
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	startErr := cmd.Start()
	// The child has its own copies now (or Start failed); drop ours so EOF
	// propagates in both directions when either side exits.
	reqR.Close()
	respW.Close()
	if startErr != nil {
		reqW.Close()
		respR.Close()
		return nil, fmt.Errorf("extension %q: starting %s: %w", name, binPath, startErr)
	}

	e := &Extension{
		Name:     name,
		Consumes: slices.Clone(consumes),
		PerTest:  perTest,
		log:      log,
		cmd:      cmd,
		reqW:     reqW,
		respR:    respR,
		resp:     bufio.NewReader(respR),
		exited:   make(chan struct{}),
	}
	// Setpgid: pgid == pid. Captured once; never re-read from cmd.Process
	// after the reap.
	pgid := cmd.Process.Pid
	e.pgid = pgid
	go func() {
		e.waitErr = cmd.Wait()
		// Sweep survivors of the extension's process group (e.g. a
		// `kubectl port-forward` left behind by a crashed extension) before
		// announcing the exit. While any member of the group is alive the pgid
		// cannot be reused as another group's id, so this signals exactly those
		// survivors; if the group is already empty it is an ESRCH no-op. The
		// only unsafe case is the group being entirely empty AND the pid having
		// been recycled as a new group leader within the few instructions
		// between Wait returning and this call.
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		close(e.exited)
	}()
	return e, nil
}

// Died is closed when the child process has exited.
func (e *Extension) Died() <-chan struct{} { return e.exited }

func (e *Extension) exitedError() error {
	if e.waitErr != nil {
		return fmt.Errorf("extension %q exited before responding: %w", e.Name, e.waitErr)
	}
	return fmt.Errorf("extension %q exited before responding", e.Name)
}

type readResult struct {
	resp *systemtestpb.RunnerExtResponse
	err  error
}

// call performs one serial request/response exchange. body is set on req by
// the caller; call assigns the request id.
func (e *Extension) call(ctx context.Context, req *systemtestpb.RunnerExtRequest) (*systemtestpb.RunnerExtResponse, error) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if e.broken != nil {
		return nil, e.broken
	}
	select {
	case <-e.exited:
		return nil, e.exitedError()
	default:
	}

	e.reqID++
	req.RequestId = e.reqID

	done := make(chan readResult, 1)
	go func() {
		if err := wire.WriteMsg(e.reqW, req); err != nil {
			done <- readResult{err: fmt.Errorf("writing request: %w", err)}
			return
		}
		resp := &systemtestpb.RunnerExtResponse{}
		if err := wire.ReadMsg(e.resp, resp); err != nil {
			done <- readResult{err: err}
			return
		}
		done <- readResult{resp: resp}
	}()

	var rr readResult
	select {
	case rr = <-done:
	case <-e.exited:
		// The child may have written its response just before exiting.
		select {
		case rr = <-done:
		case <-time.After(exitDrainWait):
			e.broken = e.exitedError()
			return nil, e.broken
		}
	case <-ctx.Done():
		// The in-flight read cannot be cancelled; the stream is unusable.
		e.broken = fmt.Errorf("extension %q: call abandoned: %w", e.Name, ctx.Err())
		return nil, e.broken
	}

	if rr.err != nil {
		// Pipe EOF/EPIPE usually means the child died; Wait may lag the pipe
		// close slightly, so give it a moment before blaming the pipe.
		select {
		case <-e.exited:
			e.broken = e.exitedError()
		case <-time.After(exitDrainWait):
			if errors.Is(rr.err, io.EOF) || errors.Is(rr.err, io.ErrUnexpectedEOF) {
				e.broken = fmt.Errorf("extension %q closed its response pipe: %w", e.Name, rr.err)
			} else {
				e.broken = fmt.Errorf("extension %q: %w", e.Name, rr.err)
			}
		}
		return nil, e.broken
	}
	resp := rr.resp
	if resp.GetRequestId() != req.RequestId {
		e.broken = fmt.Errorf("extension %q: protocol error: response request_id %d, want %d",
			e.Name, resp.GetRequestId(), req.RequestId)
		return nil, e.broken
	}
	if me := resp.GetError(); me != nil {
		return nil, fmt.Errorf("extension %q: %s", e.Name, me.GetMessage())
	}
	return resp, nil
}

func (e *Extension) badBody(method string, resp *systemtestpb.RunnerExtResponse) error {
	return fmt.Errorf("extension %q: protocol error: %s response has body %T", e.Name, method, resp.GetBody())
}

// Describe performs the handshake: protocol version and consumes must match.
func (e *Extension) Describe(ctx context.Context) (*systemtestpb.DescribeExtResponse, error) {
	resp, err := e.call(ctx, &systemtestpb.RunnerExtRequest{
		Body: &systemtestpb.RunnerExtRequest_Describe{Describe: &systemtestpb.DescribeExtRequest{
			ProtocolVersion: wire.ProtocolVersion,
		}},
	})
	if err != nil {
		return nil, err
	}
	b, ok := resp.GetBody().(*systemtestpb.RunnerExtResponse_Describe)
	if !ok || b.Describe == nil {
		return nil, e.badBody("Describe", resp)
	}
	d := b.Describe
	if d.GetProtocolVersion() != wire.ProtocolVersion {
		return nil, fmt.Errorf("extension %q: protocol version %d, runner speaks %d",
			e.Name, d.GetProtocolVersion(), wire.ProtocolVersion)
	}
	got := slices.Clone(d.GetConsumes())
	want := slices.Clone(e.Consumes)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return nil, fmt.Errorf("extension %q: consumes mismatch: Bazel declares %q, Describe reports %q",
			e.Name, want, got)
	}
	return d, nil
}

// Pre returns the (replacement) fixture description.
func (e *Extension) Pre(ctx context.Context, fx *systemtestpb.FixtureDescription) (*systemtestpb.FixtureDescription, error) {
	resp, err := e.call(ctx, &systemtestpb.RunnerExtRequest{
		Body: &systemtestpb.RunnerExtRequest_Pre{Pre: &systemtestpb.PreExtRequest{Fixture: fx}},
	})
	if err != nil {
		return nil, err
	}
	b, ok := resp.GetBody().(*systemtestpb.RunnerExtResponse_Pre)
	if !ok || b.Pre == nil {
		return nil, e.badBody("Pre", resp)
	}
	if b.Pre.GetFixture() == nil {
		return nil, fmt.Errorf("extension %q: Pre returned no fixture description", e.Name)
	}
	return b.Pre.GetFixture(), nil
}

// Begin brackets the start of the test.
func (e *Extension) Begin(ctx context.Context, req *systemtestpb.BeginExtRequest) (*systemtestpb.BeginExtResponse, error) {
	resp, err := e.call(ctx, &systemtestpb.RunnerExtRequest{
		Body: &systemtestpb.RunnerExtRequest_Begin{Begin: req},
	})
	if err != nil {
		return nil, err
	}
	b, ok := resp.GetBody().(*systemtestpb.RunnerExtResponse_Begin)
	if !ok {
		return nil, e.badBody("Begin", resp)
	}
	if b.Begin == nil {
		return &systemtestpb.BeginExtResponse{}, nil
	}
	return b.Begin, nil
}

// End brackets the end of the test.
func (e *Extension) End(ctx context.Context, req *systemtestpb.EndExtRequest) error {
	resp, err := e.call(ctx, &systemtestpb.RunnerExtRequest{
		Body: &systemtestpb.RunnerExtRequest_End{End: req},
	})
	if err != nil {
		return err
	}
	if _, ok := resp.GetBody().(*systemtestpb.RunnerExtResponse_End); !ok {
		return e.badBody("End", resp)
	}
	return nil
}

// Shutdown terminates the extension's process group: SIGTERM, wait up to the
// grace period, then SIGKILL. Idempotent; safe to call after the child died.
func (e *Extension) Shutdown() {
	e.shutdownOnce.Do(func() {
		pgid := e.pgid
		select {
		case <-e.exited:
			// Already reaped, and the Wait goroutine already swept the group
			// before closing exited. The pid may be recycled, so don't signal
			// again.
			e.reqW.Close()
		default:
			_ = syscall.Kill(-pgid, syscall.SIGTERM)
			// Closing our request end also tells a well-behaved extension to
			// exit on EOF, during the grace window below.
			e.reqW.Close()
			select {
			case <-e.exited:
			case <-time.After(shutdownGrace):
				if e.log != nil {
					e.log.Printf("extension %q did not exit within %s of SIGTERM; sending SIGKILL", e.Name, shutdownGrace)
				}
				_ = syscall.Kill(-pgid, syscall.SIGKILL)
				<-e.exited
			}
		}
		e.respR.Close()
	})
}
