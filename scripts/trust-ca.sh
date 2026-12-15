#!/usr/bin/env bash
# Explain how to make this machine trust the gateway's own CA, so the
# browser shows the dashboard without a certificate warning.
#
# The commands are printed, not run: changing a system trust store needs
# administrator rights and should be your decision. The built-in CA is limited
# (name constraints) to certificates for BASE_DOMAIN and its sub-domains.
#
# The CA's certificate is on this machine if deploy/20-secrets.sh made the
# CA here; an installation by platform/services made it inside the cluster,
# and a copy of its certificate is fetched from there with kubectl.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

need openssl
if [ "${GATEWAY_TLS}" = "existing" ]; then
  die "GATEWAY_TLS=existing: the gateway uses a certificate you manage, so there is no local CA to trust"
fi
fetch_gateway_ca
ca="$(gateway_ca_file)" \
  || die "no certificate of the gateway's CA: it is neither on this machine (${STATE_DIR}/tls/ca.crt; run deploy/20-secrets.sh, make secrets) nor published in the cluster (ConfigMap ${INGRESS_NAMESPACE}/podforge-gateway-ca; run platform/services/40-gateway-tls/install.sh)"

# A certificate made with mkcert is trusted through mkcert's own installer.
if openssl x509 -in "${ca}" -noout -subject 2>/dev/null | grep -i 'mkcert' >/dev/null; then
  cat <<MSG
The gateway certificate was issued by mkcert's CA ($(mkcert -CAROOT 2>/dev/null || echo "see: mkcert -CAROOT")).
Make this machine and its browsers trust it with:
  mkcert -install
and undo that later with:
  mkcert -uninstall
MSG
  exit 0
fi

# The name the certificate has in a trust store.
ca_name="$(openssl x509 -in "${ca}" -noout -subject -nameopt multiline 2>/dev/null | sed -n 's/^ *commonName *= *//p')"
ca_name="${ca_name:-the podforge local CA}"

cat <<MSG
CA certificate: ${ca}
$(openssl x509 -in "${ca}" -noout -subject -enddate -fingerprint -sha256 2>/dev/null | sed 's/^/  /')

macOS (system keychain; Safari, Chrome, curl):
  sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain "${ca}"

Debian / Ubuntu (system store; curl, most CLIs):
  sudo cp "${ca}" /usr/local/share/ca-certificates/podforge-local-ca.crt
  sudo update-ca-certificates

Fedora / RHEL:
  sudo cp "${ca}" /etc/pki/ca-trust/source/anchors/podforge-local-ca.crt
  sudo update-ca-trust

Windows (PowerShell as administrator):
  Import-Certificate -FilePath "${ca}" -CertStoreLocation Cert:\\LocalMachine\\Root

Firefox and Chrome on Linux keep their own stores:
  Firefox: Settings > Privacy & Security > Certificates > View Certificates > Authorities > Import
  Chrome:  chrome://certificate-manager > Local certificates > Custom > Trusted Certificates > Import

To stop trusting it later, remove "${ca_name}" from the same store.
MSG
