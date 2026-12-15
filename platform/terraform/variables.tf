# The variables mirror the settings of config.env that the scripts in
# platform/services use; the comments there say more.

# ---- which cluster -----------------------------------------------------------

variable "kube_context" {
  description = "The kubectl context of the cluster to install on (for the local kind cluster: kind-podforge). No default: nothing is installed on whatever cluster happens to be current."
  type        = string
}

variable "kubeconfig" {
  description = "The kubeconfig file that has that context."
  type        = string
  default     = "~/.kube/config"
}

# ---- images --------------------------------------------------------------------

variable "image_tag" {
  description = "Tag of the three images, as built by platform/images/build.sh, which records it in .podforge/el9-image-tag (.podforge/clusters/<context>/el9-image-tag for a named context)."
  type        = string

  validation {
    condition     = can(regex("^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$", var.image_tag))
    error_message = "image_tag must be an image tag, for example 3f9c2a7d1b4e-el9."
  }
}

variable "image_registry" {
  description = "Where the cluster pulls the images from, for example quay.io/you. Empty: the images are called localhost/podforge-... and were loaded into a kind cluster."
  type        = string
  default     = ""
}

variable "image_pull_secrets" {
  description = "Names of image pull secrets for a private registry. They have to exist in the namespaces podforge-system, podforge-workspaces and, for the certificate job, the gateway namespace."
  type        = list(string)
  default     = []
}

# ---- how users reach it ------------------------------------------------------------

variable "base_domain" {
  description = "DNS name of the dashboard. Dev pods are published under it: <pod>.<base_domain> and <pod>.ssh.<base_domain>."
  type        = string
  default     = "podforge.localhost"
}

variable "external_host" {
  description = "Host or address users connect to. Empty: the base domain. For the local kind cluster: 127.0.0.1."
  type        = string
  default     = ""
}

variable "https_port" {
  description = "Port users connect to for HTTPS (kind maps 8443 to the gateway)."
  type        = number
  default     = 443
}

variable "ssh_port" {
  description = "Port users connect to for SSH, which travels inside TLS."
  type        = number
  default     = 2222
}

# ---- Istio and its ingress gateway -------------------------------------------------

variable "install_istio" {
  description = "Install Istio (base, istiod, ingress gateway). false: the cluster has Istio already; set gateway_namespace to the namespace of its ingress gateway."
  type        = bool
  default     = true
}

variable "istio_version" {
  description = "Version of Istio's charts."
  type        = string
  default     = "1.32.1"
}

variable "istio_charts_repo" {
  description = "Where Istio's charts come from: a chart repository (https://...) or an OCI registry path (oci://ghcr.io/istio/release/charts)."
  type        = string
  default     = "https://blob.istio.io/istio-release/charts"
}

variable "gateway_namespace" {
  description = "Namespace of the ingress gateway pods; the gateway's certificate lives there too."
  type        = string
  default     = "istio-ingress"
}

variable "gateway_service_type" {
  description = "How the gateway is published: LoadBalancer (a cloud's load balancer) or NodePort (fixed ports on every node, which kind maps to 127.0.0.1)."
  type        = string
  default     = "LoadBalancer"

  validation {
    condition     = contains(["LoadBalancer", "NodePort"], var.gateway_service_type)
    error_message = "gateway_service_type must be LoadBalancer or NodePort."
  }
}

variable "gateway_source_ranges" {
  description = "Networks that may connect to the load balancer, in CIDR form (one address: 203.0.113.7/32). Required with a load balancer; [\"0.0.0.0/0\"] allows everyone."
  type        = list(string)
  default     = []
}

variable "nodeport_https" {
  description = "Node port of the gateway's HTTPS port with gateway_service_type = NodePort."
  type        = number
  default     = 30443
}

variable "nodeport_ssh" {
  description = "Node port of the gateway's SSH port with gateway_service_type = NodePort."
  type        = number
  default     = 32222
}

variable "gateway_tls" {
  description = "generate: a job in the cluster makes a CA and the gateway's certificate. existing: you provide the Secret podforge-gateway-tls in the gateway namespace."
  type        = string
  default     = "generate"

  validation {
    condition     = contains(["generate", "existing"], var.gateway_tls)
    error_message = "gateway_tls must be generate or existing."
  }
}

# ---- namespaces ----------------------------------------------------------------

variable "manage_namespaces" {
  description = "Create the namespaces (each as a small Helm release). false: they exist already, made and labelled by someone else, and are left alone."
  type        = bool
  default     = true
}

variable "keep_namespaces" {
  description = "true: destroying leaves the namespaces in place, with the keys, certificates and volumes in them, and applying again picks them up. false: destroying deletes the namespaces and everything in them."
  type        = bool
  default     = true
}

# ---- your own chart values ---------------------------------------------------------

variable "extra_values" {
  description = "More values for single releases, as YAML text (use file(\"my-values.yaml\") for a file). They are applied after the values this configuration sets."
  type = object({
    istio_base    = optional(list(string), [])
    istiod        = optional(list(string), [])
    istio_ingress = optional(list(string), [])
    gateway_tls   = optional(list(string), [])
    workspaces    = optional(list(string), [])
    control       = optional(list(string), [])
  })
  default = {}
}
