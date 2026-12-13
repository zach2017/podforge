// Package dashboard serves the web UI and forwards its API calls.
//
// This is the only container in the control pod that accepts connections from
// outside the pod. It holds no Kubernetes token and no CA key: everything it
// can do is "serve static files" and "pass /api/ to the provisioner on
// localhost", where authentication and authorisation are enforced.
package dashboard

import (
	"errors"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"podforge/internal/httpx"
)

// Config configures the dashboard server.
type Config struct {
	StaticDir string // directory with index.html, app.js, app.css
	APIURL    string // provisioner base URL, e.g. http://127.0.0.1:8081
	// HSTS adds Strict-Transport-Security. Leave it off for plain-HTTP local
	// development; the Helm chart turns it on because the gateway serves HTTPS.
	HSTS   bool
	Logger *slog.Logger
}

// The UI loads nothing from other origins and uses no inline script or style,
// so the policy can forbid everything else outright.
const contentSecurityPolicy = "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; " +
	"font-src 'self'; connect-src 'self'; form-action 'self'; base-uri 'none'; frame-ancestors 'none'"

func securityHeaders(hsts bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", contentSecurityPolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cross-Origin-Resource-Policy", "same-origin")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=()")
		if hsts {
			h.Set("Strict-Transport-Security", "max-age=31536000")
		}
		next.ServeHTTP(w, r)
	})
}

// New returns the dashboard's HTTP handler.
func New(cfg Config) (http.Handler, error) {
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	target, err := url.Parse(cfg.APIURL)
	if err != nil || target.Host == "" {
		return nil, errors.New("dashboard: APIURL must be an absolute URL")
	}
	if st, err := os.Stat(filepath.Join(cfg.StaticDir, "index.html")); err != nil || st.IsDir() {
		return nil, errors.New("dashboard: " + cfg.StaticDir + " does not contain index.html")
	}

	proxy := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			// Keep the browser's Host: the provisioner compares it with the
			// Origin header to refuse cross-site requests.
			r.Out.Host = r.In.Host
			// Rewrite drops inbound forwarding headers; add this hop's.
			r.SetXForwarded()
		},
		Transport: &http.Transport{
			DialContext:           (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
			ResponseHeaderTimeout: 45 * time.Second,
			MaxIdleConnsPerHost:   16,
			IdleConnTimeout:       60 * time.Second,
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			cfg.Logger.Error("provisioner unreachable", "path", r.URL.Path, "error", err.Error())
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.Header().Set("Cache-Control", "no-store")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"the provisioner is not reachable; it may be restarting"}` + "\n"))
		},
	}

	static := http.FileServerFS(noListing{os.DirFS(cfg.StaticDir)})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}` + "\n"))
	})
	mux.Handle("/api/", proxy)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Always revalidate: the files are small and carry no content hash,
		// so a stale app.js after an upgrade would be worse than a 304.
		w.Header().Set("Cache-Control", "no-cache")
		static.ServeHTTP(w, r)
	})
	return httpx.Middleware(cfg.Logger, securityHeaders(cfg.HSTS, mux)), nil
}

// noListing hides directory listings: only files (and index.html) are served.
type noListing struct{ fs.FS }

func (n noListing) Open(name string) (fs.File, error) {
	f, err := n.FS.Open(name)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if st.IsDir() && name != "." {
		f.Close()
		return nil, fs.ErrNotExist
	}
	if strings.HasPrefix(path.Base(name), ".") && name != "." {
		f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}
