#!/usr/bin/env bash
# Check that the tools podforge needs are installed and that Docker is running.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"

step "Checking prerequisites"
need docker kind kubectl helm openssl ssh ssh-keygen

docker info >/dev/null 2>&1 || die "Docker is installed but not running (or you may not use it); start Docker and try again"

info "docker   $(docker version --format '{{.Server.Version}}' 2>/dev/null || echo '?')"
info "kind     $(kind version 2>/dev/null | awk '{print $2}')"
info "kubectl  $(kubectl version --client -o json 2>/dev/null | sed -n 's/.*"gitVersion": *"\([^"]*\)".*/\1/p' | head -n 1)"
info "helm     $(helm version --short 2>/dev/null)"
info "openssl  $(openssl version 2>/dev/null)"

# Docker Desktop defaults can be too small for Kubernetes + Istio + dev pods.
mem_bytes="$(docker info --format '{{.MemTotal}}' 2>/dev/null || echo 0)"
if [ "${mem_bytes:-0}" -gt 0 ] && [ "${mem_bytes}" -lt 3800000000 ]; then
  warn "Docker has less than 4 GB of memory; Istio and a few dev pods may not fit. Raise it in Docker's settings."
fi

# A port that is already taken makes `kind create cluster` fail with a less
# helpful message, so check first (only matters before the cluster exists).
if ! cluster_exists; then
  for port in "${HTTPS_PORT}" "${SSH_PORT}"; do
    if (exec 3<>"/dev/tcp/127.0.0.1/${port}") 2>/dev/null; then
      die "port ${port} on 127.0.0.1 is already in use; set HTTPS_PORT / SSH_PORT in config.env"
    fi
  done
fi
info "all good"
