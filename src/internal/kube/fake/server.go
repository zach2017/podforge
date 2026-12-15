// Package fake is an in-memory stand-in for the Kubernetes API server. It
// implements just enough REST semantics (get, list with selectors, create,
// update with optimistic concurrency, server-side apply, merge patch, delete
// with owner-reference garbage collection) to exercise the provisioner in unit
// tests and to run the whole stack on a laptop without a cluster
// (`make dev`). It is not a conformance-grade API server.
package fake

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type resourceInfo struct {
	Group, Kind string
	dns1035     bool // name must be a DNS label starting with a letter
}

var resources = map[string]resourceInfo{
	"configmaps":             {"", "ConfigMap", false},
	"secrets":                {"", "Secret", false},
	"services":               {"", "Service", true},
	"pods":                   {"", "Pod", false},
	"persistentvolumeclaims": {"", "PersistentVolumeClaim", false},
	"events":                 {"", "Event", false},
	"statefulsets":           {"apps", "StatefulSet", false},
	"gateways":               {"networking.istio.io", "Gateway", false},
	"virtualservices":        {"networking.istio.io", "VirtualService", false},
}

// Access is one authorisation-relevant request, recorded so tests can compare
// what the provisioner actually calls with the RBAC rules shipped in the chart.
type Access struct {
	Verb     string `json:"verb"`
	Group    string `json:"group"`
	Resource string `json:"resource"`
}

// NamedAccess is an Access together with the name of the object it was for.
// The name is empty for list and create, which RBAC cannot restrict to names.
// Tests use it to compare what a program calls with a Role that names the
// objects it may touch (resourceNames).
type NamedAccess struct {
	Verb     string `json:"verb"`
	Group    string `json:"group"`
	Resource string `json:"resource"`
	Name     string `json:"name"`
}

// Server is the fake API server. The zero value is not usable; call New.
type Server struct {
	mu      sync.Mutex
	objects map[string]map[string]any            // key -> object
	applied map[string]map[string]map[string]any // key -> field manager -> last applied config
	rv      int64
	uid     int64
	access  map[Access]bool
	named   map[NamedAccess]bool

	// Token, when set, is the only bearer token the server accepts.
	Token string
	// Now is the clock used for timestamps and simulated pod start-up.
	Now func() time.Time
	// StartDelay is how long a simulated pod stays Pending.
	StartDelay time.Duration
	// Disabled lists resources that should answer 404, to simulate a cluster
	// without (for example) the Istio CRDs.
	Disabled map[string]bool
}

// New returns an empty server.
func New() *Server {
	return &Server{
		objects:  map[string]map[string]any{},
		applied:  map[string]map[string]map[string]any{},
		access:   map[Access]bool{},
		named:    map[NamedAccess]bool{},
		Now:      time.Now,
		Disabled: map[string]bool{},
	}
}

func key(group, resource, ns, name string) string {
	return group + "|" + resource + "|" + ns + "|" + name
}

func deepCopy[T any](v T) T {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	var out T
	if err := json.Unmarshal(b, &out); err != nil {
		panic(err)
	}
	return out
}

func nested(obj map[string]any, path ...string) (any, bool) {
	var cur any = obj
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[p]; !ok {
			return nil, false
		}
	}
	return cur, true
}

func nestedString(obj map[string]any, path ...string) string {
	v, _ := nested(obj, path...)
	s, _ := v.(string)
	return s
}

func nestedMap(obj map[string]any, path ...string) map[string]any {
	v, _ := nested(obj, path...)
	m, _ := v.(map[string]any)
	return m
}

