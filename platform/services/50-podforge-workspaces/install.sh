#!/usr/bin/env bash
# Service 50 - podforge workspaces: the namespace the dev pods run in.
#
#   release     podforge-workspaces   chart   50-podforge-workspaces/chart
#   namespace   podforge-workspaces   needs   nothing
#
# What happens:
#   1. The namespace podforge-workspaces is created (release
#      ns-podforge-workspaces) with the Pod Security level "restricted":
#      the API server refuses any pod in it that does not run unprivileged.
#   2. The chart gives the namespace its rules. It starts nothing.
#        Role + RoleBinding  what the control pod (service 60) may do here:
#                            create workspaces, volumes and routes. This is
#                            the only place in the cluster where it may act.
#        NetworkPolicy       dev pods accept connections from the gateway
#                            only, and can themselves reach DNS and public
#                            addresses only: not each other, not the control
#                            pod, not the nodes, not your private networks
#        ResourceQuota       the most all workspaces together can use
#        LimitRange          the most one container or volume can ask for
#
# The workspaces themselves are created later, from the dashboard.
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../lib.sh"
here="${SERVICES_DIR}/50-podforge-workspaces"

service_step 5 "podforge workspaces: namespace and rules (${WORKSPACES_NAMESPACE})"
helm_ready
require_not_all_in_one
helm_namespace "${WORKSPACES_NAMESPACE}"
local_values "${here}"

hm upgrade --install "${RELEASE_WORKSPACES}" "${here}/chart" \
  --namespace "${WORKSPACES_NAMESPACE}" \
  --set-string "control.namespace=${SYSTEM_NAMESPACE}" \
  --set-string "control.serviceAccountName=${RELEASE_CONTROL}" \
  --set-string "gateway.namespace=${INGRESS_NAMESPACE}" \
  ${LOCAL_VALUES[@]+"${LOCAL_VALUES[@]}"} ${1+"$@"} \
  --wait --timeout 3m >/dev/null \
  || die "helm could not install the workspaces rules (its message is above)"
info "release ${RELEASE_WORKSPACES}: access rules, network policy, quota and limits are in place"
