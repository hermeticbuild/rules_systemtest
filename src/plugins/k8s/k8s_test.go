package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	appsv1 "k8s.io/api/apps/v1"
	authnv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	exk8s "github.com/hermeticbuild/rules_systemtest/src/extensions/k8s"
	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

const manifest = `
apiVersion: apps/v1
kind: Deployment
metadata:
  name: redis
  namespace: ignored-by-plugin
spec:
  replicas: 2
  selector:
    matchLabels: {app: redis}
  template:
    metadata:
      labels: {app: redis}
    spec:
      containers:
        - name: redis
          image: redis:7
          ports: [{containerPort: 6379}]
          readinessProbe:
            tcpSocket: {port: 6379}
---
# an empty document is skipped
---
apiVersion: v1
kind: Service
metadata:
  name: redis
spec:
  ports: [{port: 6379}]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: redis-reader
`

const endpointsJSON = `[{"name":"main","target":"svc/redis","remote_port":6379}]`

// harness wires a Plugin to fake clients and records every apply patch.
type harness struct {
	p       *Plugin
	core    *kubefake.Clientset
	dyn     *dynamicfake.FakeDynamicClient
	patches []clienttesting.PatchAction
}

func newHarness(t *testing.T, dynObjs ...runtime.Object) *harness {
	t.Helper()
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "StatefulSet"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Version: "v1", Kind: "Service"}, meta.RESTScopeNamespace)
	mapper.Add(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}, meta.RESTScopeRoot)

	h := &harness{core: kubefake.NewClientset(), dyn: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), dynObjs...)}
	// The fake tracker has no server-side-apply semantics worth testing
	// here (that needs a real API server), so record the patch and succeed.
	h.dyn.PrependReactor("patch", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		h.patches = append(h.patches, a.(clienttesting.PatchAction))
		return true, &unstructured.Unstructured{Object: map[string]any{}}, nil
	})
	h.p = &Plugin{NewClients: func([]byte) (*Clients, error) {
		return &Clients{Core: h.core, Dynamic: h.dyn, Mapper: mapper, RESTConfig: &rest.Config{
			Host: "https://example",
			// CertData/KeyData/BearerToken are the provisioning credential; they
			// must NOT leak into a minted kubeconfig (asserted in
			// TestIssueAccessCredentials).
			BearerToken: "PROVISIONING-TOKEN",
			TLSClientConfig: rest.TLSClientConfig{
				CAData:   []byte("CADATA"),
				CertData: []byte("PROVISIONING-CERT"),
				KeyData:  []byte("PROVISIONING-KEY"),
			},
		}}, nil
	}}
	return h
}

// testKubeconfig is a minimal valid single-context kubeconfig.
const testKubeconfig = `apiVersion: v1
kind: Config
current-context: ctx
clusters:
- name: cl
  cluster: {server: "https://example"}
users:
- name: usr
  user: {token: tok}
contexts:
- name: ctx
  context: {cluster: cl, user: usr}
`

// twoContextKubeconfig has contexts a and b, with current-context a.
const twoContextKubeconfig = `apiVersion: v1
kind: Config
current-context: a
clusters:
- name: cl-a
  cluster: {server: "https://a.example"}
- name: cl-b
  cluster: {server: "https://b.example"}
users:
- name: u-a
  user: {token: tok-a}
- name: u-b
  user: {token: tok-b}
contexts:
- name: a
  context: {cluster: cl-a, user: u-a}
- name: b
  context: {cluster: cl-b, user: u-b}
`

