# Agent Sandbox Observatory — Benchmark Methodology, Bottleneck Diagnosis & 1–100 Agent Results

This document details the benchmarking methodology, 12-stage lifecycle instrumentation, root-cause diagnosis of the initial `C=10` failures, and verified empirical results from `1` to `100` agents on our live GKE Autopilot cluster (`adk-sandbox-autopilot`, `1.36.4-gke.2046000`, `us-central1`).

---

## 1. 12-Stage Lifecycle Telemetry

Every task executed through either the **Agent Sandbox Observatory UI** (`POST /api/v1/benchmarks`) or the **CLI runner** (`./bin/loadtest`) records independent timestamps and durations across 12 lifecycle stages:

1. `accepted_at` — Benchmark request accepted by the server/runner.
2. `queued_at` — Agent task placed in the bounded worker queue (`queue_wait_duration_ms`).
3. `started_at` — Worker dequeues the task and begins execution.
4. `claim_requested_at` — `claimFactory(ctx)` invoked with per-task `ClaimOptions`.
5. `claim_created_at` — `SandboxClaim` (`extensions.agents.x-k8s.io/v1beta1`) created in Kubernetes.
6. `pod_scheduled_at` — Backing `Pod` scheduled onto a GKE node (`PodScheduled=True`).
7. `container_ready_at` — Container runtime initialized (`ContainersReady=True`).
8. `sandbox_ready_at` — `Sandbox` (`agents.x-k8s.io/v1beta1`) reports `Ready=True`.
9. `claim_fulfilled_at` — `SandboxClaim` binding completes and control returns to the agent (`provisioning_duration_ms`).
10. `exec_started_at` — Go source code uploaded (`POST /upload`) and compilation/execution begins (`POST /execute`).
11. `exec_completed_at` — Go binary finishes execution and returns `stdout`, `stderr`, and `exit_code` (`code_execution_duration_ms`).
12. `cleanup_completed_at` — `SandboxClaim` deleted (`cleanup_duration_ms`) and final result recorded (`completed_at`).

---

## 2. Comparable Allocation Scenarios: Warm Pool vs. Cold Start vs. Mixed

All three scenarios use the installed `v1beta1` Agent Sandbox CRDs and reference the identical `go-runtime-template` (`SandboxTemplate`):

- **`warm-pool` (`go-runtime-warmpool`)**: Claims sandboxes from the pre-warmed `SandboxWarmPool` (`spec.replicas: 5` default, dynamically scalable `0..25`). When `Ready` pods are available in the pool, `SandboxClaim` adopts an existing warm pod in `~1.2s–3.1s` (`launch_type: "warm"`), and the controller replenishes the pool in the background.
- **`cold-start` (`go-runtime-coldpool`)**: Claims sandboxes through a dedicated `SandboxWarmPool` configured with `spec.replicas: 0`. Because the pool holds zero pre-warmed pods, every `SandboxClaim` forces fresh `Sandbox` and `Pod` creation, scheduling, and container startup (`launch_type: "cold"`).
- **`mixed` (50/50 Alternating)**: Odd-indexed tasks (`1, 3, 5, ...`) target `go-runtime-warmpool` while even-indexed tasks (`2, 4, 6, ...`) target `go-runtime-coldpool` within the same concurrent run, providing a direct head-to-head comparison under identical cluster conditions.

---

## 3. Root-Cause Bottleneck Diagnosis (Pre-Fix vs. Post-Fix)

### Why Pre-Fix Runs Failed at `C=10` (`30%–40%` Success Rate)
1. **Coupled Provisioning + Execution Timeout (`internal/execution/execution.go`)**:
   - Previously, `execution.Service.Execute` wrapped the entire `s.executor.Execute` call (`claimFactory` + `sb.Write` + `sb.Run`) inside a single `15s` `DefaultTimeout`. With `go-runtime-warmpool` set to `replicas: 2`, only 2 tasks received warm pods (`1.4s–4.6s`), while the other 8 tasks waited `12s–15s+` for cold pod scheduling and ran out of their `15s` context deadline during `go build`.
2. **Client-Side Kubernetes API Throttling (`5 QPS / 10 Burst`)**:
   - `sigs.k8s.io/agent-sandbox` defaulted to `client-go`'s `5 QPS / 10 Burst` rate limiter, adding `1.1s+` throttling delays when 10+ goroutines created and watched `SandboxClaim` resources concurrently.
3. **Unbounded Concurrency & Undersized Warm Pool (`replicas: 2`)**:
   - Total task count was coupled 1:1 to concurrency, and `spec.replicas: 2` forced 80% of a 10-agent burst onto cold pod creation.

### Architectural Fixes Implemented
1. **Decoupled `ProvisioningTimeout` (`ReadyTimeout`) vs. `ExecutionTimeout` (`ExecTimeout`)**:
   - `internal/sandbox/adapter.go` now applies `ReadyTimeout` (`120s–240s`) exclusively to `CreateAndWait` (`SandboxClaim` provisioning) and starts a fresh `ExecTimeout` (`30s`) context for `sb.Write` + `sb.Run` once the sandbox is `Ready=True`.
2. **Shared High-Throughput `K8sHelper` (`100 QPS / 200 Burst`)**:
   - `sandbox.LoadKubeRestConfig` configures `QPS: 100` and `Burst: 200`, eliminating client-side throttling across concurrent workers.