func ensureMap(obj map[string]any, k string) map[string]any {
	m, ok := obj[k].(map[string]any)
	if !ok {
		m = map[string]any{}
		obj[k] = m
	}
	return m
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeStatus(w http.ResponseWriter, code int, reason, msg string) {
	writeJSON(w, code, map[string]any{
		"kind": "Status", "apiVersion": "v1", "status": "Failure",
		"message": msg, "reason": reason, "code": code,
	})
}

type request struct {
	group, version, ns, resource, name string
}

func parsePath(p string) (request, bool) {
	parts := strings.Split(strings.Trim(p, "/"), "/")
	var r request
	switch {
	case len(parts) >= 2 && parts[0] == "api":
		r.version, parts = parts[1], parts[2:]
	case len(parts) >= 3 && parts[0] == "apis":
		r.group, r.version, parts = parts[1], parts[2], parts[3:]
	default:
		return r, false
	}
	if len(parts) >= 2 && parts[0] == "namespaces" {
		r.ns, parts = parts[1], parts[2:]
	}
	if len(parts) == 0 || len(parts) > 2 {
		return r, false
	}
	r.resource = parts[0]
	if len(parts) == 2 {
		r.name = parts[1]
	}
	return r, true
}

// ServeHTTP implements the REST surface.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/version" || r.URL.Path == "/readyz" || r.URL.Path == "/healthz" {
		writeJSON(w, http.StatusOK, map[string]any{"major": "1", "minor": "0", "gitVersion": "v0.0.0-fake"})
		return
	}
	if s.Token != "" && r.Header.Get("Authorization") != "Bearer "+s.Token {
		writeStatus(w, http.StatusUnauthorized, "Unauthorized", "Unauthorized")
		return
	}
	req, ok := parsePath(r.URL.Path)
	info, known := resources[req.resource]
	if !ok || !known || info.Group != req.group || req.ns == "" || s.Disabled[req.resource] {
		writeStatus(w, http.StatusNotFound, "NotFound", "the server could not find the requested resource")
		return
	}
	var body map[string]any
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
		if err != nil || json.Unmarshal(raw, &body) != nil {
			writeStatus(w, http.StatusBadRequest, "BadRequest", "request body is not valid JSON")
			return
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	apiVersion := req.version
	if req.group != "" {
		apiVersion = req.group + "/" + req.version
	}
	k := key(req.group, req.resource, req.ns, req.name)

	switch {
	case r.Method == http.MethodGet && req.name == "":
		s.record("list", req)
		sel, err := parseSelector(r.URL.Query().Get("labelSelector"))
		if err != nil {
			writeStatus(w, http.StatusBadRequest, "BadRequest", err.Error())
			return
		}
		fields := parseFieldSelector(r.URL.Query().Get("fieldSelector"))
		items := []any{}
		for _, o := range s.sorted(req.group, req.resource, req.ns) {
			if sel.matches(nestedMap(o, "metadata", "labels")) && fields.matches(o) {
				items = append(items, deepCopy(o))
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"kind": info.Kind + "List", "apiVersion": apiVersion,
			"metadata": map[string]any{"resourceVersion": fmt.Sprint(s.rv)}, "items": items,
		})

	case r.Method == http.MethodGet:
		s.record("get", req)
		o, ok := s.objects[k]
		if !ok {
			s.notFound(w, req)
			return
		}
		writeJSON(w, http.StatusOK, deepCopy(o))

	case r.Method == http.MethodPost && req.name == "":
		s.record("create", req)
		name := nestedString(body, "metadata", "name")
		k = key(req.group, req.resource, req.ns, name)
		if _, exists := s.objects[k]; exists {
			writeStatus(w, http.StatusConflict, "AlreadyExists", fmt.Sprintf("%s %q already exists", req.resource, name))
			return
		}
		obj, msg := s.admit(req, info, apiVersion, nil, body)
		if msg != "" {
			writeStatus(w, http.StatusUnprocessableEntity, "Invalid", msg)
			return
		}
		s.objects[k] = obj
		writeJSON(w, http.StatusCreated, deepCopy(obj))

	case r.Method == http.MethodPut && req.name != "":
		s.record("update", req)
		old, ok := s.objects[k]
		if !ok {
			s.notFound(w, req)
			return
		}
		if rv := nestedString(body, "metadata", "resourceVersion"); rv != "" && rv != nestedString(old, "metadata", "resourceVersion") {
			writeStatus(w, http.StatusConflict, "Conflict", fmt.Sprintf(
				"Operation cannot be fulfilled on %s %q: the object has been modified; please apply your changes to the latest version and try again", req.resource, req.name))
			return
		}
		obj, msg := s.admit(req, info, apiVersion, old, body)
		if msg != "" {
			writeStatus(w, http.StatusUnprocessableEntity, "Invalid", msg)
			return
		}
		s.objects[k] = obj
		writeJSON(w, http.StatusOK, deepCopy(obj))

	case r.Method == http.MethodPatch && req.name != "":
		s.record("patch", req)
		old, exists := s.objects[k]
		ct := strings.TrimSpace(strings.Split(r.Header.Get("Content-Type"), ";")[0])
		var merged map[string]any
		switch ct {
		case "application/apply-patch+yaml":
			mgr := r.URL.Query().Get("fieldManager")
			if mgr == "" {
				writeStatus(w, http.StatusBadRequest, "BadRequest", "fieldManager is required for apply patch")
				return
			}
			if nestedString(body, "metadata", "name") != req.name {
				writeStatus(w, http.StatusBadRequest, "BadRequest", "metadata.name in the applied configuration must match the URL")
				return
			}
			if _, has := nested(body, "metadata", "managedFields"); has {
				writeStatus(w, http.StatusBadRequest, "BadRequest", "metadata.managedFields must be nil")
				return
			}
			if !exists {
				// Applying a missing object needs the create permission too.
				s.record("create", req)
				merged = deepCopy(body)
			} else {
				merged = deepCopy(old)
				if last := s.applied[k][mgr]; last != nil {
					removeOwned(merged, last)
				}
				mergeInto(merged, body)
			}
			obj, msg := s.admit(req, info, apiVersion, old, merged)
			if msg != "" {
				writeStatus(w, http.StatusUnprocessableEntity, "Invalid", msg)
				return
			}
			if s.applied[k] == nil {
				s.applied[k] = map[string]map[string]any{}
			}
			s.applied[k][mgr] = deepCopy(body)
			s.objects[k] = obj
			code := http.StatusOK
			if !exists {
				code = http.StatusCreated
			}
			writeJSON(w, code, deepCopy(obj))
		case "application/merge-patch+json":
			if !exists {
				s.notFound(w, req)
				return
			}
			merged, _ = mergePatch(deepCopy(old), body).(map[string]any)
			obj, msg := s.admit(req, info, apiVersion, old, merged)
			if msg != "" {
				writeStatus(w, http.StatusUnprocessableEntity, "Invalid", msg)
				return
			}
			s.objects[k] = obj
			writeJSON(w, http.StatusOK, deepCopy(obj))
		default:
			writeStatus(w, http.StatusUnsupportedMediaType, "UnsupportedMediaType", "unsupported patch type "+ct)
		}

	case r.Method == http.MethodDelete && req.name != "":
		s.record("delete", req)
		o, ok := s.objects[k]
		if !ok {
			s.notFound(w, req)
			return
		}
		s.remove(k)
		s.collectGarbage()
		writeJSON(w, http.StatusOK, deepCopy(o))

	default:
		writeStatus(w, http.StatusMethodNotAllowed, "MethodNotAllowed", "method not allowed")
	}
}

