package bootstrap

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"time"

	"podforge/internal/kube"
)

// TLSOptions describes the gateway certificate EnsureGatewayTLS maintains.
type TLSOptions struct {
	// Domain is the base domain. The certificate covers the dashboard
	// (Domain), every pod's web address (*.Domain) and every pod's SSH
	// address (*.ssh.Domain).
	Domain string
	// Secret is the kubernetes.io/tls secret the ingress gateway serves.
	Secret string
	// CASecret keeps the certificate authority (certificate and key), so a
	// renewed certificate comes from the CA people already trust.
	CASecret string
	// CAConfigMap publishes the CA certificate (no key) under "ca.crt", for
	// whoever wants to trust it.
	CAConfigMap string
	// Validity of a certificate; 397 days when zero, the longest lifetime
	// browsers accept for a server certificate.
	Validity time.Duration
	// RenewBefore is how long before its end a certificate is replaced; 30
	// days when zero.
	RenewBefore time.Duration
	// CAValidity is the lifetime of a new CA; 10 years when zero.
	CAValidity time.Duration
}

var domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

func (o *TLSOptions) defaults() error {
	if !domainRe.MatchString(o.Domain) || len(o.Domain) > 200 {
		return fmt.Errorf("gateway tls: %q is not a domain name", o.Domain)
	}
	if o.Secret == "" || o.CASecret == "" || o.CAConfigMap == "" {
		return errors.New("gateway tls: secret, ca secret and ca configmap names are required")
	}
	if o.Secret == o.CASecret {
		return errors.New("gateway tls: the certificate and its CA need different secrets")
	}
	if o.Validity <= 0 {
		o.Validity = 397 * 24 * time.Hour
	}
	if o.RenewBefore <= 0 {
		o.RenewBefore = 30 * 24 * time.Hour
	}
	if o.CAValidity <= 0 {
		o.CAValidity = 3650 * 24 * time.Hour
	}
	if o.RenewBefore >= o.Validity {
		return errors.New("gateway tls: renew-before must be shorter than the validity")
	}
	return nil
}

// Names returns the DNS names the certificate has to cover.
func (o TLSOptions) Names() []string {
	return []string{o.Domain, "*." + o.Domain, "*.ssh." + o.Domain}
}

// TLSResult says what EnsureGatewayTLS did.
type TLSResult struct {
	IssuedCA   bool // a new certificate authority was created
	IssuedCert bool // a new certificate was issued
	NotAfter   time.Time
}

// EnsureGatewayTLS makes sure the gateway's TLS secret holds a certificate
// for the domain that is valid for at least RenewBefore, issued by a small
// certificate authority kept in the same namespace.
//
// The CA is name-constrained to the domain: it cannot vouch for any other
// name, so trusting it in a browser cannot be turned against other sites.
// Its key sits next to the gateway's own wildcard key, which is no wider a
// grant than that key already is.
//
// A secret that exists but was not created by this package is never touched;
// that is an error, to be resolved by the person who put it there.
func (b *Bootstrapper) EnsureGatewayTLS(ctx context.Context, o TLSOptions) (TLSResult, error) {
	var res TLSResult
	if err := o.defaults(); err != nil {
		return res, err
	}
	now := b.now()

	// --- the certificate authority ------------------------------------------
	var caSecret kube.Secret
	caExists := true
	if err := b.Kube.Get(ctx, kube.Secrets, b.Namespace, o.CASecret, &caSecret); err != nil {
		if !kube.IsNotFound(err) {
			return res, fmt.Errorf("gateway tls: read secret %s/%s: %w", b.Namespace, o.CASecret, err)
		}
		caExists = false
	}
	if caExists && caSecret.Metadata.Labels["app.kubernetes.io/managed-by"] != ManagedBy {
		return res, fmt.Errorf("gateway tls: secret %s/%s exists and was not created by podforge; it is left alone. Remove it, or choose another name", b.Namespace, o.CASecret)
	}
	var (
		caCert *x509.Certificate
		caKey  *ecdsa.PrivateKey
	)
	if caExists {
		caCert, caKey = parsePair(caSecret.Data["tls.crt"], caSecret.Data["tls.key"])
	}
	// A CA is replaced when it is unusable, constrained to another domain, or
	// has less than a year left.
	if caCert == nil || !caCert.IsCA || len(caCert.PermittedDNSDomains) != 1 || caCert.PermittedDNSDomains[0] != o.Domain ||
		now.Add(365*24*time.Hour).After(caCert.NotAfter) || now.Before(caCert.NotBefore) {
		var err error
		if caCert, caKey, err = newCA(o.Domain, now, o.CAValidity); err != nil {
			return res, fmt.Errorf("gateway tls: create certificate authority: %w", err)
		}
		obj := tlsSecret(b.Namespace, o.CASecret, certPEM(caCert), keyPEM(caKey))
		if caExists {
			obj["metadata"].(map[string]any)["resourceVersion"] = caSecret.Metadata.ResourceVersion
			err = b.Kube.Update(ctx, kube.Secrets, b.Namespace, obj, nil)
		} else {
			err = b.Kube.Create(ctx, kube.Secrets, b.Namespace, obj, nil)
		}
		if err != nil {
			return res, fmt.Errorf("gateway tls: store certificate authority: %w", err)
		}
		res.IssuedCA = true
		b.log().Info("created a certificate authority for the gateway", "audit", true,
			"secret", o.CASecret, "domain", o.Domain, "notAfter", caCert.NotAfter.UTC().Format(time.RFC3339))
	}
	if _, err := b.ensureConfigMap(ctx, o.CAConfigMap, map[string]string{"ca.crt": string(certPEM(caCert))}); err != nil {
		return res, fmt.Errorf("gateway tls: publish the CA certificate: %w", err)
	}

	// --- the certificate ----------------------------------------------------
	var tlsSec kube.Secret
	exists := true
	if err := b.Kube.Get(ctx, kube.Secrets, b.Namespace, o.Secret, &tlsSec); err != nil {
		if !kube.IsNotFound(err) {
			return res, fmt.Errorf("gateway tls: read secret %s/%s: %w", b.Namespace, o.Secret, err)
		}
		exists = false
	}
	if exists && tlsSec.Metadata.Labels["app.kubernetes.io/managed-by"] != ManagedBy {
		return res, fmt.Errorf("gateway tls: secret %s/%s exists and was not created by podforge; it is left alone. To use it, turn certificate generation off (tls.mode=existing); to replace it, delete it first", b.Namespace, o.Secret)
	}
	if exists {
		if cert, key := parsePair(tlsSec.Data["tls.crt"], tlsSec.Data["tls.key"]); cert != nil && key != nil &&
			current(cert, caCert, o, now) {
			res.NotAfter = cert.NotAfter
			b.log().Info("gateway certificate is current; kept", "secret", o.Secret,
				"notAfter", cert.NotAfter.UTC().Format(time.RFC3339))
			return res, nil
		}
	}
	cert, key, err := newLeaf(o, caCert, caKey, now)
	if err != nil {
		return res, fmt.Errorf("gateway tls: issue certificate: %w", err)
	}
	obj := tlsSecret(b.Namespace, o.Secret, certPEM(cert), keyPEM(key))
	if exists {
		obj["metadata"].(map[string]any)["resourceVersion"] = tlsSec.Metadata.ResourceVersion
		err = b.Kube.Update(ctx, kube.Secrets, b.Namespace, obj, nil)
	} else {
		err = b.Kube.Create(ctx, kube.Secrets, b.Namespace, obj, nil)
	}
	if err != nil {
		return res, fmt.Errorf("gateway tls: store certificate: %w", err)
	}
	res.IssuedCert, res.NotAfter = true, cert.NotAfter
	b.log().Info("issued the gateway certificate", "audit", true, "secret", o.Secret,
		"names", o.Names(), "notAfter", cert.NotAfter.UTC().Format(time.RFC3339))
	return res, nil
}