3. **Bounded Worker Pool (`Concurrency` `1..50`) & Dynamic Warm Pool Scaling (`0..25`)**:
   - `internal/loadtest` and `internal/observatory` decouple `RequestedAgents` (`1, 2, 5, 10, 25, 50, 100`) from worker `Concurrency` (`1..50`).

---

## 4. Verified Post-Fix GKE Benchmark Results (`1` to `100` Agents)

All post-fix stages achieved **100.0% task completion (`256 / 256` tasks succeeded, `0` timeouts, `0` leaked claims)**:

| Run ID | Scenario / Title | Strategy | Mode | Tasks / Concurrency | Success Rate | Warm / Cold | Claim `p50 / p95 / p99` (ms) | Code Exec `p50 / p95` (ms) | E2E `p50 / p95 / p99` (ms) |
| :--- | :--- | :--- | :--- | :---: | :---: | :---: | :---: | :---: | :---: |
| `baseline-pre-fix-sandbox-c10` | Pre-Fix Baseline (`Pool=2`) | `warm-pool` | `sandbox-only` | `10 / C=10` | `40.0% (4/10)` | `2W / 8C` | `13,222 / 14,300 / 14,300` | `1,436 / 5,506` | `15,236 / 15,268 / 15,268` |
| `baseline-pre-fix-e2e-c10` | Pre-Fix E2E Baseline (`Pool=2`) | `warm-pool` | `end-to-end` | `10 / C=10` | `30.0% (3/10)` | `2W / 8C` | `15,239 / 15,289 / 15,289` | `2,841 / 3,171` | `18,767 / 19,543 / 19,543` |
| `run-125434-1a-c1` | Stage C: 1 Agent Warm Smoke | `warm-pool` | `sandbox-only` | `1 / C=1` | **100.0% (1/1)** | `1W / 0C` | **1,272** (`n=1`) | `2,503` | **3,989** |
| `run-125445-1a-c1` | Stage C: 1 Agent Cold Smoke | `cold-start` | `sandbox-only` | `1 / C=1` | **100.0% (1/1)** | `0W / 1C` | `9,539` (`n=1`) | `1,452` | `11,215` |
| `run-125502-2a-c2` | Stage D: 2 Agents Warm Pool | `warm-pool` | `sandbox-only` | `2 / C=2` | **100.0% (2/2)** | `2W / 0C` | **1,439** (`n=2`) | `2,189` | **3,849** |
| `run-125514-2a-c2` | Stage D: 2 Agents Cold Start | `cold-start` | `sandbox-only` | `2 / C=2` | **100.0% (2/2)** | `0W / 2C` | `7,878` (`n=2`) | `1,610` | `9,707` |
| `run-125531-5a-c5` | Stage D: 5 Agents Warm Pool | `warm-pool` | `sandbox-only` | `5 / C=5` | **100.0% (5/5)** | `5W / 0C` | **2,608** (`n=5`) | `3,410` | **6,335** |
| `run-125545-5a-c5` | Stage D: 5 Agents Cold Start | `cold-start` | `sandbox-only` | `5 / C=5` | **100.0% (5/5)** | `0W / 5C` | `9,356` (`n=5`) | `1,960` | `11,621` |
| `run-125638-10a-c10` | Stage D: 10 Agents Warm Pool | `warm-pool` | `sandbox-only` | `10 / C=10` | **100.0% (10/10)** | `10W / 0C` | **3,154** (`n=10`) | `3,742` | **7,342** |
| `run-125654-10a-c10` | Stage D: 10 Agents Cold Start | `cold-start` | `sandbox-only` | `10 / C=10` | **100.0% (10/10)** | `0W / 10C` | `19,224` (`n=10`) | `1,877` | `21,265` |
| `run-125738-10a-c10` | Stage D: 10 Agents Mixed 50/50 | `mixed` | `sandbox-only` | `10 / C=10` | **100.0% (10/10)** | `5W / 5C` | **2,908 (W)** / `11,651 (C)` | `2,296` | **6,949** |
| `run-125807-10a-c10` | Stage D: 10 Agents ADK + Gemini | `warm-pool` | `end-to-end` | `10 / C=10` | **100.0% (10/10)** | `10W / 0C` | **1,763** (`n=10`) | `2,019` | **7,483** |
| `run-125857-25a-c25` | Stage D: 25 Agents Warm Pool | `warm-pool` | `sandbox-only` | `25 / C=25` | **100.0% (25/25)** | `15W / 10C` | **4,471** (`n=25`) | `6,740` | **11,866** |
| `run-130310-25a-c25` | Stage D: 25 Agents Cold Start | `cold-start` | `sandbox-only` | `25 / C=25` | **100.0% (25/25)** | `0W / 25C` | `15,531` (`n=25`) | `2,613` | `18,399` |
| `run-125936-50a-c25` | Stage D: 50 Agents Warm (2 Waves) | `warm-pool` | `sandbox-only` | `50 / C=25` | **100.0% (50/50)** | `38W / 12C` | `18,948` (`11,735` W) | `2,866` | `22,191` |
| `run-130049-100a-c25` | Stage D: 100 Agents Scale (4 Waves) | `warm-pool` | `sandbox-only` | `100 / C=25` | **100.0% (100/100)** | `87W / 13C` | `18,297` (`17,233` W) | `2,809` | `22,400` |

All benchmark runs and per-task 12-stage traces are persisted in [`data/benchmark-history.json`](../data/benchmark-history.json).
