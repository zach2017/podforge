package fake

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// RunControllers drives Step until ctx is cancelled. It stands in for the
// StatefulSet controller, the scheduler, the kubelet and the volume binder so
// that the dashboard has pods to show when there is no real cluster.
func (s *Server) RunControllers(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.Step()
		}
	}
}

// Step runs one pass of the simulated controllers.
func (s *Server) Step() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.Now().UTC()

	for _, ns := range s.namespaces() {
		for _, pvc := range s.sorted("", "persistentvolumeclaims", ns) {
			bindClaim(pvc)
		}
		for _, sts := range s.sorted("apps", "statefulsets", ns) {
			s.reconcileStatefulSet(ns, sts, now)
		}
		for _, pod := range s.sorted("", "pods", ns) {
			s.startPod(pod, now)
		}
		// Second pass so status reflects pods that became ready in this step.
		for _, sts := range s.sorted("apps", "statefulsets", ns) {
			s.updateStatefulSetStatus(ns, sts)
		}
	}
}

func (s *Server) namespaces() []string {
	seen := map[string]bool{}
	for k := range s.objects {
		seen[strings.Split(k, "|")[2]] = true
	}
	out := make([]string, 0, len(seen))
	for ns := range seen {
		out = append(out, ns)
	}
	sort.Strings(out)
	return out
}

func bindClaim(pvc map[string]any) {
	st := ensureMap(pvc, "status")
	if st["phase"] == "Bound" {
		return
	}
	st["phase"] = "Bound"
	size := nestedString(pvc, "spec", "resources", "requests", "storage")
	st["capacity"] = map[string]any{"storage": size}
	st["accessModes"], _ = nested(pvc, "spec", "accessModes")
	ensureMap(pvc, "spec")["volumeName"] = "pvc-" + nestedString(pvc, "metadata", "uid")
}

func templateHash(sts map[string]any) string {
	tpl, _ := nested(sts, "spec", "template")
	b, _ := json.Marshal(tpl)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:5])
}

func desiredReplicas(sts map[string]any) int {
	v, ok := nested(sts, "spec", "replicas")
	if !ok {
		return 1
	}
	f, _ := v.(float64)
	return int(f)
}

func podReady(pod map[string]any) bool {
	conds, _ := nested(pod, "status", "conditions")
	list, _ := conds.([]any)
	for _, c := range list {
		if m, ok := c.(map[string]any); ok && m["type"] == "Ready" {
			return m["status"] == "True"
		}
	}
	return false
}

func (s *Server) ownedPods(ns string, sts map[string]any) map[int]map[string]any {
	uid := nestedString(sts, "metadata", "uid")
	prefix := nestedString(sts, "metadata", "name") + "-"
	out := map[int]map[string]any{}
	for _, pod := range s.sorted("", "pods", ns) {
		refs, _ := nested(pod, "metadata", "ownerReferences")
		list, _ := refs.([]any)
		for _, r := range list {
			if m, ok := r.(map[string]any); ok && m["uid"] == uid {
				if ord, err := strconv.Atoi(strings.TrimPrefix(nestedString(pod, "metadata", "name"), prefix)); err == nil {
					out[ord] = pod
				}
			}
		}
	}
	return out
}

func (s *Server) reconcileStatefulSet(ns string, sts map[string]any, now time.Time) {
	name := nestedString(sts, "metadata", "name")
	want := desiredReplicas(sts)
	hash := templateHash(sts)
	pods := s.ownedPods(ns, sts)

	// Scale down: highest ordinals first.
	for ord, pod := range pods {
		if ord >= want {
			s.remove(key("", "pods", ns, nestedString(pod, "metadata", "name")))
			delete(pods, ord)
		}
	}

	// Rolling update: replace one out-of-date pod at a time, highest ordinal
	// first, and only while every other pod is ready.
	allReady := true
	for _, pod := range pods {
		if !podReady(pod) {
			allReady = false
		}
	}
	if allReady {
		for ord := want - 1; ord >= 0; ord-- {
			pod, ok := pods[ord]
			if ok && nestedString(pod, "metadata", "labels", "controller-revision-hash") != name+"-"+hash {
				s.remove(key("", "pods", ns, nestedString(pod, "metadata", "name")))
				delete(pods, ord)
				break
			}
		}
	}

	// Scale up / recreate.
	for ord := 0; ord < want; ord++ {
		if _, ok := pods[ord]; ok {
			continue
		}
		podName := fmt.Sprintf("%s-%d", name, ord)
		s.ensureClaims(ns, sts, podName)
		tpl := deepCopy(nestedMap(sts, "spec", "template"))
		md := ensureMap(tpl, "metadata")
		labels := ensureMap(md, "labels")
		labels["statefulset.kubernetes.io/pod-name"] = podName
		labels["apps.kubernetes.io/pod-index"] = strconv.Itoa(ord)
		labels["controller-revision-hash"] = name + "-" + hash
		md["name"] = podName
		md["ownerReferences"] = []any{map[string]any{
			"apiVersion": "apps/v1", "kind": "StatefulSet", "name": name,
			"uid": nestedString(sts, "metadata", "uid"), "controller": true, "blockOwnerDeletion": true,
		}}
		spec := ensureMap(tpl, "spec")
		spec["hostname"] = podName
		spec["nodeName"] = "podforge-control-plane"
		pod := map[string]any{
			"metadata": md, "spec": spec,
			"status": map[string]any{
				"phase":     "Pending",
				"startTime": now.Format(time.RFC3339),
				"conditions": []any{
					map[string]any{"type": "PodScheduled", "status": "True"},
					map[string]any{"type": "Ready", "status": "False", "reason": "ContainersNotReady"},
				},
			},
		}
		s.putLocked("pods", ns, pod)
	}
}

