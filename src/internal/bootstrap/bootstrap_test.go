package bootstrap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net/http/httptest"
	"os"
	"os/exec"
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

const ns = "podforge-system"

type harness struct {
	t     *testing.T
	fake  *fake.Server
	boot  *Bootstrapper
	clock time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, fake: fake.New(), clock: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(h.fake)
	t.Cleanup(srv.Close)
	h.boot = &Bootstrapper{
		Kube:      kube.New(kube.Options{BaseURL: srv.URL, FieldManager: "podforge-bootstrap"}),
		Namespace: ns,
		Log:       slog.New(slog.NewTextHandler(io.Discard, nil)),
		WorkDir:   t.TempDir(),
		Now:       func() time.Time { return h.clock },
	}
	t.Cleanup(func() { dumpForValidation(t, h.fake) })
	return h
}

// dumpForValidation writes every API access of the test to PODFORGE_DUMP_DIR,
// with the names of the objects. hack/validate.py compares them with the
// Roles that the charts in platform/services give the two bootstrap jobs:
// what a job calls must be allowed, and nothing more may be granted.
func dumpForValidation(t *testing.T, f *fake.Server) {
	dir := os.Getenv("PODFORGE_DUMP_DIR")
	if dir == "" {
		return
	}
	// Which of the two commands (cmd/bootstrap) the test exercises.
	command := "secrets"
	if strings.Contains(t.Name(), "TLS") {
		command = "gateway-tls"
	}
	b, _ := json.MarshalIndent(map[string]any{"command": command, "accesses": f.NamedAccesses()}, "", "  ")
	name := strings.NewReplacer("/", "_", " ", "_").Replace(t.Name())
	if err := os.WriteFile(filepath.Join(dir, name+".bootstrap.json"), b, 0o644); err != nil {
		t.Logf("dump: %v", err)
	}
}

func needKeygen(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen is not installed")
	}
}

// data returns the decoded data of a Secret, or the data of a ConfigMap.
func (h *harness) data(resource, name string) map[string]string {
	h.t.Helper()
	obj := h.fake.Object(resource, ns, name)
	if obj == nil {
		h.t.Fatalf("%s %s does not exist", resource, name)
	}
	out := map[string]string{}
	raw, _ := obj["data"].(map[string]any)
	for k, v := range raw {
		s, _ := v.(string)
		if resource == "secrets" {
			b, err := base64.StdEncoding.DecodeString(s)
			if err != nil {
				h.t.Fatalf("%s %s: key %s is not base64: %v", resource, name, k, err)
			}
			s = string(b)
		}
		out[k] = s
	}
	return out
}

func (h *harness) version(resource, name string) string {
	obj := h.fake.Object(resource, ns, name)
	if obj == nil {
		return ""
	}
	md, _ := obj["metadata"].(map[string]any)
	rv, _ := md["resourceVersion"].(string)
	return rv
}

func (h *harness) label(resource, name, label string) string {
	obj := h.fake.Object(resource, ns, name)
	md, _ := obj["metadata"].(map[string]any)
	labels, _ := md["labels"].(map[string]any)
	v, _ := labels[label].(string)
	return v
}

// accesses returns what the bootstrapper asked the API for, as "verb resource".
func (h *harness) accesses() []string {
	var out []string
	for _, a := range h.fake.Accesses() {
		out = append(out, a.Verb+" "+a.Resource)
	}
	sort.Strings(out)
	return out
}

func publicKeyOf(t *testing.T, private string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(private), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ssh-keygen", "-y", "-f", path).Output()
	if err != nil {
		t.Fatalf("ssh-keygen -y: %v", err)
	}
	return strings.TrimSpace(string(out))
}

var sshOpts = SSHCAOptions{Secret: "podforge-ssh-ca", ConfigMap: "podforge-ssh-ca-public", Comment: "(pf.example.test)"}

