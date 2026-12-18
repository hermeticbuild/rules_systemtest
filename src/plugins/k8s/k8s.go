// Package k8s is the Kubernetes backend (coordinator-side) plugin. It
// provisions a fixture by creating a fresh namespace, server-side-applying a
// manifest into it, reporting readiness from the applied workloads, and
// emitting a systemtest.k8s_tunnel/v1 blob that the k8s runner extension
// (//extensions/k8s) uses to port-forward to the declared services. The blob
// carries no credentials: IssueAccessCredentials mints a short-lived kubeconfig
// per lease, scoped to the fixture namespace. On
// teardown the namespace (and any cluster-scoped objects the manifest added)
// is deleted.
//
// Every instance gets its own freshly-created namespace; the client cannot
// choose it.
//
// Fixture inputs:
//
//	manifest   (file)   a (multi-document) YAML/JSON manifest to apply
//	endpoints  (string) JSON [{"name","target","remote_port"}, ...]: the
//	                    services/ports exposed to the test
//
// Cluster access used to provision is not a fixture input: it is operator
// configuration, delivered as CreateRequest.profile_config (JSON
// {"kubeconfig": "<kubeconfig file contents>", "context": "<optional name>"};
// see parseProfileConfig).
//
// This file holds the CoordinatorPlugin (gRPC) implementation; the cluster
// operations it calls (namespace creation, manifest apply, readiness,
// teardown) live in cluster.go.
//
// TODO(creds): the provisioning kubeconfig comes from the operator-provided
// CreateRequest.profile_config, so it is not referenced from the BUILD file or
// the fixture fingerprint, and only the selected context is kept (minified).
// Residual: that minified kubeconfig is still stashed in instance_data
// (coordinator-side state, not client-visible) so GetFixtureInfo,
// DestroyFixture and IssueAccessCredentials can rebuild clients, since those
// requests do not carry profile_config. Fully removing it would mean threading
// profile_config into those RPCs (proto + coordinator) so nothing is persisted.
//
// TODO(readiness): readiness only understands Deployments, StatefulSets and,
// failing those, bare pods. Jobs, DaemonSets, CRDs and custom resources are not
// waited on (a CR applied right after its CRD may also race the CRD becoming
// Established).
package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	authnv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"

	exk8s "github.com/hermeticbuild/rules_systemtest/src/extensions/k8s"
	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

const (
	// ImplID is the fixture-kind id this plugin serves.
	ImplID = "@rules_systemtest//fixtures:k8s"

	fieldManager = "rules-systemtest"

	// Namespace label/annotation keys. No prior convention existed in the
	// repo, so this uses the standard managed-by label plus a DNS-subdomain
	// prefix for our own keys.
	labelPrefix    = "rules-systemtest.hermeticbuild.com/"
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "rules-systemtest"

	// tunnelOutput is the key of the tunnel blob in the outputs map.
	tunnelOutput = "tunnel"
	// defaultIdleTimeoutSeconds is how long an unleased fixture lingers.
	defaultIdleTimeoutSeconds = 600

	// Bounds for the minted token's lifetime. The API server rejects
	// TokenRequests under 10 minutes.
	defaultTokenSeconds = 3600
	minTokenSeconds     = 600
)

