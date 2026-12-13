#!/usr/bin/env bash
# Exercise the dev pod's entrypoint and sshd_config with the real OpenSSH
# binaries, outside a container.
#
# It builds a throw-away user CA and host CA, lays the trust files out the way
# Kubernetes mounts them (world-accessible directory, group-readable host key),
# starts images/devbox/entrypoint.sh as an unprivileged user and then checks
# that
#   * a certificate with an authorised principal gets a shell and a PTY,
#   * the client verifies the server through the host CA (no trust-on-first-use),
#   * everything else is refused: bare keys, unknown principals, a foreign CA,
#     expired certificates, and a principal removed while sshd is running.
#
# Needs: sshd, ssh, ssh-keygen, python3. When run as root it drops to
# $TEST_USER (default: dev), which must exist.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
TEST_USER="${TEST_USER:-dev}"
PORT="${PORT:-22622}"
HTTP_PORT="${HTTP_PORT:-22680}"
HOSTNAME_ALIAS="demo-0.ssh.podforge.localhost"

for bin in ssh ssh-keygen python3; do
  command -v "$bin" >/dev/null || { echo "SKIP: $bin is not installed"; exit 0; }
done
SSHD_BIN="$(command -v sshd || echo /usr/sbin/sshd)"
[ -x "$SSHD_BIN" ] || { echo "SKIP: sshd is not installed"; exit 0; }

if [ "$(id -u)" -eq 0 ]; then
  id "$TEST_USER" >/dev/null 2>&1 || { echo "SKIP: user $TEST_USER does not exist"; exit 0; }
  as_user() { runuser -u "$TEST_USER" -- "$@"; }
  LOGIN_USER="$TEST_USER"
else
  as_user() { "$@"; }
  LOGIN_USER="$(id -un)"
fi
LOGIN_GROUP="$(id -gn "$LOGIN_USER")"

