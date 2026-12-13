// Package kube is a deliberately small Kubernetes REST client built on the
// standard library only. The provisioner needs a handful of verbs on a handful
// of resources, so a ~300 line client keeps the image tiny and the dependency
// tree (and therefore the supply-chain surface) empty.
//
// Writes use Server-Side Apply wherever the desired state can be rendered
// deterministically: one idempotent call creates or updates, and fields this
// manager stops sending are removed by the API server.
package kube

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// GVR identifies a namespaced resource collection.
type GVR struct {
	Group    string // "" for the core group
	Version  string
	Resource string // plural, lower case
	Kind     string
}

// APIVersion returns the apiVersion string used in manifests.
func (g GVR) APIVersion() string {
	if g.Group == "" {
		return g.Version
	}
	return g.Group + "/" + g.Version
}

func (g GVR) path(namespace, name string) string {
	var b strings.Builder
	if g.Group == "" {
		b.WriteString("/api/" + g.Version)
	} else {
		b.WriteString("/apis/" + g.Group + "/" + g.Version)
	}
	if namespace != "" {
		b.WriteString("/namespaces/" + url.PathEscape(namespace))
	}
	b.WriteString("/" + g.Resource)
	if name != "" {
		b.WriteString("/" + url.PathEscape(name))
	}
	return b.String()
}

// Resources used by podforge.
var (
	ConfigMaps      = GVR{"", "v1", "configmaps", "ConfigMap"}
	Secrets         = GVR{"", "v1", "secrets", "Secret"}
	Services        = GVR{"", "v1", "services", "Service"}
	Pods            = GVR{"", "v1", "pods", "Pod"}
	PVCs            = GVR{"", "v1", "persistentvolumeclaims", "PersistentVolumeClaim"}
	Events          = GVR{"", "v1", "events", "Event"}
	StatefulSets    = GVR{"apps", "v1", "statefulsets", "StatefulSet"}
	Gateways        = GVR{"networking.istio.io", "v1", "gateways", "Gateway"}
	VirtualServices = GVR{"networking.istio.io", "v1", "virtualservices", "VirtualService"}
)

