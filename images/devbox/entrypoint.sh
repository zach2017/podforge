#!/usr/bin/env bash
# podforge-entrypoint: start a dev pod.
#
# Runs as the unprivileged workspace user (never root) on a read-only root
# filesystem. Everything it writes goes to the home volume or to the tmpfs
# mounted at /run.
#
# Contract with the provisioner (override with the environment variables
# below when building your own image):
#   /etc/podforge/ssh-trust/user_ca.pub            CA that signs client certificates
#   /etc/podforge/ssh-trust/authorized_principals  certificates allowed into this workspace
#   /etc/podforge/ssh-host/ssh_host_ed25519_key*   host key and its host certificate
set -euo pipefail

SSH_PORT="${PODFORGE_SSH_PORT:-2222}"
HTTP_PORT="${PODFORGE_HTTP_PORT:-8080}"
TRUST_DIR="${PODFORGE_TRUST_DIR:-/etc/podforge/ssh-trust}"
HOST_KEY_DIR="${PODFORGE_HOST_KEY_DIR:-/etc/podforge/ssh-host}"
RUN_DIR="${PODFORGE_RUN_DIR:-/run/podforge}"
SSHD_CONFIG="${PODFORGE_SSHD_CONFIG:-/etc/podforge/sshd_config}"
WELCOME_TEMPLATE="${PODFORGE_WELCOME_TEMPLATE:-/opt/podforge/welcome.html}"
SSHD_BIN="${PODFORGE_SSHD_BIN:-/usr/sbin/sshd}"

