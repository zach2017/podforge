// Command devstack runs the whole control plane in one process without a
// cluster: the dashboard, the provisioner, the certificate signer (with a
// throw-away CA) and an in-memory stand-in for the Kubernetes API that
// simulates pods starting and stopping.
//
// It exists for working on the UI and the API (`make dev`) and for the local
// end-to-end test. It is never part of a container image.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"podforge/internal/dashboard"
	"podforge/internal/httpx"
	"podforge/internal/kube"
	"podforge/internal/kube/fake"
	"podforge/internal/provisioner"
	"podforge/internal/signer"
)

func main() {
	var (
		listen     = flag.String("listen", "127.0.0.1:8080", "address of the dashboard")
		kubeListen = flag.String("kube-listen", "127.0.0.1:0", "address of the fake Kubernetes API")
		staticDir  = flag.String("static-dir", "../web/dist", "directory with the built UI (run `npm run build` in web/)")
		token      = flag.String("token", "podforge-dev-token", "admin token for the dashboard")
		startDelay = flag.Duration("start-delay", 2*time.Second, "how long simulated pods stay Pending")
		seed       = flag.Bool("seed", false, "create example workspaces, volumes and certificates")
		onlyKube   = flag.Bool("only-kube", false, "run just the fake Kubernetes API (for hack/e2e-containers.sh)")
		logLevel   = flag.String("log-level", "warn", "debug, info, warn or error")
	)
	flag.Parse()
	if *onlyKube {
		if err := runKubeOnly(*kubeListen, *startDelay); err != nil {
			fmt.Fprintln(os.Stderr, "devstack:", err)
			os.Exit(1)
		}
		return
	}
	if err := run(*listen, *kubeListen, *staticDir, *token, *startDelay, *seed, *logLevel); err != nil {
		fmt.Fprintln(os.Stderr, "devstack:", err)
		os.Exit(1)
	}
}

// runKubeOnly serves the simulated cluster and nothing else, so that the real
// container images can be pointed at it.
func runKubeOnly(kubeListen string, startDelay time.Duration) error {
	ctx, stop := httpx.SignalContext()
	defer stop()
	cluster := fake.New()
	cluster.StartDelay = startDelay
	go cluster.RunControllers(ctx, 250*time.Millisecond)
	ln, err := net.Listen("tcp", kubeListen)
	if err != nil {
		return err
	}
	fmt.Printf("fake kube    http://%s\n", ln.Addr())
	srv := &http.Server{Handler: cluster, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		return err
	}
	return nil
}

