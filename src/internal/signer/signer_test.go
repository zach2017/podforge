package signer

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func requireKeygen(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen is not installed")
	}
}

func keygen(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("ssh-keygen", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("ssh-keygen %v: %v\n%s", args, err, out)
	}
	return string(out)
}

func newKey(t *testing.T, dir, name string) (private, public string) {
	t.Helper()
	path := filepath.Join(dir, name)
	keygen(t, "-q", "-t", "ed25519", "-N", "", "-C", name, "-f", path)
	pub, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	return path, strings.TrimSpace(string(pub))
}

func newSigner(t *testing.T) (*Signer, string) {
	t.Helper()
	requireKeygen(t)
	dir := t.TempDir()
	userCA, _ := newKey(t, dir, "user_ca")
	hostCA, _ := newKey(t, dir, "host_ca")
	// Secret volumes are group readable; the signer must cope with that.
	for _, p := range []string{userCA, hostCA} {
		if err := os.Chmod(p, 0o440); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(context.Background(), Config{
		UserCAKeyPath: userCA, HostCAKeyPath: hostCA,
		WorkDir:    filepath.Join(dir, "work"),
		MaxUserTTL: 24 * time.Hour, MaxHostTTL: 90 * 24 * time.Hour,
		Logger: slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError})),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return s, dir
}

