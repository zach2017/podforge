#!/usr/bin/env bash
# Delete the kind cluster. Workspaces and their volumes live inside it and
# are deleted with it.
#
#   scripts/down.sh           delete the cluster, keep .podforge/ (TLS CA you may have trusted)
#   scripts/down.sh --purge   also delete .podforge/
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
need kind

step "Deleting kind cluster '${CLUSTER_NAME}'"
if cluster_exists; then
  kind delete cluster --name "${CLUSTER_NAME}"
else
  info "no such cluster"
fi
# Tags and SSH CA public keys describe the deleted cluster.
rm -f "${STATE_DIR}/image-tag"
rm -rf "${STATE_DIR}/ssh"
if [ "${1:-}" = "--purge" ]; then
  rm -rf "${STATE_DIR}"
  info "removed ${STATE_DIR}"
fi
