// Command k8s is the Kubernetes backend plugin: a CoordinatorPlugin gRPC
// server the coordinator spawns as `k8s --socket <path>`.
//
// It is backend-only: the k8s runner extension is a separate binary
// (//extensions/k8s/cmd).
package main

import (
	"fmt"
	"os"

	"github.com/hermeticbuild/rules_systemtest/src/plugins/k8s"
	"github.com/hermeticbuild/rules_systemtest/src/sdk/go/systemtest/backend"
)

func main() {
	m, err := backend.ParseMode(os.Args[1:])
	if err == nil && m.RunnerExt {
		err = fmt.Errorf("serve-runner-ext is not supported; use //extensions/k8s/cmd")
	}
	if err == nil {
		err = backend.Serve(k8s.New(), m.Socket)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "k8s plugin:", err)
		os.Exit(1)
	}
}
