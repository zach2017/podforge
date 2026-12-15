# syntax=docker/dockerfile:1
#
# Builds two images from one context (the repository root):
#
#   --target control   dashboard + provisioner on a distroless base
#                      (no shell, no package manager, runs as uid 65532)
#   --target signer    the SSH certificate authority sidecar (and the
#                      one-shot "bootstrap" command); needs OpenSSH's
#                      ssh-keygen, so it is based on Ubuntu
#
# For production, pin every base image by digest (image@sha256:...).
#
# The two build stages run on the machine's own architecture and
# cross-compile for the target, so building for linux/amd64 nodes on an ARM
# laptop (deploy/30-images.sh with IMAGE_REGISTRY) needs no emulation for
# them.

ARG GO_IMAGE=golang:1.27-alpine
ARG NODE_IMAGE=node:22-slim
ARG CONTROL_BASE_IMAGE=gcr.io/distroless/static-debian12:nonroot
ARG SIGNER_BASE_IMAGE=ubuntu:24.04

# ---- dashboard: Tailwind CSS, fonts, static files ----------------------------
# The output is the same for every target platform.
FROM --platform=$BUILDPLATFORM ${NODE_IMAGE} AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/build.mjs ./
COPY web/src ./src
RUN npm run build

# ---- Go binaries -------------------------------------------------------------
# The module uses the standard library only: there is nothing to download.
FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
WORKDIR /src
COPY src/ ./
ARG VERSION=dev
# Set by BuildKit: the platform the image is being built for.
ARG TARGETOS
ARG TARGETARCH
ENV CGO_ENABLED=0 GOFLAGS=-mod=mod GOTOOLCHAIN=local
RUN go vet ./... \
 && GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -trimpath \
      -ldflags "-s -w -X podforge/internal/httpx.Version=${VERSION}" \
      -o /out/ ./cmd/dashboard ./cmd/provisioner ./cmd/signer ./cmd/bootstrap

# ---- control: dashboard + provisioner ----------------------------------------
FROM ${CONTROL_BASE_IMAGE} AS control
COPY --from=build /out/dashboard /out/provisioner /usr/local/bin/
COPY --from=web /web/dist /usr/share/podforge/static
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/dashboard"]

# ---- signer: SSH certificate authority ----------------------------------------
FROM ${SIGNER_BASE_IMAGE} AS signer
ARG DEBIAN_FRONTEND=noninteractive
# ssh-keygen looks up the invoking uid in /etc/passwd, so the user must exist.
RUN apt-get update \
 && apt-get install -y --no-install-recommends openssh-client \
 && rm -rf /var/lib/apt/lists/* \
 && groupadd --gid 65532 signer \
 && useradd --uid 65532 --gid 65532 --no-create-home --home-dir /nonexistent --shell /usr/sbin/nologin signer
# "bootstrap" creates the keys inside the cluster when podforge is installed
# with Helm alone (platform/); it needs ssh-keygen too, so it lives here.
COPY --from=build /out/signer /out/bootstrap /usr/local/bin/
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/signer"]
