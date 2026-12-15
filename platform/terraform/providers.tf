# The Helm provider talks to the cluster the same way the helm command does:
# through a kubeconfig file and one named context in it. The context has no
# default on purpose (see variables.tf).
provider "helm" {
  kubernetes = {
    config_path    = pathexpand(var.kubeconfig)
    config_context = var.kube_context
  }
}