func (s *Server) notFound(w http.ResponseWriter, req request) {
	writeStatus(w, http.StatusNotFound, "NotFound", fmt.Sprintf("%s %q not found", req.resource, req.name))
}

func (s *Server) remove(k string) {
	delete(s.objects, k)
	delete(s.applied, k)
}

func (s *Server) sorted(group, resource, ns string) []map[string]any {
	prefix := key(group, resource, ns, "")
	keys := make([]string, 0, 16)
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, s.objects[k])
	}
	return out
}

// collectGarbage removes objects whose owners are all gone, like the
// kube-controller-manager garbage collector does in the background.
func (s *Server) collectGarbage() {
	for {
		uids := map[string]bool{}
		for _, o := range s.objects {
			uids[nestedString(o, "metadata", "uid")] = true
		}
		removed := false
		for k, o := range s.objects {
			refs, _ := nested(o, "metadata", "ownerReferences")
			list, _ := refs.([]any)
			if len(list) == 0 {
				continue
			}
			alive := false
			for _, r := range list {
				if m, ok := r.(map[string]any); ok {
					if uid, _ := m["uid"].(string); uids[uid] {
						alive = true
					}
				}
			}
			if !alive {
				s.remove(k)
				removed = true
			}
		}
		if !removed {
			return
		}
	}
}

