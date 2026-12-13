package provisioner

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"podforge/internal/kube"
)

// PodView is one dev pod as shown in the dashboard.
type PodView struct {
	Name      string     `json:"name"`
	Index     int        `json:"index"`
	Phase     string     `json:"phase"`
	Ready     bool       `json:"ready"`
	Restarts  int32      `json:"restarts"`
	Node      string     `json:"node"`
	IP        string     `json:"ip"`
	Image     string     `json:"image"`
	Message   string     `json:"message,omitempty"`
	StartedAt *time.Time `json:"startedAt,omitempty"`
	HTTPURL   string     `json:"httpUrl"`
	SSHHost   string     `json:"sshHost"`
}

// WorkspaceView is one workspace as shown in the dashboard.
type WorkspaceView struct {
	Name          string        `json:"name"`
	Image         string        `json:"image"`
	Phase         string        `json:"phase"`
	Message       string        `json:"message,omitempty"`
	Replicas      int           `json:"replicas"` // configured replicas (kept while stopped)
	ReadyReplicas int           `json:"readyReplicas"`
	Stopped       bool          `json:"stopped"`
	CPU           string        `json:"cpu"`
	Memory        string        `json:"memory"`
	HomeSize      string        `json:"homeSize"`
	Volumes       []VolumeMount `json:"volumes"`
	Certificates  int           `json:"certificates"` // usable certificates assigned
	CreatedAt     *time.Time    `json:"createdAt,omitempty"`
	Pods          []PodView     `json:"pods"`
}

// Container states that will not fix themselves by waiting.
var hardFailures = map[string]bool{
	"ImagePullBackOff": true, "ErrImagePull": true, "InvalidImageName": true, "CrashLoopBackOff": true,
	"CreateContainerConfigError": true, "CreateContainerError": true, "RunContainerError": true,
}

func (c *Config) externalURL(host string) string {
	if c.External.HTTPSPort == 443 {
		return "https://" + host
	}
	return "https://" + host + ":" + strconv.Itoa(c.External.HTTPSPort)
}

func (c *Config) podView(ws string, p kube.Pod) PodView {
	v := PodView{
		Name: p.Metadata.Name, Phase: p.Status.Phase, Node: p.Spec.NodeName, IP: p.Status.PodIP,
		Message: p.Status.Message, StartedAt: p.Status.StartTime,
		HTTPURL: c.externalURL(c.httpHost(p.Metadata.Name)), SSHHost: c.sshHost(p.Metadata.Name),
	}
	v.Index, _ = strconv.Atoi(strings.TrimPrefix(p.Metadata.Name, ws+"-"))
	if len(p.Spec.Containers) > 0 {
		v.Image = p.Spec.Containers[0].Image
	}
	scheduled := true
	for _, cond := range p.Status.Conditions {
		switch cond.Type {
		case "Ready":
			v.Ready = cond.Status == "True"
		case "PodScheduled":
			if cond.Status == "False" {
				scheduled = false
				v.Message = cond.Message
			}
		}
	}
	for _, cs := range p.Status.ContainerStatuses {
		v.Restarts += cs.RestartCount
		if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" && cs.State.Waiting.Reason != "ContainerCreating" && cs.State.Waiting.Reason != "PodInitializing" {
			v.Phase, v.Message = cs.State.Waiting.Reason, cs.State.Waiting.Message
		}
		if cs.State.Terminated != nil && cs.State.Terminated.Reason != "" && p.Status.Phase != "Running" {
			v.Message = fmt.Sprintf("%s (exit code %d)", cs.State.Terminated.Reason, cs.State.Terminated.ExitCode)
		}
	}
	switch {
	case p.Metadata.DeletionTimestamp != nil:
		v.Phase, v.Ready = "Terminating", false
	case !scheduled:
		v.Phase = "Unschedulable"
	case v.Phase == "Running" && !v.Ready:
		v.Phase = "NotReady"
	}
	return v
}

