package k8s

// Live integration test against a real cluster. Skipped unless
// SYSTEMTEST_K8S_KUBECONFIG points at a kubeconfig. It exercises the paths the
// unit tests cannot with fakes: server-side apply + discovery/RESTMapper,
// readiness polling to RUNNING, the extension's SPDY port-forward through the
// API server, and teardown. Run it unsandboxed (it needs host network and the
// kubeconfig file):
//
//	bazel test //plugins/k8s:k8s_integration_test \
//	  --test_env=SYSTEMTEST_K8S_KUBECONFIG=/tmp/kind.kubeconfig \
//	  --test_output=all --nocache_test_results

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"testing"
	"time"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"

	exk8s "github.com/hermeticbuild/rules_systemtest/src/extensions/k8s"
)

const nginxManifest = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx
spec:
  replicas: 1
  selector:
    matchLabels: {app: nginx}
  template:
    metadata:
      labels: {app: nginx}
    spec:
      containers:
        - name: nginx
          image: nginx:alpine
          ports:
            - containerPort: 80
          readinessProbe:
            httpGet: {path: /, port: 80}
---
apiVersion: v1
kind: Service
metadata:
  name: nginx
spec:
  selector: {app: nginx}
  ports:
    - port: 80
      targetPort: 80
`

func TestIntegrationProvisionAndForward(t *testing.T) {
	kcPath := os.Getenv("SYSTEMTEST_K8S_KUBECONFIG")
	if kcPath == "" {
		t.Skip("set SYSTEMTEST_K8S_KUBECONFIG to run the live cluster test")
	}
	kc, err := os.ReadFile(kcPath)
	if err != nil {
		t.Fatal(err)
	}

	profileCfg, err := json.Marshal(profileConfig{Kubeconfig: string(kc)})
	if err != nil {
		t.Fatal(err)
	}

	p := New()
	ctx := context.Background()
	create, err := p.CreateFixture(ctx, &pb.CreateRequest{
		ImplId: ImplID,
		Inputs: map[string]*pb.Value{
			"manifest":  {Value: &pb.Value_Data{Data: []byte(nginxManifest)}},
			"endpoints": {Value: &pb.Value_Str{Str: `[{"name":"http","target":"svc/nginx","remote_port":80}]`}},
		},
		ProfileConfig: profileCfg,
		Metadata:      &pb.CreationMetadata{FixtureId: "integration-nginx"},
	})
	if err != nil {
		t.Fatalf("CreateFixture: %v", err)
	}
	t.Cleanup(func() {
		if _, err := p.DestroyFixture(ctx, &pb.DestroyRequest{ImplId: ImplID, InstanceData: create.InstanceData}); err != nil {
			t.Errorf("DestroyFixture: %v", err)
		}
	})
	inst, _ := decodeInstance(create.InstanceData)
	t.Logf("provisioned in namespace %q", inst.Namespace)

	// Poll GetFixtureInfo until RUNNING (bounded by image pull + rollout).
	var last *pb.GetFixtureInfoResponse
	deadline := time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) {
		last, err = p.GetFixtureInfo(ctx, &pb.GetFixtureInfoRequest{ImplId: ImplID, InstanceData: create.InstanceData})
		if err != nil {
			t.Fatalf("GetFixtureInfo: %v", err)
		}
		if last.Status == pb.InstanceStatus_INSTANCE_RUNNING {
			break
		}
		if last.Status == pb.InstanceStatus_INSTANCE_ERROR {
			t.Fatalf("fixture errored: %v", last.Messages)
		}
		time.Sleep(2 * time.Second)
	}
	if last.Status != pb.InstanceStatus_INSTANCE_RUNNING {
		t.Fatalf("never reached RUNNING: status=%v msgs=%v", last.Status, last.Messages)
	}

	// Mint the scoped kubeconfig (real SA/RBAC/TokenRequest), then port-forward
	// to the service with it via the runner extension and GET it.
	creds, err := p.IssueAccessCredentials(ctx, &pb.IssueAccessCredentialsRequest{ImplId: ImplID, InstanceData: create.InstanceData, ValiditySeconds: 1200})
	if err != nil {
		t.Fatalf("IssueAccessCredentials: %v", err)
	}
	minted := creds.GetCredentials()[exk8s.CredentialKubeconfig].GetStr()
	if minted == "" {
		t.Fatalf("no %q credential in %v", exk8s.CredentialKubeconfig, creds.GetCredentials())
	}
	tun, err := exk8s.ParseTunnel(last.Outputs[tunnelOutput].GetSchemaBlob().GetContents())
	if err != nil {
		t.Fatalf("ParseTunnel: %v", err)
	}
	var mgr exk8s.Manager
	eps, err := mgr.Forward("nginx", []byte(minted), tun)
	if err != nil {
		t.Fatalf("Forward: %v", err)
	}
	t.Cleanup(mgr.Close)
	if len(eps) != 1 {
		t.Fatalf("endpoints = %v", eps)
	}
	url := fmt.Sprintf("http://%s:%d/", eps[0].GetHost(), eps[0].GetPort())
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d, body %q", url, resp.StatusCode, body)
	}
	t.Logf("forwarded GET %s -> %d (%d bytes)", url, resp.StatusCode, len(body))
}
