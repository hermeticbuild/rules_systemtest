// Package k8s is the core of the k8s port-forward runner extension. For each
// systemtest.k8s_tunnel/v1 blob it builds an in-process Kubernetes client from
// the lease's scoped kubeconfig credential (see CredentialKubeconfig; the blob
// itself carries no credentials), resolves each declared port's target to a pod, and
// runs a client-go SPDY port-forward bound to 127.0.0.1 until Close. No
// external binary (kubectl) is involved and nothing is written to disk.
//
// Schema systemtest.k8s_tunnel/v1 (JSON, the blob's Contents):
//
//	{
//	  "namespace":  "my-ns",
//	  "ports": [
//	    {"name": "main", "target": "svc/redis", "remote_port": 6379}
//	  ]
//	}
//
// Each port becomes one ResolvedEndpoint{Name: port.name, Host: 127.0.0.1,
// Port: <bound local port>}.
//
// Supported targets: "pod/<name>" and "svc/<name>" (or "service/<name>").
// For a Service, remote_port is the Service port; it is translated to the
// backing pod's target port the way kubectl does. Other kinds are rejected.
//
// The forwards live inside the extension process, so they die with it.
package k8s

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/portforward"
	"k8s.io/client-go/transport/spdy"

	pb "github.com/hermeticbuild/rules_systemtest/src/proto/systemtestpb"
)

// SchemaID is the exact schema token this extension consumes.
const SchemaID = "systemtest.k8s_tunnel/v1"

// CredentialKubeconfig is the key, in the lease's credentials map, of the
// scoped kubeconfig the plugin's IssueAccessCredentials mints.
const CredentialKubeconfig = "kubeconfig"

// Tunnel is the decoded systemtest.k8s_tunnel/v1 blob.
type Tunnel struct {
	Namespace string `json:"namespace"`
	Ports     []Port `json:"ports"`
}

// Port is one forwarded port.
type Port struct {
	Name       string `json:"name"`
	Target     string `json:"target"`      // "svc/redis", "service/redis" or "pod/foo"
	RemotePort int    `json:"remote_port"` // for svc/* the Service port (translated to the pod's target port, kubectl-style); for pod/* the container port
}

// ParseTunnel decodes and validates a blob's contents.
func ParseTunnel(contents []byte) (*Tunnel, error) {
	var t Tunnel
	dec := json.NewDecoder(bytes.NewReader(contents))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&t); err != nil {
		return nil, fmt.Errorf("decoding %s: %w", SchemaID, err)
	}
	if len(t.Ports) == 0 {
		return nil, fmt.Errorf("%s: no ports", SchemaID)
	}
	seen := map[string]bool{}
	for _, p := range t.Ports {
		if p.Name == "" || p.Target == "" || p.RemotePort <= 0 || p.RemotePort > 65535 {
			return nil, fmt.Errorf("%s: invalid port %+v", SchemaID, p)
		}
		if seen[p.Name] {
			return nil, fmt.Errorf("%s: duplicate port name %q", SchemaID, p.Name)
		}
		seen[p.Name] = true
	}
	return &t, nil
}

// resolveTarget maps a kubectl-style target and remote port to a concrete pod
// and the port number on that pod. For "pod/<name>" the port passes through.
// For "svc/<name>" the Service's selector picks a Ready pod (lowest name, for
// determinism) and the Service port is translated to the pod's target port.
func resolveTarget(ctx context.Context, cs kubernetes.Interface, ns, target string, remote int) (pod string, podPort int, err error) {
	kind, name, ok := strings.Cut(target, "/")
	if !ok || name == "" || strings.Contains(name, "/") {
		return "", 0, fmt.Errorf("invalid target %q: want pod/<name> or svc/<name>", target)
	}
	switch strings.ToLower(kind) {
	case "pod", "po", "pods":
		return name, remote, nil
	case "svc", "service", "services":
		return resolveService(ctx, cs, ns, name, remote)
	default:
		return "", 0, fmt.Errorf("unsupported target kind %q in %q: only pod/<name> and svc/<name> are supported", kind, target)
	}
}

