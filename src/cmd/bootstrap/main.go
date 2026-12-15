// Command bootstrap creates the key material of a podforge installation
// inside the cluster. Helm hook Jobs run it before a release is installed or
// upgraded; see package bootstrap for what it does and why.
//
//	bootstrap secrets      the SSH certificate authorities and the dashboard's
//	                       login secret, in the namespace of the control pod
//	bootstrap gateway-tls  a TLS certificate for the ingress gateway, in the
//	                       gateway's namespace
//
// It only ever creates what is missing (and renews a gateway certificate it
// issued itself), so running it again is always safe.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"podforge/internal/bootstrap"
	"podforge/internal/httpx"
	"podforge/internal/kube"
)

const namespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

func usage() {
	fmt.Fprint(os.Stderr, `usage:
  bootstrap secrets     --ssh-ca-secret=NAME --ssh-ca-configmap=NAME --auth-secret=NAME [--comment=TEXT]
  bootstrap gateway-tls --domain=DOMAIN --secret=NAME --ca-secret=NAME --ca-configmap=NAME
                        [--validity=9528h] [--renew-before=720h]

common flags:
  --namespace=NAME   where to create the objects (default: this pod's namespace)
  --work-dir=DIR     private scratch directory (default: the system's)
  --log-level=LEVEL  debug, info, warn or error
`)
}

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet("bootstrap "+cmd, flag.ExitOnError)
	fs.Usage = usage
	var (
		namespace = fs.String("namespace", "", "namespace to work in (default: this pod's)")
		workDir   = fs.String("work-dir", "", "private scratch directory")
		logLevel  = fs.String("log-level", "info", "debug, info, warn or error")

		sshSecret    = fs.String("ssh-ca-secret", "", "secret for the SSH CA private keys")
		sshConfigMap = fs.String("ssh-ca-configmap", "", "configmap for the SSH CA public keys")
		authSecret   = fs.String("auth-secret", "", "secret for the admin token and session key")
		comment      = fs.String("comment", "", "appended to the comment of new SSH CA keys")

		domain      = fs.String("domain", "", "base domain the certificate is for")
		tlsSecret   = fs.String("secret", "", "kubernetes.io/tls secret of the gateway")
		caSecret    = fs.String("ca-secret", "", "secret that keeps the certificate authority")
		caConfigMap = fs.String("ca-configmap", "", "configmap that publishes the CA certificate")
		validity    = fs.Duration("validity", 0, "lifetime of a certificate (default 397 days)")
		renewBefore = fs.Duration("renew-before", 0, "replace a certificate this long before it ends (default 30 days)")
	)
	switch cmd {
	case "secrets", "gateway-tls":
	case "-h", "--help", "help":
		usage()
		return
	default:
		fmt.Fprintf(os.Stderr, "bootstrap: unknown command %q\n", cmd)
		usage()
		os.Exit(2)
	}
	_ = fs.Parse(os.Args[2:])
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "bootstrap: unexpected argument %q\n", fs.Arg(0))
		os.Exit(2)
	}

	log := httpx.NewLogger("bootstrap", *logLevel)
	fail := func(msg string, err error) {
		log.Error(msg, "error", err.Error())
		os.Exit(1)
	}
	if *namespace == "" {
		data, err := os.ReadFile(namespaceFile)
		if err != nil {
			fail("no --namespace given and this pod's namespace cannot be read", err)
		}
		*namespace = strings.TrimSpace(string(data))
	}
	client, err := kube.InCluster("podforge-bootstrap", "podforge-bootstrap/"+httpx.Version)
	if err != nil {
		fail("cannot reach the Kubernetes API", err)
	}
	ctx, stop := httpx.SignalContext()
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()

	// A pod's network can take a moment to come up; everything after this
	// point runs once.
	for attempt := 1; ; attempt++ {
		if err = client.Ping(ctx); err == nil {
			break
		}
		if attempt >= 20 || ctx.Err() != nil {
			fail("the Kubernetes API does not answer", err)
		}
		log.Warn("waiting for the Kubernetes API", "error", err.Error())
		select {
		case <-ctx.Done():
		case <-time.After(3 * time.Second):
		}
	}

	b := &bootstrap.Bootstrapper{Kube: client, Namespace: *namespace, Log: log, WorkDir: *workDir}
	switch cmd {
	case "secrets":
		if _, err := b.EnsureSSHCA(ctx, bootstrap.SSHCAOptions{Secret: *sshSecret, ConfigMap: *sshConfigMap, Comment: *comment}); err != nil {
			fail("ssh certificate authorities", err)
		}
		if _, err := b.EnsureAuth(ctx, *authSecret); err != nil {
			fail("login secret", err)
		}
	case "gateway-tls":
		if _, err := b.EnsureGatewayTLS(ctx, bootstrap.TLSOptions{
			Domain: *domain, Secret: *tlsSecret, CASecret: *caSecret, CAConfigMap: *caConfigMap,
			Validity: *validity, RenewBefore: *renewBefore,
		}); err != nil {
			fail("gateway certificate", err)
		}
	}
	log.Info("done", "command", cmd, "namespace", *namespace)
}
