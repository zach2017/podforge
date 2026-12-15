# podforge on an existing cluster, as Helm releases managed by Terraform.
#
# This is the same installation that platform/services/install-all.sh makes:
# the same charts, the same values files, the same release names and
# namespaces, in the same order. Use one or the other for a cluster, not
# both at once.
#
#   namespaces  ->  istio-base  ->  istiod  ->  istio ingress gateway
#                                                   |
#                         gateway certificate  <----+
#                         workspaces rules
#                                   \            /
#                                    podforge control pod
#
# Terraform works the order out from depends_on; `terraform destroy` goes
# through it backwards.

locals {
  services      = "${path.module}/../services"
  load_balancer = var.gateway_service_type == "LoadBalancer"
  external_host = var.external_host != "" ? var.external_host : var.base_domain

  # Without a registry, Podman's images are called localhost/<name>.
  image_prefix = var.image_registry == "" ? "localhost/" : "${trimsuffix(var.image_registry, "/")}/"

  # Ports of the gateway Service inside the cluster, which the Gateway
  # objects refer to. A load balancer publishes the Service's own ports;
  # with node ports the Service keeps 443 and 2222.
  gateway_port_https = local.load_balancer ? var.https_port : 443
  gateway_port_ssh   = local.load_balancer ? var.ssh_port : 2222

  # The Service's port list. targetPort is where the proxy listens inside
  # the pod; nodePort is only set when the Service is of type NodePort.
  gateway_ports = [
    { name = "status-port", port = 15021, protocol = "TCP", targetPort = 15021 },
    merge(
      { name = "https", port = local.gateway_port_https, protocol = "TCP", targetPort = 8443 },
      { for k, v in { nodePort = var.nodeport_https } : k => v if !local.load_balancer },
    ),
    merge(
      { name = "tls-ssh", port = local.gateway_port_ssh, protocol = "TCP", targetPort = 2222 },
      { for k, v in { nodePort = var.nodeport_ssh } : k => v if !local.load_balancer },
    ),
  ]
  open_to_everyone = contains(var.gateway_source_ranges, "0.0.0.0/0")
  gateway_service = merge(
    { ports = local.gateway_ports },
    { for k, v in { loadBalancerSourceRanges = var.gateway_source_ranges } : k => v if local.load_balancer && !local.open_to_everyone },
  )

  # Namespace -> Pod Security level it enforces ("" for none). Istio's two
  # are only ours to create when Istio is.
  namespaces = merge(
    { for k, v in { "istio-system" = "", (var.gateway_namespace) = "" } : k => v if var.install_istio },
    { "podforge-workspaces" = "restricted", "podforge-system" = "restricted" },
  )
}

# ---- namespaces ----------------------------------------------------------------
# A chart cannot create the namespace it is installed into, and Helm's
# create-namespace option cannot label one, so each namespace is a tiny
# release of its own, recorded in the namespace "default".
resource "helm_release" "namespace" {
  for_each = { for k, v in local.namespaces : k => v if var.manage_namespaces }

  name      = "ns-${each.key}"
  namespace = "default"
  chart     = "${path.module}/../charts/namespace"

  set = [
    { name = "name", value = each.key, type = "string" },
    { name = "podSecurity", value = each.value, type = "string" },
    { name = "keep", value = tostring(var.keep_namespaces) },
  ]
}

# ---- 10: Istio base (resource types) -----------------------------------------------
resource "helm_release" "istio_base" {
  count = var.install_istio ? 1 : 0

  name       = "istio-base"
  namespace  = "istio-system"
  repository = var.istio_charts_repo
  chart      = "base"
  version    = var.istio_version
  timeout    = 300

  values = concat([file("${local.services}/10-istio-base/values.yaml")], var.extra_values.istio_base)

  depends_on = [helm_release.namespace]
}

# ---- 20: istiod (control plane) ------------------------------------------------------
resource "helm_release" "istiod" {
  count = var.install_istio ? 1 : 0

  name       = "istiod"
  namespace  = "istio-system"
  repository = var.istio_charts_repo
  chart      = "istiod"
  version    = var.istio_version
  timeout    = 600

  values = concat([file("${local.services}/20-istiod/values.yaml")], var.extra_values.istiod)

  depends_on = [helm_release.istio_base]
}

