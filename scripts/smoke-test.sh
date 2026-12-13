#!/usr/bin/env bash
# End-to-end check of a running installation, through the real gateway:
#
#   sign in -> create a workspace -> wait for its pod -> fetch its web page
#   over HTTPS -> issue a certificate -> log in over SSH -> revoke the
#   certificate -> confirm SSH is refused -> delete the workspace.
#
# It uses a throw-away SSH key and a workspace called "smoke" and removes
# both again. Needs curl in addition to the usual tools.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require_cluster
need curl ssh ssh-keygen openssl

WS="smoke"
POD="${WS}-0"
ca="${STATE_DIR}/tls/ca.crt"
[ -s "${ca}" ] || die "gateway CA not found at ${ca}; run scripts/30-secrets.sh"

work="$(mktemp -d)"
jar="${work}/cookies"
cleanup() {
  api DELETE "/api/v1/workspaces/${WS}?purge=true" >/dev/null 2>&1 || true
  rm -rf "${work}"
}
trap cleanup EXIT

# curl against a host name that only exists behind the gateway on localhost.
web() { # host, then curl arguments
  local host="$1"; shift
  curl --silent --show-error --max-time 20 --cacert "${ca}" \
    --resolve "${host}:${HTTPS_PORT}:127.0.0.1" "$@"
}
api() { # method, path, [json body]
  local method="$1" path="$2" body="${3:-}"
  local args=(--request "${method}" --cookie "${jar}" --cookie-jar "${jar}" --header "X-Requested-With: podforge")
  if [ -n "${body}" ]; then
    # The body goes in on stdin: one of them carries the admin token, which
    # must not show up in the process list.
    args+=(--header "Content-Type: application/json" --data-binary @-)
    printf '%s' "${body}" | web "${BASE_DOMAIN}" "${args[@]}" "https://${BASE_DOMAIN}:${HTTPS_PORT}${path}"
  else
    web "${BASE_DOMAIN}" "${args[@]}" "https://${BASE_DOMAIN}:${HTTPS_PORT}${path}"
  fi
}
field() { # first occurrence of a JSON string field: field NAME < json
  grep -o "\"$1\":\"[^\"]*\"" | head -n 1 | cut -d'"' -f4
}
pass() { printf '    ok    %s\n' "$*" >&2; }
fail() { printf '    FAIL  %s\n' "$*" >&2; exit 1; }

step "Smoke test against $(dashboard_url)"

# "|| true" throughout: a failed request must end in a FAIL line that says
# what was being checked, not in a bare curl error.
code="$(web "${BASE_DOMAIN}" --output /dev/null --write-out '%{http_code}' "https://${BASE_DOMAIN}:${HTTPS_PORT}/")" || true
[ "${code}" = "200" ] || fail "$(dashboard_url) answered HTTP ${code:-000} (000 means no connection); is the gateway up? Try scripts/status.sh"
pass "dashboard is served over HTTPS with a certificate from the local CA"

token="$(admin_token)" || fail "could not read the admin token from secret ${SYSTEM_NAMESPACE}/${AUTH_SECRET}"
out="$(api POST /api/v1/session "{\"token\":\"${token}\"}")" || true
echo "${out}" | grep '"authenticated":true' >/dev/null || fail "sign-in failed: ${out}"
pass "signed in with the admin token"

api DELETE "/api/v1/workspaces/${WS}?purge=true" >/dev/null 2>&1 || true
out="$(api POST /api/v1/workspaces "{\"name\":\"${WS}\",\"replicas\":1}")" || true
echo "${out}" | grep "\"name\":\"${WS}\"" >/dev/null || fail "could not create the workspace: ${out}"
pass "created workspace ${WS}"

phase=""
for _ in $(seq 1 90); do
  phase="$(api GET "/api/v1/workspaces/${WS}" | field phase)" || true
  [ "${phase}" = "Running" ] && break
  [ "${phase}" = "Error" ] && fail "workspace went to Error: $(api GET "/api/v1/workspaces/${WS}" | field message || true)"
  sleep 2