func TestMinifyKubeconfig(t *testing.T) {
	load := func(b []byte) *clientcmdapi.Config {
		t.Helper()
		cfg, err := clientcmd.Load(b)
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}

	out, err := minifyKubeconfig([]byte(twoContextKubeconfig), "b")
	if err != nil {
		t.Fatal(err)
	}
	cfg := load(out)
	if cfg.CurrentContext != "b" || len(cfg.Contexts) != 1 || len(cfg.Clusters) != 1 || len(cfg.AuthInfos) != 1 {
		t.Fatalf("not minified to b: %+v", cfg)
	}
	if cfg.Clusters["cl-b"] == nil || cfg.AuthInfos["u-b"] == nil {
		t.Errorf("wrong cluster/user kept: %+v", cfg)
	}
	if bytes.Contains(out, []byte("tok-a")) {
		t.Error("unselected user leaked")
	}

	// Empty context falls back to the file's current-context.
	out, err = minifyKubeconfig([]byte(twoContextKubeconfig), "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg := load(out); cfg.CurrentContext != "a" || len(cfg.Contexts) != 1 {
		t.Errorf("fallback to current-context failed: %+v", cfg)
	}

	if _, err := minifyKubeconfig([]byte(twoContextKubeconfig), "nope"); err == nil || !strings.Contains(err.Error(), `"nope"`) {
		t.Errorf("missing context error = %v, want it to name the context", err)
	}

	noCurrent := strings.Replace(twoContextKubeconfig, "current-context: a\n", "", 1)
	if _, err := minifyKubeconfig([]byte(noCurrent), ""); err == nil {
		t.Error("expected error with no context and no current-context")
	}
	if _, err := minifyKubeconfig([]byte(noCurrent), "b"); err != nil {
		t.Errorf("explicit context without current-context: %v", err)
	}
}

func createProfileConfig() []byte {
	b, err := json.Marshal(profileConfig{Kubeconfig: testKubeconfig})
	if err != nil {
		panic(err)
	}
	return b
}

func createReq() *pb.CreateRequest {
	in := map[string]*pb.Value{
		"manifest":  {Value: &pb.Value_Data{Data: []byte(manifest)}},
		"endpoints": {Value: &pb.Value_Str{Str: endpointsJSON}},
	}
	return &pb.CreateRequest{ImplId: ImplID, Inputs: in, ProfileConfig: createProfileConfig(), Metadata: &pb.CreationMetadata{FixtureId: "My_Fixture.123"}}
}

func TestCreateEphemeral(t *testing.T) {
	h := newHarness(t)
	resp, err := h.p.CreateFixture(context.Background(), createReq())
	if err != nil {
		t.Fatal(err)
	}
	inst, err := decodeInstance(resp.InstanceData)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(inst.Namespace, "st-my-fixture-123-") {
		t.Fatalf("namespace = %q", inst.Namespace)
	}
	ns, err := h.core.CoreV1().Namespaces().Get(context.Background(), inst.Namespace, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("namespace not created: %v", err)
	}
	wantLabels := map[string]string{
		"app.kubernetes.io/managed-by":                  "rules-systemtest",
		"rules-systemtest.hermeticbuild.com/fixture-id": "my-fixture-123",
	}
	if !reflect.DeepEqual(ns.Labels, wantLabels) {
		t.Errorf("namespace labels = %v, want %v", ns.Labels, wantLabels)
	}
	if got := ns.Annotations["rules-systemtest.hermeticbuild.com/fixture-id"]; got != "My_Fixture.123" {
		t.Errorf("fixture-id annotation = %q, want raw id", got)
	}

	// All three objects were applied via SSA; namespaced ones are forced into
	// the provisioning namespace, the cluster-scoped one is not.
	if len(h.patches) != 3 {
		t.Fatalf("got %d patches, want 3", len(h.patches))
	}
	for _, a := range h.patches {
		if a.GetPatchType() != types.ApplyPatchType {
			t.Errorf("patch type %v, want apply", a.GetPatchType())
		}
	}
	if got := h.patches[0].GetNamespace(); got != inst.Namespace {
		t.Errorf("deployment applied in %q, want %q", got, inst.Namespace)
	}
	if got := h.patches[2].GetNamespace(); got != "" {
		t.Errorf("clusterrole applied in namespace %q", got)
	}
	var applied map[string]any
	if err := json.Unmarshal(h.patches[0].GetPatch(), &applied); err != nil {
		t.Fatal(err)
	}
	if got := applied["metadata"].(map[string]any)["namespace"]; got != inst.Namespace {
		t.Errorf("manifest namespace in body = %v, want override to %q", got, inst.Namespace)
	}
	if len(inst.Objects) != 3 || inst.Objects[2].Namespaced {
		t.Errorf("objects = %+v", inst.Objects)
	}

	// The output blob must round-trip through the runner extension's parser.
	blob := resp.Outputs["tunnel"].GetSchemaBlob()
	if blob.GetSchemaId() != exk8s.SchemaID {
		t.Fatalf("schema id %q", blob.GetSchemaId())
	}
	tun, err := exk8s.ParseTunnel(blob.GetContents())
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(blob.GetContents(), []byte("kubeconfig")) || bytes.Contains(blob.GetContents(), []byte("KUBECONFIG")) {
		t.Errorf("tunnel blob leaks the provisioning kubeconfig: %s", blob.GetContents())
	}
	if tun.Namespace != inst.Namespace ||
		len(tun.Ports) != 1 || tun.Ports[0] != (exk8s.Port{Name: "main", Target: "svc/redis", RemotePort: 6379}) {
		t.Errorf("tunnel = %+v", tun)
	}
	if resp.IdleTimeoutSeconds <= 0 {
		t.Errorf("idle timeout = %d", resp.IdleTimeoutSeconds)
	}

	// The shared tunnel ServiceAccount, its Role and the binding exist in the
	// namespace, and the Role grants exactly the read + port-forward rules.
	ctx := context.Background()
	if _, err := h.core.CoreV1().ServiceAccounts(inst.Namespace).Get(ctx, tunnelAccountName, metav1.GetOptions{}); err != nil {
		t.Errorf("serviceaccount not created: %v", err)
	}
	role, err := h.core.RbacV1().Roles(inst.Namespace).Get(ctx, tunnelAccountName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("role not created: %v", err)
	}
	wantRules := []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{""}, Resources: []string{"pods/portforward"}, Verbs: []string{"create", "get"}},
		{APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"}},
		{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get", "list"}},
	}
	if !reflect.DeepEqual(role.Rules, wantRules) {
		t.Errorf("role rules = %+v, want %+v", role.Rules, wantRules)
	}
	rb, err := h.core.RbacV1().RoleBindings(inst.Namespace).Get(ctx, tunnelAccountName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("rolebinding not created: %v", err)
	}
	if rb.RoleRef.Kind != "Role" || rb.RoleRef.Name != tunnelAccountName ||
		len(rb.Subjects) != 1 || rb.Subjects[0].Kind != "ServiceAccount" || rb.Subjects[0].Name != tunnelAccountName || rb.Subjects[0].Namespace != inst.Namespace {
		t.Errorf("rolebinding = %+v", rb)
	}

	// A retried create adopts the existing namespace and access objects.
	if _, err := h.p.CreateFixture(ctx, createReq()); err != nil {
		t.Errorf("retried create: %v", err)
	}
}

