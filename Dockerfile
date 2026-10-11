# syntax=docker/dockerfile:1.7

# Stage 1: Cross-compile the static ADK Go agent binary on $BUILDPLATFORM.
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

ARG TARGETOS=linux
ARG TARGETARCH

RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    target_os="${TARGETOS:-$(go env GOOS)}" && \
    target_arch="${TARGETARCH:-$(go env GOARCH)}" && \
    GOOS="${target_os}" GOARCH="${target_arch}" \
      go build -trimpath -ldflags="-s -w" -o /out/agent ./cmd/agent

# Stage 2: Minimal pinned distroless non-root runtime image (multi-platform index digest: linux/amd64, linux/arm64).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

COPY --from=builder /out/agent /usr/local/bin/agent

USER 65532:65532
EXPOSE 9090

ENTRYPOINT ["/usr/local/bin/agent"]
CMD ["-mode=agent"]
