#!/usr/bin/env bash
# Service 20 - istiod: Istio's control plane.
#
#   release     istiod                chart   istiod (Istio's own)
#   namespace   istio-system          needs   10-istio-base
#
# What happens:
#   istiod is installed and Helm waits until it runs. It is the program that
#   reads Gateway and VirtualService objects and turns them into the
#   configuration of the gateway pods (service 30), and it hands those pods
#   the TLS certificate they serve. It carries no traffic itself.
#
# It shares the namespace istio-system with service 10: the two charts are
# two halves of one product, and the base chart's validation check looks for
# istiod there.
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../lib.sh"
here="${SERVICES_DIR}/20-istiod"

service_step 2 "istiod: Istio's control plane (${ISTIO_NAMESPACE})"
if [ "${INSTALL_ISTIO}" = "no" ]; then
  info "skipped (INSTALL_ISTIO=no): this cluster's own Istio is used"
  exit 0
fi
helm_ready
require_release "${RELEASE_ISTIO_BASE}" "${ISTIO_NAMESPACE}" 10-istio-base/install.sh
fetch_istio_chart istiod
local_values "${here}"

hm upgrade --install "${RELEASE_ISTIOD}" "${ISTIO_CHART_FILE}" \
  --namespace "${ISTIO_NAMESPACE}" \
  --values "${here}/values.yaml" \
  ${LOCAL_VALUES[@]+"${LOCAL_VALUES[@]}"} ${1+"$@"} \
  --wait --timeout 10m >/dev/null \
  || die "helm could not install istiod, or it did not start in time (its message is above). 'helm --kube-context ${KUBE_CONTEXT} status ${RELEASE_ISTIOD} --namespace ${ISTIO_NAMESPACE}' shows the state of the release; a cluster that is short of memory or cannot pull images from docker.io are the usual reasons."
info "release ${RELEASE_ISTIOD}: Istio ${ISTIO_VERSION} control plane is running"
