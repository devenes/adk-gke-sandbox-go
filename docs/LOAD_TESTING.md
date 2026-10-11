# Staged Concurrent Agent Load Testing Guide & Benchmark Results

This document provides a tutorial for running concurrent load tests against the deployed Go ADK + GKE Agent Sandbox system using `./bin/loadtest` (`cmd/loadtest`, `internal/loadtest`) and presents the measured benchmark results from our live GKE Autopilot cluster (`1.36.4-gke.2046000`).

---

## 1. Overview & Architecture of the Load-Test Harness

The load-test harness (`cmd/loadtest/main.go` and `internal/loadtest/`) exercises the **exact production execution path** without modifying application behavior:

```mermaid
flowchart LR
  subgraph Harness["Load-Test Runner (./bin/loadtest)"]
    WP["Bounded Worker Pool\n(-concurrency / -stages)"]
    IT["Atomic In-Flight Trackers\n(tasks / model / sandbox)"]
    ADK["Per-Task ADK v2 Runner\n+ Isolated Agent & Session"]
    OBS["Per-Task Monotonic Observers\n(observedLLM / observedExecutor / observedClaimedSandbox)"]
  end

  subgraph GCP["Google Cloud (your-gcp-project-id / us-central1)"]
    VAI["Vertex AI Gemini\n(gemini-2.5-flash)"]
    K8S["GKE Control Plane\n(SandboxClaim / Sandbox CRDs)"]
    RTR["sandbox-router-svc:8080\n(TokenReview Authz)"]
    SBX["gVisor Sandbox Pods\n(go-runtime-warmpool + cold-start)"]
  end

  WP --> IT
  IT --> ADK
  ADK <-->|"Turn 1 & Turn 2\n(observedLLM)"| VAI
  ADK -->|"execute_go_code"| OBS
  OBS -->|"1. Create/Watch/Delete SandboxClaim"| K8S
  OBS -->|"2. POST /upload & /execute\n(Bearer SA Token)"| RTR
  RTR -->|"3. Proxy :8080 -> :8888"| SBX
```

### Key Design Properties
- **No Shared Mutable Per-Task State:** Every task (`load-010-001`, `load-025-017`, etc.) constructs its own isolated `execution.Service`, `adkagent.Agent`, and in-memory `runner.Runner` with a unique `userID` (`load-user-<task_id>`) and auto-created session.
- **Two Execution Modes (`-mode`):**
  1. **`end-to-end` (Default):** Runs genuine independent ADK v2 agent executions where Gemini (`gemini-2.5-flash` on Vertex AI) synthesizes a minimal `package main` Go program printing `"Hello, World! task=<task_id>"`, calls the `execute_go_code` tool to compile and run it in GKE Agent Sandbox, and summarizes the stdout.
  2. **`sandbox-only`:** Bypasses Vertex AI Gemini model calls and submits the deterministic Go program directly through `execution.Service.Execute` $\rightarrow$ `sandbox.Adapter.Execute` $\rightarrow$ GKE Agent Sandbox to isolate sandbox provisioning and execution capacity from LLM latency.
- **Disjoint Monotonic Timing Breakdown:**
  - `end_to_end_duration_ms`: Total wall-clock time for the task.
  - `model_duration_ms`: Pure Vertex AI `GenerateContent` time across all LLM turns (the timer is explicitly paused while ADK yields control to execute downstream function tools).
  - `provisioning_duration_ms`: Time spent inside `claimFactory(ctx)` creating the `SandboxClaim` and waiting for a `Sandbox` pod to report `Ready=True`.
  - `code_execution_duration_ms`: Time spent uploading the Go source (`sb.Write` / `POST /upload`) and compiling + running it (`sb.Run` / `POST /execute`) inside the `gVisor` pod.
  - `cleanup_duration_ms`: Time spent deleting the `SandboxClaim` (`sb.Close`).
