// Package signer implements the SSH certificate authority that runs as a
// sidecar next to the provisioner.
//
// Design notes
//
//   - The CA private keys are mounted into the signer container only. The
//     provisioner (which holds the Kubernetes token) and the dashboard (which
//     faces the network) never see them.
//   - The signer listens on a Unix socket in a volume shared with the
//     provisioner; it has no TCP listener and no Kubernetes credentials.
//   - Certificates are produced by OpenSSH's own ssh-keygen rather than by a
//     re-implementation of the certificate format.
//   - Policy is enforced here as well as in the provisioner (defence in
//     depth): maximum lifetimes, allowed key types, mandatory principals and
//     an explicit extension allow-list.
package signer

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Config configures a Signer.
type Config struct {
	UserCAKeyPath string // private key that signs user (client) certificates
	HostCAKeyPath string // private key that signs host certificates
	WorkDir       string // private scratch directory, ideally tmpfs
	KeygenPath    string // ssh-keygen binary; looked up in PATH when empty
	MaxUserTTL    time.Duration
	MaxHostTTL    time.Duration
	ClockSkew     time.Duration // certificates become valid this long before "now"
	Logger        *slog.Logger
	Now           func() time.Time
}

// ErrInvalid marks request errors that are safe to show to the caller.
var ErrInvalid = errors.New("invalid request")

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

type caKey struct {
	path string
	pub  PublicKey
}

// Signer issues SSH certificates.
type Signer struct {
	cfg    Config
	keygen string
	userCA caKey
	hostCA caKey
}

// New loads both CA keys and verifies ssh-keygen can use them.
func New(ctx context.Context, cfg Config) (*Signer, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.ClockSkew <= 0 {
		cfg.ClockSkew = time.Minute
	}
	if cfg.MaxUserTTL <= 0 || cfg.MaxHostTTL <= 0 {
		return nil, errors.New("signer: MaxUserTTL and MaxHostTTL must be positive")
	}
	keygen := cfg.KeygenPath
	if keygen == "" {
		keygen = "ssh-keygen"
	}
	keygen, err := exec.LookPath(keygen)
	if err != nil {
		return nil, fmt.Errorf("signer: ssh-keygen not found: %w", err)
	}
	s := &Signer{cfg: cfg, keygen: keygen}
	caDir := filepath.Join(cfg.WorkDir, "ca")
	if err := os.MkdirAll(caDir, 0o700); err != nil {
		return nil, fmt.Errorf("signer: create work dir: %w", err)
	}
	if err := os.Chmod(caDir, 0o700); err != nil {
		return nil, fmt.Errorf("signer: secure work dir: %w", err)
	}
	if s.userCA, err = s.loadCA(ctx, cfg.UserCAKeyPath, filepath.Join(caDir, "user_ca")); err != nil {
		return nil, fmt.Errorf("signer: user CA: %w", err)
	}
	if s.hostCA, err = s.loadCA(ctx, cfg.HostCAKeyPath, filepath.Join(caDir, "host_ca")); err != nil {
		return nil, fmt.Errorf("signer: host CA: %w", err)
	}
	if s.userCA.pub.Fingerprint == s.hostCA.pub.Fingerprint {
		cfg.Logger.Warn("user CA and host CA are the same key; use separate keys so a host certificate can never authenticate a user")
	}
	cfg.Logger.Info("certificate authorities loaded",
		"userCA", s.userCA.pub.Fingerprint, "hostCA", s.hostCA.pub.Fingerprint,
		"maxUserTTL", cfg.MaxUserTTL.String(), "maxHostTTL", cfg.MaxHostTTL.String())
	return s, nil
}

