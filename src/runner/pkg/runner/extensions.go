package runner

import (
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"time"

	"github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/runner/pkg/runner/internal/envinject"
	"github.com/hermeticbuild/rules_systemtest/src/runner/pkg/runner/internal/extproc"
	"github.com/hermeticbuild/rules_systemtest/src/runner/pkg/runner/internal/hook"
)

// extEndTimeout bounds each End call during cleanup. Cleanup must not be cut
// short by the run context being cancelled (e.g. SIGINT), so End runs on a
// detached context.
const extEndTimeout = 2 * time.Minute

// extensionSet is every runner extension process of one run.
type extensionSet struct {
	all       []*extproc.Extension   // spawn order
	byFixture [][]*extproc.Extension // parallel to the fixtures slice, declaration order
	perTest   []*extproc.Extension
}

// shutdown stops every extension in reverse spawn order.
func (s *extensionSet) shutdown() {
	for i := len(s.all) - 1; i >= 0; i-- {
		s.all[i].Shutdown()
	}
}

// spawn resolves, starts and Describes one extension, recording it in s.all
// as soon as it is running so shutdown covers it even if Describe fails.
func (s *extensionSet) spawn(ctx context.Context, ec ExtensionConfig, perTest bool, log hook.Logger) (*extproc.Extension, error) {
	bin, err := resolveRlocation(ec.BinaryPath)
	if err != nil {
		return nil, fmt.Errorf("extension %q: resolving binary_path: %w", ec.Name, err)
	}
	ext, err := extproc.Spawn(ctx, bin, ec.Args, ec.Name, ec.Consumes, perTest, log)
	if err != nil {
		return nil, err
	}
	s.all = append(s.all, ext)
	if _, err := ext.Describe(ctx); err != nil {
		return nil, err
	}
	return ext, nil
}

// spawnExtensions spawns per-fixture extensions (fixture order, then
// declaration order) followed by per-test ones. The caller must defer
// s.shutdown() before calling, because s is populated even on error.
func spawnExtensions(ctx context.Context, s *extensionSet, cfg *RunConfig, log hook.Logger) error {
	s.byFixture = make([][]*extproc.Extension, len(cfg.Fixtures))
	for i, fc := range cfg.Fixtures {
		for _, ec := range fc.Extensions {
			ext, err := s.spawn(ctx, ec, false, log)
			if err != nil {
				return fmt.Errorf("fixture %q: %w", fc.Name, err)
			}
			s.byFixture[i] = append(s.byFixture[i], ext)
		}
	}
	for _, ec := range cfg.Extensions {
		ext, err := s.spawn(ctx, ec, true, log)
		if err != nil {
			return err
		}
		s.perTest = append(s.perTest, ext)
	}
	return nil
}

// schemaTokens returns the set of SchemaBlob schema ids among the outputs.
func schemaTokens(outputs map[string]*systemtestpb.Value) map[string]bool {
	toks := map[string]bool{}
	for _, v := range outputs {
		if b := v.GetSchemaBlob(); b != nil {
			toks[b.GetSchemaId()] = true
		}
	}
	return toks
}

// warnUnconsumedTokens logs (never fails) for every non-core schema token on
// a lease that no installed extension consumes. Installed means: one of that
// fixture's own extensions, or any per-test extension.
func warnUnconsumedTokens(log hook.Logger, s *extensionSet, leases []*hook.Lease) {
	for i, l := range leases {
		installed := slices.Concat(s.byFixture[i], s.perTest)
		toks := slices.Sorted(maps.Keys(schemaTokens(l.Outputs)))
		for _, tok := range toks {
			if tok == envinject.PortsSchemaID {
				continue
			}
			consumed := false
			for _, e := range installed {
				if slices.Contains(e.Consumes, tok) {
					consumed = true
					break
				}
			}
			if consumed {
				continue
			}
			names := make([]string, 0, len(installed))
			for _, e := range installed {
				names = append(names, fmt.Sprintf("%s%v", e.Name, e.Consumes))
			}
			log.Printf("warning: fixture %q output schema %q is not consumed by any installed extension (installed: [%s])",
				l.FixtureName, tok, strings.Join(names, ", "))
		}
	}
}

func fixtureLease(l *hook.Lease) *systemtestpb.FixtureLease {
	return &systemtestpb.FixtureLease{
		FixtureName: l.FixtureName,
		Outputs:     l.Outputs,
		Credentials: l.Credentials,
	}
}

// beginResult is the merged effect of every extension's Begin.
type beginResult struct {
	env        map[string]string // raw Env from responses (later extension wins)
	endpoints  []envinject.Endpoint
	argvPrefix []string // outermost first
	begun      []*extproc.Extension
}

