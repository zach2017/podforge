#!/usr/bin/env bash
# Create the namespaces ahead of time, and nothing else.
#
# You do not normally need this: every service script creates the namespace
# it installs into, right before it does. Run it when something has to be in
# a namespace before the service is, such as a pull secret for a private
# registry (platform/README.md, "Private registries"):
#
#   platform/services/namespaces.sh
#   ... put the pull secret into the namespaces ...
#   platform/services/install-all.sh
#
# Each namespace is a small Helm release of its own, ns-<namespace>, the same
# one the service scripts make.
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"

[ "$#" -eq 0 ] || die "namespaces.sh takes no arguments"

step "Namespaces on the cluster of kubectl context ${KUBE_CONTEXT}"
helm_ready
require_not_all_in_one
if [ "${INSTALL_ISTIO}" = "yes" ]; then
  helm_namespace "${ISTIO_NAMESPACE}"
  helm_namespace "${INGRESS_NAMESPACE}"
else
  info "namespace ${INGRESS_NAMESPACE}: left as it is (INSTALL_ISTIO=no: it belongs to this cluster's own Istio)"
fi
helm_namespace "${WORKSPACES_NAMESPACE}"
helm_namespace "${SYSTEM_NAMESPACE}"
