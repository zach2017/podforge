package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"podforge/internal/kube"
	"podforge/internal/kube/fake"
	"podforge/internal/signer"
)

const testNS = "podforge-workspaces"

// stubSigner stands in for the certificate sidecar. The real signer is
// exercised in internal/signer and in the end-to-end test.
type stubSigner struct {
	hostCerts int
	userCerts []signer.UserCertRequest
	now       func() time.Time
	hostCA    string // fingerprint of the host CA; "" means the default
}

func (s *stubSigner) Healthy(context.Context) error { return nil }

func (s *stubSigner) CA(context.Context) (*signer.CAInfo, error) {
	hostCA := s.hostCA
	if hostCA == "" {
		hostCA = "SHA256:host"
	}
	return &signer.CAInfo{
		UserCAPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIUserCAUserCAUserCAUserCAUserCAUserCAUserCAUs", UserCAFingerprint: "SHA256:user",
		HostCAPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIHostCAHostCAHostCAHostCAHostCAHostCAHostCAHo", HostCAFingerprint: hostCA,
	}, nil
}

func (s *stubSigner) SignUser(_ context.Context, req signer.UserCertRequest) (*signer.Certificate, error) {
	s.userCerts = append(s.userCerts, req)
	now := s.now()
	return &signer.Certificate{
		Certificate: "ssh-ed25519-cert-v01@openssh.com AAAAstubcert" + fmt.Sprint(len(s.userCerts)) + " " + req.KeyID,
		PublicKey:   req.PublicKey, Serial: uint64(1000 + len(s.userCerts)), KeyID: req.KeyID, KeyType: "ssh-ed25519",
		Fingerprint: "SHA256:stub" + fmt.Sprint(len(s.userCerts)), Principals: req.Principals, Extensions: req.Extensions,
		ValidAfter: now.Add(-time.Minute), ValidBefore: now.Add(time.Duration(req.TTLSeconds) * time.Second),
	}, nil
}

func (s *stubSigner) SignHost(_ context.Context, req signer.HostCertRequest) (*signer.Certificate, error) {
	s.hostCerts++
	now := s.now()
	c := &signer.Certificate{
		Certificate: fmt.Sprintf("ssh-ed25519-cert-v01@openssh.com AAAAhostcert%d %s", s.hostCerts, req.KeyID),
		PublicKey:   "ssh-ed25519 AAAAhostpub", KeyID: req.KeyID, Principals: req.Principals,
		ValidAfter: now.Add(-time.Minute), ValidBefore: now.Add(time.Duration(req.TTLSeconds) * time.Second),
	}
	if req.PublicKey == "" {
		c.PrivateKey = "-----BEGIN OPENSSH PRIVATE KEY-----\nstub\n-----END OPENSSH PRIVATE KEY-----\n"
	} else {
		c.PublicKey = req.PublicKey
	}
	return c, nil
}

func (s *stubSigner) GenerateKey(_ context.Context, comment string) (*signer.KeyPair, error) {
	return &signer.KeyPair{
		PrivateKey: "-----BEGIN OPENSSH PRIVATE KEY-----\ngenerated\n-----END OPENSSH PRIVATE KEY-----\n",
		PublicKey:  "ssh-ed25519 AAAAgenerated " + comment, Fingerprint: "SHA256:generated",
	}, nil
}

type harness struct {
	t      *testing.T
	fake   *fake.Server
	svc    *Service
	signer *stubSigner
	clock  time.Time
	cfg    *Config
}

func testConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	cfg := &Config{Namespace: testNS, BaseDomain: "podforge.localhost"}
	cfg.Gateway.Enabled = true
	cfg.Gateway.HTTPGateway = "istio-ingress/podforge-gateway"
	cfg.Gateway.TLSCredentialName = "podforge-gateway-tls"
	cfg.External.HTTPSPort = 8443
	cfg.Workspaces.DefaultImage = "podforge/devbox:test"
	cfg.Workspaces.AllowedImages = []string{"podforge/devbox:test", "registry.example/does-not-exist:1"}
	cfg.Workspaces.WelcomeServer = true
	cfg.Auth.AdminTokenFile = write("admin-token", "correct-horse-battery-staple\n")
	cfg.Auth.SessionKeyFile = write("session-key", strings.Repeat("k", 48))
	cfg.Auth.CookieSecure = true
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test config invalid: %v", err)
	}
	return cfg
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, fake: fake.New(), clock: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC), cfg: testConfig(t)}
	h.fake.Now = func() time.Time { return h.clock }
	srv := httptest.NewServer(h.fake)
	t.Cleanup(srv.Close)
	h.signer = &stubSigner{now: func() time.Time { return h.clock }}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.svc = NewService(h.cfg, kube.New(kube.Options{BaseURL: srv.URL, FieldManager: "podforge-provisioner"}), h.signer, log)
	h.svc.now = func() time.Time { return h.clock }
	t.Cleanup(func() { dumpForValidation(t, h.fake) })
	return h
}

// dumpForValidation writes every object and every API access of the test to
// PODFORGE_DUMP_DIR. hack/validate.py checks the objects against the
// Kubernetes and Istio OpenAPI schemas and the accesses against the Role in
// the Helm chart.
func dumpForValidation(t *testing.T, f *fake.Server) {
	dir := os.Getenv("PODFORGE_DUMP_DIR")
	if dir == "" {
		return
	}
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	for suffix, v := range map[string]any{"objects": f.Dump(), "accesses": f.Accesses()} {
		b, _ := json.MarshalIndent(v, "", "  ")
		if err := os.WriteFile(filepath.Join(dir, name+"."+suffix+".json"), b, 0o644); err != nil {
			t.Logf("dump: %v", err)
		}
	}
}

func (h *harness) create(name string, replicas int) *WorkspaceView {
	h.t.Helper()
	v, err := h.svc.CreateWorkspace(context.Background(), CreateWorkspaceRequest{Name: name, Replicas: replicas})
	if err != nil {
		h.t.Fatalf("CreateWorkspace(%s): %v", name, err)
	}
	return v
}

func (h *harness) names(resource string) []string { return h.fake.Names(resource, testNS) }

func (h *harness) settle() {
	for i := 0; i < 6; i++ {
		h.fake.Step()
	}
}

