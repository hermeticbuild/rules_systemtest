// Command k8s is a runner extension that exposes in-cluster services of a
// fixture via in-process client-go port-forwards. It consumes
// systemtest.k8s_tunnel/v1.
//
//	k8s serve-runner-ext
package main

import (
	"context"
	"fmt"
	"os"
	"sort"

	"github.com/hermeticbuild/rules_systemtest/src/extensions/k8s"
	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/ext"
)

type extension struct {
	m *k8s.Manager
	// outputsDir is remembered from Begin; End does not receive it.
	outputsDir string
}

func (*extension) Describe(context.Context) (ext.Description, error) {
	return ext.Description{Name: "k8s", Version: "v1", Consumes: []string{k8s.SchemaID}}, nil
}

func (*extension) Pre(_ context.Context, fx *pb.FixtureDescription) (*pb.FixtureDescription, error) {
	return fx, nil
}

func (e *extension) Begin(_ context.Context, a *ext.BeginArgs) (*ext.BeginResult, error) {
	e.outputsDir = a.UndeclaredOutputsDir
	res := &ext.BeginResult{}
	for _, lease := range a.Leases {
		keys := make([]string, 0, len(lease.GetOutputs()))
		for k := range lease.GetOutputs() {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		kubeconfig := lease.GetCredentials()[k8s.CredentialKubeconfig].GetStr()
		for _, k := range keys {
			blob := lease.GetOutputs()[k].GetSchemaBlob()
			if blob == nil || blob.GetSchemaId() != k8s.SchemaID {
				continue
			}
			if kubeconfig == "" {
				e.m.Close()
				return nil, fmt.Errorf("fixture %q output %q: lease has no %q credential", lease.GetFixtureName(), k, k8s.CredentialKubeconfig)
			}
			t, err := k8s.ParseTunnel(blob.GetContents())
			if err != nil {
				e.m.Close()
				return nil, fmt.Errorf("fixture %q output %q: %w", lease.GetFixtureName(), k, err)
			}
			eps, err := e.m.Forward(lease.GetFixtureName(), []byte(kubeconfig), t)
			if err != nil {
				e.m.Close()
				return nil, err
			}
			res.Endpoints = append(res.Endpoints, eps...)
		}
	}
	return res, nil
}

func (e *extension) End(ctx context.Context, a *ext.EndArgs) error {
	defer e.m.Close()
	if a.Collect {
		e.m.CollectLogs(ctx, e.outputsDir) // bounded, best-effort
	}
	return nil
}

func main() {
	if len(os.Args) < 2 || os.Args[1] != "serve-runner-ext" {
		fmt.Fprintln(os.Stderr, "usage: k8s serve-runner-ext")
		os.Exit(2)
	}
	if err := ext.ServeRunnerExt(&extension{m: &k8s.Manager{}}); err != nil {
		fmt.Fprintln(os.Stderr, "k8s:", err)
		os.Exit(1)
	}
}
