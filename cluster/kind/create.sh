#!/usr/bin/env bash
# Create the local kind cluster (idempotent).
#
# This is the only part of podforge that is specific to kind. Everything in
# deploy/ installs on whatever cluster PODFORGE_CONTEXT names, so on AKS, EKS
# or any other Kubernetes you skip this script and run deploy/install.sh.
#
# The cluster publishes two ports of the ingress gateway on 127.0.0.1:
# HTTPS_PORT (dashboard and the pods' web pages) and SSH_PORT (SSH in TLS).
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../scripts/lib.sh"
here="${ROOT}/cluster/kind"

[ -n "${KIND_CLUSTER}" ] \
  || die "PODFORGE_CONTEXT is '${KUBE_CONTEXT}', which is not a kind cluster, so there is nothing to create. Install on that cluster with deploy/install.sh (make deploy)."

step "Checking prerequisites for kind"
need docker kind kubectl
docker info >/dev/null 2>&1 || die "Docker is installed but not running (or you may not use it); start Docker and try again"
info "docker   $(docker version --format '{{.Server.Version}}' 2>/dev/null || echo '?')"
info "kind     $(kind version 2>/dev/null | awk '{print $2}')"

# Docker Desktop defaults can be too small for Kubernetes + Istio + dev pods.
mem_bytes="$(docker info --format '{{.MemTotal}}' 2>/dev/null || echo 0)"
if [ "${mem_bytes:-0}" -gt 0 ] && [ "${mem_bytes}" -lt 3800000000 ]; then
  warn "Docker has less than 4 GB of memory; Istio and a few dev pods may not fit. Raise it in Docker's settings."
fi

step "kind cluster '${KIND_CLUSTER}'"
if kind_cluster_exists; then
  info "already exists"
else
  # A port that is already taken makes `kind create cluster` fail with a
  # less helpful message, so check first.
  for port in "${HTTPS_PORT}" "${SSH_PORT}"; do
    if (exec 3<>"/dev/tcp/127.0.0.1/${port}") 2>/dev/null; then
      die "port ${port} on 127.0.0.1 is already in use; set HTTPS_PORT / SSH_PORT in config.env"
    fi
  done
  config="$(mktemp)"
  trap 'rm -f "${config}"' EXIT
  sed -e "s/__CLUSTER_NAME__/${KIND_CLUSTER}/" \
      -e "s/__NODEPORT_HTTPS__/${NODEPORT_HTTPS}/" \
      -e "s/__NODEPORT_SSH__/${NODEPORT_SSH}/" \
      -e "s/__HTTPS_PORT__/${HTTPS_PORT}/" \
      -e "s/__SSH_PORT__/${SSH_PORT}/" \
      "${here}/cluster.yaml" > "${config}"
  args=(create cluster --name "${KIND_CLUSTER}" --config "${config}" --wait 180s)
  if [ -n "${KIND_NODE_IMAGE}" ]; then
    args+=(--image "${KIND_NODE_IMAGE}")
  fi
  kind "${args[@]}"
fi

k wait --for=condition=Ready nodes --all --timeout=180s >/dev/null
info "nodes are ready (kubectl context ${KUBE_CONTEXT})"
note "next: deploy/install.sh (make deploy) installs podforge on it"
