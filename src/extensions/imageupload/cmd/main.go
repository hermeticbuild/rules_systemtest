// Command imageupload is a runner extension that pushes a fixture's OCI image
// inputs to the configured registry and rewrites them to digest-pinned refs.
//
//	imageupload serve-runner-ext [--registry-config=<rlocation of registry.json>]
package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/bazelbuild/rules_go/go/runfiles"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/remote"

	"github.com/hermeticbuild/rules_systemtest/src/extensions/imageupload"
	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/ext"
)

type extension struct {
	configRlocation string
}

// Empty Consumes = always-on; must match the Bazel declaration.
func (extension) Describe(context.Context) (ext.Description, error) {
	return ext.Description{Name: "imageupload", Version: "v1"}, nil
}

func (e extension) Pre(ctx context.Context, fx *pb.FixtureDescription) (*pb.FixtureDescription, error) {
	if len(fx.GetImageInputs()) == 0 {
		return fx, nil
	}
	var cfg *imageupload.Config
	if e.configRlocation != "" {
		path, err := runfiles.Rlocation(e.configRlocation)
		if err != nil {
			return nil, fmt.Errorf("imageupload: resolving registry config %q: %w", e.configRlocation, err)
		}
		if cfg, err = imageupload.LoadConfig(path); err != nil {
			return nil, fmt.Errorf("imageupload: %w", err)
		}
	}
	u := &imageupload.Uploader{
		Config:        cfg,
		Resolve:       runfiles.Rlocation,
		RemoteOptions: []remote.Option{remote.WithAuthFromKeychain(authn.DefaultKeychain)},
	}
	return u.Push(ctx, fx)
}

func (extension) Begin(context.Context, *ext.BeginArgs) (*ext.BeginResult, error) {
	return &ext.BeginResult{}, nil
}

func (extension) End(context.Context, *ext.EndArgs) error { return nil }

func main() {
	if len(os.Args) < 2 || os.Args[1] != "serve-runner-ext" {
		fmt.Fprintln(os.Stderr, "usage: imageupload serve-runner-ext [--registry-config=<rlocation>]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("serve-runner-ext", flag.ExitOnError)
	cfg := fs.String("registry-config", "", "rlocation path of registry.json")
	_ = fs.Parse(os.Args[2:])
	if err := ext.ServeRunnerExt(extension{configRlocation: *cfg}); err != nil {
		fmt.Fprintln(os.Stderr, "imageupload:", err)
		os.Exit(1)
	}
}
