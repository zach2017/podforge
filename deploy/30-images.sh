#!/usr/bin/env bash
# Build the three images and get them to the cluster.
#
#   control   dashboard + provisioner (distroless, no shell)
#   signer    SSH certificate authority sidecar (has ssh-keygen)
#   devbox    default dev pod image (sshd, git, python ...)
#
# How they get there depends on the cluster:
#
#   local kind cluster   built for this machine and loaded into the node; no
#                        registry is involved (IMAGE_REGISTRY empty)
#   any other cluster    built for the architecture of its nodes and pushed
#                        to IMAGE_REGISTRY, which the cluster must be able to
#                        pull from. Log in first (docker login, az acr login,
#                        aws ecr get-login-password ...).
#
# The tag is a hash of the build inputs: building unchanged sources gives the
# same tag (nothing restarts), and any change gives a new one (the control
# pod rolls; existing workspaces keep the image they were created with).
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/../scripts/lib.sh"
require_cluster
need docker

cd "${ROOT}"
if [ -n "${IMAGE_TAG:-}" ]; then
  tag="${IMAGE_TAG}"
else
  tag="$(
    find src web/src web/package.json web/package-lock.json web/build.mjs images \
      -type f ! -name '*_test.go' -print0 | LC_ALL=C sort -z | xargs -0 cat | sha256 | cut -c1-12
  )"
fi

if [ -z "${IMAGE_REGISTRY}" ]; then
  # ---- local kind cluster --------------------------------------------------
  kind_cluster_exists \
    || die "the cluster of context '${KUBE_CONTEXT}' cannot use images that only exist on this machine. Set IMAGE_REGISTRY in config.env to a registry the cluster can pull from (for example ghcr.io/<you>, <name>.azurecr.io or <account>.dkr.ecr.<region>.amazonaws.com)."

  # Plain single-platform images: without build attestations `kind load` can
  # import them into the node whichever image store Docker uses.
  attest=()
  if docker buildx version >/dev/null 2>&1; then
    attest=(--provenance=false --sbom=false)
  fi
  step "Building images (tag ${tag})"
  build() {
    local name="$1"; shift
    info "${name}:${tag}"
    docker build --quiet ${attest[@]+"${attest[@]}"} --build-arg "VERSION=${tag}" --tag "${name}:${tag}" "$@" >/dev/null
  }
  build "${IMAGE_CONTROL}" --file images/control/Dockerfile --target control .
  build "${IMAGE_SIGNER}"  --file images/control/Dockerfile --target signer .
  build "${IMAGE_DEVBOX}"  images/devbox

  step "Loading images into kind"
  need kind
  kind load docker-image --name "${KIND_CLUSTER}" \
    "${IMAGE_CONTROL}:${tag}" "${IMAGE_SIGNER}:${tag}" "${IMAGE_DEVBOX}:${tag}" >/dev/null
  info "loaded into cluster '${KIND_CLUSTER}'"
else
  # ---- registry --------------------------------------------------------------
  docker buildx version >/dev/null 2>&1 \
    || die "pushing images for another machine's architecture needs Docker Buildx (part of Docker Desktop; on Linux install the docker-buildx plugin)"

  # Build for what the nodes run on, not for what this machine happens to be
  # (an Apple Silicon laptop and x86 nodes, for instance).
  platforms="${IMAGE_PLATFORMS}"
  if [ -z "${platforms}" ]; then
    platforms="$(
      k get nodes -o 'jsonpath={range .items[*]}{.status.nodeInfo.operatingSystem}/{.status.nodeInfo.architecture}{"\n"}{end}' \
        | grep '^linux/' | LC_ALL=C sort -u | tr '\n' ',' | sed 's/,$//'
    )" || true
    [ -n "${platforms}" ] \
      || die "could not read the architecture of the cluster's nodes; set IMAGE_PLATFORMS (for example linux/amd64) in config.env"
  fi

  # The same sources built for other platforms are different images.
  if [ -z "${IMAGE_TAG:-}" ]; then
    tag="$(printf '%s %s' "${tag}" "${platforms}" | sha256 | cut -c1-12)"
  fi

  step "Building and pushing images (tag ${tag}, ${platforms})"
  build() {
    local name="$1"; shift
    # Tags are content hashes: an image that is already in the registry is
    # the same image.
    if docker buildx imagetools inspect "${name}:${tag}" >/dev/null 2>&1; then
      info "${name}:${tag} (already in the registry)"
      return 0
    fi
    info "${name}:${tag}"
    docker buildx build --quiet --platform "${platforms}" --build-arg "VERSION=${tag}" \
      --tag "${name}:${tag}" --push "$@" >/dev/null \
      || die "could not build and push ${name}:${tag}. Are you logged in to the registry (docker login ${IMAGE_REGISTRY%%/*}), and does the repository exist? Several platforms at once need Docker's containerd image store or a 'docker buildx create --use' builder."
  }
  build "${IMAGE_CONTROL}" --file images/control/Dockerfile --target control .
  build "${IMAGE_SIGNER}"  --file images/control/Dockerfile --target signer .
  build "${IMAGE_DEVBOX}"  images/devbox
  info "the images are in ${IMAGE_REGISTRY}"
  note "the cluster needs permission to pull from it; for a private registry see README, \"Private registries\""
fi

mkdir -p "${STATE_DIR}"
printf '%s\n' "${tag}" > "${STATE_DIR}/image-tag"
info "tag recorded in ${STATE_DIR#"${ROOT}/"}/image-tag"
