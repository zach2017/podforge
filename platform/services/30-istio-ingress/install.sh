#!/usr/bin/env bash
# Service 30 - Istio ingress gateway: the way into the cluster.
#
#   release     istio-ingressgateway  chart   gateway (Istio's own)
#   namespace   istio-ingress         needs   20-istiod
#
# What happens:
#   1. The namespace istio-ingress is created (release ns-istio-ingress). The
#      gateway gets a namespace of its own, apart from the control plane, so
#      that the TLS key next to it cannot be read from istio-system.
#   2. Istio's "gateway" chart is installed: a Deployment of Envoy proxies
#      and a Service in front of it with two ports,
#        https     the dashboard and every dev pod's web page
#        tls-ssh   SSH wrapped in TLS; the gateway picks the pod by the
#                  host name the client asks for (SNI)
#      The proxies accept nothing yet: which host names they serve, and with
#      which certificate, is decided by Gateway objects (service 60).
#
# How the Service is published depends on GATEWAY_SERVICE_TYPE:
#   NodePort      fixed ports on every node, which a kind cluster maps to
#                 127.0.0.1
#   LoadBalancer  a load balancer from the cloud (AKS, EKS, GKE ...) on the
#                 ports HTTPS_PORT and SSH_PORT, open to the networks in
#                 GATEWAY_SOURCE_RANGES only
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../lib.sh"
here="${SERVICES_DIR}/30-istio-ingress"

service_step 3 "Istio ingress gateway (${INGRESS_NAMESPACE})"
if [ "${INSTALL_ISTIO}" = "no" ]; then
  info "skipped (INSTALL_ISTIO=no): this cluster's own ingress gateway in namespace ${INGRESS_NAMESPACE} is used"
  note "its Service needs port ${GATEWAY_PORT_HTTPS} (HTTPS) and port ${GATEWAY_PORT_SSH} (SSH in TLS); see platform/README.md, \"A cluster that already has Istio\""
  exit 0
fi
# A load balancer is open to whoever the cloud lets through: that has to be
# a decision (GATEWAY_SOURCE_RANGES), not a default.
require_source_ranges
helm_ready
require_release "${RELEASE_ISTIOD}" "${ISTIO_NAMESPACE}" 20-istiod/install.sh
helm_namespace "${INGRESS_NAMESPACE}"
fetch_istio_chart gateway
local_values "${here}"

# The Service's ports, as JSON for helm's --set-json. targetPort is where
# the proxy listens inside the pod (unprivileged ports).
status='{"name":"status-port","port":15021,"protocol":"TCP","targetPort":15021}'
case "${GATEWAY_SERVICE_TYPE}" in
  NodePort)
    info "published on the node ports ${NODEPORT_HTTPS} (HTTPS) and ${NODEPORT_SSH} (SSH)"
    ports="[${status},{\"name\":\"https\",\"port\":${GATEWAY_PORT_HTTPS},\"protocol\":\"TCP\",\"targetPort\":8443,\"nodePort\":${NODEPORT_HTTPS}},{\"name\":\"tls-ssh\",\"port\":${GATEWAY_PORT_SSH},\"protocol\":\"TCP\",\"targetPort\":2222,\"nodePort\":${NODEPORT_SSH}}]"
    published=(--values "${here}/values-nodeport.yaml" --set-json "service.ports=${ports}")
    ;;
  *)
    ports="[${status},{\"name\":\"https\",\"port\":${GATEWAY_PORT_HTTPS},\"protocol\":\"TCP\",\"targetPort\":8443},{\"name\":\"tls-ssh\",\"port\":${GATEWAY_PORT_SSH},\"protocol\":\"TCP\",\"targetPort\":2222}]"
    published=(--values "${here}/values-loadbalancer.yaml" --set-json "service.ports=${ports}")
    if [ "${GATEWAY_SOURCE_RANGES}" = "0.0.0.0/0" ]; then
      info "published by a load balancer on the ports ${GATEWAY_PORT_HTTPS} and ${GATEWAY_PORT_SSH}, open to every address"
    else
      # 10.0.0.0/8,192.0.2.7/32  ->  ["10.0.0.0/8","192.0.2.7/32"]
      ranges="[\"$(printf '%s' "${GATEWAY_SOURCE_RANGES}" | sed 's/,/","/g')\"]"
      published+=(--set-json "service.loadBalancerSourceRanges=${ranges}")
      info "published by a load balancer on the ports ${GATEWAY_PORT_HTTPS} and ${GATEWAY_PORT_SSH}, open to ${GATEWAY_SOURCE_RANGES//,/, }"
    fi
    note "a cloud can take a few minutes to create a load balancer"
    ;;
esac

hm upgrade --install "${RELEASE_GATEWAY}" "${ISTIO_CHART_FILE}" \
  --namespace "${INGRESS_NAMESPACE}" \
  --values "${here}/values.yaml" \
  "${published[@]}" \
  ${LOCAL_VALUES[@]+"${LOCAL_VALUES[@]}"} ${1+"$@"} \
  --wait --timeout 10m >/dev/null \
  || {
    if [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ]; then
      note "A Service that never gets an address: the cluster could not create the load balancer. A cluster without load balancers can publish the gateway on node ports: GATEWAY_SERVICE_TYPE=NodePort"
    fi
    note "A pod stuck pulling an image called \"auto\": the cluster's control plane cannot reach istiod's injection webhook (platform/README.md, Troubleshooting)."
    die "helm could not install the ingress gateway, or it did not become ready in time (its message is above). 'helm --kube-context ${KUBE_CONTEXT} status ${RELEASE_GATEWAY} --namespace ${INGRESS_NAMESPACE} --show-resources' lists its pods and its Service."
  }
info "release ${RELEASE_GATEWAY}: the gateway is running"