func TestIssueAccessCredentials(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	var gotReq *authnv1.TokenRequest
	var gotName string
	h.core.PrependReactor("create", "serviceaccounts", func(a clienttesting.Action) (bool, runtime.Object, error) {
		ca, ok := a.(clienttesting.CreateActionImpl)
		if !ok || a.GetSubresource() != "token" {
			return false, nil, nil
		}
		gotName = ca.Name
		gotReq = ca.GetObject().(*authnv1.TokenRequest)
		return true, &authnv1.TokenRequest{Status: authnv1.TokenRequestStatus{Token: "minted-token"}}, nil
	})
	inst := &instance{Namespace: "st-x", Kubeconfig: "KC"}

	for _, tc := range []struct{ validity, want int64 }{{1200, 1200}, {0, 3600}, {5, 600}} {
		resp, err := h.p.IssueAccessCredentials(ctx, &pb.IssueAccessCredentialsRequest{
			ImplId: ImplID, InstanceData: instData(t, inst), ValiditySeconds: tc.validity,
		})
		if err != nil {
			t.Fatalf("validity %d: %v", tc.validity, err)
		}
		if gotName != tunnelAccountName || *gotReq.Spec.ExpirationSeconds != tc.want {
			t.Errorf("validity %d: token request for %q with expiration %d, want %q / %d", tc.validity, gotName, *gotReq.Spec.ExpirationSeconds, tunnelAccountName, tc.want)
		}
		kc := resp.Credentials[exk8s.CredentialKubeconfig].GetStr()
		if kc == "" {
			t.Fatalf("validity %d: no kubeconfig credential in %v", tc.validity, resp.Credentials)
		}
		rc, err := clientcmd.RESTConfigFromKubeConfig([]byte(kc))
		if err != nil {
			t.Fatalf("minted kubeconfig does not parse: %v\n%s", err, kc)
		}
		if rc.Host != "https://example" || rc.BearerToken != "minted-token" || string(rc.TLSClientConfig.CAData) != "CADATA" {
			t.Errorf("rest config host=%q token=%q ca=%q", rc.Host, rc.BearerToken, rc.TLSClientConfig.CAData)
		}
		// The provisioning client cert/key/token must never reach the client.
		if rc.TLSClientConfig.CertData != nil || rc.TLSClientConfig.KeyData != nil {
			t.Errorf("minted kubeconfig leaked a client cert/key: cert=%q key=%q", rc.TLSClientConfig.CertData, rc.TLSClientConfig.KeyData)
		}
		if rc.BearerToken == "PROVISIONING-TOKEN" {
			t.Error("minted kubeconfig leaked the provisioning bearer token")
		}
		cc, err := clientcmd.Load([]byte(kc))
		if err != nil {
			t.Fatal(err)
		}
		if got := cc.Contexts[cc.CurrentContext].Namespace; got != "st-x" {
			t.Errorf("default namespace = %q, want st-x", got)
		}
	}

	if _, err := h.p.ReleaseAccessCredentials(ctx, &pb.ReleaseAccessCredentialsRequest{ImplId: ImplID, InstanceData: instData(t, inst)}); err != nil {
		t.Errorf("release: %v", err)
	}
}

