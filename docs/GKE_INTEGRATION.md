# Live GKE Deployment & Integration Tutorial

This guide documents the complete, verified end-to-end deployment and verification workflow on **GKE Autopilot (`1.36.4-gke.2046000`, `RAPID` channel)** in project `your-gcp-project-id` (`us-central1`).

---

## Step 1: Provision Infrastructure with Terraform (`terraform/environments/dev`)

All Google Cloud infrastructure (Project APIs, VPC/subnet, GKE Autopilot cluster with the managed Agent Sandbox add-on, private nodes + public control-plane endpoint, Artifact Registry repository, least-privilege IAM & Workload Identity bindings, and Cloud Monitoring dashboard) is provisioned from the single root `terraform/environments/dev` using local state (`terraform/environments/dev/terraform.tfstate`):

```bash
terraform -chdir=terraform/environments/dev init
terraform -chdir=terraform/environments/dev validate

terraform -chdir=terraform/environments/dev plan \
  -var="project_id=your-gcp-project-id" \
  -var="region=us-central1" \
  -out=tfplan

terraform -chdir=terraform/environments/dev apply tfplan
rm -f terraform/environments/dev/tfplan
```

Configure `kubectl` credentials and verify the GKE Autopilot cluster and Agent Sandbox CRDs:

```bash
gcloud container clusters get-credentials adk-sandbox-autopilot \
  --region=us-central1 \
  --project=your-gcp-project-id

kubectl get crds | grep agents.x-k8s.io
```

Verified CRDs established by the GKE-managed Agent Sandbox add-on (`v1alpha1,v1beta1`):
- `sandboxes.agents.x-k8s.io`
- `sandboxclaims.extensions.agents.x-k8s.io`
- `sandboxtemplates.extensions.agents.x-k8s.io`
- `sandboxwarmpools.extensions.agents.x-k8s.io`

---

## Step 2: Build & Publish Multi-Architecture Images (`linux/amd64,linux/arm64`)

Because the cluster uses `enable_private_nodes = true` without Cloud NAT, nodes pull images from Artifact Registry (`us-central1-docker.pkg.dev`) over Private Google Access (`private_ip_google_access = true`). Publish multi-architecture manifests for `adk-agent`, `sandbox-runtime`, and mirror `sandbox-router-go:v1.0.6` into the Terraform-created Artifact Registry repository:

```bash
export REGISTRY_URL="$(terraform -chdir=terraform/environments/dev output -raw artifact_registry_url)"
gcloud auth configure-docker us-central1-docker.pkg.dev --quiet

# 1. Build and push the multi-arch Go ADK Agent image (linux/amd64,linux/arm64)
docker buildx build --platform linux/amd64,linux/arm64 \
  -f Dockerfile \
  -t "${REGISTRY_URL}/adk-agent:v0.1.0" \
  --push .

# 2. Build and push the multi-arch Go Sandbox Runtime image (linux/amd64,linux/arm64)
docker buildx build --platform linux/amd64,linux/arm64 \
  -f runtime/Dockerfile \
  -t "${REGISTRY_URL}/sandbox-runtime:v0.1.0" \
  --push .

# 3. Mirror multi-arch upstream sandbox-router-go:v1.0.6 into Artifact Registry for private GKE nodes
docker buildx imagetools create \
  -t "${REGISTRY_URL}/sandbox-router-go:v1.0.6" \
  registry.k8s.io/agent-sandbox/sandbox-router-go:v1.0.6
```

---

## Step 3: Deploy Kubernetes Manifests via Kustomize

Apply the `dev` Kustomize overlay (`deploy/overlays/dev`) to create the `agent-sandbox` namespace, ServiceAccounts, RBAC, `SandboxTemplate` (`go-runtime-template`), `SandboxWarmPool` (`go-runtime-warmpool`), `sandbox-router` deployment, `adk-agent` deployment, `NetworkPolicy` set, and Managed Service for Prometheus `PodMonitoring` resources:

```bash
kubectl apply -k deploy/overlays/dev
kubectl -n agent-sandbox rollout status deployment/sandbox-router --timeout=180s
kubectl -n agent-sandbox rollout status deployment/adk-agent --timeout=180s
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

```bash
kubectl -n agent-sandbox port-forward svc/sandbox-router-svc 18080:8080 &
PF_PID=$!
trap "kill ${PF_PID} >/dev/null 2>&1 || true" EXIT

TOKEN="$(kubectl -n agent-sandbox create token adk-agent-ksa --audience=sandbox-router)"

RUN_VERTEX_SMOKE_TESTS=true \
RUN_GKE_SANDBOX_INTEGRATION_TESTS=true \
GOOGLE_CLOUD_PROJECT=your-gcp-project-id \
GOOGLE_CLOUD_LOCATION=us-central1 \
GEMINI_MODEL=gemini-2.5-flash \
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

### D. Staged Concurrent Agent Load Test (`./bin/loadtest`)
See [Staged Concurrent Agent Load Testing Guide & Benchmark Results](LOAD_TESTING.md) for full details:

```bash
make build
./bin/loadtest -concurrency=1 -timeout=60s -mode=end-to-end -output=/tmp/loadtest-smoke.json
./bin/loadtest -stages=10,25,50 -timeout=90s -mode=end-to-end -output=loadtest-results.json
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
| Staged Concurrent Load Test (`./bin/loadtest`) | **Verified** | `C=1`: **100%** (`7.94s`); `C=10`: **30%** `end-to-end` / **40%** `sandbox-only` (warm pool `replicas: 2` + `15s` timeout bottleneck identified; `0` orphaned claims). |

---

## Step 6: Repeatable Infrastructure Teardown (`terraform destroy`)

> **Important:** Preserve `terraform/environments/dev/terraform.tfstate` and `terraform/environments/dev/terraform.tfstate.backup` until you are ready to tear down the environment.

When ready to remove all Google Cloud resources created for this demo, run:

```bash
terraform -chdir=terraform/environments/dev destroy \
  -var="project_id=your-gcp-project-id" \
  -var="region=us-central1"
```

- Deleting the GKE Autopilot cluster automatically removes all in-cluster Kubernetes resources in `agent-sandbox`.
- Project-level API services (`google_project_service.required`) use `disable_on_destroy = false` so destroying the demo does not disrupt other workloads in the project.