// loadCA copies a CA key into the private work directory with strict
// permissions (ssh-keygen refuses keys that are readable by others, and a
// Secret volume is group-readable) and derives the public key from it.
func (s *Signer) loadCA(ctx context.Context, src, dst string) (caKey, error) {
	data, err := os.ReadFile(src)
	if err != nil {
		return caKey{}, fmt.Errorf("read %s: %w", src, err)
	}
	if !bytes.Contains(data, []byte("PRIVATE KEY")) {
		return caKey{}, fmt.Errorf("%s does not contain a private key", src)
	}
	if !bytes.HasSuffix(data, []byte("\n")) {
		data = append(data, '\n')
	}
	if err := os.WriteFile(dst, data, 0o600); err != nil {
		return caKey{}, fmt.Errorf("write %s: %w", dst, err)
	}
	if err := os.Chmod(dst, 0o600); err != nil {
		return caKey{}, err
	}
	out, err := s.run(ctx, "", "-y", "-f", dst)
	if err != nil {
		return caKey{}, fmt.Errorf("derive public key (is the key passphrase protected?): %w", err)
	}
	pub, err := ParsePublicKey(strings.TrimSpace(string(out)))
	if err != nil {
		return caKey{}, fmt.Errorf("parse CA public key: %w", err)
	}
	return caKey{path: dst, pub: pub}, nil
}

func (s *Signer) run(ctx context.Context, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.keygen, args...)
	cmd.Dir = dir
	// A minimal, fixed environment: TZ=UTC makes -V timestamps unambiguous
	// and nothing can make ssh-keygen try to prompt for a passphrase.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "TZ=UTC", "LC_ALL=C", "HOME=" + s.cfg.WorkDir, "SSH_ASKPASS_REQUIRE=never"}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 400 {
			msg = msg[:400]
		}
		return nil, fmt.Errorf("ssh-keygen: %w: %s", err, msg)
	}
	return stdout.Bytes(), nil
}

// CAInfo describes the public halves of the authorities.
type CAInfo struct {
	UserCAPublicKey   string `json:"userCAPublicKey"`
	UserCAFingerprint string `json:"userCAFingerprint"`
	HostCAPublicKey   string `json:"hostCAPublicKey"`
	HostCAFingerprint string `json:"hostCAFingerprint"`
	MaxUserTTLSeconds int64  `json:"maxUserTTLSeconds"`
	MaxHostTTLSeconds int64  `json:"maxHostTTLSeconds"`
}

// CA returns the public keys clients and servers must trust.
func (s *Signer) CA() CAInfo {
	return CAInfo{
		UserCAPublicKey:   s.userCA.pub.AuthorizedKey(),
		UserCAFingerprint: s.userCA.pub.Fingerprint,
		HostCAPublicKey:   s.hostCA.pub.AuthorizedKey(),
		HostCAFingerprint: s.hostCA.pub.Fingerprint,
		MaxUserTTLSeconds: int64(s.cfg.MaxUserTTL / time.Second),
		MaxHostTTLSeconds: int64(s.cfg.MaxHostTTL / time.Second),
	}
}

// Extensions a user certificate may carry. X11 forwarding is never granted.
var allowedExtensions = map[string]bool{
	"permit-pty":              true,
	"permit-port-forwarding":  true,
	"permit-agent-forwarding": true,
	"permit-user-rc":          true,
}

// UserCertRequest asks for a client certificate.
type UserCertRequest struct {
	PublicKey  string   `json:"publicKey"`
	KeyID      string   `json:"keyId"`
	Principals []string `json:"principals"`
	TTLSeconds int64    `json:"ttlSeconds"`
	Extensions []string `json:"extensions"`
}

// HostCertRequest asks for a host certificate. When PublicKey is empty a new
// ed25519 host key pair is generated and returned with the certificate.
type HostCertRequest struct {
	PublicKey  string   `json:"publicKey,omitempty"`
	KeyID      string   `json:"keyId"`
	Principals []string `json:"principals"`
	TTLSeconds int64    `json:"ttlSeconds"`
}

// Certificate is the result of a signing operation.
type Certificate struct {
	Certificate string    `json:"certificate"` // one line, authorized_keys style
	PublicKey   string    `json:"publicKey"`
	PrivateKey  string    `json:"privateKey,omitempty"` // only when the key was generated here
	Serial      uint64    `json:"serial,string"`
	KeyID       string    `json:"keyId"`
	KeyType     string    `json:"keyType"`
	Fingerprint string    `json:"fingerprint"`
	Principals  []string  `json:"principals"`
	Extensions  []string  `json:"extensions,omitempty"`
	ValidAfter  time.Time `json:"validAfter"`
	ValidBefore time.Time `json:"validBefore"`
}

