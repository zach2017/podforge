#!/usr/bin/env bash
# End-to-end check of a running installation, through the real gateway:
#
#   sign in -> create a workspace -> wait for its pod -> fetch its web page
#   over HTTPS -> issue a certificate -> log in over SSH -> check from inside
#   the pod that it has DNS and cannot reach the control pod -> revoke the
#   certificate -> confirm SSH is refused -> delete the workspace.
#
# It uses a throw-away SSH key and a workspace called "smoke" and removes
# both again. Needs curl in addition to the usual tools. It works against
# whatever cluster PODFORGE_CONTEXT names. Before DNS points at a new load
# balancer, name its address for this one run:
#
#   EXTERNAL_HOST=<address> scripts/smoke-test.sh
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
require_cluster
need curl ssh ssh-keygen openssl
announce_cluster

WS="smoke"
POD="${WS}-0"
work="$(mktemp -d)"
jar="${work}/cookies"
cleanup() {
  api DELETE "/api/v1/workspaces/${WS}?purge=true" >/dev/null 2>&1 || true
  rm -rf "${work}"
}
trap cleanup EXIT

# The gateway's certificate is checked against the installation's own CA
# when it generated the certificate, and against the system's trust store
# otherwise (GATEWAY_TLS=existing).
trust=()
if [ "${GATEWAY_TLS}" = "generate" ]; then
  fetch_gateway_ca
  ca="$(gateway_ca_file)" \
    || die "no certificate of the gateway's CA: it is neither on this machine (${STATE_DIR}/tls/ca.crt, made by deploy/20-secrets.sh) nor published in the cluster (ConfigMap ${INGRESS_NAMESPACE}/podforge-gateway-ca, made by platform/services/40-gateway-tls)"
  trust=(--cacert "${ca}")
fi

# curl a host name of the installation: the request goes to EXTERNAL_HOST
# (the gateway), whatever DNS says about the name, with the name as SNI.
web() { # host, then curl arguments
  local host="$1"; shift
  curl --silent --show-error --max-time 20 ${trust[@]+"${trust[@]}"} \
    --connect-to "${host}:${HTTPS_PORT}:${EXTERNAL_HOST}:${HTTPS_PORT}" "$@"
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
# A finding about the cluster that the remaining checks do not depend on:
# reported, counted, and the run goes on.
findings=0
finding() { printf '    FAIL  %s\n' "$*" >&2; findings=$((findings + 1)); }
skip() { printf '    --    %s\n' "$*" >&2; }

step "Smoke test against $(dashboard_url)"

# "|| true" throughout: a failed request must end in a FAIL line that says
# what was being checked, not in a bare curl error.
code="$(web "${BASE_DOMAIN}" --output /dev/null --write-out '%{http_code}' "https://${BASE_DOMAIN}:${HTTPS_PORT}/")" || true
if [ "${code}" != "200" ]; then
  if [ "${code:-000}" = "000" ] && [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ]; then
    printf '    %s\n' "No connection to ${EXTERNAL_HOST}:${HTTPS_PORT}. Behind a load balancer the usual reasons are:" \
      "  - this machine's address is not in GATEWAY_SOURCE_RANGES (${GATEWAY_SOURCE_RANGES:-not set})" >&2
    if [ "${EXTERNAL_HOST}" = "${BASE_DOMAIN}" ]; then
      printf '    %s\n' "  - DNS for ${BASE_DOMAIN} does not point at the load balancer yet; until it does:" \
        "      EXTERNAL_HOST=<address of the load balancer> scripts/smoke-test.sh" >&2
    fi
  fi
  fail "$(dashboard_url) answered HTTP ${code:-000} (000 means no connection); is the gateway up? Try scripts/status.sh"
fi
if [ "${GATEWAY_TLS}" = "generate" ]; then
  pass "dashboard is served over HTTPS with a certificate from the local CA"
else
  pass "dashboard is served over HTTPS with a certificate this machine trusts"
fi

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

# From inside the pod, over the SSH session that was just shown to work: what
# the pod's NetworkPolicy has to allow, and what it has to stop. Neither can
# be seen from outside the cluster.
in_pod() { bash "${ROOT}/scripts/pf-ssh" -i "${work}/id" "${POD}" -- "${ssh_test_opts[@]}" "$@" 2>/dev/null; }

dns="$(in_pod 'if getent hosts kubernetes.default.svc >/dev/null 2>&1; then echo resolved; else echo unresolved; fi')" || true
case "${dns}" in
  resolved) pass "the pod can resolve names (cluster DNS)" ;;
  unresolved) finding "the pod cannot resolve names. Its NetworkPolicy allows DNS to the pods labelled k8s-app=kube-dns in kube-system; a cluster with a node-local DNS cache or another DNS setup needs a rule of its own in workspaces.networkPolicy.extraEgress (README, \"Deploying on AKS, EKS or another cluster\")" ;;
  *) skip "could not check DNS inside the pod" ;;
esac

# The control pod only accepts connections from the ingress gateway. A dev
# pod that gets through shows that nothing enforces the NetworkPolicies.
target=""
if k -n "${SYSTEM_NAMESPACE}" get networkpolicy "${RELEASE}" >/dev/null 2>&1; then
  target="$(k -n "${SYSTEM_NAMESPACE}" get endpointslices -l "kubernetes.io/service-name=${RELEASE}" \
    -o 'jsonpath={.items[0].endpoints[0].addresses[0]} {.items[0].ports[0].port}' 2>/dev/null)" || true
fi
# (The pattern is in a variable so that every bash version reads it alike.)
address_and_port='^[0-9A-Fa-f:.]+ [0-9]+$'
if [[ "${target}" =~ ${address_and_port} ]]; then
  reach=""
  for _ in 1 2 3; do
    # A new pod's policy can take a moment to be in force: ask again before
    # believing "open".
    reach="$(in_pod "if timeout 5 bash -c 'exec 3<>/dev/tcp/${target% *}/${target#* }' 2>/dev/null; then echo open; else echo blocked; fi")" || true
    [ "${reach}" = "open" ] || break
    sleep 3
  done
  case "${reach}" in
    blocked) pass "the pod cannot reach the control pod: NetworkPolicies are enforced" ;;
    open) finding "the pod can connect to the control pod (${target% *} port ${target#* }): this cluster does not enforce NetworkPolicies, so dev pods are not kept apart from each other, from the control pod or from the cluster's network. Turn on network policy support in the cluster (README, \"Deploying on AKS, EKS or another cluster\")" ;;
    *) skip "could not check from inside the pod whether NetworkPolicies are enforced" ;;
  esac
else
  skip "NetworkPolicy enforcement not checked (the control pod's policy is turned off, or its address is unknown)"
fi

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
if [ "${findings}" -gt 0 ]; then
  step "The installation answers, but ${findings} check(s) failed (see FAIL above)"
  exit 1
fi
step "All checks passed"