func TestIssueAccessCredentialsErrors(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.core.PrependReactor("create", "serviceaccounts", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "token" {
			return false, nil, nil
		}
		return true, nil, errors.New("boom")
	})
	_, err := h.p.IssueAccessCredentials(ctx, &pb.IssueAccessCredentialsRequest{ImplId: ImplID, InstanceData: instData(t, &instance{Namespace: "ns"})})
	if status.Code(err) != codes.Internal {
		t.Errorf("mint failure: got %v, want Internal", err)
	}
	_, err = h.p.IssueAccessCredentials(ctx, &pb.IssueAccessCredentialsRequest{ImplId: ImplID, InstanceData: []byte("{")})
	if status.Code(err) != codes.InvalidArgument {
		t.Errorf("bad instance data: got %v, want InvalidArgument", err)
	}
}

func TestCreateInvalid(t *testing.T) {
	for name, tc := range map[string]struct {
		mut  func(*pb.CreateRequest)
		want codes.Code
	}{
		"no manifest":  {func(r *pb.CreateRequest) { delete(r.Inputs, "manifest") }, codes.InvalidArgument},
		"no endpoints": {func(r *pb.CreateRequest) { delete(r.Inputs, "endpoints") }, codes.InvalidArgument},
		"unknown kind": {func(r *pb.CreateRequest) {
			r.Inputs["manifest"] = &pb.Value{Value: &pb.Value_Data{Data: []byte("apiVersion: v1\nkind: Nope\nmetadata: {name: x}\n")}}
		}, codes.Internal}, // resolved after the namespace is created; must still be torn down
		"no profile config":         {func(r *pb.CreateRequest) { r.ProfileConfig = nil }, codes.FailedPrecondition},
		"empty kubeconfig":          {func(r *pb.CreateRequest) { r.ProfileConfig = []byte(`{"kubeconfig":""}`) }, codes.FailedPrecondition},
		"profile config without kc": {func(r *pb.CreateRequest) { r.ProfileConfig = []byte(`{}`) }, codes.FailedPrecondition},
		"malformed profile config":  {func(r *pb.CreateRequest) { r.ProfileConfig = []byte(`{`) }, codes.FailedPrecondition},
		"unknown profile field":     {func(r *pb.CreateRequest) { r.ProfileConfig = []byte(`{"kubeconfig":"KC","extra":1}`) }, codes.FailedPrecondition},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			req := createReq()
			tc.mut(req)
			if _, err := h.p.CreateFixture(context.Background(), req); status.Code(err) != tc.want {
				t.Fatalf("got %v, want code %v", err, tc.want)
			}
			// A failed create must not leak the namespace.
			if l, _ := h.core.CoreV1().Namespaces().List(context.Background(), metav1.ListOptions{}); len(l.Items) != 0 {
				t.Errorf("leaked namespaces: %v", l.Items)
			}
		})
	}
}

