#!/usr/bin/env bash
# Shared settings and helpers. Sourced by every script in this directory.
#
# All kubectl and helm calls go through k() and hm(), which always name the
# kind cluster's context. Nothing here ever acts on "whatever cluster kubectl
# currently points at".

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

# config.env holds KEY=VALUE lines. It is read as data, never executed. A
# variable that is already set in the environment wins, so
# `HTTPS_PORT=9443 scripts/up.sh` works for a one-off.
_settings=" CLUSTER_NAME BASE_DOMAIN HTTPS_PORT SSH_PORT ISTIO_VERSION ISTIO_CHARTS_REPO KIND_NODE_IMAGE USE_MKCERT HELM_EXTRA_ARGS "
_config_error() { printf 'error: config.env: %s\n' "$*" >&2; exit 1; }
if [ -f "${ROOT}/config.env" ]; then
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
  done < "${ROOT}/config.env"
  unset _line _key _value
fi

: "${CLUSTER_NAME:=podforge}"
: "${BASE_DOMAIN:=podforge.localhost}"
: "${HTTPS_PORT:=8443}"
: "${SSH_PORT:=2222}"
: "${ISTIO_VERSION:=1.32.1}"
: "${ISTIO_CHARTS_REPO:=https://blob.istio.io/istio-release/charts}"
: "${KIND_NODE_IMAGE:=}"
: "${USE_MKCERT:=auto}"
: "${HELM_EXTRA_ARGS:=}"

# The settings end up in file names, a sed expression, an openssl config and
# URLs, so only plain names and numbers are accepted.
_setting_error() { printf 'error: %s\n' "$*" >&2; exit 1; }
_re_name='^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$'
_re_domain='^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$'
_re_version='^[0-9]+\.[0-9]+\.[0-9]+$'
_re_port='^[1-9][0-9]{0,4}$'
_re_repo='^(https?|oci)://[A-Za-z0-9._~:/@%+-]+$'
if ! [[ "${CLUSTER_NAME}" =~ ${_re_name} ]]; then
  _setting_error "CLUSTER_NAME must consist of lower-case letters, digits and dashes (got '${CLUSTER_NAME}')"
fi
if ! [[ "${BASE_DOMAIN}" =~ ${_re_domain} ]] || [ "${#BASE_DOMAIN}" -gt 200 ]; then
  _setting_error "BASE_DOMAIN must be a lower-case DNS name with at least two labels, such as podforge.localhost (got '${BASE_DOMAIN}')"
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
case "${USE_MKCERT}" in
  auto|no) ;;
  *) _setting_error "USE_MKCERT must be 'auto' or 'no' (got '${USE_MKCERT}')" ;;
esac
unset _port _re_name _re_domain _re_version _re_port _re_repo

# Fixed names. They are referenced by the chart's defaults; change them
# together with the chart values if you must. (Used by the scripts that
# source this file, which shellcheck cannot see from here.)
# shellcheck disable=SC2034
{
RELEASE="podforge"
SYSTEM_NAMESPACE="podforge-system"
WORKSPACES_NAMESPACE="podforge-workspaces"
ISTIO_NAMESPACE="istio-system"
INGRESS_NAMESPACE="istio-ingress"
GATEWAY_RELEASE="istio-ingressgateway"
TLS_SECRET="podforge-gateway-tls"
SSH_CA_SECRET="podforge-ssh-ca"
# ConfigMap with the public halves of the two SSH CA keys.
SSH_CA_PUBLIC="podforge-ssh-ca-public"
AUTH_SECRET="podforge-auth"
SSH_USER="dev"
# NodePorts of the gateway Service; deploy/kind/cluster.yaml maps them to
# HTTPS_PORT and SSH_PORT on localhost.
NODEPORT_HTTPS=30443
NODEPORT_SSH=32222
}

KUBE_CONTEXT="kind-${CLUSTER_NAME}"
# Local state: the gateway's CA and certificate, the downloaded Istio charts,
# the image tag, known_hosts.
STATE_DIR="${PODFORGE_STATE_DIR:-${ROOT}/.podforge}"
export ROOT CLUSTER_NAME BASE_DOMAIN HTTPS_PORT SSH_PORT ISTIO_VERSION ISTIO_CHARTS_REPO KUBE_CONTEXT STATE_DIR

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

cluster_exists() {
  kind get clusters 2>/dev/null | grep -x "${CLUSTER_NAME}" >/dev/null
}

require_cluster() {
  need kind kubectl
  cluster_exists || die "kind cluster '${CLUSTER_NAME}' does not exist; run scripts/up.sh (or make up) first"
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

admin_token() {
  k -n "${SYSTEM_NAMESPACE}" get secret "${AUTH_SECRET}" -o jsonpath='{.data.admin-token}' | base64 --decode
}