func resolveService(ctx context.Context, cs kubernetes.Interface, ns, name string, remote int) (string, int, error) {
	svc, err := cs.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return "", 0, fmt.Errorf("getting service %s/%s: %w", ns, name, err)
	}
	if len(svc.Spec.Selector) == 0 {
		return "", 0, fmt.Errorf("service %s/%s has no selector; cannot resolve a backing pod", ns, name)
	}
	var sp *corev1.ServicePort
	for i := range svc.Spec.Ports {
		if int(svc.Spec.Ports[i].Port) == remote {
			sp = &svc.Spec.Ports[i]
			break
		}
	}
	if sp == nil {
		return "", 0, fmt.Errorf("service %s/%s does not expose port %d", ns, name, remote)
	}
	sel := metav1.FormatLabelSelector(&metav1.LabelSelector{MatchLabels: svc.Spec.Selector})
	pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: sel})
	if err != nil {
		return "", 0, fmt.Errorf("listing pods for service %s/%s: %w", ns, name, err)
	}
	var ready []*corev1.Pod
	for i := range pods.Items {
		if podReady(&pods.Items[i]) {
			ready = append(ready, &pods.Items[i])
		}
	}
	if len(ready) == 0 {
		return "", 0, fmt.Errorf("service %s/%s has no Ready pods (selector %q, %d matched)", ns, name, sel, len(pods.Items))
	}
	sort.Slice(ready, func(i, j int) bool { return ready[i].Name < ready[j].Name })
	p := ready[0]
	port, err := targetPort(p, sp)
	if err != nil {
		return "", 0, fmt.Errorf("service %s/%s: %w", ns, name, err)
	}
	return p.Name, port, nil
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

func targetPort(p *corev1.Pod, sp *corev1.ServicePort) (int, error) {
	tp := sp.TargetPort
	if tp.Type == intstr.Int && tp.IntVal == 0 {
		return int(sp.Port), nil // unset targetPort defaults to port
	}
	if tp.Type == intstr.Int {
		return int(tp.IntVal), nil
	}
	for _, c := range p.Spec.Containers {
		for _, cp := range c.Ports {
			if cp.Name == tp.StrVal {
				return int(cp.ContainerPort), nil
			}
		}
	}
	return 0, fmt.Errorf("pod %s has no container port named %q", p.Name, tp.StrVal)
}

type forward struct {
	fixture string
	port    Port
	pod     string
	ns      string
	cs      kubernetes.Interface
	stop    chan struct{} // closed to stop the forward
	done    chan struct{} // closed after ForwardPorts returns
}

func (f *forward) shutdown() {
	select {
	case <-f.stop:
	default:
		close(f.stop)
	}
	<-f.done
}

// Manager owns every live forward for one extension.
type Manager struct {
	// StartTimeout bounds the wait for a forward to become ready (default 30s).
	StartTimeout time.Duration

	mu       sync.Mutex
	forwards []*forward
}

// Forward starts one in-process port-forward per port in t, authenticating
// with kubeconfig, and returns the resolved endpoints. The forwards stay alive
// until Close. On error, nothing started by this call is left running.
func (m *Manager) Forward(fixture string, kubeconfig []byte, t *Tunnel) ([]*pb.ResolvedEndpoint, error) {
	rc, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("fixture %q: parsing kubeconfig: %w", fixture, err)
	}
	cs, err := kubernetes.NewForConfig(rc)
	if err != nil {
		return nil, fmt.Errorf("fixture %q: building client: %w", fixture, err)
	}
	ns := t.Namespace
	if ns == "" {
		ns = metav1.NamespaceDefault
	}

	var started []*forward
	var eps []*pb.ResolvedEndpoint
	for _, p := range t.Ports {
		f, local, err := m.start(fixture, ns, rc, cs, p)
		if err != nil {
			// Stop only the forwards started in THIS call; earlier calls'
			// forwards (already in m.forwards) are untouched.
			for _, sf := range started {
				sf.shutdown()
			}
			return nil, fmt.Errorf("fixture %q port %q: %w", fixture, p.Name, err)
		}
		started = append(started, f)
		eps = append(eps, &pb.ResolvedEndpoint{FixtureName: fixture, Name: p.Name, Host: "127.0.0.1", Port: uint32(local)})
	}
	m.mu.Lock()
	m.forwards = append(m.forwards, started...)
	m.mu.Unlock()
	return eps, nil
}

