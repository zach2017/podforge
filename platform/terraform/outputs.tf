output "dashboard_url" {
  description = "Where the dashboard is."
  value       = var.https_port == 443 ? "https://${var.base_domain}" : "https://${var.base_domain}:${var.https_port}"
}

output "admin_token_command" {
  description = "The admin token was generated inside the cluster and is not known to Terraform (so it is not in the state file). This prints it."
  value       = "kubectl --context ${var.kube_context} -n podforge-system get secret podforge-auth -o jsonpath='{.data.admin-token}' | base64 --decode; echo"
}

output "gateway_address_command" {
  description = "How to see the address of the gateway's load balancer, which the DNS names have to point at."
  value       = var.install_istio && local.load_balancer ? "helm --kube-context ${var.kube_context} status istio-ingressgateway --namespace ${var.gateway_namespace} --show-resources" : null
}

output "dns_names" {
  description = "The names that have to resolve to the gateway."
  value       = [var.base_domain, "*.${var.base_domain}", "*.ssh.${var.base_domain}"]
}

output "releases" {
  description = "The Helm releases this configuration manages, as namespace/name."
  value = concat(
    [for r in helm_release.namespace : "${r.namespace}/${r.name}"],
    [for r in helm_release.istio_base : "${r.namespace}/${r.name}"],
    [for r in helm_release.istiod : "${r.namespace}/${r.name}"],
    [for r in helm_release.istio_ingress : "${r.namespace}/${r.name}"],
    [for r in helm_release.gateway_tls : "${r.namespace}/${r.name}"],
    ["${helm_release.workspaces.namespace}/${helm_release.workspaces.name}", "${helm_release.control.namespace}/${helm_release.control.name}"],
  )
}