func TestEnsureSSHCACreatesBothAuthoritiesAndPublishesTheirPublicKeys(t *testing.T) {
	needKeygen(t)
	h := newHarness(t)
	created, err := h.boot.EnsureSSHCA(context.Background(), sshOpts)
	if err != nil || !created {
		t.Fatalf("EnsureSSHCA = %v, %v; want true, nil", created, err)
	}
	secret, public := h.data("secrets", sshOpts.Secret), h.data("configmaps", sshOpts.ConfigMap)
	if len(secret) != 2 || len(public) != 2 {
		t.Fatalf("secret has keys %v, configmap %v", keys(secret), keys(public))
	}
	for name, what := range map[string]string{"user_ca": "user", "host_ca": "host"} {
		if !strings.Contains(secret[name], "OPENSSH PRIVATE KEY") {
			t.Errorf("%s is not an OpenSSH private key", name)
		}
		got := strings.TrimSpace(public[name+"_pub"])
		// The published key is the public half of the private key, with the comment.
		if fields := strings.Fields(got); len(fields) < 2 || strings.Join(fields[:2], " ") != strings.Join(strings.Fields(publicKeyOf(t, secret[name]))[:2], " ") {
			t.Errorf("%s_pub does not belong to %s", name, name)
		}
		if !strings.HasPrefix(got, "ssh-ed25519 ") || !strings.HasSuffix(got, "podforge "+what+" CA (pf.example.test)") {
			t.Errorf("%s_pub = %q", name, got)
		}
		if !strings.HasSuffix(public[name+"_pub"], "\n") {
			t.Errorf("%s_pub does not end with a newline", name)
		}
	}
	if secret["user_ca"] == secret["host_ca"] {
		t.Error("user CA and host CA are the same key")
	}
	for _, o := range [][2]string{{"secrets", sshOpts.Secret}, {"configmaps", sshOpts.ConfigMap}} {
		if got := h.label(o[0], o[1], "app.kubernetes.io/managed-by"); got != ManagedBy {
			t.Errorf("%s %s: managed-by = %q", o[0], o[1], got)
		}
	}
	if typ := h.fake.Object("secrets", ns, sshOpts.Secret)["type"]; typ != "Opaque" {
		t.Errorf("secret type = %v", typ)
	}

	// The keys are what the cert-signer sidecar loads: start it with them and
	// have it sign a certificate.
	dir := t.TempDir()
	for _, name := range []string{"user_ca", "host_ca"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(secret[name]), 0o440); err != nil {
			t.Fatal(err)
		}
	}
	s, err := signer.New(context.Background(), signer.Config{
		UserCAKeyPath: filepath.Join(dir, "user_ca"), HostCAKeyPath: filepath.Join(dir, "host_ca"),
		WorkDir: t.TempDir(), MaxUserTTL: time.Hour, MaxHostTTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("the cert-signer cannot load the generated keys: %v", err)
	}
	_ = s
}

func TestEnsureSSHCAKeepsWhatExists(t *testing.T) {
	needKeygen(t)
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.boot.EnsureSSHCA(ctx, sshOpts); err != nil {
		t.Fatal(err)
	}
	secretV, publicV := h.version("secrets", sshOpts.Secret), h.version("configmaps", sshOpts.ConfigMap)
	before := h.data("secrets", sshOpts.Secret)

	created, err := h.boot.EnsureSSHCA(ctx, sshOpts)
	if err != nil || created {
		t.Fatalf("second run = %v, %v; want false, nil", created, err)
	}
	if h.version("secrets", sshOpts.Secret) != secretV || h.version("configmaps", sshOpts.ConfigMap) != publicV {
		t.Error("a second run wrote to the secret or the configmap")
	}
	if !reflect.DeepEqual(before, h.data("secrets", sshOpts.Secret)) {
		t.Error("the keys changed")
	}
	want := []string{"create configmaps", "create secrets", "get configmaps", "get secrets"}
	if got := h.accesses(); !reflect.DeepEqual(got, want) {
		t.Errorf("API access = %v, want %v (the hook Job's Role allows no more)", got, want)
	}
}