// StatusError is a non-2xx answer from the API server.
type StatusError struct {
	Code    int    `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("kubernetes api: %d %s: %s", e.Code, e.Reason, e.Message)
}

func statusCode(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

// IsNotFound reports whether err is a 404 from the API server.
func IsNotFound(err error) bool { return statusCode(err) == http.StatusNotFound }

// IsConflict reports a 409 caused by a stale resourceVersion.
func IsConflict(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusConflict && se.Reason != "AlreadyExists"
}

// IsAlreadyExists reports a 409 caused by creating an existing object.
func IsAlreadyExists(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Code == http.StatusConflict && se.Reason == "AlreadyExists"
}

// IsInvalid reports a 422 validation failure.
func IsInvalid(err error) bool { return statusCode(err) == http.StatusUnprocessableEntity }

// IsForbidden reports a 403 (RBAC, quota or admission).
func IsForbidden(err error) bool { return statusCode(err) == http.StatusForbidden }

// Client talks to one API server.
type Client struct {
	base         string
	hc           *http.Client
	token        func() (string, error)
	fieldManager string
	userAgent    string
}

// Options configures New.
type Options struct {
	// BaseURL is the API server root, for example https://10.96.0.1:443.
	BaseURL string
	// HTTPClient is optional; a client with sane timeouts is used when nil.
	HTTPClient *http.Client
	// Token returns the bearer token for a request; nil means anonymous.
	Token func() (string, error)
	// FieldManager names this client for Server-Side Apply.
	FieldManager string
	UserAgent    string
}

// New builds a client from explicit options (tests, local development).
func New(o Options) *Client {
	hc := o.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	fm := o.FieldManager
	if fm == "" {
		fm = "podforge"
	}
	ua := o.UserAgent
	if ua == "" {
		ua = "podforge"
	}
	return &Client{base: strings.TrimRight(o.BaseURL, "/"), hc: hc, token: o.Token, fieldManager: fm, userAgent: ua}
}

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

// InCluster builds a client from the pod's projected service account volume.
// The token file is re-read (with a short cache) because bound tokens rotate.
func InCluster(fieldManager, userAgent string) (*Client, error) {
	host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, errors.New("not running in a cluster: KUBERNETES_SERVICE_HOST/PORT are not set")
	}
	caPEM, err := os.ReadFile(serviceAccountDir + "/ca.crt")
	if err != nil {
		return nil, fmt.Errorf("read cluster CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, errors.New("cluster CA bundle contains no certificates")
	}
	tr := &http.Transport{
		TLSClientConfig:       &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   8,
		ForceAttemptHTTP2:     true,
	}
	return New(Options{
		BaseURL:      "https://" + net.JoinHostPort(host, port),
		HTTPClient:   &http.Client{Transport: tr, Timeout: 30 * time.Second},
		Token:        fileToken(serviceAccountDir+"/token", time.Minute),
		FieldManager: fieldManager,
		UserAgent:    userAgent,
	}), nil
}

func fileToken(path string, ttl time.Duration) func() (string, error) {
	var (
		mu      sync.Mutex
		cached  string
		expires time.Time
	)
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if cached != "" && time.Now().Before(expires) {
			return cached, nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read service account token: %w", err)
		}
		cached, expires = strings.TrimSpace(string(b)), time.Now().Add(ttl)
		return cached, nil
	}
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, contentType string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("encode request: %w", err)
		}
		rdr = bytes.NewReader(b)
	}
	u := c.base + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)
	if body != nil {
		req.Header.Set("Content-Type", contentType)
	}
	if c.token != nil {
		tok, err := c.token()
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("kubernetes api %s %s: %w", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return fmt.Errorf("kubernetes api %s %s: read body: %w", method, path, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		se := &StatusError{Code: resp.StatusCode}
		if json.Unmarshal(data, se) != nil || se.Message == "" {
			se.Message = strings.TrimSpace(string(data))
			if len(se.Message) > 300 {
				se.Message = se.Message[:300]
			}
		}
		se.Code = resp.StatusCode
		if se.Reason == "" {
			se.Reason = http.StatusText(resp.StatusCode)
		}
		return se
	}
	if out != nil && len(data) > 0 {
		if err := json.Unmarshal(data, out); err != nil {
			return fmt.Errorf("kubernetes api %s %s: decode: %w", method, path, err)
		}
	}
	return nil
}

// Get fetches one object into out.
func (c *Client) Get(ctx context.Context, gvr GVR, namespace, name string, out any) error {
	return c.do(ctx, http.MethodGet, gvr.path(namespace, name), nil, "", nil, out)
}

// ListOptions narrows a list call.
type ListOptions struct {
	LabelSelector string
	FieldSelector string
}

type listEnvelope struct {
	Metadata struct {
		Continue string `json:"continue"`
	} `json:"metadata"`
	Items []json.RawMessage `json:"items"`
}

// ListRaw returns every item of a collection, following continue tokens.
func (c *Client) ListRaw(ctx context.Context, gvr GVR, namespace string, opts ListOptions) ([]json.RawMessage, error) {
	var all []json.RawMessage
	cont := ""
	for {
		q := url.Values{"limit": {"500"}}
		if opts.LabelSelector != "" {
			q.Set("labelSelector", opts.LabelSelector)
		}
		if opts.FieldSelector != "" {
			q.Set("fieldSelector", opts.FieldSelector)
		}
		if cont != "" {
			q.Set("continue", cont)
		}
		var env listEnvelope
		if err := c.do(ctx, http.MethodGet, gvr.path(namespace, ""), q, "", nil, &env); err != nil {
			return nil, err
		}
		all = append(all, env.Items...)
		if cont = env.Metadata.Continue; cont == "" {
			return all, nil
		}
	}
}

// List decodes every item of a collection into T.
func List[T any](ctx context.Context, c *Client, gvr GVR, namespace string, opts ListOptions) ([]T, error) {
	raw, err := c.ListRaw(ctx, gvr, namespace, opts)
	if err != nil {
		return nil, err
	}
	out := make([]T, 0, len(raw))
	for _, r := range raw {
		var v T
		if err := json.Unmarshal(r, &v); err != nil {
			return nil, fmt.Errorf("decode %s: %w", gvr.Resource, err)
		}
		out = append(out, v)
	}
	return out, nil
}

func withTypeMeta(gvr GVR, obj map[string]any) map[string]any {
	if _, ok := obj["apiVersion"]; !ok {
		obj["apiVersion"] = gvr.APIVersion()
	}
	if _, ok := obj["kind"]; !ok {
		obj["kind"] = gvr.Kind
	}
	return obj
}

func objectName(obj map[string]any) string {
	md, _ := obj["metadata"].(map[string]any)
	name, _ := md["name"].(string)
	return name
}

// Create POSTs a new object. out may be nil.
func (c *Client) Create(ctx context.Context, gvr GVR, namespace string, obj map[string]any, out any) error {
	return c.do(ctx, http.MethodPost, gvr.path(namespace, ""), nil, "application/json", withTypeMeta(gvr, obj), out)
}

// Update PUTs a full object; metadata.resourceVersion in obj gives optimistic
// concurrency (a stale version returns a conflict).
func (c *Client) Update(ctx context.Context, gvr GVR, namespace string, obj map[string]any, out any) error {
	name := objectName(obj)
	if name == "" {
		return errors.New("update: metadata.name is required")
	}
	return c.do(ctx, http.MethodPut, gvr.path(namespace, name), nil, "application/json", withTypeMeta(gvr, obj), out)
}

// Apply performs a forced Server-Side Apply of obj: create-or-update in one
// call, taking ownership of every field present in obj.
func (c *Client) Apply(ctx context.Context, gvr GVR, namespace string, obj map[string]any) error {
	name := objectName(obj)
	if name == "" {
		return errors.New("apply: metadata.name is required")
	}
	q := url.Values{"fieldManager": {c.fieldManager}, "force": {"true"}}
	// JSON is valid YAML, which is what the apply-patch media type expects.
	return c.do(ctx, http.MethodPatch, gvr.path(namespace, name), q, "application/apply-patch+yaml", withTypeMeta(gvr, obj), nil)
}

// MergePatch sends an RFC 7386 JSON merge patch.
func (c *Client) MergePatch(ctx context.Context, gvr GVR, namespace, name string, patch map[string]any) error {
	return c.do(ctx, http.MethodPatch, gvr.path(namespace, name), nil, "application/merge-patch+json", patch, nil)
}

// Delete removes an object and lets the garbage collector remove dependents
// in the background. Deleting something that is already gone is not an error.
func (c *Client) Delete(ctx context.Context, gvr GVR, namespace, name string) error {
	body := map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "propagationPolicy": "Background"}
	err := c.do(ctx, http.MethodDelete, gvr.path(namespace, name), nil, "application/json", body, nil)
	if IsNotFound(err) {
		return nil
	}
	return err
}

// Ping checks that the API server answers and the credentials are accepted.
func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/version", nil, "", nil, nil)
}

// RetryOnConflict runs fn until it stops returning a resourceVersion conflict.
func RetryOnConflict(ctx context.Context, fn func() error) error {
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		if err = fn(); !IsConflict(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(20*(attempt+1)) * time.Millisecond):
		}
	}
	return err
}

// BaseURL returns the API server root this client talks to.
func (c *Client) BaseURL() string { return c.base }