var (
	subdomainRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	dns1035Re   = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)
	labelValRe  = regexp.MustCompile(`^(([A-Za-z0-9][-A-Za-z0-9_.]*)?[A-Za-z0-9])?$`)
	labelKeyRe  = regexp.MustCompile(`^([a-z0-9]([-a-z0-9.]*[a-z0-9])?/)?[A-Za-z0-9]([-A-Za-z0-9_.]*[A-Za-z0-9])?$`)
)

// admit validates and completes an object the way the API server would, and
// returns a non-empty message when the object must be rejected.
func (s *Server) admit(req request, info resourceInfo, apiVersion string, old, obj map[string]any) (map[string]any, string) {
	obj = deepCopy(obj)
	md := ensureMap(obj, "metadata")
	name, _ := md["name"].(string)
	if req.name != "" && name != req.name {
		return nil, "metadata.name: Invalid value: must match the name in the URL"
	}
	if ns, ok := md["namespace"].(string); ok && ns != req.ns {
		return nil, "metadata.namespace: Invalid value: does not match the namespace in the URL"
	}
	if info.dns1035 {
		if len(name) > 63 || !dns1035Re.MatchString(name) {
			return nil, fmt.Sprintf("metadata.name: Invalid value: %q: a DNS-1035 label must consist of lower case alphanumeric characters or '-', start with an alphabetic character, and end with an alphanumeric character", name)
		}
	} else if len(name) > 253 || !subdomainRe.MatchString(name) {
		return nil, fmt.Sprintf("metadata.name: Invalid value: %q: a lowercase RFC 1123 subdomain must consist of lower case alphanumeric characters, '-' or '.'", name)
	}
	if kind, ok := obj["kind"].(string); ok && kind != info.Kind {
		return nil, fmt.Sprintf("kind: Invalid value: %q: expected %s", kind, info.Kind)
	}
	if av, ok := obj["apiVersion"].(string); ok && av != apiVersion {
		return nil, fmt.Sprintf("apiVersion: Invalid value: %q: expected %s", av, apiVersion)
	}
	if msg := validateLabels(nestedMap(obj, "metadata", "labels"), "metadata.labels"); msg != "" {
		return nil, msg
	}
	switch req.resource {
	case "configmaps":
		for k, v := range nestedMap(obj, "data") {
			if _, ok := v.(string); !ok {
				return nil, fmt.Sprintf("data[%s]: Invalid value: must be a string", k)
			}
		}
	case "secrets":
		for k, v := range nestedMap(obj, "data") {
			sv, ok := v.(string)
			if _, err := base64.StdEncoding.DecodeString(sv); !ok || err != nil {
				return nil, fmt.Sprintf("data[%s]: Invalid value: must be base64", k)
			}
		}
	case "statefulsets":
		if msg := validateLabels(nestedMap(obj, "spec", "template", "metadata", "labels"), "spec.template.metadata.labels"); msg != "" {
			return nil, msg
		}
		sel := nestedMap(obj, "spec", "selector", "matchLabels")
		tl := nestedMap(obj, "spec", "template", "metadata", "labels")
		for k, v := range sel {
			if tl[k] != v {
				return nil, "spec.template.metadata.labels: Invalid value: `selector` does not match template `labels`"
			}
		}
		if old != nil {
			for _, f := range []string{"selector", "serviceName", "volumeClaimTemplates", "podManagementPolicy"} {
				a, _ := nested(old, "spec", f)
				b, _ := nested(obj, "spec", f)
				if !reflect.DeepEqual(a, b) {
					return nil, "spec: Forbidden: updates to statefulset spec for fields other than 'replicas', 'ordinals', 'template', 'updateStrategy', 'persistentVolumeClaimRetentionPolicy' and 'minReadySeconds' are forbidden"
				}
			}
		}
	case "persistentvolumeclaims":
		if old != nil {
			a, _ := nested(old, "spec", "accessModes")
			b, _ := nested(obj, "spec", "accessModes")
			if !reflect.DeepEqual(a, b) {
				return nil, "spec: Forbidden: spec is immutable after creation except resources.requests"
			}
		}
	}

	md["namespace"] = req.ns
	obj["kind"], obj["apiVersion"] = info.Kind, apiVersion
	s.rv++
	md["resourceVersion"] = fmt.Sprint(s.rv)
	if old == nil {
		s.uid++
		sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s/%d", req.resource, name, s.uid)))
		h := hex.EncodeToString(sum[:16])
		md["uid"] = h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
		md["creationTimestamp"] = s.Now().UTC().Format(time.RFC3339)
		md["generation"] = float64(1)
	} else {
		om := nestedMap(old, "metadata")
		md["uid"], md["creationTimestamp"] = om["uid"], om["creationTimestamp"]
		gen, _ := om["generation"].(float64)
		if !reflect.DeepEqual(old["spec"], obj["spec"]) {
			gen++
		}
		md["generation"] = gen
		if _, has := obj["status"]; !has {
			if st, ok := old["status"]; ok {
				obj["status"] = st
			}
		}
	}
	return obj, ""
}