// beginExtensions calls Begin in order (per-fixture by fixture then
// declaration order, then per-test). After each successful Begin it calls
// onBegun(ext) so the caller can register End immediately; this keeps End
// registered even when a later Begin fails.
func beginExtensions(
	ctx context.Context,
	s *extensionSet,
	leases []*hook.Lease,
	undeclaredDir string,
	onBegun func(*extproc.Extension),
) (*beginResult, error) {
	res := &beginResult{env: map[string]string{}}

	apply := func(ext *extproc.Extension, resp *systemtestpb.BeginExtResponse) {
		onBegun(ext)
		res.begun = append(res.begun, ext)
		maps.Copy(res.env, resp.GetEnv())
		for _, ep := range resp.GetEndpoints() {
			res.endpoints = append(res.endpoints, envinject.Endpoint{
				FixtureName: ep.GetFixtureName(),
				Name:        ep.GetName(),
				Host:        ep.GetHost(),
				Port:        int(ep.GetPort()),
			})
		}
		// Each later wrapper goes around the earlier ones, so per-test
		// extensions (which Begin last) end up outermost.
		if p := resp.GetArgvPrefix(); len(p) > 0 {
			res.argvPrefix = slices.Concat(p, res.argvPrefix)
		}
	}

	for i, l := range leases {
		toks := schemaTokens(l.Outputs)
		for _, ext := range s.byFixture[i] {
			if len(ext.Consumes) > 0 && !slices.ContainsFunc(ext.Consumes, func(t string) bool { return toks[t] }) {
				continue
			}
			resp, err := ext.Begin(ctx, &systemtestpb.BeginExtRequest{
				Leases:               []*systemtestpb.FixtureLease{fixtureLease(l)},
				UndeclaredOutputsDir: undeclaredDir,
			})
			if err != nil {
				return res, fmt.Errorf("fixture %q: extension %q Begin: %w", l.FixtureName, ext.Name, err)
			}
			apply(ext, resp)
		}
	}
	if len(s.perTest) > 0 {
		all := make([]*systemtestpb.FixtureLease, 0, len(leases))
		for _, l := range leases {
			all = append(all, fixtureLease(l))
		}
		for _, ext := range s.perTest {
			resp, err := ext.Begin(ctx, &systemtestpb.BeginExtRequest{
				Leases:               all,
				UndeclaredOutputsDir: undeclaredDir,
			})
			if err != nil {
				return res, fmt.Errorf("extension %q Begin: %w", ext.Name, err)
			}
			apply(ext, resp)
		}
	}
	return res, nil
}

// applyBegin folds the Begin results into cmd. builtinEnv holds the "K=V"
// entries the built-in port hook already appended; an extension endpoint that
// resolves to the same key is a hard error. It returns the (possibly rebuilt)
// command.
func applyBegin(cmd *exec.Cmd, res *beginResult, builtinEnv []string) (*exec.Cmd, error) {
	epEnv, err := envinject.EnvFor(res.endpoints)
	if err != nil {
		return nil, fmt.Errorf("extension endpoints: %w", err)
	}
	for _, kv := range builtinEnv {
		k, _, _ := strings.Cut(kv, "=")
		if _, dup := epEnv[k]; dup {
			return nil, fmt.Errorf("extension endpoints: duplicate env var %s (already set by the built-in port injection)", k)
		}
	}

	// Raw env first, then endpoint env; the keys of the latter are
	// collision-checked above.
	for _, m := range []map[string]string{res.env, epEnv} {
		keys := slices.Sorted(maps.Keys(m))
		for _, k := range keys {
			cmd.Env = append(cmd.Env, k+"="+m[k])
		}
	}

	if len(res.argvPrefix) == 0 {
		return cmd, nil
	}
	// Fresh slice: never alias cmd.Args / the prefix.
	argv := make([]string, 0, len(res.argvPrefix)-1+len(cmd.Args))
	argv = append(argv, res.argvPrefix[1:]...)
	argv = append(argv, cmd.Path)
	argv = append(argv, cmd.Args[1:]...)
	nc := exec.Command(res.argvPrefix[0], argv...)
	nc.Env = cmd.Env
	nc.Dir = cmd.Dir
	nc.Stdin = cmd.Stdin
	nc.Stdout = cmd.Stdout
	nc.Stderr = cmd.Stderr
	return nc, nil
}

// endExtension sends End(collect:true) on a detached, bounded context.
func endExtension(ext *extproc.Extension, outcome *systemtestpb.TestOutcome) error {
	ctx, cancel := context.WithTimeout(context.Background(), extEndTimeout)
	defer cancel()
	if err := ext.End(ctx, &systemtestpb.EndExtRequest{Outcome: outcome, Collect: true}); err != nil {
		return fmt.Errorf("extension %q End: %w", ext.Name, err)
	}
	return nil
}

// runCmdSupervised runs cmd like runCmd but additionally kills it if any of
// the given extensions dies first. extDied reports that case; the exit code
// is then forced non-zero (the bracket is compromised).
func runCmdSupervised(cmd *exec.Cmd, exts []*extproc.Extension) (code int, extDied bool, err error) {
	if err := cmd.Start(); err != nil {
		return -1, false, fmt.Errorf("running test binary %s: %w", cmd.Path, err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()

	stop := make(chan struct{})
	defer close(stop)
	diedCh := make(chan *extproc.Extension, len(exts))
	for _, e := range exts {
		go func() {
			select {
			case <-e.Died():
				diedCh <- e
			case <-stop:
			}
		}()
	}

	var werr error
	select {
	case werr = <-waitCh:
	case e := <-diedCh:
		extDied = true
		fmt.Fprintf(os.Stderr, "systemtest-runner: extension %q died during the test; killing the test\n", e.Name)
		_ = cmd.Process.Kill()
		werr = <-waitCh
	}

	if werr != nil {
		if exitErr, ok := werr.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			return -1, extDied, fmt.Errorf("running test binary %s: %w", cmd.Path, werr)
		}
	}
	if extDied && code <= 0 {
		code = 1
	}
	return code, extDied, nil
}
