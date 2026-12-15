#!/usr/bin/env bash
# Build the three podforge images with Podman, on Red Hat Enterprise Linux 9
# compatible base images.
#
#   platform/images/build.sh           build (what is built already is kept)
#   platform/images/build.sh --push    build, then push to IMAGE_REGISTRY
#   platform/images/build.sh --kind    build, then load into the local kind cluster
#
# The images:
#
#   podforge-control   dashboard + provisioner        (ubi-micro)
#   podforge-signer    cert-signer, bootstrap command (ubi-minimal + openssh)
#   podforge-devbox    the dev pods                   (ubi + sshd, git, python ...)
#
# Settings come from config.env (see config.env.example):
#
#   IMAGE_REGISTRY    where --push sends them; without it they are called
#                     localhost/podforge-... and only exist on this machine
#   IMAGE_PLATFORMS   what to build for, e.g. linux/amd64 for x86 nodes;
#                     empty builds for this machine's own architecture
#   EL9_*             the base images, if not Red Hat's UBI 9
#
# and two from the environment, for one-off use:
#
#   IMAGE_TAG=<tag>          use this tag instead of the computed one
#   EXTRA_PACKAGES="a b"     more packages for the devbox image
#
# The tag is a hash of everything that goes into the images (sources, these
# Containerfiles, the names of the base images, the platforms), so unchanged
# inputs give the same tag and nothing is rebuilt or restarted. It is written
# to .podforge/ for the services in platform/services/ to pick up.
# shellcheck source=platform/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../lib.sh"

mode="build"
case "${1:-}" in
  "") ;;
  --push) mode="push" ;;
  --kind) mode="kind" ;;
  -h|--help) sed -n '2,31p' "${BASH_SOURCE[0]}" | sed 's/^# \{0,1\}//'; exit 2 ;;
  *) die "unknown argument '$1' (try --help)" ;;
esac
[ "$#" -le 1 ] || die "one argument at most (try --help)"

need podman
if [ "${mode}" = "push" ] && [ -z "${IMAGE_REGISTRY}" ]; then
  die "--push needs a registry: set IMAGE_REGISTRY in config.env (for example quay.io/you or myregistry.azurecr.io)"
fi
if [ "${mode}" = "kind" ]; then
  need kind
  [ -n "${KIND_CLUSTER}" ] \
    || die "--kind loads the images into a kind cluster, but PODFORGE_CONTEXT is '${KUBE_CONTEXT}', which is not one. For any other cluster push the images to a registry it can pull from: IMAGE_REGISTRY and --push."
  [ -z "${IMAGE_REGISTRY}" ] \
    || die "IMAGE_REGISTRY is set, so the images are called ${EL9_IMAGE_PREFIX}podforge-...; a kind cluster can pull those from the registry (--push). Loading into kind is for images that only exist on this machine: clear IMAGE_REGISTRY to use --kind."
  kind_cluster_exists \
    || die "kind knows no cluster '${KIND_CLUSTER}'. Create it with platform/cluster/kind/create.sh; if it runs in Podman, kind only finds it with KIND_EXPERIMENTAL_PROVIDER=podman set."
fi

# One platform builds a plain image. Several build a manifest list, which
# only makes sense in a registry.
platforms="${IMAGE_PLATFORMS}"
multi=""
case "${platforms}" in
  *,*)
    multi="yes"
    [ "${mode}" = "push" ] || die "IMAGE_PLATFORMS names several platforms (${platforms}); such images can only go to a registry: use --push, or set one platform"
    ;;
esac
platform_args=()
if [ -n "${platforms}" ]; then
  platform_args=(--platform "${platforms}")
fi

cd "${ROOT}"
if [ -n "${IMAGE_TAG:-}" ]; then
  tag="${IMAGE_TAG}"
else
  tag="$({
    find src web/src web/package.json web/package-lock.json web/build.mjs images/devbox platform/images \
      -type f ! -name '*_test.go' -print0 | LC_ALL=C sort -z | xargs -0 cat
    printf '%s\n' "${EL9_GO_IMAGE}" "${EL9_NODE_IMAGE}" "${EL9_MICRO_IMAGE}" "${EL9_MINIMAL_IMAGE}" "${EL9_BASE_IMAGE}" \
      "${platforms}" "${EXTRA_PACKAGES:-}"
  } | sha256 | cut -c1-12)-el9"
fi

step "Images (Podman, RHEL 9 compatible bases), tag ${tag}"
info "bases: ${EL9_MICRO_IMAGE}"
info "       ${EL9_MINIMAL_IMAGE}"
info "       ${EL9_BASE_IMAGE}"
if [ -n "${platforms}" ]; then
  info "platform: ${platforms}"