# ---- 30: Istio ingress gateway -------------------------------------------------------
# The release name gives the pods the label istio=ingressgateway, which is
# how podforge's Gateway objects find them: do not rename it.
resource "helm_release" "istio_ingress" {
  count = var.install_istio ? 1 : 0

  name       = "istio-ingressgateway"
  namespace  = var.gateway_namespace
  repository = var.istio_charts_repo
  chart      = "gateway"
  version    = var.istio_version
  timeout    = 600

  values = concat(
    [
      file("${local.services}/30-istio-ingress/values.yaml"),
      file("${local.services}/30-istio-ingress/values-${local.load_balancer ? "loadbalancer" : "nodeport"}.yaml"),
      yamlencode({ service = local.gateway_service }),
    ],
    var.extra_values.istio_ingress,
  )

  depends_on = [helm_release.namespace, helm_release.istiod]

  lifecycle {
    # A load balancer is open to whoever the cloud lets through, and the dev
    # pods' web pages have no login of their own: that has to be a decision.
    precondition {
      condition     = !local.load_balancer || length(var.gateway_source_ranges) > 0
      error_message = "gateway_source_ranges is empty. The ingress gateway is about to get a load balancer, which a cloud normally opens to the whole internet. Say who may connect: your networks in CIDR form, or [\"0.0.0.0/0\"] to allow everyone."
    }
  }
}

# ---- 40: the gateway's certificate ------------------------------------------------------
# No long-running workload: a job that Helm runs before each install and
# upgrade makes a CA and the certificate inside the cluster.
resource "helm_release" "gateway_tls" {
  count = var.gateway_tls == "generate" ? 1 : 0

  name      = "podforge-gateway-tls"
  namespace = var.gateway_namespace
  chart     = "${local.services}/40-gateway-tls/chart"
  timeout   = 360

  values = concat(
    [yamlencode({
      domain = var.base_domain
      image = {
        repository  = "${local.image_prefix}podforge-signer"
        tag         = var.image_tag
        pullSecrets = var.image_pull_secrets
      }
    })],
    var.extra_values.gateway_tls,
  )

  depends_on = [helm_release.namespace, helm_release.istio_ingress]
}

# ---- 50: the workspaces namespace's rules ---------------------------------------------------
resource "helm_release" "workspaces" {
  name      = "podforge-workspaces"
  namespace = "podforge-workspaces"
  chart     = "${local.services}/50-podforge-workspaces/chart"
  timeout   = 180

  values = concat(
    [yamlencode({
      control = {
        namespace          = "podforge-system"
        serviceAccountName = "podforge"
      }
      gateway = { namespace = var.gateway_namespace }
    })],
    var.extra_values.workspaces,
  )

  depends_on = [helm_release.namespace]
}

# ---- 60: the control pod ------------------------------------------------------------------
resource "helm_release" "control" {
  name      = "podforge"
  namespace = "podforge-system"
  chart     = "${local.services}/60-podforge-control/chart"
  timeout   = 360

  values = concat(
    [yamlencode({
      images = {
        control     = { repository = "${local.image_prefix}podforge-control", tag = var.image_tag }
        signer      = { repository = "${local.image_prefix}podforge-signer", tag = var.image_tag }
        devbox      = { repository = "${local.image_prefix}podforge-devbox", tag = var.image_tag }
        pullSecrets = var.image_pull_secrets
      }
      domain = var.base_domain
      external = {
        host      = local.external_host
        httpsPort = var.https_port
        sshPort   = var.ssh_port
      }
      gateway = {
        namespace = var.gateway_namespace
        httpsPort = local.gateway_port_https
        sshPort   = local.gateway_port_ssh
      }
    })],
    var.extra_values.control,
  )

  depends_on = [
    helm_release.namespace,
    helm_release.istio_ingress,
    helm_release.gateway_tls,
    helm_release.workspaces,
  ]
}
