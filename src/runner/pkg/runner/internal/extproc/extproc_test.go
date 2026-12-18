package extproc

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/wire"
)

// The test binary doubles as the extension: when EXTPROC_HELPER is set, it
// serves the protocol on fd 3/4 instead of running tests. This is a real
// subprocess with the real fd wiring and needs no extra Bazel targets.
const helperEnv = "EXTPROC_HELPER"

// grandchildPidFileEnv names the file the grandchild_crash helper writes the
// grandchild's pid to (atomically, via rename, before answering Begin).
const grandchildPidFileEnv = "EXTPROC_GRANDCHILD_PIDFILE"

func TestMain(m *testing.M) {
	if mode := os.Getenv(helperEnv); mode != "" {
		os.Exit(serveHelper(mode))
	}
	os.Exit(m.Run())
}

func serveHelper(mode string) int {
	in := bufio.NewReader(os.NewFile(3, "req"))
	out := os.NewFile(4, "resp")
	consumes := []string{"b/v1", "a/v1"}
	if mode == "bad_consumes" {
		consumes = []string{"a/v1"}
	}
	for {
		req := &systemtestpb.RunnerExtRequest{}
		if err := wire.ReadMsg(in, req); err != nil {
			return 0 // EOF: runner closed the pipe
		}
		resp := &systemtestpb.RunnerExtResponse{RequestId: req.GetRequestId()}
		switch b := req.GetBody().(type) {
		case *systemtestpb.RunnerExtRequest_Describe:
			v := wire.ProtocolVersion
			if mode == "bad_version" {
				v = 99
			}
			resp.Body = &systemtestpb.RunnerExtResponse_Describe{Describe: &systemtestpb.DescribeExtResponse{
				Name: "helper", ProtocolVersion: v, Consumes: consumes}}
		case *systemtestpb.RunnerExtRequest_Pre:
			if mode == "pre_error" {
				resp.Error = &systemtestpb.RunnerExtError{Message: "boom"}
				break
			}
			fx := b.Pre.GetFixture()
			fx.StartupTimeoutSeconds = 42
			resp.Body = &systemtestpb.RunnerExtResponse_Pre{Pre: &systemtestpb.PreExtResponse{Fixture: fx}}
		case *systemtestpb.RunnerExtRequest_Begin:
			if mode == "bad_id" {
				resp.RequestId++
			}
			if mode == "grandchild_crash" {
				// Start a grandchild in the extension's process group (no
				// Setpgid) that outlives us, and publish its pid. Not waited
				// on. No ExtraFiles, so it holds neither protocol pipe.
				gc := exec.Command("sleep", "300")
				if err := gc.Start(); err != nil {
					return 1
				}
				path := os.Getenv(grandchildPidFileEnv)
				if err := os.WriteFile(path+".tmp", []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
					return 1
				}
				if err := os.Rename(path+".tmp", path); err != nil {
					return 1
				}
			}
			n := uint32(len(b.Begin.GetLeases()))
			resp.Body = &systemtestpb.RunnerExtResponse_Begin{Begin: &systemtestpb.BeginExtResponse{
				Env:        map[string]string{"HELPER_DIR": b.Begin.GetUndeclaredOutputsDir()},
				ArgvPrefix: []string{"wrap"},
				Endpoints:  []*systemtestpb.ResolvedEndpoint{{FixtureName: "fx", Name: "p", Host: "h", Port: n}},
			}}
		case *systemtestpb.RunnerExtRequest_End:
			if mode == "crash_on_end" || mode == "grandchild_crash" {
				return 3
			}
			if mode == "hang_on_end" {
				select {}
			}
			resp.Body = &systemtestpb.RunnerExtResponse_End{End: &systemtestpb.EndExtResponse{}}
		}
		if err := wire.WriteMsg(out, resp); err != nil {
			return 1
		}
	}
}

func spawn(t *testing.T, mode string) *Extension {
	t.Helper()
	t.Setenv(helperEnv, mode)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e, err := Spawn(context.Background(), exe, nil, "helper", []string{"a/v1", "b/v1"}, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Shutdown)
	return e
}

