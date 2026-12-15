#!/usr/bin/env bash
# Shared by the scripts in platform/. Source it, do not run it.
#
# It builds on scripts/lib.sh, which reads config.env (the same settings file
# the older scripts in cluster/ and deploy/ use), prints messages and wraps
# helm so that it always names the cluster's context. This file adds what the
# Helm-only installation needs.
#
# Nothing in here, and nothing in platform/services/, calls kubectl: the
# cluster is only ever changed, and only ever asked, through helm.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/lib.sh"

# (Used by the scripts that source this file, which shellcheck cannot see
# from here.)
# shellcheck disable=SC2034
{
PLATFORM_DIR="${ROOT}/platform"
SERVICES_DIR="${PLATFORM_DIR}/services"
NAMESPACE_CHART="${PLATFORM_DIR}/charts/namespace"
# Helm keeps the record of a release in a namespace. The small releases that
# create the namespaces need one that is always there.
NAMESPACE_RELEASES_IN="default"

# Release names. The three Istio releases have the names the older scripts
# use, so a cluster they installed Istio on is upgraded in place, and the
# gateway pods keep the label istio=ingressgateway, which the chart derives
# from the release name.
RELEASE_ISTIO_BASE="istio-base"
RELEASE_ISTIOD="istiod"
RELEASE_GATEWAY="${GATEWAY_RELEASE}"
RELEASE_GATEWAY_TLS="podforge-gateway-tls"
RELEASE_WORKSPACES="podforge-workspaces"
RELEASE_CONTROL="${RELEASE}"
# What the gateway certificate job creates next to the gateway pods, besides
# the certificate itself.
TLS_CA_SECRET="podforge-gateway-ca"
TLS_CA_CONFIGMAP="podforge-gateway-ca"

# Images built by platform/images/build.sh. Podman calls an image that is not
# bound for a registry "localhost/<name>".
if [ -n "${IMAGE_REGISTRY}" ]; then
  EL9_IMAGE_PREFIX="${IMAGE_REGISTRY%/}/"
else
  EL9_IMAGE_PREFIX="localhost/"
fi
EL9_IMAGE_CONTROL="${EL9_IMAGE_PREFIX}podforge-control"
EL9_IMAGE_SIGNER="${EL9_IMAGE_PREFIX}podforge-signer"
EL9_IMAGE_DEVBOX="${EL9_IMAGE_PREFIX}podforge-devbox"
# build.sh records the tag it built here, for the services that use it.
EL9_TAG_FILE="${STATE_DIR}/el9-image-tag"
}

# The tag of the images to deploy: IMAGE_TAG if you set it (images built
# elsewhere, by CI say), otherwise what platform/images/build.sh built last
# for this cluster.
el9_image_tag() {
  if [ -n "${IMAGE_TAG:-}" ]; then
    printf '%s' "${IMAGE_TAG}"
    return 0
  fi
  [ -s "${EL9_TAG_FILE}" ] \
    || die "no images have been built for this cluster yet: run platform/images/build.sh first, or name a tag that is in the registry with IMAGE_TAG=<tag>"
  cat "${EL9_TAG_FILE}"
}

# Stop unless helm is there and can talk to the cluster.
helm_ready() {
  need helm
  hm list --namespace "${NAMESPACE_RELEASES_IN}" >/dev/null \
    || die "helm cannot reach the cluster of kubectl context '${KUBE_CONTEXT}' (its message is above). Is the context name right (PODFORGE_CONTEXT in config.env), is the cluster running, and are you logged in?"
}

# Every service script starts by saying which of the steps it is.
service_step() { # number, title
  step "Service $1 of 6: $2"
}

# The Pod Security level each namespace enforces.
#   restricted  the API server refuses every pod that is not unprivileged.
#               The control pod, the bootstrap jobs and the dev pods all
#               qualify, so nothing weaker can be started next to them.
#   (none)      Istio's own namespaces get no level from us: what Istio's
#               charts need there is Istio's business and changes with its
#               versions.
namespace_level() { # namespace
  case "$1" in
    "${SYSTEM_NAMESPACE}"|"${WORKSPACES_NAMESPACE}") printf 'restricted' ;;
    *) printf '' ;;
  esac
}

# Make sure a namespace exists, with its labels, through a Helm release of
# its own (ns-<namespace>). A chart cannot create the namespace it is
# installed into, and `helm install --create-namespace` cannot label one, so
# each namespace is a tiny release.
#
# The namespace is marked "keep": uninstalling the release leaves it, with
# the Secrets and volumes it holds, in place (remove-all.sh --purge is the
# way to delete it).
helm_namespace() { # namespace
  local name="$1" level
  level="$(namespace_level "$1")"
  local adopt=()
  if [ "${ADOPT_NAMESPACES}" = "yes" ]; then
    adopt=(--take-ownership)
  fi
  hm upgrade --install "ns-${name}" "${NAMESPACE_CHART}" \
    --namespace "${NAMESPACE_RELEASES_IN}" \
    --set-string "name=${name}" \
    --set-string "podSecurity=${level}" \
    --set "keep=true" \
    ${adopt[@]+"${adopt[@]}"} \
    --wait --timeout 2m >/dev/null \
    || die "helm could not create the namespace '${name}' (its message is above). If it says the namespace exists already: Helm does not take over a namespace that something else made (kubectl, the scripts in deploy/, another tool) unless told to. ADOPT_NAMESPACES=yes in config.env tells it to (Helm 3.17 or newer)."
  info "namespace ${name}${level:+ (Pod Security: ${level})}"
}

