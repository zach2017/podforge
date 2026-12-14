#!/usr/bin/env bash
# Show what is running and where to reach it.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require_cluster

step "Cluster"
announce_cluster
if [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ]; then
  address="$(gateway_address)"
  info "gateway load balancer: ${address:-not assigned yet}"
fi

step "Control plane (${SYSTEM_NAMESPACE})"
k -n "${SYSTEM_NAMESPACE}" get pods -o wide 2>&1 | sed 's/^/    /' >&2

step "Istio"
k -n "${ISTIO_NAMESPACE}" get pods 2>&1 | sed 's/^/    /' >&2
k -n "${INGRESS_NAMESPACE}" get pods,svc 2>&1 | sed 's/^/    /' >&2

step "Workspaces (${WORKSPACES_NAMESPACE})"
k -n "${WORKSPACES_NAMESPACE}" get statefulsets,pods,pvc 2>&1 | sed 's/^/    /' >&2

step "Routes"
k get gateways.networking.istio.io,virtualservices.networking.istio.io -A 2>&1 | sed 's/^/    /' >&2

step "Access"
info "Dashboard    $(dashboard_url)"
info "Admin token  scripts/token.sh"
info "SSH          scripts/pf-ssh <pod>"

# The most common first-run problems, spelled out.
not_ready="$(k -n "${SYSTEM_NAMESPACE}" get pods --no-headers 2>/dev/null | awk '{ split($2, r, "/"); if (r[1] != r[2]) print $1 }' || true)"
if [ -n "${not_ready}" ]; then
  warn "control pod is not ready: ${not_ready}"
  note "kubectl --context ${KUBE_CONTEXT} -n ${SYSTEM_NAMESPACE} describe pod ${not_ready%% *}"
  note "kubectl --context ${KUBE_CONTEXT} -n ${SYSTEM_NAMESPACE} logs ${not_ready%% *} --all-containers"
fi
