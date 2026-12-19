# SPDX-FileCopyrightText: 2025 INDUSTRIA DE DISEÑO TEXTIL, S.A. (INDITEX, S.A.)
#
# SPDX-License-Identifier: Apache-2.0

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

# install git and basic build tools so xk6 can fetch & build extensions
RUN apt update && apt upgrade -y && apt install -y curl procps build-essential ca-certificates

# xk6, k6 and the extension are pinned: with an exact GOTOOLCHAIN, Go no longer switches to a newer toolchain, so a
# release that raised its go directive above GOLANG_VERSION would break the build. k6 v2.3.0 is the version that
# xk6-redis v0.4.5 requires.
RUN go install go.k6.io/xk6/cmd/xk6@v1.5.3
RUN xk6 build v2.3.0 \
    --with github.com/grafana/xk6-redis@v0.4.5 \
    --output /k6

FROM debian:trixie-slim@sha256:353279db7fe205451ab3aaf24621c31ce51c344b72fc8a1e9e8003dc03833747 AS final
# iptables lets the chaos specs cut a pod off from the others from an ephemeral container that uses
# this image (a network partition), so nothing has to be installed while the specs run.
RUN apt-get update && apt-get install -y --no-install-recommends iptables \
    && rm -rf /var/lib/apt/lists/*
COPY --from=builder /k6 /usr/bin/k6
COPY k6scripts/ /scripts/
ENTRYPOINT ["/usr/bin/k6"]