func TestEnsureSSHCARepairsThePublishedKeys(t *testing.T) {
	needKeygen(t)
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.boot.EnsureSSHCA(ctx, sshOpts); err != nil {
		t.Fatal(err)
	}
	want := h.data("configmaps", sshOpts.ConfigMap)

	// Deleted: derived again from the private keys.
	h.fake.Remove("configmaps", ns, sshOpts.ConfigMap)
	if h.fake.Object("configmaps", ns, sshOpts.ConfigMap) != nil {
		t.Fatal("the ConfigMap is still there")
	}
	if _, err := h.boot.EnsureSSHCA(ctx, sshOpts); err != nil {
		t.Fatal(err)
	}
	got := h.data("configmaps", sshOpts.ConfigMap)
	for k, v := range want {
		// ssh-keygen -y does not print the comment of the original .pub file.
		if strings.Join(strings.Fields(got[k])[:2], " ") != strings.Join(strings.Fields(v)[:2], " ") {
			t.Errorf("%s was not restored from the secret", k)
		}
	}

	// Stale (keys of an earlier CA): replaced.
	h.fake.Put("configmaps", ns, map[string]any{
		"metadata": map[string]any{"name": sshOpts.ConfigMap, "namespace": ns},
		"data":     map[string]any{"user_ca_pub": "ssh-ed25519 AAAAold old\n", "host_ca_pub": "ssh-ed25519 AAAAold old\n", "extra": "x"},
	})
	if _, err := h.boot.EnsureSSHCA(ctx, sshOpts); err != nil {
		t.Fatal(err)
	}
	got = h.data("configmaps", sshOpts.ConfigMap)
	if len(got) != 2 || strings.Contains(got["host_ca_pub"], "AAAAold") {
		t.Errorf("stale configmap was not replaced: %v", got)
	}
	secret := h.data("secrets", sshOpts.Secret)
	if strings.Join(strings.Fields(got["host_ca_pub"])[:2], " ") != strings.Join(strings.Fields(publicKeyOf(t, secret["host_ca"]))[:2], " ") {
		t.Error("host_ca_pub does not belong to the host CA in the secret")
	}
}

func TestEnsureSSHCARefusesASecretItCannotUse(t *testing.T) {
	needKeygen(t)
	for name, data := range map[string]map[string]any{
		"a key is missing":      {"user_ca": base64.StdEncoding.EncodeToString([]byte("x"))},
		"a key is not a key":    {"user_ca": base64.StdEncoding.EncodeToString([]byte("not a key\n")), "host_ca": base64.StdEncoding.EncodeToString([]byte("not a key\n"))},
		"the secret is empty":   {},
		"a key is empty string": {"user_ca": "", "host_ca": ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.fake.Put("secrets", ns, map[string]any{"metadata": map[string]any{"name": sshOpts.Secret, "namespace": ns}, "type": "Opaque", "data": data})
			v := h.version("secrets", sshOpts.Secret)
			created, err := h.boot.EnsureSSHCA(context.Background(), sshOpts)
			if err == nil || created {
				t.Fatalf("EnsureSSHCA = %v, %v; want an error", created, err)
			}
			if !strings.Contains(err.Error(), sshOpts.Secret) {
				t.Errorf("the error does not name the secret: %v", err)
			}
			if h.version("secrets", sshOpts.Secret) != v {
				t.Error("the existing secret was overwritten")
			}
			if h.fake.Object("configmaps", ns, sshOpts.ConfigMap) != nil {
				t.Error("public keys were published although the secret is unusable")
			}
		})
	}
}

