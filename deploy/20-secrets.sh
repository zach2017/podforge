#!/usr/bin/env bash
# Create the namespaces and the three secrets podforge needs. Existing
# secrets are never overwritten, so re-running this is safe.
#
#   podforge-gateway-tls    (istio-ingress)    TLS certificate of the gateway
#                                              (GATEWAY_TLS=existing: yours, left alone)
#   podforge-ssh-ca         (podforge-system)  SSH user CA and host CA keys
#   podforge-ssh-ca-public  (podforge-system)  ConfigMap: their public halves
#   podforge-auth           (podforge-system)  dashboard admin token, session key
#
# Secret values are handed to kubectl in files, never as command-line
# arguments (which other users of this machine could read from the process
# list).
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/lib.sh"
require_cluster
need openssl ssh-keygen

umask 077
mkdir -p "${STATE_DIR}/tls" "${STATE_DIR}/ssh"

step "Namespaces"
ensure_namespace "${SYSTEM_NAMESPACE}" restricted
ensure_namespace "${INGRESS_NAMESPACE}"
info "${SYSTEM_NAMESPACE} (Pod Security: restricted), ${INGRESS_NAMESPACE}"

# ---------------------------------------------------------------------------
# Gateway TLS certificate
# ---------------------------------------------------------------------------
# The certificate must cover the dashboard, every pod's web address and every
# pod's SSH address.
tls_dir="${STATE_DIR}/tls"
sans=("${BASE_DOMAIN}" "*.${BASE_DOMAIN}" "*.ssh.${BASE_DOMAIN}")

cert_is_current() {
  [ -s "${tls_dir}/tls.crt" ] && [ -s "${tls_dir}/tls.key" ] && [ -s "${tls_dir}/ca.crt" ] || return 1
  # Valid for at least 30 more days ...
  openssl x509 -in "${tls_dir}/tls.crt" -noout -checkend 2592000 >/dev/null 2>&1 || return 1
  # ... and issued for the current BASE_DOMAIN.
  openssl x509 -in "${tls_dir}/tls.crt" -noout -text 2>/dev/null | grep "DNS:\*.ssh.${BASE_DOMAIN}" >/dev/null || return 1
}

make_cert_openssl() {
  local cnf="${tls_dir}/openssl.cnf"
  cat > "${cnf}" <<CNF
[req]
distinguished_name = dn
prompt = no

[dn]
CN = podforge local CA (${BASE_DOMAIN})

[v3_ca]
basicConstraints = critical, CA:TRUE, pathlen:0
keyUsage = critical, keyCertSign, cRLSign
subjectKeyIdentifier = hash
# This CA can only vouch for names under ${BASE_DOMAIN}. If you add it to
# your trust store and its key ever leaks, it still cannot impersonate any
# other site.
nameConstraints = critical, permitted;DNS:${BASE_DOMAIN}

[v3_leaf]
basicConstraints = critical, CA:FALSE
keyUsage = critical, digitalSignature
extendedKeyUsage = serverAuth
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid
subjectAltName = DNS:${sans[0]}, DNS:${sans[1]}, DNS:${sans[2]}
CNF
  if [ ! -s "${tls_dir}/ca.key" ] || [ ! -s "${tls_dir}/ca.crt" ] \
     || ! openssl x509 -in "${tls_dir}/ca.crt" -noout -checkend 31536000 >/dev/null 2>&1 \
     || ! openssl x509 -in "${tls_dir}/ca.crt" -noout -text | grep "DNS:${BASE_DOMAIN}" >/dev/null; then
    info "creating a local certificate authority for ${BASE_DOMAIN}"
    openssl ecparam -name prime256v1 -genkey -noout -out "${tls_dir}/ca.key"
    openssl req -x509 -new -key "${tls_dir}/ca.key" -sha256 -days 3650 \
      -config "${cnf}" -extensions v3_ca -out "${tls_dir}/ca.crt"
  fi
  openssl ecparam -name prime256v1 -genkey -noout -out "${tls_dir}/tls.key"
  openssl req -new -key "${tls_dir}/tls.key" -subj "/CN=${BASE_DOMAIN}" -config "${cnf}" -out "${tls_dir}/tls.csr"
  # 397 days: the longest lifetime browsers accept for a server certificate.
  openssl x509 -req -in "${tls_dir}/tls.csr" -sha256 -days 397 \
    -CA "${tls_dir}/ca.crt" -CAkey "${tls_dir}/ca.key" -CAcreateserial \
    -extfile "${cnf}" -extensions v3_leaf -out "${tls_dir}/tls.crt" 2>/dev/null
  rm -f "${tls_dir}/tls.csr"
  openssl verify -CAfile "${tls_dir}/ca.crt" "${tls_dir}/tls.crt" >/dev/null \
    || die "the generated certificate does not verify against its CA"
}

make_cert_mkcert() {
  info "using mkcert (run 'mkcert -install' once if your browser does not trust it yet)"
  mkcert -cert-file "${tls_dir}/tls.crt" -key-file "${tls_dir}/tls.key" "${sans[@]}" >/dev/null 2>&1
  cp "$(mkcert -CAROOT)/rootCA.pem" "${tls_dir}/ca.crt"
}

