package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"

	"podforge/internal/httpx"
	"podforge/internal/kube"
	"podforge/internal/signer"
)

const maxRequestBody = 64 << 10

// Handler returns the provisioner's HTTP API. It is served on localhost only;
// the dashboard container in the same pod proxies /api/ to it.
func (s *Service) Handler(auth *Auth) http.Handler {
	mux := http.NewServeMux()
	api := &api{svc: s, auth: auth}

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, M{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := s.Ready(ctx); err != nil {
			writeJSON(w, http.StatusServiceUnavailable, M{"status": "not ready", "error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, M{"status": "ready"})
	})

	// Session endpoints work without a session (but not without the CSRF checks).
	mux.HandleFunc("GET /api/v1/session", api.getSession)
	mux.HandleFunc("POST /api/v1/session", api.guard(false, api.createSession))
	mux.HandleFunc("DELETE /api/v1/session", api.guard(false, api.deleteSession))

	for pattern, h := range map[string]handlerFunc{
		"GET /api/v1/meta": api.meta,

		"GET /api/v1/workspaces":                       api.listWorkspaces,
		"POST /api/v1/workspaces":                      api.createWorkspace,
		"GET /api/v1/workspaces/{name}":                api.getWorkspace,
		"DELETE /api/v1/workspaces/{name}":             api.deleteWorkspace,
		"POST /api/v1/workspaces/{name}/scale":         api.scaleWorkspace,
		"POST /api/v1/workspaces/{name}/stop":          api.stopWorkspace,
		"POST /api/v1/workspaces/{name}/start":         api.startWorkspace,
		"POST /api/v1/workspaces/{name}/restart":       api.restartWorkspace,
		"DELETE /api/v1/workspaces/{name}/pods/{pod}":  api.deletePod,
		"POST /api/v1/workspaces/{name}/volumes":       api.attachVolume,
		"DELETE /api/v1/workspaces/{name}/volumes/{v}": api.detachVolume,

		"GET /api/v1/volumes":         api.listVolumes,
		"POST /api/v1/volumes":        api.createVolume,
		"DELETE /api/v1/volumes/{id}": api.deleteVolume,

		"GET /api/v1/certificates":                 api.listCertificates,
		"POST /api/v1/certificates":                api.issueCertificate,
		"PUT /api/v1/certificates/{id}/workspaces": api.assignCertificate,
		"DELETE /api/v1/certificates/{id}":         api.revokeCertificate,
		"GET /api/v1/certificates/{id}/download":   api.downloadCertificate,
	} {
		mux.HandleFunc(pattern, api.guard(true, h))
	}
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusNotFound, M{"error": "no such API endpoint"})
	})
	return httpx.Middleware(s.log, mux)
}

type api struct {
	svc  *Service
	auth *Auth
}

type handlerFunc func(w http.ResponseWriter, r *http.Request) error

// guard applies the checks every API call must pass and turns handler errors
// into JSON responses.
func (a *api) guard(needSession bool, h handlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if err := sameOrigin(r); err != nil {
				a.fail(w, r, err)
				return
			}
		}
		if needSession {
			if _, ok := a.auth.sessionExpiry(r); !ok {
				a.fail(w, r, apiError(http.StatusUnauthorized, "sign in to continue"))
				return
			}
		}
		if err := h(w, r); err != nil {
			a.fail(w, r, err)
		}
	}
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// fail maps an error to a response. Messages from validation are shown as
// they are; anything unexpected is logged in full and reported generically.
func (a *api) fail(w http.ResponseWriter, r *http.Request, err error) {
	var (
		ae *APIError
		ke *kube.StatusError
		se *signer.Error
	)
	status, msg := http.StatusInternalServerError, "internal error; see the provisioner log"
	switch {
	case errors.As(err, &ae):
		status, msg = ae.Status, ae.Message
	case errors.Is(err, errTooManyAttempts):
		status, msg = http.StatusTooManyRequests, err.Error()
	case errors.As(err, &se):
		if signer.IsInvalid(err) {
			status, msg = http.StatusBadRequest, se.Message
		} else {
			status, msg = http.StatusBadGateway, "the certificate signer is not available; try again shortly"
		}
	case errors.As(err, &ke):
		switch {
		case kube.IsForbidden(err):
			// Quota, LimitRange and admission messages tell the user what to fix.
			status, msg = http.StatusForbidden, "Kubernetes refused the request: "+ke.Message
		case kube.IsInvalid(err):
			status, msg = http.StatusBadRequest, "Kubernetes rejected the object: "+ke.Message
		case kube.IsConflict(err) || kube.IsAlreadyExists(err):
			status, msg = http.StatusConflict, "the object changed while it was being updated; try again"
		default:
			status, msg = http.StatusBadGateway, "the Kubernetes API returned an error; see the provisioner log"
		}
	case errors.Is(err, context.DeadlineExceeded):
		status, msg = http.StatusGatewayTimeout, "the request took too long; check the workspace list before retrying"
	}
	if status >= 500 {
		a.svc.log.Error("request failed", "requestId", httpx.RequestID(r.Context()),
			"method", r.Method, "path", r.URL.Path, "status", status, "error", err.Error())
	}
	writeJSON(w, status, M{"error": msg})
}