log() { printf '%s podforge-entrypoint: %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }

[ "$(id -u)" -ne 0 ] || die "refusing to run as root; run as the workspace user (runAsUser)"
USER_NAME="$(id -un 2>/dev/null)" || die "uid $(id -u) has no passwd entry; sshd cannot log anyone in"
if [ -n "${PODFORGE_USER:-}" ] && [ "${PODFORGE_USER}" != "${USER_NAME}" ]; then
  die "the pod runs as '${USER_NAME}' but the provisioner expects user '${PODFORGE_USER}'"
fi
HOME_DIR="$(getent passwd "${USER_NAME}" | cut -d: -f6)"
if [ -z "${HOME_DIR}" ] || [ ! -d "${HOME_DIR}" ]; then
  die "home directory of ${USER_NAME} is missing"
fi
[ -w "${HOME_DIR}" ] || die "${HOME_DIR} is not writable by ${USER_NAME}; check the volume's fsGroup/permissions"
export HOME="${HOME_DIR}"

umask 077
mkdir -p "${RUN_DIR}/ssh"
chmod 700 "${RUN_DIR}" "${RUN_DIR}/ssh"

# --- home directory -----------------------------------------------------------
# A new volume is empty: give it the usual dot files once.
if [ ! -e "${HOME_DIR}/.podforge-home" ]; then
  log "initialising home directory ${HOME_DIR}"
  cp -a --no-clobber /etc/skel/. "${HOME_DIR}/" 2>/dev/null || true
  : > "${HOME_DIR}/.podforge-home"
fi
mkdir -p "${HOME_DIR}/.ssh"
chmod 700 "${HOME_DIR}/.ssh"

# --- host key -----------------------------------------------------------------
# sshd wants a private key only it can read, so copy it from the Secret
# volume into the private tmpfs directory.
HOST_KEY="${RUN_DIR}/ssh/ssh_host_ed25519_key"
SSHD_OPTS=()
if [ -s "${HOST_KEY_DIR}/ssh_host_ed25519_key" ]; then
  install -m 600 "${HOST_KEY_DIR}/ssh_host_ed25519_key" "${HOST_KEY}"
  if [ -s "${HOST_KEY_DIR}/ssh_host_ed25519_key-cert.pub" ]; then
    install -m 644 "${HOST_KEY_DIR}/ssh_host_ed25519_key-cert.pub" "${HOST_KEY}-cert.pub"
    SSHD_OPTS+=(-o "HostCertificate=${HOST_KEY}-cert.pub")
  else
    log "WARNING: no host certificate mounted; clients cannot verify this host through the CA"
  fi
else
  log "WARNING: no host key mounted at ${HOST_KEY_DIR}; generating a temporary one (clients will not be able to verify it)"
  rm -f "${HOST_KEY}" "${HOST_KEY}.pub"
  ssh-keygen -q -t ed25519 -N '' -C "ephemeral@$(hostname)" -f "${HOST_KEY}"
fi

# --- trust --------------------------------------------------------------------
[ -s "${TRUST_DIR}/user_ca.pub" ] || die "${TRUST_DIR}/user_ca.pub is missing: without the user CA nobody can log in"
[ -e "${TRUST_DIR}/authorized_principals" ] || die "${TRUST_DIR}/authorized_principals is missing"

# --- environment for SSH sessions ---------------------------------------------
# sshd starts every session with a clean environment. SetEnv passes on the few
# variables that are useful inside the workspace, for interactive logins and
# for `ssh host command` alike.
session_env=()
for name in PODFORGE_WORKSPACE PODFORGE_POD PODFORGE_BASE_DOMAIN PODFORGE_HTTP_PORT \
            HTTP_PROXY HTTPS_PROXY NO_PROXY http_proxy https_proxy no_proxy TZ; do
  value="${!name:-}"
  [ -n "${value}" ] || continue
  case "${value}" in
    *[[:space:]\"\'\\]*) log "WARNING: ${name} is not passed to SSH sessions (it contains whitespace or quotes)" ;;
    *) session_env+=("${name}=${value}") ;;
  esac
done
if [ "${#session_env[@]}" -gt 0 ]; then
  SSHD_OPTS+=(-o "SetEnv=${session_env[*]}")
fi

# --- welcome page ---------------------------------------------------------------
# Something to look at on https://<pod>.<domain> until you start your own
# service on the HTTP port: `podforge-welcome stop` frees the port.
if [ "${PODFORGE_WELCOME:-true}" = "true" ] && [ -r "${WELCOME_TEMPLATE}" ] && command -v python3 >/dev/null 2>&1; then
  mkdir -p "${RUN_DIR}/www"
  chmod 755 "${RUN_DIR}/www"
  sed -e "s/@POD@/${PODFORGE_POD:-$(hostname)}/g" \
      -e "s/@WORKSPACE@/${PODFORGE_WORKSPACE:-standalone}/g" \
      -e "s/@HTTP_PORT@/${HTTP_PORT}/g" \
      "${WELCOME_TEMPLATE}" > "${RUN_DIR}/www/index.html"
  chmod 644 "${RUN_DIR}/www/index.html"
  python3 -m http.server "${HTTP_PORT}" --bind 0.0.0.0 --directory "${RUN_DIR}/www" >/dev/null 2>&1 &
  echo "$!" > "${RUN_DIR}/welcome.pid"
  log "welcome page on port ${HTTP_PORT} (pid $!)"
fi

# --- sshd -----------------------------------------------------------------------
SSHD_OPTS+=(
  -f "${SSHD_CONFIG}"
  -p "${SSH_PORT}"
  -o "HostKey=${HOST_KEY}"
  -o "PidFile=${RUN_DIR}/ssh/sshd.pid"
  -o "TrustedUserCAKeys=${TRUST_DIR}/user_ca.pub"
  -o "AuthorizedPrincipalsFile=${TRUST_DIR}/authorized_principals"
  -o "AllowUsers=${USER_NAME}"
)
"${SSHD_BIN}" -t "${SSHD_OPTS[@]}" || die "sshd configuration test failed"
log "starting sshd on port ${SSH_PORT} for user ${USER_NAME} (certificate logins only)"
# -D: stay in the foreground (tini is PID 1 and forwards signals); -e: log to stderr.
exec "${SSHD_BIN}" -D -e "${SSHD_OPTS[@]}"