func validateLabels(labels map[string]any, path string) string {
	for k, v := range labels {
		sv, ok := v.(string)
		if !ok || len(sv) > 63 || !labelValRe.MatchString(sv) {
			return fmt.Sprintf("%s: Invalid value: %q: a valid label must be an empty string or consist of alphanumeric characters, '-', '_' or '.'", path, v)
		}
		if len(k) > 253+1+63 || !labelKeyRe.MatchString(k) {
			return fmt.Sprintf("%s: Invalid value: %q: not a qualified name", path, k)
		}
	}
	return ""
}

// removeOwned deletes from dst every field that owned set, so that a later
// apply which omits the field really removes it.
func removeOwned(dst, owned map[string]any) {
	for k, ov := range owned {
		dv, ok := dst[k]
		if !ok {
			continue
		}
		om, oIsMap := ov.(map[string]any)
		dm, dIsMap := dv.(map[string]any)
		if oIsMap && dIsMap {
			removeOwned(dm, om)
			if len(dm) == 0 {
				delete(dst, k)
			}
			continue
		}
		delete(dst, k)
	}
}

func mergeInto(dst, src map[string]any) {
	for k, v := range src {
		if sm, ok := v.(map[string]any); ok {
			dm, ok := dst[k].(map[string]any)
			if !ok {
				dm = map[string]any{}
				dst[k] = dm
			}
			mergeInto(dm, sm)
			continue
		}
		dst[k] = deepCopy(v)
	}
}

// mergePatch implements RFC 7386.
func mergePatch(target, patch any) any {
	pm, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	tm, ok := target.(map[string]any)
	if !ok {
		tm = map[string]any{}
	}
	for k, v := range pm {
		if v == nil {
			delete(tm, k)
			continue
		}
		tm[k] = mergePatch(tm[k], v)
	}
	return tm
}

type requirement struct {
	key, value string
	op         string // "=", "!=", "exists", "!exists"
}

type selector []requirement

func parseSelector(s string) (selector, error) {
	var sel selector
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		switch {
		case part == "":
		case strings.Contains(part, "!="):
			kv := strings.SplitN(part, "!=", 2)
			sel = append(sel, requirement{strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1]), "!="})
		case strings.Contains(part, "=="):
			kv := strings.SplitN(part, "==", 2)
			sel = append(sel, requirement{strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1]), "="})
		case strings.Contains(part, "="):
			kv := strings.SplitN(part, "=", 2)
			sel = append(sel, requirement{strings.TrimSpace(kv[0]), strings.TrimSpace(kv[1]), "="})
		case strings.HasPrefix(part, "!"):
			sel = append(sel, requirement{strings.TrimPrefix(part, "!"), "", "!exists"})
		case strings.ContainsAny(part, " ()"):
			return nil, fmt.Errorf("unable to parse requirement: set-based selectors are not supported by the fake: %q", part)
		default:
			sel = append(sel, requirement{part, "", "exists"})
		}
	}
	return sel, nil
}

