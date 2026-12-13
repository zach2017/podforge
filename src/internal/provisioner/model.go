package provisioner

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"podforge/internal/kube"
)

// Labels and annotations written by podforge.
const (
	labelManagedBy  = "app.kubernetes.io/managed-by"
	labelName       = "app.kubernetes.io/name"
	labelInstance   = "app.kubernetes.io/instance"
	labelPartOf     = "app.kubernetes.io/part-of"
	labelKind       = "podforge.dev/kind"
	labelWorkspace  = "podforge.dev/workspace"
	labelPodIndex   = "podforge.dev/pod-index"
	labelVolume     = "podforge.dev/volume"
	labelVolumeKind = "podforge.dev/volume-kind"

	managedBy = "podforge"

	kindWorkspace = "workspace"
	kindCert      = "ssh-cert"
	kindVolume    = "volume"

	annRestartedAt    = "podforge.dev/restarted-at"
	annHostCert       = "podforge.dev/host-cert"
	annHostNotAfter   = "podforge.dev/host-cert-not-after"
	annHostPrincipals = "podforge.dev/host-cert-principals"
	annHostCA         = "podforge.dev/host-cert-ca"
	annTrustSyncedAt  = "podforge.dev/trust-synced-at"

	// The selector label Kubernetes puts on every StatefulSet pod.
	labelStatefulSetPod = "statefulset.kubernetes.io/pod-name"
)

// Object names. Workspace names cannot contain dots, so "<kind>.<name>" can
// never collide with another workspace's objects.
func recordName(ws string) string     { return "workspace." + ws }
func trustName(ws string) string      { return "ssh-trust." + ws }
func hostKeyName(ws string) string    { return "ssh-host." + ws }
func certName(id string) string       { return "ssh-cert." + id }
func headlessName(ws string) string   { return ws + "-hl" }
func sshGatewayName(ws string) string { return ws + "-ssh" }
func claimName(volume string) string  { return "vol-" + volume }
func podName(ws string, i int) string { return fmt.Sprintf("%s-%d", ws, i) }

// VolumeMount attaches a shared volume to every pod of a workspace.
type VolumeMount struct {
	Name      string `json:"name"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly"`
}

// WorkspaceSpec is the desired state of one workspace. It is stored as JSON in
// a ConfigMap (the workspace "record"); every other object is derived from it
// and owned by that ConfigMap, so deleting the record garbage-collects the
// StatefulSet, Services, routes and SSH material.
type WorkspaceSpec struct {
	Name             string        `json:"name"`
	Image            string        `json:"image"`
	Replicas         int           `json:"replicas"` // replicas while running
	Stopped          bool          `json:"stopped"`
	CPU              string        `json:"cpu"`
	Memory           string        `json:"memory"`
	HomeSize         string        `json:"homeSize"`
	StorageClassName string        `json:"storageClassName,omitempty"`
	Volumes          []VolumeMount `json:"volumes"`
	RestartedAt      string        `json:"restartedAt,omitempty"`
}

// RunningReplicas is what the StatefulSet should be scaled to right now.
func (s WorkspaceSpec) RunningReplicas() int {
	if s.Stopped {
		return 0
	}
	return s.Replicas
}

type workspaceRecord struct {
	Spec WorkspaceSpec
	Meta kube.ObjectMeta
}

func decodeWorkspace(cm kube.ConfigMap) (*workspaceRecord, error) {
	var spec WorkspaceSpec
	if err := json.Unmarshal([]byte(cm.Data["spec"]), &spec); err != nil {
		return nil, fmt.Errorf("workspace record %s is corrupt: %w", cm.Metadata.Name, err)
	}
	if spec.Volumes == nil {
		spec.Volumes = []VolumeMount{}
	}
	return &workspaceRecord{Spec: spec, Meta: cm.Metadata}, nil
}

func baseLabels(kind string) map[string]any {
	return map[string]any{labelManagedBy: managedBy, labelPartOf: managedBy, labelKind: kind}
}

func encodeWorkspace(namespace string, spec WorkspaceSpec, resourceVersion string) map[string]any {
	b, _ := json.Marshal(spec)
	labels := baseLabels(kindWorkspace)
	labels[labelWorkspace] = spec.Name
	md := map[string]any{"name": recordName(spec.Name), "namespace": namespace, "labels": labels}
	if resourceVersion != "" {
		md["resourceVersion"] = resourceVersion
	}
	return map[string]any{"metadata": md, "data": map[string]any{"spec": string(b)}}
}

// CertRecord is the stored description of an issued client certificate. Only
// public material is kept: the certificate itself and its metadata.
type CertRecord struct {
	ID              string     `json:"id"`
	Label           string     `json:"label"`
	KeyID           string     `json:"keyId"`
	Serial          string     `json:"serial"`
	Fingerprint     string     `json:"fingerprint"`
	KeyType         string     `json:"keyType"`
	Principal       string     `json:"principal"`
	Workspaces      []string   `json:"workspaces"`
	AgentForwarding bool       `json:"agentForwarding"`
	ValidAfter      time.Time  `json:"validAfter"`
	ValidBefore     time.Time  `json:"validBefore"`
	CreatedAt       time.Time  `json:"createdAt"`
	RevokedAt       *time.Time `json:"revokedAt,omitempty"`
	Certificate     string     `json:"certificate"`
}

// Status is "active", "expired" or "revoked".
func (c CertRecord) Status(now time.Time) string {
	switch {
	case c.RevokedAt != nil:
		return "revoked"
	case !now.Before(c.ValidBefore):
		return "expired"
	}
	return "active"
}

func (c CertRecord) assignedTo(ws string) bool {
	for _, w := range c.Workspaces {
		if w == ws {
			return true
		}
	}
	return false
}

type certRecord struct {
	CertRecord
	resourceVersion string
}

func decodeCert(cm kube.ConfigMap) (*certRecord, error) {
	var rec CertRecord
	if err := json.Unmarshal([]byte(cm.Data["record"]), &rec); err != nil {
		return nil, fmt.Errorf("certificate record %s is corrupt: %w", cm.Metadata.Name, err)
	}
	if rec.Workspaces == nil {
		rec.Workspaces = []string{}
	}
	return &certRecord{CertRecord: rec, resourceVersion: cm.Metadata.ResourceVersion}, nil
}

func encodeCert(namespace string, rec CertRecord, resourceVersion string) map[string]any {
	sort.Strings(rec.Workspaces)
	b, _ := json.Marshal(rec)
	md := map[string]any{"name": certName(rec.ID), "namespace": namespace, "labels": baseLabels(kindCert)}
	if resourceVersion != "" {
		md["resourceVersion"] = resourceVersion
	}
	return map[string]any{"metadata": md, "data": map[string]any{"record": string(b)}}
}
