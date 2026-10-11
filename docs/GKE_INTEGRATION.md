# Live GKE Deployment & Integration Tutorial

This guide documents the complete, verified end-to-end deployment and verification workflow on **GKE Autopilot (`1.36.4-gke.2046000`, `RAPID` channel)**.

---

## Step 0: Configure `.env`

Copy `.env.example` to `.env` and set your target `GOOGLE_CLOUD_PROJECT`:

```bash
cp .env.example .env
# Edit .env and set GOOGLE_CLOUD_PROJECT=<your-project-id>
```

> **Configuration Precedence:** Explicit shell environment variables (`export GOOGLE_CLOUD_PROJECT=...` or `GOOGLE_CLOUD_PROJECT=... make ...`) always override `.env`. If `GOOGLE_CLOUD_PROJECT` is missing or left as a placeholder, targets fail immediately with an actionable error.

---

## Step 1: Provision Infrastructure with Terraform (`terraform/environments/dev`)

All Google Cloud infrastructure (Project APIs, VPC/subnet, GKE Autopilot cluster with the managed Agent Sandbox add-on, private nodes + public control-plane endpoint, Artifact Registry repository, least-privilege IAM & Workload Identity bindings, and Cloud Monitoring dashboard) is provisioned from the single root `terraform/environments/dev` using local state (`terraform/environments/dev/terraform.tfstate`):

```bash
# Safe local validation & plan generation (uses GOOGLE_CLOUD_PROJECT and GOOGLE_CLOUD_LOCATION from .env)
make terraform-init
make terraform-validate
make terraform-plan

# Provision cloud resources (mutates Google Cloud infrastructure)
make terraform-apply
```

Configure `kubectl` credentials and verify the GKE Autopilot cluster and Agent Sandbox CRDs:

```bash
make gke-credentials
kubectl get crds | grep agents.x-k8s.io
```

Verified CRDs established by the GKE-managed Agent Sandbox add-on (`v1alpha1,v1beta1`):
- `sandboxes.agents.x-k8s.io`
- `sandboxclaims.extensions.agents.x-k8s.io`
- `sandboxtemplates.extensions.agents.x-k8s.io`
- `sandboxwarmpools.extensions.agents.x-k8s.io`

---

## Step 2: Build & Publish Multi-Architecture Images (`linux/amd64,linux/arm64`)

Because the cluster uses `enable_private_nodes = true` without Cloud NAT, nodes pull images from Artifact Registry (`${GOOGLE_CLOUD_LOCATION}-docker.pkg.dev/${GOOGLE_CLOUD_PROJECT}/${ARTIFACT_REGISTRY_REPO}`) over Private Google Access (`private_ip_google_access = true`). Publish multi-architecture manifests for `adk-agent`, `sandbox-runtime`, and mirror `sandbox-router-go:v1.0.6` into the Terraform-created Artifact Registry repository:

```bash
# Builds and pushes multi-arch adk-agent, sandbox-runtime, and mirrors sandbox-router-go:v1.0.6
make docker-push
```

---

## Step 3: Render & Deploy Kubernetes Manifests via Kustomize

Render the `dev` Kustomize overlay (`deploy/overlays/dev`) for your configured `GOOGLE_CLOUD_PROJECT` without mutating any committed YAML files, then apply the rendered manifest (`dist/k8s/dev-manifests.yaml`) to create the `agent-sandbox` namespace, ServiceAccounts, RBAC, `SandboxTemplate` (`go-runtime-template`), `SandboxWarmPool` (`go-runtime-warmpool`), `sandbox-router` deployment, `adk-agent` deployment, `NetworkPolicy` set, and Managed Service for Prometheus `PodMonitoring` resources:

```bash
# 1. Safe local render & validation (writes dist/k8s/dev-manifests.yaml without mutating deploy/)
make k8s-render
make k8s-validate

# 2. Apply rendered manifests to the cluster and wait for rollout
make k8s-deploy
```

Verify that all workloads and the warm pool reach `Running` / `Ready`:

```bash
kubectl -n agent-sandbox get deployments,pods,services,sandboxtemplates,sandboxwarmpools,podmonitoring
```

Verify that warm-pool pods carry `ownerReferences[0].kind=Sandbox` and the `agents.x-k8s.io/sandbox-name-hash` label used by the `sandbox-router` Pod-IP cache:

```bash
kubectl -n agent-sandbox get pods -l app.kubernetes.io/component=sandbox-pod \
  -o jsonpath='{range .items[*]}{.metadata.name}{"\towner="}{.metadata.ownerReferences[0].kind}{"\thash="}{.metadata.labels.agents\.x-k8s\.io/sandbox-name-hash}{"\n"}{end}'
```

---

## Step 4: Run Live GKE Integration, Vertex AI Smoke, & In-Cluster Workload Identity Tests

### A. In-Cluster Execution (Workload Identity + Projected ServiceAccount Token)
Run a prompt directly inside the deployed `adk-agent` pod:

```bash
kubectl -n agent-sandbox exec deploy/adk-agent -- \
  /usr/local/bin/agent -mode=agent \
  -prompt="Use the execute_go_code tool to run a short Go program that prints IN_CLUSTER_WORKLOAD_IDENTITY_OK=1 and report the result."
```

### B. Live GKE Agent Sandbox Integration Test Suite (`internal/sandbox`)
Tests successful execution, compilation failure classification, non-zero exit codes, execution timeout enforcement (`exit=124`), router `TokenReview` rejection (`HTTP 401`), Prometheus metrics exposition, and `SandboxClaim` deletion:

