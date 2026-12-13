#!/usr/bin/env bash
# Install or upgrade the podforge Helm release.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require_cluster
need helm

[ -s "${STATE_DIR}/image-tag" ] || die "no images built yet; run scripts/40-images.sh first"
tag="$(cat "${STATE_DIR}/image-tag")"

for secret in "${SYSTEM_NAMESPACE}/${SSH_CA_SECRET}" "${SYSTEM_NAMESPACE}/${AUTH_SECRET}" "${INGRESS_NAMESPACE}/${TLS_SECRET}"; do
  k -n "${secret%%/*}" get secret "${secret##*/}" >/dev/null 2>&1 \
    || die "secret ${secret} is missing; run scripts/30-secrets.sh first"
done

step "Deploying podforge (images ${tag})"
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
  --set-string "images.control.tag=${tag}" \
  --set-string "images.signer.tag=${tag}" \
  --set-string "images.devbox.tag=${tag}" \
  --set-string "domain=${BASE_DOMAIN}" \
  --set "external.httpsPort=${HTTPS_PORT}" \
  --set "external.sshPort=${SSH_PORT}" \
  --set-string "workspaces.namespace=${WORKSPACES_NAMESPACE}" \
  --set-string "gateway.namespace=${INGRESS_NAMESPACE}" \
  --set-string "gateway.tlsCredentialName=${TLS_SECRET}" \
  --set-string "ssh.caSecret=${SSH_CA_SECRET}" \
  --set-string "auth.existingSecret=${AUTH_SECRET}" \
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
