// Command provisioner is the sidecar that creates and manages dev workspaces.
//
// It is the only container in the control pod that holds Kubernetes
// credentials. It listens on localhost; the dashboard container proxies the
// browser's API calls to it, and it asks the signer sidecar (over a Unix
// socket) for SSH certificates.
package main

import (
	"context"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"time"

	"podforge/internal/httpx"
	"podforge/internal/kube"
	"podforge/internal/provisioner"
	"podforge/internal/signer"
)

func main() {
	var (
		configPath  = flag.String("config", "/etc/podforge/config.json", "configuration file")
		kubeURL     = flag.String("kube-api", "", "Kubernetes API URL for local development; empty uses the in-cluster service account")
		logLevel    = flag.String("log-level", "info", "debug, info, warn or error")
		healthcheck = flag.Bool("healthcheck", false, "probe a running provisioner and exit")
		healthPath  = flag.String("healthcheck-path", "/readyz", "path used by -healthcheck")
	)
	flag.Parse()

	cfg, err := provisioner.LoadConfig(*configPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, "configuration error:", err)
		os.Exit(2)
	}
	if *healthcheck {
		os.Exit(probe("http://" + cfg.ListenAddr + *healthPath))
	}

	log := httpx.NewLogger("provisioner", *logLevel)
	ctx, stop := httpx.SignalContext()
	defer stop()

	var kc *kube.Client
	if *kubeURL != "" {
		log.Warn("using an explicit Kubernetes API URL without credentials; this is for local development only", "url", *kubeURL)
		kc = kube.New(kube.Options{BaseURL: *kubeURL, FieldManager: "podforge-provisioner", UserAgent: "podforge-provisioner/" + httpx.Version})
	} else if kc, err = kube.InCluster("podforge-provisioner", "podforge-provisioner/"+httpx.Version); err != nil {
		log.Error("startup failed", "error", err.Error())
		os.Exit(1)
	}
	auth, err := provisioner.NewAuth(cfg)
	if err != nil {
		log.Error("startup failed", "error", err.Error())
		os.Exit(1)
	}

	svc := provisioner.NewService(cfg, kc, signer.NewClient(cfg.SignerSocket), log)
	go svc.Run(ctx)

	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		log.Error("listen", "error", err.Error())
		os.Exit(1)
	}
	log.Info("provisioner starting", "namespace", cfg.Namespace, "baseDomain", cfg.BaseDomain, "routing", cfg.Gateway.Enabled)
	if err := httpx.Serve(ctx, httpx.NewServer(svc.Handler(auth)), ln, log); err != nil {
		log.Error("server stopped", "error", err.Error())
		os.Exit(1)
	}
}

// probe implements the exec health check: the distroless image has no shell
// or curl, so the binary checks itself.
func probe(url string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, "unhealthy:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		fmt.Fprintln(os.Stderr, "unhealthy: status", resp.StatusCode)
		return 1
	}
	return 0
}
