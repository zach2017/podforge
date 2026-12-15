#!/usr/bin/env bash
# Shared settings and helpers. Sourced by every script of the project:
# cluster/ (create a cluster), deploy/ (install on a cluster) and scripts/
# (day-to-day tools).
#
# All kubectl and helm calls go through k() and hm(), which always name one
# context: PODFORGE_CONTEXT, or the local kind cluster when that is empty.
# Nothing here ever acts on "whatever cluster kubectl currently points at".

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# config.env holds KEY=VALUE lines. It is read as data, never executed. A
# variable that is already set in the environment wins, so
# `HTTPS_PORT=9443 make up` works for a one-off. PODFORGE_CONFIG names
# another file, for a checkout that serves several clusters:
# `export PODFORGE_CONFIG=config.aks.env`.
_settings=" CLUSTER_NAME PODFORGE_CONTEXT BASE_DOMAIN EXTERNAL_HOST HTTPS_PORT SSH_PORT GATEWAY_SERVICE_TYPE GATEWAY_SOURCE_RANGES GATEWAY_NAMESPACE GATEWAY_TLS INSTALL_ISTIO ISTIO_VERSION ISTIO_CHARTS_REPO IMAGE_REGISTRY IMAGE_PLATFORMS KIND_NODE_IMAGE USE_MKCERT HELM_EXTRA_ARGS ADOPT_NAMESPACES EL9_GO_IMAGE EL9_NODE_IMAGE EL9_MICRO_IMAGE EL9_MINIMAL_IMAGE EL9_BASE_IMAGE "
_config_file="${PODFORGE_CONFIG:-${ROOT}/config.env}"
_config_error() { printf 'error: %s: %s\n' "${_config_file##*/}" "$*" >&2; exit 1; }
if [ -n "${PODFORGE_CONFIG:-}" ] && [ ! -f "${_config_file}" ]; then
  printf 'error: PODFORGE_CONFIG names %s, which does not exist\n' "${_config_file}" >&2
  exit 1
fi
if [ -f "${_config_file}" ]; then
  while IFS= read -r _line || [ -n "${_line}" ]; do
    _line="${_line%$'\r'}"                              # Windows line endings
    _line="${_line#"${_line%%[![:space:]]*}"}"          # leading blanks
    case "${_line}" in
      ''|\#*) continue ;;
      *=*) ;;
      *) _config_error "not a KEY=VALUE line: ${_line}" ;;
    esac
    _key="${_line%%=*}"
    _key="${_key// /}"
    _value="${_line#*=}"
    # A mistyped name would otherwise be ignored without a word.
    case "${_settings}" in
      *" ${_key} "*) ;;
      *) _config_error "unknown setting '${_key}' (see config.env.example)" ;;
    esac
    # Drop one pair of surrounding quotes, if any.
    case "${_value}" in
      \"*\") _value="${_value#\"}"; _value="${_value%\"}" ;;
      \'*\') _value="${_value#\'}"; _value="${_value%\'}" ;;
    esac
    if ! declare -p "${_key}" >/dev/null 2>&1; then
      export "${_key}=${_value}"
    fi
  done < "${_config_file}"
  unset _line _key _value
fi
# Scripts start each other from other directories: keep pointing at the same file.
if [ -n "${PODFORGE_CONFIG:-}" ]; then
  PODFORGE_CONFIG="$(cd "$(dirname "${_config_file}")" && pwd)/${_config_file##*/}"
  export PODFORGE_CONFIG
fi

# ---------------------------------------------------------------------------
# Which cluster
# ---------------------------------------------------------------------------
# PODFORGE_CONTEXT is the kubectl context everything is installed on. Left
# empty it is the local kind cluster that cluster/kind/create.sh makes. It
# has its own name, rather than KUBE_CONTEXT, so that a variable your shell
# or CI system already exports can never choose the cluster by accident.
: "${CLUSTER_NAME:=podforge}"
: "${PODFORGE_CONTEXT:=}"
KUBE_CONTEXT="${PODFORGE_CONTEXT:-kind-${CLUSTER_NAME}}"
# The name of the kind cluster behind the context, or empty for any other
# cluster (AKS, EKS, GKE, on-premises ...).
case "${KUBE_CONTEXT}" in
  kind-*) KIND_CLUSTER="${KUBE_CONTEXT#kind-}" ;;
  *) KIND_CLUSTER="" ;;
esac

