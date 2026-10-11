# Testing Strategy & Verification Tiers

Tests are separated into deterministic offline tiers (run by default in `make check` and CI) and opt-in live cloud tiers guarded by explicit build tags and environment variables.

---

## Tier 1: Deterministic Local Unit, Security & Wire-Contract Tests (Default — No GKE / No Cloud)

Run with:

```bash
make test-race
```

### Coverage by Package

1. **`internal/config` (`config_test.go`):**
   - Defaults, environment variable parsing, DNS label/subdomain validation, URL validation, timeout ordering, Vertex AI validation, and secret redaction.
2. **`internal/logging` (`logging_test.go`):**
   - Automatic `[REDACTED]` replacement for `source`, `code`, `stdout`, `stderr`, `token`, `bearer_token`, `authorization`, and nested `slog.Group` attributes.
3. **`internal/metrics` (`metrics_test.go`):**
   - Registration and Prometheus exposition of `adk_sandbox_execution_requests_total`, `adk_sandbox_execution_duration_seconds`, `adk_sandbox_claim_provisioning_duration_seconds`, `adk_sandbox_cleanup_total`, `adk_sandbox_output_truncations_total`, and `adk_sandbox_active_executions`.
4. **`internal/execution` (`execution_test.go`):**
   - Source code validation (empty, oversized, null byte, non-`package main`, invalid AST syntax, excessive arguments), output truncation with UTF-8 preservation, and timeout clamping/classification.
5. **`internal/runtime` (`server_test.go`):**
   - Full HTTP `:8888` wire tests (`GET /`, `POST /upload`, `POST /execute`, `GET /download/`, `GET /list/`, `GET /exists/`) using the real local Go compiler:
     - Successful compile and run with CLI arguments.
     - Verification that temporary directories and staged files are completely removed after execution.
     - Compilation failure detection (`[SANDBOX_COMPILATION_ERROR]`).
     - Runtime non-zero exit code propagation.
     - Execution timeout and process-group kill (`exit_code = 124`, `timed_out = true`).
     - Output truncation when stdout exceeds `MaxOutputBytes`.
     - Arbitrary shell command rejection (`echo pwned`, `/bin/sh -c id` -> `400 Bad Request`), malformed JSON, invalid base64, and non-`package main` source rejection.
     - Oversized upload rejection (`400 Bad Request`).
     - Path traversal rejection across `/upload`, `/download/`, `/list/`, `/exists/`, and `run-go` staged filenames.
     - SDK no-redirect wire contract verification (`CheckRedirect: http.ErrUseLastResponse`) on percent-encoded paths (`GET /list/%2E`, `GET /exists/%2E`, `GET /download/sub%2Fhello.txt`).
     - Concurrent execution isolation across parallel workers (`TestRuntimeConcurrentExecutionsDoNotShareState`).
     - Architecture-safe Go stdlib cache seeding (`TestGoCacheSeedingArchitectureSafety`, `TestVerifyGoToolchainPlatform`) and multi-platform OCI manifest + ELF binary verification (`TestVerifyMultiArchOCIArchive`).
6. **`internal/sandbox` (`adapter_test.go`):**
   - Local wire-protocol execution of `Adapter` against `httptest.NewServer(runtime.NewServer(...))`.
   - Provisioning failure classification (`CategoryProvisioning`), including fail-closed rejection of invalid claimed sandbox DNS labels while still closing the claim.
   - Upload/router failure classification (`CategoryRouter`) and verification that `Close(ctx)` is **always** called on failure.
   - Cleanup failure surfacing (`CategoryCleanup`).
   - `BuildSDKOptions` explicit `RuntimeLegacyPython` and `DisablePodIPRouting=true` verification, `X-Sandbox-Pod-IP` header rejection when `DisablePodIPRouting=true`, `X-Sandbox-ID` / `X-Sandbox-Namespace` DNS-label enforcement, and `bearerTokenRoundTripper` fail-closed JWT injection (rejecting missing, unreadable, or empty/whitespace token files before dialing).
   - Kubernetes manifest and Dockerfile regression tests (`TestManifestAndRouterConfigurationConsistency`) ensuring `sandbox-router` never reverts to `allow-all`, `--cache-enabled=true` and `--cache-namespace=agent-sandbox` stay aligned with namespace-scoped Pod RBAC in `deploy/base/rbac.yaml`, `SandboxTemplate.spec.service: true` is set, no forced `kubernetes.io/arch: arm64` nodeSelector is present, both `Dockerfile` and `runtime/Dockerfile` use multi-platform index digests with `FROM --platform=$BUILDPLATFORM`, and no public `Gateway`, `HTTPRoute`, `Ingress`, `LoadBalancer`, or `NodePort` is introduced.
