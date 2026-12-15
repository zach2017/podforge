#!/usr/bin/env bash
# End-to-end test of the two bootstrap jobs of platform/services, without a
# Kubernetes cluster.
#
# It runs the "bootstrap" program from the real signer image the way the
# charts run it as a job (non-root, read-only root filesystem, no
# capabilities, a service account volume, memory-backed /tmp) against an
# in-memory stand-in for the Kubernetes API behind TLS:
#
#   bootstrap secrets      SSH certificate authorities, admin token
#   bootstrap gateway-tls  the gateway's CA and certificate
#
# and then starts the cert-signer from the keys the first job made, which is
# what the control pod does next.
#
# What it cannot cover is the cluster itself: Helm running the job as a
# hook, the kubelet, and RBAC (hack/validate.py compares the jobs' Roles with
# the API calls they make).
#
# Needs: docker or podman, go, curl, openssl, ssh-keygen, python3.
#   IMAGE=localhost/podforge-signer:<tag> hack/e2e-bootstrap.sh
#   CONTAINER_TOOL=podman IMAGE=... hack/e2e-bootstrap.sh
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
IMAGE="${IMAGE:-}"
[ -n "${IMAGE}" ] || { echo "set IMAGE to the signer image, for example IMAGE=localhost/podforge-signer:\$(cat .podforge/el9-image-tag)" >&2; exit 2; }
tool="${CONTAINER_TOOL:-}"
if [ -z "${tool}" ]; then
  if command -v docker >/dev/null 2>&1 && docker info >/dev/null 2>&1; then tool=docker; else tool=podman; fi
fi
for bin in "${tool}" go curl openssl ssh-keygen python3; do
  command -v "${bin}" >/dev/null || { echo "missing: ${bin}" >&2; exit 2; }
done
"${tool}" image inspect "${IMAGE}" >/dev/null 2>&1 || { echo "image ${IMAGE} not found; build it first (platform/images/build.sh)" >&2; exit 2; }

KUBE_PORT=18300; TLS_PORT=18343
API_HOST="kubernetes.test"          # a name, so that the client sends it during the TLS handshake
DOMAIN="pf.example.test"
P="pf-boot"