func (m *Manager) start(fixture, ns string, rc *rest.Config, cs kubernetes.Interface, p Port) (*forward, int, error) {
	timeout := m.StartTimeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	pod, podPort, err := resolveTarget(ctx, cs, ns, p.Target, p.RemotePort)
	if err != nil {
		return nil, 0, err
	}

	// The SPDY forward needs a real REST client (not available from the fake
	// clientset); this path is only exercised against a real cluster.
	// TODO(websocket-fallback): SPDY only. kubectl 1.30+ falls back to a
	// websocket tunnel; clusters that disable the SPDY streaming path will fail
	// to forward here until a fallback is added.
	u := cs.CoreV1().RESTClient().Post().Resource("pods").Namespace(ns).Name(pod).SubResource("portforward").URL()
	rt, upgrader, err := spdy.RoundTripperFor(rc)
	if err != nil {
		return nil, 0, fmt.Errorf("building SPDY transport: %w", err)
	}
	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: rt}, http.MethodPost, u)

	f := &forward{fixture: fixture, port: p, pod: pod, ns: ns, cs: cs, stop: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan struct{})
	// ":<port>" lets the OS pick the local port; bind IPv4 loopback only so
	// the resolved Host is always 127.0.0.1.
	fw, err := portforward.NewOnAddresses(dialer, []string{"127.0.0.1"}, []string{":" + strconv.Itoa(podPort)}, f.stop, ready, io.Discard, os.Stderr)
	if err != nil {
		return nil, 0, err
	}
	errc := make(chan error, 1)
	go func() {
		errc <- fw.ForwardPorts()
		close(f.done)
	}()

	select {
	case <-ready:
	case err := <-errc:
		if err == nil {
			err = errors.New("port-forward exited before becoming ready")
		}
		return nil, 0, fmt.Errorf("port-forward to pod %s/%s: %w", ns, pod, err)
	case <-time.After(timeout):
		f.shutdown()
		return nil, 0, fmt.Errorf("timed out after %s waiting for port-forward to pod %s/%s", timeout, ns, pod)
	}
	ports, err := fw.GetPorts()
	if err != nil || len(ports) != 1 || ports[0].Local == 0 {
		f.shutdown()
		return nil, 0, fmt.Errorf("reading bound local port: %v (ports=%v)", err, ports)
	}
	return f, int(ports[0].Local), nil
}

// CollectLogs fetches a bounded, best-effort tail of each forward's pod logs
// and writes <dir>/k8s-<fixture>-<port>.log. Failures are written into the
// file rather than returned: logs are diagnostics, never a reason to fail.
func (m *Manager) CollectLogs(ctx context.Context, dir string) {
	if dir == "" {
		return
	}
	m.mu.Lock()
	fs := append([]*forward(nil), m.forwards...)
	m.mu.Unlock()
	for _, f := range fs {
		var buf bytes.Buffer
		if err := podLogs(ctx, f.cs, f.ns, f.pod, &buf); err != nil {
			fmt.Fprintf(&buf, "\n[fetching logs for pod %s failed: %v]\n", f.pod, err)
		}
		name := fmt.Sprintf("k8s-%s-%s.log", sanitize(f.fixture), sanitize(f.port.Name))
		_ = os.WriteFile(filepath.Join(dir, name), buf.Bytes(), 0o644)
	}
}

func podLogs(ctx context.Context, cs kubernetes.Interface, ns, pod string, w io.Writer) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tail := int64(2000)
	rc, err := cs.CoreV1().Pods(ns).GetLogs(pod, &corev1.PodLogOptions{TailLines: &tail}).Stream(ctx)
	if err != nil {
		return err
	}
	defer rc.Close()
	_, err = io.Copy(w, io.LimitReader(rc, 16<<20))
	return err
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

func sanitize(s string) string { return unsafeName.ReplaceAllString(s, "_") }

// Close stops every forward. Idempotent.
func (m *Manager) Close() {
	m.mu.Lock()
	fs := m.forwards
	m.forwards = nil
	m.mu.Unlock()
	for _, f := range fs {
		f.shutdown()
	}
}