# ---------------------------------------------------------------------------
# How users reach it
# ---------------------------------------------------------------------------
# HTTPS_PORT and SSH_PORT are always the ports users connect to. What stands
# behind them depends on how the ingress gateway is published:
#
#   kind                  kind maps them from 127.0.0.1 to the gateway's
#                         fixed node ports
#   LoadBalancer          they are the ports of the load balancer
#   NodePort elsewhere    the node ports themselves, unless something of
#                         yours forwards to them
NODEPORT_HTTPS=30443
NODEPORT_SSH=32222
: "${BASE_DOMAIN:=podforge.localhost}"
_external_host_given="${EXTERNAL_HOST:-}"
if [ -n "${KIND_CLUSTER}" ]; then
  : "${GATEWAY_SERVICE_TYPE:=NodePort}"
  : "${EXTERNAL_HOST:=127.0.0.1}"
  : "${HTTPS_PORT:=8443}"
  : "${SSH_PORT:=2222}"
else
  # Elsewhere the gateway gets a load balancer, and DNS points at it.
  : "${GATEWAY_SERVICE_TYPE:=LoadBalancer}"
  : "${EXTERNAL_HOST:=${BASE_DOMAIN}}"
  if [ "${GATEWAY_SERVICE_TYPE}" = "NodePort" ]; then
    : "${HTTPS_PORT:=${NODEPORT_HTTPS}}"
    : "${SSH_PORT:=${NODEPORT_SSH}}"
  else
    : "${HTTPS_PORT:=443}"
    : "${SSH_PORT:=2222}"
  fi
fi
: "${GATEWAY_SOURCE_RANGES:=}"
: "${GATEWAY_NAMESPACE:=istio-ingress}"
: "${GATEWAY_TLS:=generate}"
: "${INSTALL_ISTIO:=yes}"
: "${ISTIO_VERSION:=1.32.1}"
: "${ISTIO_CHARTS_REPO:=https://blob.istio.io/istio-release/charts}"
: "${IMAGE_REGISTRY:=}"
: "${IMAGE_PLATFORMS:=}"
: "${KIND_NODE_IMAGE:=}"
: "${USE_MKCERT:=auto}"
: "${HELM_EXTRA_ARGS:=}"
# Used by platform/ only: the base images of the Podman builds (Red Hat's
# Universal Base Image 9 unless you name another RHEL 9 compatible one), and
# whether its namespace releases may take over namespaces that exist already.
: "${EL9_GO_IMAGE:=registry.access.redhat.com/ubi9/go-toolset:latest}"
: "${EL9_NODE_IMAGE:=registry.access.redhat.com/ubi9/nodejs-22:latest}"
: "${EL9_MICRO_IMAGE:=registry.access.redhat.com/ubi9/ubi-micro:latest}"
: "${EL9_MINIMAL_IMAGE:=registry.access.redhat.com/ubi9/ubi-minimal:latest}"
: "${EL9_BASE_IMAGE:=registry.access.redhat.com/ubi9/ubi:latest}"
: "${ADOPT_NAMESPACES:=no}"

# The settings end up in file names, a sed expression, an openssl config,
# image references and URLs, so only plain names and numbers are accepted.
_setting_error() { printf 'error: %s\n' "$*" >&2; exit 1; }
_re_name='^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'
_re_context='^[A-Za-z0-9@._:/+=-]+$'
_re_domain='^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$'
_re_host='^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$'
_re_version='^[0-9]+\.[0-9]+\.[0-9]+$'
_re_port='^[1-9][0-9]{0,4}$'
_re_repo='^(https?|oci)://[A-Za-z0-9._~:/@%+-]+$'
_re_registry='^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[a-z0-9]([a-z0-9._-]*[a-z0-9])?)*$'
_re_platforms='^linux/[a-z0-9]+(/v[0-9]+)?(,linux/[a-z0-9]+(/v[0-9]+)?)*$'
_re_cidrs='^[0-9A-Fa-f:.]+/[0-9]{1,3}(,[0-9A-Fa-f:.]+/[0-9]{1,3})*$'
_re_image='^[a-z0-9]([A-Za-z0-9._:/@-]{0,250}[A-Za-z0-9])?$'
if ! [[ "${CLUSTER_NAME}" =~ ${_re_name} ]]; then
  _setting_error "CLUSTER_NAME must consist of lower-case letters, digits and dashes (got '${CLUSTER_NAME}')"