func run(listen, kubeListen, staticDir, token string, startDelay time.Duration, seed bool, logLevel string) error {
	ctx, stop := httpx.SignalContext()
	defer stop()
	dir, err := os.MkdirTemp("", "podforge-dev-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	// --- certificate signer with a throw-away CA ------------------------------
	for _, name := range []string{"user_ca", "host_ca"} {
		cmd := exec.CommandContext(ctx, "ssh-keygen", "-q", "-t", "ed25519", "-N", "", "-C", "podforge-dev-"+name, "-f", filepath.Join(dir, name))
		if out, err := cmd.CombinedOutput(); err != nil {
			return fmt.Errorf("ssh-keygen (is OpenSSH installed?): %w: %s", err, out)
		}
	}
	sig, err := signer.New(ctx, signer.Config{
		UserCAKeyPath: filepath.Join(dir, "user_ca"), HostCAKeyPath: filepath.Join(dir, "host_ca"),
		WorkDir: filepath.Join(dir, "signer"), MaxUserTTL: 7 * 24 * time.Hour, MaxHostTTL: 366 * 24 * time.Hour,
		Logger: httpx.NewLogger("signer", logLevel),
	})
	if err != nil {
		return err
	}
	socket := filepath.Join(dir, "signer.sock")
	sigLn, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	go func() { _ = http.Serve(sigLn, sig.Handler()) }()

	// --- fake Kubernetes API ----------------------------------------------------
	cluster := fake.New()
	cluster.StartDelay = startDelay
	go cluster.RunControllers(ctx, 250*time.Millisecond)
	kubeLn, err := net.Listen("tcp", kubeListen)
	if err != nil {
		return err
	}
	go func() { _ = http.Serve(kubeLn, cluster) }()
	kubeURL := "http://" + kubeLn.Addr().String()

	// --- provisioner --------------------------------------------------------------
	write := func(name, content string) (string, error) {
		p := filepath.Join(dir, name)
		return p, os.WriteFile(p, []byte(content), 0o600)
	}
	tokenFile, err := write("admin-token", token)
	if err != nil {
		return err
	}
	keyFile, err := write("session-key", "devstack-session-key-not-secret-0123456789abcdef")
	if err != nil {
		return err
	}
	_, port, _ := net.SplitHostPort(listen)
	raw, _ := json.Marshal(map[string]any{
		"listenAddr": "127.0.0.1:0", "signerSocket": socket, "resyncInterval": "15s",
		"namespace": "podforge-workspaces", "baseDomain": "podforge.localhost",
		"external": map[string]any{"host": "127.0.0.1", "httpsPort": 8443, "sshPort": 2222},
		"gateway": map[string]any{
			"enabled": true, "httpGateway": "istio-ingress/podforge-gateway",
			"selector": map[string]string{"istio": "ingressgateway"}, "tlsCredentialName": "podforge-gateway-tls",
		},
		"workspaces": map[string]any{
			"defaultImage":  "podforge/devbox:dev",
			"allowedImages": []string{"podforge/devbox:dev", "registry.example/does-not-exist:1"},
		},
		// Plain HTTP on localhost: a Secure cookie would never be sent back.
		"auth": map[string]any{"adminTokenFile": tokenFile, "sessionKeyFile": keyFile, "cookieSecure": false},
	})
	cfgFile, err := write("config.json", string(raw))
	if err != nil {
		return err
	}
	cfg, err := provisioner.LoadConfig(cfgFile)
	if err != nil {
		return err
	}
	auth, err := provisioner.NewAuth(cfg)
	if err != nil {
		return err
	}
	kc := kube.New(kube.Options{BaseURL: kubeURL, FieldManager: "podforge-provisioner"})
	svc := provisioner.NewService(cfg, kc, signer.NewClient(socket), httpx.NewLogger("provisioner", logLevel))
	go svc.Run(ctx)
	apiLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	go func() { _ = http.Serve(apiLn, svc.Handler(auth)) }()

	if seed {
		if err := seedData(ctx, svc); err != nil {
			return fmt.Errorf("seed: %w", err)
		}
	}

	// --- dashboard ------------------------------------------------------------------
	ui, err := dashboard.New(dashboard.Config{
		StaticDir: staticDir, APIURL: "http://" + apiLn.Addr().String(), Logger: httpx.NewLogger("dashboard", logLevel),
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	fmt.Printf("\n  podforge devstack (no cluster: pods are simulated)\n\n")
	fmt.Printf("  dashboard    http://localhost:%s\n", port)
	fmt.Printf("  admin token  %s\n", token)
	fmt.Printf("  fake kube    %s\n\n", kubeURL)
	return httpx.Serve(ctx, httpx.NewServer(ui), ln, httpx.NewLogger("dashboard", logLevel))
}

func seedData(ctx context.Context, svc *provisioner.Service) error {
	for _, v := range []provisioner.CreateVolumeRequest{
		{Name: "datasets", Size: "20Gi"},
		{Name: "build-cache", Size: "10Gi"},
	} {
		if _, err := svc.CreateVolume(ctx, v); err != nil {
			return err
		}
	}
	for _, w := range []provisioner.CreateWorkspaceRequest{
		{Name: "api", Replicas: 2, CPU: "1", Memory: "2Gi", HomeSize: "5Gi",
			Volumes: []provisioner.VolumeMount{{Name: "datasets", MountPath: "/data", ReadOnly: true}}},
		{Name: "frontend", Replicas: 1},
		{Name: "ml-training", Replicas: 1, CPU: "4", Memory: "8Gi", HomeSize: "10Gi",
			Volumes: []provisioner.VolumeMount{{Name: "datasets", MountPath: "/data"}, {Name: "build-cache", MountPath: "/cache"}}},
		{Name: "scratch", Replicas: 1, Image: "registry.example/does-not-exist:1"},
	} {
		if _, err := svc.CreateWorkspace(ctx, w); err != nil {
			return err
		}
	}
	if _, err := svc.Stop(ctx, "frontend"); err != nil {
		return err
	}
	for _, c := range []provisioner.IssueCertRequest{
		{Label: "alice-laptop", GenerateKey: true, Workspaces: []string{"api", "ml-training"}, TTLSeconds: 8 * 3600},
		{Label: "ci-runner", GenerateKey: true, Workspaces: []string{"api"}, TTLSeconds: 3600},
		{Label: "bob-desktop", GenerateKey: true, Workspaces: []string{"frontend"}, TTLSeconds: 24 * 3600, AgentForwarding: true},
	} {
		if _, err := svc.IssueCertificate(ctx, c); err != nil {
			return err
		}
	}
	return nil
}
