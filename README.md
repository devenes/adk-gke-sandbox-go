# Agent Sandbox Observatory — ADK Go + GKE Agent Sandbox Platform

A production-grade **Agent Sandbox Observatory** and benchmarking platform for compiling and executing AI-generated Go programs in isolated **GKE Agent Sandbox** (`v1beta1`) workloads. The platform combines **Google ADK for Go v2** (`google.golang.org/adk/v2`), **Gemini 2.5 Flash on Vertex AI**, the upstream **Kubernetes Agent Sandbox Go SDK** (`sigs.k8s.io/agent-sandbox v1.0.6`), and an interactive real-time web dashboard and telemetry server.

## Table of contents

- [Architecture & How It Works](#architecture--how-it-works)
- [Agent Sandbox Observatory Web Dashboard](#agent-sandbox-observatory-web-dashboard)
- [Bottleneck Diagnosis & Scaling Fixes](#bottleneck-diagnosis--scaling-fixes)
- [Live GKE Benchmark Results (1 to 100 Agents)](#live-gke-benchmark-results-1-to-100-agents)
- [Quick Start: Launch the Observatory](#quick-start-launch-the-observatory)
- [Direct `kubectl` & CLI Verification](#direct-kubectl--cli-verification)
- [Provision & Teardown GKE & Cloud Monitoring with Terraform](#provision--teardown-gke--cloud-monitoring-with-terraform)
- [Security Model](#security-model)
- [Documentation](#documentation)

## Architecture & How It Works

```mermaid
flowchart TD
    UI["Agent Sandbox Observatory SPA\n(6 Views + 1s SSE Stream)"] <-->|REST + SSE :8080| OBS["Observatory Server & Load Runner\n(internal/observatory + internal/loadtest)"]
    OBS -->|Shared K8sHelper\n100 QPS / 200 Burst| K8S["GKE Autopilot Control Plane\n(SandboxWarmPool / SandboxClaim / Sandbox v1beta1)"]
    OBS <-->|Optional Turn 1 & 2| VAI["Vertex AI Gemini 2.5 Flash"]
    OBS -->|Bearer TokenReview Auth| RTR["sandbox-router-svc:8080"]
    K8S -->|Warm Pool Handoff| WP["go-runtime-warmpool\n(Pre-warmed Pods)"]
    K8S -->|On-Demand Cold Creation| CP["go-runtime-coldpool\n(0-Replica Cold Path)"]
    RTR -->|Proxy :8080 -> :8888| RUNTIME["Isolated Sandbox Pod\n(go build + execute)"]
```

## Agent Sandbox Observatory Web Dashboard

The embedded single-page application (`internal/observatory/ui`, served at `http://localhost:8080`) provides 6 purpose-built operational views updated every second via Server-Sent Events (`/api/v1/stream`):

1. **01 Overview**: Live GKE cluster health (`adk-sandbox-autopilot` / `us-central1`), non-overlapping 5-state sandbox lifecycle breakdown (`Warm Pool Ready`, `Claimed (Warm-Backed)`, `Claimed (Cold-Started)`, `Warm Pool Replenishing`, `Provisioning (Cold)`), inline warm-pool replica scaler (`0..25`), and bottleneck diagnosis cards.
2. **02 Benchmark Lab**: Interactive controls for **Agent Task Count** (`1, 2, 5, 10, 25, 50, 100`), **Allocation Strategy** (`Warm Pool`, `Cold Start`, `Mixed 50/50`), **Bounded Worker Concurrency** (`1..50`), **Pre-Run Warm Pool Target** (`0..25`), **Workload Mode** (`Deterministic Go Hello-World` vs. `Full ADK + Vertex AI Gemini 2.5 Flash`), and a live **Capacity & Wave Advisor**.
3. **03 Live Run & Stages**: Real-time ~1s progress bar, 10 live task counters (`Requested`, `Queued`, `Started`, `Provisioning`, `Executing`, `Completed`, `Succeeded`, `Failed`, `Warm Claimed`, `Cold Claimed`), 1s SVG concurrency/pool timeline chart, per-stage latency percentile chart (`p50`, `p95`, `p99`), and a clickable **12-Stage Lifecycle Waterfall Drawer** for every task.
4. **04 Sandbox Explorer**: Live Kubernetes resource inventory (`SandboxWarmPool`, `SandboxTemplate`, `Sandbox`, `SandboxClaim`, `Pod`) with state/origin filters and a clickable **Kubernetes Resource Inspector Drawer** displaying K8s conditions, Pod IPs, node placement, events, and copyable `kubectl` commands.
5. **05 History & Comparison**: Persistent benchmark ledger (`data/benchmark-history.json`, pre-seeded with the pre-fix `C=10` baselines and full 1–100 agent benchmark ladder) and side-by-side comparison engine computing `p50`/`p95`/`p99` deltas and speedup multipliers (`x` faster).
6. **06 Events & Observability**: Dual live event streams (Kubernetes namespace events + benchmark lifecycle events), copyable `kubectl` verification commands, 12-panel Google Cloud Monitoring dashboard link, and a live `/metrics` Prometheus scraper.

## Bottleneck Diagnosis & Scaling Fixes

Investigation of the initial `C=10` failures (`30%` success in `end-to-end` mode, `40%` in `sandbox-only` mode) identified three compounding bottlenecks, all of which are resolved:

1. **Decoupled Provisioning vs. Execution Timeouts (`internal/execution`, `internal/sandbox`)**:
   - *Before*: A single `15s` `EXECUTION_TIMEOUT` wrapped both `claimFactory(ctx)` (`CreateAndWait`) and `sb.Write + sb.Run`, causing any task waiting `>12.5s` for cold pod creation to time out during `go build`.
   - *Fix*: `Policy.ProvisioningTimeout` (`SANDBOX_READY_TIMEOUT`, `120s–240s`) governs `SandboxClaim` readiness, while a fresh `ExecTimeout` (`30s`) starts only after the sandbox is `Ready=True`.
2. **Shared High-Throughput Kubernetes Client (`100 QPS / 200 Burst`)**:
   - *Before*: `client-go` defaulted to `5 QPS / 10 Burst`, throttling concurrent `SandboxClaim` create/watch calls at `C >= 10`.
   - *Fix*: `sandbox.LoadKubeRestConfig` configures `100 QPS / 200 Burst` and shares a single `*k8ssandbox.K8sHelper` across all concurrent claim workers and the cluster inspector.
3. **Comparable Warm-Pool vs. Cold-Start Pathways & Bounded Concurrency (`deploy/base`, `internal/loadtest`)**:
   - *Fix*: Added `go-runtime-coldpool` (`replicas: 0`, referencing `go-runtime-template`) alongside `go-runtime-warmpool` (`replicas: 5` default, dynamically scalable `0..25`), and decoupled total `RequestedAgents` (`1..100`) from bounded worker `Concurrency` (`1..50`).

## Live GKE Benchmark Results (1 to 100 Agents)

Measured on live GKE Autopilot cluster `adk-sandbox-autopilot` (`us-central1`):

| Benchmark Run | Strategy | Mode | Scale (`Tasks / C`) | Success Rate | Warm / Cold Split | Claim Latency `p50` | Code Exec `p50` | End-to-End `p50` | Claim Speedup vs. Cold |
| :--- | :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| *Pre-Fix Baseline (`baseline-pre-fix-sandbox-c10`)* | `warm-pool` (Pool=2) | `sandbox-only` | `10 / C=10` | `40.0% (4/10)` | `2W / 8C` | `13,221.7 ms` | `1,436.4 ms` | `15,235.7 ms` | *50%+ Timed Out* |
| *Pre-Fix Baseline (`baseline-pre-fix-e2e-c10`)* | `warm-pool` (Pool=2) | `end-to-end` | `10 / C=10` | `30.0% (3/10)` | `2W / 8C` | `15,239.2 ms` | `2,840.6 ms` | `18,767.1 ms` | *70% Timed Out* |
| `run-125434-1a-c1` | `warm-pool` | `sandbox-only` | `1 / C=1` | **100.0% (1/1)** | `1W / 0C` | **1,271.9 ms** | `2,503.2 ms` | **3,989.5 ms** | **7.50x faster** |
| `run-125445-1a-c1` | `cold-start` | `sandbox-only` | `1 / C=1` | **100.0% (1/1)** | `0W / 1C` | `9,538.9 ms` | `1,451.5 ms` | `11,215.5 ms` | `1.00x (baseline)` |
| `run-125502-2a-c2` | `warm-pool` | `sandbox-only` | `2 / C=2` | **100.0% (2/2)** | `2W / 0C` | **1,438.8 ms** | `2,188.7 ms` | **3,849.1 ms** | **5.48x faster** |
| `run-125514-2a-c2` | `cold-start` | `sandbox-only` | `2 / C=2` | **100.0% (2/2)** | `0W / 2C` | `7,878.2 ms` | `1,610.4 ms` | `9,707.0 ms` | `1.00x (baseline)` |
| `run-125531-5a-c5` | `warm-pool` | `sandbox-only` | `5 / C=5` | **100.0% (5/5)** | `5W / 0C` | **2,608.2 ms** | `3,410.0 ms` | **6,335.1 ms** | **3.59x faster** |
| `run-125545-5a-c5` | `cold-start` | `sandbox-only` | `5 / C=5` | **100.0% (5/5)** | `0W / 5C` | `9,355.8 ms` | `1,960.3 ms` | `11,620.8 ms` | `1.00x (baseline)` |
| `run-125638-10a-c10` | `warm-pool` | `sandbox-only` | `10 / C=10` | **100.0% (10/10)** | `10W / 0C` | **3,153.9 ms** | `3,741.9 ms` | **7,341.8 ms** | **6.10x faster** |
| `run-125654-10a-c10` | `cold-start` | `sandbox-only` | `10 / C=10` | **100.0% (10/10)** | `0W / 10C` | `19,224.1 ms` | `1,876.6 ms` | `21,265.3 ms` | `1.00x (baseline)` |
| `run-125738-10a-c10` | `mixed` (50/50) | `sandbox-only` | `10 / C=10` | **100.0% (10/10)** | `5W / 5C` | **2,908.3 ms (W)** vs `11,650.9 ms (C)` | `2,295.9 ms` | **6,949.3 ms** | **4.01x in-run** |
| `run-125807-10a-c10` | `warm-pool` | `end-to-end` (Gemini) | `10 / C=10` | **100.0% (10/10)** | `10W / 0C` | **1,762.8 ms** | `2,019.5 ms` | **7,482.7 ms** | **+70% success vs pre-fix** |
| `run-125857-25a-c25` | `warm-pool` (Pool=15) | `sandbox-only` | `25 / C=25` | **100.0% (25/25)** | `15W / 10C` | **4,471.2 ms** | `6,739.9 ms` | **11,865.9 ms** | **3.47x faster** |
| `run-130310-25a-c25` | `cold-start` | `sandbox-only` | `25 / C=25` | **100.0% (25/25)** | `0W / 25C` | `15,530.7 ms` | `2,612.7 ms` | `18,399.4 ms` | `1.00x (baseline)` |
| `run-125936-50a-c25` | `warm-pool` (2 Waves) | `sandbox-only` | `50 / C=25` | **100.0% (50/50)** | `38W / 12C` | `18,947.6 ms` (`11.7s` W) | `2,865.9 ms` | `22,190.6 ms` | **100% completion** |
| `run-130049-100a-c25` | `warm-pool` (4 Waves) | `sandbox-only` | `100 / C=25` | **100.0% (100/100)** | `87W / 13C` | `18,297.2 ms` (`17.2s` W) | `2,808.9 ms` | `22,400.0 ms` | **0.99 tasks/s sustained** |

## Project Configuration (`.env` & Precedence)

All Go binaries (`./bin/agent`, `./bin/loadtest`) and `Makefile` targets read project configuration from a single local `.env` file (excluded from git) or exported shell environment variables.

### Configuration Precedence

1. **Explicit shell environment variables** (e.g., `export GOOGLE_CLOUD_PROJECT=my-proj` or `GOOGLE_CLOUD_PROJECT=my-proj make ...`) always take highest precedence.
2. **Local `.env` file** in the repository root.
3. **No hardcoded project fallback**: targets that require a GCP project fail fast with an actionable error if `GOOGLE_CLOUD_PROJECT` is unset or left at `your-gcp-project-id`.

### Initial `.env` Setup

```bash
cp .env.example .env
# Edit .env and set GOOGLE_CLOUD_PROJECT=<your-gcp-project-id>
```

| Variable | Required | Default | Description |
| :--- | :---: | :--- | :--- |
| `GOOGLE_CLOUD_PROJECT` | **Yes** *(for cloud/cluster targets)* | *(none)* | Target Google Cloud project ID |
| `GOOGLE_CLOUD_LOCATION` | No | `us-central1` | Region for Vertex AI, GKE Autopilot, and Artifact Registry |
| `GEMINI_MODEL` | No | `gemini-2.5-flash` | Vertex AI Gemini model name |
| `GKE_CLUSTER_NAME` | No | `adk-sandbox-autopilot` | GKE Autopilot cluster name |
| `ARTIFACT_REGISTRY_REPO` | No | `adk-sandbox` | Artifact Registry Docker repository ID |
| `AGENT_GSA_NAME` | No | `adk-sandbox-agent` | Google Service Account name bound via Workload Identity |
| `SANDBOX_NAMESPACE` | No | `agent-sandbox` | Kubernetes namespace for sandboxes, warm pools, and router |

## Quick Start: Launch the Observatory

### Safe Local Verification & Manifest Rendering (No Cloud Mutations)

```bash
# 1. Run all formatting, vet, race-enabled unit tests, Terraform/K8s validation, and binary builds
make check

# 2. Render Kustomize manifests for your configured GOOGLE_CLOUD_PROJECT to dist/k8s/dev-manifests.yaml
#    (Stages in a temp directory without modifying tracked files in deploy/)
make k8s-render

# 3. Start the Observatory Web UI & API Server completely offline using the in-process Go runtime:
make observatory-local

# 4. Or connect the local Observatory server to your active GKE cluster on http://localhost:8080:
make observatory
```

### Port-Forward Directly to the In-Cluster Observatory (`adk-agent-svc`)

When running on GKE, `deployment/adk-agent` serves the full Observatory UI and API on `:8080` while Google Cloud Managed Service for Prometheus (`PodMonitoring/adk-agent-monitoring`) scrapes its `:9090/metrics` endpoint every `30s`:

```bash
kubectl -n agent-sandbox port-forward svc/adk-agent-svc 8080:8080
```

Open **`http://localhost:8080`** in your browser to inspect the live GKE cluster, scale the warm pool, launch benchmarks (`1, 2, 5, 10, 25, 50, 100` agents), and compare runs.

## Direct `kubectl` & CLI Verification

```bash
# Inspect live Agent Sandbox CRDs, Warm Pools, Templates, Sandboxes, Claims, and Pods
make status

# Watch real-time SandboxClaim, Sandbox, and Pod creation/deletion during a benchmark
make sandbox-watch

# Run CLI benchmarks against the configured project/cluster (saved to data/benchmark-history.json)
make benchmark-smoke
make benchmark-10
make benchmark-25
make benchmark-50
make benchmark-100
```

## Cloud Provisioning, Deployment & Teardown Workflow (Mutates Cloud Resources)

All cloud commands below automatically read `GOOGLE_CLOUD_PROJECT` and `GOOGLE_CLOUD_LOCATION` from `.env` (or explicit shell overrides):

```bash
# 1. Initialize and plan Terraform infrastructure (GKE Autopilot, Artifact Registry, IAM, Monitoring)
make terraform-init
make terraform-plan

# 2. Apply Terraform infrastructure (creates Google Cloud resources)
make terraform-apply

# 3. Fetch GKE cluster credentials into local kubeconfig
make gke-credentials

# 4. Build and push multi-arch images (adk-agent, sandbox-runtime, sandbox-router-go) to Artifact Registry
make docker-push

# 5. Render and deploy Kubernetes manifests to the GKE cluster
make k8s-deploy

# 6. Teardown Kubernetes workloads and destroy Terraform-managed Google Cloud resources when done
make k8s-delete
make terraform-destroy
```

## Security Model

- Separate least-privilege Kubernetes ServiceAccounts (`adk-agent-ksa`, `sandbox-router-ksa`, `sandbox-runtime-ksa`).
- `automountServiceAccountToken: false` and `runAsNonRoot: true` (`UID/GID 65532`) with read-only root filesystem and dropped `ALL` capabilities on all sandbox pods.
- Default-deny sandbox egress `NetworkPolicy` and `TokenReview`-authenticated `sandbox-router`.

## Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — System & Observatory architecture
- [`docs/LOAD_TESTING.md`](docs/LOAD_TESTING.md) — Root-cause diagnosis, 12-stage lifecycle metrics, and 1–100 agent benchmark analysis
- [`docs/MONITORING.md`](docs/MONITORING.md) — Prometheus metrics and 12-tile Google Cloud Monitoring dashboard
- [`docs/GKE_INTEGRATION.md`](docs/GKE_INTEGRATION.md) — GKE Agent Sandbox CRD integration
- [`docs/SECURITY.md`](docs/SECURITY.md) — Defense-in-depth security controls
- [`docs/TERRAFORM.md`](docs/TERRAFORM.md) — Terraform infrastructure modules & teardown workflow
- [`docs/TESTING.md`](docs/TESTING.md) — Automated unit, race, and integration test suite
