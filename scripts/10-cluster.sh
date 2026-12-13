#!/usr/bin/env bash
# Create the kind cluster (idempotent).
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
need kind kubectl

step "kind cluster '${CLUSTER_NAME}'"
if cluster_exists; then
  info "already exists"
else
  config="$(mktemp)"
  trap 'rm -f "${config}"' EXIT
  sed -e "s/__CLUSTER_NAME__/${CLUSTER_NAME}/" \
      -e "s/__NODEPORT_HTTPS__/${NODEPORT_HTTPS}/" \
      -e "s/__NODEPORT_SSH__/${NODEPORT_SSH}/" \
      -e "s/__HTTPS_PORT__/${HTTPS_PORT}/" \
      -e "s/__SSH_PORT__/${SSH_PORT}/" \
      "${ROOT}/deploy/kind/cluster.yaml" > "${config}"
  args=(create cluster --name "${CLUSTER_NAME}" --config "${config}" --wait 180s)
  if [ -n "${KIND_NODE_IMAGE}" ]; then
    args+=(--image "${KIND_NODE_IMAGE}")
  fi
  kind "${args[@]}"
fi

# Native sidecar containers need Kubernetes 1.29 or newer.
minor="$(k version -o json 2>/dev/null | sed -n 's/.*"minor": *"\([0-9]*\).*/\1/p' | tail -n 1 || true)"
if [ -n "${minor}" ] && [ "${minor}" -lt 29 ]; then
  die "this cluster runs Kubernetes 1.${minor}; podforge needs 1.29 or newer (upgrade kind or set KIND_NODE_IMAGE)"
fi
k wait --for=condition=Ready nodes --all --timeout=180s >/dev/null
info "nodes are ready (Kubernetes 1.${minor:-?}, context ${KUBE_CONTEXT})"
