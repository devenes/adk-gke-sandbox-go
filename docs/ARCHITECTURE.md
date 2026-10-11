# Architecture & Execution Lifecycle

## 1. High-Level Architecture

`adk-gke-sandbox-go` separates AI orchestration, execution policy enforcement, Kubernetes sandbox lifecycle management, and untrusted code execution into distinct boundaries:

```mermaid
flowchart LR
  subgraph GKE["GKE Autopilot Cluster (namespace: agent-sandbox)"]
    subgraph AgentPod["ADK Go Agent Pod (adk-agent-ksa)"]
      ADK["Google ADK Go v2\n(llmagent + execute_go_code tool)"]
      SVC["Execution Policy Service\n(internal/execution)"]
      ADP["Agent Sandbox SDK Adapter\n(internal/sandbox)"]
    end

    K8S["Kubernetes API Server\n(SandboxClaim / Sandbox CRDs)"]
    RTR["Sandbox Router Deployment\n(sandbox-router-svc:8080)\n--authz-mode=tokenreview"]

    subgraph SandboxPod["Go Sandbox Runtime Pod (gVisor, sandbox-runtime-ksa)"]
      RT["sandbox-runtime HTTP :8888\n(internal/runtime)"]
      TMP["Isolated Temp Dir\n/tmp/sandbox-workspace/sandbox-exec-*"]
    end
  end

  VAI["Vertex AI Gemini API\n(Workload Identity ADC)"]

  ADK <-->|"GenerateContent / Tool Call"| VAI
  ADK --> SVC
  SVC --> ADP
  ADP -->|"1. Create/Watch/Delete SandboxClaim (v1beta1)"| K8S
  ADP -->|"2. POST /upload & POST /execute\n(Bearer K8s Token + X-Sandbox-* headers)"| RTR
  RTR -->|"TokenReview (audience: sandbox-router)"| K8S
  RTR -->|"3. Proxy HTTP :8888 (Authorization stripped)"| RT
  RT -->|"4. go build & ./sandbox-app\n(CGO_ENABLED=0, GOPROXY=off)"| TMP
```

---

## 2. Step-by-Step Execution Flow

1. **Prompt Reception (`internal/agent`):**
   - The ADK Go v2 `llmagent` (`go_sandbox_executor_agent`) sends the user prompt to Gemini via Vertex AI using Application Default Credentials (ADC).
   - When Gemini decides to run Go code, it emits a `FunctionCall` to `execute_go_code` with `source`, optional `args`, and optional `timeout_seconds`.
2. **Policy Validation (`internal/execution`):**
   - `Policy.ValidateRequest` checks that `source` is non-empty, valid UTF-8, free of null bytes, within `MaxSourceBytes` (default `64 KiB`), and parses the Go AST package clause (`go/parser`) to confirm `package main`.
   - Argument counts and sizes are bounded (`MaxArgs = 16`, `MaxArgBytes = 1024`), and execution timeout is clamped to `[DefaultTimeout, MaxTimeout]`.
3. **Sandbox Claim Provisioning (`internal/sandbox`):**
   - `Adapter.Execute` invokes `ClaimFactory` (backed by `sigs.k8s.io/agent-sandbox/clients/go/sandbox` `Client.CreateSandbox` with explicit `RuntimeLegacyPython`).
   - The SDK creates a `SandboxClaim` (`extensions.agents.x-k8s.io/v1beta1`) referencing `go-runtime-warmpool` (or `go-runtime-coldpool` for 0-replica cold-start benchmarks) and waits until the GKE-managed Agent Sandbox controller binds a `gVisor` pod.
   - Claim creation uses a dedicated `ProvisioningTimeout` (`SANDBOX_PROVISIONING_TIMEOUT`, default `600s`) decoupled from the code execution budget (`SANDBOX_EXEC_TIMEOUT`, default `30s`) so that 180–260s GKE Autopilot node auto-provisioning does not exhaust the execution timeout.
   - Every `SandboxClaim` sets `ShutdownAfter` (`SANDBOX_CLAIM_TTL`, default `5m`) as a server-side safety net against orphaned claims if the agent process crashes.
4. **Source Staging & Shell-Free Execution (`internal/sandbox` -> `sandbox-router` -> `internal/runtime`):**
   - The adapter uploads the source to a unique filename `src_<random-hex>.go` via `sb.Write(ctx, stagedFile, []byte(req.Source))` (`POST /upload`).
   - The adapter encodes a `RunGoSpec` into a base64 command string (`run-go <base64-json>`) and calls `sb.Run(ctx, cmdStr)` (`POST /execute`).
   - Requests pass through `sandbox-router-svc.agent-sandbox.svc.cluster.local:8080` with a projected Kubernetes ServiceAccount bearer token (`Authorization: Bearer <jwt>`, audience `sandbox-router`). The router verifies the token via Kubernetes `TokenReview` (`--authz-mode=tokenreview --authz-tokenreview-require-token=true --authz-tokenreview-audiences=sandbox-router`) and strips the `Authorization` header before forwarding to the target sandbox pod's `:8888` port. (Note: `TokenReview` in `sandbox-router@v1.0.6` authenticates the caller identity; it does not enforce per-sandbox ownership authorization.)
5. **Isolated Compilation & Execution (`internal/runtime`):**
   - `Runner.RunGoStaged` reads and immediately deletes the staged file from `/tmp/sandbox-workspace`.
   - It creates a dedicated temporary directory `os.MkdirTemp("/tmp/sandbox-workspace", "sandbox-exec-*")` with separate `build/`, `run/`, and `tmp/` subdirectories.
   - It runs `go build -trimpath -mod=readonly -o /tmp/.../run/sandbox-app main.go` with `CGO_ENABLED=0`, `GOPROXY=off`, `GONOSUMDB=*`, and `GOTOOLCHAIN=local`.
   - If compilation fails, the output is prefixed with `[SANDBOX_COMPILATION_ERROR]` so the adapter classifies `StageCompilation` separately from runtime failures.
   - If compilation succeeds, `build/` is deleted and `./sandbox-app` is executed in its own process group (`Setpgid: true`) with a stripped environment (`PATH`, `HOME`, `TMPDIR`). On timeout or cancellation, `syscall.Kill(-pid, syscall.SIGKILL)` terminates the entire process group.
   - `defer os.RemoveAll(execDir)` removes all build and runtime artifacts before the HTTP response returns.
6. **Guaranteed Claim Cleanup & Output Truncation:**
   - `Adapter.Execute` runs `sb.Close(cleanupCtx)` inside a `defer` using `context.WithoutCancel(ctx)` bounded by `CleanupTimeout`, guaranteeing `SandboxClaim` deletion even when execution times out or fails.
   - `execution.Service` truncates `stdout` and `stderr` to `MaxOutputBytes`, increments Prometheus counters/histograms, and returns a structured `ToolOutput` to ADK.
