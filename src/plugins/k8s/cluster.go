// Cluster operations for the k8s backend plugin: building clients, creating
// the per-instance namespace, decoding and server-side-applying the manifest,
// evaluating readiness, and teardown. The CoordinatorPlugin (gRPC) methods
// that drive these live in k8s.go.
package k8s

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

// Clients bundles the cluster clients the plugin needs.
type Clients struct {
	Core    kubernetes.Interface
	Dynamic dynamic.Interface
	Mapper  meta.RESTMapper
	// RESTConfig is the parsed provisioning config; IssueAccessCredentials takes
	// the server URL and CA from it to build the scoped kubeconfig.
	RESTConfig *rest.Config
}

// ClientFactory builds Clients from kubeconfig file contents. Plugin.NewClients
// is a variable so tests can substitute fake clients.
type ClientFactory func(kubeconfig []byte) (*Clients, error)

// NewClients is the production ClientFactory.
func NewClients(kubeconfig []byte) (*Clients, error) {
	cfg, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("parsing kubeconfig: %w", err)
	}
	core, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building clientset: %w", err)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building dynamic client: %w", err)
	}
	disco, err := discovery.NewDiscoveryClientForConfig(cfg)
	if err != nil {
		return nil, fmt.Errorf("building discovery client: %w", err)
	}
	return &Clients{
		Core:    core,
		Dynamic: dyn,
		Mapper:  restmapper.NewDeferredDiscoveryRESTMapper(memory.NewMemCacheClient(disco)),

		RESTConfig: cfg,
	}, nil
}