- **Self-Cleaning Connectivity & Pre/Post Cluster Validation:**
  - Before each stage, `VerifyClusterContext` and `CaptureClusterSnapshot` confirm the active `kubectl` context, namespace, `adk-agent` and `sandbox-router` deployment health, `SandboxWarmPool` readiness, and that zero `SandboxClaim` resources are left over.
  - When run from a developer workstation outside the cluster, `StartPortForwardBridge` automatically mints an in-memory ServiceAccount token (`adk-agent-ksa`, audience `sandbox-router`, never logged or written to disk) and opens an ephemeral loopback `kubectl port-forward` to `svc/sandbox-router-svc` that is killed and reaped on exit.
  - After each stage, `WaitForTestClaimsCleanup` verifies that all `SandboxClaim`s are deleted and scrapes Prometheus counter deltas (`sandbox_router_requests_total`, `sandbox_router_upstream_errors_total`, `sandbox_router_upstream_retries_total`, `sandbox_router_authz_decisions_total`) across all `sandbox-router` pods.

---

## 2. Usage Tutorial

### Step 1: Build the Load-Test Binary

```bash
make build
# Produces ./bin/agent, ./bin/sandbox-runtime, and ./bin/loadtest
```

### Step 2: CLI Flags Reference

| Flag | Default | Description |
| :--- | :--- | :--- |
| `-concurrency` | `10` | Number of simultaneously active tasks for a single stage. |
| `-stages` | `""` | Optional comma-separated sequential concurrency stages (e.g. `10,25,50`). Overrides `-concurrency` when set. |
| `-timeout` | `90s` | Per-task context deadline covering the entire task execution. |
| `-stagger` | `0s` | Optional delay between task dispatches (`0s` = immediate burst test). |
| `-mode` | `end-to-end` | Execution mode: `end-to-end` (full ADK + Vertex AI + GKE Sandbox) or `sandbox-only` (GKE Sandbox only). |
| `-output` | `loadtest-results.json` | Output file path for the structured JSON report. |
| `-append-output` | `false` | When `true`, appends executed stage(s) to an existing JSON report file. |
| `-expected-context` | `""` | Optional expected `kubectl` context to verify before running (e.g. `gke_your-gcp-project-id_us-central1_adk-sandbox-autopilot`). |

### Step 3: Run a Single-Task Smoke Test (`concurrency=1`)

Always verify end-to-end connectivity, credentials, and claim cleanup with a single task first:

```bash
./bin/loadtest \
  -concurrency=1 \
  -timeout=60s \
  -stagger=0s \
  -mode=end-to-end \
  -output=/tmp/loadtest-smoke.json
```

Inspect the single-task timing breakdown with `jq`:

```bash
jq '.stages[0].tasks[0] | {
  task_id,
  success,
  claim_name,
  sandbox_name,
  end_to_end_duration_ms,
  model_duration_ms,
  sandbox_total_duration_ms,
  provisioning_duration_ms,
  code_execution_duration_ms,
  cleanup_duration_ms
}' /tmp/loadtest-smoke.json
```

### Step 4: Run Staged Concurrency (`10 → 25 → 50`)

Run the staged load test sequentially (`10`, then `25`, then `50`). The runner automatically checks cluster health and `SandboxClaim` cleanup between stages and halts escalation if a stage triggers the health stop gate (`< 80%` success rate, authentication errors, cleanup failures, or container restarts):

```bash
# End-to-End ADK + Vertex AI Gemini + GKE Agent Sandbox
./bin/loadtest \
  -stages=10,25,50 \
  -timeout=90s \
  -stagger=0s \
  -mode=end-to-end \
  -output=loadtest-results.json

# Sandbox-Only Mode (deterministic Go Hello World without Vertex AI model calls)
./bin/loadtest \
  -concurrency=10 \
  -timeout=90s \
  -stagger=0s \
  -mode=sandbox-only \
  -output=loadtest-sandbox-only-results.json
```

### Step 5: Inspect Stage Reports with `jq`