fi
if ! [[ "${KUBE_CONTEXT}" =~ ${_re_context} ]]; then
  _setting_error "PODFORGE_CONTEXT must be the name of a kubectl context (got '${PODFORGE_CONTEXT}')"
fi
if ! [[ "${BASE_DOMAIN}" =~ ${_re_domain} ]] || [ "${#BASE_DOMAIN}" -gt 200 ]; then
  _setting_error "BASE_DOMAIN must be a lower-case DNS name with at least two labels, such as podforge.localhost (got '${BASE_DOMAIN}')"
fi
if ! [[ "${EXTERNAL_HOST}" =~ ${_re_host} ]]; then
  _setting_error "EXTERNAL_HOST must be a host name or an IPv4 address (got '${EXTERNAL_HOST}')"
fi
if [ -z "${KIND_CLUSTER}" ] && [ -z "${_external_host_given}" ]; then
  case "${BASE_DOMAIN}" in
    localhost|*.localhost)
      _setting_error "BASE_DOMAIN is ${BASE_DOMAIN}, which only ever points at this machine, but PODFORGE_CONTEXT (${KUBE_CONTEXT}) is not a local kind cluster. Set BASE_DOMAIN to a DNS name that resolves to the cluster's ingress gateway; for a cluster on this machine, set EXTERNAL_HOST=127.0.0.1 instead."
      ;;
  esac
fi
if ! [[ "${GATEWAY_NAMESPACE}" =~ ${_re_name} ]]; then
  _setting_error "GATEWAY_NAMESPACE must be the name of a namespace (got '${GATEWAY_NAMESPACE}')"
fi
if ! [[ "${ISTIO_VERSION}" =~ ${_re_version} ]]; then
  _setting_error "ISTIO_VERSION must look like 1.32.1 (got '${ISTIO_VERSION}')"
fi
if ! [[ "${ISTIO_CHARTS_REPO}" =~ ${_re_repo} ]]; then
  _setting_error "ISTIO_CHARTS_REPO must be an https:// chart repository or an oci:// registry path (got '${ISTIO_CHARTS_REPO}')"
fi
for _port in HTTPS_PORT SSH_PORT; do
  if ! [[ "${!_port}" =~ ${_re_port} ]] || [ "${!_port}" -gt 65535 ]; then
    _setting_error "${_port} must be a port number between 1 and 65535 (got '${!_port}')"
  fi
done
if [ "${HTTPS_PORT}" = "${SSH_PORT}" ]; then
  _setting_error "HTTPS_PORT and SSH_PORT must differ"
fi
if [ -n "${GATEWAY_SOURCE_RANGES}" ] && ! [[ "${GATEWAY_SOURCE_RANGES}" =~ ${_re_cidrs} ]]; then
  _setting_error "GATEWAY_SOURCE_RANGES must be a comma-separated list of address ranges without spaces, such as 203.0.113.7/32,198.51.100.0/24 (got '${GATEWAY_SOURCE_RANGES}')"
fi
if [ -n "${IMAGE_REGISTRY}" ] && { ! [[ "${IMAGE_REGISTRY%/}" =~ ${_re_registry} ]] || [ "${#IMAGE_REGISTRY}" -gt 200 ]; }; then
  _setting_error "IMAGE_REGISTRY must be a registry path in lower case without a scheme or a tag, such as ghcr.io/you or myregistry.azurecr.io (got '${IMAGE_REGISTRY}')"
fi
if [ -n "${IMAGE_PLATFORMS}" ] && ! [[ "${IMAGE_PLATFORMS}" =~ ${_re_platforms} ]]; then
  _setting_error "IMAGE_PLATFORMS must look like linux/amd64 or linux/amd64,linux/arm64 (got '${IMAGE_PLATFORMS}')"
fi
_one_of() { # setting name, then the allowed values
  local name="$1" value allowed
  value="${!1}"; shift
  for allowed in "$@"; do
    if [ "${value}" = "${allowed}" ]; then return 0; fi
  done
  _setting_error "${name} must be one of: $* (got '${value}')"
}
_one_of GATEWAY_SERVICE_TYPE NodePort LoadBalancer
_one_of GATEWAY_TLS generate existing
_one_of INSTALL_ISTIO yes no
_one_of USE_MKCERT auto no
_one_of ADOPT_NAMESPACES no yes
for _name in EL9_GO_IMAGE EL9_NODE_IMAGE EL9_MICRO_IMAGE EL9_MINIMAL_IMAGE EL9_BASE_IMAGE; do
  if ! [[ "${!_name}" =~ ${_re_image} ]]; then
    _setting_error "${_name} must be an image reference such as registry.access.redhat.com/ubi9/ubi:latest (got '${!_name}')"
  fi
