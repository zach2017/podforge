#!/usr/bin/env bash
# Install or upgrade podforge on a cluster that already exists: Istio, the
# secrets, the images and the Helm release. Every step is idempotent, so this
# is also how you apply changes.
#
# Which cluster: PODFORGE_CONTEXT in config.env (a kubectl context). Left
# empty it is the local kind cluster that cluster/kind/create.sh makes.
# Nothing in this directory creates or deletes a cluster.
#
#   deploy/00-preflight.sh   tools, cluster reachable, Kubernetes version
#   deploy/10-istio.sh       Istio and its ingress gateway (INSTALL_ISTIO=no skips)
#   deploy/20-secrets.sh     gateway TLS certificate, SSH CAs, admin token
#   deploy/30-images.sh      build images; load into kind or push to IMAGE_REGISTRY
#   deploy/40-podforge.sh    the podforge Helm release
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/lib.sh"

here="${ROOT}/deploy"
bash "${here}/00-preflight.sh"
bash "${here}/10-istio.sh"
bash "${here}/20-secrets.sh"
bash "${here}/30-images.sh"
bash "${here}/40-podforge.sh"

step "podforge is up"
{
  printf '\n    Dashboard    %s\n' "$(dashboard_url)"
  printf '    Admin token  scripts/token.sh   (or: make token)\n\n'
  if [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ]; then
    address="$(gateway_address)"
    printf '    The gateway is behind the load balancer %s.\n' "${address:-(address not assigned yet)}"
    printf '    These names have to resolve to it:\n'
    printf '      %s\n      *.%s\n      *.ssh.%s\n' "${BASE_DOMAIN}" "${BASE_DOMAIN}" "${BASE_DOMAIN}"
    if [ -n "${address}" ]; then
      printf '    Until they do, a check of the whole path can go to the address directly:\n'
      printf '      EXTERNAL_HOST=%s scripts/smoke-test.sh\n' "${address}"
    fi
    printf '\n'
  elif [ -z "${KIND_CLUSTER}" ]; then
    printf '    The gateway is on the node ports %s (HTTPS) and %s (SSH) of every node.\n' "${NODEPORT_HTTPS}" "${NODEPORT_SSH}"
    printf '    These names have to resolve to a node, or to whatever forwards to the nodes:\n'
    printf '      %s\n      *.%s\n      *.ssh.%s\n\n' "${BASE_DOMAIN}" "${BASE_DOMAIN}" "${BASE_DOMAIN}"
  fi
  if [ "${GATEWAY_TLS}" = "generate" ]; then
    printf '    The certificate comes from a local CA your browser does not know yet.\n'
    printf '    Either accept the warning, or trust the CA once:  scripts/trust-ca.sh\n'
    if [ -z "${KIND_CLUSTER}" ]; then
      printf '    For a cluster that other people use, bring a certificate from a public CA\n'
      printf '    instead: GATEWAY_TLS=existing (README, "A certificate from a public CA").\n'
    fi
    printf '\n'
  fi
  cat <<MSG
    Next:
      1. Sign in and create a workspace.
      2. Issue a certificate for your SSH key (SSH certificates > Issue certificate)
         and save it next to the key as <key>-cert.pub.
      3. scripts/pf-ssh <workspace>-0

    scripts/status.sh shows what is running; scripts/smoke-test.sh checks the
    whole path end to end.

MSG
} >&2
