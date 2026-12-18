// Command marker_ext is a minimal runner extension used by the e2e. It is
// built on the systemtest Go SDK: it injects MARKER=phase3 into the test env.
package main

import (
	"context"
	"fmt"
	"os"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/ext"
)

type marker struct{}

// Empty Consumes = always-on; must match the Bazel declaration.
func (marker) Describe(context.Context) (ext.Description, error) {
	return ext.Description{Name: "marker_ext"}, nil
}

func (marker) Pre(_ context.Context, fx *pb.FixtureDescription) (*pb.FixtureDescription, error) {
	return fx, nil
}

func (marker) Begin(context.Context, *ext.BeginArgs) (*ext.BeginResult, error) {
	return &ext.BeginResult{Env: map[string]string{"MARKER": "phase3"}}, nil
}

func (marker) End(context.Context, *ext.EndArgs) error { return nil }

func main() {
	if err := ext.ServeRunnerExt(marker{}); err != nil {
		fmt.Fprintln(os.Stderr, "marker_ext:", err)
		os.Exit(1)
	}
}