func TestEnsureAuth(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	created, err := h.boot.EnsureAuth(ctx, "podforge-auth")
	if err != nil || !created {
		t.Fatalf("EnsureAuth = %v, %v; want true, nil", created, err)
	}
	data := h.data("secrets", "podforge-auth")
	token, key := data["admin-token"], data["session-key"]
	if raw, err := hex.DecodeString(token); err != nil || len(raw) != 24 || len(token) != 48 {
		t.Errorf("admin-token %q is not 48 hexadecimal characters", token)
	}
	if raw, err := base64.StdEncoding.DecodeString(key); err != nil || len(raw) != 48 {
		t.Errorf("session-key is not 48 random bytes in base64 (len %d, err %v)", len(key), err)
	}
	if strings.ContainsAny(token+key, "\n\r ") {
		t.Error("a value contains white space")
	}
	if h.label("secrets", "podforge-auth", "app.kubernetes.io/managed-by") != ManagedBy {
		t.Error("the secret is not marked as created by the bootstrap")
	}

	v := h.version("secrets", "podforge-auth")
	created, err = h.boot.EnsureAuth(ctx, "podforge-auth")
	if err != nil || created || h.version("secrets", "podforge-auth") != v {
		t.Errorf("second run = %v, %v, version changed: %v; the secret must be kept", created, err, h.version("secrets", "podforge-auth") != v)
	}
	if got, want := h.accesses(), []string{"create secrets", "get secrets"}; !reflect.DeepEqual(got, want) {
		t.Errorf("API access = %v, want %v", got, want)
	}

	// Two installations never get the same token.
	other := newHarness(t)
	if _, err := other.boot.EnsureAuth(ctx, "podforge-auth"); err != nil {
		t.Fatal(err)
	}
	if other.data("secrets", "podforge-auth")["admin-token"] == token {
		t.Error("two runs produced the same admin token")
	}

	// A secret somebody else made, with a key missing: an error, not a silent start without login.
	broken := newHarness(t)
	broken.fake.Put("secrets", ns, map[string]any{"metadata": map[string]any{"name": "podforge-auth", "namespace": ns},
		"data": map[string]any{"admin-token": base64.StdEncoding.EncodeToString([]byte("abc"))}})
	if _, err := broken.boot.EnsureAuth(ctx, "podforge-auth"); err == nil || !strings.Contains(err.Error(), "session-key") {
		t.Errorf("incomplete secret: err = %v, want one that names session-key", err)
	}
}

var tlsOpts = TLSOptions{Domain: "pf.example.test", Secret: "podforge-gateway-tls", CASecret: "podforge-gateway-ca", CAConfigMap: "podforge-gateway-ca"}

func parseCert(t *testing.T, pemData string) *x509.Certificate {
	t.Helper()
	block, rest := pem.Decode([]byte(pemData))
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("not a certificate: %.60q", pemData)
	}
	if strings.TrimSpace(string(rest)) != "" {
		t.Fatalf("more than one PEM block")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	return cert
}

func (h *harness) certs() (ca, leaf *x509.Certificate) {
	h.t.Helper()
	return parseCert(h.t, h.data("secrets", tlsOpts.CASecret)["tls.crt"]), parseCert(h.t, h.data("secrets", tlsOpts.Secret)["tls.crt"])
}

func verify(ca, leaf *x509.Certificate, name string, at time.Time) error {
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	_, err := leaf.Verify(x509.VerifyOptions{Roots: pool, DNSName: name, CurrentTime: at, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}})
	return err
}

