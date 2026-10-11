# syntax=docker/dockerfile:1.7

# Stage 1: Cross-compile the static sandbox-runtime HTTP daemon binary and target-matched stdlib GOCACHE seed on $BUILDPLATFORM.
FROM --platform=$BUILDPLATFORM golang:1.27.2-bookworm@sha256:5cf287a799e6b94384bad13d16b14904c531f51ba65792237e122ce42b392f61 AS builder

WORKDIR /src
ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local \
    GOPROXY=https://proxy.golang.org,direct

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

COPY cmd/ ./cmd/
COPY internal/ ./internal/

RUN groupadd --gid 65532 sandbox && \
    useradd --uid 65532 --gid 65532 --create-home --home-dir /home/sandbox --shell /usr/sbin/nologin sandbox && \
    mkdir -p /out/rootfs/etc \
             /out/rootfs/home/sandbox \
             /out/rootfs/tmp/sandbox-workspace \
             /out/rootfs/tmp/gocache \
             /out/rootfs/usr/local/bin \
             /out/rootfs/usr/local/share/gocache-seed && \
    cp /etc/passwd /etc/group /out/rootfs/etc/ && \
    chown -R 65532:65532 /out/rootfs/home/sandbox \
                         /out/rootfs/tmp/sandbox-workspace \
                         /out/rootfs/tmp/gocache \
                         /out/rootfs/usr/local/share/gocache-seed

ARG TARGETOS=linux
ARG TARGETARCH

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    target_os="${TARGETOS:-$(go env GOOS)}" && \
    target_arch="${TARGETARCH:-$(go env GOARCH)}" && \
    go_ver="$(go env GOVERSION)" && \
    GOOS="${target_os}" GOARCH="${target_arch}" \
      go build -trimpath -ldflags="-s -w" -o /out/rootfs/usr/local/bin/sandbox-runtime ./cmd/sandbox-runtime && \
    mkdir -p /out/gocache-seed && \
    CGO_ENABLED=0 GOOS="${target_os}" GOARCH="${target_arch}" GOTOOLCHAIN=local GOPROXY=off GOCACHE=/out/gocache-seed \
      /usr/local/go/bin/go build -trimpath \
      fmt os time strings strconv math sort sync encoding/json bytes io errors context regexp crypto/sha256 && \
    printf "%s/%s %s\n" "${target_os}" "${target_arch}" "${go_ver}" > /out/gocache-seed/.seed-platform && \
    cp /out/gocache-seed/.seed-platform /out/rootfs/usr/local/share/gocache-seed/.seed-platform && \
    chown 65532:65532 /out/gocache-seed/.seed-platform /out/rootfs/usr/local/share/gocache-seed/.seed-platform

# Stage 2: Minimal pinned Go runtime image for compiling and running stdlib Go programs inside GKE Agent Sandbox (gVisor).
FROM golang:1.27.2-bookworm@sha256:5cf287a799e6b94384bad13d16b14904c531f51ba65792237e122ce42b392f61

COPY --from=builder --chown=65532:65532 /out/gocache-seed /usr/local/share/gocache-seed
COPY --from=builder /out/rootfs/ /

ENV SANDBOX_RUNTIME_LISTEN_ADDR=":8888" \
    SANDBOX_RUNTIME_WORKSPACE_DIR="/tmp/sandbox-workspace" \
    SANDBOX_RUNTIME_GO_BINARY="/usr/local/go/bin/go" \
    GOCACHE="/tmp/gocache" \
    GOPROXY="off" \
    GONOSUMDB="*" \
    GOTOOLCHAIN="local" \
    CGO_ENABLED="0"

WORKDIR /tmp/sandbox-workspace
USER 65532:65532
EXPOSE 8888

ENTRYPOINT ["/usr/local/bin/sandbox-runtime"]