step "Gateway TLS certificate"
if [ "${GATEWAY_TLS}" = "existing" ]; then
  # A certificate you manage, for example one that cert-manager issues.
  k -n "${INGRESS_NAMESPACE}" get secret "${TLS_SECRET}" >/dev/null 2>&1 \
    || die "GATEWAY_TLS=existing, but there is no secret ${INGRESS_NAMESPACE}/${TLS_SECRET}. Create it as a kubernetes.io/tls secret with a certificate for: ${sans[*]}"
  info "using your secret ${INGRESS_NAMESPACE}/${TLS_SECRET}; it has to cover ${sans[*]}"
else
  if cert_is_current; then
    info "certificate in ${tls_dir} is current"
  else
    if [ "${USE_MKCERT}" != "no" ] && command -v mkcert >/dev/null 2>&1; then
      make_cert_mkcert
    else
      make_cert_openssl
    fi
    info "issued for ${sans[*]}"
  fi
  k -n "${INGRESS_NAMESPACE}" create secret tls "${TLS_SECRET}" \
    --cert="${tls_dir}/tls.crt" --key="${tls_dir}/tls.key" --dry-run=client -o yaml \
    | k -n "${INGRESS_NAMESPACE}" apply -f - >/dev/null
  info "secret ${INGRESS_NAMESPACE}/${TLS_SECRET} applied"
fi

# ---------------------------------------------------------------------------
# SSH certificate authorities
# ---------------------------------------------------------------------------
# Two separate keys: one signs client certificates, the other signs the pods'
# host certificates, so neither kind of certificate can stand in for the other.
step "SSH certificate authorities"
secret_tmp="$(mktemp -d)"
trap 'rm -rf "${secret_tmp}"' EXIT

# Clients need the CAs' public keys (scripts/pf-ssh builds its known_hosts
# line from the host CA's). They are published in a ConfigMap so that nothing
# outside the signer ever has to read the private keys.
publish_ca_public_keys() { # directory with user_ca.pub and host_ca.pub
  k -n "${SYSTEM_NAMESPACE}" create configmap "${SSH_CA_PUBLIC}" \
    --from-file=user_ca_pub="$1/user_ca.pub" --from-file=host_ca_pub="$1/host_ca.pub" \
    --dry-run=client -o yaml | k -n "${SYSTEM_NAMESPACE}" apply -f - >/dev/null
  # A known_hosts line cached for an earlier CA would make ssh reject the pods.
  rm -f "${STATE_DIR}/ssh/known_hosts"
}

if k -n "${SYSTEM_NAMESPACE}" get secret "${SSH_CA_SECRET}" >/dev/null 2>&1; then
  info "secret ${SYSTEM_NAMESPACE}/${SSH_CA_SECRET} already exists (kept)"
  if ! k -n "${SYSTEM_NAMESPACE}" get configmap "${SSH_CA_PUBLIC}" >/dev/null 2>&1; then
    # A CA secret that was not created by this script (or a deleted
    # ConfigMap): derive the public keys once.
    for name in user_ca host_ca; do
      k -n "${SYSTEM_NAMESPACE}" get secret "${SSH_CA_SECRET}" -o "jsonpath={.data.${name}}" \
        | base64 --decode > "${secret_tmp}/${name}"
      ssh-keygen -y -f "${secret_tmp}/${name}" > "${secret_tmp}/${name}.pub" \
        || die "secret ${SYSTEM_NAMESPACE}/${SSH_CA_SECRET} has no usable OpenSSH private key under '${name}'"
      rm -f "${secret_tmp:?}/${name}"
    done
    publish_ca_public_keys "${secret_tmp}"
    info "published the public keys in configmap ${SYSTEM_NAMESPACE}/${SSH_CA_PUBLIC}"
  fi
else
  ssh-keygen -q -t ed25519 -N '' -C "podforge user CA (${BASE_DOMAIN})" -f "${secret_tmp}/user_ca"
  ssh-keygen -q -t ed25519 -N '' -C "podforge host CA (${BASE_DOMAIN})" -f "${secret_tmp}/host_ca"
  k -n "${SYSTEM_NAMESPACE}" create secret generic "${SSH_CA_SECRET}" \
    --from-file=user_ca="${secret_tmp}/user_ca" --from-file=host_ca="${secret_tmp}/host_ca" >/dev/null
  # From here on the private keys exist only in the cluster.
  rm -f "${secret_tmp}/user_ca" "${secret_tmp}/host_ca"
  publish_ca_public_keys "${secret_tmp}"
  info "created ${SYSTEM_NAMESPACE}/${SSH_CA_SECRET}; the private keys were not kept on this machine"
  info "public keys: configmap ${SYSTEM_NAMESPACE}/${SSH_CA_PUBLIC}"
fi

# ---------------------------------------------------------------------------
# Dashboard login
# ---------------------------------------------------------------------------
step "Dashboard admin token"
if k -n "${SYSTEM_NAMESPACE}" get secret "${AUTH_SECRET}" >/dev/null 2>&1; then
  info "secret ${SYSTEM_NAMESPACE}/${AUTH_SECRET} already exists (kept)"
else
  openssl rand -hex 24 | tr -d '\n' > "${secret_tmp}/admin-token"
  openssl rand -base64 48 | tr -d '\n' > "${secret_tmp}/session-key"
  k -n "${SYSTEM_NAMESPACE}" create secret generic "${AUTH_SECRET}" \
    --from-file=admin-token="${secret_tmp}/admin-token" \
    --from-file=session-key="${secret_tmp}/session-key" >/dev/null
  info "created ${SYSTEM_NAMESPACE}/${AUTH_SECRET}; show the token with: scripts/token.sh (make token)"
fi