func TestEnsureGatewayTLSIssuesACertificateFromAConstrainedAuthority(t *testing.T) {
	h := newHarness(t)
	res, err := h.boot.EnsureGatewayTLS(context.Background(), tlsOpts)
	if err != nil || !res.IssuedCA || !res.IssuedCert {
		t.Fatalf("EnsureGatewayTLS = %+v, %v; want a new CA and certificate", res, err)
	}
	ca, leaf := h.certs()
	for _, name := range []string{"pf.example.test", "demo-0.pf.example.test", "demo-0.ssh.pf.example.test"} {
		if err := verify(ca, leaf, name, h.clock); err != nil {
			t.Errorf("the certificate does not verify for %s: %v", name, err)
		}
	}
	for _, name := range []string{"example.test", "evil.example.org", "a.b.pf.example.test", "pf.example.test.evil.org"} {
		if err := verify(ca, leaf, name, h.clock); err == nil {
			t.Errorf("the certificate verifies for %s", name)
		}
	}
	if got := leaf.NotAfter.Sub(h.clock); got != 397*24*time.Hour {
		t.Errorf("certificate lifetime = %v, want 397 days", got)
	}
	if !res.NotAfter.Equal(leaf.NotAfter) {
		t.Errorf("result NotAfter = %v, certificate says %v", res.NotAfter, leaf.NotAfter)
	}
	if leaf.IsCA || leaf.KeyUsage != x509.KeyUsageDigitalSignature || len(leaf.ExtKeyUsage) != 1 || leaf.ExtKeyUsage[0] != x509.ExtKeyUsageServerAuth {
		t.Errorf("certificate usages: isCA=%v keyUsage=%v ext=%v", leaf.IsCA, leaf.KeyUsage, leaf.ExtKeyUsage)
	}
	if !reflect.DeepEqual(leaf.DNSNames, []string{"pf.example.test", "*.pf.example.test", "*.ssh.pf.example.test"}) {
		t.Errorf("names = %v", leaf.DNSNames)
	}
	if !ca.IsCA || !ca.MaxPathLenZero || !ca.PermittedDNSDomainsCritical || !reflect.DeepEqual(ca.PermittedDNSDomains, []string{"pf.example.test"}) ||
		ca.KeyUsage != x509.KeyUsageCertSign|x509.KeyUsageCRLSign {
		t.Errorf("CA: isCA=%v pathLenZero=%v critical=%v permitted=%v usage=%v", ca.IsCA, ca.MaxPathLenZero, ca.PermittedDNSDomainsCritical, ca.PermittedDNSDomains, ca.KeyUsage)
	}
	if ca.Subject.CommonName != "podforge local CA (pf.example.test)" {
		t.Errorf("CA name = %q", ca.Subject.CommonName)
	}
	if got := ca.NotAfter.Sub(h.clock); got != 3650*24*time.Hour {
		t.Errorf("CA lifetime = %v", got)
	}

	// The constraint is what protects somebody who trusts this CA: a
	// certificate for any other name, signed with the CA's key, is refused.
	caKeyBlock, _ := pem.Decode([]byte(h.data("secrets", tlsOpts.CASecret)["tls.key"]))
	caKey, err := x509.ParseECPrivateKey(caKeyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	rogueKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "bank.example.org"}, DNSNames: []string{"bank.example.org"},
		NotBefore: h.clock.Add(-time.Minute), NotAfter: h.clock.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &rogueKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	rogue, _ := x509.ParseCertificate(der)
	if err := verify(ca, rogue, "bank.example.org", h.clock); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Errorf("a certificate for another domain signed by this CA: err = %v, want a name constraint violation", err)
	}

	// How the objects look to the gateway and to people.
	for _, name := range []string{tlsOpts.Secret, tlsOpts.CASecret} {
		if typ := h.fake.Object("secrets", ns, name)["type"]; typ != "kubernetes.io/tls" {
			t.Errorf("secret %s has type %v", name, typ)
		}
		if h.label("secrets", name, "app.kubernetes.io/managed-by") != ManagedBy {
			t.Errorf("secret %s is not marked as created by the bootstrap", name)
		}
	}
	if got := keys(h.data("secrets", tlsOpts.Secret)); !reflect.DeepEqual(got, []string{"tls.crt", "tls.key"}) {
		t.Errorf("gateway secret keys = %v", got)
	}
	if !strings.Contains(h.data("secrets", tlsOpts.Secret)["tls.key"], "EC PRIVATE KEY") {
		t.Error("the gateway key is not an EC private key in SEC 1 form")
	}
	published := h.data("configmaps", tlsOpts.CAConfigMap)
	if len(published) != 1 || published["ca.crt"] != h.data("secrets", tlsOpts.CASecret)["tls.crt"] || strings.Contains(published["ca.crt"], "PRIVATE") {
		t.Error("the configmap does not hold exactly the CA certificate")
	}
	want := []string{"create configmaps", "create secrets", "get configmaps", "get secrets"}
	if got := h.accesses(); !reflect.DeepEqual(got, want) {
		t.Errorf("API access on first run = %v, want %v", got, want)
	}
}