# Is a release installed?
release_exists() { # release, namespace
  hm status "$1" --namespace "$2" >/dev/null 2>&1
}

# The dependency flow, enforced: stop unless the release a service builds on
# is installed.
require_release() { # release, namespace, the script that installs it
  release_exists "$1" "$2" \
    || die "this service builds on the release '$1' in namespace '$2', which is not installed. Run platform/services/$3 first (platform/services/install-all.sh runs everything in order)."
}

# Name and version of the chart a release was installed from ("" if there is
# no such release), as helm lists it: podforge-control-0.1.0
# (Only options that Helm 3 and Helm 4 both have: Helm 4 dropped --all.)
release_chart() { # release, namespace
  { hm list --namespace "$2" --filter "^$1\$" --output json 2>/dev/null || true; } \
    | tr ',' '\n' | sed -n 's/.*"chart"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1
}

# The scripts in deploy/ install podforge as one release from the all-in-one
# chart (charts/podforge). The services here split the same objects over
# several releases, and Helm does not move objects between releases, so the
# two ways of installing cannot be mixed on one cluster.
require_not_all_in_one() {
  local chart
  chart="$(release_chart "${RELEASE_CONTROL}" "${SYSTEM_NAMESPACE}")"
  case "${chart}" in
    ''|podforge-control-*) return 0 ;;
  esac
  die "this cluster has podforge installed by the scripts in deploy/ (release '${RELEASE_CONTROL}' in namespace ${SYSTEM_NAMESPACE}, chart ${chart}). The services in platform/ split that release into several, and Helm does not move objects from one release to another. Either keep using deploy/ for this cluster, or switch: platform/README.md, \"Switching a cluster from deploy/\"."
}

# --- Istio's charts -----------------------------------------------------------
# The charts are downloaded once per Istio version into .podforge/charts
# (with `helm pull`) and installed from those files. Later runs need no
# network, and your own `helm repo` list is neither used nor changed.

# Istio's second official location for the same charts (an OCI registry),
# tried when ISTIO_CHARTS_REPO cannot be reached.
ISTIO_FALLBACK_REPO="oci://ghcr.io/istio/release/charts"

_pull_istio_chart() { # source, chart name
  case "$1" in
    oci://*)
      helm pull "${1%/}/$2" --version "${ISTIO_VERSION}" --destination "${CHARTS_DIR}" >/dev/null ;;
    *)
      helm pull "$2" --repo "$1" --version "${ISTIO_VERSION}" --destination "${CHARTS_DIR}" >/dev/null ;;
  esac
}

# Make sure the chart file is there; sets ISTIO_CHART_FILE to its path.
fetch_istio_chart() { # chart name: base, istiod or gateway
  local name="$1" source attempt
  # shellcheck disable=SC2034
  ISTIO_CHART_FILE="${CHARTS_DIR}/${name}-${ISTIO_VERSION}.tgz"
  if [ -s "${ISTIO_CHART_FILE}" ]; then
    return 0
  fi
  mkdir -p "${CHARTS_DIR}"
  local tried=""
  for source in "${ISTIO_CHARTS_REPO%/}" "${ISTIO_FALLBACK_REPO}"; do
    if [ "${source}" = "${tried}" ]; then
      continue
    fi
    tried="${source}"
    for attempt in 1 2; do
      # Helm's own message stays on the terminal: it is the only place that
      # says why a download failed.
      if _pull_istio_chart "${source}" "${name}" && [ -s "${ISTIO_CHART_FILE}" ]; then
        note "downloaded the ${name} chart ${ISTIO_VERSION} from ${source}"
        return 0
      fi
      if [ "${attempt}" -eq 1 ]; then
        note "download of the ${name} chart from ${source} failed; trying once more"
        sleep 3
      fi
    done
    warn "could not download the ${name} chart from ${source}"
  done
  die "no Istio ${name} chart ${ISTIO_VERSION} could be downloaded (Helm's messages are above). Check the network connection, VPN or proxy and that Istio ${ISTIO_VERSION} exists; ISTIO_CHARTS_REPO in config.env can point at a mirror. Then run this again."
}

# --- extra values ---------------------------------------------------------------
# Every service script passes two things on to helm after its own settings,
# so that yours win:
#
#   values.local.yaml   a file of that name next to the script, if you made one
#   "$@"                whatever you put on the script's command line, e.g.
#                       platform/services/20-istiod/install.sh --set replicaCount=2
#
# Sets the array LOCAL_VALUES.
local_values() { # the service's directory
  # shellcheck disable=SC2034
  LOCAL_VALUES=()
  if [ -f "$1/values.local.yaml" ]; then
    # shellcheck disable=SC2034
    LOCAL_VALUES=(--values "$1/values.local.yaml")
    info "with your values: ${1#"${ROOT}/"}/values.local.yaml"
  fi
}

# HELM_EXTRA_ARGS from config.env as an array: sets EXTRA_ARGS. As with the
# older scripts it applies to the podforge control release only.
extra_args() {
  # shellcheck disable=SC2034
  EXTRA_ARGS=()
  if [ -n "${HELM_EXTRA_ARGS}" ]; then
    # Intentionally split on spaces: it is a list of helm arguments.
    # shellcheck disable=SC2034,SC2206
    EXTRA_ARGS=(${HELM_EXTRA_ARGS})
  fi
}
