# ADK Go + GKE Agent Sandbox Workshop

A Go-based MVP for compiling and executing AI-generated Go programs in isolated **GKE Agent Sandbox** workloads backed by **gVisor**. The agent is orchestrated with **Google ADK for Go v2** (`google.golang.org/adk/v2`) and **Gemini on Vertex AI**.

The project includes a local runtime-verification path, Terraform-managed GKE infrastructure, a live agent workflow, and a concurrent load-test harness.

## Table of contents

- [How it works](#how-it-works)
- [Key capabilities](#key-capabilities)
- [Security model](#security-model)
- [Prerequisites](#prerequisites)
- [1. Verify locally](#1-verify-locally)
- [2. Provision GKE and deploy](#2-provision-gke-and-deploy)
- [3. Run a live agent execution](#3-run-a-live-agent-execution)
- [4. Run concurrent load tests](#4-run-concurrent-load-tests)
- [Documentation](#documentation)

## How it works

```mermaid
flowchart TD
    A[ADK Go agent] --> B[execute_go_code tool]
    B --> C[Sandbox Go SDK adapter]
    C --> D[Claim warm sandbox]
    D --> E[Internal sandbox-router]
    E --> F[gVisor sandbox runtime]
    F --> G[Compile and execute Go program]
    G --> H[Return bounded output and exit status]
    H --> C
    C --> I[Delete SandboxClaim]
    I --> A
```

The agent uses one typed function tool, `execute_go_code`, to submit Go source to a warm sandbox. The sandbox runtime compiles and runs the program in an isolated per-execution directory, returns bounded results, and cleans up generated artifacts. The adapter deletes the `SandboxClaim` on exit paths.

## Key capabilities

### Go implementation

- **ADK Go v2 orchestration** (`internal/agent`): a single `llmagent` backed by Gemini on Vertex AI, using Application Default Credentials (ADC) or Workload Identity.
- **Agent Sandbox adapter** (`internal/sandbox`): uses the upstream `sigs.k8s.io/agent-sandbox/clients/go/sandbox` SDK (`v1.0.6`) to claim warm sandboxes, upload source, execute through `sandbox-router`, and clean up claims.
- **In-sandbox Go runtime** (`internal/runtime`, `cmd/sandbox-runtime`): implements the HTTP `:8888` runtime contract in a non-root container with a read-only root filesystem and pinned Go toolchain (`golang:1.27.2-bookworm`).
- **Concurrent load testing** (`internal/loadtest`, `cmd/loadtest`): benchmarks independent ADK + GKE Agent Sandbox executions in `end-to-end` and `sandbox-only` modes. Reports phase-latency histograms (`p50`, `p95`, and `max`), structured JSON results, and pre/post-run `SandboxClaim` leak checks.

The runtime uses `CGO_ENABLED=0`, `GOPROXY=off`, and `GONOSUMDB=*`; applies output bounds and process-group termination on timeout; and removes per-execution artifacts automatically.

### Infrastructure and observability

- GKE Autopilot with the GKE-managed Agent Sandbox add-on (`agent_sandbox_config { enabled = true }`).
- Terraform-managed Google Cloud infrastructure, including networking, Workload Identity, Artifact Registry, and a Cloud Monitoring dashboard.
- Prometheus metrics at `:9090/metrics`, GKE Managed Service for Prometheus `PodMonitoring` manifests, and structured JSON logging through `log/slog`.
- Automatic redaction of source code, execution streams, and tokens from application logs.

## Security model

The deployment uses defense-in-depth controls:

- Separate Kubernetes ServiceAccounts for `adk-agent-ksa`, `sandbox-router-ksa`, and `sandbox-runtime-ksa`.
- `automountServiceAccountToken: false` and no direct cloud or Kubernetes permissions for sandbox pods.
- Default-deny sandbox egress NetworkPolicy and `SandboxTemplate.spec.networkPolicyManagement: Unmanaged`.
- An internal `ClusterIP` `sandbox-router` configured with `--authz-mode=tokenreview`, `--authz-tokenreview-require-token=true`, and `--authz-tokenreview-audiences=sandbox-router`.
- The router strips the incoming `Authorization` header before forwarding requests to sandbox pods.

**Important authorization boundary:** with Agent Sandbox router `v1.0.6`, Kubernetes `TokenReview` authenticates the caller identity; it does **not** enforce per-sandbox ownership authorization. Treat access to the router and its caller credentials accordingly.

## Prerequisites

- A Google Cloud project with billing enabled and permission to create the required resources.
- Terraform, `gcloud`, `kubectl`, Docker Buildx, and a Go toolchain compatible with the repository.
- Access to Gemini on Vertex AI in the selected project and region.
- Local Google Cloud credentials for Terraform and `gcloud`. The deployed agent uses Workload Identity.

Choose a Gemini model ID that is available to your Vertex AI project. The examples below use `gemini-3.8-flash`; see the [Gemini 3.8 Flash model documentation](https://docs.cloud.google.com/gemini-enterprise-agent-platform/models/guides/gemini-3-8-flash).

## 1. Verify locally

You can build and test the runtime and its HTTP `:8888` wire protocol without provisioning a GKE cluster or configuring cloud credentials:

```bash
# Format, vet, run race-enabled unit tests, validate Terraform and Kustomize, and build binaries.
make check

# Run a local Go file through the tool handler, execution policy, sandbox adapter,
# and in-process HTTP :8888 runtime server.
./bin/agent \
  -mode=local-exec \
  -file=examples/hello-go/main.go \
  -args="alpha,beta"

# Build multi-architecture OCI archives and verify manifests, ELF binaries, and GOCACHE seeds.
make docker-build-multiarch
make docker-inspect-manifests
```

## 2. Provision GKE and deploy

All Google Cloud infrastructure is managed through Terraform in `terraform/environments/dev`.

### Provision infrastructure

```bash
cd terraform/environments/dev
cp terraform.tfvars.example terraform.tfvars
```

Edit `terraform.tfvars` and set at least `project_id` and `region` (for example, `us-central1`). Then run:

```bash
terraform init
terraform apply
cd ../../..
```

Review the Terraform plan before applying it. The resources may incur Google Cloud charges.

### Configure access and build images

Replace `your-gcp-project-id` with your project ID and use the same region configured in Terraform.

```bash
gcloud container clusters get-credentials adk-sandbox-autopilot \
  --region us-central1 \
  --project your-gcp-project-id

gcloud auth configure-docker us-central1-docker.pkg.dev --quiet

export REGISTRY="us-central1-docker.pkg.dev/your-gcp-project-id/adk-sandbox"

docker buildx build \
  --platform linux/amd64,linux/arm64 \
  -t "${REGISTRY}/adk-agent:dev" \
  -f Dockerfile \
  --push .

docker buildx build \
  --platform linux/amd64,linux/arm64 \
  -t "${REGISTRY}/adk-sandbox-runtime:dev" \
  -f runtime/Dockerfile \
  --push .
```

### Deploy Kubernetes resources

```bash
kubectl apply -k deploy/overlays/dev

kubectl -n agent-sandbox rollout status deployment/sandbox-router --timeout=180s
kubectl -n agent-sandbox rollout status deployment/adk-agent --timeout=180s
```

This overlay deploys the sandbox template and warm pool, `sandbox-router`, `adk-agent`, NetworkPolicy, and `PodMonitoring` resources.

## 3. Run a live agent execution

### Option A: Run inside the deployed agent pod

The deployed agent uses its Kubernetes identity and Workload Identity configuration:

```bash
kubectl -n agent-sandbox exec deploy/adk-agent -- \
  /app/agent -mode=agent \
  -prompt='Write a minimal Go program that prints "Hello from GKE Agent Sandbox!" and execute it using execute_go_code.'
```

### Option B: Run locally against the GKE cluster

Forward the internal router service to your local machine, then mint a short-lived token for `adk-agent-ksa` with the expected audience:

```bash
kubectl -n agent-sandbox port-forward svc/sandbox-router 18080:8080 &
PF_PID=$!

export SANDBOX_ROUTER_BEARER_TOKEN="$(kubectl -n agent-sandbox create token adk-agent-ksa --audience=sandbox-router --duration=30m)"

export GOOGLE_CLOUD_PROJECT="your-gcp-project-id"
export GOOGLE_CLOUD_LOCATION="us-central1"
export GEMINI_MODEL="gemini-3.8-flash"
export SANDBOX_NAMESPACE="agent-sandbox"
export SANDBOX_TEMPLATE_NAME="go-runtime-template"
export SANDBOX_WARM_POOL_NAME="go-runtime-warmpool"
export SANDBOX_ROUTER_URL="http://127.0.0.1:18080"

./bin/agent -mode=agent \
  -prompt='Write a minimal Go program that prints "Hello, World!" and run it with execute_go_code.'

kill "${PF_PID}"
```

Stop the port-forward when finished. The bearer token is short-lived; do not commit it, print it in logs, or share it.

## 4. Run concurrent load tests

The `./bin/loadtest` harness supports:

- `end-to-end`: exercises Vertex AI Gemini and GKE Agent Sandbox together.
- `sandbox-only`: exercises sandbox allocation and execution without calling Vertex AI.
- Concurrency levels such as **10 → 25 → 50**.
- Per-phase `p50` / `p95` / maximum latency and JSON output.
- Checks for leaked `SandboxClaim` resources before and after a test stage.

### Set up connectivity

```bash
kubectl -n agent-sandbox port-forward svc/sandbox-router 18080:8080 &
PF_PID=$!

export SANDBOX_ROUTER_BEARER_TOKEN="$(kubectl -n agent-sandbox create token adk-agent-ksa --audience=sandbox-router --duration=30m)"
export GOOGLE_CLOUD_PROJECT="your-gcp-project-id"
export GOOGLE_CLOUD_LOCATION="us-central1"
export GEMINI_MODEL="gemini-3.8-flash"
export SANDBOX_NAMESPACE="agent-sandbox"
export SANDBOX_TEMPLATE_NAME="go-runtime-template"
export SANDBOX_WARM_POOL_NAME="go-runtime-warmpool"
export SANDBOX_ROUTER_URL="http://127.0.0.1:18080"
```

### Smoke test: one end-to-end execution

```bash
./bin/loadtest \
  -mode=end-to-end \
  -stages=1 \
  -timeout=90s \
  -output=loadtest-smoke.json
```

### Run concurrency levels

Run each level sequentially to observe how latency and resource usage change as concurrency increases:

```bash
for C in 10 25 50; do
  ./bin/loadtest \
    -mode=end-to-end \
    -concurrency="${C}" \
    -timeout=90s \
    -output="loadtest-end-to-end-c${C}.json" || break
done
```

To test sandbox isolation without Vertex AI, use the same concurrency levels with `-mode=sandbox-only`:

```bash
for C in 10 25 50; do
  ./bin/loadtest \
    -mode=sandbox-only \
    -concurrency="${C}" \
    -timeout=90s \
    -output="loadtest-sandbox-only-c${C}.json" || break
done
```

When finished, stop the port-forward:

```bash
kill "${PF_PID}"
```

See the [Staged Concurrent Load Testing Guide](docs/LOAD_TESTING.md) for the complete CLI reference, architecture diagrams, and bottleneck analysis.

## Documentation

- [Staged Concurrent Load Testing Guide & Results](docs/LOAD_TESTING.md)
- [Live GKE Integration & Deployment Runbook](docs/GKE_INTEGRATION.md)
- [Architecture & Execution Lifecycle](docs/ARCHITECTURE.md)
- [Compatibility Matrix & Upstream Verification](docs/COMPATIBILITY.md)
- [Security Boundaries & Threat Controls](docs/SECURITY.md)
- [Local Development Guide](docs/LOCAL_DEVELOPMENT.md)
- [Testing Strategy & Verification Tiers](docs/TESTING.md)
- [Terraform Infrastructure Guide](docs/TERRAFORM.md)
- [Cloud Monitoring & Observability](docs/MONITORING.md)