func (s *Service) workspaceView(rec *workspaceRecord, sts *kube.StatefulSet, pods []kube.Pod, certs int) WorkspaceView {
	spec := rec.Spec
	v := WorkspaceView{
		Name: spec.Name, Image: spec.Image, Replicas: spec.Replicas, Stopped: spec.Stopped,
		CPU: spec.CPU, Memory: spec.Memory, HomeSize: spec.HomeSize, Volumes: spec.Volumes,
		Certificates: certs, CreatedAt: rec.Meta.CreationTimestamp, Pods: []PodView{},
	}
	hardFailure := ""
	pending := ""
	for _, p := range pods {
		pv := s.cfg.podView(spec.Name, p)
		v.Pods = append(v.Pods, pv)
		if pv.Ready {
			v.ReadyReplicas++
		}
		switch {
		case hardFailures[pv.Phase] || pv.Phase == "Failed":
			hardFailure = pv.Name + ": " + pv.Phase
			if pv.Message != "" {
				hardFailure += " - " + pv.Message
			}
		case pv.Phase == "Unschedulable":
			pending = pv.Name + " cannot be scheduled: " + pv.Message
		}
	}
	sort.Slice(v.Pods, func(i, j int) bool { return v.Pods[i].Index < v.Pods[j].Index })

	want := spec.RunningReplicas()
	// While a StatefulSet replaces pods after a template change its two
	// revisions differ; they match again once every pod runs the new template
	// and is ready. A generation the controller has not observed yet means
	// the change was accepted a moment ago.
	observed := sts != nil && sts.Status.ObservedGeneration >= sts.Metadata.Generation
	updating := sts != nil && sts.Status.UpdateRevision != "" && sts.Status.CurrentRevision != sts.Status.UpdateRevision
	switch {
	case rec.Meta.DeletionTimestamp != nil:
		v.Phase = "Deleting"
	case want == 0 && len(pods) == 0:
		v.Phase = "Stopped"
	case want == 0:
		v.Phase = "Stopping"
	case hardFailure != "":
		v.Phase, v.Message = "Error", hardFailure
	case v.ReadyReplicas == want && len(pods) == want && observed && !updating && int(sts.Status.UpdatedReplicas) == want:
		v.Phase = "Running"
	case pending != "":
		v.Phase, v.Message = "Pending", pending
	case updating:
		v.Phase = "Updating"
	case len(pods) != want && v.ReadyReplicas > 0:
		v.Phase = "Scaling"
	case sts != nil && !observed && v.ReadyReplicas > 0:
		v.Phase = "Updating"
	default:
		v.Phase = "Starting"
	}
	return v
}

// lastWarning returns the newest warning event of the workspace's
// StatefulSet. That is where quota and admission failures surface, because in
// those cases no pod exists to carry a message.
func (s *Service) lastWarning(ctx context.Context, ws string) string {
	events, err := kube.List[kube.Event](ctx, s.kube, kube.Events, s.cfg.Namespace, kube.ListOptions{
		FieldSelector: "involvedObject.kind=StatefulSet,involvedObject.name=" + ws,
	})
	if err != nil {
		return ""
	}
	var newest *kube.Event
	for i := range events {
		e := &events[i]
		if e.Type == "Warning" && (newest == nil || e.When().After(newest.When())) {
			newest = e
		}
	}
	if newest == nil || s.now().Sub(newest.When()) > 10*time.Minute {
		return ""
	}
	return newest.Reason + ": " + newest.Message
}

// ListWorkspaces returns every workspace with its pods.
func (s *Service) ListWorkspaces(ctx context.Context) ([]WorkspaceView, error) {
	recs, err := s.listRecords(ctx)
	if err != nil {
		return nil, err
	}
	managed := kube.ListOptions{LabelSelector: labelManagedBy + "=" + managedBy + "," + labelWorkspace}
	stss, err := kube.List[kube.StatefulSet](ctx, s.kube, kube.StatefulSets, s.cfg.Namespace, managed)
	if err != nil {
		return nil, err
	}
	pods, err := kube.List[kube.Pod](ctx, s.kube, kube.Pods, s.cfg.Namespace, managed)
	if err != nil {
		return nil, err
	}
	certs, err := s.listCerts(ctx)
	if err != nil {
		return nil, err
	}
	stsByName := map[string]*kube.StatefulSet{}
	for i := range stss {
		stsByName[stss[i].Metadata.Name] = &stss[i]
	}
	podsByWS := map[string][]kube.Pod{}
	for _, p := range pods {
		ws := p.Metadata.Labels[labelWorkspace]
		podsByWS[ws] = append(podsByWS[ws], p)
	}
	now := s.now()
	certCount := map[string]int{}
	for _, c := range certs {
		if c.Status(now) != "active" {
			continue
		}
		for _, ws := range c.Workspaces {
			certCount[ws]++
		}
	}
	out := make([]WorkspaceView, 0, len(recs))
	for _, rec := range recs {
		name := rec.Spec.Name
		v := s.workspaceView(rec, stsByName[name], podsByWS[name], certCount[name])
		if v.Message == "" && (v.Phase == "Starting" || v.Phase == "Updating" || v.Phase == "Pending") {
			v.Message = s.lastWarning(ctx, name)
		}
		out = append(out, v)
	}
	return out, nil
}

