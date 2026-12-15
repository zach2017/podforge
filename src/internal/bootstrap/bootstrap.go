// Package bootstrap creates, inside the cluster, the key material podforge
// needs before its first start: the two SSH certificate authorities, the
// dashboard's login secret and, if wanted, a TLS certificate for the ingress
// gateway.
//
// A Helm hook Job runs it before the release is installed or upgraded. That
// is what makes a Helm-only installation possible: the machine that runs
// `helm install` needs no openssl, ssh-keygen or kubectl, and no private key
// ever exists outside the cluster.
//
// Every function is idempotent and conservative: what exists is kept. An SSH
// CA or a login secret is never overwritten; a gateway certificate is only
// replaced when it is about to expire or no longer fits the domain, and only
// if this package created it.
package bootstrap

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"podforge/internal/kube"
)

// Kube is the part of the Kubernetes client this package uses. The three
// verbs are exactly what the hook Job's Role has to allow.
type Kube interface {
	Get(ctx context.Context, gvr kube.GVR, namespace, name string, out any) error
	Create(ctx context.Context, gvr kube.GVR, namespace string, obj map[string]any, out any) error
	Update(ctx context.Context, gvr kube.GVR, namespace string, obj map[string]any, out any) error
}

// ManagedBy marks objects this package created, in the label
// app.kubernetes.io/managed-by. Only objects with this mark are ever updated.
const ManagedBy = "podforge-bootstrap"

// Bootstrapper creates missing objects in one namespace.
type Bootstrapper struct {
	Kube      Kube
	Namespace string
	Log       *slog.Logger
	// Keygen is the ssh-keygen binary; looked up in PATH when empty.
	Keygen string
	// WorkDir is a private scratch directory for ssh-keygen (a tmpfs in the
	// Job). The system's temporary directory is used when empty.
	WorkDir string
	// Now is the clock; time.Now when nil.
	Now func() time.Time
}

func (b *Bootstrapper) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bootstrapper) log() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.Default()
}

func labels() map[string]any {
	return map[string]any{
		"app.kubernetes.io/part-of":    "podforge",
		"app.kubernetes.io/managed-by": ManagedBy,
	}
}

func meta(namespace, name string) map[string]any {
	return map[string]any{"name": name, "namespace": namespace, "labels": labels()}
}

func b64(data []byte) string { return base64.StdEncoding.EncodeToString(data) }

// SSHCAOptions names the objects of EnsureSSHCA.
type SSHCAOptions struct {
	// Secret receives the private keys under "user_ca" and "host_ca". Only
	// the cert-signer container mounts it.
	Secret string
	// ConfigMap receives the public keys under "user_ca_pub" and
	// "host_ca_pub", for clients that need to trust the CAs.
	ConfigMap string
	// Comment is appended to the keys' comments, for example the domain.
	Comment string
}

// EnsureSSHCA creates the user CA and the host CA if the Secret does not
// exist, and makes sure the ConfigMap holds the public halves of whatever is
// in the Secret. It reports whether it created the Secret.
//
// Two separate keys, so that a host certificate can never stand in for a
// user certificate or the other way round.
func (b *Bootstrapper) EnsureSSHCA(ctx context.Context, o SSHCAOptions) (bool, error) {
	if o.Secret == "" || o.ConfigMap == "" {
		return false, errors.New("ssh ca: secret and configmap names are required")
	}
	dir, err := os.MkdirTemp(b.WorkDir, "ssh-ca-")
	if err != nil {
		return false, fmt.Errorf("ssh ca: scratch directory: %w", err)
	}
	defer os.RemoveAll(dir)

	var existing kube.Secret
	err = b.Kube.Get(ctx, kube.Secrets, b.Namespace, o.Secret, &existing)
	created := false
	pub := map[string]string{}
	switch {
	case err == nil:
		// Kept as it is, whoever created it. Derive the public keys from it.
		for _, name := range []string{"user_ca", "host_ca"} {
			key := existing.Data[name]
			if len(key) == 0 {
				return false, fmt.Errorf("ssh ca: secret %s/%s exists but has no key %q; delete the secret to get new certificate authorities", b.Namespace, o.Secret, name)
			}
			path := filepath.Join(dir, name)
			if !bytes.HasSuffix(key, []byte("\n")) {
				key = append(key, '\n')
			}
			if err := os.WriteFile(path, key, 0o600); err != nil {
				return false, fmt.Errorf("ssh ca: %w", err)
			}
			out, err := b.keygen(ctx, dir, "-y", "-f", path)
			if err != nil {
				return false, fmt.Errorf("ssh ca: secret %s/%s has no usable OpenSSH private key under %q: %w", b.Namespace, o.Secret, name, err)
			}
			pub[name] = strings.TrimSpace(string(out)) + "\n"
		}
		b.log().Info("ssh certificate authorities exist; kept", "secret", o.Secret)
	case kube.IsNotFound(err):
		data := map[string]any{}
		for name, what := range map[string]string{"user_ca": "user", "host_ca": "host"} {
			path := filepath.Join(dir, name)
			comment := strings.TrimSpace("podforge " + what + " CA " + o.Comment)
			if _, err := b.keygen(ctx, dir, "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", path); err != nil {
				return false, fmt.Errorf("ssh ca: generate %s: %w", name, err)
			}
			private, err := os.ReadFile(path)
			if err != nil {
				return false, fmt.Errorf("ssh ca: %w", err)
			}
			public, err := os.ReadFile(path + ".pub")
			if err != nil {
				return false, fmt.Errorf("ssh ca: %w", err)
			}
			data[name] = b64(private)
			pub[name] = strings.TrimSpace(string(public)) + "\n"
		}
		secret := map[string]any{"metadata": meta(b.Namespace, o.Secret), "type": "Opaque", "data": data}
		if err := b.Kube.Create(ctx, kube.Secrets, b.Namespace, secret, nil); err != nil {
			if kube.IsAlreadyExists(err) {
				// Another run got there first. Its keys are the ones in use:
				// read them on the next attempt instead of publishing ours.
				return false, fmt.Errorf("ssh ca: secret %s/%s appeared while it was being created; run again", b.Namespace, o.Secret)
			}
			return false, fmt.Errorf("ssh ca: create secret: %w", err)
		}
		created = true
		b.log().Info("created ssh certificate authorities", "audit", true, "secret", o.Secret)
	default:
		return false, fmt.Errorf("ssh ca: read secret %s/%s: %w", b.Namespace, o.Secret, err)
	}

	want := map[string]string{"user_ca_pub": pub["user_ca"], "host_ca_pub": pub["host_ca"]}
	changed, err := b.ensureConfigMap(ctx, o.ConfigMap, want)
	if err != nil {
		return created, fmt.Errorf("ssh ca: publish public keys: %w", err)
	}
	if changed {
		b.log().Info("published the public keys of the ssh certificate authorities", "configmap", o.ConfigMap)
	}
	return created, nil
}

