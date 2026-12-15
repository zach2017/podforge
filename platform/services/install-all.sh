#!/usr/bin/env bash
# Install or upgrade everything on a cluster that already exists, one
# service after the other, with Helm and nothing else.
#
#   10-istio-base           Istio's resource types             istio-system
#   20-istiod               Istio's control plane              istio-system
#   30-istio-ingress        the gateway: the way in            istio-ingress
#   40-gateway-tls          the gateway's certificate          istio-ingress
#   50-podforge-workspaces  the dev pods' namespace and rules  podforge-workspaces
#   60-podforge-control     dashboard, provisioner, signer     podforge-system
#
# Each line is a folder with an install.sh that can also be run on its own.
# Every script is safe to run again; that is also how changes are applied.
#
# Before: a cluster (any Kubernetes 1.29 or newer; platform/cluster/kind makes
# a local one) and the images where the cluster can get them
# (platform/images/build.sh). Which cluster: PODFORGE_CONTEXT in config.env.
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"

[ "$#" -eq 0 ] || die "install-all.sh takes no arguments; helm arguments for one service go to that service's own install.sh"

step "podforge on the cluster of kubectl context ${KUBE_CONTEXT}"
helm_ready
info "helm $(helm version --short 2>/dev/null || echo '?')"
require_not_all_in_one
require_source_ranges
tag="$(el9_image_tag)"
info "images ${EL9_IMAGE_PREFIX}podforge-{control,signer,devbox}:${tag}"

for service in 10-istio-base 20-istiod 30-istio-ingress 40-gateway-tls 50-podforge-workspaces 60-podforge-control; do
  bash "${SERVICES_DIR}/${service}/install.sh"
done

step "podforge is up"
{
  printf '\n    Dashboard    %s\n' "$(dashboard_url)"
  printf '    Admin token  scripts/token.sh\n\n'
  if [ "${GATEWAY_SERVICE_TYPE}" = "LoadBalancer" ] && [ "${INSTALL_ISTIO}" = "yes" ]; then
    printf '    The gateway is behind a load balancer. Its address:\n'
    printf '      helm --kube-context %s status %s --namespace %s --show-resources\n' "${KUBE_CONTEXT}" "${RELEASE_GATEWAY}" "${INGRESS_NAMESPACE}"
    printf '    These names have to resolve to it:\n'
    printf '      %s\n      *.%s\n      *.ssh.%s\n\n' "${BASE_DOMAIN}" "${BASE_DOMAIN}" "${BASE_DOMAIN}"
  elif [ -z "${KIND_CLUSTER}" ] && [ "${INSTALL_ISTIO}" = "yes" ]; then
    printf '    The gateway is on the node ports %s (HTTPS) and %s (SSH) of every node.\n' "${NODEPORT_HTTPS}" "${NODEPORT_SSH}"
    printf '    These names have to resolve to a node, or to whatever forwards to the nodes:\n'
    printf '      %s\n      *.%s\n      *.ssh.%s\n\n' "${BASE_DOMAIN}" "${BASE_DOMAIN}" "${BASE_DOMAIN}"
  fi
  if [ "${GATEWAY_TLS}" = "generate" ]; then
    printf '    The certificate comes from a CA that was made inside this cluster and\n'
    printf '    that your browser does not know. Either accept the warning, or trust the\n'
    printf '    CA once:  scripts/trust-ca.sh\n\n'
  fi
  cat <<MSG
    Installing needed helm only. The tools for the days after are in scripts/
    and read from the cluster with kubectl:
      scripts/token.sh        the admin token
      scripts/pf-ssh          SSH into a dev pod
      scripts/status.sh       what is running
      scripts/smoke-test.sh   checks the whole path end to end

    Next:
      1. Sign in and create a workspace.
      2. Issue a certificate for your SSH key (SSH certificates > Issue certificate)
         and save it next to the key as <key>-cert.pub.
      3. scripts/pf-ssh <workspace>-0

MSG
} >&2
