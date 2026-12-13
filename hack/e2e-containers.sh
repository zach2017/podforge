#!/usr/bin/env bash
# End-to-end test of the real container images without a Kubernetes cluster.
#
# It runs the three control containers the way the Helm chart runs them
# (non-root, read-only root filesystem, no capabilities, signer without any
# network) against an in-memory stand-in for the Kubernetes API, then starts
# a dev pod container from the volumes the provisioner produced and logs in
# over SSH through a TLS/SNI hop like the Istio gateway's:
#
#   curl -> TLS front -> dashboard -> provisioner -> signer (Unix socket)
#                                          |
#                                          v   fake Kubernetes API -> "mounted" volumes
#   ssh -> openssl s_client -> TLS front (SNI) -> devbox sshd
#
# Finally it runs scripts/smoke-test.sh, unchanged, against this stack.
#
# What it cannot cover is the cluster itself: the kubelet, kind's networking
# and Istio. scripts/smoke-test.sh covers those against a real installation.
#
# Needs: docker, go, curl, ssh, ssh-keygen, openssl, python3.
#   IMAGE_TAG=<tag> hack/e2e-containers.sh     (default: .podforge/image-tag)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TAG="${IMAGE_TAG:-$(cat "${ROOT}/.podforge/image-tag" 2>/dev/null || echo dev)}"
CONTROL_IMAGE="${CONTROL_IMAGE:-podforge/control:${TAG}}"
SIGNER_IMAGE="${SIGNER_IMAGE:-podforge/signer:${TAG}}"
DEVBOX_IMAGE="${DEVBOX_IMAGE:-podforge/devbox:${TAG}}"

KUBE_PORT=18100; API_PORT=18181; DASH_PORT=18180; SSHD_PORT=12222; WEB_PORT=12280
HTTPS_GW_PORT=18443   # stands in for the gateway's HTTPS port
GW_PORT=12443         # stands in for the gateway's SSH port
NS="podforge-workspaces"; DOMAIN="podforge.localhost"; WS="smoke"; POD="smoke-0"
TOKEN="e2e-admin-token-0123456789"
P="pf-e2e"

for bin in docker go curl ssh ssh-keygen openssl python3; do
  command -v "${bin}" >/dev/null || { echo "missing: ${bin}" >&2; exit 2; }
done
for image in "${CONTROL_IMAGE}" "${SIGNER_IMAGE}" "${DEVBOX_IMAGE}"; do
  docker image inspect "${image}" >/dev/null 2>&1 || { echo "image ${image} not found; build it first (scripts/40-images.sh or docker build)" >&2; exit 2; }
done

T="$(mktemp -d)"
chmod 755 "${T}"
PIDS=()
cleanup() {
  local code=$?
  if [ "${code}" -ne 0 ]; then
    for c in signer provisioner dashboard devbox; do
      echo "--- logs ${P}-${c}" >&2
      docker logs --tail 25 "${P}-${c}" 2>&1 | sed 's/^/    /' >&2 || true
    done
  fi
  docker rm -f "${P}-signer" "${P}-provisioner" "${P}-dashboard" "${P}-devbox" >/dev/null 2>&1 || true
  docker volume rm -f "${P}-socket" >/dev/null 2>&1 || true
  for pid in "${PIDS[@]:-}"; do
    if [ -n "${pid}" ]; then kill "${pid}" 2>/dev/null || true; fi
  done
  # Files created by container users may not be removable by this user.
  rm -rf "${T}" 2>/dev/null || docker run --rm -v "${T}:/t" --user 0:0 --entrypoint /bin/rm "${DEVBOX_IMAGE}" -rf /t/home /t/run 2>/dev/null || true
  rm -rf "${T}" 2>/dev/null || true
  exit "${code}"
}
trap cleanup EXIT

pass=0
ok()   { pass=$((pass + 1)); printf '  ok    %s\n' "$1"; }
fail() { printf '  FAIL  %s\n' "$1" >&2; exit 1; }
wait_for() { # description, command...
  local what="$1"; shift
  for _ in $(seq 1 60); do
    if "$@" >/dev/null 2>&1; then return 0; fi
    sleep 0.5
  done
  fail "timed out waiting for ${what}"
}
# Options every container gets, mirroring the chart's securityContext.
HARDENED=(--read-only --cap-drop ALL --security-opt no-new-privileges)

