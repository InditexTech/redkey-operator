# SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
#
# SPDX-License-Identifier: Apache-2.0

### Build stage

# Define the desired Golang version
ARG GOLANG_VERSION=1.27.2

# The base images are pinned by digest (OpenSSF Scorecard, Pinned-Dependencies). The golang image only bootstraps the
# build: GOTOOLCHAIN makes go download the exact GOLANG_VERSION toolchain, verified against sum.golang.org, so the digest
# is not tied to the Go version and GOLANG_VERSION stays the only place that sets it. Refresh the digests now and then
# for the Debian patches (the multi-arch index, not the digest of one platform):
#   docker buildx imagetools inspect golang:trixie | grep -m1 Digest
#   docker buildx imagetools inspect debian:trixie-slim | grep -m1 Digest
FROM golang:trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS builder
ARG GOLANG_VERSION
ENV GOTOOLCHAIN=go${GOLANG_VERSION}
RUN test "$(go env GOVERSION)" = "go${GOLANG_VERSION}" \
    || { echo "The Go toolchain in use ($(go env GOVERSION)) does not match GOLANG_VERSION (${GOLANG_VERSION})"; exit 1; }
ARG TARGETOS
ARG TARGETARCH

WORKDIR /workspace
# Copy the Go Modules manifests
COPY go.mod go.mod
COPY go.sum go.sum
# cache deps before building and copying source so that we don't need to re-download as much
# and so that source changes don't invalidate our downloaded layer
RUN go mod download

# Copy the go source
COPY cmd/main.go cmd/main.go
COPY api/ api/
COPY internal/ internal/

# Build
# the GOARCH has not a default value to allow the binary be built according to the host where the command
# was called. For example, if we call make docker-build in a local env which has the Apple Silicon M1 SO
# the docker BUILDPLATFORM arg will be linux/arm64 when for Apple x86 it will be linux/amd64. Therefore,
# by leaving it empty we can ensure that the container and binary shipped on it will have the same platform.
# VERSION is injected into the binary (main.version); it falls back to "dev" when not provided.
ARG VERSION=dev
RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH} go build -a -ldflags "-X main.version=${VERSION}" -o manager cmd/main.go

### Final stage

# Use a smaller base image for the final stage
FROM debian:trixie-slim@sha256:353279db7fe205451ab3aaf24621c31ce51c344b72fc8a1e9e8003dc03833747 AS final

# Install some useful tools
RUN apt update && apt upgrade -y && apt install -y curl procps

LABEL org.opencontainers.image.source="https://github.com/inditextech/redkey-operator"
LABEL org.opencontainers.image.description="Redkey Operator"

# Copy the built binary from the builder stage, use a non-root user and set entrypoint
WORKDIR /
COPY --from=builder /workspace/manager .
USER 65532:65532

ENTRYPOINT ["/manager"]