func (h *harness) workspace(name string) *WorkspaceView {
	h.t.Helper()
	v, err := h.svc.GetWorkspace(context.Background(), name)
	if err != nil {
		h.t.Fatalf("GetWorkspace(%s): %v", name, err)
	}
	return v
}

func get(obj map[string]any, path ...any) any {
	var cur any = obj
	for _, p := range path {
		switch k := p.(type) {
		case string:
			m, _ := cur.(map[string]any)
			cur = m[k]
		case int:
			l, _ := cur.([]any)
			if k >= len(l) {
				return nil
			}
			cur = l[k]
		}
	}
	return cur
}

func wantNames(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	sort.Strings(want)
	if len(got) == 0 && len(want) == 0 {
		return
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got  %v\n want %v", what, got, want)
	}
}

func apiStatus(err error) int {
	if ae, ok := err.(*APIError); ok {
		return ae.Status
	}
	return 0
}

func TestCreateWorkspaceRendersEverything(t *testing.T) {
	h := newHarness(t)
	v := h.create("demo", 2)
	if v.Phase != "Starting" || v.Replicas != 2 {
		t.Errorf("new workspace: phase=%s replicas=%d", v.Phase, v.Replicas)
	}

	wantNames(t, "configmaps", h.names("configmaps"), "ssh-trust.demo", "workspace.demo")
	wantNames(t, "secrets", h.names("secrets"), "ssh-host.demo")
	wantNames(t, "services", h.names("services"), "demo-0", "demo-1", "demo-hl")
	wantNames(t, "statefulsets", h.names("statefulsets"), "demo")
	wantNames(t, "virtualservices", h.names("virtualservices"), "demo-0-http", "demo-0-ssh", "demo-1-http", "demo-1-ssh")
	wantNames(t, "gateways", h.names("gateways"), "demo-ssh")

	sts := h.fake.Object("statefulsets", testNS, "demo")
	c := get(sts, "spec", "template", "spec", "containers", 0).(map[string]any)
	if c["image"] != "podforge/devbox:test" {
		t.Errorf("image = %v", c["image"])
	}
	sc := c["securityContext"].(map[string]any)
	if sc["allowPrivilegeEscalation"] != false || sc["readOnlyRootFilesystem"] != true {
		t.Errorf("container is not locked down: %v", sc)
	}
	if got := get(sts, "spec", "template", "spec", "automountServiceAccountToken"); got != false {
		t.Errorf("dev pods must not get a service account token, got %v", got)
	}
	if got := get(sts, "spec", "template", "spec", "securityContext", "runAsNonRoot"); got != true {
		t.Errorf("runAsNonRoot = %v", got)
	}
	if got := get(c, "resources", "limits"); !reflect.DeepEqual(got, map[string]any{"cpu": "500m", "memory": "512Mi"}) {
		t.Errorf("limits = %v", got)
	}
	if got := get(c, "resources", "requests"); !reflect.DeepEqual(got, map[string]any{"cpu": "125m", "memory": "256Mi"}) {
		t.Errorf("requests = %v", got)
	}
	// Volume file modes are decimal in JSON: 0444 and 0440.
	if got := get(sts, "spec", "template", "spec", "volumes", 0, "configMap", "defaultMode"); got != float64(292) {
		t.Errorf("trust volume mode = %v, want 292 (0444)", got)
	}
	if got := get(sts, "spec", "template", "spec", "volumes", 1, "secret", "defaultMode"); got != float64(288) {
		t.Errorf("host key volume mode = %v, want 288 (0440)", got)
	}

	// Every child is owned by the record so deleting the record removes it.
	recUID := get(h.fake.Object("configmaps", testNS, "workspace.demo"), "metadata", "uid")
	for _, ref := range [][2]string{
		{"statefulsets", "demo"}, {"services", "demo-hl"}, {"services", "demo-1"}, {"secrets", "ssh-host.demo"},
		{"configmaps", "ssh-trust.demo"}, {"virtualservices", "demo-0-http"}, {"virtualservices", "demo-1-ssh"}, {"gateways", "demo-ssh"},
	} {
		if got := get(h.fake.Object(ref[0], testNS, ref[1]), "metadata", "ownerReferences", 0, "uid"); got != recUID {
			t.Errorf("%s/%s is not owned by the workspace record (owner uid %v)", ref[0], ref[1], got)
		}
	}

	// Routing.
	httpRoute := h.fake.Object("virtualservices", testNS, "demo-1-http")
	if got := get(httpRoute, "spec", "hosts", 0); got != "demo-1.podforge.localhost" {
		t.Errorf("http host = %v", got)
	}
	if got := get(httpRoute, "spec", "gateways", 0); got != "istio-ingress/podforge-gateway" {
		t.Errorf("http gateway = %v", got)
	}
	if got := get(httpRoute, "spec", "http", 0, "route", 0, "destination", "host"); got != "demo-1" {
		t.Errorf("http destination = %v", got)
	}
	sshRoute := h.fake.Object("virtualservices", testNS, "demo-1-ssh")
	if got := get(sshRoute, "spec", "gateways", 0); got != testNS+"/demo-ssh" {
		t.Errorf("ssh gateway = %v", got)
	}
	if got := get(sshRoute, "spec", "tcp", 0, "route", 0, "destination", "port", "number"); got != float64(2222) {
		t.Errorf("ssh destination port = %v", got)
	}
	gw := h.fake.Object("gateways", testNS, "demo-ssh")
	servers := get(gw, "spec", "servers").([]any)
	if len(servers) != 2 {
		t.Fatalf("ssh gateway has %d servers, want one per pod", len(servers))
	}
	if got := get(gw, "spec", "servers", 1, "hosts", 0); got != testNS+"/demo-1.ssh.podforge.localhost" {
		t.Errorf("ssh server host = %v", got)
	}
	if got := get(gw, "spec", "servers", 1, "tls", "mode"); got != "SIMPLE" {
		t.Errorf("ssh server must terminate TLS, mode = %v", got)
	}
	if a, b := get(gw, "spec", "servers", 0, "port", "name"), get(gw, "spec", "servers", 1, "port", "name"); a == b {
		t.Errorf("port names within a Gateway must be unique, both are %v", a)
	}
	podSvc := h.fake.Object("services", testNS, "demo-1")
	if got := get(podSvc, "spec", "selector", "statefulset.kubernetes.io/pod-name"); got != "demo-1" {
		t.Errorf("pod service selects %v", got)
	}

	// SSH trust: CA key present, nobody authorised yet.
	trust := h.fake.Object("configmaps", testNS, "ssh-trust.demo")
	if got := get(trust, "data", "user_ca.pub").(string); !strings.HasPrefix(got, "ssh-ed25519 ") || !strings.HasSuffix(got, "\n") {
		t.Errorf("user_ca.pub = %q", got)
	}
	for _, line := range strings.Split(get(trust, "data", "authorized_principals").(string), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			t.Errorf("a new workspace must not authorise anyone, found %q", line)
		}
	}
}