mkdir -p "${T}"/{ca,config,auth,trust,hostkey,home,client,tls,bin}

# ---------------------------------------------------------------------------
echo "Fake Kubernetes API"
(cd "${ROOT}/src" && go build -o "${T}/devstack" ./cmd/devstack)
"${T}/devstack" --only-kube --kube-listen "127.0.0.1:${KUBE_PORT}" --start-delay 1s > "${T}/kube.log" 2>&1 &
PIDS+=("$!")
wait_for "the fake API" curl -fsS "http://127.0.0.1:${KUBE_PORT}/version"
ok "in-memory Kubernetes API is up"

# ---------------------------------------------------------------------------
echo "Control containers (${CONTROL_IMAGE}, ${SIGNER_IMAGE})"
ssh-keygen -q -t ed25519 -N '' -C user-ca -f "${T}/ca/user_ca"
ssh-keygen -q -t ed25519 -N '' -C host-ca -f "${T}/ca/host_ca"
cp "${T}/ca/host_ca.pub" "${T}/client/host_ca.pub"
rm -f "${T}"/ca/*.pub
# A Secret volume with fsGroup: group-readable, not owned by the container user.
chmod 755 "${T}/ca" "${T}/auth" "${T}/config"
chmod 444 "${T}"/ca/*
printf '%s' "${TOKEN}" > "${T}/auth/admin-token"
openssl rand -base64 48 > "${T}/auth/session-key"
chmod 444 "${T}"/auth/*
cat > "${T}/config/config.json" <<JSON
{
  "listenAddr": "127.0.0.1:${API_PORT}",
  "signerSocket": "/run/podforge-signer/signer.sock",
  "namespace": "${NS}",
  "baseDomain": "${DOMAIN}",
  "resyncInterval": "10s",
  "external": {"host": "127.0.0.1", "httpsPort": ${HTTPS_GW_PORT}, "sshPort": ${GW_PORT}},
  "gateway": {"enabled": true, "httpGateway": "istio-ingress/podforge-gateway", "selector": {"istio": "ingressgateway"}, "tlsCredentialName": "podforge-gateway-tls"},
  "workspaces": {"defaultImage": "${DEVBOX_IMAGE}"},
  "auth": {"adminTokenFile": "/etc/podforge/auth/admin-token", "sessionKeyFile": "/etc/podforge/auth/session-key"}
}
JSON
chmod 444 "${T}/config/config.json"

# The socket volume shared by signer and provisioner (an emptyDir in the pod).
docker volume create --driver local --opt type=tmpfs --opt device=tmpfs --opt o=uid=65532,gid=65532,mode=0770 "${P}-socket" >/dev/null

docker run -d --name "${P}-signer" "${HARDENED[@]}" --user 65532:65532 --network none \
  -v "${T}/ca:/etc/podforge/ssh-ca:ro" -v "${P}-socket:/run/podforge-signer" \
  --tmpfs /var/lib/podforge-signer:rw,mode=0700,uid=65532,gid=65532 \
  "${SIGNER_IMAGE}" --max-user-ttl=168h --max-host-ttl=8760h >/dev/null
wait_for "the signer" docker exec "${P}-signer" /usr/local/bin/signer --healthcheck
ok "cert-signer runs without any network, as uid 65532, read-only, and its probe passes"

docker run -d --name "${P}-provisioner" "${HARDENED[@]}" --user 65532:65532 --network host \
  -v "${T}/config:/etc/podforge/config:ro" -v "${T}/auth:/etc/podforge/auth:ro" -v "${P}-socket:/run/podforge-signer" \
  --entrypoint /usr/local/bin/provisioner "${CONTROL_IMAGE}" \
  --config=/etc/podforge/config/config.json --kube-api="http://127.0.0.1:${KUBE_PORT}" >/dev/null
wait_for "the provisioner" docker exec "${P}-provisioner" /usr/local/bin/provisioner --config=/etc/podforge/config/config.json --healthcheck
ok "provisioner reaches the signer over the shared Unix socket; its exec probe passes"

docker run -d --name "${P}-dashboard" "${HARDENED[@]}" --user 65532:65532 --network host \
  "${CONTROL_IMAGE}" --listen="127.0.0.1:${DASH_PORT}" --static-dir=/usr/share/podforge/static --api-url="http://127.0.0.1:${API_PORT}" >/dev/null
wait_for "the dashboard" curl -fsS "http://127.0.0.1:${DASH_PORT}/healthz"
page="$(curl -fsS "http://127.0.0.1:${DASH_PORT}/")"
css="$(curl -fsS -o /dev/null -w '%{size_download}' "http://127.0.0.1:${DASH_PORT}/app.css")"
font="$(curl -fsS -o /dev/null -w '%{http_code}' "http://127.0.0.1:${DASH_PORT}/fonts/atkinson-hyperlegible-next-latin-wght-normal.woff2")"
if echo "${page}" | grep '<title>podforge</title>' >/dev/null && [ "${css}" -gt 10000 ] && [ "${font}" = "200" ]; then
  ok "dashboard serves the built UI (HTML, ${css} bytes of CSS, fonts) from the image"
else
  fail "dashboard static files are incomplete (css=${css} font=${font})"
fi
if docker exec "${P}-dashboard" /usr/local/bin/dashboard --help >/dev/null 2>&1 && ! docker exec "${P}-dashboard" /bin/sh -c true >/dev/null 2>&1; then
  ok "the control image has no shell"
else
  fail "expected the control image to have no shell"
fi

# ---------------------------------------------------------------------------
echo "TLS front (as the Istio gateway: one certificate, routing by server name)"
cat > "${T}/tls/openssl.cnf" <<CNF
[req]
distinguished_name = dn
prompt = no
[dn]
CN = e2e gateway
[ext]
subjectAltName = DNS:${DOMAIN}, DNS:*.${DOMAIN}, DNS:*.ssh.${DOMAIN}
CNF
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -keyout "${T}/tls/tls.key" -out "${T}/tls/tls.crt" \
  -config "${T}/tls/openssl.cnf" -extensions ext >/dev/null 2>&1
# HTTPS port: the dashboard and the pod's web page. SSH port: the pod's sshd.
python3 "${ROOT}/hack/sni-gateway.py" --listen "127.0.0.1:${HTTPS_GW_PORT}" --cert "${T}/tls/tls.crt" --key "${T}/tls/tls.key" \
  --route "${DOMAIN}=127.0.0.1:${DASH_PORT}" --route "${POD}.${DOMAIN}=127.0.0.1:${WEB_PORT}" > "${T}/gateway-https.log" 2>&1 &
PIDS+=("$!")
python3 "${ROOT}/hack/sni-gateway.py" --listen "127.0.0.1:${GW_PORT}" --cert "${T}/tls/tls.crt" --key "${T}/tls/tls.key" \
  --route "${POD}.ssh.${DOMAIN}=127.0.0.1:${SSHD_PORT}" > "${T}/gateway-ssh.log" 2>&1 &
PIDS+=("$!")
wait_for "the HTTPS front" grep -q listening "${T}/gateway-https.log"
wait_for "the SSH front" grep -q listening "${T}/gateway-ssh.log"
ok "TLS fronts are listening on ${HTTPS_GW_PORT} (HTTPS) and ${GW_PORT} (SSH)"

# ---------------------------------------------------------------------------
echo "API through the dashboard"
jar="${T}/cookies"
https() { # curl through the TLS front, as a browser would reach the gateway
  curl --silent --show-error --max-time 30 --cacert "${T}/tls/tls.crt" \
    --resolve "${DOMAIN}:${HTTPS_GW_PORT}:127.0.0.1" --resolve "${POD}.${DOMAIN}:${HTTPS_GW_PORT}:127.0.0.1" "$@"
}
api() { # method path [json]
  local method="$1" path="$2" body="${3:-}"
  local args=(--request "${method}" --cookie "${jar}" --cookie-jar "${jar}" --header "X-Requested-With: podforge")
  if [ -n "${body}" ]; then args+=(--header "Content-Type: application/json" --data "${body}"); fi
  https "${args[@]}" "https://${DOMAIN}:${HTTPS_GW_PORT}${path}"
}
field() { grep -o "\"$1\":\"[^\"]*\"" | head -n 1 | cut -d'"' -f4; }

[ "$(https -o /dev/null -w '%{http_code}' "https://${DOMAIN}:${HTTPS_GW_PORT}/api/v1/workspaces")" = "401" ] || fail "API must require a session"
[ "$(https -o /dev/null -w '%{http_code}' --request POST --header "Content-Type: application/json" --data '{"token":"wrong-token-0123456789"}' \
  --header "X-Requested-With: podforge" "https://${DOMAIN}:${HTTPS_GW_PORT}/api/v1/session")" = "401" ] || fail "a wrong token must be refused"
api POST /api/v1/session "{\"token\":\"${TOKEN}\"}" | grep '"authenticated":true' >/dev/null || fail "sign-in failed"
grep '__Host-podforge-session' "${jar}" >/dev/null || fail "the session cookie is not the Secure __Host- cookie"
[ "$(https -o /dev/null -w '%{http_code}' --request POST --cookie "${jar}" --header "Content-Type: application/json" --data '{"name":"csrf"}' \
  "https://${DOMAIN}:${HTTPS_GW_PORT}/api/v1/workspaces")" = "403" ] || fail "a state-changing call without the custom header must be refused"
ok "API refuses anonymous calls, wrong tokens and calls without the CSRF header; the session cookie is Secure with the __Host- prefix"

api POST /api/v1/workspaces "{\"name\":\"${WS}\"}" | grep "\"name\":\"${WS}\"" >/dev/null || fail "create workspace failed"
phase=""
for _ in $(seq 1 40); do
  phase="$(api GET "/api/v1/workspaces/${WS}" | field phase)"
  [ "${phase}" = "Running" ] && break
  sleep 0.5
done
[ "${phase}" = "Running" ] || fail "workspace phase is '${phase}'"
ok "workspace created; the (simulated) pod is Running"

ssh-keygen -q -t ed25519 -N '' -C e2e -f "${T}/client/id"
issued="$(api POST /api/v1/certificates "{\"label\":\"e2e\",\"publicKey\":\"$(cat "${T}/client/id.pub")\",\"ttlSeconds\":600,\"workspaces\":[\"${WS}\"]}")"
cert_id="$(echo "${issued}" | field id)"
echo "${issued}" | field certificateText > "${T}/client/id-cert.pub"
[ -n "${cert_id}" ] || fail "issue certificate failed: ${issued}"
ssh-keygen -L -f "${T}/client/id-cert.pub" | grep "podforge-cert-${cert_id}" >/dev/null || fail "certificate does not carry its principal"
ok "certificate ${cert_id} issued by the signer container"
api GET /api/v1/meta | field knownHosts > "${T}/client/known_hosts"
grep -q '^@cert-authority \*\.ssh\.' "${T}/client/known_hosts" || fail "meta did not return the host CA line"

# ---------------------------------------------------------------------------
echo "Dev pod container (${DEVBOX_IMAGE})"
# Write the ConfigMap and Secret the way the kubelet would mount them.
materialise() {
  python3 - "http://127.0.0.1:${KUBE_PORT}" "${NS}" "${WS}" "${T}" <<'PY'
import base64, json, os, sys, urllib.request
base, ns, ws, out = sys.argv[1:5]
def get(kind, name):
    with urllib.request.urlopen(f"{base}/api/v1/namespaces/{ns}/{kind}/{name}") as r:
        return json.load(r)
def put(directory, name, content, mode):
    path = os.path.join(out, directory, name)
    with open(path + ".tmp", "wb") as fh:
        fh.write(content)
    os.chmod(path + ".tmp", mode)
    os.replace(path + ".tmp", path)          # atomic, like the kubelet's symlink swap
trust = get("configmaps", f"ssh-trust.{ws}")["data"]
host = get("secrets", f"ssh-host.{ws}")["data"]
for name, content in trust.items():
    put("trust", name, content.encode(), 0o644)
for name, content in host.items():
    put("hostkey", name, base64.b64decode(content), 0o444)
PY
}
materialise
chmod 777 "${T}/trust" "${T}/home"          # volume directories are world-accessible in a pod
chmod 755 "${T}/hostkey"

docker run -d --name "${P}-devbox" "${HARDENED[@]}" --user 1000:1000 --group-add 5 \
  --tmpfs /run:rw,mode=0777 --tmpfs /tmp:rw,mode=1777 \
  -v "${T}/home:/home/dev" -v "${T}/trust:/etc/podforge/ssh-trust:ro" -v "${T}/hostkey:/etc/podforge/ssh-host:ro" \
  -e PODFORGE_WORKSPACE="${WS}" -e PODFORGE_POD="${POD}" -e PODFORGE_USER=dev -e PODFORGE_BASE_DOMAIN="${DOMAIN}" \
  -e PODFORGE_SSH_PORT=2222 -e PODFORGE_HTTP_PORT=8080 -e PODFORGE_WELCOME=true \
  -p "127.0.0.1:${SSHD_PORT}:2222" -p "127.0.0.1:${WEB_PORT}:8080" \
  "${DEVBOX_IMAGE}" >/dev/null
wait_for "sshd in the dev pod" docker exec "${P}-devbox" /usr/local/bin/podforge-healthcheck
ok "dev pod starts as uid 1000 on a read-only root filesystem; the health check passes"

caps="$(docker exec "${P}-devbox" sh -c 'grep CapEff /proc/1/status' | awk '{print $2}')"
[ "${caps}" = "0000000000000000" ] || fail "dev pod has capabilities: ${caps}"
if docker exec "${P}-devbox" sh -c 'touch /etc/x' >/dev/null 2>&1; then fail "root filesystem is writable"; fi
[ "$(docker exec "${P}-devbox" sh -c 'ls /etc/ssh/ssh_host_* 2>/dev/null | wc -l')" = "0" ] || fail "host keys are baked into the image"
ok "no capabilities, read-only root, and no host keys baked into the image"
wait_for "the welcome page" curl -fsS "http://127.0.0.1:${WEB_PORT}/"
curl -fsS "http://127.0.0.1:${WEB_PORT}/" | grep "${POD} is running" >/dev/null || fail "welcome page content"
ok "welcome page is served on the pod's HTTP port"

# ---------------------------------------------------------------------------
echo "Pod routes through the TLS front (as through the Istio gateway)"
https "https://${POD}.${DOMAIN}:${HTTPS_GW_PORT}/" | grep "${POD} is running" >/dev/null || fail "the pod's page is not reachable under its own host name"
ok "https://${POD}.${DOMAIN} reaches the pod's HTTP port"

# The same ProxyCommand scripts/pf-ssh builds.
proxy="openssl s_client -quiet -connect 127.0.0.1:${GW_PORT} -servername %h -verify_return_error -CAfile '${T}/tls/tls.crt' 2>/dev/null"
pod_ssh() { # host, then ssh args
  local host="$1"; shift
  ssh -F /dev/null -o "ProxyCommand=${proxy}" -o "UserKnownHostsFile=${T}/client/known_hosts" -o GlobalKnownHostsFile=/dev/null \
      -o StrictHostKeyChecking=yes -o IdentitiesOnly=yes -o IdentityAgent=none -o "CertificateFile=${T}/client/id-cert.pub" \
      -i "${T}/client/id" -l dev -o BatchMode=yes -o ConnectTimeout=10 -o LogLevel=ERROR "${host}" "$@"
}
# shellcheck disable=SC2016
got="$(pod_ssh "${POD}.ssh.${DOMAIN}" 'echo "$PODFORGE_POD:$(id -un):$HOME"')" || fail "ssh login failed (docker logs ${P}-devbox)"
[ "${got}" = "${POD}:dev:/home/dev" ] || fail "unexpected session identity: ${got}"
ok "logged in with the issued certificate; the host certificate from the provisioner verified"

pod_ssh "${POD}.ssh.${DOMAIN}" -tt 'tty' 2>/dev/null | grep '^/dev/pts/' >/dev/null || fail "no PTY in the container"
pod_ssh "${POD}.ssh.${DOMAIN}" 'echo persisted > ~/note && test -f ~/.podforge-home && touch /tmp/x' || fail "home or /tmp not writable"
[ "$(cat "${T}/home/note" 2>/dev/null)" = "persisted" ] || fail "home directory is not on the volume"
ok "interactive terminal works; home is on the volume; /tmp is writable"

# scripts/pf-ssh itself, pointed at this gateway instead of a cluster's.
mkdir -p "${T}/state/ssh" "${T}/state/tls"
cp "${T}/client/known_hosts" "${T}/state/ssh/known_hosts"
cp "${T}/tls/tls.crt" "${T}/state/tls/ca.crt"
got="$(PODFORGE_STATE_DIR="${T}/state" SSH_PORT="${GW_PORT}" BASE_DOMAIN="${DOMAIN}" \
  bash "${ROOT}/scripts/pf-ssh" -i "${T}/client/id" "${POD}" -- -F /dev/null -o BatchMode=yes -o IdentityAgent=none hostname)" \
  || fail "scripts/pf-ssh could not connect"
[ -n "${got}" ] || fail "scripts/pf-ssh returned nothing"
ok "scripts/pf-ssh connects through the gateway (remote hostname: ${got})"

if pod_ssh "other-0.ssh.${DOMAIN}" true >/dev/null 2>&1; then fail "a host name without a route connected"; fi
ok "a host name the gateway has no route for is refused"

docker logs "${P}-devbox" 2>&1 | grep "Accepted publickey for dev .* ID podforge:${cert_id}:e2e" >/dev/null || fail "sshd did not log the certificate id"
ok "sshd logged the certificate id of the login"

api DELETE "/api/v1/certificates/${cert_id}" | grep '"revoked":true' >/dev/null || fail "revoke failed"
materialise
if pod_ssh "${POD}.ssh.${DOMAIN}" true >/dev/null 2>&1; then fail "revoked certificate still accepted"; fi
ok "after revoking in the dashboard, the pod refuses the certificate (no restart)"

# ---------------------------------------------------------------------------
echo "scripts/smoke-test.sh, unchanged, against this stack"
# What the script reads from a cluster, answered from this test's files.
cat > "${T}/bin/kind" <<'SH'
#!/usr/bin/env bash
if [ "$1 ${2:-}" = "get clusters" ]; then echo e2e; else echo "kind stand-in: unexpected call: $*" >&2; exit 1; fi
SH
cat > "${T}/bin/kubectl" <<SH
#!/usr/bin/env bash
# Every call must name the cluster's context explicitly.
[ "\$1 \${2:-}" = "--context kind-e2e" ] || { echo "kubectl stand-in: expected --context kind-e2e, got: \$*" >&2; exit 1; }
case "\$*" in
  *"get secret podforge-auth "*"{.data.admin-token}"*) base64 < "${T}/auth/admin-token" | tr -d '\n' ;;
  *"get configmap podforge-ssh-ca-public "*"{.data.host_ca_pub}"*) cat "${T}/client/host_ca.pub" ;;
  *) echo "kubectl stand-in: unexpected call: \$*" >&2; exit 1 ;;
esac
SH
chmod +x "${T}/bin/kind" "${T}/bin/kubectl"
mkdir -p "${T}/state-smoke/tls"
cp "${T}/tls/tls.crt" "${T}/state-smoke/tls/ca.crt"

# A minimal kubelet for the dev pod: keep the mounted ConfigMap and Secret in
# step with the API, and replace the pod when its host key changes (the smoke
# test deletes and re-creates the workspace).
kubelet() {
  local seen="" now
  while :; do
    if materialise 2>/dev/null; then
      now="$(cksum < "${T}/hostkey/ssh_host_ed25519_key")"
      if [ -n "${seen}" ] && [ "${now}" != "${seen}" ]; then
        docker restart --time 2 "${P}-devbox" >/dev/null 2>&1 || true
      fi
      seen="${now}"
    fi
    sleep 0.5
  done
}
kubelet &
PIDS+=("$!")

if ! PATH="${T}/bin:${PATH}" PODFORGE_STATE_DIR="${T}/state-smoke" CLUSTER_NAME=e2e BASE_DOMAIN="${DOMAIN}" \
     HTTPS_PORT="${HTTPS_GW_PORT}" SSH_PORT="${GW_PORT}" bash "${ROOT}/scripts/smoke-test.sh" > "${T}/smoke.log" 2>&1; then
  sed 's/^/    /' "${T}/smoke.log" >&2
  fail "scripts/smoke-test.sh failed against this stack"
fi
sed 's/^/      /' "${T}/smoke.log"
checks="$(grep -c '^    ok ' "${T}/smoke.log" || true)"
grep '@cert-authority' "${T}/state-smoke/ssh/known_hosts" >/dev/null || fail "pf-ssh did not build known_hosts from the published host CA key"
ok "scripts/smoke-test.sh passes (${checks} checks of its own), with known_hosts built from the published host CA key"

echo
echo "passed: ${pass}"