elif [ "${mode}" = "push" ]; then
  # Nothing here asks the cluster what its nodes are.
  note "building for this machine's architecture ($(podman info --format '{{.Host.Arch}}' 2>/dev/null || echo '?')); if the cluster's nodes have another one, set IMAGE_PLATFORMS in config.env (for example linux/amd64)"
fi

log="$(mktemp)"
work="$(mktemp -d)"
trap 'rm -rf "${log}" "${work}"' EXIT

build() { # image name, Containerfile, context directory, then more podman arguments
  local name="$1" file="$2" context="$3"
  shift 3
  local target=(--tag "${name}:${tag}")
  if [ -n "${multi}" ]; then
    # --manifest collects the image of every platform under one name.
    target=(--manifest "${name}:${tag}")
    if podman manifest exists "${name}:${tag}" 2>/dev/null; then
      info "${name}:${tag}  (built already)"
      return 0
    fi
  elif podman image exists "${name}:${tag}"; then
    info "${name}:${tag}  (built already)"
    return 0
  fi
  info "${name}:${tag}"
  if ! podman build ${platform_args[@]+"${platform_args[@]}"} \
       --build-arg "VERSION=${tag}" ${1+"$@"} \
       "${target[@]}" --file "${file}" "${context}" > "${log}" 2>&1; then
    tail -n 40 "${log}" >&2
    die "podman could not build ${name} (the end of its output is above). A base image that cannot be pulled, or a package its repositories do not have, are the usual reasons; EL9_* in config.env choose other bases."
  fi
  # A devbox build names the optional packages its base did not have.
  grep -h 'skipped:' "${log}" | sed 's/^/      /' >&2 || true
}

# The first two come from one Containerfile; its build stages are shared.
toolchain=(
  --build-arg "GO_IMAGE=${EL9_GO_IMAGE}"
  --build-arg "NODE_IMAGE=${EL9_NODE_IMAGE}"
  --build-arg "CONTROL_BASE_IMAGE=${EL9_MICRO_IMAGE}"
  --build-arg "SIGNER_BASE_IMAGE=${EL9_MINIMAL_IMAGE}"
)
build "${EL9_IMAGE_CONTROL}" platform/images/control/Containerfile . --target control "${toolchain[@]}"
build "${EL9_IMAGE_SIGNER}"  platform/images/control/Containerfile . --target signer  "${toolchain[@]}"
build "${EL9_IMAGE_DEVBOX}"  platform/images/devbox/Containerfile images/devbox \
  --build-arg "BASE_IMAGE=${EL9_BASE_IMAGE}" --build-arg "EXTRA_PACKAGES=${EXTRA_PACKAGES:-}"

images=("${EL9_IMAGE_CONTROL}" "${EL9_IMAGE_SIGNER}" "${EL9_IMAGE_DEVBOX}")

case "${mode}" in
  push)
    step "Pushing to ${IMAGE_REGISTRY}"
    for name in "${images[@]}"; do
      info "${name}:${tag}"
      if [ -n "${multi}" ]; then
        pushed=(podman manifest push --all "${name}:${tag}" "docker://${name}:${tag}")
      else
        pushed=(podman push "${name}:${tag}")
      fi
      if ! "${pushed[@]}" > "${log}" 2>&1; then
        tail -n 20 "${log}" >&2
        die "podman could not push ${name}:${tag} (its message is above). Are you logged in (podman login ${IMAGE_REGISTRY%%/*}), and does the repository exist?"
      fi
    done
    note "the cluster needs permission to pull from the registry; see platform/README.md, \"Private registries\""
    ;;
  kind)
    step "Loading into the kind cluster '${KIND_CLUSTER}'"
    # kind takes images as archive files, whichever tool built them.
    for name in "${images[@]}"; do
      info "${name}:${tag}"
      archive="${work}/image.tar"
      rm -f "${archive}"
      podman save --format docker-archive --output "${archive}" "${name}:${tag}" > "${log}" 2>&1 \
        || { tail -n 20 "${log}" >&2; die "podman could not save ${name}:${tag}"; }
      kind load image-archive "${archive}" --name "${KIND_CLUSTER}" > "${log}" 2>&1 \
        || { tail -n 20 "${log}" >&2; die "kind could not load ${name}:${tag} into the cluster '${KIND_CLUSTER}'. If the cluster runs in Podman, kind has to be told: export KIND_EXPERIMENTAL_PROVIDER=podman"; }
    done
    ;;
esac

mkdir -p "${STATE_DIR}"
printf '%s\n' "${tag}" > "${EL9_TAG_FILE}"

case "${mode}" in
  build)
    if [ -n "${KIND_CLUSTER}" ] && [ -z "${IMAGE_REGISTRY}" ]; then
      note "next: platform/images/build.sh --kind   (the kind cluster cannot see this machine's images until they are loaded)"
    else
      note "next: platform/images/build.sh --push   (a cluster pulls its images from a registry)"
    fi
    ;;
  *) note "next: platform/services/install-all.sh" ;;
esac
