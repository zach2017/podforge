#!/usr/bin/env bash
# Install Istio (control plane and one ingress gateway) from the official
# Helm charts. Safe to re-run; it upgrades in place.
#
# The three charts are downloaded once per Istio version into
# .podforge/charts and installed from those files. Later runs need no chart
# repository, and your own `helm repo` list is neither used nor changed.
#
# How the gateway is published depends on GATEWAY_SERVICE_TYPE:
#   NodePort      fixed node ports, which a kind cluster maps to localhost
#   LoadBalancer  a load balancer from the cloud (AKS, EKS, GKE ...) with
#                 the ports HTTPS_PORT and SSH_PORT, open to the networks in
#                 GATEWAY_SOURCE_RANGES
#
# INSTALL_ISTIO=no skips all of this for a cluster that already has Istio.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/lib.sh"
require_cluster
need helm

if [ "${INSTALL_ISTIO}" = "no" ]; then
  step "Istio (yours: INSTALL_ISTIO=no)"
  k get crd gateways.networking.istio.io virtualservices.networking.istio.io >/dev/null 2>&1 \
    || die "INSTALL_ISTIO=no, but this cluster has no Istio: the Gateway and VirtualService resource types are missing"
  k get namespace "${INGRESS_NAMESPACE}" >/dev/null 2>&1 \
    || die "INSTALL_ISTIO=no, but there is no namespace '${INGRESS_NAMESPACE}'; set GATEWAY_NAMESPACE to the namespace of your ingress gateway"
  info "using the Istio that is installed; ingress gateway namespace: ${INGRESS_NAMESPACE}"
  note "its Service needs port ${GATEWAY_PORT_HTTPS} (HTTPS) and port ${GATEWAY_PORT_SSH} (SSH in TLS); see README, \"A cluster that already has Istio\""
  exit 0
fi
require_source_ranges

# An Istio that somebody else installed: a second control plane next to it
# could break both.
others="$(k get deployments --all-namespaces -l app=istiod \
  -o 'jsonpath={range .items[*]}{.metadata.namespace}/{.metadata.name} {end}' 2>/dev/null || true)"
if [ -n "${others}" ] && ! hm status istiod --namespace "${ISTIO_NAMESPACE}" >/dev/null 2>&1; then
  die "this cluster already runs Istio (${others% }), and it was not installed by this script. A second Istio next to it could break both. To use the one that is there, set INSTALL_ISTIO=no in config.env (README, \"A cluster that already has Istio\")."
fi

charts_dir="${CHARTS_DIR}"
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
case "${GATEWAY_SERVICE_TYPE}" in
  NodePort)
    info "ingress gateway (node ports ${NODEPORT_HTTPS} and ${NODEPORT_SSH})"
    gateway_values=(--values "${ROOT}/deploy/istio/gateway-nodeport-values.yaml")
    ;;
  *)
    # What config.env decides about the load balancer: its two ports are the
    # ports users connect to, and only GATEWAY_SOURCE_RANGES may connect.
    generated="$(mktemp)"
    trap 'rm -f "${generated}"' EXIT
    {
      printf 'service:\n  ports:\n'
      printf '    - {name: status-port, port: 15021, protocol: TCP, targetPort: 15021}\n'
      printf '    - {name: https, port: %s, protocol: TCP, targetPort: 8443}\n' "${GATEWAY_PORT_HTTPS}"
      printf '    - {name: tls-ssh, port: %s, protocol: TCP, targetPort: 2222}\n' "${GATEWAY_PORT_SSH}"
      if [ "${GATEWAY_SOURCE_RANGES}" != "0.0.0.0/0" ]; then
        printf '  loadBalancerSourceRanges:\n'
        printf '%s\n' "${GATEWAY_SOURCE_RANGES}" | tr ',' '\n' | sed -e 's/^/    - "/' -e 's/$/"/'
      fi
    } > "${generated}"
    if [ "${GATEWAY_SOURCE_RANGES}" = "0.0.0.0/0" ]; then
      info "ingress gateway (load balancer, ports ${GATEWAY_PORT_HTTPS} and ${GATEWAY_PORT_SSH}, open to every address)"
    else
      info "ingress gateway (load balancer, ports ${GATEWAY_PORT_HTTPS} and ${GATEWAY_PORT_SSH}, open to ${GATEWAY_SOURCE_RANGES//,/, })"
    fi
    note "a cloud can take a few minutes to create a load balancer"
    gateway_values=(--values "${ROOT}/deploy/istio/gateway-loadbalancer-values.yaml" --values "${generated}")
    ;;
esac
ensure_namespace "${INGRESS_NAMESPACE}"
hm upgrade --install "${GATEWAY_RELEASE}" "$(chart_file gateway)" \
  --namespace "${INGRESS_NAMESPACE}" \
  --values "${ROOT}/deploy/istio/gateway-values.yaml" \
  "${gateway_values[@]}" \
  --wait --timeout 10m >/dev/null \
  || {
    warn "the ingress gateway did not become ready:"
    k -n "${INGRESS_NAMESPACE}" get pods,services -o wide >&2 || true
    if [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ]; then
      note "EXTERNAL-IP <pending>: the cluster could not create the load balancer (kubectl --context ${KUBE_CONTEXT} -n ${INGRESS_NAMESPACE} describe service ${GATEWAY_RELEASE} says why)."
      note "A cluster without load balancers can publish the gateway on node ports: GATEWAY_SERVICE_TYPE=NodePort"
    fi
    note "A pod stuck pulling an image called \"auto\": the cluster's control plane cannot reach Istio's injection webhook (README, Troubleshooting)."
    die "helm could not install the ingress gateway (its message is above)"
  }

k -n "${INGRESS_NAMESPACE}" rollout status "deployment/${GATEWAY_RELEASE}" --timeout=300s >/dev/null
info "Istio is ready"

if [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ]; then
  address="$(gateway_address)"
  if [ -n "${address}" ]; then
    info "load balancer: ${address}"
    note "DNS: ${BASE_DOMAIN}, *.${BASE_DOMAIN} and *.ssh.${BASE_DOMAIN} have to resolve to it"
  else
    warn "the gateway has no load balancer address yet (kubectl --context ${KUBE_CONTEXT} -n ${INGRESS_NAMESPACE} get service ${GATEWAY_RELEASE})"
  fi
fi
