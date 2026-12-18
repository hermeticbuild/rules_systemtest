// Package hook holds the runner's internal hook types and the built-in
// behavior. It is not part of the public API; extensions are out-of-process.
package hook

import (
	"context"
	"fmt"
	"os/exec"
	"time"

	"github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/runner/pkg/runner/internal/envinject"
)

// RunArgs is the parsed `run` subcommand input: `systemtest-runner run
// --run-config <rlocation path>`. This is the only subcommand/flag the
// contract defines. It is also handed to hooks via HookCtx.
type RunArgs struct {
	// RunConfigPath is a runfiles-relative (rlocation) path to run_config.json.
	RunConfigPath string
}

// Logger is the minimal logging surface handed to hooks.
type Logger interface {
	Printf(format string, args ...any)
}

// HookCtx is passed to every hook invocation.
type HookCtx struct {
	Context context.Context
	Args    RunArgs
	Log     Logger
}

// Lease is the resolved fixture a hook operates on. Outputs are schema-tagged
// Values forwarded verbatim from the plugin; Credentials are the per-consumer
// access material, kept separate so secrets are not treated as plain outputs.
// Hooks select which to consume by schema id.
type Lease struct {
	LeaseID     string
	FixtureName string // the fixture target name; the env-var prefix
	Outputs     map[string]*systemtestpb.Value
	Credentials map[string]*systemtestpb.Value
}

// TestResult is handed to PostHooks after the inner test exits.
type TestResult struct {
	ExitCode int
	Duration time.Duration
}

// Wrapping decorates the test command. Cleanups run in reverse (defer-style);
// a non-nil Cleanup error fails the test.
type Wrapping struct {
	Wrap    func(*exec.Cmd) *exec.Cmd
	Cleanup func() error
}

// PreHook runs before TakeLease and may mutate the fixture description. Runs
// in registration order.
type PreHook interface {
	Name() string
	BeforeLease(HookCtx, *systemtestpb.FixtureDescription) error
}

// AroundHook brackets test execution. Setup returns a Wrapping that decorates
// the test command.
type AroundHook interface {
	Name() string
	Setup(HookCtx, *Lease) (Wrapping, error)
}

// PostHook runs after the test exits, before ReleaseLease.
type PostHook interface {
	Name() string
	AfterTest(HookCtx, *Lease, TestResult) error
}

// PortEnv is the stock Around hook that injects a fixture's endpoint env
// (from its systemtest.ports output) into the test command. It is the single
// code path for env injection; it fires only on leases whose outputs carry
// the systemtest.ports schema.
type PortEnv struct{}

func (PortEnv) Name() string { return "portenv" }

func (PortEnv) Setup(_ HookCtx, lease *Lease) (Wrapping, error) {
	var eps []envinject.Endpoint
	for outputName, v := range lease.Outputs {
		blob := v.GetSchemaBlob()
		if blob == nil || blob.GetSchemaId() != envinject.PortsSchemaID {
			continue
		}
		got, err := envinject.PortsFromBlob(lease.FixtureName, blob.GetContents())
		if err != nil {
			return Wrapping{}, fmt.Errorf("fixture %q output %q: %w", lease.FixtureName, outputName, err)
		}
		eps = append(eps, got...)
	}
	env, err := envinject.EnvFor(eps)
	if err != nil {
		return Wrapping{}, err
	}
	if len(env) == 0 {
		return Wrapping{}, nil
	}
	return Wrapping{
		Wrap: func(cmd *exec.Cmd) *exec.Cmd {
			for k, v := range env {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
			return cmd
		},
	}, nil
}
