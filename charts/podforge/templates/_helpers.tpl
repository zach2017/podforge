{{/* Chart name, optionally overridden. */}}
{{- define "podforge.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/* Name of the control Deployment, Service and ServiceAccount. */}}
{{- define "podforge.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- include "podforge.name" . -}}
{{- end -}}
{{- end -}}

{{- define "podforge.selectorLabels" -}}
app.kubernetes.io/name: {{ include "podforge.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "podforge.labels" -}}
{{ include "podforge.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/part-of: podforge
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | quote }}
{{- end -}}

{{- define "podforge.controlImage" -}}
{{- printf "%s:%s" .Values.images.control.repository (default .Chart.AppVersion .Values.images.control.tag) -}}
{{- end -}}

{{- define "podforge.signerImage" -}}
{{- printf "%s:%s" .Values.images.signer.repository (default .Chart.AppVersion .Values.images.signer.tag) -}}
{{- end -}}

{{- define "podforge.devboxImage" -}}
{{- printf "%s:%s" .Values.images.devbox.repository (default .Chart.AppVersion .Values.images.devbox.tag) -}}
{{- end -}}

{{/* Security context shared by all three containers of the control pod. */}}
{{- define "podforge.containerSecurityContext" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop:
    - ALL
{{- end -}}

{{/*
The provisioner's configuration file. The binary rejects unknown keys, so
this template and internal/provisioner/config.go have to agree.
*/}}
{{- define "podforge.config" -}}
{{- $w := .Values.workspaces -}}
{{- $defaultImage := default (include "podforge.devboxImage" .) $w.defaultImage -}}
{{- $allowedImages := $w.allowedImages -}}
{{- if not $allowedImages -}}
{{- $allowedImages = list $defaultImage -}}
{{- end -}}
{{- $external := dict
      "host" .Values.external.host
      "httpsPort" (int .Values.external.httpsPort)
      "sshPort" (int .Values.external.sshPort) -}}
{{- $gateway := dict
      "enabled" .Values.gateway.enabled
      "httpGateway" (printf "%s/%s" .Values.gateway.namespace .Values.gateway.name)
      "selector" .Values.gateway.selector
      "sshPort" (int .Values.gateway.sshPort)
      "tlsCredentialName" .Values.gateway.tlsCredentialName
      "minTLSVersion" .Values.gateway.minTLSVersion -}}
{{- $workspaces := dict
      "defaultImage" $defaultImage
      "allowedImages" $allowedImages
      "imagePullPolicy" .Values.images.pullPolicy
      "imagePullSecrets" .Values.images.pullSecrets
      "maxWorkspaces" (int $w.maxWorkspaces)
      "maxReplicas" (int $w.maxReplicas)
      "storageClassName" $w.storageClassName
      "sshPort" (int $w.sshPort)
      "httpPort" (int $w.httpPort)
      "user" $w.user
      "uid" (int $w.uid)
      "gid" (int $w.gid)
      "welcomeServer" $w.welcomeServer
      "nodeSelector" $w.nodeSelector
      "defaults" (dict
        "replicas" (int $w.defaults.replicas)
        "cpu" ($w.defaults.cpu | toString)
        "memory" $w.defaults.memory
        "homeSize" $w.defaults.homeSize)
      "limits" (dict
        "maxCPU" ($w.limits.maxCPU | toString)
        "maxMemory" $w.limits.maxMemory
        "maxVolumeSize" $w.limits.maxVolumeSize) -}}
{{- $ssh := dict
      "defaultUserCertTTL" .Values.ssh.defaultUserCertTTL
      "maxUserCertTTL" .Values.ssh.maxUserCertTTL
      "hostCertTTL" .Values.ssh.hostCertTTL
      "hostCertRenewBefore" .Values.ssh.hostCertRenewBefore
      "certRetention" .Values.ssh.certRetention -}}
{{- $auth := dict
      "adminTokenFile" "/etc/podforge/auth/admin-token"
      "sessionKeyFile" "/etc/podforge/auth/session-key"
      "sessionTTL" .Values.auth.sessionTTL
      "cookieSecure" true -}}
{{- dict
      "listenAddr" "127.0.0.1:8081"
      "signerSocket" "/run/podforge-signer/signer.sock"
      "namespace" $w.namespace
      "baseDomain" .Values.domain
      "resyncInterval" .Values.resyncInterval
      "external" $external
      "gateway" $gateway
      "workspaces" $workspaces
      "ssh" $ssh
      "auth" $auth
    | toPrettyJson -}}
{{- end -}}