// KeyPair is a freshly generated ed25519 key.
type KeyPair struct {
	PrivateKey  string `json:"privateKey"`
	PublicKey   string `json:"publicKey"`
	Fingerprint string `json:"fingerprint"`
}

func newSerial() (uint64, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 0, err
	}
	// 63 random bits: unique for all practical purposes and positive in
	// every language that parses it.
	return binary.BigEndian.Uint64(b[:])>>1 | 1, nil
}

func (s *Signer) ttl(seconds int64, limit time.Duration) (time.Duration, error) {
	if seconds < 60 {
		return 0, invalid("ttlSeconds must be at least 60")
	}
	d := time.Duration(seconds) * time.Second
	if d > limit {
		return 0, invalid("ttlSeconds exceeds the maximum of %d", int64(limit/time.Second))
	}
	return d, nil
}

// SignUser issues a client certificate for an existing public key.
func (s *Signer) SignUser(ctx context.Context, req UserCertRequest) (*Certificate, error) {
	key, err := ParsePublicKey(req.PublicKey)
	if err != nil {
		return nil, invalid("%v", err)
	}
	if err := ValidateKeyID(req.KeyID); err != nil {
		return nil, invalid("%v", err)
	}
	if err := ValidatePrincipals(req.Principals); err != nil {
		return nil, invalid("%v", err)
	}
	ttl, err := s.ttl(req.TTLSeconds, s.cfg.MaxUserTTL)
	if err != nil {
		return nil, err
	}
	exts := req.Extensions
	if exts == nil {
		exts = []string{"permit-pty", "permit-port-forwarding"}
	}
	for _, e := range exts {
		if !allowedExtensions[e] {
			return nil, invalid("extension %q is not allowed", e)
		}
	}
	if key.Fingerprint == s.userCA.pub.Fingerprint || key.Fingerprint == s.hostCA.pub.Fingerprint {
		return nil, invalid("refusing to certify a CA key")
	}
	cert, err := s.sign(ctx, s.userCA, key, req.KeyID, req.Principals, ttl, false, exts)
	if err != nil {
		return nil, err
	}
	cert.Extensions = exts
	s.cfg.Logger.Info("issued user certificate", "audit", true,
		"serial", strconv.FormatUint(cert.Serial, 10), "keyId", cert.KeyID, "principals", cert.Principals,
		"fingerprint", cert.Fingerprint, "validAfter", cert.ValidAfter, "validBefore", cert.ValidBefore, "extensions", exts)
	return cert, nil
}

// SignHost issues a host certificate, generating the host key when the
// request does not carry one.
func (s *Signer) SignHost(ctx context.Context, req HostCertRequest) (*Certificate, error) {
	if err := ValidateKeyID(req.KeyID); err != nil {
		return nil, invalid("%v", err)
	}
	if err := ValidatePrincipals(req.Principals); err != nil {
		return nil, invalid("%v", err)
	}
	ttl, err := s.ttl(req.TTLSeconds, s.cfg.MaxHostTTL)
	if err != nil {
		return nil, err
	}
	var (
		key     PublicKey
		private string
	)
	if strings.TrimSpace(req.PublicKey) == "" {
		kp, err := s.GenerateKey(ctx, req.KeyID)
		if err != nil {
			return nil, err
		}
		private = kp.PrivateKey
		if key, err = ParsePublicKey(kp.PublicKey); err != nil {
			return nil, fmt.Errorf("parse generated key: %w", err)
		}
	} else if key, err = ParsePublicKey(req.PublicKey); err != nil {
		return nil, invalid("%v", err)
	}
	cert, err := s.sign(ctx, s.hostCA, key, req.KeyID, req.Principals, ttl, true, nil)
	if err != nil {
		return nil, err
	}
	cert.PrivateKey = private
	s.cfg.Logger.Info("issued host certificate", "audit", true,
		"serial", strconv.FormatUint(cert.Serial, 10), "keyId", cert.KeyID, "principals", cert.Principals,
		"fingerprint", cert.Fingerprint, "validBefore", cert.ValidBefore, "generatedKey", private != "")
	return cert, nil
}