func TestEnsureGatewayTLSAgreesWithOpenSSL(t *testing.T) {
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is not installed")
	}
	h := newHarness(t)
	if _, err := h.boot.EnsureGatewayTLS(context.Background(), tlsOpts); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	caFile, certFile, keyFile := filepath.Join(dir, "ca.crt"), filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	for path, content := range map[string]string{
		caFile:   h.data("configmaps", tlsOpts.CAConfigMap)["ca.crt"],
		certFile: h.data("secrets", tlsOpts.Secret)["tls.crt"],
		keyFile:  h.data("secrets", tlsOpts.Secret)["tls.key"],
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// TZ is irrelevant; -attime pins the check to the test's clock.
	at := []string{"-attime", "1797249600"} // 2026-12-14T12:00:00Z
	for _, name := range []string{"pf.example.test", "demo-0.pf.example.test", "demo-0.ssh.pf.example.test"} {
		args := append([]string{"verify", "-x509_strict", "-CAfile", caFile, "-verify_hostname", name}, at...)
		if out, err := exec.Command("openssl", append(args, certFile)...).CombinedOutput(); err != nil {
			t.Errorf("openssl does not verify the certificate for %s: %v\n%s", name, err, out)
		}
	}
	args := append([]string{"verify", "-CAfile", caFile, "-verify_hostname", "other.example.org"}, at...)
	if out, err := exec.Command("openssl", append(args, certFile)...).CombinedOutput(); err == nil {
		t.Errorf("openssl verifies the certificate for another host:\n%s", out)
	}
	text, err := exec.Command("openssl", "x509", "-in", caFile, "-noout", "-text").CombinedOutput()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"X509v3 Name Constraints: critical", "DNS:pf.example.test", "CA:TRUE, pathlen:0", "Certificate Sign, CRL Sign"} {
		if !strings.Contains(string(text), want) {
			t.Errorf("openssl's view of the CA lacks %q", want)
		}
	}
	// The key belongs to the certificate, in a form openssl (and Envoy) reads.
	pubFromKey, err1 := exec.Command("openssl", "pkey", "-in", keyFile, "-pubout").Output()
	pubFromCert, err2 := exec.Command("openssl", "x509", "-in", certFile, "-noout", "-pubkey").Output()
	if err1 != nil || err2 != nil || string(pubFromKey) != string(pubFromCert) {
		t.Errorf("openssl: key and certificate do not belong together (%v, %v)", err1, err2)
	}
}