// decodeBody reads a JSON request body strictly: correct media type, bounded
// size, no unknown fields and nothing after the object.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) error {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "application/json" {
		return apiError(http.StatusUnsupportedMediaType, "Content-Type must be application/json")
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return apiError(http.StatusRequestEntityTooLarge, "request body is too large")
		}
		return badRequest("request body is not valid JSON for this endpoint: %s", strings.TrimPrefix(err.Error(), "json: "))
	}
	if dec.More() {
		return badRequest("request body must contain a single JSON object")
	}
	return nil
}

// ---- session ----------------------------------------------------------------

func (a *api) getSession(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	expires, ok := a.auth.sessionExpiry(r)
	resp := M{"authenticated": ok}
	if ok {
		resp["expiresAt"] = expires.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, resp)
}

func (a *api) createSession(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Token string `json:"token"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		return err
	}
	expires, err := a.auth.login(w, req.Token)
	if err != nil {
		a.svc.log.Warn("sign-in failed", "audit", true, "requestId", httpx.RequestID(r.Context()), "reason", err.Error())
		return err
	}
	a.svc.log.Info("sign-in", "audit", true, "requestId", httpx.RequestID(r.Context()))
	writeJSON(w, http.StatusOK, M{"authenticated": true, "expiresAt": expires.UTC().Format(time.RFC3339)})
	return nil
}

func (a *api) deleteSession(w http.ResponseWriter, _ *http.Request) error {
	a.auth.logout(w)
	writeJSON(w, http.StatusOK, M{"authenticated": false})
	return nil
}

// ---- meta -------------------------------------------------------------------

func (a *api) meta(w http.ResponseWriter, r *http.Request) error {
	cfg := a.svc.cfg
	ca, err := a.svc.caInfo(r.Context())
	if err != nil {
		return err
	}
	images := cfg.Workspaces.AllowedImages
	anyImage := false
	listed := []string{}
	for _, img := range images {
		if img == "*" {
			anyImage = true
			continue
		}
		listed = append(listed, img)
	}
	writeJSON(w, http.StatusOK, M{
		"version":    httpx.Version,
		"namespace":  cfg.Namespace,
		"baseDomain": cfg.BaseDomain,
		"external":   M{"host": cfg.External.Host, "httpsPort": cfg.External.HTTPSPort, "sshPort": cfg.External.SSHPort},
		"routing":    M{"enabled": cfg.Gateway.Enabled},
		"workspaces": M{
			"defaultImage": cfg.Workspaces.DefaultImage, "images": listed, "anyImage": anyImage,
			"maxReplicas": cfg.Workspaces.MaxReplicas, "maxWorkspaces": cfg.Workspaces.MaxWorkspaces,
			"defaults": M{
				"replicas": cfg.Workspaces.Defaults.Replicas, "cpu": cfg.Workspaces.Defaults.CPU,
				"memory": cfg.Workspaces.Defaults.Memory, "homeSize": cfg.Workspaces.Defaults.HomeSize,
			},
			"limits": M{
				"maxCPU": cfg.Workspaces.Limits.MaxCPU, "maxMemory": cfg.Workspaces.Limits.MaxMemory,
				"maxVolumeSize": cfg.Workspaces.Limits.MaxVolumeSize,
			},
			"homeDir": cfg.homeDir(),
		},
		"ssh": M{
			"user":              cfg.Workspaces.User,
			"defaultTTLSeconds": int64(cfg.SSH.DefaultUserCertTTL.D() / time.Second),
			"maxTTLSeconds":     int64(cfg.SSH.MaxUserCertTTL.D() / time.Second),
			"userCAPublicKey":   ca.UserCAPublicKey,
			"userCAFingerprint": ca.UserCAFingerprint,
			"hostCAPublicKey":   ca.HostCAPublicKey,
			"hostCAFingerprint": ca.HostCAFingerprint,
			"knownHosts":        cfg.sshKnownHostsLine(ca.HostCAPublicKey),
			"knownHostsFile":    clientKnownHostsFile,
			"hostPattern":       cfg.sshHostPattern(),
			// Shell commands that set up an OpenSSH client; see clientsetup.go.
			"clientSetup": cfg.sshClientSetup(ca.HostCAPublicKey),
		},
	})
	return nil
}

// ---- workspaces -------------------------------------------------------------

func (a *api) listWorkspaces(w http.ResponseWriter, r *http.Request) error {
	items, err := a.svc.ListWorkspaces(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, M{"items": items})
	return nil
}

func (a *api) getWorkspace(w http.ResponseWriter, r *http.Request) error {
	v, err := a.svc.GetWorkspace(r.Context(), r.PathValue("name"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (a *api) createWorkspace(w http.ResponseWriter, r *http.Request) error {
	var req CreateWorkspaceRequest
	if err := decodeBody(w, r, &req); err != nil {
		return err
	}
	v, err := a.svc.CreateWorkspace(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, v)
	return nil
}

func (a *api) deleteWorkspace(w http.ResponseWriter, r *http.Request) error {
	purge, _ := strconv.ParseBool(r.URL.Query().Get("purge"))
	if err := a.svc.DeleteWorkspace(r.Context(), r.PathValue("name"), purge); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, M{"deleted": true, "purgedHomeVolumes": purge})
	return nil
}

func (a *api) scaleWorkspace(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Replicas *int `json:"replicas"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		return err
	}
	if req.Replicas == nil {
		return badRequest("replicas is required")
	}
	return a.reply(w)(a.svc.Scale(r.Context(), r.PathValue("name"), *req.Replicas))
}