func describe(t *testing.T, dir, cert string) string {
	t.Helper()
	path := filepath.Join(dir, "inspect-cert.pub")
	if err := os.WriteFile(path, []byte(cert+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return keygen(t, "-L", "-f", path)
}

func TestSignUser(t *testing.T) {
	s, dir := newSigner(t)
	_, pub := newKey(t, dir, "alice")

	cert, err := s.SignUser(context.Background(), UserCertRequest{
		PublicKey:  pub,
		KeyID:      "podforge:c0ffee1234:alice",
		Principals: []string{"podforge-cert-c0ffee1234"},
		TTLSeconds: 3600,
		Extensions: []string{"permit-pty", "permit-port-forwarding"},
	})
	if err != nil {
		t.Fatalf("SignUser: %v", err)
	}
	if got := cert.ValidBefore.Sub(cert.ValidAfter); got != time.Hour+time.Minute {
		t.Errorf("validity window = %v, want 1h1m (ttl plus clock skew)", got)
	}
	out := describe(t, dir, cert.Certificate)
	for _, want := range []string{
		"Type: ssh-ed25519-cert-v01@openssh.com user certificate",
		`Key ID: "podforge:c0ffee1234:alice"`,
		"podforge-cert-c0ffee1234",
		"Critical Options: (none)",
		"permit-pty",
		"permit-port-forwarding",
		"Signing CA: ED25519 " + s.CA().UserCAFingerprint,
		"Public key: ED25519-CERT " + cert.Fingerprint,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("certificate is missing %q:\n%s", want, out)
		}
	}
	for _, unwanted := range []string{"permit-agent-forwarding", "permit-X11-forwarding", "permit-user-rc"} {
		if strings.Contains(out, unwanted) {
			t.Errorf("certificate unexpectedly grants %s:\n%s", unwanted, out)
		}
	}
	if !strings.Contains(out, "Serial: "+uitoa(cert.Serial)) {
		t.Errorf("serial %d not found in:\n%s", cert.Serial, out)
	}
	// The scratch directory must not keep subject keys or certificates.
	left, _ := filepath.Glob(filepath.Join(dir, "work", "sign-*"))
	if len(left) != 0 {
		t.Errorf("scratch files left behind: %v", left)
	}
}

func uitoa(v uint64) string { return new(big.Int).SetUint64(v).String() }

func TestSignUserAgentForwardingIsOptIn(t *testing.T) {
	s, dir := newSigner(t)
	_, pub := newKey(t, dir, "bob")
	cert, err := s.SignUser(context.Background(), UserCertRequest{
		PublicKey: pub, KeyID: "bob", Principals: []string{"p1"}, TTLSeconds: 600,
		Extensions: []string{"permit-pty", "permit-agent-forwarding"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out := describe(t, dir, cert.Certificate); !strings.Contains(out, "permit-agent-forwarding") {
		t.Errorf("agent forwarding was requested but is missing:\n%s", out)
	}
}

func TestSignUserRejects(t *testing.T) {
	s, dir := newSigner(t)
	_, pub := newKey(t, dir, "carol")
	ok := UserCertRequest{PublicKey: pub, KeyID: "carol", Principals: []string{"p1"}, TTLSeconds: 600}

	cases := map[string]func(r *UserCertRequest){
		"ttl above max":         func(r *UserCertRequest) { r.TTLSeconds = int64((25 * time.Hour).Seconds()) },
		"ttl too small":         func(r *UserCertRequest) { r.TTLSeconds = 5 },
		"no principals":         func(r *UserCertRequest) { r.Principals = nil },
		"principal with comma":  func(r *UserCertRequest) { r.Principals = []string{"a,root"} },
		"principal with space":  func(r *UserCertRequest) { r.Principals = []string{"a b"} },
		"key id with space":     func(r *UserCertRequest) { r.KeyID = "x -O permit-X11-forwarding" },
		"key id starting dash":  func(r *UserCertRequest) { r.KeyID = "-h" },
		"x11 extension":         func(r *UserCertRequest) { r.Extensions = []string{"permit-X11-forwarding"} },
		"unknown extension":     func(r *UserCertRequest) { r.Extensions = []string{"force-command=/bin/sh"} },
		"garbage key":           func(r *UserCertRequest) { r.PublicKey = "ssh-ed25519 not-base64!" },
		"dsa key":               func(r *UserCertRequest) { r.PublicKey = "ssh-dss AAAAB3NzaC1kc3M=" },
		"type mismatch":         func(r *UserCertRequest) { r.PublicKey = "ssh-rsa " + strings.Fields(pub)[1] },
		"multi line":            func(r *UserCertRequest) { r.PublicKey = pub + "\n" + pub },
		"private key":           func(r *UserCertRequest) { r.PublicKey = "-----BEGIN OPENSSH PRIVATE KEY-----" },
		"certifying the CA key": func(r *UserCertRequest) { r.PublicKey = s.CA().UserCAPublicKey },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			req := ok
			mutate(&req)
			if _, err := s.SignUser(context.Background(), req); !errors.Is(err, ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
		})
	}
	if _, err := s.SignUser(context.Background(), ok); err != nil {
		t.Fatalf("baseline request must succeed: %v", err)
	}
}

func sshString(b []byte) []byte {
	out := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(out, uint32(len(b)))
	copy(out[4:], b)
	return out
}

func rsaPublicKeyLine(t *testing.T, bits int) string {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, bits)
	if err != nil {
		t.Fatal(err)
	}
	mpint := func(n *big.Int) []byte {
		b := n.Bytes()
		if len(b) > 0 && b[0]&0x80 != 0 {
			b = append([]byte{0}, b...)
		}
		return sshString(b)
	}
	blob := append(sshString([]byte("ssh-rsa")), mpint(big.NewInt(int64(k.E)))...)
	blob = append(blob, mpint(k.N)...)
	return "ssh-rsa " + base64.StdEncoding.EncodeToString(blob) + " test"
}

func TestRSAKeySizePolicy(t *testing.T) {
	if _, err := ParsePublicKey(rsaPublicKeyLine(t, 2048)); err == nil || !strings.Contains(err.Error(), "2048 bits") {
		t.Errorf("2048-bit RSA key should be rejected with its size, got %v", err)
	}
	k, err := ParsePublicKey(rsaPublicKeyLine(t, 3072))
	if err != nil || k.Bits != 3072 {
		t.Errorf("3072-bit RSA key should be accepted, got bits=%d err=%v", k.Bits, err)
	}
}

func TestFingerprintMatchesOpenSSH(t *testing.T) {
	requireKeygen(t)
	dir := t.TempDir()
	path, pub := newKey(t, dir, "fp")
	k, err := ParsePublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if out := keygen(t, "-l", "-f", path+".pub"); !strings.Contains(out, k.Fingerprint) {
		t.Errorf("fingerprint %s differs from ssh-keygen: %s", k.Fingerprint, out)
	}
}

func TestSignHostGeneratesKey(t *testing.T) {
	s, dir := newSigner(t)
	cert, err := s.SignHost(context.Background(), HostCertRequest{
		KeyID:      "podforge-host:demo",
		Principals: []string{"demo-0.ssh.podforge.localhost", "demo-0"},
		TTLSeconds: int64((30 * 24 * time.Hour).Seconds()),
	})
	if err != nil {
		t.Fatalf("SignHost: %v", err)
	}
	if !strings.Contains(cert.PrivateKey, "BEGIN OPENSSH PRIVATE KEY") {
		t.Fatal("a generated host key must be returned with the certificate")
	}
	out := describe(t, dir, cert.Certificate)
	for _, want := range []string{"host certificate", "demo-0.ssh.podforge.localhost", "Signing CA: ED25519 " + s.CA().HostCAFingerprint} {
		if !strings.Contains(out, want) {
			t.Errorf("host certificate is missing %q:\n%s", want, out)
		}
	}
	// Re-signing an existing host key must not return a private key.
	again, err := s.SignHost(context.Background(), HostCertRequest{
		PublicKey: cert.PublicKey, KeyID: "podforge-host:demo", Principals: []string{"demo-0"}, TTLSeconds: 3600,
	})
	if err != nil {
		t.Fatal(err)
	}
	if again.PrivateKey != "" || again.Fingerprint != cert.Fingerprint {
		t.Errorf("re-sign changed the key or leaked a private key")
	}
	if _, err := s.SignHost(context.Background(), HostCertRequest{
		KeyID: "x", Principals: []string{"demo-0"}, TTLSeconds: int64((91 * 24 * time.Hour).Seconds()),
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("host ttl above max: want ErrInvalid, got %v", err)
	}
}

func TestHTTPOverUnixSocket(t *testing.T) {
	s, dir := newSigner(t)
	sock := filepath.Join(dir, "signer.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	c := NewClient(sock)
	ctx := context.Background()
	if err := c.Healthy(ctx); err != nil {
		t.Fatalf("Healthy: %v", err)
	}
	ca, err := c.CA(ctx)
	if err != nil || !strings.HasPrefix(ca.UserCAPublicKey, "ssh-ed25519 ") || ca.UserCAPublicKey == ca.HostCAPublicKey {
		t.Fatalf("CA: %+v %v", ca, err)
	}
	kp, err := c.GenerateKey(ctx, "dashboard-generated")
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	cert, err := c.SignUser(ctx, UserCertRequest{PublicKey: kp.PublicKey, KeyID: "k", Principals: []string{"p"}, TTLSeconds: 600})
	if err != nil {
		t.Fatalf("SignUser: %v", err)
	}
	if cert.Serial == 0 || cert.Fingerprint != kp.Fingerprint {
		t.Errorf("unexpected certificate: %+v", cert)
	}
	_, err = c.SignUser(ctx, UserCertRequest{PublicKey: kp.PublicKey, KeyID: "k", Principals: nil, TTLSeconds: 600})
	if !IsInvalid(err) || !strings.Contains(err.Error(), "principal") {
		t.Errorf("want a 400 mentioning principals, got %v", err)
	}
}