// GetWorkspace returns one workspace.
func (s *Service) GetWorkspace(ctx context.Context, name string) (*WorkspaceView, error) {
	if err := validateWorkspaceName(name); err != nil {
		return nil, notFound("workspace %q does not exist", name)
	}
	all, err := s.ListWorkspaces(ctx)
	if err != nil {
		return nil, err
	}
	for i := range all {
		if all[i].Name == name {
			return &all[i], nil
		}
	}
	return nil, notFound("workspace %q does not exist", name)
}

// CreateWorkspaceRequest is the body of POST /workspaces. Empty fields take
// the configured defaults.
type CreateWorkspaceRequest struct {
	Name     string        `json:"name"`
	Image    string        `json:"image"`
	Replicas int           `json:"replicas"`
	CPU      string        `json:"cpu"`
	Memory   string        `json:"memory"`
	HomeSize string        `json:"homeSize"`
	Volumes  []VolumeMount `json:"volumes"`
}

const maxVolumesPerWorkspace = 8

func (s *Service) checkMounts(ctx context.Context, mounts []VolumeMount) error {
	if len(mounts) > maxVolumesPerWorkspace {
		return badRequest("a workspace can mount at most %d volumes", maxVolumesPerWorkspace)
	}
	names, paths := map[string]bool{}, map[string]bool{}
	for _, m := range mounts {
		if err := validateVolumeName(m.Name); err != nil {
			return err
		}
		if err := s.cfg.validateMountPath(m.MountPath); err != nil {
			return err
		}
		if names[m.Name] {
			return badRequest("volume %q is listed twice", m.Name)
		}
		if paths[m.MountPath] {
			return badRequest("mount path %s is used twice", m.MountPath)
		}
		names[m.Name], paths[m.MountPath] = true, true
		var pvc kube.PersistentVolumeClaim
		if err := s.kube.Get(ctx, kube.PVCs, s.cfg.Namespace, claimName(m.Name), &pvc); err != nil {
			if kube.IsNotFound(err) {
				return badRequest("volume %q does not exist; create it first", m.Name)
			}
			return err
		}
		if pvc.Metadata.Labels[labelVolumeKind] != "shared" || pvc.Metadata.DeletionTimestamp != nil {
			return badRequest("volume %q cannot be attached", m.Name)
		}
	}
	return nil
}