func (s *Server) ensureClaims(ns string, sts map[string]any, podName string) {
	tpls, _ := nested(sts, "spec", "volumeClaimTemplates")
	list, _ := tpls.([]any)
	for _, t := range list {
		tm, ok := t.(map[string]any)
		if !ok {
			continue
		}
		claim := nestedString(tm, "metadata", "name") + "-" + podName
		if _, exists := s.objects[key("", "persistentvolumeclaims", ns, claim)]; exists {
			continue
		}
		labels := map[string]any{}
		for k, v := range nestedMap(tm, "metadata", "labels") {
			labels[k] = v
		}
		for k, v := range nestedMap(sts, "spec", "selector", "matchLabels") {
			labels[k] = v
		}
		pvc := map[string]any{
			"metadata": map[string]any{"name": claim, "labels": labels},
			"spec":     deepCopy(nestedMap(tm, "spec")),
		}
		s.putLocked("persistentvolumeclaims", ns, pvc)
		bindClaim(pvc)
	}
}

func (s *Server) startPod(pod map[string]any, now time.Time) {
	st := ensureMap(pod, "status")
	containers, _ := nested(pod, "spec", "containers")
	list, _ := containers.([]any)

	// An image nobody could pull is the easiest failure to demonstrate.
	for _, c := range list {
		cm, _ := c.(map[string]any)
		image, _ := cm["image"].(string)
		if strings.Contains(image, "does-not-exist") {
			st["phase"] = "Pending"
			st["containerStatuses"] = []any{map[string]any{
				"name": cm["name"], "ready": false, "restartCount": float64(0), "image": image, "imageID": "",
				"state": map[string]any{"waiting": map[string]any{
					"reason": "ImagePullBackOff", "message": "Back-off pulling image \"" + image + "\"",
				}},
			}}
			return
		}
	}
	if st["phase"] == "Running" {
		return
	}
	started, err := time.Parse(time.RFC3339, nestedString(pod, "status", "startTime"))
	if err == nil && now.Sub(started) < s.StartDelay {
		return
	}
	st["phase"] = "Running"
	uid := nestedString(pod, "metadata", "uid")
	n, _ := strconv.Atoi(strings.TrimLeft(uid[len(uid)-3:], "0"))
	st["podIP"] = fmt.Sprintf("10.244.0.%d", 10+n%240)
	st["conditions"] = []any{
		map[string]any{"type": "PodScheduled", "status": "True"},
		map[string]any{"type": "Ready", "status": "True"},
	}
	statuses := make([]any, 0, len(list))
	for _, c := range list {
		cm, _ := c.(map[string]any)
		statuses = append(statuses, map[string]any{
			"name": cm["name"], "ready": true, "restartCount": float64(0), "image": cm["image"], "imageID": "",
			"state": map[string]any{"running": map[string]any{"startedAt": now.Format(time.RFC3339)}},
		})
	}
	st["containerStatuses"] = statuses
}

func (s *Server) updateStatefulSetStatus(ns string, sts map[string]any) {
	name := nestedString(sts, "metadata", "name")
	rev := name + "-" + templateHash(sts)
	pods := s.ownedPods(ns, sts)
	ready, updated := 0, 0
	for _, pod := range pods {
		if podReady(pod) {
			ready++
		}
		if nestedString(pod, "metadata", "labels", "controller-revision-hash") == rev {
			updated++
		}
	}
	// Like the real controller: currentRevision only catches up with
	// updateRevision once every pod runs the new template and is ready.
	current := nestedString(sts, "status", "currentRevision")
	if current == "" || (len(pods) == desiredReplicas(sts) && updated == len(pods) && ready == len(pods)) {
		current = rev
	}
	gen, _ := nested(sts, "metadata", "generation")
	sts["status"] = map[string]any{
		"observedGeneration": gen,
		"replicas":           float64(len(pods)),
		"readyReplicas":      float64(ready),
		"availableReplicas":  float64(ready),
		"currentReplicas":    float64(updated),
		"updatedReplicas":    float64(updated),
		"currentRevision":    current,
		"updateRevision":     rev,
	}
}