func TestSanitizeLabelValue(t *testing.T) {
	valid := regexp.MustCompile(`^([A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?)?$`)
	for in, want := range map[string]string{
		"My_Fixture.123": "my-fixture-123",
		"--a--":          "a",
		"":               "",
		"---":            "",
		"日本語":            "",
		"日本a語":           "a",
	} {
		if got := sanitizeLabelValue(in); got != want {
			t.Errorf("sanitizeLabelValue(%q) = %q, want %q", in, got, want)
		}
	}
	// Truncation must not leave a trailing separator.
	for _, in := range []string{strings.Repeat("x", 200), strings.Repeat("a-", 100), strings.Repeat("a", 62) + "-b"} {
		got := sanitizeLabelValue(in)
		if len(got) > 63 || !valid.MatchString(got) || got == "" {
			t.Errorf("sanitizeLabelValue(%q) = %q: invalid label value", in, got)
		}
	}
}

func TestCreateEmptyFixtureIDOmitsLabel(t *testing.T) {
	h := newHarness(t)
	req := createReq()
	req.Metadata = &pb.CreationMetadata{FixtureId: "日本語", ClientId: "c1", Owner: "me"}
	resp, err := h.p.CreateFixture(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	inst, _ := decodeInstance(resp.InstanceData)
	ns, err := h.core.CoreV1().Namespaces().Get(context.Background(), inst.Namespace, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := ns.Labels["rules-systemtest.hermeticbuild.com/fixture-id"]; ok {
		t.Errorf("empty sanitized id must omit the label: %v", ns.Labels)
	}
	if ns.Labels["app.kubernetes.io/managed-by"] != "rules-systemtest" {
		t.Errorf("labels = %v", ns.Labels)
	}
	for k, want := range map[string]string{"fixture-id": "日本語", "client-id": "c1", "owner": "me"} {
		if got := ns.Annotations["rules-systemtest.hermeticbuild.com/"+k]; got != want {
			t.Errorf("annotation %s = %q, want %q", k, got, want)
		}
	}
}

func TestValidateManifest(t *testing.T) {
	deploy := func(containers string) string {
		return "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: d}\nspec:\n  template:\n    spec:\n      containers: " + containers + "\n"
	}
	const probe = `{readinessProbe: {tcpSocket: {port: 80}}}`
	for name, tc := range map[string]struct {
		yaml    string
		wantErr string // empty: must pass
	}{
		"valid manifest":            {yaml: manifest},
		"clusterip explicit":        {yaml: "apiVersion: v1\nkind: Service\nmetadata: {name: s}\nspec: {type: ClusterIP}\n"},
		"nodeport":                  {yaml: "apiVersion: v1\nkind: Service\nmetadata: {name: s}\nspec: {type: NodePort}\n", wantErr: "NodePort"},
		"loadbalancer":              {yaml: "apiVersion: v1\nkind: Service\nmetadata: {name: s}\nspec: {type: LoadBalancer}\n", wantErr: "LoadBalancer"},
		"externalname":              {yaml: "apiVersion: v1\nkind: Service\nmetadata: {name: s}\nspec: {type: ExternalName}\n", wantErr: "ExternalName"},
		"mistyped service type":     {yaml: "apiVersion: v1\nkind: Service\nmetadata: {name: s}\nspec: {type: [x]}\n", wantErr: "spec.type"},
		"deployment without probe":  {yaml: deploy(`[{name: app, image: x}]`), wantErr: `container "app"`},
		"one of two without probe":  {yaml: deploy(`[{name: a, ` + probe[1:] + `, {name: b}]`), wantErr: `container "b"`},
		"deployment with probe":     {yaml: deploy(`[{name: a, ` + probe[1:] + `]`)},
		"probe without handler":     {yaml: deploy(`[{name: a, readinessProbe: {initialDelaySeconds: 5}}]`), wantErr: "no handler"},
		"v1beta1 deployment gated":  {yaml: "apiVersion: apps/v1beta1\nkind: Deployment\nmetadata: {name: d}\nspec:\n  template:\n    spec:\n      containers: [{name: c}]\n", wantErr: `container "c"`},
		"no containers":             {yaml: deploy(`[]`), wantErr: "at least one container"},
		"mistyped containers":       {yaml: deploy(`foo`), wantErr: "spec.template.spec.containers"},
		"mistyped container":        {yaml: deploy(`[foo]`), wantErr: "not an object"},
		"statefulset without probe": {yaml: "apiVersion: apps/v1\nkind: StatefulSet\nmetadata: {name: s}\nspec:\n  template:\n    spec:\n      containers: [{name: c}]\n", wantErr: `StatefulSet "s"`},
		"pod without probe":         {yaml: "apiVersion: v1\nkind: Pod\nmetadata: {name: p}\nspec:\n  containers: [{name: c}]\n", wantErr: `Pod "p"`},
		"pod with probe":            {yaml: "apiVersion: v1\nkind: Pod\nmetadata: {name: p}\nspec:\n  containers: [{name: c, readinessProbe: {exec: {command: [true]}}}]\n"},
		"initcontainers exempt":     {yaml: "apiVersion: v1\nkind: Pod\nmetadata: {name: p}\nspec:\n  initContainers: [{name: i}]\n  containers: [{name: c, readinessProbe: {exec: {command: [true]}}}]\n"},
		"other kinds pass":          {yaml: "apiVersion: batch/v1\nkind: Job\nmetadata: {name: j}\nspec:\n  template:\n    spec:\n      containers: [{name: c}]\n"},
	} {
		t.Run(name, func(t *testing.T) {
			objs, err := decodeManifest([]byte(tc.yaml))
			if err != nil {
				t.Fatal(err)
			}
			err = validateManifest(objs)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

// A manifest that fails validation is a client error and must not touch the
// cluster at all.
func TestCreateRejectsInvalidManifest(t *testing.T) {
	h := newHarness(t)
	req := createReq()
	req.Inputs["manifest"] = &pb.Value{Value: &pb.Value_Data{Data: []byte("apiVersion: v1\nkind: Service\nmetadata: {name: s}\nspec: {type: NodePort}\n")}}
	_, err := h.p.CreateFixture(context.Background(), req)
	if status.Code(err) != codes.InvalidArgument {
		t.Fatalf("code = %v (%v), want InvalidArgument", status.Code(err), err)
	}
	if l, _ := h.core.CoreV1().Namespaces().List(context.Background(), metav1.ListOptions{}); len(l.Items) != 0 || len(h.patches) != 0 {
		t.Errorf("cluster touched: namespaces=%v patches=%d", l.Items, len(h.patches))
	}
}

func TestParseEndpoints(t *testing.T) {
	bad := []string{
		``, `[]`, `{}`, `[{"name":"","target":"svc/a","remote_port":1}]`,
		`[{"name":"a","target":"svc/a","remote_port":0}]`,
		`[{"name":"a","target":"svc/a","remote_port":65536}]`,
		`[{"name":"a","target":"deploy/a","remote_port":1}]`,
		`[{"name":"a","target":"svc","remote_port":1}]`,
		`[{"name":"a","target":"svc/a/b","remote_port":1}]`,
		`[{"name":"a","target":"svc/a","remote_port":1},{"name":"a","target":"pod/b","remote_port":2}]`,
		`[{"name":"a","target":"svc/a","remote_port":1,"extra":true}]`,
	}
	for _, s := range bad {
		if _, err := parseEndpoints(s); err == nil {
			t.Errorf("parseEndpoints(%q): want error", s)
		}
	}
	got, err := parseEndpoints(`[{"name":"a","target":"service/a","remote_port":1},{"name":"b","target":"pod/b","remote_port":65535}]`)
	if err != nil || len(got) != 2 {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestEphemeralNamespace(t *testing.T) {
	label := regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	ids := []string{"", "abc", "A_B.c", "---", strings.Repeat("x", 200), strings.Repeat("a-", 100), "日本語"}
	seen := map[string]string{}
	for _, id := range ids {
		ns := ephemeralNamespace(id)
		if len(ns) > 63 || !label.MatchString(ns) {
			t.Errorf("ephemeralNamespace(%q) = %q: not a DNS-1123 label", id, ns)
		}
		if prev, ok := seen[ns]; ok {
			t.Errorf("collision: %q and %q -> %q", prev, id, ns)
		}
		seen[ns] = id
	}
	if ephemeralNamespace("x") != ephemeralNamespace("x") {
		t.Error("not deterministic")
	}
}

// TestTunnelSchemaMatchesStruct guards against tunnelSchema drifting from the
// exk8s.Tunnel / exk8s.Port structs it describes: it fails if either side adds
// or drops a field. (It checks the property set, not per-field types.)
func TestTunnelSchemaMatchesStruct(t *testing.T) {
	var doc map[string]any
	if err := json.Unmarshal([]byte(tunnelSchema), &doc); err != nil {
		t.Fatal(err)
	}
	if got, want := schemaProps(t, doc), jsonFieldNames(exk8s.Tunnel{}); !slices.Equal(got, want) {
		t.Errorf("tunnel schema properties %v, struct fields %v", got, want)
	}
	items := doc["properties"].(map[string]any)["ports"].(map[string]any)["items"].(map[string]any)
	if got, want := schemaProps(t, items), jsonFieldNames(exk8s.Port{}); !slices.Equal(got, want) {
		t.Errorf("port schema properties %v, struct fields %v", got, want)
	}
}

func jsonFieldNames(v any) []string {
	t := reflect.TypeOf(v)
	var names []string
	for i := 0; i < t.NumField(); i++ {
		name := strings.Split(t.Field(i).Tag.Get("json"), ",")[0]
		if name == "" || name == "-" {
			continue
		}
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func schemaProps(t *testing.T, obj map[string]any) []string {
	t.Helper()
	props, ok := obj["properties"].(map[string]any)
	if !ok {
		t.Fatalf("no properties in %v", obj)
	}
	var names []string
	for k := range props {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func instData(t *testing.T, inst *instance) []byte {
	t.Helper()
	b, err := json.Marshal(inst)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func int32p(i int32) *int32 { return &i }

func info(t *testing.T, h *harness, inst *instance) *pb.GetFixtureInfoResponse {
	t.Helper()
	r, err := h.p.GetFixtureInfo(context.Background(), &pb.GetFixtureInfoRequest{ImplId: ImplID, InstanceData: instData(t, inst)})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestGetFixtureInfoDeployment(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.core.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}, metav1.CreateOptions{})
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: "ns", Generation: 2},
		Spec:       appsv1.DeploymentSpec{Replicas: int32p(2)},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 1, ReadyReplicas: 2},
	}
	h.core.AppsV1().Deployments("ns").Create(ctx, dep, metav1.CreateOptions{})
	inst := &instance{
		Namespace: "ns", Kubeconfig: "KC", Endpoints: []exk8s.Port{{Name: "main", Target: "svc/redis", RemotePort: 6379}},
		Objects: []object{{Group: "apps", Version: "v1", Resource: "deployments", Namespace: "ns", Name: "redis", Namespaced: true}},
	}

	// Generation not yet observed.
	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_STARTING || len(r.Messages) == 0 || len(r.Outputs) != 0 {
		t.Fatalf("stale generation: %v", r)
	}
	// Observed but not enough ready replicas.
	dep.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, ReadyReplicas: 1}
	h.core.AppsV1().Deployments("ns").Update(ctx, dep, metav1.UpdateOptions{})
	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_STARTING {
		t.Fatalf("1/2 ready: %v", r)
	}
	// Ready: outputs are emitted.
	dep.Status.ReadyReplicas = 2
	h.core.AppsV1().Deployments("ns").Update(ctx, dep, metav1.UpdateOptions{})
	r := info(t, h, inst)
	if r.Status != pb.InstanceStatus_INSTANCE_RUNNING {
		t.Fatalf("ready: %v", r)
	}
	if _, err := exk8s.ParseTunnel(r.Outputs["tunnel"].GetSchemaBlob().GetContents()); err != nil {
		t.Errorf("tunnel output: %v", err)
	}
	// Progress deadline exceeded is a hard error.
	dep.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Reason: "ProgressDeadlineExceeded"}}
	h.core.AppsV1().Deployments("ns").Update(ctx, dep, metav1.UpdateOptions{})
	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_ERROR {
		t.Fatalf("deadline: %v", r)
	}
}

func TestGetFixtureInfoStatefulSet(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.core.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}, metav1.CreateOptions{})
	ss := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "ns"}} // replicas default 1
	h.core.AppsV1().StatefulSets("ns").Create(ctx, ss, metav1.CreateOptions{})
	inst := &instance{Namespace: "ns", Kubeconfig: "KC", Endpoints: []exk8s.Port{{Name: "a", Target: "svc/db", RemotePort: 1}},
		Objects: []object{{Group: "apps", Version: "v1", Resource: "statefulsets", Namespace: "ns", Name: "db", Namespaced: true}}}
	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_STARTING {
		t.Fatalf("not ready: %v", r)
	}
	ss.Status.ReadyReplicas = 1
	h.core.AppsV1().StatefulSets("ns").Update(ctx, ss, metav1.UpdateOptions{})
	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_RUNNING {
		t.Fatalf("ready: %v", r)
	}
}

func TestGetFixtureInfoPodFallbackAndGone(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	inst := &instance{Namespace: "ns", Kubeconfig: "KC", Endpoints: []exk8s.Port{{Name: "a", Target: "pod/p", RemotePort: 1}},
		Objects: []object{{Group: "", Version: "v1", Resource: "pods", Namespace: "ns", Name: "p", Namespaced: true}}}

	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_DEFUNCT {
		t.Fatalf("missing namespace: %v", r)
	}
	h.core.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "ns"}}, metav1.CreateOptions{})
	// An unrelated Ready pod in the namespace must NOT satisfy readiness: only
	// the applied pod "p" counts, and it does not exist yet.
	other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "ns"},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}}}
	h.core.CoreV1().Pods("ns").Create(ctx, other, metav1.CreateOptions{})
	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_STARTING {
		t.Fatalf("applied pod absent: %v", r)
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p", Namespace: "ns"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	h.core.CoreV1().Pods("ns").Create(ctx, pod, metav1.CreateOptions{})
	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_STARTING {
		t.Fatalf("pod not ready: %v", r)
	}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	h.core.CoreV1().Pods("ns").Update(ctx, pod, metav1.UpdateOptions{})
	if r := info(t, h, inst); r.Status != pb.InstanceStatus_INSTANCE_RUNNING {
		t.Fatalf("pod ready: %v", r)
	}
}