// CreateWorkspace validates the request, stores the record and creates every
// object of the workspace. If anything fails the record is removed again so
// that no half-built workspace is left behind.
func (s *Service) CreateWorkspace(ctx context.Context, req CreateWorkspaceRequest) (*WorkspaceView, error) {
	w := s.cfg.Workspaces
	spec := WorkspaceSpec{
		Name: req.Name, Image: req.Image, Replicas: req.Replicas,
		CPU: req.CPU, Memory: req.Memory, HomeSize: req.HomeSize,
		StorageClassName: w.StorageClassName, Volumes: req.Volumes,
	}
	def(&spec.Image, w.DefaultImage)
	def(&spec.Replicas, w.Defaults.Replicas)
	def(&spec.CPU, w.Defaults.CPU)
	def(&spec.Memory, w.Defaults.Memory)
	def(&spec.HomeSize, w.Defaults.HomeSize)
	if spec.Volumes == nil {
		spec.Volumes = []VolumeMount{}
	}

	if err := validateWorkspaceName(spec.Name); err != nil {
		return nil, err
	}
	if err := s.cfg.validateImage(spec.Image); err != nil {
		return nil, err
	}
	if spec.Replicas < 1 || spec.Replicas > w.MaxReplicas {
		return nil, badRequest("replicas must be between 1 and %d", w.MaxReplicas)
	}
	if err := s.cfg.validateResources(spec.CPU, spec.Memory); err != nil {
		return nil, err
	}
	if err := s.cfg.validateSize("homeSize", spec.HomeSize); err != nil {
		return nil, err
	}
	if err := s.checkMounts(ctx, spec.Volumes); err != nil {
		return nil, err
	}

	unlock := s.locks.lock(spec.Name)
	defer unlock()
	existing, err := s.listRecords(ctx)
	if err != nil {
		return nil, err
	}
	if len(existing) >= w.MaxWorkspaces {
		return nil, conflict("the limit of %d workspaces is reached; delete one first", w.MaxWorkspaces)
	}
	var cm kube.ConfigMap
	if err := s.kube.Create(ctx, kube.ConfigMaps, s.cfg.Namespace, encodeWorkspace(s.cfg.Namespace, spec, ""), &cm); err != nil {
		if kube.IsAlreadyExists(err) {
			return nil, conflict("workspace %q already exists", spec.Name)
		}
		return nil, err
	}
	rec, err := decodeWorkspace(cm)
	if err == nil {
		err = s.reconcile(ctx, rec)
	}
	if err != nil {
		// Use a fresh context: the request context may be the reason we failed.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if derr := s.kube.Delete(cleanup, kube.ConfigMaps, s.cfg.Namespace, recordName(spec.Name)); derr != nil {
			s.log.Error("could not roll back workspace record", "workspace", spec.Name, "error", derr.Error())
		}
		return nil, fmt.Errorf("create workspace %s: %w", spec.Name, err)
	}
	s.log.Info("workspace created", "audit", true, "workspace", spec.Name, "image", spec.Image, "replicas", spec.Replicas)
	return s.GetWorkspace(ctx, spec.Name)
}

// change applies a spec mutation and reconciles, under the workspace lock.
func (s *Service) change(ctx context.Context, name, action string, mutate func(*WorkspaceSpec) error) (*WorkspaceView, error) {
	if err := validateWorkspaceName(name); err != nil {
		return nil, notFound("workspace %q does not exist", name)
	}
	unlock := s.locks.lock(name)
	rec, err := s.updateSpec(ctx, name, mutate)
	if err == nil {
		err = s.reconcile(ctx, rec)
	}
	unlock()
	if err != nil {
		return nil, err
	}
	s.log.Info("workspace changed", "audit", true, "workspace", name, "action", action,
		"replicas", rec.Spec.Replicas, "stopped", rec.Spec.Stopped)
	return s.GetWorkspace(ctx, name)
}

// Scale sets the number of dev pods. Zero is the same as Stop.
func (s *Service) Scale(ctx context.Context, name string, replicas int) (*WorkspaceView, error) {
	if replicas < 0 || replicas > s.cfg.Workspaces.MaxReplicas {
		return nil, badRequest("replicas must be between 0 and %d", s.cfg.Workspaces.MaxReplicas)
	}
	return s.change(ctx, name, "scale", func(spec *WorkspaceSpec) error {
		if replicas == 0 {
			spec.Stopped = true
			return nil
		}
		spec.Replicas, spec.Stopped = replicas, false
		return nil
	})
}

// Stop scales the workspace to zero pods. Home and attached volumes are kept.
func (s *Service) Stop(ctx context.Context, name string) (*WorkspaceView, error) {
	return s.change(ctx, name, "stop", func(spec *WorkspaceSpec) error {
		spec.Stopped = true
		return nil
	})
}

// Start brings a stopped workspace back with its previous replica count.
func (s *Service) Start(ctx context.Context, name string) (*WorkspaceView, error) {
	return s.change(ctx, name, "start", func(spec *WorkspaceSpec) error {
		spec.Stopped = false
		return nil
	})
}

// Restart replaces every pod of the workspace, one at a time.
func (s *Service) Restart(ctx context.Context, name string) (*WorkspaceView, error) {
	return s.change(ctx, name, "restart", func(spec *WorkspaceSpec) error {
		if spec.Stopped {
			return conflict("workspace %q is stopped; start it instead", name)
		}
		spec.RestartedAt = s.now().UTC().Format(time.RFC3339)
		return nil
	})
}

