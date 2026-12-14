#!/usr/bin/env bash
# Remove podforge from the cluster of PODFORGE_CONTEXT.
#
#   deploy/uninstall.sh
#       Remove the podforge release: the control pod, the dashboard's route,
#       RBAC and policies. Workspaces keep running, and their volumes, the
#       secrets and Istio stay, so deploy/install.sh brings everything back.
#
#   deploy/uninstall.sh --purge CONTEXT
#       Also delete every workspace with its home and shared volumes, and
#       the secrets (SSH CAs, admin token, generated gateway certificate).
#       This cannot be undone. CONTEXT must be the kubectl context of the
#       cluster, typed out: a guard against cleaning the wrong cluster.
#
#   deploy/uninstall.sh --istio
#       Also remove the Istio releases that deploy/10-istio.sh installed.
#
# For the local kind cluster, cluster/kind/delete.sh (make down) is simpler:
# it deletes the whole cluster.
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/lib.sh"

usage() { sed -n '2,19p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2; exit 2; }

istio=false
purge=false
confirmed=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --istio) istio=true; shift ;;
    --purge)
      [ "$#" -ge 2 ] || die "--purge needs the name of the kubectl context, as a check: deploy/uninstall.sh --purge ${KUBE_CONTEXT}"
      purge=true; confirmed="$2"; shift 2 ;;
    -h|--help) usage ;;
    *) die "unknown argument '$1' (deploy/uninstall.sh --help)" ;;
  esac
done
if "${purge}" && [ "${confirmed}" != "${KUBE_CONTEXT}" ]; then
  die "--purge ${confirmed} does not name the configured cluster (${KUBE_CONTEXT}); nothing was removed"
fi

require_cluster
need helm

# uninstall_release NAME NAMESPACE
uninstall_release() {
  if hm status "$1" --namespace "$2" >/dev/null 2>&1; then
    hm uninstall "$1" --namespace "$2" --wait --timeout 5m >/dev/null
    info "release '$1' removed from namespace $2"
  else
    info "release '$1' is not installed in namespace $2"
  fi
}

step "Removing podforge"
announce_cluster
uninstall_release "${RELEASE}" "${SYSTEM_NAMESPACE}"

if "${purge}"; then
  step "Deleting workspaces, volumes and secrets"
  # The workspaces namespace holds the dev pods and every volume claim.
  k delete namespace "${WORKSPACES_NAMESPACE}" --ignore-not-found --timeout=10m >/dev/null
  info "namespace ${WORKSPACES_NAMESPACE} deleted (workspaces, home and shared volumes)"
  k delete namespace "${SYSTEM_NAMESPACE}" --ignore-not-found --timeout=5m >/dev/null
  info "namespace ${SYSTEM_NAMESPACE} deleted (SSH CAs, admin token)"
  if [ "${GATEWAY_TLS}" = "generate" ]; then
    k -n "${INGRESS_NAMESPACE}" delete secret "${TLS_SECRET}" --ignore-not-found >/dev/null 2>&1 || true
    info "secret ${INGRESS_NAMESPACE}/${TLS_SECRET} deleted"
  fi
  rm -f "${STATE_DIR}/image-tag"
  rm -rf "${STATE_DIR}/ssh"
  if [ -d "${STATE_DIR}/tls" ]; then
    note "kept on this machine: the local CA of the gateway certificate (${STATE_DIR}/tls), so that a new installation gets a certificate from the CA you may have trusted"
  fi
else
  note "kept: the workspaces and their volumes (namespace ${WORKSPACES_NAMESPACE}), the secrets (namespace ${SYSTEM_NAMESPACE})"
  note "the running dev pods are without their network policy and quota until podforge is installed again"
  note "to delete those too: deploy/uninstall.sh --purge ${KUBE_CONTEXT}"
fi

if "${istio}"; then
  step "Removing Istio"
  uninstall_release "${GATEWAY_RELEASE}" "${INGRESS_NAMESPACE}"
  uninstall_release istiod "${ISTIO_NAMESPACE}"
  uninstall_release istio-base "${ISTIO_NAMESPACE}"
  note "Istio's resource types (CRDs) and the namespaces ${ISTIO_NAMESPACE} and ${INGRESS_NAMESPACE} are left in place"
fi