7. **`internal/agent` (`agent_test.go`):**
   - Full ADK Go v2 `runner.NewInMemory` + `llmagent` + `execute_go_code` `functiontool` multi-turn execution with a deterministic `model.LLM` and a local in-process `runtime.Server`.
8. **`internal/loadtest` (`loadtest_test.go`):**
   - Stage configuration parsing (`ParseStages`), latency percentile calculation (`ComputeLatencySummary`), error/rate-limit/auth/timeout classification (`ClassifyError`), stage aggregation (`SummarizeStage`), sequential stage runner (`Run` in both `end-to-end` and `sandbox-only` modes against a real in-process `runtime.Server` with `concurrency=10`), and stage stop-gate enforcement on low success rate or leaked `SandboxClaim`s.

### Local Runtime / Wire-Protocol CLI Test (`-mode=local-exec` / `-mode=local-protocol`)

```bash
./bin/agent -mode=local-exec -file=examples/hello-go/main.go -args="alpha,beta"
```

> **Classification:** `-mode=local-exec` (alias `-mode=local-protocol`) is a **local runtime and HTTP `:8888` wire-protocol test**. It exercises the ADK `execute_go_code` tool handler, `execution.Service` policy validator, `sandbox.Adapter`, and `runtime.Server` (`go build` + process execution) locally. It does **not** verify live GKE `SandboxClaim` provisioning, `sandbox-router` `TokenReview`, or `gVisor` kernel isolation.

---

## Tier 2: Container Runtime & Multi-Architecture Verification (`make test-runtime`, `make docker-inspect-manifests`, `make test-runtime-amd64`)

```bash
# 1. Host-architecture container build & hardened runtime smoke test (no x86 emulator required on ARM Mac)
make test-runtime

# 2. Multi-architecture (linux/amd64,linux/arm64) OCI build & manifest/ELF/GOCACHE inspection (no registry push)
make docker-build-multiarch
make docker-inspect-manifests

# 3. Opt-in linux/amd64 container smoke test (executes on x86_64 or via Rosetta/QEMU on ARM Mac; skips if unsupported)
make test-runtime-amd64
```

- `make test-runtime` runs `go test -v ./internal/runtime/...` and, when the local Docker daemon is running, builds both `Dockerfile` (`adk-agent:local`) and `runtime/Dockerfile` (`adk-sandbox-runtime:local`) for the host architecture (`HOST_PLATFORM=linux/$(go env GOARCH)`), verifies `-mode=check` and `-check` inside hardened containers (`--read-only`, `--cap-drop=ALL`, `--security-opt=no-new-privileges`, bounded `--tmpfs` mounts), and executes the HTTP `:8888` wire protocol against the running `adk-sandbox-runtime:local` container.
- `make docker-build-multiarch` and `make docker-inspect-manifests` build OCI multi-platform archives (`dist/images/adk-agent-oci.tar` and `dist/images/adk-sandbox-runtime-oci.tar`) for `linux/amd64,linux/arm64` without pushing to any registry, then run `-mode=verify-oci` to verify the OCI Image Index (`application/vnd.oci.image.index.v1+json`), both `linux/amd64` and `linux/arm64` manifests and configs, the compiled Go ELF binary architectures (`EM_X86_64` and `EM_AARCH64`), and the target-matched `/usr/local/share/gocache-seed/.seed-platform` stamps (`linux/amd64 go1.27.2` and `linux/arm64 go1.27.2`).
- `make test-runtime-amd64` is an opt-in `linux/amd64` container smoke test. If the local Docker environment supports `linux/amd64` execution, it verifies both `adk-agent:local` (`-mode=check`) and `adk-sandbox-runtime:local` (`-check` and live HTTP `:8888` Go compilation/execution) under `--platform linux/amd64`; otherwise it reports `SKIP amd64 container smoke test`.
- **When the local Docker daemon is not running:** Reports container image build validation as **SKIPPED**, never passed.

---

## Tier 3: Opt-In Vertex AI Gemini Smoke Tests (`vertexsmoke` — Requires Live Vertex AI)

### 3a. Vertex AI Gemini + Local In-Process Runtime (`TestVertexAIGeminiSmokeWithLocalRuntime`)

Tests real Vertex AI Gemini tool-calling against the local in-process Go runtime server (requires ADC and a valid `GOOGLE_CLOUD_PROJECT` with Vertex AI API enabled; does **not** require a GKE cluster):

```bash
RUN_VERTEX_SMOKE_TESTS=true \
GOOGLE_CLOUD_PROJECT=your-gcp-project-id \
GOOGLE_CLOUD_LOCATION=us-central1 \
GEMINI_MODEL=gemini-2.5-flash \
go test -tags=vertexsmoke -v ./internal/agent -run TestVertexAIGeminiSmokeWithLocalRuntime
```

