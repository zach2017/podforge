#!/usr/bin/env bash
# Build the three images and load them into the kind cluster.
#
#   podforge/control   dashboard + provisioner (distroless, no shell)
#   podforge/signer    SSH certificate authority sidecar (has ssh-keygen)
#   podforge/devbox    default dev pod image (sshd, git, python ...)
#
# The tag is a hash of the build inputs: building unchanged sources gives the
# same tag (nothing restarts), and any change gives a new one (the control
# pod rolls; existing workspaces keep the image they were created with).
# shellcheck source=scripts/lib.sh
. "$(dirname "${BASH_SOURCE[0]}")/lib.sh"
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

# Plain single-platform images: without build attestations `kind load` can
# import them into the node whichever image store Docker uses.
attest=()
if docker buildx version >/dev/null 2>&1; then
  attest=(--provenance=false --sbom=false)
fi

step "Building images (tag ${tag})"
build() { # name, then docker build arguments
  local name="$1"; shift
  info "${name}:${tag}"
  docker build --quiet ${attest[@]+"${attest[@]}"} --build-arg "VERSION=${tag}" --tag "${name}:${tag}" "$@" >/dev/null
}
build podforge/control --file images/control/Dockerfile --target control .
build podforge/signer  --file images/control/Dockerfile --target signer .
build podforge/devbox  images/devbox

step "Loading images into kind"
kind load docker-image --name "${CLUSTER_NAME}" \
  "podforge/control:${tag}" "podforge/signer:${tag}" "podforge/devbox:${tag}" >/dev/null
mkdir -p "${STATE_DIR}"
printf '%s\n' "${tag}" > "${STATE_DIR}/image-tag"
info "loaded; tag recorded in .podforge/image-tag"
