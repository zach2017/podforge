#!/usr/bin/env bash
# Install Istio (control plane and one ingress gateway) from the official
# Helm charts. Safe to re-run; it upgrades in place.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require_cluster
need helm

step "Istio ${ISTIO_VERSION}"
helm repo add istio https://istio-release.storage.googleapis.com/charts >/dev/null 2>&1 || true
helm repo update istio >/dev/null

info "base (CRDs)"
hm upgrade --install istio-base istio/base \
  --namespace "${ISTIO_NAMESPACE}" --create-namespace \
  --version "${ISTIO_VERSION}" --wait --timeout 5m >/dev/null

info "istiod (control plane)"
hm upgrade --install istiod istio/istiod \
  --namespace "${ISTIO_NAMESPACE}" \
  --version "${ISTIO_VERSION}" \
  --values "${ROOT}/deploy/istio/istiod-values.yaml" \
  --wait --timeout 10m >/dev/null

# The gateway lives in its own namespace, apart from the control plane, so
# that the TLS key next to it is not readable from istio-system workloads.
info "ingress gateway (NodePorts ${NODEPORT_HTTPS} and ${NODEPORT_SSH})"
ensure_namespace "${INGRESS_NAMESPACE}"
hm upgrade --install "${GATEWAY_RELEASE}" istio/gateway \
  --namespace "${INGRESS_NAMESPACE}" \
  --version "${ISTIO_VERSION}" \
  --values "${ROOT}/deploy/istio/gateway-values.yaml" \
  --wait --timeout 10m >/dev/null

k -n "${INGRESS_NAMESPACE}" rollout status "deployment/${GATEWAY_RELEASE}" --timeout=300s >/dev/null
info "Istio is ready"
