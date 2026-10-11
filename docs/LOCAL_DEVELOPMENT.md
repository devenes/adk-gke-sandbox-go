# Local Development Guide

This repository is designed for **local-first development and verification** without requiring a live GKE cluster or mutating Google Cloud resources, while also providing CLI tools (`./bin/agent` and `./bin/loadtest`) for live GKE execution and load testing when connected to a cluster.

---

## 1. Prerequisites

- **Go:** `1.26.6+` (verified locally with `go1.27.1`)
- **Terraform:** `>= 1.6.0` (verified locally with `v1.16.4`)
- **Kustomize / kubectl:** `kustomize v5+` or `kubectl v1.30+`
- **Optional:** Docker daemon for building and running the `runtime/Dockerfile` image locally (`make test-runtime`).

---

## 2. Environment Configuration & Precedence

Copy `.env.example` to `.env` to configure your local environment and target GCP project:

```bash
cp .env.example .env
# Edit .env and set GOOGLE_CLOUD_PROJECT=<your-project-id>
```

Both `config.FromEnv()` in Go and the root `Makefile` automatically load `.env` when present using the following precedence:
1. **Explicit shell environment variables** (`export GOOGLE_CLOUD_PROJECT=...`) override `.env`.
2. **Values in `.env`** are used when not set in the shell environment.
3. **No hardcoded project fallback**: local verification (`make check`, `-mode=check`, `-mode=local-exec`, and `make observatory-local`) works without a project ID, whereas Vertex AI and live GKE/Terraform targets require a valid `GOOGLE_CLOUD_PROJECT` and fail with an actionable error if unset.

---

## 3. Common Local Workflows

### Build Binaries & Run Static Checks

```bash
make build
```

Produces:
- `./bin/agent`: ADK Go v2 Agent & CLI (`-mode=check`, `-mode=local-exec`, `-mode=verify-oci`, `-mode=agent`)
- `./bin/sandbox-runtime`: In-sandbox HTTP `:8888` Go runtime daemon (`-check`)
- `./bin/loadtest`: Staged concurrent load-test CLI (`-mode=end-to-end`, `-mode=sandbox-only`, `-concurrency=N`, `-stages=10,25,50`)

### Execute a Go Program Locally Through the In-Process Runtime & Wire Protocol (`-mode=local-exec`)

`-mode=local-exec` (or `-mode=local-protocol`) is a **local runtime/protocol test** (not a live GKE cluster test). It starts an ephemeral in-process `internal/runtime.Server`, wires `internal/sandbox.Adapter` over the HTTP `:8888` wire protocol (`POST /upload` + `POST /execute`), enforces `internal/execution.Policy`, and invokes the ADK `execute_go_code` `ToolHandler`:

```bash
./bin/agent -mode=local-exec -file=examples/hello-go/main.go -args="foo,bar"
```

### Run Deterministic Concurrent Load-Test Unit Tests Locally

You can test the concurrent load-test harness (`internal/loadtest`) against an in-process HTTP `:8888` Go runtime server (`concurrency=10`) without any GKE cluster or Vertex AI credentials:

```bash
go test -race -v ./internal/loadtest/...
```

For running `./bin/loadtest` against a live GKE Autopilot cluster, see [`docs/LOAD_TESTING.md`](LOAD_TESTING.md).

### Run the Full Local Verification Suite

```bash
make check
```

Runs:
1. `gofmt` verification (`make fmt`)
2. `go vet ./...` (`make lint`)
3. `go test -race ./...` (`make test-race`)
4. `terraform fmt -check -recursive terraform` (`make terraform-fmt`)
5. `terraform init -backend=false && terraform validate` on `bootstrap`, `environments/dev`, and all `terraform/modules/*` (`make terraform-validate`)
6. `kustomize build` on `deploy/base` and `deploy/overlays/dev` (`make k8s-validate`)
7. Binary builds (`./bin/agent`, `./bin/sandbox-runtime`, `./bin/loadtest`) and `-check` self-tests (`make build`)

### Container Image Builds & Multi-Architecture Verification

Both `Dockerfile` (`adk-agent`) and `runtime/Dockerfile` (`adk-sandbox-runtime`) use `FROM --platform=$BUILDPLATFORM` for native Go cross-compilation and multi-platform index base digests (`linux/amd64` and `linux/arm64`) so builds on an ARM Mac (`darwin/arm64`) deploy cleanly to GKE Autopilot (which defaults to `linux/amd64` nodes):

```bash
# Build current host architecture (e.g., linux/arm64 on ARM Mac) for fast local testing without x86 emulation
make docker-build-local

# Build an individual target architecture (linux/amd64 or linux/arm64)
make docker-build-amd64
make docker-build-arm64
# or: make docker-build-target TARGET_PLATFORM=linux/amd64

# Build both linux/amd64 and linux/arm64 OCI multi-platform archives (no registry push)
make docker-build-multiarch

# Inspect OCI multi-platform indexes, platform manifests, ELF binary architectures (EM_X86_64 & EM_AARCH64), and .seed-platform stamps
make docker-inspect-manifests

# Run standard local container runtime test on host architecture
make test-runtime

# Run opt-in linux/amd64 container smoke test (uses Rosetta/QEMU on ARM Mac; skips if unsupported)
make test-runtime-amd64
```
