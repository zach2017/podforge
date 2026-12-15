#!/usr/bin/env bash
# Create the local kind cluster (safe to run again: an existing cluster is
# left as it is).
#
# This is the only part of platform/ that is about a particular kind of
# cluster. Everything in platform/services installs on whatever cluster
# PODFORGE_CONTEXT names, so on AKS, EKS or any other Kubernetes you skip
# this script.
#
# kind runs a whole Kubernetes cluster inside one container. That container
# can be Docker's or Podman's; kind uses Docker when it is running and
# Podman otherwise. To choose yourself:
#
#   KIND_EXPERIMENTAL_PROVIDER=podman platform/cluster/kind/create.sh
#
# and keep that variable set for the other scripts that talk to kind
# (platform/images/build.sh --kind, delete.sh), or they will not find the
# cluster.
#
# The cluster publishes two ports of the ingress gateway on 127.0.0.1:
# HTTPS_PORT (dashboard and the pods' web pages) and SSH_PORT (SSH in TLS).
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../lib.sh"
here="${PLATFORM_DIR}/cluster/kind"

[ -n "${KIND_CLUSTER}" ] \
  || die "PODFORGE_CONTEXT is '${KUBE_CONTEXT}', which is not a kind cluster, so there is nothing to create. Install on that cluster with platform/services/install-all.sh."

step "Checking prerequisites for kind"
need kind
provider="${KIND_EXPERIMENTAL_PROVIDER:-}"
if [ -z "${provider}" ]; then
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then
    provider="docker"
  elif command -v podman >/dev/null 2>&1 && podman info >/dev/null 2>&1; then
    provider="podman"
  else
    die "kind needs a container runtime, and neither Docker nor Podman is running. Start Docker, or Podman (on macOS and Windows: podman machine start), and try again."
  fi
fi
case "${provider}" in
  docker)
    docker info >/dev/null 2>&1 || die "Docker is installed but not running (or you may not use it); start Docker and try again"
    mem_bytes="$(docker info --format '{{.MemTotal}}' 2>/dev/null || echo 0)"
    info "docker   $(docker version --format '{{.Server.Version}}' 2>/dev/null || echo '?')"
    ;;
  podman)
    podman info >/dev/null 2>&1 || die "Podman is installed but not running; on macOS and Windows start its virtual machine with: podman machine start"
    mem_bytes="$(podman info --format '{{.Host.MemTotal}}' 2>/dev/null || echo 0)"
    info "podman   $(podman version --format '{{.Client.Version}}' 2>/dev/null || echo '?')"
    if [ "$(podman info --format '{{.Host.Security.Rootless}}' 2>/dev/null || echo false)" = "true" ]; then
      note "Podman runs rootless. kind supports that only on some setups (https://kind.sigs.k8s.io/docs/user/rootless/); if creating the cluster fails, use a rootful machine: podman machine set --rootful"
    fi
    # kind looks for its clusters in Docker unless told otherwise.
    export KIND_EXPERIMENTAL_PROVIDER=podman
    ;;
  *) die "KIND_EXPERIMENTAL_PROVIDER is '${provider}'; this script knows docker and podman" ;;
esac
info "kind     $(kind version 2>/dev/null | awk '{print $2}')"

# The defaults of Docker Desktop and of a Podman machine can be too small
# for Kubernetes + Istio + dev pods.
case "${mem_bytes}" in
  ''|*[!0-9]*) mem_bytes=0 ;;
esac
if [ "${mem_bytes}" -gt 0 ] && [ "${mem_bytes}" -lt 3800000000 ]; then
  warn "${provider} has less than 4 GB of memory; Istio and a few dev pods may not fit. Raise it (Docker: Settings > Resources; Podman: podman machine set --memory 6144)."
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
  # --wait: return when the node is ready to run pods, not before.
  args=(create cluster --name "${KIND_CLUSTER}" --config "${config}" --wait 180s)
  if [ -n "${KIND_NODE_IMAGE}" ]; then
    args+=(--image "${KIND_NODE_IMAGE}")
  fi
  kind "${args[@]}"
fi
info "the cluster is ready (kubectl context ${KUBE_CONTEXT})"
if [ "${provider}" = "podman" ]; then
  note "the cluster runs in Podman: keep KIND_EXPERIMENTAL_PROVIDER=podman set for the other scripts that talk to kind"
fi
note "next: platform/images/build.sh --kind, then platform/services/install-all.sh"
