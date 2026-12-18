// Manifest validation for the k8s backend plugin: client-side rules checked
// before any cluster call, so a bad manifest never creates a namespace.
package k8s

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// validateManifest enforces the provisioning model's rules on the decoded
// manifest: Services must be ClusterIP, and every container of a Pod,
// Deployment or StatefulSet must declare a readinessProbe with a handler. The
// error names the offending object and the rule.
//
// Kinds are matched by group+kind (version-independent) so a workload submitted
// under a deprecated apiVersion (e.g. apps/v1beta1) cannot skip the gate. The
// gated kinds intentionally mirror the kinds readiness() understands; other
// container-bearing kinds (Job, DaemonSet, ...) are neither gated here nor
// waited on there.
func validateManifest(objs []*unstructured.Unstructured) error {
	for _, u := range objs {
		gvk := u.GroupVersionKind()
		id := fmt.Sprintf("%s %q", gvk.Kind, u.GetName())
		var err error
		switch {
		case gvk.Group == "" && gvk.Kind == "Service":
			err = validateService(u)
		case gvk.Group == "" && gvk.Kind == "Pod":
			err = validateProbes(u, "spec", "containers")
		case gvk.Group == "apps" && (gvk.Kind == "Deployment" || gvk.Kind == "StatefulSet"):
			err = validateProbes(u, "spec", "template", "spec", "containers")
		}
		if err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
	}
	return nil
}

func validateService(u *unstructured.Unstructured) error {
	t, _, err := unstructured.NestedString(u.Object, "spec", "type")
	if err != nil {
		return fmt.Errorf("invalid spec.type: %w", err)
	}
	if t != "" && t != "ClusterIP" {
		return fmt.Errorf("spec.type is %q, must be ClusterIP", t)
	}
	return nil
}

// validateProbes checks that every container at path declares a
// readinessProbe. Missing or mistyped fields are errors, not panics.
func validateProbes(u *unstructured.Unstructured, path ...string) error {
	cs, found, err := unstructured.NestedSlice(u.Object, path...)
	if err != nil {
		return fmt.Errorf("invalid %s: %w", strings.Join(path, "."), err)
	}
	if !found || len(cs) == 0 {
		return fmt.Errorf("%s must declare at least one container", strings.Join(path, "."))
	}
	for i, c := range cs {
		m, ok := c.(map[string]any)
		if !ok {
			return fmt.Errorf("%s[%d] is not an object", strings.Join(path, "."), i)
		}
		name, _ := m["name"].(string)
		p, ok := m["readinessProbe"].(map[string]any)
		if !ok || len(p) == 0 {
			return fmt.Errorf("container %q (%s[%d]) must declare a readinessProbe", name, strings.Join(path, "."), i)
		}
		if !probeHasHandler(p) {
			return fmt.Errorf("container %q (%s[%d]) readinessProbe has no handler (need one of httpGet/tcpSocket/exec/grpc)", name, strings.Join(path, "."), i)
		}
	}
	return nil
}

// probeHasHandler reports whether a probe declares one of the handler kinds the
// API server accepts; a probe with only tuning fields (initialDelaySeconds, ...)
// would be rejected at apply, so reject it here where it's a client error.
func probeHasHandler(probe map[string]any) bool {
	for _, h := range []string{"httpGet", "tcpSocket", "exec", "grpc"} {
		if _, ok := probe[h]; ok {
			return true
		}
	}
	return false
}