func clusterRoleObj(name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("rbac.authorization.k8s.io/v1")
	u.SetKind("ClusterRole")
	u.SetName(name)
	return u
}

func TestDestroy(t *testing.T) {
	// A cluster-scoped object exists and must be deleted individually; the
	// namespaced Deployment is reclaimed by deleting the namespace.
	h := newHarness(t, clusterRoleObj("redis-reader"))
	ctx := context.Background()
	h.core.CoreV1().Namespaces().Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "st-x"}}, metav1.CreateOptions{})
	inst := &instance{Namespace: "st-x", Kubeconfig: "KC", Objects: []object{
		{Group: "apps", Version: "v1", Resource: "deployments", Namespace: "st-x", Name: "redis", Namespaced: true},
		{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles", Name: "redis-reader", Namespaced: false},
	}}
	if _, err := h.p.DestroyFixture(ctx, &pb.DestroyRequest{ImplId: ImplID, InstanceData: instData(t, inst)}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.core.CoreV1().Namespaces().Get(ctx, "st-x", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("namespace should be deleted, err=%v", err)
	}
	crGVR := schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}
	if _, err := h.dyn.Resource(crGVR).Get(ctx, "redis-reader", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Errorf("clusterrole should be deleted individually, err=%v", err)
	}
	// Idempotent: a second destroy tolerates everything being gone.
	if _, err := h.p.DestroyFixture(ctx, &pb.DestroyRequest{ImplId: ImplID, InstanceData: instData(t, inst)}); err != nil {
		t.Fatalf("second destroy: %v", err)
	}
}

func TestDescribe(t *testing.T) {
	p := New()
	d, err := p.DescribePlugin(context.Background(), &pb.Empty{})
	if err != nil || len(d.Responses) != 1 || d.Responses[0].ImplId != ImplID {
		t.Fatalf("describe: %v, %v", d, err)
	}
	var sc map[string]any
	if err := json.Unmarshal([]byte(d.Responses[0].Schemas[exk8s.SchemaID]), &sc); err != nil {
		t.Errorf("schema is not valid JSON: %v", err)
	}
}