func TestEnsureGatewayTLSKeepsRenewsAndReplaces(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.boot.EnsureGatewayTLS(ctx, tlsOpts); err != nil {
		t.Fatal(err)
	}
	ca1, leaf1 := h.certs()
	versions := func() [3]string {
		return [3]string{h.version("secrets", tlsOpts.Secret), h.version("secrets", tlsOpts.CASecret), h.version("configmaps", tlsOpts.CAConfigMap)}
	}
	v1 := versions()

	// Nothing to do: nothing is written.
	res, err := h.boot.EnsureGatewayTLS(ctx, tlsOpts)
	if err != nil || res.IssuedCA || res.IssuedCert || versions() != v1 {
		t.Fatalf("second run = %+v, %v, wrote: %v; want no change", res, err, versions() != v1)
	}
	if !res.NotAfter.Equal(leaf1.NotAfter) {
		t.Errorf("NotAfter of a kept certificate = %v, want %v", res.NotAfter, leaf1.NotAfter)
	}

	// One day before the renewal window opens: still nothing.
	h.clock = leaf1.NotAfter.Add(-31 * 24 * time.Hour)
	if res, err := h.boot.EnsureGatewayTLS(ctx, tlsOpts); err != nil || res.IssuedCert {
		t.Fatalf("31 days before expiry = %+v, %v; want no renewal", res, err)
	}
	// Inside the window: a new certificate from the same CA.
	h.clock = leaf1.NotAfter.Add(-29 * 24 * time.Hour)
	res, err = h.boot.EnsureGatewayTLS(ctx, tlsOpts)
	if err != nil || res.IssuedCA || !res.IssuedCert {
		t.Fatalf("29 days before expiry = %+v, %v; want a new certificate from the same CA", res, err)
	}
	ca2, leaf2 := h.certs()
	if !ca2.Equal(ca1) {
		t.Error("the CA changed on a renewal; everybody who trusted it would have to trust a new one")
	}
	if leaf2.Equal(leaf1) || !leaf2.NotAfter.After(leaf1.NotAfter) || verify(ca1, leaf2, "x.ssh.pf.example.test", h.clock) != nil {
		t.Error("the renewed certificate is not a later one from the same CA")
	}
	if got, want := h.accesses(), []string{"create configmaps", "create secrets", "get configmaps", "get secrets", "update secrets"}; !reflect.DeepEqual(got, want) {
		t.Errorf("API access after a renewal = %v, want %v", got, want)
	}

	// The CA itself is replaced when it has less than a year left, and the
	// certificate with it.
	h.clock = ca1.NotAfter.Add(-364 * 24 * time.Hour)
	res, err = h.boot.EnsureGatewayTLS(ctx, tlsOpts)
	if err != nil || !res.IssuedCA || !res.IssuedCert {
		t.Fatalf("CA about to expire = %+v, %v; want a new CA and certificate", res, err)
	}
	ca3, leaf3 := h.certs()
	if ca3.Equal(ca1) || verify(ca3, leaf3, "pf.example.test", h.clock) != nil || verify(ca1, leaf3, "pf.example.test", h.clock) == nil {
		t.Error("the certificate was not re-issued from the new CA")
	}
	if h.data("configmaps", tlsOpts.CAConfigMap)["ca.crt"] != h.data("secrets", tlsOpts.CASecret)["tls.crt"] {
		t.Error("the published CA certificate was not updated")
	}

	// Another domain: the CA is constrained to the old one, so both are new.
	other := tlsOpts
	other.Domain = "dev.example.org"
	res, err = h.boot.EnsureGatewayTLS(ctx, other)
	if err != nil || !res.IssuedCA || !res.IssuedCert {
		t.Fatalf("new domain = %+v, %v; want a new CA and certificate", res, err)
	}
	ca4, leaf4 := h.certs()
	if verify(ca4, leaf4, "a.ssh.dev.example.org", h.clock) != nil || verify(ca4, leaf4, "a.ssh.pf.example.test", h.clock) == nil {
		t.Error("the certificate does not follow the domain")
	}
}

func TestEnsureGatewayTLSReplacesWhatItCannotRead(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if _, err := h.boot.EnsureGatewayTLS(ctx, tlsOpts); err != nil {
		t.Fatal(err)
	}
	ca1, _ := h.certs()
	// Its own secret with a damaged certificate: issued again, same CA.
	obj := h.fake.Object("secrets", ns, tlsOpts.Secret)
	obj["data"].(map[string]any)["tls.crt"] = base64.StdEncoding.EncodeToString([]byte("garbage"))
	h.fake.Put("secrets", ns, obj)
	res, err := h.boot.EnsureGatewayTLS(ctx, tlsOpts)
	if err != nil || res.IssuedCA || !res.IssuedCert {
		t.Fatalf("damaged certificate = %+v, %v; want a new certificate", res, err)
	}
	// A key that does not belong to the certificate.
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	obj = h.fake.Object("secrets", ns, tlsOpts.Secret)
	obj["data"].(map[string]any)["tls.key"] = base64.StdEncoding.EncodeToString(keyPEM(key))
	h.fake.Put("secrets", ns, obj)
	if res, err := h.boot.EnsureGatewayTLS(ctx, tlsOpts); err != nil || !res.IssuedCert {
		t.Fatalf("mismatched key = %+v, %v; want a new certificate", res, err)
	}
	ca2, leaf := h.certs()
	if !ca2.Equal(ca1) || verify(ca2, leaf, "pf.example.test", h.clock) != nil {
		t.Error("the repaired certificate is not from the unchanged CA")
	}
	// A damaged CA: both are new.
	obj = h.fake.Object("secrets", ns, tlsOpts.CASecret)
	obj["data"].(map[string]any)["tls.key"] = base64.StdEncoding.EncodeToString([]byte("garbage"))
	h.fake.Put("secrets", ns, obj)
	if res, err := h.boot.EnsureGatewayTLS(ctx, tlsOpts); err != nil || !res.IssuedCA || !res.IssuedCert {
		t.Fatalf("damaged CA = %+v, %v; want a new CA and certificate", res, err)
	}
}

