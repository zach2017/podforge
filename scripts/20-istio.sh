#!/usr/bin/env bash
# Install Istio (control plane and one ingress gateway) from the official
# Helm charts. Safe to re-run; it upgrades in place.
#
# The three charts are downloaded once per Istio version into
# .podforge/charts and installed from those files. Later runs need no chart
# repository, and your own `helm repo` list is neither used nor changed.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require_cluster
need helm

charts_dir="${STATE_DIR}/charts"
# Istio's second official location for the same charts (an OCI registry),
# tried when ISTIO_CHARTS_REPO cannot be reached.
fallback_repo="oci://ghcr.io/istio/release/charts"

chart_file() { printf '%s/%s-%s.tgz' "${charts_dir}" "$1" "${ISTIO_VERSION}"; }

# pull_chart SOURCE NAME: one download attempt. Helm's own error message is
# left on the terminal: it is the only place that says why a download failed.
pull_chart() {
  case "$1" in
    oci://*)
      helm pull "${1%/}/$2" --version "${ISTIO_VERSION}" --destination "${charts_dir}" >/dev/null ;;
    *)
      helm pull "$2" --repo "$1" --version "${ISTIO_VERSION}" --destination "${charts_dir}" >/dev/null ;;
  esac
}

# Sources that already failed in this run are not tried again for the next
# chart.
unreachable=" "

# fetch_chart NAME: make sure the chart file is in .podforge/charts.
fetch_chart() {
  local name="$1" file source attempt
  file="$(chart_file "$1")"
  if [ -s "${file}" ]; then
    return 0
  fi
  mkdir -p "${charts_dir}"
  for source in "${ISTIO_CHARTS_REPO%/}" "${fallback_repo}"; do
    case "${unreachable}" in
      *" ${source} "*) continue ;;
    esac
    for attempt in 1 2; do
      if pull_chart "${source}" "${name}" && [ -s "${file}" ]; then
        note "downloaded ${name}-${ISTIO_VERSION} from ${source}"
        return 0
      fi
      if [ "${attempt}" -eq 1 ]; then
        note "download of the ${name} chart from ${source} failed; trying once more"
        sleep 3
      fi
    done
    warn "could not download the ${name} chart from ${source}"
    unreachable="${unreachable}${source} "
  done
  die "no Istio ${name} chart ${ISTIO_VERSION} could be downloaded (Helm's messages are above). Check the network connection, VPN or proxy and that Istio ${ISTIO_VERSION} exists; ISTIO_CHARTS_REPO in config.env can point at a mirror. Then run this again."
}

step "Istio ${ISTIO_VERSION}"
for chart in base istiod gateway; do
  fetch_chart "${chart}"
done
info "charts: ${charts_dir#"${ROOT}/"}"

info "base (CRDs)"
hm upgrade --install istio-base "$(chart_file base)" \
  --namespace "${ISTIO_NAMESPACE}" --create-namespace \
  --wait --timeout 5m >/dev/null

info "istiod (control plane)"
hm upgrade --install istiod "$(chart_file istiod)" \
  --namespace "${ISTIO_NAMESPACE}" \
  --values "${ROOT}/deploy/istio/istiod-values.yaml" \
  --wait --timeout 10m >/dev/null

# The gateway lives in its own namespace, apart from the control plane, so
# that the TLS key next to it is not readable from istio-system workloads.
info "ingress gateway (NodePorts ${NODEPORT_HTTPS} and ${NODEPORT_SSH})"
ensure_namespace "${INGRESS_NAMESPACE}"
hm upgrade --install "${GATEWAY_RELEASE}" "$(chart_file gateway)" \
  --namespace "${INGRESS_NAMESPACE}" \
  --values "${ROOT}/deploy/istio/gateway-values.yaml" \
  --wait --timeout 10m >/dev/null

k -n "${INGRESS_NAMESPACE}" rollout status "deployment/${GATEWAY_RELEASE}" --timeout=300s >/dev/null
info "Istio is ready"