func TestRoundTrip(t *testing.T) {
	ctx := context.Background()
	e := spawn(t, "echo")

	d, err := e.Describe(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if d.GetName() != "helper" {
		t.Fatalf("name = %q", d.GetName())
	}

	fx := &systemtestpb.FixtureDescription{}
	out, err := e.Pre(ctx, fx)
	if err != nil {
		t.Fatal(err)
	}
	if out.GetStartupTimeoutSeconds() != 42 {
		t.Fatalf("Pre did not return the mutated description: %v", out)
	}

	br, err := e.Begin(ctx, &systemtestpb.BeginExtRequest{
		UndeclaredOutputsDir: "/u",
		Leases:               []*systemtestpb.FixtureLease{{FixtureName: "fx"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if br.GetEnv()["HELPER_DIR"] != "/u" || br.GetEndpoints()[0].GetPort() != 1 || br.GetArgvPrefix()[0] != "wrap" {
		t.Fatalf("unexpected Begin response: %v", br)
	}

	select {
	case <-e.Died():
		t.Fatal("extension died early")
	default:
	}
	if err := e.End(ctx, &systemtestpb.EndExtRequest{Outcome: &systemtestpb.TestOutcome{}, Collect: true}); err != nil {
		t.Fatal(err)
	}

	e.Shutdown()
	e.Shutdown() // idempotent
	select {
	case <-e.Died():
	default:
		t.Fatal("Died not closed after Shutdown")
	}
}

func TestCrashBetweenBeginAndEnd(t *testing.T) {
	ctx := context.Background()
	e := spawn(t, "crash_on_end")
	if _, err := e.Describe(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Begin(ctx, &systemtestpb.BeginExtRequest{}); err != nil {
		t.Fatal(err)
	}
	// The helper exits when it receives End without answering: the End call
	// itself must fail cleanly, and Died must fire.
	err := e.End(ctx, &systemtestpb.EndExtRequest{})
	if err == nil || !strings.Contains(err.Error(), "exited before responding") {
		t.Fatalf("want exited-before-responding, got %v", err)
	}
	select {
	case <-e.Died():
	case <-time.After(5 * time.Second):
		t.Fatal("Died did not fire")
	}
	// Subsequent calls fail immediately and cleanly.
	if _, err := e.Begin(ctx, &systemtestpb.BeginExtRequest{}); err == nil ||
		!strings.Contains(err.Error(), "exited before responding") {
		t.Fatalf("want clean error after death, got %v", err)
	}
	e.Shutdown()
}

func TestKilledExternallyBetweenCalls(t *testing.T) {
	ctx := context.Background()
	e := spawn(t, "echo")
	if _, err := e.Describe(ctx); err != nil {
		t.Fatal(err)
	}
	if err := e.cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-e.Died():
	case <-time.After(5 * time.Second):
		t.Fatal("Died did not fire")
	}
	if err := e.End(ctx, &systemtestpb.EndExtRequest{}); err == nil {
		t.Fatal("want error")
	}
}

func TestDescribeMismatches(t *testing.T) {
	for mode, want := range map[string]string{
		"bad_consumes": "consumes mismatch",
		"bad_version":  "protocol version",
	} {
		e := spawn(t, mode)
		_, err := e.Describe(context.Background())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: want %q, got %v", mode, want, err)
		}
	}
}

func TestExtensionErrorAndBadRequestID(t *testing.T) {
	ctx := context.Background()
	e := spawn(t, "pre_error")
	if _, err := e.Pre(ctx, &systemtestpb.FixtureDescription{}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("want boom, got %v", err)
	}
	// An error response does not desync the stream.
	if _, err := e.Describe(ctx); err != nil {
		t.Fatalf("Describe after error: %v", err)
	}

	e = spawn(t, "bad_id")
	if _, err := e.Begin(ctx, &systemtestpb.BeginExtRequest{}); err == nil || !strings.Contains(err.Error(), "request_id") {
		t.Fatalf("want request_id protocol error, got %v", err)
	}
}

func TestContextCancelAbandonsCall(t *testing.T) {
	e := spawn(t, "hang_on_end")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := e.End(ctx, &systemtestpb.EndExtRequest{}); err == nil {
		t.Fatal("want ctx error")
	}
	if _, err := e.Describe(context.Background()); err == nil {
		t.Fatal("stream must be unusable after an abandoned call")
	}
}

// A crashed extension's grandchildren must be swept without Shutdown being
// involved: the Wait goroutine kills the leftover process group on reap.
func TestCrashSweepsGrandchildren(t *testing.T) {
	ctx := context.Background()
	pidFile := filepath.Join(t.TempDir(), "gc.pid")
	t.Setenv(grandchildPidFileEnv, pidFile)
	e := spawn(t, "grandchild_crash")

	if _, err := e.Begin(ctx, &systemtestpb.BeginExtRequest{}); err != nil {
		t.Fatal(err)
	}
	// The helper renamed the pid file into place before answering Begin.
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	gcPid, err := strconv.Atoi(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	// Best-effort: never leak the sleep if the assertion below fails.
	t.Cleanup(func() { _ = syscall.Kill(gcPid, syscall.SIGKILL) })

	if err := syscall.Kill(gcPid, 0); err != nil {
		t.Fatalf("grandchild %d should be alive before the crash: %v", gcPid, err)
	}

	// The helper exits on End without answering.
	if err := e.End(ctx, &systemtestpb.EndExtRequest{}); err == nil {
		t.Fatal("want error from crashed extension")
	}
	select {
	case <-e.Died():
	case <-time.After(5 * time.Second):
		t.Fatal("Died did not fire")
	}

	// No Shutdown yet: the sweep happened before Died closed. The kill is
	// synchronous but delivery/reaping by init is not, so poll briefly.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if err := syscall.Kill(gcPid, 0); err == syscall.ESRCH {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d survived the extension's crash", gcPid)
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.Shutdown()
}