// object records one applied object, for readiness and teardown.
type object struct {
	Group      string `json:"group"`
	Version    string `json:"version"`
	Resource   string `json:"resource"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
	Namespaced bool   `json:"namespaced"`
}

func (o object) gvr() schema.GroupVersionResource {
	return schema.GroupVersionResource{Group: o.Group, Version: o.Version, Resource: o.Resource}
}

func (o object) String() string {
	r := o.Resource
	if o.Group != "" {
		r += "." + o.Group
	}
	return r + "/" + o.Name
}

// createNamespace creates the fixture's namespace, stamped with labels and
// annotations (see namespaceMeta). AlreadyExists is tolerated so a retried
// create of the same fixture (same derived name) adopts it; an adopted
// namespace keeps whatever metadata it was first created with, since Create
// does not retro-apply it.
func createNamespace(ctx context.Context, cl *Clients, name string, md *pb.CreationMetadata) error {
	labels, annotations := namespaceMeta(md)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels, Annotations: annotations}}
	if _, err := cl.Core.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return err
	}
	return nil
}

// tunnelAccountName names the ServiceAccount, Role and RoleBinding that
// createTunnelAccess makes in each fixture namespace.
const tunnelAccountName = "systemtest-tunnel"

// createTunnelAccess creates, in the fixture namespace, the shared ServiceAccount
// that IssueAccessCredentials mints tokens for, with a Role limited to what the
// runner extension needs: reading pods and services, reading pod logs, and
// port-forwarding. One account serves every lease since it can do no harm. They
// are namespaced, so deleting the namespace reclaims them. AlreadyExists is
// tolerated for the same reason as in createNamespace.
func createTunnelAccess(ctx context.Context, cl *Clients, ns string) error {
	om := metav1.ObjectMeta{Name: tunnelAccountName, Namespace: ns}
	if _, err := cl.Core.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: om}, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating serviceaccount: %w", err)
	}
	role := &rbacv1.Role{ObjectMeta: om, Rules: []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: []string{"get", "list"}},
		{APIGroups: []string{""}, Resources: []string{"pods/portforward"}, Verbs: []string{"create", "get"}},
		{APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"}},
		{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"get", "list"}},
	}}
	if _, err := cl.Core.RbacV1().Roles(ns).Create(ctx, role, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating role: %w", err)
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: om,
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: tunnelAccountName},
		Subjects:   []rbacv1.Subject{{Kind: rbacv1.ServiceAccountKind, Name: tunnelAccountName, Namespace: ns}},
	}
	if _, err := cl.Core.RbacV1().RoleBindings(ns).Create(ctx, binding, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("creating rolebinding: %w", err)
	}
	return nil
}

// namespaceMeta builds the labels and annotations stamped on the namespace.
// The managed-by label is the key for out-of-band GC of orphaned namespaces.
// Label values are sanitized (and the fixture-id label omitted if nothing
// survives); annotations carry the raw values at full fidelity.
//
// md.Labels is deliberately NOT propagated here: it is non-identity debug
// metadata (e.g. the Bazel target; see CreationMetadata.labels in the proto),
// not something to stamp on every namespace. TODO(labels-tooling): expose it
// via dedicated inspection tooling instead.
func namespaceMeta(md *pb.CreationMetadata) (labels, annotations map[string]string) {
	labels = map[string]string{managedByLabel: managedByValue}
	annotations = map[string]string{}
	if v := sanitizeLabelValue(md.GetFixtureId()); v != "" {
		labels[labelPrefix+"fixture-id"] = v
	}
	for k, v := range map[string]string{
		"fixture-id": md.GetFixtureId(),
		"client-id":  md.GetClientId(),
		"owner":      md.GetOwner(),
	} {
		if v != "" {
			annotations[labelPrefix+k] = v
		}
	}
	return labels, annotations
}

var nonLabel = regexp.MustCompile(`[^a-z0-9]+`)

// sanitizeLabelValue lowercases s and collapses every run of characters
// outside [a-z0-9] to "-", trims leading/trailing "-", and truncates to 63
// chars (the label-value limit). The result is a valid label value and a valid
// DNS-1123 label, or empty if nothing survives.
func sanitizeLabelValue(s string) string {
	s = strings.Trim(nonLabel.ReplaceAllString(strings.ToLower(s), "-"), "-")
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}

// ephemeralNamespace derives a valid DNS-1123 label (<= 52 chars) from the
// fixture id: a readable sanitized prefix plus a hash of the full id so ids
// that sanitize alike (or get truncated) stay distinct.
func ephemeralNamespace(fixtureID string) string {
	sum := sha256.Sum256([]byte(fixtureID))
	h := hex.EncodeToString(sum[:4])
	s := sanitizeLabelValue(fixtureID)
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if s == "" {
		return "st-" + h
	}
	return "st-" + s + "-" + h
}

// decodeManifest splits a multi-document YAML/JSON stream into objects.
// Empty documents are skipped.
func decodeManifest(manifest []byte) ([]*unstructured.Unstructured, error) {
	var out []*unstructured.Unstructured
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(manifest), 4096)
	for i := 1; ; i++ {
		var raw runtime.RawExtension
		if err := dec.Decode(&raw); err != nil {
			if errors.Is(err, io.EOF) {
				return out, nil
			}
			return nil, fmt.Errorf("decoding manifest document %d: %w", i, err)
		}
		if len(bytes.TrimSpace(raw.Raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw.Raw), []byte("null")) {
			continue
		}
		u := &unstructured.Unstructured{}
		if err := u.UnmarshalJSON(raw.Raw); err != nil {
			return nil, fmt.Errorf("manifest document %d: %w", i, err)
		}
		if u.GetName() == "" {
			return nil, fmt.Errorf("manifest document %d (%s): metadata.name is required", i, u.GroupVersionKind().Kind)
		}
		out = append(out, u)
	}
}

// apply server-side-applies u into namespace ns (for namespaced kinds,
// overriding any namespace in the manifest) and records it.
func apply(ctx context.Context, cl *Clients, ns string, u *unstructured.Unstructured) (object, error) {
	gvk := u.GroupVersionKind()
	mapping, err := cl.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
	if meta.IsNoMatchError(err) {
		// The discovery cache may predate a CRD installed earlier in this
		// manifest (or a moment ago); refresh once.
		if r, ok := cl.Mapper.(interface{ Reset() }); ok {
			r.Reset()
			mapping, err = cl.Mapper.RESTMapping(gvk.GroupKind(), gvk.Version)
		}
	}
	if err != nil {
		return object{}, fmt.Errorf("resolving %s %q: %w", gvk, u.GetName(), err)
	}
	gvr := mapping.Resource
	o := object{
		Group: gvr.Group, Version: gvr.Version, Resource: gvr.Resource,
		Name: u.GetName(), Namespaced: mapping.Scope.Name() == meta.RESTScopeNameNamespace,
	}
	var ri dynamic.ResourceInterface = cl.Dynamic.Resource(gvr)
	if o.Namespaced {
		u.SetNamespace(ns)
		o.Namespace = ns
		ri = cl.Dynamic.Resource(gvr).Namespace(ns)
	} else {
		u.SetNamespace("") // a cluster-scoped object must carry no namespace
	}
	data, err := u.MarshalJSON()
	if err != nil {
		return object{}, fmt.Errorf("encoding %s: %w", o, err)
	}
	force := true
	if _, err := ri.Patch(ctx, o.Name, types.ApplyPatchType, data, metav1.PatchOptions{FieldManager: fieldManager, Force: &force}); err != nil {
		return object{}, fmt.Errorf("applying %s: %w", o, err)
	}
	return o, nil
}

// readiness evaluates the instance. Transient API errors report STARTING (the
// coordinator's startup timeout bounds the wait); a missing namespace is
// DEFUNCT and a blown Deployment progress deadline is a hard ERROR.
func readiness(ctx context.Context, cl *Clients, inst *instance) (pb.InstanceStatus, []string) {
	ns, err := cl.Core.CoreV1().Namespaces().Get(ctx, inst.Namespace, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return pb.InstanceStatus_INSTANCE_DEFUNCT, []string{fmt.Sprintf("namespace %q not found", inst.Namespace)}
	case err != nil:
		return pb.InstanceStatus_INSTANCE_STARTING, []string{fmt.Sprintf("getting namespace %q: %v", inst.Namespace, err)}
	case ns.DeletionTimestamp != nil:
		return pb.InstanceStatus_INSTANCE_SHUTTING_DOWN, []string{fmt.Sprintf("namespace %q is terminating", inst.Namespace)}
	}

	var msgs []string
	waiting, workloads := false, 0
	for _, o := range inst.Objects {
		if o.Group != "apps" || (o.Resource != "deployments" && o.Resource != "statefulsets") {
			continue
		}
		workloads++
		ready, msg, hard := workloadReady(ctx, cl, o)
		if hard {
			return pb.InstanceStatus_INSTANCE_ERROR, []string{msg}
		}
		if !ready {
			waiting = true
			msgs = append(msgs, msg)
		}
	}
	if workloads == 0 {
		// No Deployment/StatefulSet to wait on, so wait on any bare Pod the
		// manifest applied directly. Each applied pod is checked by name (not
		// by listing the namespace), so one that has not been created yet reads
		// as not-ready rather than silently absent.
		for _, o := range inst.Objects {
			if o.Group != "" || o.Resource != "pods" {
				continue
			}
			p, err := cl.Core.CoreV1().Pods(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
			if apierrors.IsNotFound(err) {
				waiting = true
				msgs = append(msgs, fmt.Sprintf("pod %s not created yet", o.Name))
				continue
			}
			if err != nil {
				return pb.InstanceStatus_INSTANCE_STARTING, []string{fmt.Sprintf("getting pod %s: %v", o.Name, err)}
			}
			if p.Status.Phase == corev1.PodSucceeded {
				continue
			}
			if !podReady(p) {
				waiting = true
				msgs = append(msgs, fmt.Sprintf("pod %s not ready (phase %s)", o.Name, p.Status.Phase))
			}
		}
	}
	if waiting {
		sort.Strings(msgs)
		return pb.InstanceStatus_INSTANCE_STARTING, msgs
	}
	return pb.InstanceStatus_INSTANCE_RUNNING, []string{"all workloads ready"}
}

// workloadReady reports whether a Deployment or StatefulSet is ready. hard is
// true for a failure that waiting will not fix.
func workloadReady(ctx context.Context, cl *Clients, o object) (ready bool, msg string, hard bool) {
	apps := cl.Core.AppsV1()
	var want, have int32
	switch o.Resource {
	case "deployments":
		d, err := apps.Deployments(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("getting %s: %v", o, err), apierrors.IsNotFound(err)
		}
		for _, c := range d.Status.Conditions {
			if c.Type == appsv1.DeploymentProgressing && c.Reason == "ProgressDeadlineExceeded" {
				return false, fmt.Sprintf("%s: progress deadline exceeded: %s", o, c.Message), true
			}
		}
		want, have = replicas(d.Spec.Replicas), d.Status.ReadyReplicas
		if d.Status.ObservedGeneration < d.Generation {
			return false, fmt.Sprintf("%s: rollout not observed yet (generation %d, observed %d)", o, d.Generation, d.Status.ObservedGeneration), false
		}
	case "statefulsets":
		s, err := apps.StatefulSets(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Sprintf("getting %s: %v", o, err), apierrors.IsNotFound(err)
		}
		if s.Status.ObservedGeneration < s.Generation {
			return false, fmt.Sprintf("%s: rollout not observed yet (generation %d, observed %d)", o, s.Generation, s.Status.ObservedGeneration), false
		}
		want, have = replicas(s.Spec.Replicas), s.Status.ReadyReplicas
	}
	if have < want {
		return false, fmt.Sprintf("%s: %d/%d replicas ready", o, have, want), false
	}
	return true, "", false
}

// replicas applies the API default (1) for an unset spec.replicas.
func replicas(r *int32) int32 {
	if r == nil {
		return 1
	}
	return *r
}

func podReady(p *corev1.Pod) bool {
	if p.DeletionTimestamp != nil || p.Status.Phase != corev1.PodRunning {
		return false
	}
	for _, c := range p.Status.Conditions {
		if c.Type == corev1.PodReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// destroy tears the instance down, best-effort: NotFound is ignored and the
// remaining deletions still run after an error, which is joined into the
// result. The namespace is always one systemtest created, so deleting it
// reclaims every namespaced object; only cluster-scoped objects (which outlive
// the namespace) are deleted individually first, in reverse apply order.
func destroy(ctx context.Context, cl *Clients, inst *instance) error {
	var errs []error
	for i := len(inst.Objects) - 1; i >= 0; i-- {
		o := inst.Objects[i]
		if o.Namespaced {
			continue // reclaimed by the namespace deletion below
		}
		if err := cl.Dynamic.Resource(o.gvr()).Delete(ctx, o.Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("deleting %s: %w", o, err))
		}
	}
	if err := cl.Core.CoreV1().Namespaces().Delete(ctx, inst.Namespace, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		errs = append(errs, fmt.Errorf("deleting namespace %q: %w", inst.Namespace, err))
	}
	return errors.Join(errs...)
}