### 3b. Vertex AI Gemini + Live GKE Agent Sandbox (`TestVertexAIGeminiSmokeWithGKESandbox`)

Tests the complete end-to-end ADK Go v2 + Vertex AI Gemini + GKE `SandboxClaim` + `sandbox-router` `TokenReview` + `gVisor` execution flow:

```bash
RUN_VERTEX_SMOKE_TESTS=true \
RUN_GKE_SANDBOX_INTEGRATION_TESTS=true \
GOOGLE_CLOUD_PROJECT=your-gcp-project-id \
GOOGLE_CLOUD_LOCATION=us-central1 \
GEMINI_MODEL=gemini-2.5-flash \
SANDBOX_NAMESPACE=agent-sandbox \
SANDBOX_TEMPLATE_NAME=go-runtime-template \
SANDBOX_WARM_POOL_NAME=go-runtime-warmpool \
SANDBOX_ROUTER_URL=http://127.0.0.1:18080 \
SANDBOX_ROUTER_BEARER_TOKEN="$(kubectl -n agent-sandbox create token adk-agent-ksa --audience=sandbox-router)" \
go test -tags=vertexsmoke -v ./internal/agent -run TestVertexAIGeminiSmokeWithGKESandbox
```

---

## Tier 4: Opt-In Live GKE Agent Sandbox Integration Test (`gkeintegration` — Requires Live GKE Autopilot Cluster)

Tests real `SandboxClaim` (`extensions.agents.x-k8s.io/v1beta1`) provisioning from a `SandboxWarmPool`, `TokenReview` authentication through `sandbox-router`, and execution inside a `gVisor` pod on a live GKE Autopilot cluster:

```bash
RUN_GKE_SANDBOX_INTEGRATION_TESTS=true \
SANDBOX_NAMESPACE=agent-sandbox \
SANDBOX_TEMPLATE_NAME=go-runtime-template \
SANDBOX_WARM_POOL_NAME=go-runtime-warmpool \
SANDBOX_CONNECTIVITY=direct \
SANDBOX_ROUTER_URL=http://127.0.0.1:18080 \
SANDBOX_ROUTER_BEARER_TOKEN="$(kubectl -n agent-sandbox create token adk-agent-ksa --audience=sandbox-router)" \
go test -tags=gkeintegration -v ./internal/sandbox -run TestLiveGKESandboxExecution
```

---

## Tier 5: Staged Concurrent Agent Load Testing (`cmd/loadtest` — Requires Live GKE Autopilot Cluster)

Evaluates concurrent independent agent executions (`10 → 25 → 50`) in either `end-to-end` mode (Vertex AI Gemini + GKE Agent Sandbox) or `sandbox-only` mode (deterministic Go program + GKE Agent Sandbox), capturing phase latencies (`p50`/`p95`/`max`), peak in-flight concurrency, and pre/post-stage `SandboxClaim` cleanup:

```bash
# 1. Start a local port-forward to sandbox-router and mint a short-lived TokenReview JWT
kubectl -n agent-sandbox port-forward svc/sandbox-router 18080:8080 &
PF_PID=$!
export SANDBOX_ROUTER_BEARER_TOKEN="$(kubectl -n agent-sandbox create token adk-agent-ksa --audience=sandbox-router --duration=30m)"

# 2. Run Stage 1 (C=10) end-to-end load test
GOOGLE_CLOUD_PROJECT=your-gcp-project-id \
GOOGLE_CLOUD_LOCATION=us-central1 \
GEMINI_MODEL=gemini-2.5-flash \
SANDBOX_NAMESPACE=agent-sandbox \
SANDBOX_TEMPLATE_NAME=go-runtime-template \
SANDBOX_WARM_POOL_NAME=go-runtime-warmpool \
SANDBOX_ROUTER_URL=http://127.0.0.1:18080 \
./bin/loadtest -mode=end-to-end -concurrency=10 -timeout=90s -output=loadtest-results.json

# 3. Run Stage 1 (C=10) sandbox-only load test
SANDBOX_NAMESPACE=agent-sandbox \
SANDBOX_TEMPLATE_NAME=go-runtime-template \
SANDBOX_WARM_POOL_NAME=go-runtime-warmpool \
SANDBOX_ROUTER_URL=http://127.0.0.1:18080 \
./bin/loadtest -mode=sandbox-only -concurrency=10 -timeout=90s -output=loadtest-sandbox-only-results.json

kill "${PF_PID}"
```

See [Staged Concurrent Load Testing Guide & Results (`docs/LOAD_TESTING.md`)](LOAD_TESTING.md) for the complete architecture, CLI reference, and verified Stage 1 (`C=10`) empirical results.
