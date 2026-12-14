#!/usr/bin/env bash
# Check the tools, the settings and the cluster before anything is installed.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/lib.sh"

step "Checking tools and the cluster"
need kubectl helm docker openssl ssh ssh-keygen
require_cluster
announce_cluster

# Settings that would only fail later, after Istio has been installed.
if [ -z "${IMAGE_REGISTRY}" ]; then
  if [ -z "${KIND_CLUSTER}" ]; then
    die "this cluster cannot use images that only exist on this machine: set IMAGE_REGISTRY in config.env to a registry it can pull from (see config.env.example)"
  fi
  need kind
fi
require_source_ranges
docker info >/dev/null 2>&1 || die "Docker is installed but not running (or you may not use it); it is needed to build the images"
info "kubectl  $(kubectl version --client -o json 2>/dev/null | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p' | head -n 1)"
info "helm     $(helm version --short 2>/dev/null)"
info "openssl  $(openssl version 2>/dev/null)"

# Native sidecar containers need Kubernetes 1.29 or newer. (Managed clusters
# report versions like "33+".)
minor="$(k version -o json 2>/dev/null | sed -n 's/.*"minor": *"\([0-9]*\).*/\1/p' | tail -n 1 || true)"
if [ -n "${minor}" ] && [ "${minor}" -lt 29 ]; then
  die "this cluster runs Kubernetes 1.${minor}; podforge needs 1.29 or newer"
fi
# Every Istio release supports a window of Kubernetes versions; for the
# default release it is known here.
if [ "${INSTALL_ISTIO}" = "yes" ] && [ -n "${minor}" ]; then
  case "${ISTIO_VERSION}" in
    1.32.*)
      if [ "${minor}" -lt 33 ] || [ "${minor}" -gt 37 ]; then
        warn "Istio ${ISTIO_VERSION} supports Kubernetes 1.33 to 1.37, and this cluster runs 1.${minor}. Set ISTIO_VERSION in config.env to a release that supports it: https://istio.io/latest/docs/releases/supported-releases/"
      fi
      ;;
  esac
fi

if [ -n "${KIND_CLUSTER}" ]; then
  k wait --for=condition=Ready nodes --all --timeout=180s >/dev/null \
    || die "the node of the kind cluster is not Ready (kubectl --context ${KUBE_CONTEXT} get nodes)"
  info "Kubernetes 1.${minor:-?}, nodes are ready"
else
  # A cluster that adds nodes on demand may have none at the moment.
  ready="$(k get nodes --no-headers 2>/dev/null | awk '$2 == "Ready" { n++ } END { print n + 0 }' || true)"
  info "Kubernetes 1.${minor:-?}, ${ready:-0} node(s) ready"
  if [ "${ready:-0}" -eq 0 ]; then
    warn "no node of the cluster is ready right now. That is expected only if the cluster adds nodes on demand."
  fi
fi

# Every dev pod keeps its home directory on a PersistentVolumeClaim.
case "${HELM_EXTRA_ARGS}" in
  *workspaces.storageClassName*) ;;
  *)
    if ! k get storageclass --no-headers 2>/dev/null | grep '(default)' >/dev/null; then
      warn "this cluster has no default StorageClass, so workspaces would stay Pending. Choose one of 'kubectl get storageclass' with HELM_EXTRA_ARGS=\"--set workspaces.storageClassName=<name>\" in config.env."
    fi
    ;;
esac

if [ -z "${KIND_CLUSTER}" ]; then
  note "podforge isolates dev pods with NetworkPolicies, which only work if the cluster's network plugin enforces them (README, \"Deploying on AKS, EKS or another cluster\"). scripts/smoke-test.sh checks it."
fi

# Unpacking a newer version over an older checkout leaves the scripts of the
# old layout behind. They are not used any more.
stale=()
for file in scripts/00-prereqs.sh scripts/10-cluster.sh scripts/20-istio.sh scripts/30-secrets.sh \
            scripts/40-images.sh scripts/50-deploy.sh scripts/up.sh scripts/down.sh deploy/kind/cluster.yaml; do
  if [ -e "${ROOT}/${file}" ]; then
    stale+=("${file}")
  fi
done
if [ "${#stale[@]}" -gt 0 ]; then
  warn "left over from an older version of podforge and no longer used: ${stale[*]}"
  note "delete them with: (cd '${ROOT}' && rm -f ${stale[*]})"
fi