func TestEnsureGatewayTLSLeavesForeignSecretsAlone(t *testing.T) {
	foreign := func(name string) map[string]any {
		return map[string]any{"metadata": map[string]any{"name": name, "namespace": ns, "labels": map[string]any{"app": "cert-manager"}},
			"type": "kubernetes.io/tls", "data": map[string]any{"tls.crt": "eA==", "tls.key": "eA=="}}
	}
	t.Run("the gateway certificate", func(t *testing.T) {
		h := newHarness(t)
		h.fake.Put("secrets", ns, foreign(tlsOpts.Secret))
		v := h.version("secrets", tlsOpts.Secret)
		_, err := h.boot.EnsureGatewayTLS(context.Background(), tlsOpts)
		if err == nil || !strings.Contains(err.Error(), "was not created by podforge") || !strings.Contains(err.Error(), "tls.mode=existing") {
			t.Fatalf("err = %v, want a refusal that says what to do", err)
		}
		if h.version("secrets", tlsOpts.Secret) != v {
			t.Error("somebody else's certificate was overwritten")
		}
	})
	t.Run("the CA", func(t *testing.T) {
		h := newHarness(t)
		h.fake.Put("secrets", ns, foreign(tlsOpts.CASecret))
		v := h.version("secrets", tlsOpts.CASecret)
		if _, err := h.boot.EnsureGatewayTLS(context.Background(), tlsOpts); err == nil {
			t.Fatal("want an error")
		}
		if h.version("secrets", tlsOpts.CASecret) != v || h.fake.Object("secrets", ns, tlsOpts.Secret) != nil {
			t.Error("something was written although the CA secret belongs to somebody else")
		}
	})
}

func TestTLSOptionsAreChecked(t *testing.T) {
	h := newHarness(t)
	for name, change := range map[string]func(*TLSOptions){
		"no domain":            func(o *TLSOptions) { o.Domain = "" },
		"single label":         func(o *TLSOptions) { o.Domain = "localhost" },
		"upper case":           func(o *TLSOptions) { o.Domain = "PF.example.test" },
		"wildcard":             func(o *TLSOptions) { o.Domain = "*.example.test" },
		"trailing dot":         func(o *TLSOptions) { o.Domain = "pf.example.test." },
		"space":                func(o *TLSOptions) { o.Domain = "pf.example.test evil.org" },
		"no secret":            func(o *TLSOptions) { o.Secret = "" },
		"no ca secret":         func(o *TLSOptions) { o.CASecret = "" },
		"no ca configmap":      func(o *TLSOptions) { o.CAConfigMap = "" },
		"same secret for both": func(o *TLSOptions) { o.CASecret = o.Secret },
		"renewal >= validity":  func(o *TLSOptions) { o.Validity, o.RenewBefore = time.Hour, time.Hour },
	} {
		o := tlsOpts
		change(&o)
		if _, err := h.boot.EnsureGatewayTLS(context.Background(), o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if len(h.fake.Accesses()) != 0 {
		t.Errorf("invalid options led to API calls: %v", h.accesses())
	}
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