func (s *Signer) sign(ctx context.Context, ca caKey, key PublicKey, keyID string, principals []string,
	ttl time.Duration, host bool, exts []string) (*Certificate, error) {
	dir, err := os.MkdirTemp(s.cfg.WorkDir, "sign-")
	if err != nil {
		return nil, fmt.Errorf("create scratch dir: %w", err)
	}
	defer os.RemoveAll(dir)

	pubPath := filepath.Join(dir, "subject.pub")
	if err := os.WriteFile(pubPath, []byte(key.AuthorizedKey()+"\n"), 0o600); err != nil {
		return nil, fmt.Errorf("write subject key: %w", err)
	}
	serial, err := newSerial()
	if err != nil {
		return nil, fmt.Errorf("generate serial: %w", err)
	}
	now := s.cfg.Now().UTC().Truncate(time.Second)
	after, before := now.Add(-s.cfg.ClockSkew), now.Add(ttl)
	const stamp = "20060102150405" // interpreted as UTC because run() sets TZ=UTC

	args := []string{
		"-q", "-s", ca.path,
		"-I", keyID,
		"-n", strings.Join(principals, ","),
		"-V", after.Format(stamp) + ":" + before.Format(stamp),
		"-z", strconv.FormatUint(serial, 10),
	}
	if host {
		args = append(args, "-h")
	} else {
		// Start from no permissions at all and add back only what was asked.
		args = append(args, "-O", "clear")
		for _, e := range exts {
			args = append(args, "-O", e)
		}
	}
	args = append(args, pubPath)
	if _, err := s.run(ctx, dir, args...); err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(filepath.Join(dir, "subject-cert.pub"))
	if err != nil {
		return nil, fmt.Errorf("read certificate: %w", err)
	}
	fields := strings.Fields(string(raw))
	if len(fields) < 2 || !strings.Contains(fields[0], "-cert-v01@openssh.com") {
		return nil, errors.New("ssh-keygen produced an unexpected certificate")
	}
	return &Certificate{
		Certificate: fields[0] + " " + fields[1] + " " + keyID,
		PublicKey:   key.AuthorizedKey(),
		Serial:      serial,
		KeyID:       keyID,
		KeyType:     key.Type,
		Fingerprint: key.Fingerprint,
		Principals:  append([]string(nil), principals...),
		ValidAfter:  after,
		ValidBefore: before,
	}, nil
}

var commentRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:@/+=-]{0,127}$`)

// GenerateKey creates an unencrypted ed25519 key pair. It exists for callers
// that cannot generate a key themselves; the private key is returned once and
// never stored or logged.
func (s *Signer) GenerateKey(ctx context.Context, comment string) (*KeyPair, error) {
	if !commentRe.MatchString(comment) {
		return nil, invalid("comment must be 1-128 characters of A-Z a-z 0-9 . _ : @ / + = -")
	}
	dir, err := os.MkdirTemp(s.cfg.WorkDir, "keygen-")
	if err != nil {
		return nil, fmt.Errorf("create scratch dir: %w", err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "id_ed25519")
	if _, err := s.run(ctx, dir, "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", path); err != nil {
		return nil, err
	}
	private, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read generated key: %w", err)
	}
	public, err := os.ReadFile(path + ".pub")
	if err != nil {
		return nil, fmt.Errorf("read generated key: %w", err)
	}
	key, err := ParsePublicKey(string(public))
	if err != nil {
		return nil, fmt.Errorf("parse generated key: %w", err)
	}
	return &KeyPair{PrivateKey: string(private), PublicKey: key.AuthorizedKey() + " " + comment, Fingerprint: key.Fingerprint}, nil
}
