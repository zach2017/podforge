package provisioner

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"podforge/internal/kube"
	"podforge/internal/signer"
)

// SignerAPI is the part of the certificate sidecar the provisioner uses.
type SignerAPI interface {
	Healthy(ctx context.Context) error
	CA(ctx context.Context) (*signer.CAInfo, error)
	SignUser(ctx context.Context, req signer.UserCertRequest) (*signer.Certificate, error)
	SignHost(ctx context.Context, req signer.HostCertRequest) (*signer.Certificate, error)
	GenerateKey(ctx context.Context, comment string) (*signer.KeyPair, error)
}

// Service holds the business logic behind the HTTP API.
type Service struct {
	cfg    *Config
	kube   *kube.Client
	signer SignerAPI
	log    *slog.Logger
	now    func() time.Time
	locks  keyedMutex

	caMu      sync.Mutex
	ca        *signer.CAInfo
	caFetched time.Time
}

// NewService wires a Service.
func NewService(cfg *Config, k *kube.Client, s SignerAPI, log *slog.Logger) *Service {
	return &Service{cfg: cfg, kube: k, signer: s, log: log, now: time.Now}
}

// keyedMutex serialises operations per workspace. The provisioner runs as a
// single replica, so an in-process lock is enough to keep "read record,
// change, reconcile" sequences from interleaving.
type keyedMutex struct {
	mu sync.Mutex
	m  map[string]*lockEntry
}

type lockEntry struct {
	mu   sync.Mutex
	refs int
}

func (k *keyedMutex) lock(key string) (unlock func()) {
	k.mu.Lock()
	if k.m == nil {
		k.m = map[string]*lockEntry{}
	}
	e := k.m[key]
	if e == nil {
		e = &lockEntry{}
		k.m[key] = e
	}
	e.refs++
	k.mu.Unlock()
	e.mu.Lock()
	return func() {
		e.mu.Unlock()
		k.mu.Lock()
		if e.refs--; e.refs == 0 {
			delete(k.m, key)
		}
		k.mu.Unlock()
	}
}

func (s *Service) caInfo(ctx context.Context) (*signer.CAInfo, error) {
	s.caMu.Lock()
	defer s.caMu.Unlock()
	if s.ca != nil && s.now().Sub(s.caFetched) < 5*time.Minute {
		return s.ca, nil
	}
	ca, err := s.signer.CA(ctx)
	if err != nil {
		if s.ca != nil {
			return s.ca, nil // a stale public key is still the right key
		}
		return nil, err
	}
	s.ca, s.caFetched = ca, s.now()
	return ca, nil
}

// ---- records ----------------------------------------------------------------

func selectorFor(kind string) kube.ListOptions {
	return kube.ListOptions{LabelSelector: labelKind + "=" + kind}
}

func (s *Service) getRecord(ctx context.Context, name string) (*workspaceRecord, error) {
	var cm kube.ConfigMap
	if err := s.kube.Get(ctx, kube.ConfigMaps, s.cfg.Namespace, recordName(name), &cm); err != nil {
		if kube.IsNotFound(err) {
			return nil, notFound("workspace %q does not exist", name)
		}
		return nil, err
	}
	return decodeWorkspace(cm)
}

func (s *Service) listRecords(ctx context.Context) ([]*workspaceRecord, error) {
	cms, err := kube.List[kube.ConfigMap](ctx, s.kube, kube.ConfigMaps, s.cfg.Namespace, selectorFor(kindWorkspace))
	if err != nil {
		return nil, err
	}
	out := make([]*workspaceRecord, 0, len(cms))
	for _, cm := range cms {
		rec, err := decodeWorkspace(cm)
		if err != nil {
			s.log.Error("skipping corrupt workspace record", "name", cm.Metadata.Name, "error", err.Error())
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Spec.Name < out[j].Spec.Name })
	return out, nil
}