done
unset _name
if [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ]; then
  # Port 15021 of the gateway Service is Istio's health port.
  if [ "${HTTPS_PORT}" = "15021" ] || [ "${SSH_PORT}" = "15021" ]; then
    _setting_error "port 15021 is taken by the gateway's health check; choose another HTTPS_PORT / SSH_PORT"
  fi
fi
unset _port _external_host_given _re_name _re_context _re_domain _re_host _re_version _re_port _re_repo _re_registry _re_platforms _re_cidrs _re_image

# Fixed names. They are referenced by the chart's defaults; change them
# together with the chart values if you must. (Used by the scripts that
# source this file, which shellcheck cannot see from here.)
# shellcheck disable=SC2034
{
RELEASE="podforge"
SYSTEM_NAMESPACE="podforge-system"
WORKSPACES_NAMESPACE="podforge-workspaces"
ISTIO_NAMESPACE="istio-system"
# Where the ingress gateway pods run; the gateway's TLS secret lives there.
INGRESS_NAMESPACE="${GATEWAY_NAMESPACE}"
GATEWAY_RELEASE="istio-ingressgateway"
TLS_SECRET="podforge-gateway-tls"
SSH_CA_SECRET="podforge-ssh-ca"
# ConfigMap with the public halves of the two SSH CA keys.
SSH_CA_PUBLIC="podforge-ssh-ca-public"
AUTH_SECRET="podforge-auth"
SSH_USER="dev"
# NODEPORT_HTTPS and NODEPORT_SSH (above) are the node ports of the gateway
# Service when GATEWAY_SERVICE_TYPE is NodePort; they must match
# deploy/istio/gateway-nodeport-values.yaml. cluster/kind/cluster.yaml maps
# them to HTTPS_PORT and SSH_PORT on localhost.
#
# Port numbers of the gateway Service inside the cluster, which Istio's
# Gateway objects refer to. A load balancer publishes the Service's own
# ports; with node ports the Service keeps 443 and 2222.
if [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ]; then
  GATEWAY_PORT_HTTPS="${HTTPS_PORT}"
  GATEWAY_PORT_SSH="${SSH_PORT}"
else
  GATEWAY_PORT_HTTPS=443
  GATEWAY_PORT_SSH=2222
fi
# Image names. Without a registry they only exist on this machine and are
# loaded into the kind cluster.
if [ -n "${IMAGE_REGISTRY}" ]; then
  IMAGE_CONTROL="${IMAGE_REGISTRY%/}/podforge-control"
  IMAGE_SIGNER="${IMAGE_REGISTRY%/}/podforge-signer"
  IMAGE_DEVBOX="${IMAGE_REGISTRY%/}/podforge-devbox"
else
  IMAGE_CONTROL="podforge/control"
  IMAGE_SIGNER="podforge/signer"
  IMAGE_DEVBOX="podforge/devbox"
fi
}

# Local state, in .podforge/. What belongs to one cluster (the CA and
# certificate of its gateway, the tag of the images built for it, its SSH
# host CA line) is kept apart per cluster, so that one checkout can serve
# the local kind cluster and other clusters side by side:
#
#   .podforge/                     the local kind cluster (PODFORGE_CONTEXT
#                                  empty), where its state has always been
#   .podforge/clusters/<context>/  every cluster named with PODFORGE_CONTEXT
#   .podforge/charts/              downloaded Istio charts, shared
STATE_ROOT="${PODFORGE_STATE_DIR:-${ROOT}/.podforge}"
if [ -z "${PODFORGE_CONTEXT}" ] || [ "${PODFORGE_CONTEXT}" = "kind-${CLUSTER_NAME}" ]; then
  STATE_DIR="${STATE_ROOT}"
else
  _state_name="$(printf '%s' "${KUBE_CONTEXT}" | LC_ALL=C tr -c 'A-Za-z0-9._-' '_')"
  if [ "${_state_name}" != "${KUBE_CONTEXT}" ] || [ -z "${_state_name//./}" ]; then
    # Context names that differ only in the characters replaced above (the
    # ":" and "/" of an EKS cluster ARN, say) must not share a directory.
    _state_name="${_state_name//./_}-$(printf '%s' "${KUBE_CONTEXT}" | cksum | cut -d' ' -f1)"
  fi
  STATE_DIR="${STATE_ROOT}/clusters/${_state_name}"
  unset _state_name