T="$(mktemp -d)"
chmod 755 "$T"
PIDS=()
cleanup() {
  # The entrypoint execs sshd, so stop the daemons through their pid files
  # (the wrapper pid alone would leave them running).
  local f pid
  for f in "$T/run/podforge/ssh/sshd.pid" "$T/run/podforge/welcome.pid"; do
    if pid="$(cat "$f" 2>/dev/null)" && [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; fi
  done
  for pid in "${PIDS[@]:-}"; do
    if [ -n "$pid" ]; then kill "$pid" 2>/dev/null || true; fi
  done
  rm -rf "$T"
}
trap cleanup EXIT

pass=0; fail=0
ok()   { pass=$((pass + 1)); printf '  ok    %s\n' "$1"; }
bad()  { fail=$((fail + 1)); printf '  FAIL  %s\n' "$1"; }

mkdir -p "$T"/{ca,trust,host,run,client,etc}
ssh-keygen -q -t ed25519 -N '' -C user-ca  -f "$T/ca/user_ca"
ssh-keygen -q -t ed25519 -N '' -C host-ca  -f "$T/ca/host_ca"
ssh-keygen -q -t ed25519 -N '' -C other-ca -f "$T/ca/other_ca"

# --- what the provisioner would mount ----------------------------------------
cp "$T/ca/user_ca.pub" "$T/trust/user_ca.pub"
printf '# managed by podforge\npodforge-cert-aaaa000001\n' > "$T/trust/authorized_principals"
chmod 644 "$T"/trust/*
chmod 777 "$T/trust"                       # ConfigMap volume directories are world accessible

ssh-keygen -q -t ed25519 -N '' -C host -f "$T/host/ssh_host_ed25519_key"
ssh-keygen -q -s "$T/ca/host_ca" -I podforge-host:demo -h -n "$HOSTNAME_ALIAS,demo-0" -V +52w "$T/host/ssh_host_ed25519_key.pub"
if [ "$(id -u)" -eq 0 ]; then
  chown root:"$LOGIN_GROUP" "$T"/host/*    # Secret volume with fsGroup: root-owned, group readable
  chmod 440 "$T"/host/*
  chown "$LOGIN_USER":"$LOGIN_GROUP" "$T/run"
fi
cp "$ROOT/images/devbox/sshd_config" "$T/etc/sshd_config"
cp "$ROOT/images/devbox/welcome.html" "$T/etc/welcome.html"
cp "$ROOT/images/devbox/entrypoint.sh" "$ROOT/images/devbox/healthcheck.sh" "$T/etc/"
chmod 755 "$T/etc" "$T"/etc/*.sh
chmod 644 "$T/etc/sshd_config" "$T/etc/welcome.html"

# --- start the pod's entrypoint -------------------------------------------------
as_user env -i PATH="$PATH" \
  PODFORGE_USER="$LOGIN_USER" PODFORGE_WORKSPACE=demo PODFORGE_POD=demo-0 PODFORGE_BASE_DOMAIN=podforge.localhost \
  PODFORGE_SSH_PORT="$PORT" PODFORGE_HTTP_PORT="$HTTP_PORT" PODFORGE_WELCOME=true \
  PODFORGE_TRUST_DIR="$T/trust" PODFORGE_HOST_KEY_DIR="$T/host" PODFORGE_RUN_DIR="$T/run/podforge" \
  PODFORGE_SSHD_CONFIG="$T/etc/sshd_config" PODFORGE_WELCOME_TEMPLATE="$T/etc/welcome.html" PODFORGE_SSHD_BIN="$SSHD_BIN" \
  bash "$T/etc/entrypoint.sh" > "$T/sshd.log" 2>&1 &
PIDS+=("$!")

for _ in $(seq 1 50); do
  as_user env PODFORGE_RUN_DIR="$T/run/podforge" sh "$T/etc/healthcheck.sh" 2>/dev/null && break
  sleep 0.2
done
if as_user env PODFORGE_RUN_DIR="$T/run/podforge" sh "$T/etc/healthcheck.sh"; then
  ok "entrypoint started sshd as $(as_user id -un) and the health check passes"
else
  bad "sshd did not start"; cat "$T/sshd.log"; exit 1
fi

# --- client side ----------------------------------------------------------------
echo "@cert-authority *.ssh.podforge.localhost $(cat "$T/ca/host_ca.pub")" > "$T/client/known_hosts"
newcert() { # name ca principal validity
  ssh-keygen -q -t ed25519 -N '' -C "$1" -f "$T/client/$1"
  ssh-keygen -q -s "$T/ca/$2" -I "podforge:$1" -n "$3" -V "$4" -O clear -O permit-pty -O permit-port-forwarding "$T/client/$1.pub"
}
newcert good    user_ca  podforge-cert-aaaa000001 +1h
newcert later   user_ca  podforge-cert-bbbb000002 +1h
newcert foreign other_ca podforge-cert-aaaa000001 +1h
newcert expired user_ca  podforge-cert-aaaa000001 -2h:-1h
ssh-keygen -q -t ed25519 -N '' -C nocert -f "$T/client/nocert"

# run_ssh KEY [ssh options...] -- REMOTE COMMAND
run_ssh() {
  local key="$1"; shift
  local opts=()
  while [ "$#" -gt 0 ] && [ "$1" != "--" ]; do opts+=("$1"); shift; done
  [ "$#" -eq 0 ] || shift
  ssh -F /dev/null -p "$PORT" -i "$T/client/$key" -o IdentitiesOnly=yes -o IdentityAgent=none \
      -o UserKnownHostsFile="$T/client/known_hosts" -o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes \
      -o HostKeyAlias="${ALIAS:-$HOSTNAME_ALIAS}" -o PasswordAuthentication=no -o KbdInteractiveAuthentication=no \
      -o BatchMode=yes -o ConnectTimeout=5 -o LogLevel=ERROR "${opts[@]}" "$LOGIN_USER@127.0.0.1" "$@"
}
expect_login() {
  local out
  # The remote shell expands the variables, not this one.
  # shellcheck disable=SC2016
  if out="$(run_ssh "$1" -- 'echo "$PODFORGE_WORKSPACE:$(id -un)"' 2>&1)" && [ "$out" = "demo:$LOGIN_USER" ]; then
    ok "$2"
  else
    bad "$2 -> $out"
  fi
}
expect_denied() {
  local out
  if out="$(run_ssh "$1" -- true 2>&1)"; then
    bad "$2 (login succeeded)"
  elif echo "$out" | grep 'Permission denied' >/dev/null; then
    ok "$2"
  else
    bad "$2 -> $out"
  fi
}

expect_login  good    "certificate with an assigned principal logs in and sees the workspace environment"
expect_denied nocert  "a bare public key is refused"
expect_denied later   "a valid certificate that is not assigned to this workspace is refused"
expect_denied foreign "a certificate from another CA is refused"
expect_denied expired "an expired certificate is refused"

if out="$(run_ssh good -tt -- tty 2>&1)" && echo "$out" | grep '^/dev/pts/' >/dev/null; then
  ok "a PTY is allocated (interactive shells work)"
elif grep -q 'chown(/dev/pts/.*failed' "$T/sshd.log"; then
  # Container runtimes mount devpts with gid=5 so this cannot happen in a pod;
  # on a host without that option the user must be in the tty group.
  bad "PTY: this host's devpts is not mounted with gid=5 and $LOGIN_USER is not in the tty group (usermod -aG tty $LOGIN_USER)"
else
  bad "PTY -> $out"
fi
if echo 'ls' | sftp -q -F /dev/null -P "$PORT" -i "$T/client/good" -o IdentitiesOnly=yes -o IdentityAgent=none -o BatchMode=yes \
     -o UserKnownHostsFile="$T/client/known_hosts" -o StrictHostKeyChecking=yes -o HostKeyAlias="$HOSTNAME_ALIAS" \
     "$LOGIN_USER@127.0.0.1" >/dev/null 2>&1; then ok "sftp works"; else bad "sftp"; fi

# Host verification: a client that does not know the host CA must refuse.
if ssh -F /dev/null -p "$PORT" -i "$T/client/good" -o IdentitiesOnly=yes -o IdentityAgent=none -o UserKnownHostsFile=/dev/null \
     -o GlobalKnownHostsFile=/dev/null -o StrictHostKeyChecking=yes -o HostKeyAlias="$HOSTNAME_ALIAS" -o BatchMode=yes \
     "$LOGIN_USER@127.0.0.1" true >/dev/null 2>&1; then
  bad "client without the host CA connected anyway"
else
  ok "the host is only trusted through the host CA (no trust-on-first-use)"
fi
# ...and a host name the certificate was not issued for must be refused too.
if ALIAS=evil.ssh.podforge.localhost run_ssh good -- true >/dev/null 2>&1; then
  bad "host certificate accepted for a name it does not list"
else
  ok "the host certificate is only valid for this pod's names"
fi

# Live assignment and revocation: edit the mounted file, no restart.
printf '# managed by podforge\npodforge-cert-aaaa000001\npodforge-cert-bbbb000002\n' > "$T/trust/authorized_principals"
expect_login  later "assigning a certificate takes effect without restarting sshd"
printf '# managed by podforge\npodforge-cert-bbbb000002\n' > "$T/trust/authorized_principals"
expect_denied good  "revoking a certificate takes effect without restarting sshd"

if grep -q 'Accepted publickey for .* ID podforge:good (serial' "$T/sshd.log"; then
  ok "sshd logs which certificate was used (audit trail)"
else
  bad "certificate id missing from the sshd log"
fi

if python3 - "$HTTP_PORT" <<'PY'
import sys, urllib.request
body = urllib.request.urlopen(f"http://127.0.0.1:{sys.argv[1]}/", timeout=5).read().decode()
sys.exit(0 if "demo-0 is running" in body else 1)
PY
then ok "welcome page is served on the HTTP port"; else bad "welcome page"; fi

echo
echo "passed: $pass  failed: $fail"
if [ "$fail" -ne 0 ]; then
  echo "--- sshd log ---"; cat "$T/sshd.log"
  exit 1
fi