// ensureConfigMap makes the ConfigMap's data equal to want and reports
// whether it had to write.
func (b *Bootstrapper) ensureConfigMap(ctx context.Context, name string, want map[string]string) (bool, error) {
	data := map[string]any{}
	for k, v := range want {
		data[k] = v
	}
	var cm kube.ConfigMap
	err := b.Kube.Get(ctx, kube.ConfigMaps, b.Namespace, name, &cm)
	if kube.IsNotFound(err) {
		obj := map[string]any{"metadata": meta(b.Namespace, name), "data": data}
		return true, b.Kube.Create(ctx, kube.ConfigMaps, b.Namespace, obj, nil)
	}
	if err != nil {
		return false, err
	}
	same := len(cm.Data) == len(want)
	for k, v := range want {
		if cm.Data[k] != v {
			same = false
		}
	}
	if same {
		return false, nil
	}
	md := meta(b.Namespace, name)
	md["resourceVersion"] = cm.Metadata.ResourceVersion
	return true, b.Kube.Update(ctx, kube.ConfigMaps, b.Namespace, map[string]any{"metadata": md, "data": data}, nil)
}

// EnsureAuth creates the dashboard's login secret if it does not exist:
// "admin-token" (48 hexadecimal characters) is what an administrator signs in
// with, "session-key" signs the session cookies. It reports whether it
// created the secret.
func (b *Bootstrapper) EnsureAuth(ctx context.Context, secret string) (bool, error) {
	if secret == "" {
		return false, errors.New("auth: secret name is required")
	}
	var existing kube.Secret
	err := b.Kube.Get(ctx, kube.Secrets, b.Namespace, secret, &existing)
	if err == nil {
		for _, k := range []string{"admin-token", "session-key"} {
			if len(existing.Data[k]) == 0 {
				return false, fmt.Errorf("auth: secret %s/%s exists but has no key %q; delete the secret to get a new one", b.Namespace, secret, k)
			}
		}
		b.log().Info("login secret exists; kept", "secret", secret)
		return false, nil
	}
	if !kube.IsNotFound(err) {
		return false, fmt.Errorf("auth: read secret %s/%s: %w", b.Namespace, secret, err)
	}
	token, key := make([]byte, 24), make([]byte, 48)
	if _, err := rand.Read(token); err != nil {
		return false, fmt.Errorf("auth: %w", err)
	}
	if _, err := rand.Read(key); err != nil {
		return false, fmt.Errorf("auth: %w", err)
	}
	obj := map[string]any{
		"metadata": meta(b.Namespace, secret),
		"type":     "Opaque",
		"data": map[string]any{
			"admin-token": b64([]byte(hex.EncodeToString(token))),
			"session-key": b64([]byte(base64.StdEncoding.EncodeToString(key))),
		},
	}
	if err := b.Kube.Create(ctx, kube.Secrets, b.Namespace, obj, nil); err != nil {
		if kube.IsAlreadyExists(err) {
			b.log().Info("login secret exists; kept", "secret", secret)
			return false, nil
		}
		return false, fmt.Errorf("auth: create secret: %w", err)
	}
	b.log().Info("created the login secret", "audit", true, "secret", secret)
	return true, nil
}

func (b *Bootstrapper) keygen(ctx context.Context, dir string, args ...string) ([]byte, error) {
	bin := b.Keygen
	if bin == "" {
		bin = "ssh-keygen"
	}
	path, err := exec.LookPath(bin)
	if err != nil {
		return nil, fmt.Errorf("ssh-keygen not found: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	// A fixed, minimal environment; nothing can make ssh-keygen prompt.
	cmd.Env = []string{"PATH=/usr/bin:/bin", "LC_ALL=C", "HOME=" + dir, "SSH_ASKPASS_REQUIRE=never"}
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
