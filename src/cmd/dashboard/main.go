// Command dashboard serves the podforge web UI and proxies its API calls to
// the provisioner sidecar on localhost.
package main

import (
	"flag"
	"net"
	"os"

	"podforge/internal/dashboard"
	"podforge/internal/httpx"
)

func main() {
	var (
		listen    = flag.String("listen", ":8080", "address to serve the UI on")
		staticDir = flag.String("static-dir", "/static", "directory with the built UI")
		apiURL    = flag.String("api-url", "http://127.0.0.1:8081", "provisioner base URL")
		hsts      = flag.Bool("hsts", false, "send Strict-Transport-Security (enable when served over HTTPS)")
		logLevel  = flag.String("log-level", "info", "debug, info, warn or error")
	)
	flag.Parse()

	log := httpx.NewLogger("dashboard", *logLevel)
	h, err := dashboard.New(dashboard.Config{StaticDir: *staticDir, APIURL: *apiURL, HSTS: *hsts, Logger: log})
	if err != nil {
		log.Error("startup failed", "error", err.Error())
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Error("listen", "error", err.Error())
		os.Exit(1)
	}
	ctx, stop := httpx.SignalContext()
	defer stop()
	if err := httpx.Serve(ctx, httpx.NewServer(h), ln, log); err != nil {
		log.Error("server stopped", "error", err.Error())
		os.Exit(1)
	}
}
