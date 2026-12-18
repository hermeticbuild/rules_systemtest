package runner

import (
	"bufio"
	"context"
	"os"
	"os/exec"
	"slices"
	"testing"
	"time"

	"github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/runner/pkg/runner/internal/extproc"
	"github.com/hermeticbuild/rules_systemtest/src/runner/pkg/runner/internal/hook"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/wire"
)

// helperFlag as argv[1] turns this test binary into a minimal extension whose
// Begin returns argv[2:] as its argv_prefix.
const helperFlag = "--runner-ext-helper"

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == helperFlag {
		os.Exit(serveHelper(os.Args[2:]))
	}
	os.Exit(m.Run())
}

func serveHelper(prefix []string) int {
	in := bufio.NewReader(os.NewFile(3, "req"))
	out := os.NewFile(4, "resp")
	for {
		req := &systemtestpb.RunnerExtRequest{}
		if err := wire.ReadMsg(in, req); err != nil {
			return 0
		}
		resp := &systemtestpb.RunnerExtResponse{RequestId: req.GetRequestId()}
		switch req.GetBody().(type) {
		case *systemtestpb.RunnerExtRequest_Describe:
			resp.Body = &systemtestpb.RunnerExtResponse_Describe{Describe: &systemtestpb.DescribeExtResponse{
				Name: "helper", ProtocolVersion: wire.ProtocolVersion}}
		case *systemtestpb.RunnerExtRequest_Begin:
			resp.Body = &systemtestpb.RunnerExtResponse_Begin{Begin: &systemtestpb.BeginExtResponse{ArgvPrefix: prefix}}
		case *systemtestpb.RunnerExtRequest_End:
			resp.Body = &systemtestpb.RunnerExtResponse_End{End: &systemtestpb.EndExtResponse{}}
		}
		if err := wire.WriteMsg(out, resp); err != nil {
			return 1
		}
	}
}

func spawnHelper(t *testing.T, name string, perTest bool, prefix ...string) *extproc.Extension {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	e, err := extproc.Spawn(context.Background(), exe, append([]string{helperFlag}, prefix...), name, nil, perTest, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(e.Shutdown)
	if _, err := e.Describe(context.Background()); err != nil {
		t.Fatal(err)
	}
	return e
}

// TestArgvPrefixOrder pins the nesting: per-test outermost, and among
// per-fixture extensions the later-begun wraps the earlier.
func TestArgvPrefixOrder(t *testing.T) {
	a1 := spawnHelper(t, "a1", false, "/w/a1", "a1arg")
	b1 := spawnHelper(t, "b1", false, "/w/b1")
	b2 := spawnHelper(t, "b2", false, "/w/b2", "b2arg1", "b2arg2")
	p := spawnHelper(t, "p", true, "/w/pertest", "parg")

	s := &extensionSet{
		all:       []*extproc.Extension{a1, b1, b2, p},
		byFixture: [][]*extproc.Extension{{a1}, {b1, b2}},
		perTest:   []*extproc.Extension{p},
	}
	leases := []*hook.Lease{{FixtureName: "fa"}, {FixtureName: "fb"}}

	var begun []string
	res, err := beginExtensions(context.Background(), s, leases, "/u", func(e *extproc.Extension) {
		begun = append(begun, e.Name)
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"a1", "b1", "b2", "p"}; !slices.Equal(begun, want) {
		t.Fatalf("begin order = %v, want %v", begun, want)
	}

	cmd := exec.Command("/bin/echo", "x", "y")
	nc, err := applyBegin(cmd, res, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"/w/pertest", "parg",
		"/w/b2", "b2arg1", "b2arg2",
		"/w/b1",
		"/w/a1", "a1arg",
		"/bin/echo", "x", "y",
	}
	if !slices.Equal(nc.Args, want) {
		t.Fatalf("cmd.Args =\n  %q\nwant\n  %q", nc.Args, want)
	}
}

// TestApplyBeginNoAliasing checks applyBegin leaves its inputs untouched, even
// when the input slices have spare capacity (where append would corrupt them).
func TestApplyBeginNoAliasing(t *testing.T) {
	prefix := make([]string, 2, 16)
	prefix[0], prefix[1] = "/w/outer", "oarg"
	args := make([]string, 3, 16)
	args[0], args[1], args[2] = "/bin/echo", "x", "y"

	cmd := &exec.Cmd{Path: "/bin/echo", Args: args}
	res := &beginResult{argvPrefix: prefix}

	nc, err := applyBegin(cmd, res, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"/w/outer", "oarg", "/bin/echo", "x", "y"}
	if !slices.Equal(nc.Args, want) {
		t.Fatalf("cmd.Args = %q, want %q", nc.Args, want)
	}
	if !slices.Equal(prefix, []string{"/w/outer", "oarg"}) || !slices.Equal(res.argvPrefix, []string{"/w/outer", "oarg"}) {
		t.Fatalf("prefix mutated: %q / %q", prefix, res.argvPrefix)
	}
	if !slices.Equal(cmd.Args, []string{"/bin/echo", "x", "y"}) || !slices.Equal(args[:cap(args)][:3], []string{"/bin/echo", "x", "y"}) {
		t.Fatalf("original cmd.Args mutated: %q", cmd.Args)
	}
	// Scribbling on the result must not reach the inputs.
	nc.Args[0], nc.Args[2] = "zz", "zz"
	if prefix[0] != "/w/outer" || cmd.Args[0] != "/bin/echo" {
		t.Fatal("result aliases inputs")
	}
}

func TestRunCmdSupervised(t *testing.T) {
	tests := []struct {
		name         string
		testCmd      func() *exec.Cmd
		killExt      bool
		wantDied     bool
		wantCode     func(int) bool
		wantCodeDesc string
	}{
		{
			name:         "test exits first",
			testCmd:      func() *exec.Cmd { return exec.Command("sh", "-c", "exit 7") },
			wantDied:     false,
			wantCode:     func(c int) bool { return c == 7 },
			wantCodeDesc: "7 (unchanged)",
		},
		{
			name:         "extension dies first",
			testCmd:      func() *exec.Cmd { return exec.Command("sleep", "30") },
			killExt:      true,
			wantDied:     true,
			wantCode:     func(c int) bool { return c > 0 },
			wantCodeDesc: "> 0",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// A real long-lived extension process; Shutdown makes it die.
			ext, err := extproc.Spawn(context.Background(), "/bin/sleep", []string{"60"}, "victim", nil, false, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(ext.Shutdown)

			if tt.killExt {
				go func() {
					time.Sleep(200 * time.Millisecond)
					ext.Shutdown()
				}()
			}

			type result struct {
				code int
				died bool
				err  error
			}
			done := make(chan result, 1)
			start := time.Now()
			go func() {
				c, d, err := runCmdSupervised(tt.testCmd(), []*extproc.Extension{ext})
				done <- result{c, d, err}
			}()
			select {
			case r := <-done:
				if r.err != nil {
					t.Fatal(r.err)
				}
				if r.died != tt.wantDied {
					t.Errorf("extDied = %v, want %v", r.died, tt.wantDied)
				}
				if !tt.wantCode(r.code) {
					t.Errorf("code = %d, want %s", r.code, tt.wantCodeDesc)
				}
				if tt.killExt && time.Since(start) > 20*time.Second {
					t.Errorf("test process was not killed promptly (%v)", time.Since(start))
				}
			case <-time.After(25 * time.Second):
				t.Fatal("runCmdSupervised did not return; test process was not killed")
			}
		})
	}
}