func (sel selector) matches(labels map[string]any) bool {
	for _, r := range sel {
		v, has := labels[r.key]
		sv, _ := v.(string)
		switch r.op {
		case "=":
			if !has || sv != r.value {
				return false
			}
		case "!=":
			if has && sv == r.value {
				return false
			}
		case "exists":
			if !has {
				return false
			}
		case "!exists":
			if has {
				return false
			}
		}
	}
	return true
}

type fieldSelector map[string]string

func parseFieldSelector(s string) fieldSelector {
	fs := fieldSelector{}
	for _, part := range strings.Split(s, ",") {
		if kv := strings.SplitN(strings.TrimSpace(part), "=", 2); len(kv) == 2 {
			fs[kv[0]] = strings.TrimPrefix(kv[1], "=")
		}
	}
	return fs
}

func (fs fieldSelector) matches(obj map[string]any) bool {
	for path, want := range fs {
		if nestedString(obj, strings.Split(path, ".")...) != want {
			return false
		}
	}
	return true
}

// ---- helpers for tests and the local dev stack ------------------------------

// record notes one authorisation-relevant request.
func (s *Server) record(verb string, req request) {
	s.access[Access{verb, req.group, req.resource}] = true
	name := req.name
	if verb == "list" || verb == "create" {
		name = ""
	}
	s.named[NamedAccess{verb, req.group, req.resource, name}] = true
}

// NamedAccesses returns the distinct verb/group/resource/name combinations
// seen so far.
func (s *Server) NamedAccesses() []NamedAccess {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]NamedAccess, 0, len(s.named))
	for a := range s.named {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Group+out[i].Resource+out[i].Verb+out[i].Name < out[j].Group+out[j].Resource+out[j].Verb+out[j].Name
	})
	return out
}

// Accesses returns the distinct verb/group/resource combinations seen so far.
func (s *Server) Accesses() []Access {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Access, 0, len(s.access))
	for a := range s.access {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Group+out[i].Resource+out[i].Verb < out[j].Group+out[j].Resource+out[j].Verb
	})
	return out
}

// Dump returns a deep copy of every stored object, sorted by kind and name.
func (s *Server) Dump() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	keys := make([]string, 0, len(s.objects))
	for k := range s.objects {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]map[string]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, deepCopy(s.objects[k]))
	}
	return out
}

// Object returns a copy of one object, or nil when it does not exist.
func (s *Server) Object(resource, ns, name string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objects[key(resources[resource].Group, resource, ns, name)]
	if !ok {
		return nil
	}
	return deepCopy(o)
}

// Names lists the object names of one resource in a namespace.
func (s *Server) Names(resource, ns string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, o := range s.sorted(resources[resource].Group, resource, ns) {
		out = append(out, nestedString(o, "metadata", "name"))
	}
	return out
}

// Put stores an object directly, bypassing admission (test fixtures, and the
// simulated controllers which act with cluster-internal authority).
func (s *Server) Put(resource, ns string, obj map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putLocked(resource, ns, obj)
}

// Remove deletes an object directly, without going through the REST surface
// (and so without being recorded as an API access): what a test uses to say
// "somebody deleted this".
func (s *Server) Remove(resource, ns, name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.remove(key(resources[resource].Group, resource, ns, name))
}

func (s *Server) putLocked(resource, ns string, obj map[string]any) {
	info := resources[resource]
	md := ensureMap(obj, "metadata")
	md["namespace"] = ns
	name, _ := md["name"].(string)
	k := key(info.Group, resource, ns, name)
	s.rv++
	md["resourceVersion"] = fmt.Sprint(s.rv)
	if old, ok := s.objects[k]; ok {
		md["uid"] = nestedString(old, "metadata", "uid")
		md["creationTimestamp"] = nestedString(old, "metadata", "creationTimestamp")
	} else {
		s.uid++
		md["uid"] = fmt.Sprintf("00000000-0000-4000-8000-%012d", s.uid)
		md["creationTimestamp"] = s.Now().UTC().Format(time.RFC3339)
	}
	obj["kind"] = info.Kind
	if info.Group == "" {
		obj["apiVersion"] = "v1"
	} else if _, ok := obj["apiVersion"]; !ok {
		obj["apiVersion"] = info.Group + "/v1"
	}
	s.objects[k] = obj
}