done
[ "${phase}" = "Running" ] || fail "workspace is still '${phase}' after 3 minutes (kubectl -n ${WORKSPACES_NAMESPACE} describe pod ${POD})"
pass "pod ${POD} is running"

page=""
for _ in $(seq 1 30); do
  page="$(web "${POD}.${BASE_DOMAIN}" "https://${POD}.${BASE_DOMAIN}:${HTTPS_PORT}/" 2>/dev/null || true)"
  echo "${page}" | grep "${POD} is running" >/dev/null && break
  sleep 2
done
echo "${page}" | grep "${POD} is running" >/dev/null || fail "https://${POD}.${BASE_DOMAIN}:${HTTPS_PORT}/ did not return the pod's page"
pass "the pod's web page is reachable through its own VirtualService"

ssh-keygen -q -t ed25519 -N '' -C "podforge-smoke-test" -f "${work}/id"
out="$(api POST /api/v1/certificates "{\"label\":\"smoke-test\",\"publicKey\":\"$(cat "${work}/id.pub")\",\"ttlSeconds\":600,\"workspaces\":[\"${WS}\"]}")" || true
cert_id="$(echo "${out}" | field id)" || true
echo "${out}" | field certificateText > "${work}/id-cert.pub" || true
if [ -z "${cert_id}" ] || [ ! -s "${work}/id-cert.pub" ]; then
  fail "could not issue a certificate: ${out}"
fi
pass "issued a 10 minute certificate (${cert_id}) and assigned it to ${WS}"

# -F /dev/null: your own ~/.ssh/config must not influence the test (a shared
# ControlMaster connection, for one, would outlive the revocation below).
ssh_test_opts=(-F /dev/null -o BatchMode=yes -o ConnectTimeout=10)
ssh_ok=""
for _ in $(seq 1 45); do
  # The remote shell expands the variables, not this one.
  # shellcheck disable=SC2016
  if got="$(bash "${ROOT}/scripts/pf-ssh" -i "${work}/id" "${POD}" -- "${ssh_test_opts[@]}" 'echo "$PODFORGE_POD:$(id -un)"' 2>/dev/null)" \
     && [ "${got}" = "${POD}:${SSH_USER}" ]; then
    ssh_ok=yes
    break
  fi
  sleep 2
done
[ -n "${ssh_ok}" ] || fail "SSH login did not succeed within 90 s (PF_SSH_DEBUG=1 scripts/pf-ssh -i ${work}/id ${POD})"
pass "SSH login through the gateway works; the host was verified through the host CA"

api DELETE "/api/v1/certificates/${cert_id}" | grep '"revoked":true' >/dev/null || fail "could not revoke the certificate"
denied=""
err=""
for _ in $(seq 1 60); do
  # Accepted for a moment longer is fine: the pod sees the change when the
  # kubelet refreshes the mounted volume. Only sshd's own refusal counts.
  if ! err="$(bash "${ROOT}/scripts/pf-ssh" -i "${work}/id" "${POD}" -- "${ssh_test_opts[@]}" true 2>&1 >/dev/null)"; then
    case "${err}" in
      *"Permission denied"*) denied=yes; break ;;
    esac
  fi
  sleep 2
done
if [ -z "${denied}" ]; then
  fail "the revoked certificate was not refused within 2 minutes${err:+ (last error: ${err})}"
fi
pass "after revoking the certificate the pod refuses it"

api DELETE "/api/v1/workspaces/${WS}?purge=true" >/dev/null || fail "could not delete workspace ${WS}"
gone=""
for _ in $(seq 1 15); do
  gone="$(web "${BASE_DOMAIN}" --output /dev/null --write-out '%{http_code}' --cookie "${jar}" "https://${BASE_DOMAIN}:${HTTPS_PORT}/api/v1/workspaces/${WS}")" || true
  [ "${gone}" = "404" ] && break
  sleep 2
done
[ "${gone}" = "404" ] || fail "workspace ${WS} still exists 30 s after deleting it (HTTP ${gone})"
pass "deleted workspace ${WS} and its home volume"
step "All checks passed"
