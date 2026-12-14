#!/usr/bin/env bash
# Install or upgrade the podforge Helm release: the control pod, its RBAC,
# the shared HTTPS gateway and the workspaces namespace with its policies.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/lib.sh"
require_cluster
need helm

if [ -n "${IMAGE_TAG:-}" ]; then
  tag="${IMAGE_TAG}"
else
  [ -s "${STATE_DIR}/image-tag" ] || die "no images built yet; run deploy/30-images.sh first (make images)"
  tag="$(cat "${STATE_DIR}/image-tag")"
fi

for secret in "${SYSTEM_NAMESPACE}/${SSH_CA_SECRET}" "${SYSTEM_NAMESPACE}/${AUTH_SECRET}" "${INGRESS_NAMESPACE}/${TLS_SECRET}"; do
  k -n "${secret%%/*}" get secret "${secret##*/}" >/dev/null 2>&1 \
    || die "secret ${secret} is missing; run deploy/20-secrets.sh first (make secrets)"
done

# The control pod's NetworkPolicy lets it reach the Kubernetes API on ports
# 443 and 6443, which covers nearly every cluster. One whose API server
# listens elsewhere (MicroK8s uses 16443) needs that port as well.
api_ports=()
api_port="$(k -n default get endpointslices -l kubernetes.io/service-name=kubernetes \
  -o 'jsonpath={.items[0].ports[0].port}' 2>/dev/null || true)"
case "${api_port}" in
  ''|443|6443|*[!0-9]*) ;;
  *) api_ports=(--set "networkPolicy.apiServerPorts={443,6443,${api_port}}") ;;
esac

step "Deploying podforge (images ${tag})"
if [ "${#api_ports[@]}" -gt 0 ]; then
  info "the Kubernetes API of this cluster listens on port ${api_port}; the control pod is allowed to reach it"
fi
# --set-string for everything that is text: plain --set would turn an image
# tag that happens to consist of digits only into a number.
extra=()
if [ -n "${HELM_EXTRA_ARGS}" ]; then
  # Intentionally split on spaces: HELM_EXTRA_ARGS is a list of helm arguments.
  # shellcheck disable=SC2206
  extra=(${HELM_EXTRA_ARGS})
fi
hm upgrade --install "${RELEASE}" "${ROOT}/charts/podforge" \
  --namespace "${SYSTEM_NAMESPACE}" \
  --set-string "images.control.repository=${IMAGE_CONTROL}" \
  --set-string "images.control.tag=${tag}" \
  --set-string "images.signer.repository=${IMAGE_SIGNER}" \
  --set-string "images.signer.tag=${tag}" \
  --set-string "images.devbox.repository=${IMAGE_DEVBOX}" \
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
  --set-string "auth.existingSecret=${AUTH_SECRET}" \
  ${api_ports[@]+"${api_ports[@]}"} \
  ${extra[@]+"${extra[@]}"} \
  --wait --timeout 5m >/dev/null \
  || {
    warn "the release did not become ready; recent state of the control pod:"
    k -n "${SYSTEM_NAMESPACE}" get pods -o wide >&2 || true
    k -n "${SYSTEM_NAMESPACE}" logs "deployment/${RELEASE}" --all-containers --tail=20 >&2 || true
    die "helm upgrade failed (see above; scripts/status.sh shows more)"
  }
k -n "${SYSTEM_NAMESPACE}" rollout status "deployment/${RELEASE}" --timeout=180s >/dev/null
info "release '${RELEASE}' is ready in namespace ${SYSTEM_NAMESPACE}"