func TestPodsBecomeRunning(t *testing.T) {
	h := newHarness(t)
	h.create("demo", 2)
	h.settle()
	v := h.workspace("demo")
	if v.Phase != "Running" || v.ReadyReplicas != 2 || len(v.Pods) != 2 {
		t.Fatalf("phase=%s ready=%d pods=%d message=%q", v.Phase, v.ReadyReplicas, len(v.Pods), v.Message)
	}
	p := v.Pods[1]
	if p.Name != "demo-1" || p.Index != 1 || p.Phase != "Running" || !p.Ready {
		t.Errorf("pod view: %+v", p)
	}
	if p.HTTPURL != "https://demo-1.podforge.localhost:8443" || p.SSHHost != "demo-1.ssh.podforge.localhost" {
		t.Errorf("pod addresses: %s %s", p.HTTPURL, p.SSHHost)
	}
	wantNames(t, "home claims", h.names("persistentvolumeclaims"), "home-demo-0", "home-demo-1")
}

func TestImagePullFailureIsReported(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.CreateWorkspace(context.Background(), CreateWorkspaceRequest{Name: "broken", Image: "registry.example/does-not-exist:1"}); err != nil {
		t.Fatal(err)
	}
	h.settle()
	v := h.workspace("broken")
	if v.Phase != "Error" || !strings.Contains(v.Message, "ImagePullBackOff") {
		t.Errorf("phase=%s message=%q", v.Phase, v.Message)
	}
}

