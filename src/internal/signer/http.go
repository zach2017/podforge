package signer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const maxBody = 64 << 10

// Handler exposes the signer over HTTP. It is meant to be served on a Unix
// socket that only the provisioner container can reach.
func (s *Signer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /v1/ca", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, s.CA())
	})
	mux.HandleFunc("POST /v1/user-certs", func(w http.ResponseWriter, r *http.Request) {
		var req UserCertRequest
		if !decode(w, r, &req) {
			return
		}
		cert, err := s.SignUser(r.Context(), req)
		s.reply(w, cert, err)
	})
	mux.HandleFunc("POST /v1/host-certs", func(w http.ResponseWriter, r *http.Request) {
		var req HostCertRequest
		if !decode(w, r, &req) {
			return
		}
		cert, err := s.SignHost(r.Context(), req)
		s.reply(w, cert, err)
	})
	mux.HandleFunc("POST /v1/keypairs", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Comment string `json:"comment"`
		}
		if !decode(w, r, &req) {
			return
		}
		kp, err := s.GenerateKey(r.Context(), req.Comment)
		s.reply(w, kp, err)
	})
	return mux
}

func (s *Signer) reply(w http.ResponseWriter, v any, err error) {
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, v)
	case errors.Is(err, ErrInvalid):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": ")})
	default:
		// Details go to the log, not to the caller.
		s.cfg.Logger.Error("signing failed", "error", err.Error())
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "the certificate authority could not complete the request"})
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "request body is not valid JSON for this endpoint"})
		return false
	}
	return true
}

// ---- client -----------------------------------------------------------------

// Client calls a signer over its Unix socket.
type Client struct {
	hc *http.Client
}

// NewClient returns a client for the signer listening on socketPath.
func NewClient(socketPath string) *Client {
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &Client{hc: &http.Client{Transport: tr, Timeout: 30 * time.Second}}
}

// Error is an error reported by the signer.
type Error struct {
	Code    int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("signer: %s", e.Message) }

// IsInvalid reports whether the signer rejected the request as invalid.
func IsInvalid(err error) bool {
	var e *Error
	return errors.As(err, &e) && e.Code == http.StatusBadRequest
}

func (c *Client) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	// The host part is ignored by the Unix dialer; it only has to be a valid URL.
	req, err := http.NewRequestWithContext(ctx, method, "http://signer"+path, body)
	if err != nil {
		return err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("signer unreachable: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("signer: read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(data, &e)
		if e.Error == "" {
			e.Error = http.StatusText(resp.StatusCode)
		}
		return &Error{Code: resp.StatusCode, Message: e.Error}
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}

// Healthy reports whether the signer answers.
func (c *Client) Healthy(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/healthz", nil, nil)
}

// CA fetches the public CA keys.
func (c *Client) CA(ctx context.Context) (*CAInfo, error) {
	var out CAInfo
	return &out, c.call(ctx, http.MethodGet, "/v1/ca", nil, &out)
}

// SignUser requests a client certificate.
func (c *Client) SignUser(ctx context.Context, req UserCertRequest) (*Certificate, error) {
	var out Certificate
	if err := c.call(ctx, http.MethodPost, "/v1/user-certs", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SignHost requests a host certificate (and optionally a new host key).
func (c *Client) SignHost(ctx context.Context, req HostCertRequest) (*Certificate, error) {
	var out Certificate
	if err := c.call(ctx, http.MethodPost, "/v1/host-certs", req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// GenerateKey asks the signer for a new ed25519 key pair.
func (c *Client) GenerateKey(ctx context.Context, comment string) (*KeyPair, error) {
	var out KeyPair
	if err := c.call(ctx, http.MethodPost, "/v1/keypairs", map[string]string{"comment": comment}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
