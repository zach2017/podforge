#!/usr/bin/env bash
# Delete the local kind cluster. Workspaces, their volumes and every key
# live inside it and are deleted with it.
#
#   platform/cluster/kind/delete.sh           delete the cluster; keep the
#                                             downloaded charts
#   platform/cluster/kind/delete.sh --purge   also delete this checkout's
#                                             local state for the cluster
#
# It never touches any other cluster: to remove podforge from one, use
# platform/services/remove-all.sh.
#
# A cluster that was created in Podman is only found with
# KIND_EXPERIMENTAL_PROVIDER=podman set (see create.sh).
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../lib.sh"
need kind

case "${1:-}" in
  ""|--purge) ;;
  *) die "unknown argument '$1' (the only one is --purge)" ;;
esac
[ -n "${KIND_CLUSTER}" ] \
  || die "PODFORGE_CONTEXT is '${KUBE_CONTEXT}', which is not a kind cluster; this script only deletes kind clusters. platform/services/remove-all.sh removes podforge from other clusters."

step "Deleting kind cluster '${KIND_CLUSTER}'"
if kind_cluster_exists; then
  kind delete cluster --name "${KIND_CLUSTER}"
else
  info "no such cluster"
  if [ -z "${KIND_EXPERIMENTAL_PROVIDER:-}" ]; then
    note "if it was created in Podman: KIND_EXPERIMENTAL_PROVIDER=podman platform/cluster/kind/delete.sh"
  fi
fi
# The image tags, the SSH CA public key and the gateway CA's certificate
# describe the deleted cluster.
rm -f "${STATE_DIR}/image-tag" "${EL9_TAG_FILE}"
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
