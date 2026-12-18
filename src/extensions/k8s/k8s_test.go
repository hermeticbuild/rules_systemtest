package k8s

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes/fake"
)

// Real SPDY forwarding needs a cluster and is not covered here; these tests
// cover target resolution against client-go's fake clientset.

func pod(name string, labels map[string]string, ready bool) *corev1.Pod {
	st := corev1.ConditionFalse
	phase := corev1.PodPending
	if ready {
		st, phase = corev1.ConditionTrue, corev1.PodRunning
	}
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "ns", Labels: labels},
		Spec: corev1.PodSpec{Containers: []corev1.Container{{
			Name: "c", Ports: []corev1.ContainerPort{{Name: "redis", ContainerPort: 6380}},
		}}},
		Status: corev1.PodStatus{Phase: phase, Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: st}}},
	}
}

func svc(tp intstr.IntOrString) *corev1.Service {
	return &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "redis", Namespace: "ns"},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "redis"},
			Ports:    []corev1.ServicePort{{Port: 6379, TargetPort: tp}},
		},
	}
}

func TestResolveServiceReadyPod(t *testing.T) {
	app := map[string]string{"app": "redis"}
	cs := fake.NewSimpleClientset(
		svc(intstr.FromInt32(6379)),
		pod("redis-c-notready", app, false),
		pod("redis-b", app, true),
		pod("redis-a", app, true),
		pod("other", map[string]string{"app": "other"}, true),
	)
	for _, kind := range []string{"svc", "service"} {
		p, port, err := resolveTarget(context.Background(), cs, "ns", kind+"/redis", 6379)
		if err != nil || p != "redis-a" || port != 6379 {
			t.Errorf("%s: got %q,%d,%v; want redis-a,6379,nil", kind, p, port, err)
		}
	}
}

func TestResolveServiceNamedTargetPort(t *testing.T) {
	app := map[string]string{"app": "redis"}
	cs := fake.NewSimpleClientset(svc(intstr.FromString("redis")), pod("redis-a", app, true))
	p, port, err := resolveTarget(context.Background(), cs, "ns", "svc/redis", 6379)
	if err != nil || p != "redis-a" || port != 6380 {
		t.Errorf("got %q,%d,%v; want redis-a,6380,nil", p, port, err)
	}
}

func TestResolveServiceErrors(t *testing.T) {
	app := map[string]string{"app": "redis"}
	cs := fake.NewSimpleClientset(svc(intstr.FromInt32(6379)), pod("redis-a", app, false))
	for target, port := range map[string]int{
		"svc/redis":   6379, // no ready pods
		"svc/missing": 6379,
		"svc/redis ":  6379,
	} {
		if _, _, err := resolveTarget(context.Background(), cs, "ns", target, port); err == nil {
			t.Errorf("%q: expected error", target)
		}
	}
	cs = fake.NewSimpleClientset(svc(intstr.FromInt32(6379)), pod("redis-a", app, true))
	if _, _, err := resolveTarget(context.Background(), cs, "ns", "svc/redis", 1234); err == nil || !strings.Contains(err.Error(), "does not expose port 1234") {
		t.Errorf("unexposed port: %v", err)
	}
}

func TestResolvePodPassthrough(t *testing.T) {
	// No objects needed: pod targets are used directly.
	cs := fake.NewSimpleClientset()
	p, port, err := resolveTarget(context.Background(), cs, "ns", "pod/foo", 8080)
	if err != nil || p != "foo" || port != 8080 {
		t.Errorf("got %q,%d,%v", p, port, err)
	}
}

func TestResolveUnsupportedKind(t *testing.T) {
	cs := fake.NewSimpleClientset()
	for _, target := range []string{"deploy/web", "deployment/web", "statefulset/db", "foo", "pod/", "pod/a/b"} {
		_, _, err := resolveTarget(context.Background(), cs, "ns", target, 80)
		if err == nil {
			t.Errorf("%q: expected error", target)
		}
	}
	_, _, err := resolveTarget(context.Background(), cs, "ns", "deploy/web", 80)
	if err == nil || !strings.Contains(err.Error(), "unsupported target kind") {
		t.Errorf("deploy/web: %v", err)
	}
}

func TestForwardBadKubeconfig(t *testing.T) {
	m := &Manager{}
	defer m.Close()
	tn := &Tunnel{Ports: []Port{{Name: "a", Target: "pod/x", RemotePort: 80}}}
	eps, err := m.Forward("fx", []byte("this is: [not a kubeconfig"), tn)
	if err == nil || eps != nil || !strings.Contains(err.Error(), "parsing kubeconfig") {
		t.Fatalf("got %v, %v", eps, err)
	}
}

func TestParseTunnel(t *testing.T) {
	good := `{"namespace":"ns","ports":[{"name":"main","target":"svc/redis","remote_port":6379}]}`
	tn, err := ParseTunnel([]byte(good))
	if err != nil || tn.Ports[0].RemotePort != 6379 || tn.Namespace != "ns" {
		t.Fatalf("good: %+v, %v", tn, err)
	}
	for _, bad := range []string{
		`{}`,
		`{"ports":[]}`,
		`{"ports":[{"name":"a","target":"svc/x","remote_port":0}]}`,
		`{"ports":[{"name":"a","target":"svc/x","remote_port":1},{"name":"a","target":"svc/y","remote_port":2}]}`,
		`{"kubeconfig":"kc","ports":[{"name":"a","target":"svc/x","remote_port":1}]}`,
		`not json`,
	} {
		if _, err := ParseTunnel([]byte(bad)); err == nil {
			t.Errorf("expected error for %s", bad)
		}
	}
}