// DeletePod deletes one pod; the StatefulSet recreates it with the same name
// and the same home volume.
func (s *Service) DeletePod(ctx context.Context, name, pod string) error {
	rec, err := s.getRecordChecked(ctx, name)
	if err != nil {
		return err
	}
	idx, err := strconv.Atoi(strings.TrimPrefix(pod, name+"-"))
	if err != nil || pod != podName(name, idx) || idx < 0 || idx >= rec.Spec.RunningReplicas() {
		return notFound("workspace %q has no pod %q", name, pod)
	}
	// Go through a GET so a 404 can be told apart from an idempotent delete.
	var p kube.Pod
	if err := s.kube.Get(ctx, kube.Pods, s.cfg.Namespace, pod, &p); err != nil {
		if kube.IsNotFound(err) {
			return notFound("pod %q is not running", pod)
		}
		return err
	}
	if p.Metadata.Labels[labelWorkspace] != name {
		return notFound("workspace %q has no pod %q", name, pod)
	}
	if err := s.kube.Delete(ctx, kube.Pods, s.cfg.Namespace, pod); err != nil {
		return err
	}
	s.log.Info("pod deleted", "audit", true, "workspace", name, "pod", pod)
	return nil
}

func (s *Service) getRecordChecked(ctx context.Context, name string) (*workspaceRecord, error) {
	if err := validateWorkspaceName(name); err != nil {
		return nil, notFound("workspace %q does not exist", name)
	}
	return s.getRecord(ctx, name)
}

// DeleteWorkspace removes the workspace. Its objects are garbage-collected
// through their owner references; home volumes are deleted only when purge is
// set. Shared volumes are never deleted here.
func (s *Service) DeleteWorkspace(ctx context.Context, name string, purge bool) error {
	if _, err := s.getRecordChecked(ctx, name); err != nil {
		return err
	}
	unlock := s.locks.lock(name)
	defer unlock()
	if err := s.kube.Delete(ctx, kube.ConfigMaps, s.cfg.Namespace, recordName(name)); err != nil {
		return err
	}
	if purge {
		sel := kube.ListOptions{LabelSelector: labelWorkspace + "=" + name + "," + labelVolumeKind + "=home"}
		claims, err := kube.List[kube.PersistentVolumeClaim](ctx, s.kube, kube.PVCs, s.cfg.Namespace, sel)
		if err != nil {
			return fmt.Errorf("workspace deleted, but listing its home volumes failed: %w", err)
		}
		for _, c := range claims {
			// A claim that is still mounted stays in Terminating until its
			// pod is gone (pvc-protection), so this is safe to do right away.
			if err := s.kube.Delete(ctx, kube.PVCs, s.cfg.Namespace, c.Metadata.Name); err != nil {
				return fmt.Errorf("workspace deleted, but deleting volume %s failed: %w", c.Metadata.Name, err)
			}
		}
	}
	s.log.Info("workspace deleted", "audit", true, "workspace", name, "purgeHomeVolumes", purge)
	return nil
}

// AttachVolume mounts a shared volume into every pod of the workspace. The
// pods restart to pick up the new mount.
func (s *Service) AttachVolume(ctx context.Context, name string, m VolumeMount) (*WorkspaceView, error) {
	return s.change(ctx, name, "attach-volume", func(spec *WorkspaceSpec) error {
		for _, existing := range spec.Volumes {
			if existing.Name == m.Name {
				return conflict("volume %q is already attached to %q at %s", m.Name, name, existing.MountPath)
			}
		}
		spec.Volumes = append(spec.Volumes, m)
		return s.checkMounts(ctx, spec.Volumes)
	})
}

// DetachVolume removes a shared volume from the workspace. The volume and its
// data are kept.
func (s *Service) DetachVolume(ctx context.Context, name, volume string) (*WorkspaceView, error) {
	return s.change(ctx, name, "detach-volume", func(spec *WorkspaceSpec) error {
		kept := spec.Volumes[:0:0]
		for _, existing := range spec.Volumes {
			if existing.Name != volume {
				kept = append(kept, existing)
			}
		}
		if len(kept) == len(spec.Volumes) {
			return notFound("volume %q is not attached to workspace %q", volume, name)
		}
		spec.Volumes = kept
		return nil
	})
}