```bash
# View stage-level summary and error breakdown
jq '.stages[] | {
  stage_number,
  mode,
  concurrency,
  requested_tasks,
  successful_tasks,
  failed_tasks,
  success_rate_pct,
  observed_max_in_flight,
  end_to_end_latency_all_ms,
  model_latency_ms,
  sandbox_provisioning_latency_ms,
  code_execution_latency_ms,
  errors,
  router_metrics_delta,
  cleanup_verified_clean
}' loadtest-results.json
```

---

## 3. Live GKE Benchmark Results (`10 → 25 → 50`)

### Environment Under Test
- **Cluster:** `adk-sandbox-autopilot` (`us-central1`, GKE Autopilot `1.36.4-gke.2046000`, `RAPID` channel, managed Agent Sandbox add-on enabled)
- **Model:** `gemini-2.5-flash` (Vertex AI `us-central1`)
- **Warm Pool (`go-runtime-warmpool`):** `spec.replicas: 2` (`gVisor` RuntimeClass, `500m` CPU / `1Gi` memory per pod)
- **Default Policy Timeouts:** `EXECUTION_TIMEOUT=15s`, `MAX_EXECUTION_TIMEOUT=60s`, `SANDBOX_READY_TIMEOUT=60s`, `CLEANUP_TIMEOUT=30s`

### Stage Comparison Table

| Stage / Run | Mode | Requested | Succeeded / Failed | Success Rate | E2E Latency `p50 / p95 / max` (ms) | Model Latency `p50 / p95 / max` (ms) | Provisioning Latency `p50 / p95 / max` (ms) | Code Exec Latency `p50 / p95 / max` (ms) | Max In-Flight (`task / model / sb`) | Timeouts / 429s | Cleanup (`Remaining Claims`) |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: | :---: |
| **Smoke (`C=1`)** | `end-to-end` | 1 | `1 / 0` | **100.0%** | `7,941.1 / 7,941.1 / 7,941.1` | `2,821.9 / 2,821.9 / 2,821.9` | `1,320.9 / 1,320.9 / 1,320.9` | `3,182.6 / 3,182.6 / 3,182.6` | `1 / 1 / 1` | `0 / 0` | **Clean (`0`)** |
| **Stage 1 (`C=10`)** | `end-to-end` | 10 | `3 / 7` | **30.0%** | **All:** `18,767.1 / 19,542.5 / 19,542.5`<br>**Succ:** `10,809.7 / 15,829.6 / 15,829.6` | `3,495.4 / 4,234.2 / 4,234.2` | `15,239.2 / 15,288.9 / 15,288.9`<br>*(Warm: `3,063.9–4,629.9`)* | `2,840.6 / 3,171.3 / 3,171.3` | `10 / 10 / 10` | `7 / 0` | **Clean (`0`)** |
| **Stage 1 (`C=10`)** | `sandbox-only` | 10 | `4 / 6` | **40.0%** | **All:** `15,235.7 / 15,267.7 / 15,267.7`<br>**Succ:** `7,535.4 / 14,814.5 / 14,814.5` | *N/A (`sandbox-only`)* | `13,221.7 / 14,300.4 / 14,300.4`<br>*(Warm: `1,433.1–1,643.1`)* | `1,436.4 / 5,506.0 / 5,506.0` | `10 / 0 / 10` | `6 / 0` | **Clean (`0`)** |
| **Stage 2 (`C=25`)** | `end-to-end` | *Halted by Stage 1 stop gate* | — | — | — | — | — | — | — | — | — |
| **Stage 3 (`C=50`)** | `end-to-end` | *Halted by Stage 1 stop gate* | — | — | — | — | — | — | — | — | — |

Full raw JSON outputs are checked into:
- [`loadtest-results.json`](../loadtest-results.json) (`end-to-end` mode)
- [`loadtest-sandbox-only-results.json`](../loadtest-sandbox-only-results.json) (`sandbox-only` mode)

---

## 4. Root-Cause Bottleneck Analysis & Production Tuning Guide