```bash
kubectl -n agent-sandbox port-forward svc/sandbox-router-svc 18080:8080 &
PF_PID=$!
trap "kill ${PF_PID} >/dev/null 2>&1 || true" EXIT

TOKEN="$(kubectl -n agent-sandbox create token adk-agent-ksa --audience=sandbox-router)"

RUN_GKE_SANDBOX_INTEGRATION_TESTS=true \
SANDBOX_NAMESPACE=agent-sandbox \
SANDBOX_WARM_POOL_NAME=go-runtime-warmpool \
SANDBOX_CONNECTIVITY=direct \
SANDBOX_DISABLE_POD_IP_ROUTING=true \
SANDBOX_ROUTER_URL=http://127.0.0.1:18080 \
SANDBOX_ROUTER_BEARER_TOKEN="${TOKEN}" \
go test -tags=gkeintegration -count=1 -v ./internal/sandbox -run TestLiveGKESandboxExecution

kill "${PF_PID}" >/dev/null 2>&1 || true
trap - EXIT
```

### C. Live Vertex AI Gemini + GKE Agent Sandbox Smoke Test (`internal/agent`)

With `GOOGLE_CLOUD_PROJECT` configured in `.env` (or exported in your shell):

```bash
kubectl -n agent-sandbox port-forward svc/sandbox-router-svc 18080:8080 &
PF_PID=$!
trap "kill ${PF_PID} >/dev/null 2>&1 || true" EXIT

TOKEN="$(kubectl -n agent-sandbox create token adk-agent-ksa --audience=sandbox-router)"

RUN_VERTEX_SMOKE_TESTS=true \
RUN_GKE_SANDBOX_INTEGRATION_TESTS=true \
SANDBOX_NAMESPACE=agent-sandbox \
SANDBOX_WARM_POOL_NAME=go-runtime-warmpool \
SANDBOX_CONNECTIVITY=direct \
SANDBOX_DISABLE_POD_IP_ROUTING=true \
SANDBOX_ROUTER_URL=http://127.0.0.1:18080 \
SANDBOX_ROUTER_BEARER_TOKEN="${TOKEN}" \
go test -tags=vertexsmoke -count=1 -v ./internal/agent

kill "${PF_PID}" >/dev/null 2>&1 || true
trap - EXIT
```

### D. Staged Concurrent Agent Load Test (`./bin/loadtest` / `make benchmark-*`)
See [Staged Concurrent Agent Load Testing Guide & Benchmark Results](LOAD_TESTING.md) for full details:

```bash
make benchmark-smoke
make benchmark-10
make benchmark-25
make benchmark-50
make benchmark-100
```

---

## Step 5: Verified Live Test Results Summary

| Verification Suite | Result | Measured Details |
| :--- | :---: | :--- |
| `TestLiveGKESandboxExecution/SuccessAndClaimCleanup` | **PASS** | `5.39s` (`stdout="gke-sandbox-ok go=go1.27.2 arch=linux/amd64 args=[alpha 42]"`, claim deleted) |
| `TestLiveGKESandboxExecution/CompileErrorAndClaimCleanup` | **PASS** | `2.94s` (`stage=compilation`, `exit=1`, claim deleted) |
| `TestLiveGKESandboxExecution/NonZeroExitAndClaimCleanup` | **PASS** | `3.96s` (`stage=run`, `exit=7`, claim deleted) |
| `TestLiveGKESandboxExecution/TimeoutAndClaimCleanup` | **PASS** | `3.17s` (`category=timeout`, `exit=124`, claim deleted) |
| `TestLiveGKESandboxExecution/RouterAuthFailureMissingToken` | **PASS** | `0.80s` (`HTTP 401` on missing bearer token) |
| `TestLiveGKESandboxExecution/MetricsEndpointAndRecordedMetrics` | **PASS** | `0.01s` (all 6 `adk_sandbox_*` metric families verified) |
| `TestVertexAIGeminiSmokeWithLocalRuntime` | **PASS** | `3.15s` (`RESULT=42`) |
| `TestVertexAIGeminiSmokeWithGKESandbox` | **PASS** | `7.49s` (`VERTEX_GKE_SANDBOX_RESULT=84 go1.27.2`, claim deleted) |
| In-Cluster `adk-agent` Workload Identity Execution | **PASS** | `2.30s` (`IN_CLUSTER_WORKLOAD_IDENTITY_OK=1`, claim deleted) |
| Staged Concurrent Load Test (`./bin/loadtest`) | **Verified** | `C=1` to `100` agents: **100%** completion with decoupled ready/exec timeouts and warm pool scaling (`0` orphaned claims). |

---

## Step 6: Repeatable Infrastructure Teardown (`make k8s-delete` & `make terraform-destroy`)

> **Important:** Preserve `terraform/environments/dev/terraform.tfstate` and `terraform/environments/dev/terraform.tfstate.backup` until you are ready to tear down the environment.

When ready to remove all Google Cloud resources created for this demo, run:

```bash
make k8s-delete
make terraform-destroy
```

- Deleting the GKE Autopilot cluster automatically removes all in-cluster Kubernetes resources in `agent-sandbox`.
- Project-level API services (`google_project_service.required`) use `disable_on_destroy = false` so destroying the demo does not disrupt other workloads in the project.