func (a *api) reply(w http.ResponseWriter) func(v *WorkspaceView, err error) error {
	return func(v *WorkspaceView, err error) error {
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, v)
		return nil
	}
}

func (a *api) stopWorkspace(w http.ResponseWriter, r *http.Request) error {
	return a.reply(w)(a.svc.Stop(r.Context(), r.PathValue("name")))
}

func (a *api) startWorkspace(w http.ResponseWriter, r *http.Request) error {
	return a.reply(w)(a.svc.Start(r.Context(), r.PathValue("name")))
}

func (a *api) restartWorkspace(w http.ResponseWriter, r *http.Request) error {
	return a.reply(w)(a.svc.Restart(r.Context(), r.PathValue("name")))
}

func (a *api) deletePod(w http.ResponseWriter, r *http.Request) error {
	if err := a.svc.DeletePod(r.Context(), r.PathValue("name"), r.PathValue("pod")); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, M{"deleted": true})
	return nil
}

func (a *api) attachVolume(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Volume    string `json:"volume"`
		MountPath string `json:"mountPath"`
		ReadOnly  bool   `json:"readOnly"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		return err
	}
	return a.reply(w)(a.svc.AttachVolume(r.Context(), r.PathValue("name"),
		VolumeMount{Name: req.Volume, MountPath: req.MountPath, ReadOnly: req.ReadOnly}))
}

func (a *api) detachVolume(w http.ResponseWriter, r *http.Request) error {
	return a.reply(w)(a.svc.DetachVolume(r.Context(), r.PathValue("name"), r.PathValue("v")))
}

// ---- volumes ----------------------------------------------------------------

func (a *api) listVolumes(w http.ResponseWriter, r *http.Request) error {
	items, err := a.svc.ListVolumes(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, M{"items": items})
	return nil
}

func (a *api) createVolume(w http.ResponseWriter, r *http.Request) error {
	var req CreateVolumeRequest
	if err := decodeBody(w, r, &req); err != nil {
		return err
	}
	v, err := a.svc.CreateVolume(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, v)
	return nil
}

func (a *api) deleteVolume(w http.ResponseWriter, r *http.Request) error {
	if err := a.svc.DeleteVolume(r.Context(), r.PathValue("id")); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, M{"deleted": true})
	return nil
}

// ---- certificates -----------------------------------------------------------

func (a *api) listCertificates(w http.ResponseWriter, r *http.Request) error {
	items, err := a.svc.ListCertificates(r.Context())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, M{"items": items})
	return nil
}

func (a *api) issueCertificate(w http.ResponseWriter, r *http.Request) error {
	var req IssueCertRequest
	if err := decodeBody(w, r, &req); err != nil {
		return err
	}
	out, err := a.svc.IssueCertificate(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, out)
	return nil
}

func (a *api) assignCertificate(w http.ResponseWriter, r *http.Request) error {
	var req struct {
		Workspaces []string `json:"workspaces"`
	}
	if err := decodeBody(w, r, &req); err != nil {
		return err
	}
	v, err := a.svc.AssignCertificate(r.Context(), r.PathValue("id"), req.Workspaces)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, v)
	return nil
}

func (a *api) revokeCertificate(w http.ResponseWriter, r *http.Request) error {
	deleted, err := a.svc.RevokeCertificate(r.Context(), r.PathValue("id"))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, M{"revoked": true, "recordDeleted": deleted})
	return nil
}

func (a *api) downloadCertificate(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("id")
	text, err := a.svc.CertificateText(r.Context(), id)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="podforge-%s-cert.pub"`, id))
	_, _ = w.Write([]byte(text + "\n"))
	return nil
}