func TestScaleStopStartRestart(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("demo", 1)
	h.settle()

	if v, err := h.svc.Scale(ctx, "demo", 3); err != nil {
		t.Fatal(err)
	} else if v.Phase != "Scaling" {
		t.Errorf("phase right after scaling up = %s, want Scaling", v.Phase)
	}
	wantNames(t, "services after scale up", h.names("services"), "demo-0", "demo-1", "demo-2", "demo-hl")
	if n := len(get(h.fake.Object("gateways", testNS, "demo-ssh"), "spec", "servers").([]any)); n != 3 {
		t.Errorf("gateway servers = %d, want 3", n)
	}
	h.settle()
	if v := h.workspace("demo"); v.Phase != "Running" || v.ReadyReplicas != 3 {
		t.Errorf("after scale up: %s %d", v.Phase, v.ReadyReplicas)
	}

	if _, err := h.svc.Scale(ctx, "demo", 1); err != nil {
		t.Fatal(err)
	}
	wantNames(t, "services after scale down", h.names("services"), "demo-0", "demo-hl")
	wantNames(t, "routes after scale down", h.names("virtualservices"), "demo-0-http", "demo-0-ssh")
	h.settle()
	// Home volumes of removed replicas are kept until someone deletes them.
	wantNames(t, "claims after scale down", h.names("persistentvolumeclaims"), "home-demo-0", "home-demo-1", "home-demo-2")

	if _, err := h.svc.Scale(ctx, "demo", 6); apiStatus(err) != 400 {
		t.Errorf("scale above maxReplicas: want 400, got %v", err)
	}
	if _, err := h.svc.Scale(ctx, "nope", 1); apiStatus(err) != 404 {
		t.Errorf("scale missing workspace: want 404, got %v", err)
	}

	stopped, err := h.svc.Stop(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	if !stopped.Stopped || stopped.Replicas != 1 {
		t.Errorf("stop must remember the replica count: %+v", stopped)
	}
	if got := get(h.fake.Object("statefulsets", testNS, "demo"), "spec", "replicas"); got != float64(0) {
		t.Errorf("statefulset replicas after stop = %v", got)
	}
	wantNames(t, "gateways while stopped", h.names("gateways"))
	wantNames(t, "services while stopped", h.names("services"), "demo-hl")
	h.settle()
	if v := h.workspace("demo"); v.Phase != "Stopped" {
		t.Errorf("phase after stop = %s", v.Phase)
	}
	if _, err := h.svc.Restart(ctx, "demo"); apiStatus(err) != 409 {
		t.Errorf("restart while stopped: want 409, got %v", err)
	}

	if _, err := h.svc.Start(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	h.settle()
	if v := h.workspace("demo"); v.Phase != "Running" || v.ReadyReplicas != 1 {
		t.Errorf("after start: %s %d", v.Phase, v.ReadyReplicas)
	}
	wantNames(t, "gateways after start", h.names("gateways"), "demo-ssh")

	before := get(h.fake.Object("pods", testNS, "demo-0"), "metadata", "uid")
	h.clock = h.clock.Add(time.Minute)
	if _, err := h.svc.Restart(ctx, "demo"); err != nil {
		t.Fatal(err)
	}
	if got := get(h.fake.Object("statefulsets", testNS, "demo"), "spec", "template", "metadata", "annotations", annRestartedAt); got == nil {
		t.Error("restart must stamp the pod template")
	}
	if v := h.workspace("demo"); v.Phase != "Updating" {
		t.Errorf("phase right after restart = %s, want Updating", v.Phase)
	}
	h.fake.StartDelay = time.Minute // keep the replacement pod Pending for a while
	h.fake.Step()
	if v := h.workspace("demo"); v.Phase != "Updating" {
		t.Errorf("phase while the pod is being replaced = %s, want Updating", v.Phase)
	}
	h.clock = h.clock.Add(2 * time.Minute)
	h.settle()
	if v := h.workspace("demo"); v.Phase != "Running" {
		t.Errorf("phase after the rollout = %s, want Running", v.Phase)
	}
	if after := get(h.fake.Object("pods", testNS, "demo-0"), "metadata", "uid"); after == before {
		t.Error("restart did not replace the pod")
	}
}

func TestDeletePod(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("demo", 2)
	h.create("other", 1)
	h.settle()
	if err := h.svc.DeletePod(ctx, "demo", "other-0"); apiStatus(err) != 404 {
		t.Errorf("deleting another workspace's pod: want 404, got %v", err)
	}
	if err := h.svc.DeletePod(ctx, "demo", "demo-7"); apiStatus(err) != 404 {
		t.Errorf("deleting a pod beyond replicas: want 404, got %v", err)
	}
	if err := h.svc.DeletePod(ctx, "demo", "demo-1"); err != nil {
		t.Fatal(err)
	}
	wantNames(t, "pods", h.names("pods"), "demo-0", "other-0")
	h.settle()
	wantNames(t, "pods after recreate", h.names("pods"), "demo-0", "demo-1", "other-0")
}

func TestVolumes(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("demo", 1)

	if _, err := h.svc.CreateVolume(ctx, CreateVolumeRequest{Name: "datasets", Size: "5Gi"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.svc.CreateVolume(ctx, CreateVolumeRequest{Name: "datasets", Size: "5Gi"}); apiStatus(err) != 409 {
		t.Errorf("duplicate volume: want 409, got %v", err)
	}
	if _, err := h.svc.CreateVolume(ctx, CreateVolumeRequest{Name: "huge", Size: "500Gi"}); apiStatus(err) != 400 {
		t.Errorf("oversized volume: want 400, got %v", err)
	}
	for _, bad := range []string{"/etc/ssh", "/home/dev", "/usr/local", "relative", "/data/../etc", "/run/x", "/data/", "/tmp"} {
		if _, err := h.svc.AttachVolume(ctx, "demo", VolumeMount{Name: "datasets", MountPath: bad}); apiStatus(err) != 400 {
			t.Errorf("mount path %q: want 400, got %v", bad, err)
		}
	}
	if _, err := h.svc.AttachVolume(ctx, "demo", VolumeMount{Name: "missing", MountPath: "/data"}); apiStatus(err) != 400 {
		t.Errorf("attaching a missing volume: want 400, got %v", err)
	}

	v, err := h.svc.AttachVolume(ctx, "demo", VolumeMount{Name: "datasets", MountPath: "/data", ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(v.Volumes) != 1 || v.Volumes[0].MountPath != "/data" {
		t.Errorf("volumes after attach: %+v", v.Volumes)
	}
	sts := h.fake.Object("statefulsets", testNS, "demo")
	vols := get(sts, "spec", "template", "spec", "volumes").([]any)
	last := vols[len(vols)-1].(map[string]any)
	if get(last, "persistentVolumeClaim", "claimName") != "vol-datasets" || get(last, "persistentVolumeClaim", "readOnly") != true {
		t.Errorf("pod volume: %v", last)
	}
	if _, err := h.svc.AttachVolume(ctx, "demo", VolumeMount{Name: "datasets", MountPath: "/other"}); apiStatus(err) != 409 {
		t.Errorf("attaching twice: want 409, got %v", err)
	}
	if err := h.svc.DeleteVolume(ctx, "vol-datasets"); apiStatus(err) != 409 {
		t.Errorf("deleting an attached volume: want 409, got %v", err)
	}

	h.settle()
	list, err := h.svc.ListVolumes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Kind != "shared" || list[0].Name != "datasets" || len(list[0].AttachedTo) != 1 || list[0].Deletable {
		t.Errorf("volume list: %+v", list)
	}
	if list[1].Kind != "home" || list[1].Workspace != "demo" || list[1].Deletable || !list[1].InUse {
		t.Errorf("home volume: %+v", list[1])
	}
	if err := h.svc.DeleteVolume(ctx, "home-demo-0"); apiStatus(err) != 409 {
		t.Errorf("deleting a home volume in use: want 409, got %v", err)
	}

	if _, err := h.svc.DetachVolume(ctx, "demo", "datasets"); err != nil {
		t.Fatal(err)
	}
	sts = h.fake.Object("statefulsets", testNS, "demo")
	if n := len(get(sts, "spec", "template", "spec", "volumes").([]any)); n != 4 {
		t.Errorf("detach must remove the pod volume; %d volumes left", n)
	}
	if _, err := h.svc.DetachVolume(ctx, "demo", "datasets"); apiStatus(err) != 404 {
		t.Errorf("detaching twice: want 404, got %v", err)
	}
	if err := h.svc.DeleteVolume(ctx, "vol-datasets"); err != nil {
		t.Errorf("deleting a detached volume: %v", err)
	}
	if err := h.svc.DeleteVolume(ctx, "ssh-host.demo"); apiStatus(err) != 404 {
		t.Errorf("the volume API must not reach other objects, got %v", err)
	}
}

func TestDeleteWorkspace(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("keep", 1)
	h.create("gone", 2)
	h.settle()

	if err := h.svc.DeleteWorkspace(ctx, "gone", false); err != nil {
		t.Fatal(err)
	}
	h.settle()
	wantNames(t, "statefulsets", h.names("statefulsets"), "keep")
	wantNames(t, "services", h.names("services"), "keep-0", "keep-hl")
	wantNames(t, "secrets", h.names("secrets"), "ssh-host.keep")
	wantNames(t, "routes", h.names("virtualservices"), "keep-0-http", "keep-0-ssh")
	wantNames(t, "gateways", h.names("gateways"), "keep-ssh")
	wantNames(t, "pods", h.names("pods"), "keep-0")
	// Without purge the data survives and becomes deletable.
	wantNames(t, "claims", h.names("persistentvolumeclaims"), "home-gone-0", "home-gone-1", "home-keep-0")
	if err := h.svc.DeleteVolume(ctx, "home-gone-1"); err != nil {
		t.Errorf("orphaned home volume should be deletable: %v", err)
	}

	if err := h.svc.DeleteWorkspace(ctx, "keep", true); err != nil {
		t.Fatal(err)
	}
	h.settle()
	wantNames(t, "claims after purge", h.names("persistentvolumeclaims"), "home-gone-0")
	if err := h.svc.DeleteWorkspace(ctx, "keep", false); apiStatus(err) != 404 {
		t.Errorf("deleting twice: want 404, got %v", err)
	}
}

func principalsOf(h *harness, ws string) []string {
	trust := h.fake.Object("configmaps", testNS, "ssh-trust."+ws)
	var out []string
	for _, line := range strings.Split(get(trust, "data", "authorized_principals").(string), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

func TestCertificateLifecycle(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("alpha", 1)
	h.create("beta", 1)
	h.settle()

	issued, err := h.svc.IssueCertificate(ctx, IssueCertRequest{
		Label: "alice-laptop", PublicKey: "ssh-ed25519 AAAAalice", Workspaces: []string{"alpha"},
	})
	if err != nil {
		t.Fatal(err)
	}
	cert := issued.Certificate
	if issued.PrivateKey != "" {
		t.Error("no private key may be returned when the user supplied a public key")
	}
	if cert.Status != "active" || cert.Principal != "podforge-cert-"+cert.ID || !strings.Contains(cert.KeyID, cert.ID) {
		t.Errorf("certificate: %+v", cert)
	}
	if got := cert.ValidBefore.Sub(h.clock); got != 8*time.Hour {
		t.Errorf("default ttl = %v, want 8h", got)
	}
	req := h.signer.userCerts[0]
	if len(req.Principals) != 1 || req.Principals[0] != cert.Principal {
		t.Errorf("signer was asked for principals %v", req.Principals)
	}
	if strings.Contains(strings.Join(req.Extensions, ","), "agent") {
		t.Errorf("agent forwarding must be opt-in: %v", req.Extensions)
	}
	wantNames(t, "alpha principals", principalsOf(h, "alpha"), cert.Principal)
	wantNames(t, "beta principals", principalsOf(h, "beta"))
	// The running pod is nudged so the kubelet refreshes the mounted file now.
	if got := get(h.fake.Object("pods", testNS, "alpha-0"), "metadata", "annotations", annTrustSyncedAt); got == nil {
		t.Error("pod was not nudged after its trust changed")
	}
	if v := h.workspace("alpha"); v.Certificates != 1 {
		t.Errorf("workspace shows %d certificates", v.Certificates)
	}

	// Re-assign to both, then to beta only.
	if _, err := h.svc.AssignCertificate(ctx, cert.ID, []string{"alpha", "beta", "beta"}); err != nil {
		t.Fatal(err)
	}
	wantNames(t, "beta principals", principalsOf(h, "beta"), cert.Principal)
	if _, err := h.svc.AssignCertificate(ctx, cert.ID, []string{"beta"}); err != nil {
		t.Fatal(err)
	}
	wantNames(t, "alpha principals after unassign", principalsOf(h, "alpha"))
	if _, err := h.svc.AssignCertificate(ctx, cert.ID, []string{"missing"}); apiStatus(err) != 404 {
		t.Errorf("assigning to a missing workspace: want 404, got %v", err)
	}

	// A generated key is returned exactly once and never stored.
	gen, err := h.svc.IssueCertificate(ctx, IssueCertRequest{Label: "ci", GenerateKey: true, Workspaces: []string{"beta"}, AgentForwarding: true, TTLSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(gen.PrivateKey, "PRIVATE KEY") {
		t.Error("generated private key missing from the response")
	}
	for _, o := range h.fake.Dump() {
		b, _ := json.Marshal(o)
		if bytes.Contains(b, []byte("generated\\n")) {
			t.Errorf("the generated private key was stored in %v", get(o, "metadata", "name"))
		}
	}
	if !strings.Contains(strings.Join(h.signer.userCerts[1].Extensions, ","), "permit-agent-forwarding") {
		t.Error("agent forwarding was requested but not passed to the signer")
	}
	wantNames(t, "beta principals with two certs", principalsOf(h, "beta"), cert.Principal, gen.Certificate.Principal)

	// Revoke: gone from the pod's trust at once, record kept for the audit trail.
	if deleted, err := h.svc.RevokeCertificate(ctx, cert.ID); err != nil || deleted {
		t.Fatalf("revoke: deleted=%v err=%v", deleted, err)
	}
	wantNames(t, "beta principals after revoke", principalsOf(h, "beta"), gen.Certificate.Principal)
	list, _ := h.svc.ListCertificates(ctx)
	if len(list) != 2 {
		t.Fatalf("certificates listed: %d", len(list))
	}
	for _, c := range list {
		if c.ID == cert.ID && c.Status != "revoked" {
			t.Errorf("status after revoke = %s", c.Status)
		}
	}
	if _, err := h.svc.AssignCertificate(ctx, cert.ID, []string{"alpha"}); apiStatus(err) != 409 {
		t.Errorf("assigning a revoked certificate: want 409, got %v", err)
	}
	if deleted, err := h.svc.RevokeCertificate(ctx, cert.ID); err != nil || !deleted {
		t.Errorf("second revoke should delete the record: deleted=%v err=%v", deleted, err)
	}

	// Expiry removes the principal at the next resync, and old records go away.
	h.clock = h.clock.Add(2 * time.Hour)
	h.svc.ReconcileAll(ctx)
	wantNames(t, "beta principals after expiry", principalsOf(h, "beta"))
	h.clock = h.clock.Add(8 * 24 * time.Hour)
	h.svc.ReconcileAll(ctx)
	if list, _ := h.svc.ListCertificates(ctx); len(list) != 0 {
		t.Errorf("expired records should be cleaned up, %d left", len(list))
	}

	for name, bad := range map[string]IssueCertRequest{
		"no key":        {Label: "x"},
		"both":          {Label: "x", PublicKey: "ssh-ed25519 AAAA", GenerateKey: true},
		"bad label":     {Label: "has space", GenerateKey: true},
		"ttl too long":  {Label: "x", GenerateKey: true, TTLSeconds: 8 * 24 * 3600},
		"ttl too short": {Label: "x", GenerateKey: true, TTLSeconds: 5},
	} {
		if _, err := h.svc.IssueCertificate(ctx, bad); apiStatus(err) != 400 {
			t.Errorf("%s: want 400, got %v", name, err)
		}
	}
}

func TestDeletedWorkspaceIsDroppedFromCertificates(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("alpha", 1)
	h.create("beta", 1)
	issued, err := h.svc.IssueCertificate(ctx, IssueCertRequest{Label: "a", GenerateKey: true, Workspaces: []string{"alpha", "beta"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.svc.DeleteWorkspace(ctx, "alpha", false); err != nil {
		t.Fatal(err)
	}
	h.svc.ReconcileAll(ctx)
	list, _ := h.svc.ListCertificates(ctx)
	if len(list) != 1 || !reflect.DeepEqual(list[0].Workspaces, []string{"beta"}) {
		t.Errorf("assignments after workspace deletion: %+v", list)
	}
	// Recreating a workspace with the same name must not inherit old access.
	h.create("alpha", 1)
	wantNames(t, "alpha principals after recreate", principalsOf(h, "alpha"))
	_ = issued
}

func TestHostCertificateRenewal(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("demo", 1)
	hash := func() any {
		return get(h.fake.Object("statefulsets", testNS, "demo"), "spec", "template", "metadata", "annotations", annHostCert)
	}
	first := hash()
	h.svc.ReconcileAll(ctx)
	if h.signer.hostCerts != 1 || hash() != first {
		t.Fatalf("a fresh certificate must not be re-issued (issued %d)", h.signer.hostCerts)
	}
	key := get(h.fake.Object("secrets", testNS, "ssh-host.demo"), "data", hostKeyFile)

	h.clock = h.clock.Add(340 * 24 * time.Hour) // inside the 30 day renewal window
	h.svc.ReconcileAll(ctx)
	if h.signer.hostCerts != 2 {
		t.Fatalf("certificate close to expiry was not renewed (issued %d)", h.signer.hostCerts)
	}
	if hash() == first {
		t.Error("a renewed host certificate must roll the pods")
	}
	sec := h.fake.Object("secrets", testNS, "ssh-host.demo")
	if get(sec, "data", hostKeyFile) != key {
		t.Error("renewal must keep the host key")
	}
	h.svc.ReconcileAll(ctx)
	if h.signer.hostCerts != 2 {
		t.Errorf("renewal repeated (issued %d)", h.signer.hostCerts)
	}
}

// Replacing the host CA must not leave workspaces with certificates that
// clients (who trust only the new CA) reject.
func TestHostCertificateFollowsTheHostCA(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("demo", 1)
	hash := func() any {
		return get(h.fake.Object("statefulsets", testNS, "demo"), "spec", "template", "metadata", "annotations", annHostCert)
	}
	first := hash()
	key := get(h.fake.Object("secrets", testNS, "ssh-host.demo"), "data", hostKeyFile)
	if got := get(h.fake.Object("secrets", testNS, "ssh-host.demo"), "metadata", "annotations", annHostCA); got != "SHA256:host" {
		t.Fatalf("the secret must record which CA signed the certificate, got %v", got)
	}

	h.signer.hostCA = "SHA256:replaced"
	h.clock = h.clock.Add(10 * time.Minute) // past the provisioner's CA cache
	h.svc.ReconcileAll(ctx)
	if h.signer.hostCerts != 2 {
		t.Fatalf("certificate from the old CA was not re-issued (issued %d)", h.signer.hostCerts)
	}
	if hash() == first {
		t.Error("a re-issued host certificate must roll the pods")
	}
	sec := h.fake.Object("secrets", testNS, "ssh-host.demo")
	if get(sec, "data", hostKeyFile) != key {
		t.Error("re-issuing must keep the host key")
	}
	if got := get(sec, "metadata", "annotations", annHostCA); got != "SHA256:replaced" {
		t.Errorf("recorded CA = %v", got)
	}
	h.svc.ReconcileAll(ctx)
	if h.signer.hostCerts != 2 {
		t.Errorf("re-issue repeated (issued %d)", h.signer.hostCerts)
	}
}

func TestResyncRepairsDrift(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.create("demo", 1)
	c := kube.New(kube.Options{BaseURL: h.svc.kube.BaseURL()})
	for _, d := range []struct {
		gvr  kube.GVR
		name string
	}{{kube.Services, "demo-0"}, {kube.VirtualServices, "demo-0-ssh"}, {kube.Gateways, "demo-ssh"}, {kube.ConfigMaps, "ssh-trust.demo"}} {
		if err := c.Delete(ctx, d.gvr, testNS, d.name); err != nil {
			t.Fatal(err)
		}
	}
	h.svc.ReconcileAll(ctx)
	wantNames(t, "services", h.names("services"), "demo-0", "demo-hl")
	wantNames(t, "routes", h.names("virtualservices"), "demo-0-http", "demo-0-ssh")
	wantNames(t, "gateways", h.names("gateways"), "demo-ssh")
	wantNames(t, "configmaps", h.names("configmaps"), "ssh-trust.demo", "workspace.demo")
}

func TestCreateValidationAndRollback(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	bad := map[string]CreateWorkspaceRequest{
		"empty name":      {},
		"upper case":      {Name: "Demo"},
		"starts w/ digit": {Name: "1demo"},
		"too long":        {Name: strings.Repeat("a", 25)},
		"dots":            {Name: "a.b"},
		"image":           {Name: "ok", Image: "evil/image:latest"},
		"replicas":        {Name: "ok", Replicas: 9},
		"cpu":             {Name: "ok", CPU: "64"},
		"cpu format":      {Name: "ok", CPU: "0.5"},
		"memory":          {Name: "ok", Memory: "64Gi"},
		"memory format":   {Name: "ok", Memory: "1G"},
		"home":            {Name: "ok", HomeSize: "1Ti"},
	}
	for name, req := range bad {
		if _, err := h.svc.CreateWorkspace(ctx, req); apiStatus(err) != 400 {
			t.Errorf("%s: want 400, got %v", name, err)
		}
	}
	wantNames(t, "nothing may be created by rejected requests", h.names("configmaps"))

	h.create("demo", 1)
	if _, err := h.svc.CreateWorkspace(ctx, CreateWorkspaceRequest{Name: "demo"}); apiStatus(err) != 409 {
		t.Errorf("duplicate: want 409, got %v", err)
	}

	// Without the Istio CRDs the workspace cannot be routed: fail clearly and
	// leave nothing behind.
	h.fake.Disabled["virtualservices"] = true
	_, err := h.svc.CreateWorkspace(ctx, CreateWorkspaceRequest{Name: "norouting"})
	if err == nil || !strings.Contains(err.Error(), "Istio") {
		t.Errorf("want an error that mentions Istio, got %v", err)
	}
	h.settle()
	wantNames(t, "statefulsets after rollback", h.names("statefulsets"), "demo")
	wantNames(t, "secrets after rollback", h.names("secrets"), "ssh-host.demo")
}

func TestWorkspaceLimit(t *testing.T) {
	h := newHarness(t)
	h.cfg.Workspaces.MaxWorkspaces = 2
	h.create("a", 1)
	h.create("b", 1)
	if _, err := h.svc.CreateWorkspace(context.Background(), CreateWorkspaceRequest{Name: "c"}); apiStatus(err) != 409 {
		t.Errorf("want 409 at the workspace limit, got %v", err)
	}
}

func TestRoutingCanBeDisabled(t *testing.T) {
	h := newHarness(t)
	h.cfg.Gateway.Enabled = false
	h.fake.Disabled["virtualservices"], h.fake.Disabled["gateways"] = true, true
	h.create("demo", 1)
	if _, err := h.svc.Stop(context.Background(), "demo"); err != nil {
		t.Fatalf("stop without Istio: %v", err)
	}
	wantNames(t, "services", h.names("services"), "demo-hl")
}

// ---- HTTP API ----------------------------------------------------------------

type apiClient struct {
	t    *testing.T
	base string
	hc   *http.Client
}

func newAPI(t *testing.T, h *harness) *apiClient {
	t.Helper()
	auth, err := NewAuth(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	// httptest serves plain HTTP; a Secure cookie would never be sent back.
	auth.secure = false
	srv := httptest.NewServer(h.svc.Handler(auth))
	t.Cleanup(srv.Close)
	jar, _ := cookiejar.New(nil)
	return &apiClient{t: t, base: srv.URL, hc: &http.Client{Jar: jar}}
}

func (c *apiClient) do(method, path string, body any, mutate func(*http.Request)) (int, map[string]any) {
	c.t.Helper()
	var rdr io.Reader
	if body != nil {
		switch b := body.(type) {
		case string:
			rdr = strings.NewReader(b)
		default:
			raw, _ := json.Marshal(b)
			rdr = bytes.NewReader(raw)
		}
	}
	req, err := http.NewRequest(method, c.base+path, rdr)
	if err != nil {
		c.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-Requested-With", "podforge")
	if mutate != nil {
		mutate(req)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if out == nil {
		out = map[string]any{"raw": string(raw)}
	}
	return resp.StatusCode, out
}

func (c *apiClient) login() {
	c.t.Helper()
	if code, body := c.do("POST", "/api/v1/session", map[string]string{"token": "correct-horse-battery-staple"}, nil); code != 200 {
		c.t.Fatalf("login: %d %v", code, body)
	}
}

func TestAPIRequiresSession(t *testing.T) {
	h := newHarness(t)
	c := newAPI(t, h)
	for _, ep := range [][2]string{
		{"GET", "/api/v1/meta"}, {"GET", "/api/v1/workspaces"}, {"POST", "/api/v1/workspaces"},
		{"DELETE", "/api/v1/workspaces/demo"}, {"GET", "/api/v1/volumes"}, {"GET", "/api/v1/certificates"},
		{"POST", "/api/v1/certificates"}, {"GET", "/api/v1/certificates/0123456789/download"},
	} {
		if code, _ := c.do(ep[0], ep[1], nil, nil); code != 401 {
			t.Errorf("%s %s without a session: got %d, want 401", ep[0], ep[1], code)
		}
	}
	if code, body := c.do("GET", "/api/v1/session", nil, nil); code != 200 || body["authenticated"] != false {
		t.Errorf("session probe: %d %v", code, body)
	}
	if code, _ := c.do("POST", "/api/v1/session", map[string]string{"token": "wrong-wrong-wrong-wrong"}, nil); code != 401 {
		t.Errorf("wrong token: got %d, want 401", code)
	}
	c.login()
	if code, body := c.do("GET", "/api/v1/session", nil, nil); code != 200 || body["authenticated"] != true {
		t.Errorf("session after login: %d %v", code, body)
	}
	if code, _ := c.do("GET", "/api/v1/workspaces", nil, nil); code != 200 {
		t.Errorf("list with a session: got %d", code)
	}
	if code, _ := c.do("DELETE", "/api/v1/session", nil, nil); code != 200 {
		t.Errorf("logout: got %d", code)
	}
	if code, _ := c.do("GET", "/api/v1/workspaces", nil, nil); code != 401 {
		t.Errorf("after logout: got %d, want 401", code)
	}
}

func TestAPIRejectsCrossSiteAndMalformedRequests(t *testing.T) {
	h := newHarness(t)
	c := newAPI(t, h)
	c.login()
	body := map[string]any{"name": "demo"}

	checks := map[string]struct {
		mutate func(*http.Request)
		body   any
		want   int
	}{
		"no csrf header":    {func(r *http.Request) { r.Header.Del("X-Requested-With") }, body, 403},
		"cross-site fetch":  {func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }, body, 403},
		"foreign origin":    {func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, body, 403},
		"form content type": {func(r *http.Request) { r.Header.Set("Content-Type", "text/plain") }, body, 415},
		"unknown field":     {nil, map[string]any{"name": "demo", "privileged": true}, 400},
		"not json":          {nil, "{", 400},
		"trailing data":     {nil, `{"name":"demo"}{"name":"x"}`, 400},
		"too large":         {nil, `{"name":"` + strings.Repeat("a", 70<<10) + `"}`, 413},
	}
	for name, tc := range checks {
		if code, resp := c.do("POST", "/api/v1/workspaces", tc.body, tc.mutate); code != tc.want {
			t.Errorf("%s: got %d %v, want %d", name, code, resp, tc.want)
		}
	}
	wantNames(t, "nothing created", h.names("statefulsets"))

	same := func(r *http.Request) {
		r.Header.Set("Origin", "http://"+r.Host)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	if code, resp := c.do("POST", "/api/v1/workspaces", body, same); code != 201 {
		t.Errorf("same-origin create: got %d %v", code, resp)
	}
}

func TestAPILoginRateLimit(t *testing.T) {
	h := newHarness(t)
	c := newAPI(t, h)
	for i := 0; i < maxLoginFailuresPerMinute; i++ {
		c.do("POST", "/api/v1/session", map[string]string{"token": "nope-nope-nope-nope"}, nil)
	}
	if code, _ := c.do("POST", "/api/v1/session", map[string]string{"token": "correct-horse-battery-staple"}, nil); code != 429 {
		t.Errorf("after too many failures even the right token must wait: got %d", code)
	}
}

func TestAPISessionCookieCannotBeForged(t *testing.T) {
	h := newHarness(t)
	auth, err := NewAuth(h.cfg)
	if err != nil {
		t.Fatal(err)
	}
	value, _, _ := auth.newSession()
	req := func(v string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.AddCookie(&http.Cookie{Name: auth.cookieName(), Value: v})
		return r
	}
	if _, ok := auth.sessionExpiry(req(value)); !ok {
		t.Fatal("a fresh session must be accepted")
	}
	parts := strings.Split(value, ".")
	parts[1] = "99999999999" // push the expiry far into the future
	if _, ok := auth.sessionExpiry(req(strings.Join(parts, "."))); ok {
		t.Error("a tampered expiry was accepted")
	}
	auth.now = func() time.Time { return time.Now().Add(13 * time.Hour) }
	if _, ok := auth.sessionExpiry(req(value)); ok {
		t.Error("an expired session was accepted")
	}
	if !strings.HasPrefix(auth.cookieName(), "__Host-") {
		t.Errorf("production cookie name %q must use the __Host- prefix", auth.cookieName())
	}
}

func TestAPIEndToEnd(t *testing.T) {
	h := newHarness(t)
	c := newAPI(t, h)
	c.login()

	code, meta := c.do("GET", "/api/v1/meta", nil, nil)
	if code != 200 || get(meta, "ssh", "user") != "dev" || !strings.HasPrefix(get(meta, "ssh", "knownHosts").(string), "@cert-authority *.ssh.podforge.localhost ssh-ed25519 ") {
		t.Fatalf("meta: %d %v", code, meta)
	}
	if setup, _ := get(meta, "ssh", "clientSetup").(string); !strings.Contains(setup, get(meta, "ssh", "knownHosts").(string)) ||
		!strings.Contains(setup, "Host *.ssh.podforge.localhost\n") {
		t.Fatalf("meta.ssh.clientSetup does not carry the known_hosts line and the Host block: %q", setup)
	}
	if code, body := c.do("POST", "/api/v1/volumes", map[string]any{"name": "data", "size": "1Gi"}, nil); code != 201 {
		t.Fatalf("create volume: %d %v", code, body)
	}
	code, ws := c.do("POST", "/api/v1/workspaces", map[string]any{
		"name": "demo", "replicas": 2, "cpu": "1", "memory": "1Gi", "homeSize": "1Gi",
		"volumes": []map[string]any{{"name": "data", "mountPath": "/data"}},
	}, nil)
	if code != 201 || ws["name"] != "demo" {
		t.Fatalf("create workspace: %d %v", code, ws)
	}
	h.settle()
	code, list := c.do("GET", "/api/v1/workspaces", nil, nil)
	if code != 200 || get(list, "items", 0, "phase") != "Running" || get(list, "items", 0, "pods", 1, "sshHost") != "demo-1.ssh.podforge.localhost" {
		t.Fatalf("list: %d %v", code, list)
	}
	if code, body := c.do("POST", "/api/v1/workspaces/demo/scale", map[string]any{"replicas": 1}, nil); code != 200 || body["replicas"] != float64(1) {
		t.Errorf("scale: %d %v", code, body)
	}
	if code, body := c.do("POST", "/api/v1/workspaces/demo/scale", map[string]any{}, nil); code != 400 {
		t.Errorf("scale without replicas: %d %v", code, body)
	}
	code, issued := c.do("POST", "/api/v1/certificates", map[string]any{"label": "me", "generateKey": true, "workspaces": []string{"demo"}}, nil)
	if code != 201 || !strings.Contains(issued["privateKey"].(string), "PRIVATE KEY") {
		t.Fatalf("issue: %d %v", code, issued)
	}
	id := get(issued, "certificate", "id").(string)
	if code, body := c.do("GET", "/api/v1/certificates/"+id+"/download", nil, nil); code != 200 || !strings.HasPrefix(body["raw"].(string), "ssh-ed25519-cert-v01@openssh.com ") {
		t.Errorf("download: %d %v", code, body)
	}
	if code, body := c.do("PUT", "/api/v1/certificates/"+id+"/workspaces", map[string]any{"workspaces": []string{}}, nil); code != 200 {
		t.Errorf("unassign: %d %v", code, body)
	}
	if code, body := c.do("DELETE", "/api/v1/certificates/"+id, nil, nil); code != 200 || body["recordDeleted"] != false {
		t.Errorf("revoke: %d %v", code, body)
	}
	if code, body := c.do("DELETE", "/api/v1/workspaces/demo/pods/demo-0", nil, nil); code != 200 {
		t.Errorf("delete pod: %d %v", code, body)
	}
	if code, body := c.do("DELETE", "/api/v1/workspaces/demo/volumes/data", nil, nil); code != 200 {
		t.Errorf("detach: %d %v", code, body)
	}
	for _, action := range []string{"stop", "start", "restart"} {
		if code, body := c.do("POST", "/api/v1/workspaces/demo/"+action, nil, nil); code != 200 {
			t.Errorf("%s: %d %v", action, code, body)
		}
	}
	if code, body := c.do("DELETE", "/api/v1/workspaces/demo?purge=true", nil, nil); code != 200 || body["purgedHomeVolumes"] != true {
		t.Errorf("delete: %d %v", code, body)
	}
	if code, _ := c.do("GET", "/api/v1/workspaces/demo", nil, nil); code != 404 {
		t.Errorf("get after delete: %d", code)
	}
	if code, _ := c.do("GET", "/api/v1/nope", nil, nil); code != 404 {
		t.Errorf("unknown endpoint: %d", code)
	}
}

func TestLoadConfigRejectsUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	if err := os.WriteFile(p, []byte(`{"namespace":"x","baseDomain":"a.b","workspacez":{}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "workspacez") {
		t.Errorf("a typo in the config must be an error, got %v", err)
	}
}
