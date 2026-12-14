#!/usr/bin/env bash
# Delete the local kind cluster. Workspaces and their volumes live inside it
# and are deleted with it.
#
#   cluster/kind/delete.sh           delete the cluster; keep its local state
#                                    (the TLS CA you may have trusted) and
#                                    the downloaded charts
#   cluster/kind/delete.sh --purge   also delete that local state
#
# It never touches any other cluster: to remove podforge from one, use
# deploy/uninstall.sh.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../scripts/lib.sh"
need kind

[ -n "${KIND_CLUSTER}" ] \
  || die "PODFORGE_CONTEXT is '${KUBE_CONTEXT}', which is not a kind cluster; this script only deletes kind clusters. deploy/uninstall.sh removes podforge from other clusters."

step "Deleting kind cluster '${KIND_CLUSTER}'"
if kind_cluster_exists; then
  kind delete cluster --name "${KIND_CLUSTER}"
else
  info "no such cluster"
fi
# The image tag and the SSH CA public key describe the deleted cluster.
rm -f "${STATE_DIR}/image-tag"
rm -rf "${STATE_DIR}/ssh"
if [ "${1:-}" = "--purge" ]; then
  if [ "${STATE_DIR}" != "${STATE_ROOT}" ]; then
    rm -rf "${STATE_DIR}"
    info "removed ${STATE_DIR}"
  elif [ -d "${STATE_ROOT}/clusters" ]; then
    # .podforge/ also holds the state of clusters named with PODFORGE_CONTEXT.
    rm -rf "${STATE_ROOT}/tls"
    info "removed the kind cluster's state from ${STATE_ROOT}; the state of other clusters (clusters/) and the charts were kept"
  else
    rm -rf "${STATE_ROOT}"
    info "removed ${STATE_ROOT}"
  fi
fi