fi
CHARTS_DIR="${STATE_ROOT}/charts"
export ROOT STATE_ROOT STATE_DIR CHARTS_DIR CLUSTER_NAME PODFORGE_CONTEXT BASE_DOMAIN EXTERNAL_HOST HTTPS_PORT SSH_PORT \
  GATEWAY_SERVICE_TYPE GATEWAY_SOURCE_RANGES GATEWAY_NAMESPACE GATEWAY_TLS INSTALL_ISTIO ISTIO_VERSION ISTIO_CHARTS_REPO \
  IMAGE_REGISTRY IMAGE_PLATFORMS KIND_NODE_IMAGE USE_MKCERT HELM_EXTRA_ARGS \
  ADOPT_NAMESPACES EL9_GO_IMAGE EL9_NODE_IMAGE EL9_MICRO_IMAGE EL9_MINIMAL_IMAGE EL9_BASE_IMAGE

if [ -t 2 ]; then
  _bold=$'\033[1m'; _dim=$'\033[2m'; _red=$'\033[31m'; _yellow=$'\033[33m'; _reset=$'\033[0m'
else
  _bold=""; _dim=""; _red=""; _yellow=""; _reset=""
fi

step() { printf '\n%s==> %s%s\n' "${_bold}" "$*" "${_reset}" >&2; }
info() { printf '    %s\n' "$*" >&2; }
note() { printf '    %s%s%s\n' "${_dim}" "$*" "${_reset}" >&2; }
warn() { printf '%swarning:%s %s\n' "${_yellow}" "${_reset}" "$*" >&2; }
die()  { printf '%serror:%s %s\n' "${_red}" "${_reset}" "$*" >&2; exit 1; }

need() {
  local missing=()
  local cmd
  for cmd in "$@"; do
    command -v "${cmd}" >/dev/null 2>&1 || missing+=("${cmd}")
  done
  if [ "${#missing[@]}" -gt 0 ]; then
    die "missing required tool(s): ${missing[*]} (see README.md, Prerequisites)"
  fi
}

k()  { kubectl --context "${KUBE_CONTEXT}" "$@"; }
hm() { helm --kube-context "${KUBE_CONTEXT}" "$@"; }

# Does the kind cluster behind KUBE_CONTEXT exist? (False for other clusters.)
kind_cluster_exists() {
  [ -n "${KIND_CLUSTER}" ] && command -v kind >/dev/null 2>&1 \
    && kind get clusters 2>/dev/null | grep -x "${KIND_CLUSTER}" >/dev/null
}

# Stop unless the cluster of KUBE_CONTEXT answers.
require_cluster() {
  need kubectl
  if k version --request-timeout=15s >/dev/null 2>&1; then
    return 0
  fi
  if [ -n "${KIND_CLUSTER}" ] && ! kind_cluster_exists; then
    die "there is no kind cluster '${KIND_CLUSTER}' yet; create it with cluster/kind/create.sh (make cluster), or set PODFORGE_CONTEXT in config.env to deploy on another cluster"
  fi
  if ! kubectl config get-contexts -o name 2>/dev/null | grep -Fx -- "${KUBE_CONTEXT}" >/dev/null; then
    die "kubectl has no context named '${KUBE_CONTEXT}' (PODFORGE_CONTEXT); 'kubectl config get-contexts' lists the ones it knows"
  fi
  die "the cluster of kubectl context '${KUBE_CONTEXT}' does not answer; check that it is running and that you are logged in to it"
}

# Where the scripts are about to act, for anything that is not the local
# kind cluster: say it before doing it.
announce_cluster() {
  if [ -z "${KIND_CLUSTER}" ]; then
    info "cluster: kubectl context ${KUBE_CONTEXT} ($(k config view --minify -o 'jsonpath={.clusters[0].cluster.server}' 2>/dev/null || echo 'server unknown'))"
  else
    info "cluster: kind '${KIND_CLUSTER}' (kubectl context ${KUBE_CONTEXT})"
  fi
}

