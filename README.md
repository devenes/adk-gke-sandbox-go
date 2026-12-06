# Agent Sandbox Observatory

[![CI](https://github.com/devenes/adk-gke-sandbox-go/actions/workflows/ci.yml/badge.svg)](https://github.com/devenes/adk-gke-sandbox-go/actions/workflows/ci.yml)
[![Go Version](https://img.shields.io/github/go-mod/go-version/devenes/adk-gke-sandbox-go?logo=go&color=00ADD8)](go.mod)
[![GKE Autopilot](https://img.shields.io/badge/GKE-Autopilot-326CE5?logo=googlecloud&logoColor=white)](https://cloud.google.com/kubernetes-engine)
[![Google ADK](https://img.shields.io/badge/Google%20ADK-Go%20v2-4285F4?logo=google&logoColor=white)](https://github.com/google/adk-go)
[![Vertex AI](https://img.shields.io/badge/Vertex%20AI-Gemini%202.5-4285F4?logo=googlecloud&logoColor=white)](https://cloud.google.com/vertex-ai)
[![License: MIT](https://img.shields.io/badge/License-MIT-green.svg)](LICENSE)

**Benchmark, compare, and observe isolated workloads running on GKE Agent Sandbox.**

Agent Sandbox Observatory is a Go-based benchmarking and observability platform for measuring sandbox lifecycle performance on Google Kubernetes Engine (GKE). It combines Google ADK for Go, Vertex AI Gemini, the upstream Kubernetes Agent Sandbox Go SDK, and a live web dashboard to make sandbox allocation, execution, pool capacity, and failures visible.

<p align="center">
  <img src="docs/assets/Cloud-Native%20AI%20Pipeline%20Harbor.png" alt="Cloud-Native AI Pipeline Harbor" width="100%">
</p>

[Architecture](#architecture) · [Dashboard](#observatory-dashboard) · [Benchmark results](#benchmark-results) · [Quick start](#quick-start) · [Kubernetes operations](#kubernetes-operations) · [Terraform](#google-cloud-and-terraform) · [Documentation](#documentation)

> **Benchmark note:** Results below are measurements recorded on one GKE Autopilot environment, not performance guarantees or an SLA. Results depend on cluster capacity, image state, region, quotas, concurrency, and warm-pool configuration. See [`docs/LOAD_TESTING.md`](docs/LOAD_TESTING.md) for methodology and detailed runs.

## Why this project?

Cold-starting an isolated environment for every agent task can add substantial latency. A warm pool can reduce allocation time, but it introduces capacity, replenishment, and resource-cost trade-offs. Observatory makes those trade-offs measurable instead of hiding them behind a single end-to-end duration.

### Highlights

- **Live operations dashboard** — cluster health, sandbox lifecycle states, pool capacity, benchmark progress, events, and metrics.
- **Warm vs. cold comparisons** — run equivalent workloads against pre-warmed capacity, a cold-start path, or a mixed strategy.
- **Configurable load tests** — request 1–100 tasks independently from the worker concurrency limit.
- **Lifecycle timing** — track provisioning separately from code execution and total task duration.
- **Sandbox Explorer** — inspect SandboxWarmPool, SandboxTemplate, Sandbox, SandboxClaim, and backing Pods.
- **Run history** — retain benchmark results and compare latency percentiles across runs.
- **Kubernetes-native inspection** — correlate UI state with real resources, events, logs, and `kubectl` output.
- **Cloud Monitoring** — provision a custom dashboard with Terraform and expose application Prometheus metrics.
- **Isolation-first runtime** — run the deterministic Go hello-world workload inside isolated sandbox Pods; optionally exercise the ADK + Vertex AI flow.

## Architecture

The diagram below details the interaction flow between the cloud-native pipeline components shown in the harbor overview:

```mermaid
flowchart TD
    UI[Observatory Web UI] <-->|REST + SSE| API[Go Observatory API]
    API --> RUNNER[Benchmark Runner]
    RUNNER --> SDK[Agent Sandbox Go SDK]
    SDK --> GKE[GKE Agent Sandbox APIs]
    GKE --> WARM[Warm Pool]
    GKE --> COLD[Cold-start Sandbox]
    WARM --> POD[Isolated Sandbox Pod]
    COLD --> POD
    RUNNER -. optional agent workflow .-> ADK[Google ADK for Go]
    ADK --> VAI[Vertex AI Gemini]
    API --> METRICS[Prometheus Metrics]
    METRICS --> CM[Cloud Monitoring]
    GKE --> INV[Live Kubernetes Inventory]
    INV --> API
```

### Request lifecycle

1. Submit a benchmark with a task count, concurrency bound, strategy, and execution mode.
2. The Go benchmark runner allocates sandboxes through the Agent Sandbox SDK.
3. The selected sandbox becomes ready; the task is executed inside the isolated runtime.
4. The runner records lifecycle timestamps, task results, errors, and latency measurements.
5. The UI receives live progress updates and displays the final result for comparison.

Provisioning, execution, and total task duration are measured separately. A requested task, a created resource, a Ready sandbox, and a successfully completed task are different states and are reported separately.

## Observatory dashboard

Start the server and open [`http://localhost:8080`](http://localhost:8080). The embedded single-page application has six main views:

| View | What it shows |
| --- | --- |
| **Overview** | Cluster health, sandbox lifecycle breakdown, warm-pool target vs. readiness, and capacity signals. |
| **Benchmark Lab** | Task count, concurrency, warm/cold/mixed strategy, pool target, and deterministic Go or ADK + Gemini workload. |
| **Live Run** | Near-real-time task counters, throughput, latency percentiles, lifecycle timeline, and per-task details. |
| **Sandbox Explorer** | Live Kubernetes inventory, resource conditions, Pod placement, events, and copyable `kubectl` commands. |
| **History & Comparison** | Persisted runs and side-by-side latency and success comparisons. |
| **Events & Observability** | Benchmark and Kubernetes events, Prometheus metrics, and the Cloud Monitoring dashboard link. |

Progress is streamed through Server-Sent Events (SSE). UI status is intended to reflect observed backend and Kubernetes state; it should not be interpreted as proof of successful execution until the task result is complete.

## Benchmark results

The following selected runs are recorded in the project's benchmark output. Latencies are p50 values from those runs.

| Scenario | Tasks / concurrency | Result | Claim/provisioning p50 | Task lifecycle p50 |
| --- | ---: | ---: | ---: | ---: |
| Warm pool | 10 / 10 | 10/10 succeeded | 3.15 s | 7.34 s |
| Cold start | 10 / 10 | 10/10 succeeded | 19.22 s | 21.27 s |
| Mixed, 50% warm / 50% cold | 10 / 10 | 10/10 succeeded | 2.91 s warm; 11.65 s cold | 6.95 s |
| ADK + Gemini end-to-end | 10 / 10 | 10/10 succeeded | 1.76 s | 7.48 s |
| Warm pool with replenishment | 25 / 25 | 25/25 succeeded; 15 warm-backed and 10 cold-started | 4.47 s | 11.87 s |
| Cold start | 25 / 25 | 25/25 succeeded | 15.53 s | 18.40 s |
| Warm pool, multiple waves | 50 / 25 | 50/50 succeeded | — | 22.19 s; 0.80 tasks/s reported |
| Warm pool, multiple waves | 100 / 25 | 100/100 succeeded | — | 22.40 s; 0.99 tasks/s reported |

The recorded post-fix test ladder totals **256 successful tasks out of 256**, with no timeouts, rate-limit errors, or leaked claims reported in the test summary. The 50- and 100-task runs use a concurrency limit of 25; they do **not** mean that 50 or 100 tasks executed simultaneously. Most 1–100 task scale results use the deterministic sandbox-only workload. The 10-task ADK + Gemini result is a separate end-to-end scenario.

### What the benchmark exposed

The initial 10-task tests had a 40% success rate in sandbox-only mode and a 30% success rate in ADK + Gemini end-to-end mode. The investigation identified three contributing factors:

1. **Coupled provisioning and execution timeout:** sandbox creation and readiness consumed the same 15-second execution deadline. Provisioning now has a separate readiness timeout, and execution gets its own deadline after the sandbox is ready.
2. **Kubernetes client throttling:** the default client-side rate limiter was too restrictive for concurrent claims. The load-test path now uses a shared Kubernetes helper with a higher configured QPS/burst limit.
3. **Pool size and concurrency were coupled:** the workload needed separate controls for total tasks and simultaneous workers, plus comparable warm and cold paths. The runner now separates requested task count from bounded concurrency and includes a zero-replica cold-start pool.

See [`docs/LOAD_TESTING.md`](docs/LOAD_TESTING.md) for the complete run table, measurement definitions, and operational caveats.

## Quick start

### Prerequisites

- Go toolchain compatible with `go.mod`
- Google Cloud CLI (`gcloud`)
- `kubectl` and Kustomize support
- Terraform
- Docker with Buildx for building and publishing multi-architecture images
- Access to a Google Cloud project with permissions for the resources you intend to inspect or manage

### 1. Configure the project

```bash
cp .env.example .env
# Edit .env and set GOOGLE_CLOUD_PROJECT to your project ID
```

Relevant configuration variables:

| Variable | Required | Default | Purpose |
| --- | :---: | --- | --- |
| `GOOGLE_CLOUD_PROJECT` | For cloud/cluster commands | — | Google Cloud project ID. No project ID is hard-coded as a fallback. |
| `GOOGLE_CLOUD_LOCATION` | No | `us-central1` | Region used for Vertex AI, GKE, and Artifact Registry. |
| `GEMINI_MODEL` | No | `gemini-2.5-flash` | Vertex AI model name; set a model currently available to your project. |
| `GKE_CLUSTER_NAME` | No | `adk-sandbox-autopilot` | GKE cluster name. |
| `ARTIFACT_REGISTRY_REPO` | No | `adk-sandbox` | Artifact Registry repository ID. |
| `AGENT_GSA_NAME` | No | `adk-sandbox-agent` | Google service account used by the agent workload. |
| `SANDBOX_NAMESPACE` | No | `agent-sandbox` | Namespace for sandbox resources and supporting services. |

Explicit shell environment variables take precedence over the local `.env` file. Keep `.env` out of version control and never put credentials in frontend configuration.

### 2. Run local checks

```bash
make check
make k8s-render
```

These validate the local code and render manifests. They do not, by themselves, prove that a live GKE deployment is healthy.

### 3. Run the Observatory locally

For an offline/local experience:

```bash
make observatory-local
```

To connect the Observatory to the active Kubernetes context and GKE cluster:

```bash
make observatory
```

Then open <http://localhost:8080>.

### 4. Access an in-cluster instance

If the Observatory is deployed in the `agent-sandbox` namespace:

```bash
kubectl -n agent-sandbox port-forward svc/adk-agent-svc 8080:8080
```

Open <http://localhost:8080>. Port-forwarding is a local access method; do not expose the service publicly without reviewing authentication and network restrictions.

## Run a benchmark

Use the web UI's **Benchmark Lab** or the CLI targets below. Start small and increase load only after the previous stage completes successfully.

```bash
# Single smoke test
make benchmark-smoke

# Progressive sandbox-only load tests
make benchmark-10
make benchmark-25
make benchmark-50
make benchmark-100
```

In the UI, select:

- **Task count:** 1, 2, 5, 10, 25, 50, or 100.
- **Concurrency:** number of workers allowed to run simultaneously (up to the configured limit).
- **Strategy:** warm pool, cold start, or mixed.
- **Workload mode:** deterministic Go hello-world or ADK + Vertex AI Gemini.
- **Warm-pool target:** the desired pool size, separate from the observed Ready capacity.

For an apples-to-apples comparison, keep task count, concurrency, workload mode, and other relevant settings the same while changing only the strategy. Repeat runs before drawing conclusions from latency percentiles. Larger tests can trigger additional GKE Autopilot capacity and incur additional cost.

## Kubernetes operations

Inspect the resources directly through Kubernetes to correlate dashboard status with actual cluster state.

```bash
# Summary of sandbox resources and supporting components
make status

# Watch SandboxClaim, Sandbox, and Pod lifecycle changes
make sandbox-watch

# Inspect pools and templates
kubectl -n agent-sandbox get sandboxwarmpool,sandboxtemplate -o wide

# Inspect sandbox resources, claims, and Pods with labels
kubectl -n agent-sandbox get sandbox,sandboxclaim,pod -o wide --show-labels

# Review recent namespace events
kubectl -n agent-sandbox get events --sort-by=.lastTimestamp
```

Resource names and API availability can vary by Agent Sandbox version. If a shortcut is not recognized, use `kubectl api-resources | grep -i sandbox` to inspect the resource types installed in your cluster.

## Google Cloud and Terraform

Terraform manages the Google Cloud infrastructure, including the GKE cluster, Artifact Registry, IAM bindings, and Cloud Monitoring resources. Review the Terraform environment and plan before applying changes.

```bash
make terraform-init
make terraform-plan
# Review the plan carefully before applying
make terraform-apply

make gke-credentials
make docker-push
make k8s-deploy
```

**Cost and safety:** GKE Autopilot, Artifact Registry, Vertex AI, and telemetry may incur charges. Use a project and region you intend to operate, check quotas, and inspect planned changes before applying. Any infrastructure teardown is destructive: review the Terraform documentation and the plan carefully, and run teardown only when you are ready to remove the managed resources.

## Metrics and monitoring

The Observatory exposes application metrics at `/metrics`. The project includes Kubernetes monitoring resources and a Terraform-managed Google Cloud Monitoring dashboard.

The dashboard is intended to help inspect:

- Execution rate and duration percentiles
- Sandbox claim/provisioning latency
- Active executions and cleanup outcomes
- Sandbox router request rate, errors, and latency
- Namespace CPU and memory usage
- Warm-pool capacity and sandbox lifecycle state

Metric availability depends on the deployed version and telemetry configuration. Verify that the expected time series are being ingested after deployment; creating a dashboard alone does not guarantee data is present.

These controls do not replace a security review. Treat the Observatory API as a privileged control surface: restrict access, avoid public unauthenticated exposure, keep dependencies patched, and review RBAC and NetworkPolicy behavior in the target cluster before using it with sensitive workloads.

## Documentation

- [`docs/ARCHITECTURE.md`](docs/ARCHITECTURE.md) — application and Observatory architecture
- [`docs/LOAD_TESTING.md`](docs/LOAD_TESTING.md) — bottleneck diagnosis, lifecycle measurements, and benchmark results
- [`docs/MONITORING.md`](docs/MONITORING.md) — Prometheus metrics and Cloud Monitoring
- [`docs/GKE_INTEGRATION.md`](docs/GKE_INTEGRATION.md) — GKE Agent Sandbox resource integration
- [`docs/SECURITY.md`](docs/SECURITY.md) — security controls and considerations
- [`docs/TERRAFORM.md`](docs/TERRAFORM.md) — Terraform modules and infrastructure lifecycle
- [`docs/TESTING.md`](docs/TESTING.md) — automated tests and validation workflow