// updateSpec applies mutate to the stored spec with optimistic concurrency.
func (s *Service) updateSpec(ctx context.Context, name string, mutate func(*WorkspaceSpec) error) (*workspaceRecord, error) {
	var out *workspaceRecord
	err := kube.RetryOnConflict(ctx, func() error {
		rec, err := s.getRecord(ctx, name)
		if err != nil {
			return err
		}
		if rec.Meta.DeletionTimestamp != nil {
			return conflict("workspace %q is being deleted", name)
		}
		spec := rec.Spec
		spec.Volumes = append([]VolumeMount(nil), rec.Spec.Volumes...)
		if err := mutate(&spec); err != nil {
			return err
		}
		var cm kube.ConfigMap
		if err := s.kube.Update(ctx, kube.ConfigMaps, s.cfg.Namespace, encodeWorkspace(s.cfg.Namespace, spec, rec.Meta.ResourceVersion), &cm); err != nil {
			return err
		}
		out, err = decodeWorkspace(cm)
		return err
	})
	return out, err
}

func (s *Service) listCerts(ctx context.Context) ([]*certRecord, error) {
	cms, err := kube.List[kube.ConfigMap](ctx, s.kube, kube.ConfigMaps, s.cfg.Namespace, selectorFor(kindCert))
	if err != nil {
		return nil, err
	}
	out := make([]*certRecord, 0, len(cms))
	for _, cm := range cms {
		rec, err := decodeCert(cm)
		if err != nil {
			s.log.Error("skipping corrupt certificate record", "name", cm.Metadata.Name, "error", err.Error())
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

func (s *Service) getCert(ctx context.Context, id string) (*certRecord, error) {
	if !certIDRe.MatchString(id) {
		return nil, notFound("certificate %q does not exist", id)
	}
	var cm kube.ConfigMap
	if err := s.kube.Get(ctx, kube.ConfigMaps, s.cfg.Namespace, certName(id), &cm); err != nil {
		if kube.IsNotFound(err) {
			return nil, notFound("certificate %q does not exist", id)
		}
		return nil, err
	}
	return decodeCert(cm)
}

// ---- reconciliation ---------------------------------------------------------

// assignedPrincipals returns the principals of every usable certificate that
// is assigned to the workspace.
func (s *Service) assignedPrincipals(ctx context.Context, ws string) ([]string, error) {
	certs, err := s.listCerts(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	out := []string{}
	for _, c := range certs {
		if c.Status(now) == "active" && c.assignedTo(ws) {
			out = append(out, c.Principal)
		}
	}
	return out, nil
}

func (s *Service) applyTrust(ctx context.Context, rec *workspaceRecord) error {
	ca, err := s.caInfo(ctx)
	if err != nil {
		return fmt.Errorf("fetch CA public key: %w", err)
	}
	principals, err := s.assignedPrincipals(ctx, rec.Spec.Name)
	if err != nil {
		return err
	}
	return s.kube.Apply(ctx, kube.ConfigMaps, s.cfg.Namespace, s.cfg.renderTrust(rec, ca.UserCAPublicKey, principals))
}

// syncTrust re-renders the trust ConfigMap of one workspace and asks the
// kubelet to refresh the mounted copy right away. Without the nudge the
// change still arrives, but only with the next periodic volume sync (up to
// about a minute).
func (s *Service) syncTrust(ctx context.Context, ws string) error {
	unlock := s.locks.lock(ws)
	defer unlock()
	rec, err := s.getRecord(ctx, ws)
	if err != nil {
		var ae *APIError
		if errors.As(err, &ae) && ae.Status == 404 {
			return nil // workspace was deleted meanwhile; nothing to sync
		}
		return err
	}
	if err := s.applyTrust(ctx, rec); err != nil {
		return err
	}
	pods, err := kube.List[kube.Pod](ctx, s.kube, kube.Pods, s.cfg.Namespace, kube.ListOptions{LabelSelector: labelWorkspace + "=" + ws})
	if err != nil {
		s.log.Warn("could not list pods to refresh trust volume", "workspace", ws, "error", err.Error())
		return nil
	}
	stamp := s.now().UTC().Format(time.RFC3339)
	for _, p := range pods {
		patch := M{"metadata": M{"annotations": M{annTrustSyncedAt: stamp}}}
		if err := s.kube.MergePatch(ctx, kube.Pods, s.cfg.Namespace, p.Metadata.Name, patch); err != nil && !kube.IsNotFound(err) {
			s.log.Warn("could not nudge pod to refresh trust volume", "pod", p.Metadata.Name, "error", err.Error())
		}
	}
	return nil
}

const (
	hostKeyFile  = "ssh_host_ed25519_key"
	hostPubFile  = "ssh_host_ed25519_key.pub"
	hostCertFile = "ssh_host_ed25519_key-cert.pub"
)

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

// ensureHostKey makes sure the workspace has an SSH host key with a valid
// host certificate and returns a hash of the certificate. The hash goes into
// the pod template so that a renewed certificate rolls the pods (sshd reads
// its host certificate only at start-up).
//
// A certificate is re-issued when it is close to expiry, when the names it
// must cover change, and when the host CA is not the one that signed it (the
// CA was replaced): clients only trust the current CA.
func (s *Service) ensureHostKey(ctx context.Context, rec *workspaceRecord) (string, error) {
	ws := rec.Spec.Name
	principals := s.cfg.hostPrincipals(ws)
	principalsHash := shortHash(strings.Join(principals, ","))
	ttl := int64(s.cfg.SSH.HostCertTTL.D() / time.Second)
	keyID := "podforge-host:" + ws
	ca, err := s.caInfo(ctx)
	if err != nil {
		return "", fmt.Errorf("fetch CA public key: %w", err)
	}
	annotations := func(cert *signer.Certificate) M {
		return M{
			annHostNotAfter:   cert.ValidBefore.UTC().Format(time.RFC3339),
			annHostPrincipals: principalsHash,
			annHostCA:         ca.HostCAFingerprint,
		}
	}

	var sec kube.Secret
	err = s.kube.Get(ctx, kube.Secrets, s.cfg.Namespace, hostKeyName(ws), &sec)
	switch {
	case kube.IsNotFound(err):
		cert, err := s.signer.SignHost(ctx, signer.HostCertRequest{KeyID: keyID, Principals: principals, TTLSeconds: ttl})
		if err != nil {
			return "", fmt.Errorf("issue host certificate: %w", err)
		}
		labels := workspaceLabels(ws)
		labels[labelKind] = "ssh-host"
		md := s.cfg.meta(rec, hostKeyName(ws), labels)
		md["annotations"] = annotations(cert)
		obj := M{"metadata": md, "type": "Opaque", "data": M{
			hostKeyFile:  b64(cert.PrivateKey),
			hostPubFile:  b64(cert.PublicKey + "\n"),
			hostCertFile: b64(cert.Certificate + "\n"),
		}}
		if err := s.kube.Create(ctx, kube.Secrets, s.cfg.Namespace, obj, nil); err != nil {
			return "", err
		}
		return shortHash(cert.Certificate), nil
	case err != nil:
		return "", err
	}

	notAfter, _ := time.Parse(time.RFC3339, sec.Metadata.Annotations[annHostNotAfter])
	current := strings.TrimSpace(string(sec.Data[hostCertFile]))
	adopted := len(sec.Metadata.OwnerReferences) == 1 && sec.Metadata.OwnerReferences[0].UID == rec.Meta.UID
	fresh := current != "" &&
		sec.Metadata.Annotations[annHostPrincipals] == principalsHash &&
		sec.Metadata.Annotations[annHostCA] == ca.HostCAFingerprint &&
		s.now().Before(notAfter.Add(-s.cfg.SSH.HostCertRenewBefore.D()))
	if fresh && adopted {
		return shortHash(current), nil
	}

	patch := M{"metadata": M{"ownerReferences": ownerRefs(rec)}}
	if !fresh {
		pub := strings.TrimSpace(string(sec.Data[hostPubFile]))
		if pub == "" {
			return "", fmt.Errorf("secret %s has no host public key; delete it to have a new host key generated", hostKeyName(ws))
		}
		cert, err := s.signer.SignHost(ctx, signer.HostCertRequest{PublicKey: pub, KeyID: keyID, Principals: principals, TTLSeconds: ttl})
		if err != nil {
			return "", fmt.Errorf("renew host certificate: %w", err)
		}
		current = cert.Certificate
		patch["data"] = M{hostCertFile: b64(cert.Certificate + "\n")}
		patch["metadata"].(M)["annotations"] = annotations(cert)
		s.log.Info("renewed host certificate", "audit", true, "workspace", ws, "validBefore", cert.ValidBefore,
			"hostCA", ca.HostCAFingerprint)
	}
	// A merge patch leaves the private host key untouched.
	if err := s.kube.MergePatch(ctx, kube.Secrets, s.cfg.Namespace, hostKeyName(ws), patch); err != nil {
		return "", err
	}
	return shortHash(current), nil
}

// reconcile drives every object of one workspace to match its record. It is
// idempotent: it runs after each change and again on every resync, which is
// what repairs drift (a deleted Service, an expiring host certificate ...).
func (s *Service) reconcile(ctx context.Context, rec *workspaceRecord) error {
	ns, ws := s.cfg.Namespace, rec.Spec.Name
	if err := s.applyTrust(ctx, rec); err != nil {
		return fmt.Errorf("ssh trust: %w", err)
	}
	hostCertHash, err := s.ensureHostKey(ctx, rec)
	if err != nil {
		return fmt.Errorf("ssh host key: %w", err)
	}
	if err := s.kube.Apply(ctx, kube.Services, ns, s.cfg.renderHeadless(rec)); err != nil {
		return fmt.Errorf("headless service: %w", err)
	}
	if err := s.kube.Apply(ctx, kube.StatefulSets, ns, s.cfg.renderStatefulSet(rec, hostCertHash)); err != nil {
		return fmt.Errorf("statefulset: %w", err)
	}

	replicas := rec.Spec.RunningReplicas()
	for i := 0; i < replicas; i++ {
		if err := s.kube.Apply(ctx, kube.Services, ns, s.cfg.renderPodService(rec, i)); err != nil {
			return fmt.Errorf("service for %s: %w", podName(ws, i), err)
		}
		if !s.cfg.Gateway.Enabled {
			continue
		}
		if err := s.kube.Apply(ctx, kube.VirtualServices, ns, s.cfg.renderHTTPRoute(rec, i)); err != nil {
			return fmt.Errorf("http route for %s: %w", podName(ws, i), istioHint(err))
		}
		if err := s.kube.Apply(ctx, kube.VirtualServices, ns, s.cfg.renderSSHRoute(rec, i)); err != nil {
			return fmt.Errorf("ssh route for %s: %w", podName(ws, i), istioHint(err))
		}
	}
	if s.cfg.Gateway.Enabled {
		if replicas > 0 {
			if err := s.kube.Apply(ctx, kube.Gateways, ns, s.cfg.renderSSHGateway(rec, replicas)); err != nil {
				return fmt.Errorf("ssh gateway: %w", istioHint(err))
			}
		} else if err := s.kube.Delete(ctx, kube.Gateways, ns, sshGatewayName(ws)); err != nil {
			return fmt.Errorf("remove ssh gateway: %w", istioHint(err))
		}
	}
	return s.prune(ctx, ws, replicas)
}

func istioHint(err error) error {
	if kube.IsNotFound(err) {
		return apiError(502, "the Istio networking API (networking.istio.io/v1) is not available in this cluster; install Istio or set gateway.enabled=false")
	}
	return err
}

// prune removes per-pod Services and routes of ordinals that no longer exist.
func (s *Service) prune(ctx context.Context, ws string, replicas int) error {
	sel := kube.ListOptions{LabelSelector: labelWorkspace + "=" + ws + "," + labelPodIndex}
	kinds := []kube.GVR{kube.Services}
	if s.cfg.Gateway.Enabled {
		kinds = append(kinds, kube.VirtualServices)
	}
	for _, gvr := range kinds {
		items, err := kube.List[struct {
			Metadata kube.ObjectMeta `json:"metadata"`
		}](ctx, s.kube, gvr, s.cfg.Namespace, sel)
		if err != nil {
			return fmt.Errorf("list %s: %w", gvr.Resource, err)
		}
		for _, it := range items {
			idx, err := strconv.Atoi(it.Metadata.Labels[labelPodIndex])
			if err != nil || idx < replicas {
				continue
			}
			if err := s.kube.Delete(ctx, gvr, s.cfg.Namespace, it.Metadata.Name); err != nil {
				return fmt.Errorf("delete %s %s: %w", gvr.Resource, it.Metadata.Name, err)
			}
		}
	}
	return nil
}

// ReconcileAll reconciles every workspace and expires old certificate records.
func (s *Service) ReconcileAll(ctx context.Context) {
	recs, err := s.listRecords(ctx)
	if err != nil {
		s.log.Error("resync: list workspaces", "error", err.Error())
		return
	}
	known := map[string]bool{}
	for _, rec := range recs {
		known[rec.Spec.Name] = true
		if rec.Meta.DeletionTimestamp != nil {
			continue
		}
		func() {
			unlock := s.locks.lock(rec.Spec.Name)
			defer unlock()
			// Re-read under the lock: an API call may just have changed it.
			cur, err := s.getRecord(ctx, rec.Spec.Name)
			if err != nil {
				return
			}
			if err := s.reconcile(ctx, cur); err != nil {
				s.log.Error("resync: reconcile failed", "workspace", rec.Spec.Name, "error", err.Error())
			}
		}()
	}
	s.cleanupCerts(ctx, known)
}

// cleanupCerts deletes records that expired or were revoked long ago and
// drops assignments to workspaces that no longer exist.
func (s *Service) cleanupCerts(ctx context.Context, known map[string]bool) {
	certs, err := s.listCerts(ctx)
	if err != nil {
		s.log.Error("resync: list certificates", "error", err.Error())
		return
	}
	now := s.now()
	for _, c := range certs {
		ended := c.ValidBefore
		if c.RevokedAt != nil && c.RevokedAt.Before(ended) {
			ended = *c.RevokedAt
		}
		if c.Status(now) != "active" && now.Sub(ended) > s.cfg.SSH.CertRetention.D() {
			if err := s.kube.Delete(ctx, kube.ConfigMaps, s.cfg.Namespace, certName(c.ID)); err != nil {
				s.log.Warn("resync: delete expired certificate record", "id", c.ID, "error", err.Error())
			}
			continue
		}
		kept := c.Workspaces[:0:0]
		for _, w := range c.Workspaces {
			if known[w] {
				kept = append(kept, w)
			}
		}
		if len(kept) != len(c.Workspaces) {
			rec := c.CertRecord
			rec.Workspaces = kept
			if err := s.kube.Update(ctx, kube.ConfigMaps, s.cfg.Namespace, encodeCert(s.cfg.Namespace, rec, c.resourceVersion), nil); err != nil && !kube.IsConflict(err) {
				s.log.Warn("resync: update certificate record", "id", c.ID, "error", err.Error())
			}
		}
	}
}

// Run reconciles once immediately and then on every resync interval.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(s.cfg.ResyncInterval.D())
	defer t.Stop()
	for {
		rctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		s.ReconcileAll(rctx)
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// Ready reports whether the dependencies the API needs are reachable.
func (s *Service) Ready(ctx context.Context) error {
	if err := s.signer.Healthy(ctx); err != nil {
		return fmt.Errorf("certificate signer: %w", err)
	}
	if err := s.kube.Ping(ctx); err != nil {
		return fmt.Errorf("kubernetes api: %w", err)
	}
	return nil
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
