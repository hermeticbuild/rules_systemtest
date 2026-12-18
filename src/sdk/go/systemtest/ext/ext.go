// Package ext is the Go SDK for writing a systemtest runner extension: an
// out-of-process helper the runner spawns to bracket a fixture or test. It
// serves the runner<->extension protocol on the inherited fd pair (fd 3 =
// requests, fd 4 = responses) using the shared wire framing, and dispatches
// each request to an Extension implementation.
package ext

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"os"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/wire"
)

// Description is what an extension reports from Describe.
type Description struct {
	Name     string
	Version  string
	Consumes []string // exact schema tokens; empty = always-on
}

// BeginArgs are the arguments to Extension.Begin.
type BeginArgs struct {
	Leases               []*pb.FixtureLease // 1 for per-fixture, N for per-test
	UndeclaredOutputsDir string
}

// BeginResult is what an extension contributes to the test invocation.
type BeginResult struct {
	Env        map[string]string
	ArgvPrefix []string
	Endpoints  []*pb.ResolvedEndpoint
}

// EndArgs are the arguments to Extension.End.
type EndArgs struct {
	Outcome *pb.TestOutcome
	Collect bool
}

// Extension is implemented by a runner extension. Calls are serial.
type Extension interface {
	Describe(context.Context) (Description, error)
	// Pre returns the replacement FixtureDescription (it may be the input).
	Pre(context.Context, *pb.FixtureDescription) (*pb.FixtureDescription, error)
	Begin(context.Context, *BeginArgs) (*BeginResult, error)
	End(context.Context, *EndArgs) error
}

// ServeRunnerExt serves e on fd 3 (requests) and fd 4 (responses) until the
// runner closes fd 3, then returns nil. Diagnostics go to stderr; stdout is
// free for the extension's own use.
func ServeRunnerExt(e Extension) error {
	return serve(context.Background(), e, os.NewFile(3, "requests"), os.NewFile(4, "responses"))
}

func serve(ctx context.Context, e Extension, in io.Reader, out io.Writer) error {
	br := bufio.NewReader(in)
	for {
		req := &pb.RunnerExtRequest{}
		if err := wire.ReadMsg(br, req); err != nil {
			if err == io.EOF {
				return nil // runner closed the pipe
			}
			log.Printf("systemtest ext: read: %v", err)
			return fmt.Errorf("read request: %w", err)
		}
		resp := &pb.RunnerExtResponse{RequestId: req.GetRequestId()}
		if err := dispatch(ctx, e, req, resp); err != nil {
			resp.Body = nil
			resp.Error = &pb.RunnerExtError{Message: err.Error()}
		}
		if err := wire.WriteMsg(out, resp); err != nil {
			log.Printf("systemtest ext: write: %v", err)
			return fmt.Errorf("write response: %w", err)
		}
	}
}

func dispatch(ctx context.Context, e Extension, req *pb.RunnerExtRequest, resp *pb.RunnerExtResponse) error {
	switch b := req.GetBody().(type) {
	case *pb.RunnerExtRequest_Describe:
		if v := b.Describe.GetProtocolVersion(); v != wire.ProtocolVersion {
			return fmt.Errorf("unsupported protocol version %d (extension speaks %d)", v, wire.ProtocolVersion)
		}
		d, err := e.Describe(ctx)
		if err != nil {
			return err
		}
		resp.Body = &pb.RunnerExtResponse_Describe{Describe: &pb.DescribeExtResponse{
			Name: d.Name, Version: d.Version, Consumes: d.Consumes, ProtocolVersion: wire.ProtocolVersion}}
	case *pb.RunnerExtRequest_Pre:
		fx, err := e.Pre(ctx, b.Pre.GetFixture())
		if err != nil {
			return err
		}
		resp.Body = &pb.RunnerExtResponse_Pre{Pre: &pb.PreExtResponse{Fixture: fx}}
	case *pb.RunnerExtRequest_Begin:
		r, err := e.Begin(ctx, &BeginArgs{
			Leases: b.Begin.GetLeases(), UndeclaredOutputsDir: b.Begin.GetUndeclaredOutputsDir()})
		if err != nil {
			return err
		}
		if r == nil {
			r = &BeginResult{}
		}
		resp.Body = &pb.RunnerExtResponse_Begin{Begin: &pb.BeginExtResponse{
			Env: r.Env, ArgvPrefix: r.ArgvPrefix, Endpoints: r.Endpoints}}
	case *pb.RunnerExtRequest_End:
		if err := e.End(ctx, &EndArgs{Outcome: b.End.GetOutcome(), Collect: b.End.GetCollect()}); err != nil {
			return err
		}
		resp.Body = &pb.RunnerExtResponse_End{End: &pb.EndExtResponse{}}
	default:
		return fmt.Errorf("unknown request body %T", b)
	}
	return nil
}
