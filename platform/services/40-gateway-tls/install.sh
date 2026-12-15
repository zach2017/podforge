#!/usr/bin/env bash
# Service 40 - gateway TLS: the certificate the gateway serves.
#
#   release     podforge-gateway-tls  chart   40-gateway-tls/chart
#   namespace   istio-ingress         needs   30-istio-ingress, the images
#
# What happens:
#   The chart starts no long-running pod. Before every install and upgrade
#   Helm runs one job in the cluster (from the podforge signer image) and
#   waits for it. The job makes sure there is
#     - a certificate authority (CA) of this cluster's own, limited to names
#       under BASE_DOMAIN                      Secret    podforge-gateway-ca
#     - the CA's certificate for people to trust  ConfigMap podforge-gateway-ca
#     - a certificate for BASE_DOMAIN, *.BASE_DOMAIN and *.ssh.BASE_DOMAIN,
#       signed by that CA                      Secret    podforge-gateway-tls
#   What is there and still good is kept; a certificate with less than 30
#   days left is replaced. So: run this script again every few months, or
#   whenever you like - it changes nothing unless something is due.
#
# It shares the namespace istio-ingress with service 30, because Istio's
# gateway pods read their certificate from their own namespace only.
#
# GATEWAY_TLS=existing in config.env skips this service: you bring the
# Secret podforge-gateway-tls yourself (a public CA, cert-manager ...).
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../lib.sh"
here="${SERVICES_DIR}/40-gateway-tls"

service_step 4 "gateway TLS certificate (${INGRESS_NAMESPACE})"
if [ "${GATEWAY_TLS}" = "existing" ]; then
  info "skipped (GATEWAY_TLS=existing): the gateway uses the certificate you manage"
  note "it has to be the Secret ${TLS_SECRET} (type kubernetes.io/tls) in namespace ${INGRESS_NAMESPACE}, valid for ${BASE_DOMAIN}, *.${BASE_DOMAIN} and *.ssh.${BASE_DOMAIN}"
  exit 0
fi
helm_ready
if [ "${INSTALL_ISTIO}" = "yes" ]; then
  require_release "${RELEASE_GATEWAY}" "${INGRESS_NAMESPACE}" 30-istio-ingress/install.sh
  helm_namespace "${INGRESS_NAMESPACE}"
fi
tag="$(el9_image_tag)"
local_values "${here}"

info "running the certificate job (image ${EL9_IMAGE_SIGNER}:${tag})"
hm upgrade --install "${RELEASE_GATEWAY_TLS}" "${here}/chart" \
  --namespace "${INGRESS_NAMESPACE}" \
  --set-string "domain=${BASE_DOMAIN}" \
  --set-string "image.repository=${EL9_IMAGE_SIGNER}" \
  --set-string "image.tag=${tag}" \
  --set-string "secretName=${TLS_SECRET}" \
  --set-string "caSecretName=${TLS_CA_SECRET}" \
  --set-string "caConfigMapName=${TLS_CA_CONFIGMAP}" \
  ${LOCAL_VALUES[@]+"${LOCAL_VALUES[@]}"} ${1+"$@"} \
  --wait --timeout 6m >/dev/null \
  || die "the certificate job did not succeed (helm's message is above, and with a recent Helm the job's own log). The usual reasons: the cluster cannot pull ${EL9_IMAGE_SIGNER}:${tag} (was it pushed, or loaded into kind? is the registry private?), or a Secret ${TLS_SECRET} that this job did not make is already there (then GATEWAY_TLS=existing keeps it)."
info "release ${RELEASE_GATEWAY_TLS}: Secret ${TLS_SECRET} holds a valid certificate for ${BASE_DOMAIN}"
