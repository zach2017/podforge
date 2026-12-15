#!/usr/bin/env bash
# Service 10 - Istio base: Istio's resource types.
#
#   release     istio-base            chart   base (Istio's own)
#   namespace   istio-system          needs   nothing
#
# What happens:
#   1. The namespace istio-system is created (release ns-istio-system).
#   2. Istio's "base" chart is installed. It adds the resource types that
#      everything else in Istio, and podforge, is written in: Gateway,
#      VirtualService and so on (CustomResourceDefinitions), and a check
#      that refuses invalid objects of those types. Nothing runs yet.
#
# INSTALL_ISTIO=no in config.env skips this service: the cluster's own Istio
# is used.
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../lib.sh"
here="${SERVICES_DIR}/10-istio-base"

service_step 1 "Istio base: the resource types (${ISTIO_NAMESPACE})"
if [ "${INSTALL_ISTIO}" = "no" ]; then
  info "skipped (INSTALL_ISTIO=no): this cluster's own Istio is used"
  exit 0
fi
helm_ready
helm_namespace "${ISTIO_NAMESPACE}"
fetch_istio_chart base
local_values "${here}"

hm upgrade --install "${RELEASE_ISTIO_BASE}" "${ISTIO_CHART_FILE}" \
  --namespace "${ISTIO_NAMESPACE}" \
  --values "${here}/values.yaml" \
  ${LOCAL_VALUES[@]+"${LOCAL_VALUES[@]}"} ${1+"$@"} \
  --wait --timeout 5m >/dev/null \
  || die "helm could not install Istio's base chart (its message is above). If it says that a CustomResourceDefinition \"exists and cannot be imported into the current release\", this cluster already has an Istio that these scripts did not install, and a second one next to it could break both. To use the one that is there, set INSTALL_ISTIO=no in config.env (platform/README.md, \"A cluster that already has Istio\")."
info "release ${RELEASE_ISTIO_BASE}: Istio ${ISTIO_VERSION} resource types"
