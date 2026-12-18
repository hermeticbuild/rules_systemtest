// Package backend is the Go SDK for writing a systemtest backend plugin: a
// gRPC CoordinatorPlugin server the coordinator spawns as `binary --socket
// <path>` and dials over that Unix socket. It mirrors the Rust SDK's
// serve_backend / parse_mode / run.
package backend

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"google.golang.org/grpc"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/ext"
)

const (
	subcommandBackend   = "serve-backend"
	subcommandRunnerExt = "serve-runner-ext"
	usage               = "usage: [" + subcommandBackend + "] --socket <path> | " + subcommandRunnerExt
)

// Serve serves srv on the Unix socket at socket until the server exits. There
// is no readiness handshake: the coordinator polls the socket until
// DescribePlugin answers, so Serve just prepares the path, binds and serves.
func Serve(srv pb.CoordinatorPluginServer, socket string) error {
	if err := os.MkdirAll(filepath.Dir(socket), 0o700); err != nil {
		return fmt.Errorf("creating plugin socket dir %q: %w", filepath.Dir(socket), err)
	}
	_ = os.Remove(socket) // stale socket from a previous run

	lis, err := net.Listen("unix", socket)
	if err != nil {
		return fmt.Errorf("binding plugin socket at %q: %w", socket, err)
	}
	s := grpc.NewServer()
	pb.RegisterCoordinatorPluginServer(s, srv)
	if err := s.Serve(lis); err != nil {
		return fmt.Errorf("plugin server exited: %w", err)
	}
	return nil
}

// Mode is which role argv selected.
type Mode struct {
	// RunnerExt selects the runner-extension role; Socket is unused then.
	RunnerExt bool
	// Socket is the Unix socket path for the backend role.
	Socket string
}

// ParseMode parses argv (without argv[0]). `serve-runner-ext` selects the
// extension; `serve-backend` (optional, for compatibility with the
// coordinator's plain `--socket <path>` invocation) selects the backend and
// requires `--socket <path>` / `--socket=<path>`.
func ParseMode(args []string) (Mode, error) {
	if len(args) > 0 {
		switch args[0] {
		case subcommandRunnerExt:
			return Mode{RunnerExt: true}, nil
		case subcommandBackend:
			args = args[1:]
		}
	}
	socket := ""
	have := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--socket":
			i++
			if i >= len(args) {
				return Mode{}, errors.New("--socket needs a value")
			}
			socket, have = args[i], true
		case strings.HasPrefix(a, "--socket="):
			socket, have = strings.TrimPrefix(a, "--socket="), true
		default:
			return Mode{}, fmt.Errorf("unexpected argument %q; %s", a, usage)
		}
	}
	if !have {
		return Mode{}, errors.New(usage)
	}
	return Mode{Socket: socket}, nil
}

// Run is the entry point for a combined binary: it dispatches on os.Args to
// Serve or ext.ServeRunnerExt.
func Run(srv pb.CoordinatorPluginServer, e ext.Extension) error {
	return run(srv, e, os.Args[1:])
}

func run(srv pb.CoordinatorPluginServer, e ext.Extension, args []string) error {
	m, err := ParseMode(args)
	if err != nil {
		return err
	}
	if m.RunnerExt {
		return ext.ServeRunnerExt(e)
	}
	return Serve(srv, m.Socket)
}
