#!/usr/bin/env bash
# Remove what platform/services installed, with Helm only, in the reverse
# order of installing.
#
#   platform/services/remove-all.sh
#       Remove the podforge releases: the control pod with its route, the
#       workspaces' rules and the record of the certificate job. Everything
#       that holds state stays: the namespaces, the Secrets (SSH CAs, admin
#       token, gateway certificate and its CA), the workspaces and their
#       volumes. install-all.sh brings podforge back as it was.
#
#   platform/services/remove-all.sh --istio
#       Also remove Istio: the gateway, istiod and the base chart.
#
#   platform/services/remove-all.sh --purge CONTEXT
#       Also delete the namespaces podforge-system, podforge-workspaces and,
#       with --istio, Istio's two - with everything in them: every
#       workspace, every volume, every key. This cannot be undone. CONTEXT
#       must be the kubectl context of the cluster, typed out: a guard
#       against cleaning the wrong cluster.
#
# For the local kind cluster, platform/cluster/kind/delete.sh is simpler: it
# deletes the whole cluster.
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"

usage() { sed -n '2,23p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//' >&2; exit 2; }

istio=false
purge=false
confirmed=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --istio) istio=true; shift ;;
    --purge)
      [ "$#" -ge 2 ] || die "--purge needs the name of the kubectl context, as a check: platform/services/remove-all.sh --purge ${KUBE_CONTEXT}"
      purge=true; confirmed="$2"; shift 2 ;;
    -h|--help) usage ;;
    *) die "unknown argument '$1' (platform/services/remove-all.sh --help)" ;;
  esac
done
if "${purge}" && [ "${confirmed}" != "${KUBE_CONTEXT}" ]; then
  die "--purge ${confirmed} does not name the configured cluster (${KUBE_CONTEXT}); nothing was removed"
fi

helm_ready
require_not_all_in_one

uninstall_release() { # release, namespace
  if release_exists "$1" "$2"; then
    hm uninstall "$1" --namespace "$2" --wait --timeout 5m >/dev/null \
      || die "helm could not remove the release '$1' from namespace $2 (its message is above)"
    info "release '$1' removed from namespace $2"
  else
    info "release '$1' is not installed in namespace $2"
  fi
}

# A namespace is marked "keep", so uninstalling its release would leave it
# in place. To delete it, the mark is taken off first - a helm upgrade - and
# then the release is uninstalled, which deletes the namespace and all that
# is in it.
purge_namespace() { # namespace
  local name="$1"
  if ! release_exists "ns-${name}" "${NAMESPACE_RELEASES_IN}"; then
    info "namespace ${name} is not managed by these scripts; left alone"
    return 0
  fi
  hm upgrade "ns-${name}" "${NAMESPACE_CHART}" \
    --namespace "${NAMESPACE_RELEASES_IN}" \
    --set-string "name=${name}" \
    --set-string "podSecurity=$(namespace_level "${name}")" \
    --set "keep=false" \
    --wait --timeout 2m >/dev/null \
    || die "helm could not update the namespace release ns-${name} (its message is above)"
  # --cascade foreground: return only when what was in the namespace is gone too.
  hm uninstall "ns-${name}" --namespace "${NAMESPACE_RELEASES_IN}" --cascade foreground --wait --timeout 15m >/dev/null \
    || die "helm could not delete the namespace ${name} (its message is above); a namespace with many volumes can take long, and running this again continues"
  info "namespace ${name} deleted, with everything in it"
}

step "Removing podforge from the cluster of kubectl context ${KUBE_CONTEXT}"
uninstall_release "${RELEASE_CONTROL}" "${SYSTEM_NAMESPACE}"
uninstall_release "${RELEASE_WORKSPACES}" "${WORKSPACES_NAMESPACE}"
uninstall_release "${RELEASE_GATEWAY_TLS}" "${INGRESS_NAMESPACE}"

if "${purge}"; then
  step "Deleting workspaces, volumes and keys"
  purge_namespace "${WORKSPACES_NAMESPACE}"
  purge_namespace "${SYSTEM_NAMESPACE}"
  rm -f "${EL9_TAG_FILE}"
  rm -rf "${STATE_DIR}/ssh" "${STATE_DIR}/tls"
else
  note "kept: the workspaces and their volumes (namespace ${WORKSPACES_NAMESPACE}), the SSH CAs and the admin token (namespace ${SYSTEM_NAMESPACE}), the gateway certificate (namespace ${INGRESS_NAMESPACE})"
  note "the running dev pods are without their network policy and quota until podforge is installed again"
  note "to delete those too: platform/services/remove-all.sh --purge ${KUBE_CONTEXT}"
fi

if "${istio}"; then
  step "Removing Istio"
  if [ "${INSTALL_ISTIO}" = "no" ]; then
    info "INSTALL_ISTIO=no: this cluster's Istio is not ours to remove; left alone"
  else
    uninstall_release "${RELEASE_GATEWAY}" "${INGRESS_NAMESPACE}"
    uninstall_release "${RELEASE_ISTIOD}" "${ISTIO_NAMESPACE}"
    uninstall_release "${RELEASE_ISTIO_BASE}" "${ISTIO_NAMESPACE}"
    if "${purge}"; then
      purge_namespace "${INGRESS_NAMESPACE}"
      purge_namespace "${ISTIO_NAMESPACE}"
    else
      note "kept: the namespaces ${ISTIO_NAMESPACE} and ${INGRESS_NAMESPACE}"
    fi
    note "Istio's resource types (CustomResourceDefinitions) stay: Istio's chart marks them to be kept, so that removing the chart cannot delete every Gateway and VirtualService in the cluster"
  fi
fi
