package provisioner

import (
	"context"
	"sort"
	"strconv"
	"strings"
	"time"

	"podforge/internal/kube"
)

// Attachment says where a shared volume is mounted.
type Attachment struct {
	Workspace string `json:"workspace"`
	MountPath string `json:"mountPath"`
	ReadOnly  bool   `json:"readOnly"`
}

// VolumeView is one PersistentVolumeClaim as shown in the dashboard.
type VolumeView struct {
	ID           string       `json:"id"`   // claim name, used in API paths
	Name         string       `json:"name"` // display name
	Kind         string       `json:"kind"` // "shared" or "home"
	Size         string       `json:"size"`
	StorageClass string       `json:"storageClass"`
	AccessMode   string       `json:"accessMode"`
	Phase        string       `json:"phase"`
	Workspace    string       `json:"workspace,omitempty"` // owner of a home volume
	AttachedTo   []Attachment `json:"attachedTo"`
	InUse        bool         `json:"inUse"`
	Deletable    bool         `json:"deletable"`
	CreatedAt    *time.Time   `json:"createdAt,omitempty"`
}

var accessModes = map[string]bool{"ReadWriteOnce": true, "ReadWriteMany": true}

// homeOrdinal extracts the pod ordinal from a claim named home-<ws>-<n>.
func homeOrdinal(claim, ws string) (int, bool) {
	n, err := strconv.Atoi(strings.TrimPrefix(claim, "home-"+ws+"-"))
	return n, err == nil && claim == "home-"+podName(ws, n)
}

func (s *Service) volumeView(pvc kube.PersistentVolumeClaim, recs map[string]*workspaceRecord) VolumeView {
	v := VolumeView{
		ID: pvc.Metadata.Name, Kind: pvc.Metadata.Labels[labelVolumeKind],
		Size: pvc.Spec.Resources.Requests["storage"], Phase: pvc.Status.Phase,
		AttachedTo: []Attachment{}, CreatedAt: pvc.Metadata.CreationTimestamp,
	}
	if got := pvc.Status.Capacity["storage"]; got != "" {
		v.Size = got
	}
	if pvc.Spec.StorageClassName != nil {
		v.StorageClass = *pvc.Spec.StorageClassName
	}
	if len(pvc.Spec.AccessModes) > 0 {
		v.AccessMode = pvc.Spec.AccessModes[0]
	}
	if pvc.Metadata.DeletionTimestamp != nil {
		v.Phase = "Terminating"
	}
	switch v.Kind {
	case "shared":
		v.Name = pvc.Metadata.Labels[labelVolume]
		for _, rec := range recs {
			for _, m := range rec.Spec.Volumes {
				if m.Name == v.Name {
					v.AttachedTo = append(v.AttachedTo, Attachment{Workspace: rec.Spec.Name, MountPath: m.MountPath, ReadOnly: m.ReadOnly})
				}
			}
		}
		sort.Slice(v.AttachedTo, func(i, j int) bool { return v.AttachedTo[i].Workspace < v.AttachedTo[j].Workspace })
		v.InUse = len(v.AttachedTo) > 0
		v.Deletable = !v.InUse
	case "home":
		v.Name = pvc.Metadata.Name
		v.Workspace = pvc.Metadata.Labels[labelWorkspace]
		rec := recs[v.Workspace]
		ord, ok := homeOrdinal(pvc.Metadata.Name, v.Workspace)
		// A home volume belongs to pod <ws>-<ordinal>. It may be deleted once
		// that pod can no longer exist: the workspace is gone or was scaled
		// below the ordinal. Stopping a workspace does not free its homes.
		v.InUse = rec != nil && ok && ord < rec.Spec.Replicas
		v.Deletable = !v.InUse
	}
	if v.Phase == "Terminating" {
		v.Deletable = false
	}
	return v
}

func (s *Service) recordMap(ctx context.Context) (map[string]*workspaceRecord, error) {
	recs, err := s.listRecords(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]*workspaceRecord{}
	for _, r := range recs {
		out[r.Spec.Name] = r
	}
	return out, nil
}

// ListVolumes returns shared volumes and workspace home volumes.
func (s *Service) ListVolumes(ctx context.Context) ([]VolumeView, error) {
	recs, err := s.recordMap(ctx)
	if err != nil {
		return nil, err
	}
	sel := kube.ListOptions{LabelSelector: labelManagedBy + "=" + managedBy + "," + labelVolumeKind}
	claims, err := kube.List[kube.PersistentVolumeClaim](ctx, s.kube, kube.PVCs, s.cfg.Namespace, sel)
	if err != nil {
		return nil, err
	}
	out := make([]VolumeView, 0, len(claims))
	for _, c := range claims {
		out = append(out, s.volumeView(c, recs))
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Kind != out[j].Kind {
			return out[i].Kind > out[j].Kind // shared before home
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// CreateVolumeRequest is the body of POST /volumes.
type CreateVolumeRequest struct {
	Name       string `json:"name"`
	Size       string `json:"size"`
	AccessMode string `json:"accessMode"`
}

// CreateVolume creates a shared PersistentVolumeClaim.
func (s *Service) CreateVolume(ctx context.Context, req CreateVolumeRequest) (*VolumeView, error) {
	def(&req.AccessMode, "ReadWriteOnce")
	if err := validateVolumeName(req.Name); err != nil {
		return nil, err
	}
	if err := s.cfg.validateSize("size", req.Size); err != nil {
		return nil, err
	}
	if !accessModes[req.AccessMode] {
		return nil, badRequest("accessMode must be ReadWriteOnce or ReadWriteMany")
	}
	var pvc kube.PersistentVolumeClaim
	if err := s.kube.Create(ctx, kube.PVCs, s.cfg.Namespace, s.cfg.renderVolume(req.Name, req.Size, req.AccessMode), &pvc); err != nil {
		if kube.IsAlreadyExists(err) {
			return nil, conflict("volume %q already exists", req.Name)
		}
		return nil, err
	}
	s.log.Info("volume created", "audit", true, "volume", req.Name, "size", req.Size, "accessMode", req.AccessMode)
	v := s.volumeView(pvc, nil)
	return &v, nil
}

// DeleteVolume deletes a volume that nothing uses any more.
func (s *Service) DeleteVolume(ctx context.Context, id string) error {
	if !dnsLabelRe.MatchString(id) || !(strings.HasPrefix(id, "vol-") || strings.HasPrefix(id, "home-")) {
		return notFound("volume %q does not exist", id)
	}
	var pvc kube.PersistentVolumeClaim
	if err := s.kube.Get(ctx, kube.PVCs, s.cfg.Namespace, id, &pvc); err != nil {
		if kube.IsNotFound(err) {
			return notFound("volume %q does not exist", id)
		}
		return err
	}
	if pvc.Metadata.Labels[labelManagedBy] != managedBy {
		return notFound("volume %q does not exist", id)
	}
	recs, err := s.recordMap(ctx)
	if err != nil {
		return err
	}
	v := s.volumeView(pvc, recs)
	if !v.Deletable {
		if v.Kind == "home" {
			return conflict("volume %s is the home directory of a pod of workspace %q; delete or scale down the workspace first", id, v.Workspace)
		}
		return conflict("volume %q is still attached; detach it from every workspace first", v.Name)
	}
	if err := s.kube.Delete(ctx, kube.PVCs, s.cfg.Namespace, id); err != nil {
		return err
	}
	s.log.Info("volume deleted", "audit", true, "volume", id, "kind", v.Kind)
	return nil
}
