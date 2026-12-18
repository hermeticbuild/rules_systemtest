package runner

import (
	"context"
	"fmt"
	"os"

	"github.com/hermeticbuild/rules_systemtest/src/runner/pkg/runner/internal/hook"
)

// RunArgs is the parsed `run` subcommand input.
type RunArgs = hook.RunArgs

type stderrLogger struct{}

func (stderrLogger) Printf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "systemtest-runner: "+format+"\n", args...)
}

// Runner holds the internal hook chains and drives a systemtest invocation.
type Runner struct {
	pre    []hook.PreHook
	around []hook.AroundHook
	post   []hook.PostHook
}

// New returns a Runner with no hooks.
func New() *Runner { return &Runner{} }

func (r *Runner) withAroundHook(h hook.AroundHook) *Runner {
	r.around = append(r.around, h)
	return r
}

// defaultRunner is the runner the stock `systemtest-runner` binary uses: the
// one built-in behavior is injecting endpoint env from systemtest.ports
// outputs, expressed as an Around hook so there is a single code path.
func defaultRunner() *Runner {
	return New().withAroundHook(hook.PortEnv{})
}

// Run executes with this runner's hooks, mapping errors to a process exit
// code.
func (r *Runner) Run(ctx context.Context, args RunArgs) int {
	code, err := r.execute(ctx, &args)
	if err != nil {
		stderrLogger{}.Printf("%v", err)
		if code != 0 {
			return code
		}
		return 1
	}
	return code
}