// current reports whether cert can stay: issued by ca, valid for every name
// and not within the renewal window.
func current(cert, ca *x509.Certificate, o TLSOptions, now time.Time) bool {
	if now.Before(cert.NotBefore) || now.Add(o.RenewBefore).After(cert.NotAfter) {
		return false
	}
	if cert.CheckSignatureFrom(ca) != nil {
		return false
	}
	for _, name := range []string{o.Domain, "pod-0." + o.Domain, "pod-0.ssh." + o.Domain} {
		if cert.VerifyHostname(name) != nil {
			return false
		}
	}
	return true
}

func tlsSecret(namespace, name string, cert, key []byte) map[string]any {
	return map[string]any{
		"metadata": meta(namespace, name),
		"type":     "kubernetes.io/tls",
		"data":     map[string]any{"tls.crt": b64(cert), "tls.key": b64(key)},
	}
}

func serial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 127))
}

func newCA(domain string, now time.Time, validity time.Duration) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	sn, err := serial()
	if err != nil {
		return nil, nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          sn,
		Subject:               pkix.Name{CommonName: "podforge local CA (" + domain + ")"},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(validity),
		IsCA:                  true,
		BasicConstraintsValid: true,
		// It signs server certificates directly; no intermediate CAs.
		MaxPathLenZero: true,
		KeyUsage:       x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		// Only names under the domain.
		PermittedDNSDomainsCritical: true,
		PermittedDNSDomains:         []string{domain},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	return cert, key, err
}

func newLeaf(o TLSOptions, ca *x509.Certificate, caKey *ecdsa.PrivateKey, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	sn, err := serial()
	if err != nil {
		return nil, nil, err
	}
	notAfter := now.Add(o.Validity)
	if notAfter.After(ca.NotAfter) {
		notAfter = ca.NotAfter
	}
	tmpl := &x509.Certificate{
		SerialNumber:          sn,
		Subject:               pkix.Name{CommonName: o.Domain},
		DNSNames:              o.Names(),
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              notAfter,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca, &key.PublicKey, caKey)
	if err != nil {
		return nil, nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, nil, err
	}
	// Never hand out a certificate that would not verify.
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	for _, name := range []string{o.Domain, "pod-0." + o.Domain, "pod-0.ssh." + o.Domain} {
		if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, DNSName: name, CurrentTime: now,
			KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}); err != nil {
			return nil, nil, fmt.Errorf("the new certificate does not verify for %s: %w", name, err)
		}
	}
	return cert, key, nil
}

func certPEM(c *x509.Certificate) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
}

func keyPEM(k *ecdsa.PrivateKey) []byte {
	der, err := x509.MarshalECPrivateKey(k)
	if err != nil {
		// P-256 keys generated here always marshal.
		panic(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
}

// parsePair returns the first certificate and the EC key of a TLS secret, or
// nils when either is missing, unreadable or they do not belong together.
func parsePair(certData, keyData []byte) (*x509.Certificate, *ecdsa.PrivateKey) {
	cb, _ := pem.Decode(certData)
	kb, _ := pem.Decode(keyData)
	if cb == nil || kb == nil {
		return nil, nil
	}
	cert, err := x509.ParseCertificate(cb.Bytes)
	if err != nil {
		return nil, nil
	}
	key, err := x509.ParseECPrivateKey(kb.Bytes)
	if err != nil {
		return nil, nil
	}
	pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&key.PublicKey) {
		return nil, nil
	}
	return cert, key
}