// tunnelSchema is the JSON Schema for systemtest.k8s_tunnel/v1. Its property
// set is kept in step with exk8s.Tunnel / exk8s.Port by
// TestTunnelSchemaMatchesStruct, which fails if either side adds or drops a
// field.
const tunnelSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "title": "systemtest.k8s_tunnel/v1",
  "type": "object",
  "additionalProperties": false,
  "required": ["namespace", "ports"],
  "properties": {
    "namespace": {"type": "string"},
    "ports": {
      "type": "array",
      "minItems": 1,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "required": ["name", "target", "remote_port"],
        "properties": {
          "name": {"type": "string", "minLength": 1},
          "target": {"type": "string", "pattern": "^(pod|po|pods|svc|service|services)/[^/]+$"},
          "remote_port": {"type": "integer", "minimum": 1, "maximum": 65535}
        }
      }
    }
  }
}`

// Plugin implements pb.CoordinatorPluginServer for the k8s fixture type.
type Plugin struct {
	pb.UnimplementedCoordinatorPluginServer
	// NewClients builds the cluster clients; tests replace it.
	NewClients ClientFactory
}

// New returns a Plugin that talks to real clusters.
func New() *Plugin { return &Plugin{NewClients: NewClients} }

// instance is the state stashed in instance_data (JSON) so GetFixtureInfo and
// DestroyFixture are stateless.
type instance struct {
	Namespace  string       `json:"namespace"`
	Objects    []object     `json:"objects"`
	Kubeconfig string       `json:"kubeconfig"`
	Endpoints  []exk8s.Port `json:"endpoints"`
}

func (p *Plugin) DescribePlugin(context.Context, *pb.Empty) (*pb.DescribeResponses, error) {
	return &pb.DescribeResponses{Responses: []*pb.DescribeResponse{{
		ImplId:  ImplID,
		Version: "0.0.1",
		Schemas: map[string]string{exk8s.SchemaID: tunnelSchema},
	}}}, nil
}

func (p *Plugin) GetResourcePool(context.Context, *pb.CreateRequest) (*pb.ResourcePool, error) {
	return &pb.ResourcePool{PoolId: "k8s"}, nil
}

func (p *Plugin) GetResourceRequests(context.Context, *pb.CreateRequest) (*pb.ResourceRequests, error) {
	return &pb.ResourceRequests{}, nil
}

func (p *Plugin) CreateFixture(ctx context.Context, req *pb.CreateRequest) (*pb.CreateResponse, error) {
	manifest, endpoints, err := parseInputs(req.GetInputs())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	pc, err := parseProfileConfig(req.GetProfileConfig())
	if err != nil {
		return nil, err
	}
	// The raw kubeconfig (possibly a whole ~/.kube/config) only transits
	// profile_config; only the selected context is used and persisted.
	kubeconfig, err := minifyKubeconfig([]byte(pc.Kubeconfig), pc.Context)
	if err != nil {
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	objs, err := decodeManifest(manifest)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := validateManifest(objs); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cl, err := p.NewClients(kubeconfig)
	if err != nil {
		// The kubeconfig is operator-sourced (profile_config), so a bad one is a
		// profile misconfiguration, not a client error.
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}

	inst := &instance{
		Namespace:  ephemeralNamespace(req.GetMetadata().GetFixtureId()),
		Kubeconfig: string(kubeconfig),
		Endpoints:  endpoints,
	}
	if err := createNamespace(ctx, cl, inst.Namespace, req.GetMetadata()); err != nil {
		return nil, status.Errorf(codes.Internal, "creating namespace %q: %v", inst.Namespace, err)
	}
	if err := createTunnelAccess(ctx, cl, inst.Namespace); err != nil {
		destroy(context.WithoutCancel(ctx), cl, inst)
		return nil, status.Errorf(codes.Internal, "creating tunnel access in %q: %v", inst.Namespace, err)
	}

	for _, u := range objs {
		o, err := apply(ctx, cl, inst.Namespace, u)
		if err != nil {
			// Nothing will call DestroyFixture for a failed create; don't leak.
			destroy(context.WithoutCancel(ctx), cl, inst)
			return nil, status.Error(codes.Internal, err.Error())
		}
		inst.Objects = append(inst.Objects, o)
	}

	data, err := json.Marshal(inst)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "encoding instance data: %v", err)
	}
	outputs, err := tunnelOutputs(inst)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.CreateResponse{
		InstanceData:       data,
		Outputs:            outputs,
		IdleTimeoutSeconds: defaultIdleTimeoutSeconds,
	}, nil
}

func (p *Plugin) GetFixtureInfo(ctx context.Context, req *pb.GetFixtureInfoRequest) (*pb.GetFixtureInfoResponse, error) {
	inst, err := decodeInstance(req.GetInstanceData())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cl, err := p.NewClients([]byte(inst.Kubeconfig))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "rebuilding clients: %v", err)
	}
	st, msgs := readiness(ctx, cl, inst)
	resp := &pb.GetFixtureInfoResponse{Status: st, Messages: msgs}
	if st == pb.InstanceStatus_INSTANCE_RUNNING {
		if resp.Outputs, err = tunnelOutputs(inst); err != nil {
			return nil, status.Error(codes.Internal, err.Error())
		}
	}
	return resp, nil
}

func (p *Plugin) DestroyFixture(ctx context.Context, req *pb.DestroyRequest) (*pb.DestroyResponse, error) {
	inst, err := decodeInstance(req.GetInstanceData())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cl, err := p.NewClients([]byte(inst.Kubeconfig))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "rebuilding clients: %v", err)
	}
	if err := destroy(ctx, cl, inst); err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.DestroyResponse{}, nil
}

// IssueAccessCredentials mints a short-lived token for the namespace's shared
// tunnel ServiceAccount and returns it as a kubeconfig (server and CA from the
// provisioning config, so the client never sees the provisioning credential).
func (p *Plugin) IssueAccessCredentials(ctx context.Context, req *pb.IssueAccessCredentialsRequest) (*pb.IssueAccessCredentialsResponse, error) {
	inst, err := decodeInstance(req.GetInstanceData())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	cl, err := p.NewClients([]byte(inst.Kubeconfig))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "rebuilding clients: %v", err)
	}
	secs := req.GetValiditySeconds()
	if secs == 0 {
		secs = defaultTokenSeconds
	}
	secs = max(secs, minTokenSeconds)
	tr, err := cl.Core.CoreV1().ServiceAccounts(inst.Namespace).CreateToken(ctx, tunnelAccountName,
		&authnv1.TokenRequest{Spec: authnv1.TokenRequestSpec{ExpirationSeconds: &secs}}, metav1.CreateOptions{})
	if err != nil {
		return nil, status.Errorf(codes.Internal, "minting token for serviceaccount %s/%s: %v", inst.Namespace, tunnelAccountName, err)
	}
	kc, err := scopedKubeconfig(cl.RESTConfig, inst.Namespace, tr.Status.Token)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	return &pb.IssueAccessCredentialsResponse{Credentials: map[string]*pb.Value{
		exk8s.CredentialKubeconfig: {Value: &pb.Value_Str{Str: string(kc)}},
	}}, nil
}

// ReleaseAccessCredentials has nothing to do: the ServiceAccount is shared and
// goes away with the namespace, and the token expires on its own.
func (p *Plugin) ReleaseAccessCredentials(context.Context, *pb.ReleaseAccessCredentialsRequest) (*pb.Empty, error) {
	return &pb.Empty{}, nil
}

// scopedKubeconfig serializes a kubeconfig that reaches the provisioning
// cluster (server and CA taken from rc) as token, defaulting to namespace ns.
func scopedKubeconfig(rc *rest.Config, ns, token string) ([]byte, error) {
	if rc == nil || rc.Host == "" {
		return nil, errors.New("provisioning config has no server URL")
	}
	if token == "" {
		return nil, errors.New("token request returned no token")
	}
	const name = "systemtest"
	cfg := clientcmdapi.NewConfig()
	cluster := &clientcmdapi.Cluster{Server: rc.Host}
	// The minted kubeconfig is used by the runner, a different process/host, so
	// the cluster CA must be embedded. A provisioning kubeconfig may carry it
	// inline (CAData) or by file path (CAFile, resolvable only coordinator-side);
	// read the file so the result is self-contained.
	switch {
	case len(rc.TLSClientConfig.CAData) > 0:
		cluster.CertificateAuthorityData = rc.TLSClientConfig.CAData
	case rc.TLSClientConfig.CAFile != "":
		ca, err := os.ReadFile(rc.TLSClientConfig.CAFile)
		if err != nil {
			return nil, fmt.Errorf("reading cluster CA %q: %w", rc.TLSClientConfig.CAFile, err)
		}
		cluster.CertificateAuthorityData = ca
	case rc.TLSClientConfig.Insecure:
		cluster.InsecureSkipTLSVerify = true
		// default: no CA and not insecure -> rely on system root CAs.
	}
	cfg.Clusters[name] = cluster
	cfg.AuthInfos[name] = &clientcmdapi.AuthInfo{Token: token}
	cfg.Contexts[name] = &clientcmdapi.Context{Cluster: name, AuthInfo: name, Namespace: ns}
	cfg.CurrentContext = name
	out, err := clientcmd.Write(*cfg)
	if err != nil {
		return nil, fmt.Errorf("encoding kubeconfig: %w", err)
	}
	return out, nil
}

// profileConfig is the operator-provided CreateRequest.profile_config.
type profileConfig struct {
	// Kubeconfig is the contents of the kubeconfig used to provision.
	Kubeconfig string `json:"kubeconfig"`
	// Context optionally selects a context in Kubeconfig; empty uses the
	// kubeconfig's current-context.
	Context string `json:"context"`
}

// parseProfileConfig decodes and validates profile_config.
// A missing or malformed config is an operator/profile problem, not a bad
// client request, so the errors are FailedPrecondition.
func parseProfileConfig(b []byte) (*profileConfig, error) {
	if len(b) == 0 {
		return nil, status.Error(codes.FailedPrecondition, "no provisioning kubeconfig configured for this profile; set it in the profile config")
	}
	var pc profileConfig
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&pc); err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "invalid profile config: %v", err)
	}
	if pc.Kubeconfig == "" {
		return nil, status.Error(codes.FailedPrecondition, "no provisioning kubeconfig configured for this profile; set it in the profile config")
	}
	return &pc, nil
}

// minifyKubeconfig selects context (or the kubeconfig's current-context when
// empty) and returns a kubeconfig holding only that context and the cluster
// and user it references.
func minifyKubeconfig(raw []byte, context string) ([]byte, error) {
	cfg, err := clientcmd.Load(raw)
	if err != nil {
		return nil, fmt.Errorf("invalid provisioning kubeconfig: %w", err)
	}
	if context != "" {
		if _, ok := cfg.Contexts[context]; !ok {
			return nil, fmt.Errorf("context %q not found in the provisioning kubeconfig", context)
		}
		cfg.CurrentContext = context
	}
	if cfg.CurrentContext == "" {
		return nil, errors.New("no context selected: set a context in the profile config or a current-context in the provisioning kubeconfig")
	}
	if err := clientcmdapi.MinifyConfig(cfg); err != nil {
		return nil, fmt.Errorf("selecting context %q: %w", cfg.CurrentContext, err)
	}
	out, err := clientcmd.Write(*cfg)
	if err != nil {
		return nil, fmt.Errorf("serializing kubeconfig: %w", err)
	}
	return out, nil
}

// parseInputs extracts and validates the fixture inputs.
func parseInputs(in map[string]*pb.Value) (manifest []byte, endpoints []exk8s.Port, err error) {
	manifest = in["manifest"].GetData()
	if len(manifest) == 0 {
		return nil, nil, errors.New("input manifest (file) is required")
	}
	endpoints, err = parseEndpoints(in["endpoints"].GetStr())
	if err != nil {
		return nil, nil, err
	}
	return manifest, endpoints, nil
}

// parseEndpoints decodes and validates the endpoints input. The result is
// exactly what ends up in the tunnel blob's "ports".
func parseEndpoints(s string) ([]exk8s.Port, error) {
	var eps []exk8s.Port
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&eps); err != nil {
		return nil, fmt.Errorf("decoding endpoints input: %w", err)
	}
	if len(eps) == 0 {
		return nil, errors.New("endpoints input is empty")
	}
	seen := map[string]bool{}
	for _, e := range eps {
		if e.Name == "" {
			return nil, errors.New("endpoint with empty name")
		}
		if seen[e.Name] {
			return nil, fmt.Errorf("duplicate endpoint name %q", e.Name)
		}
		seen[e.Name] = true
		if e.RemotePort < 1 || e.RemotePort > 65535 {
			return nil, fmt.Errorf("endpoint %q: remote_port %d out of range 1..65535", e.Name, e.RemotePort)
		}
		if err := validateTarget(e.Target); err != nil {
			return nil, fmt.Errorf("endpoint %q: %w", e.Name, err)
		}
	}
	return eps, nil
}

// validateTarget accepts the targets the runner extension can resolve:
// pod/<name> and svc/<name> (and their long/short spellings).
func validateTarget(target string) error {
	kind, name, ok := strings.Cut(target, "/")
	if !ok || name == "" || strings.Contains(name, "/") {
		return fmt.Errorf("invalid target %q: want pod/<name> or svc/<name>", target)
	}
	switch strings.ToLower(kind) {
	case "pod", "po", "pods", "svc", "service", "services":
		return nil
	}
	return fmt.Errorf("unsupported target kind %q in %q: only pod/<name> and svc/<name> are supported", kind, target)
}

func decodeInstance(data []byte) (*instance, error) {
	var inst instance
	if err := json.Unmarshal(data, &inst); err != nil {
		return nil, fmt.Errorf("decoding instance_data: %w", err)
	}
	return &inst, nil
}

// tunnelOutputs builds the systemtest.k8s_tunnel/v1 output.
func tunnelOutputs(inst *instance) (map[string]*pb.Value, error) {
	contents, err := json.Marshal(exk8s.Tunnel{
		Namespace: inst.Namespace,
		Ports:     inst.Endpoints,
	})
	if err != nil {
		return nil, fmt.Errorf("encoding tunnel blob: %w", err)
	}
	return map[string]*pb.Value{tunnelOutput: {Value: &pb.Value_SchemaBlob_{
		SchemaBlob: &pb.Value_SchemaBlob{SchemaId: exk8s.SchemaID, Contents: contents},
	}}}, nil
}