Comparing `end-to-end` mode (`30%` success at `C=10`) with `sandbox-only` mode (`40%` success at `C=10`) proves that **the bottleneck at concurrency $\ge 10$ is GKE Agent Sandbox warm-pool capacity and timeout coupling, not Vertex AI Gemini**:

### 1. Vertex AI Gemini Performance (Healthy at `C=10`)
- All 10 concurrent agents completed their Turn 1 Gemini `GenerateContent` call without errors (`0` HTTP 429 rate-limit errors, `p50 = 3.50s`, `p95 = 4.23s`), synthesized valid Go source code, and invoked `execute_go_code` concurrently (`observed_max_model_in_flight = 10`, `observed_max_sandbox_in_flight = 10`).

### 2. Primary Bottleneck: Warm Pool Size (`replicas: 2`) vs. Single `gVisor` Node Capacity
- `deploy/base/sandbox-warmpool.yaml` sets `spec.replicas: 2`.
- In both `end-to-end` and `sandbox-only` Stage 1 (`C=10`), the **2 tasks that bound to pre-warmed `go-runtime-warmpool-*` pods succeeded 100% of the time** with fast provisioning (`1.43s–4.63s`).
- The remaining **8 concurrent `SandboxClaim`s** immediately triggered cold-start `Sandbox` pods (`sandbox-claim-*`). Because GKE Autopilot sizes node pools to steady-state requests, the single active `gVisor` node only had free memory for **1–2 additional cold-start pods** (which succeeded in `9.39s–12.35s`). The remaining cold-start pods emitted Kubernetes `FailedScheduling` warnings (`0/3 nodes are available: 1 Insufficient memory, 2 node(s) didn't match Pod's node affinity/selector`) while waiting ~60–90s for GKE Autopilot Node Auto-Provisioning to boot a new `gVisor` node.

### 3. Secondary Bottleneck: Shared `15s` `EXECUTION_TIMEOUT` Across Provisioning + Execution
- In `internal/execution/execution.go`, `execution.Service.Execute` wraps the entire `s.executor.Execute(execCtx, req)` call (`claimFactory` + `sb.Write` + `sb.Run`) in `Policy.DefaultTimeout` (`EXECUTION_TIMEOUT=15s`), even though `SANDBOX_READY_TIMEOUT` is `60s`.
- Any task whose cold-start pod takes `> 12.5s` to schedule and become Ready runs out of its `15s` `EXECUTION_TIMEOUT` budget before `go build` can finish.

### 4. Tertiary Bottleneck: `client-go` Default Rate Limiter (`QPS=5, Burst=10`)
- When `opts.RestConfig` is `nil`, `sigs.k8s.io/agent-sandbox` initializes `client-go` with its default `5 QPS / 10 Burst` limiter. A burst of 10 concurrent `CreateSandbox` calls (~40–50 K8s API requests) triggered `client-go` client-side throttling (`Waited before sending request delay="1.14s" reason="client-side throttling"`).

### Production Tuning Recommendations for Concurrency `25–50+`
To scale the deployment to 25–50+ concurrent burst executions:
1. **Scale `SandboxWarmPool.spec.replicas`:** Increase `spec.replicas` in `deploy/base/sandbox-warmpool.yaml` (or via a Kustomize overlay) to match expected burst concurrency (e.g., `replicas: 25` or `50`) so GKE Autopilot pre-provisions sufficient `gVisor` node capacity ahead of bursts.
2. **Decouple Claim Provisioning Timeout from Code Execution Timeout:** Apply `SANDBOX_READY_TIMEOUT` (`60s`–`180s`) to `claimFactory(ctx)` and apply `EXECUTION_TIMEOUT` (`15s`) only to `sb.Write` + `sb.Run` after the sandbox is Ready, or set `EXECUTION_TIMEOUT=60s` when cold-start node auto-provisioning is expected.
3. **Raise `RestConfig.QPS` and `Burst`:** Configure `RestConfig.QPS = 50` and `RestConfig.Burst = 100` in `sandbox.BuildSDKOptions` when sharing a single `k8ssandbox.Client` across 10–50 concurrent goroutines.
