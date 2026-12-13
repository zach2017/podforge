package provisioner

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"
)

// M and L keep the manifests below close to the YAML they would be in a file.
type (
	M = map[string]any
	L = []any
)

const (
	trustMountPath = "/etc/podforge/ssh-trust"
	hostMountPath  = "/etc/podforge/ssh-host"
	healthCommand  = "/usr/local/bin/podforge-healthcheck"

	modeWorldReadable = 0o444 // JSON has no octal literals; these become 292 ...
	modeGroupReadable = 0o440 // ... and 288 on the wire.

	ttyGID = 5 // gid of the "tty" group on Debian, Ubuntu, Alpine, Fedora ...
)

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func stringMap(m map[string]string) M {
	out := M{}
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (c *Config) httpHost(pod string) string { return pod + "." + c.BaseDomain }
func (c *Config) sshHost(pod string) string  { return pod + ".ssh." + c.BaseDomain }

func selectorLabels(ws string) M {
	return M{labelName: "workspace", labelWorkspace: ws}
}

func workspaceLabels(ws string) M {
	return M{
		labelName: "workspace", labelInstance: ws,
		labelManagedBy: managedBy, labelPartOf: managedBy,
		labelWorkspace: ws,
	}
}

func podLabels(ws string, index int) M {
	l := workspaceLabels(ws)
	l[labelPodIndex] = strconv.Itoa(index)
	return l
}

func ownerRefs(rec *workspaceRecord) L {
	return L{M{
		"apiVersion": "v1", "kind": "ConfigMap",
		"name": rec.Meta.Name, "uid": rec.Meta.UID,
		"controller": true, "blockOwnerDeletion": false,
	}}
}

func (c *Config) meta(rec *workspaceRecord, name string, labels M) M {
	return M{"name": name, "namespace": c.Namespace, "labels": labels, "ownerReferences": ownerRefs(rec)}
}

// hostPrincipals lists every name a client may use for a pod of the
// workspace. Certificates are issued for all possible ordinals up front so
// that scaling never requires a new host certificate.
func (c *Config) hostPrincipals(ws string) []string {
	var out []string
	for i := 0; i < c.Workspaces.MaxReplicas; i++ {
		pod := podName(ws, i)
		out = append(out, c.sshHost(pod), pod, pod+"."+headlessName(ws))
	}
	return out
}

// renderTrust builds the ConfigMap that is mounted into every pod of the
// workspace. sshd reads both files on each login attempt, so assigning or
// revoking a certificate takes effect without restarting anything.
func (c *Config) renderTrust(rec *workspaceRecord, userCA string, principals []string) M {
	sort.Strings(principals)
	var b strings.Builder
	b.WriteString("# Managed by podforge. One line per client certificate assigned to workspace " + rec.Spec.Name + ".\n")
	b.WriteString("# A certificate is accepted only if it was signed by user_ca.pub AND carries one of these principals.\n")
	for _, p := range principals {
		b.WriteString(p + "\n")
	}
	labels := workspaceLabels(rec.Spec.Name)
	labels[labelKind] = "ssh-trust"
	return M{
		"metadata": c.meta(rec, trustName(rec.Spec.Name), labels),
		"data": M{
			"user_ca.pub":           strings.TrimSpace(userCA) + "\n",
			"authorized_principals": b.String(),
		},
	}
}

func (c *Config) servicePorts() L {
	return L{
		M{"name": "tcp-ssh", "port": c.Workspaces.SSHPort, "targetPort": "ssh", "protocol": "TCP", "appProtocol": "tcp"},
		M{"name": "http-web", "port": c.Workspaces.HTTPPort, "targetPort": "http", "protocol": "TCP", "appProtocol": "http"},
	}
}

// renderHeadless is the governing Service of the StatefulSet. It gives every
// pod a stable in-cluster DNS name: <pod>.<workspace>-hl.<namespace>.svc.
func (c *Config) renderHeadless(rec *workspaceRecord) M {
	ws := rec.Spec.Name
	return M{
		"metadata": c.meta(rec, headlessName(ws), workspaceLabels(ws)),
		"spec": M{
			"clusterIP":                "None",
			"publishNotReadyAddresses": true,
			"selector":                 selectorLabels(ws),
			"ports":                    c.servicePorts(),
		},
	}
}

// renderPodService selects exactly one StatefulSet pod so the gateway can
// route to an individual replica.
func (c *Config) renderPodService(rec *workspaceRecord, index int) M {
	ws := rec.Spec.Name
	pod := podName(ws, index)
	return M{
		"metadata": c.meta(rec, pod, podLabels(ws, index)),
		"spec": M{
			"type":     "ClusterIP",
			"selector": M{labelStatefulSetPod: pod, labelWorkspace: ws},
			"ports":    c.servicePorts(),
		},
	}
}

// renderHTTPRoute publishes https://<pod>.<baseDomain> through the shared
// HTTPS gateway.
func (c *Config) renderHTTPRoute(rec *workspaceRecord, index int) M {
	ws := rec.Spec.Name
	pod := podName(ws, index)
	return M{
		"metadata": c.meta(rec, pod+"-http", podLabels(ws, index)),
		"spec": M{
			"hosts":    L{c.httpHost(pod)},
			"gateways": L{c.Gateway.HTTPGateway},
			"http": L{M{
				"name":  "web",
				"route": L{M{"destination": M{"host": pod, "port": M{"number": c.Workspaces.HTTPPort}}}},
			}},
		},
	}
}

// renderSSHRoute forwards the TLS-terminated TCP stream for
// <pod>.ssh.<baseDomain> to the pod's sshd.
func (c *Config) renderSSHRoute(rec *workspaceRecord, index int) M {
	ws := rec.Spec.Name
	pod := podName(ws, index)
	return M{
		"metadata": c.meta(rec, pod+"-ssh", podLabels(ws, index)),
		"spec": M{
			"hosts":    L{c.sshHost(pod)},
			"gateways": L{c.Namespace + "/" + sshGatewayName(ws)},
			"tcp": L{M{
				"match": L{M{"port": c.Gateway.SSHPort}},
				"route": L{M{"destination": M{"host": pod, "port": M{"number": c.Workspaces.SSHPort}}}},
			}},
		},
	}
}

// renderSSHGateway declares one TLS server per pod on the gateway's SSH port.
// Istio builds one filter chain per server and picks it by SNI, which is what
// lets a single port serve every pod (a TCP route cannot match on host name,
// so one shared wildcard server would send everything to the first route).
func (c *Config) renderSSHGateway(rec *workspaceRecord, replicas int) M {
	ws := rec.Spec.Name
	servers := L{}
	for i := 0; i < replicas; i++ {
		pod := podName(ws, i)
		servers = append(servers, M{
			"port":  M{"number": c.Gateway.SSHPort, "name": "tls-" + pod, "protocol": "TLS"},
			"hosts": L{c.Namespace + "/" + c.sshHost(pod)},
			"tls": M{
				"mode":               "SIMPLE",
				"credentialName":     c.Gateway.TLSCredentialName,
				"minProtocolVersion": c.Gateway.MinTLSVersion,
			},
		})
	}
	return M{
		"metadata": c.meta(rec, sshGatewayName(ws), workspaceLabels(ws)),
		"spec":     M{"selector": stringMap(c.Gateway.Selector), "servers": servers},
	}
}

func (c *Config) resources(spec WorkspaceSpec) M {
	milli, _ := parseCPU(spec.CPU)
	mem, _ := parseBytes(spec.Memory)
	// Dev pods idle most of the time: request a quarter of the CPU limit and
	// half of the memory limit so a laptop cluster can hold several of them.
	reqCPU := milli / 4
	if reqCPU < 50 {
		reqCPU = 50
	}
	if reqCPU > milli {
		reqCPU = milli
	}
	return M{
		"requests": M{"cpu": strconv.FormatInt(reqCPU, 10) + "m", "memory": formatMi(mem / 2)},
		"limits":   M{"cpu": strconv.FormatInt(milli, 10) + "m", "memory": formatMi(mem)},
	}
}

// renderStatefulSet is the workspace itself: N identical dev pods, each with
// its own persistent home directory, sharing the workspace's SSH trust
// material and any attached volumes.
func (c *Config) renderStatefulSet(rec *workspaceRecord, hostCertHash string) M {
	spec := rec.Spec
	ws := spec.Name
	w := c.Workspaces

	probe := func(period, failures int) M {
		return M{
			"exec":          M{"command": L{healthCommand}},
			"periodSeconds": period, "timeoutSeconds": 3, "failureThreshold": failures,
		}
	}
	mounts := L{
		M{"name": "home", "mountPath": c.homeDir()},
		M{"name": "ssh-trust", "mountPath": trustMountPath, "readOnly": true},
		M{"name": "ssh-host", "mountPath": hostMountPath, "readOnly": true},
		M{"name": "run", "mountPath": "/run"},
		M{"name": "tmp", "mountPath": "/tmp"},
	}
	volumes := L{
		M{"name": "ssh-trust", "configMap": M{"name": trustName(ws), "defaultMode": modeWorldReadable}},
		M{"name": "ssh-host", "secret": M{"secretName": hostKeyName(ws), "defaultMode": modeGroupReadable}},
		M{"name": "run", "emptyDir": M{"medium": "Memory", "sizeLimit": "32Mi"}},
		M{"name": "tmp", "emptyDir": M{"sizeLimit": "1Gi"}},
	}
	for _, v := range spec.Volumes {
		name := claimName(v.Name)
		mounts = append(mounts, M{"name": name, "mountPath": v.MountPath, "readOnly": v.ReadOnly})
		volumes = append(volumes, M{"name": name, "persistentVolumeClaim": M{"claimName": name, "readOnly": v.ReadOnly}})
	}

	annotations := M{annHostCert: hostCertHash}
	if spec.RestartedAt != "" {
		annotations[annRestartedAt] = spec.RestartedAt
	}

	podSpec := M{
		// Dev pods never need the Kubernetes API.
		"automountServiceAccountToken":  false,
		"enableServiceLinks":            false,
		"terminationGracePeriodSeconds": 20,
		"securityContext": M{
			"runAsNonRoot": true, "runAsUser": w.UID, "runAsGroup": w.GID,
			"fsGroup": w.GID, "fsGroupChangePolicy": "OnRootMismatch",
			// An unprivileged sshd hands each login a pseudo-terminal by
			// chgrp-ing it to "tty", which only works for a member of that
			// group. Container runtimes normally mount devpts with gid=5 so
			// nothing has to change, but this keeps interactive logins
			// working where they do not.
			"supplementalGroups": L{ttyGID},
			"seccompProfile":     M{"type": "RuntimeDefault"},
		},
		"containers": L{M{
			"name":            "devbox",
			"image":           spec.Image,
			"imagePullPolicy": w.ImagePullPolicy,
			"ports": L{
				M{"name": "ssh", "containerPort": w.SSHPort, "protocol": "TCP"},
				M{"name": "http", "containerPort": w.HTTPPort, "protocol": "TCP"},
			},
			"env": L{
				M{"name": "PODFORGE_WORKSPACE", "value": ws},
				M{"name": "PODFORGE_POD", "valueFrom": M{"fieldRef": M{"fieldPath": "metadata.name"}}},
				M{"name": "PODFORGE_USER", "value": w.User},
				M{"name": "PODFORGE_SSH_PORT", "value": strconv.Itoa(w.SSHPort)},
				M{"name": "PODFORGE_HTTP_PORT", "value": strconv.Itoa(w.HTTPPort)},
				M{"name": "PODFORGE_WELCOME", "value": strconv.FormatBool(w.WelcomeServer)},
				M{"name": "PODFORGE_BASE_DOMAIN", "value": c.BaseDomain},
			},
			"resources": c.resources(spec),
			"securityContext": M{
				"allowPrivilegeEscalation": false,
				"readOnlyRootFilesystem":   true,
				"capabilities":             M{"drop": L{"ALL"}},
			},
			"startupProbe":   probe(2, 60),
			"readinessProbe": probe(10, 3),
			"livenessProbe":  probe(20, 3),
			"volumeMounts":   mounts,
		}},
		"volumes": volumes,
	}
	if len(w.NodeSelector) > 0 {
		podSpec["nodeSelector"] = stringMap(w.NodeSelector)
	}
	if len(w.ImagePullSecrets) > 0 {
		secrets := L{}
		for _, s := range w.ImagePullSecrets {
			secrets = append(secrets, M{"name": s})
		}
		podSpec["imagePullSecrets"] = secrets
	}

	claimSpec := M{
		"accessModes": L{"ReadWriteOnce"},
		"resources":   M{"requests": M{"storage": spec.HomeSize}},
	}
	if spec.StorageClassName != "" {
		claimSpec["storageClassName"] = spec.StorageClassName
	}
	claimLabels := M{labelManagedBy: managedBy, labelWorkspace: ws, labelVolumeKind: "home"}

	return M{
		"metadata": c.meta(rec, ws, workspaceLabels(ws)),
		"spec": M{
			"replicas":             spec.RunningReplicas(),
			"serviceName":          headlessName(ws),
			"podManagementPolicy":  "Parallel",
			"revisionHistoryLimit": 3,
			"updateStrategy":       M{"type": "RollingUpdate"},
			// Stopping or deleting a workspace keeps its home volumes; the
			// dashboard deletes them only when asked to.
			"persistentVolumeClaimRetentionPolicy": M{"whenDeleted": "Retain", "whenScaled": "Retain"},
			"selector":                             M{"matchLabels": selectorLabels(ws)},
			"template": M{
				"metadata": M{"labels": workspaceLabels(ws), "annotations": annotations},
				"spec":     podSpec,
			},
			"volumeClaimTemplates": L{M{
				// apiVersion and kind are spelled out so the applied
				// configuration matches what the API server stores.
				"apiVersion": "v1", "kind": "PersistentVolumeClaim",
				"metadata": M{"name": "home", "labels": claimLabels},
				"spec":     claimSpec,
			}},
		},
	}
}

// renderVolume is a standalone PersistentVolumeClaim that can be attached to
// workspaces. It is deliberately not owned by any workspace.
func (c *Config) renderVolume(name, size, accessMode string) M {
	labels := baseLabels(kindVolume)
	labels[labelVolume] = name
	labels[labelVolumeKind] = "shared"
	spec := M{
		"accessModes": L{accessMode},
		"resources":   M{"requests": M{"storage": size}},
	}
	if c.Workspaces.StorageClassName != "" {
		spec["storageClassName"] = c.Workspaces.StorageClassName
	}
	return M{
		"metadata": M{"name": claimName(name), "namespace": c.Namespace, "labels": labels},
		"spec":     spec,
	}
}
