// Command signer is the SSH certificate authority sidecar.
//
// It loads the user CA and host CA private keys from files (a Secret volume
// mounted into this container only) and serves signing requests on a Unix
// socket shared with the provisioner sidecar. It opens no TCP port and needs
// no Kubernetes credentials.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"time"

	"podforge/internal/httpx"
	"podforge/internal/signer"
)

func main() {
	var (
		socket      = flag.String("socket", "/run/podforge-signer/signer.sock", "Unix socket to listen on")
		userCA      = flag.String("user-ca-key", "/etc/podforge/ssh-ca/user_ca", "private key of the user CA")
		hostCA      = flag.String("host-ca-key", "/etc/podforge/ssh-ca/host_ca", "private key of the host CA")
		workDir     = flag.String("work-dir", "/var/lib/podforge-signer", "private scratch directory (tmpfs recommended)")
		maxUserTTL  = flag.Duration("max-user-ttl", 7*24*time.Hour, "longest lifetime of a user certificate")
		maxHostTTL  = flag.Duration("max-host-ttl", 366*24*time.Hour, "longest lifetime of a host certificate")
		logLevel    = flag.String("log-level", "info", "debug, info, warn or error")
		healthcheck = flag.Bool("healthcheck", false, "probe a running signer through the socket and exit")
	)
	flag.Parse()

	if *healthcheck {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := signer.NewClient(*socket).Healthy(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "unhealthy:", err)
			os.Exit(1)
		}
		return
	}

	log := httpx.NewLogger("signer", *logLevel)
	ctx, stop := httpx.SignalContext()
	defer stop()

	s, err := signer.New(ctx, signer.Config{
		UserCAKeyPath: *userCA,
		HostCAKeyPath: *hostCA,
		WorkDir:       *workDir,
		MaxUserTTL:    *maxUserTTL,
		MaxHostTTL:    *maxHostTTL,
		Logger:        log,
	})
	if err != nil {
		log.Error("startup failed", "error", err.Error())
		os.Exit(1)
	}

	if err := os.MkdirAll(filepath.Dir(*socket), 0o750); err != nil {
		log.Error("create socket directory", "error", err.Error())
		os.Exit(1)
	}
	// A previous instance of this container may have left its socket behind.
	if err := os.Remove(*socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		log.Error("remove stale socket", "error", err.Error())
		os.Exit(1)
	}
	ln, err := net.Listen("unix", *socket)
	if err != nil {
		log.Error("listen", "error", err.Error())
		os.Exit(1)
	}
	// Owner and group only: the provisioner shares the pod's fsGroup.
	if err := os.Chmod(*socket, 0o660); err != nil {
		log.Error("chmod socket", "error", err.Error())
		os.Exit(1)
	}

	srv := httpx.NewServer(httpx.Middleware(log, s.Handler()))
	if err := httpx.Serve(ctx, srv, ln, log); err != nil {
		log.Error("server stopped", "error", err.Error())
		os.Exit(1)
	}
}