# A load balancer is reachable from wherever the cloud publishes it, which
# normally is the whole internet. The dev pods' web pages have no login of
# their own and the dashboard only a token, so who may connect has to be a
# decision, not a default.
require_source_ranges() {
  if [ "${GATEWAY_SERVICE_TYPE}" != "LoadBalancer" ] || [ "${INSTALL_ISTIO}" != "yes" ] || [ -n "${GATEWAY_SOURCE_RANGES}" ]; then
    return 0
  fi
  die "GATEWAY_SOURCE_RANGES is not set. The ingress gateway is about to get a load balancer, which a cloud normally opens to the whole internet, and the dev pods' web pages have no login of their own. Say who may connect: in config.env, set GATEWAY_SOURCE_RANGES to your networks (a single address is written like 203.0.113.7/32), or to 0.0.0.0/0 to allow everyone."
}

# Address of the ingress gateway's load balancer (IP or host name), or
# nothing while the cloud is still creating it.
gateway_address() {
  k -n "${INGRESS_NAMESPACE}" get service "${GATEWAY_RELEASE}" \
    -o 'jsonpath={.status.loadBalancer.ingress[0].ip}{.status.loadBalancer.ingress[0].hostname}' 2>/dev/null || true
}

# URL of the dashboard, without the port when it is the HTTPS default.
dashboard_url() {
  if [ "${HTTPS_PORT}" = "443" ]; then
    printf 'https://%s' "${BASE_DOMAIN}"
  else
    printf 'https://%s:%s' "${BASE_DOMAIN}" "${HTTPS_PORT}"
  fi
}

# sha256 of stdin, on Linux (sha256sum) and macOS (shasum).
sha256() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum | cut -d' ' -f1
  else
    shasum -a 256 | cut -d' ' -f1
  fi
}

# Apply a namespace with Pod Security labels. The control pod and the dev
# pods both satisfy the "restricted" standard; enforcing it means nothing
# else can be started in these namespaces either.
ensure_namespace() {
  local name="$1" level="${2:-}"
  k create namespace "${name}" --dry-run=client -o yaml | k apply -f - >/dev/null
  if [ -n "${level}" ]; then
    k label namespace "${name}" --overwrite \
      "pod-security.kubernetes.io/enforce=${level}" \
      "pod-security.kubernetes.io/audit=${level}" \
      "pod-security.kubernetes.io/warn=${level}" >/dev/null
  fi
}

# The certificate of the certificate authority (CA) that signed the
# gateway's certificate, for checking that the gateway is the right one.
# Where it comes from depends on how the cluster was installed:
#
#   deploy/             made the CA on this machine: .podforge/tls/ca.crt
#   platform/services/  made the CA inside the cluster, which publishes its
#                       certificate (never its key) in a ConfigMap. A copy is
#                       kept in .podforge/ssh/ with the other things read
#                       from the cluster, which are removed when the cluster
#                       is deleted.
#
# fetch_gateway_ca brings that copy up to date: refreshed if the cluster has
# such a ConfigMap, removed if the cluster says it has none (a copy left
# from another cluster would be the wrong CA). It says nothing and never
# fails; a cluster that does not answer changes nothing. gateway_ca_file
# prints the file to use, preferring the copy, and fails if there is neither.
GATEWAY_CA_COPY="${STATE_DIR}/ssh/gateway-ca.crt"
fetch_gateway_ca() {
  local pem errors
  command -v kubectl >/dev/null 2>&1 || return 0
  errors="$(mktemp)"
  if pem="$(k -n "${INGRESS_NAMESPACE}" get configmap podforge-gateway-ca \
       --request-timeout=15s -o 'jsonpath={.data.ca\.crt}' 2>"${errors}")"; then
    case "${pem}" in
      *"-----BEGIN CERTIFICATE-----"*)
        mkdir -p "${STATE_DIR}/ssh"
        printf '%s\n' "${pem}" > "${GATEWAY_CA_COPY}"
        ;;
    esac
  elif grep -F 'NotFound' "${errors}" >/dev/null; then
    rm -f "${GATEWAY_CA_COPY}"
  fi
  rm -f "${errors}"
  return 0
}
gateway_ca_file() {
  if [ -s "${GATEWAY_CA_COPY}" ]; then
    printf '%s' "${GATEWAY_CA_COPY}"
  elif [ -s "${STATE_DIR}/tls/ca.crt" ]; then
    printf '%s' "${STATE_DIR}/tls/ca.crt"
  else
    return 1
  fi
}

admin_token() {
  k -n "${SYSTEM_NAMESPACE}" get secret "${AUTH_SECRET}" -o jsonpath='{.data.admin-token}' | base64 --decode
}