T="$(mktemp -d)"
chmod 755 "${T}"
PIDS=()
cleanup() {
  local code=$?
  "${tool}" rm -f "${P}-signer" >/dev/null 2>&1 || true
  "${tool}" volume rm -f "${P}-socket" >/dev/null 2>&1 || true
  for pid in "${PIDS[@]:-}"; do
    if [ -n "${pid}" ]; then kill "${pid}" 2>/dev/null || true; fi
  done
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
api() { curl -fsS "http://127.0.0.1:${KUBE_PORT}$1"; }
# field of a Secret (base64-decoded) or ConfigMap: object kind, namespace, name, key
data() {
  api "/api/v1/namespaces/$2/$1/$3" | python3 -c '
import base64, json, sys
obj = json.load(sys.stdin); v = obj["data"][sys.argv[2]]
sys.stdout.write(base64.b64decode(v).decode() if sys.argv[1] == "secrets" else v)' "$1" "$4"
}
meta() { # object kind, namespace, name, python expression on the object
  api "/api/v1/namespaces/$2/$1/$3" | python3 -c 'import json, sys; o = json.load(sys.stdin); print(eval(sys.argv[1]))' "$4"
}

mkdir -p "${T}"/{tls,sa-system,sa-ingress,sa-edge,ca,work}

# ---------------------------------------------------------------------------
echo "Stand-in Kubernetes API, behind TLS"
(cd "${ROOT}/src" && go build -o "${T}/devstack" ./cmd/devstack)
"${T}/devstack" --only-kube --kube-listen "127.0.0.1:${KUBE_PORT}" > "${T}/kube.log" 2>&1 &
PIDS+=("$!")
wait_for "the stand-in API" curl -fsS "http://127.0.0.1:${KUBE_PORT}/version"
# The API server's certificate; the job gets it as ca.crt of its service
# account volume, the way a pod gets the cluster's CA.
openssl req -x509 -newkey rsa:2048 -nodes -days 2 -keyout "${T}/tls/api.key" -out "${T}/tls/api.crt" \
  -subj "/CN=${API_HOST}" -addext "subjectAltName=DNS:${API_HOST}" >/dev/null 2>&1
python3 "${ROOT}/hack/sni-gateway.py" --listen "127.0.0.1:${TLS_PORT}" --cert "${T}/tls/api.crt" --key "${T}/tls/api.key" \
  --route "${API_HOST}=127.0.0.1:${KUBE_PORT}" > "${T}/front.log" 2>&1 &
PIDS+=("$!")
wait_for "the TLS front" grep -q listening "${T}/front.log"
for sa in system:podforge-system ingress:istio-ingress edge:edge; do
  dir="${T}/sa-${sa%%:*}"
  cp "${T}/tls/api.crt" "${dir}/ca.crt"
  printf 'e2e-service-account-token' > "${dir}/token"
  printf '%s' "${sa##*:}" > "${dir}/namespace"
  chmod 755 "${dir}"; chmod 444 "${dir}"/*
done
ok "the API answers over TLS"

# job SA_DIR ARGS...: one run of the bootstrap program, as the job's pod runs it.
job() {
  local sa="$1"; shift
  "${tool}" run --rm --read-only --cap-drop ALL --security-opt no-new-privileges \
    --user 65532:65532 --network host --add-host "${API_HOST}:127.0.0.1" \
    --tmpfs /tmp:rw,mode=1777,size=8m \
    -v "${T}/${sa}:/var/run/secrets/kubernetes.io/serviceaccount:ro" \
    -e "KUBERNETES_SERVICE_HOST=${API_HOST}" -e "KUBERNETES_SERVICE_PORT=${TLS_PORT}" \
    --entrypoint /usr/local/bin/bootstrap "${IMAGE}" "$@"
}

# ---------------------------------------------------------------------------
echo "bootstrap secrets (${IMAGE})"
secrets_args=(secrets --ssh-ca-secret=podforge-ssh-ca --ssh-ca-configmap=podforge-ssh-ca-public --auth-secret=podforge-auth "--comment=(${DOMAIN})")
job sa-system "${secrets_args[@]}" > "${T}/job1.log" 2>&1 || { cat "${T}/job1.log" >&2; fail "the job failed"; }
ok "the job runs as uid 65532 on a read-only root filesystem without capabilities, and succeeds"
for key in user_ca host_ca; do
  ( umask 077; data secrets podforge-system podforge-ssh-ca "${key}" > "${T}/ca/${key}" )
  ssh-keygen -y -f "${T}/ca/${key}" > "${T}/ca/${key}.pub" 2>/dev/null || fail "${key} in the Secret is not a private key OpenSSH can read"
  published="$(data configmaps podforge-system podforge-ssh-ca-public "${key}_pub")"
  [ "$(cut -d' ' -f1,2 < "${T}/ca/${key}.pub")" = "$(printf '%s' "${published}" | cut -d' ' -f1,2)" ] \
    || fail "${key}_pub in the ConfigMap is not the public half of ${key} in the Secret"
  case "${published}" in
    "ssh-ed25519 "*"(${DOMAIN})"*) ;;
    *) fail "unexpected published key: ${published}" ;;
  esac
done
ok "Secret podforge-ssh-ca holds two Ed25519 keys; ConfigMap podforge-ssh-ca-public holds their public halves, with the domain in the comment"
token="$(data secrets podforge-system podforge-auth admin-token)"
session="$(data secrets podforge-system podforge-auth session-key)"
if [[ "${token}" =~ ^[0-9a-f]{48}$ ]] && [ "${#session}" -ge 32 ] && [ "${token}" != "${session}" ]; then
  ok "Secret podforge-auth holds a 48-character admin token and a session key"
else
  fail "unexpected auth secret (token ${#token} characters, session key ${#session})"
fi
if grep -F -e "${token}" -e "${session}" "${T}/job1.log" >/dev/null || grep -F 'PRIVATE KEY' "${T}/job1.log" >/dev/null; then
  fail "the job's log contains a secret"
fi
ok "the job's log contains neither the token nor a key"
before="$(meta secrets podforge-system podforge-ssh-ca 'o["metadata"]["resourceVersion"]') $(meta secrets podforge-system podforge-auth 'o["metadata"]["resourceVersion"]') $(meta configmaps podforge-system podforge-ssh-ca-public 'o["metadata"]["resourceVersion"]')"
job sa-system "${secrets_args[@]}" > "${T}/job2.log" 2>&1 || { cat "${T}/job2.log" >&2; fail "the second run failed"; }
after="$(meta secrets podforge-system podforge-ssh-ca 'o["metadata"]["resourceVersion"]') $(meta secrets podforge-system podforge-auth 'o["metadata"]["resourceVersion"]') $(meta configmaps podforge-system podforge-ssh-ca-public 'o["metadata"]["resourceVersion"]')"
[ "${before}" = "${after}" ] || fail "a second run changed something (${before} -> ${after})"
ok "a second run (the next helm upgrade) changes nothing: same keys, same token"

# ---------------------------------------------------------------------------
echo "bootstrap gateway-tls"
tls_args=(gateway-tls "--domain=${DOMAIN}" --secret=podforge-gateway-tls --ca-secret=podforge-gateway-ca --ca-configmap=podforge-gateway-ca --validity=9528h --renew-before=720h)
job sa-ingress "${tls_args[@]}" > "${T}/job3.log" 2>&1 || { cat "${T}/job3.log" >&2; fail "the job failed"; }
data secrets istio-ingress podforge-gateway-tls tls.crt > "${T}/work/tls.crt"
( umask 077; data secrets istio-ingress podforge-gateway-tls tls.key > "${T}/work/tls.key" )
data configmaps istio-ingress podforge-gateway-ca ca.crt > "${T}/work/ca.crt"
[ "$(meta secrets istio-ingress podforge-gateway-tls 'o["type"]')" = "kubernetes.io/tls" ] || fail "the Secret is not of type kubernetes.io/tls"
openssl verify -x509_strict -CAfile "${T}/work/ca.crt" "${T}/work/tls.crt" >/dev/null 2>&1 \
  || fail "the certificate does not verify against the published CA certificate"
ok "Secret podforge-gateway-tls holds a certificate that verifies against the CA certificate published in the ConfigMap"
names="$(openssl x509 -in "${T}/work/tls.crt" -noout -ext subjectAltName | tr -d ' \n')"
case "${names}" in
  *"DNS:${DOMAIN},DNS:*.${DOMAIN},DNS:*.ssh.${DOMAIN}"*) ok "it is valid for ${DOMAIN}, *.${DOMAIN} and *.ssh.${DOMAIN}" ;;
  *) fail "unexpected names: ${names}" ;;
esac
openssl x509 -in "${T}/work/ca.crt" -noout -text | grep -A2 'Name Constraints: critical' | grep "DNS:${DOMAIN}" >/dev/null \
  || fail "the CA has no critical name constraint for ${DOMAIN}"
ok "the CA can only sign names under ${DOMAIN} (critical name constraint)"
# The key belongs to the certificate: a TLS server started from the two is
# accepted by a client that trusts the CA.
openssl s_server -accept "127.0.0.1:18344" -cert "${T}/work/tls.crt" -key "${T}/work/tls.key" -www > "${T}/s_server.log" 2>&1 &
PIDS+=("$!")
served=""
for _ in $(seq 1 20); do
  # (--noproxy: the name is made up and the server is on this machine.)
  if curl -fsS --noproxy '*' --max-time 5 --cacert "${T}/work/ca.crt" --connect-to "dash.${DOMAIN}:443:127.0.0.1:18344" "https://dash.${DOMAIN}/" >/dev/null 2>&1; then served=yes; break; fi
  sleep 0.25
done
[ -n "${served}" ] || fail "a server using the Secret's certificate and key is not accepted by a client that trusts the CA"
ok "a TLS server using the Secret is accepted by curl with the CA certificate, for a name under the wildcard"
before="$(openssl x509 -in "${T}/work/tls.crt" -noout -serial)"
job sa-ingress "${tls_args[@]}" > "${T}/job4.log" 2>&1 || { cat "${T}/job4.log" >&2; fail "the second run failed"; }
[ "$(data secrets istio-ingress podforge-gateway-tls tls.crt | openssl x509 -noout -serial)" = "${before}" ] || fail "a second run issued a new certificate"
ok "a second run keeps the certificate"

# A Secret that somebody else put there is not overwritten.
curl -fsS -X POST -H 'Content-Type: application/json' "http://127.0.0.1:${KUBE_PORT}/api/v1/namespaces/edge/secrets" \
  -d '{"apiVersion":"v1","kind":"Secret","metadata":{"name":"podforge-gateway-tls","namespace":"edge"},"type":"kubernetes.io/tls","data":{"tls.crt":"eA==","tls.key":"eA=="}}' >/dev/null
if job sa-edge "${tls_args[@]}" > "${T}/job5.log" 2>&1; then
  fail "the job overwrote, or ignored, a Secret it did not create"
fi
[ "$(data secrets edge podforge-gateway-tls tls.crt)" = "x" ] || fail "the foreign Secret was changed"
grep -F 'podforge-gateway-tls' "${T}/job5.log" >/dev/null || fail "the job did not say which Secret is in the way"
ok "a certificate Secret that the job did not create is left alone, and the job fails saying so"

# ---------------------------------------------------------------------------
echo "cert-signer, started from the keys the job made"
chmod 755 "${T}/ca"; rm -f "${T}"/ca/*.pub; chmod 444 "${T}"/ca/*
# Two memory-backed directories the unprivileged signer can write to (in the
# pod: emptyDir volumes, made writable through fsGroup). Docker's tmpfs
# mounts take an owner; Podman's do not, so there they are world-writable.
if [ "${tool}" = "docker" ]; then
  docker volume create --driver local --opt type=tmpfs --opt device=tmpfs --opt o=uid=65532,gid=65532,mode=0770 "${P}-socket" >/dev/null
  scratch=(-v "${P}-socket:/run/podforge-signer" --tmpfs "/var/lib/podforge-signer:rw,mode=0700,uid=65532,gid=65532")
else
  scratch=(--tmpfs "/run/podforge-signer:rw,mode=1777" --tmpfs "/var/lib/podforge-signer:rw,mode=1777")
fi
"${tool}" run -d --name "${P}-signer" --read-only --cap-drop ALL --security-opt no-new-privileges --user 65532:65532 --network none \
  -v "${T}/ca:/etc/podforge/ssh-ca:ro" "${scratch[@]}" \
  "${IMAGE}" --max-user-ttl=168h --max-host-ttl=8760h >/dev/null
wait_for "the signer" "${tool}" exec "${P}-signer" /usr/local/bin/signer --healthcheck
ok "the cert-signer loads the two CA keys from the Secret and its probe passes"

printf '\npassed: %d\n' "${pass}"
