#!/usr/bin/env bash
# Service 60 - podforge control: the dashboard and its two sidecars.
#
#   release     podforge              chart   60-podforge-control/chart
#   namespace   podforge-system       needs   30, 40 and 50, the images
#
# What happens:
#   1. The namespace podforge-system is created (release ns-podforge-system)
#      with the Pod Security level "restricted".
#   2. Before anything else of the chart, Helm runs the bootstrap job (from
#      the signer image) and waits for it. It creates, unless they exist:
#        Secret podforge-ssh-ca      two SSH certificate authorities: one
#                                    signs the users' login certificates, one
#                                    the dev pods' host certificates
#        Secret podforge-auth        the dashboard's admin token and the key
#                                    that signs session cookies
#        ConfigMap podforge-ssh-ca-public   the CAs' public keys
#      The keys are generated inside the cluster and never leave it.
#   3. The control pod is started and Helm waits until it is ready:
#        dashboard    the web page; passes requests on to the provisioner
#        provisioner  sidecar: creates workspaces. The only container with
#                     access to the Kubernetes API, and only in the
#                     workspaces namespace
#        cert-signer  sidecar: signs SSH certificates. The only container
#                     that can read the CA keys; no network access at all
#   4. Its route: a Gateway object telling the gateway pods (service 30) to
#      accept HTTPS for BASE_DOMAIN and *.BASE_DOMAIN with the certificate of
#      service 40, and a VirtualService sending BASE_DOMAIN to the dashboard.
#      A NetworkPolicy lets only the gateway reach the pod.
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../../lib.sh"
here="${SERVICES_DIR}/60-podforge-control"

service_step 6 "podforge control pod (${SYSTEM_NAMESPACE})"
helm_ready
require_not_all_in_one
if [ "${INSTALL_ISTIO}" = "yes" ]; then
  require_release "${RELEASE_GATEWAY}" "${INGRESS_NAMESPACE}" 30-istio-ingress/install.sh
fi
if [ "${GATEWAY_TLS}" = "generate" ]; then
  require_release "${RELEASE_GATEWAY_TLS}" "${INGRESS_NAMESPACE}" 40-gateway-tls/install.sh
fi
require_release "${RELEASE_WORKSPACES}" "${WORKSPACES_NAMESPACE}" 50-podforge-workspaces/install.sh
helm_namespace "${SYSTEM_NAMESPACE}"
tag="$(el9_image_tag)"
local_values "${here}"
extra_args

info "images ${EL9_IMAGE_PREFIX}podforge-{control,signer,devbox}:${tag}"
# --set-string for everything that is text: plain --set would turn an image
# tag that happens to consist of digits only into a number.
hm upgrade --install "${RELEASE_CONTROL}" "${here}/chart" \
  --namespace "${SYSTEM_NAMESPACE}" \
  --set-string "images.control.repository=${EL9_IMAGE_CONTROL}" \
  --set-string "images.control.tag=${tag}" \
  --set-string "images.signer.repository=${EL9_IMAGE_SIGNER}" \
  --set-string "images.signer.tag=${tag}" \
  --set-string "images.devbox.repository=${EL9_IMAGE_DEVBOX}" \
  --set-string "images.devbox.tag=${tag}" \
  --set-string "domain=${BASE_DOMAIN}" \
  --set-string "external.host=${EXTERNAL_HOST}" \
  --set "external.httpsPort=${HTTPS_PORT}" \
  --set "external.sshPort=${SSH_PORT}" \
  --set-string "workspaces.namespace=${WORKSPACES_NAMESPACE}" \
  --set-string "gateway.namespace=${INGRESS_NAMESPACE}" \
  --set "gateway.httpsPort=${GATEWAY_PORT_HTTPS}" \
  --set "gateway.sshPort=${GATEWAY_PORT_SSH}" \
  --set-string "gateway.tlsCredentialName=${TLS_SECRET}" \
  --set-string "ssh.caSecret=${SSH_CA_SECRET}" \
  --set-string "ssh.caPublicConfigMap=${SSH_CA_PUBLIC}" \
  --set-string "auth.existingSecret=${AUTH_SECRET}" \
  ${LOCAL_VALUES[@]+"${LOCAL_VALUES[@]}"} \
  ${EXTRA_ARGS[@]+"${EXTRA_ARGS[@]}"} ${1+"$@"} \
  --wait --timeout 6m >/dev/null \
  || die "helm could not install podforge, or the control pod did not become ready in time (helm's message is above, and with a recent Helm the bootstrap job's log if that is what failed). The usual reasons: the cluster cannot pull the images (were they pushed, or loaded into kind? is the registry private?); INSTALL_ISTIO=no on a cluster without Istio's resource types (\"no matches for kind Gateway\"). 'helm --kube-context ${KUBE_CONTEXT} status ${RELEASE_CONTROL} --namespace ${SYSTEM_NAMESPACE} --show-resources' lists the pod and its state."
info "release ${RELEASE_CONTROL}: the control pod is ready"
