# Compatibility & Verification Matrix

**Date Verified:** 2026-10-11  
**Verification Mode:** Local read-only inspection of upstream repositories, Go modules, Kubernetes CRD schemas, and Terraform provider schemas (zero cloud mutations).

---

## 1. Pinned Platform & Dependency Versions

| Component | Module / Image / Resource | Pinned Version | Minimum Requirement | Verification Source |
| :--- | :--- | :--- | :--- | :--- |
| **Go Toolchain (Local & `go.mod`)** | `go` | `go1.27.1` (`go 1.27.2` in `go.mod`) | `go >= 1.26.6` (required by `adk/v2` & `k8s.io/v0.37.1`) | Local `go version` & `go.mod` |
| **Google ADK for Go v2** | `google.golang.org/adk/v2` | `v2.5.0` | `v2.0.0+` | [github.com/google/adk-go](https://github.com/google/adk-go) |
| **Google GenAI Go SDK** | `google.golang.org/genai` | `v1.71.0` | `v1.0.0+` | Transitive/direct via `google.golang.org/adk/v2@v2.5.0` |
| **Agent Sandbox Go SDK** | `sigs.k8s.io/agent-sandbox` (`clients/go/sandbox`) | `v1.0.6` | `v1.0.0+` (`v1beta1` API) | [github.com/kubernetes-sigs/agent-sandbox](https://github.com/kubernetes-sigs/agent-sandbox) |
| **Prometheus Go Client** | `github.com/prometheus/client_golang` | `v1.24.1` | `v1.24.1` | Required by `sigs.k8s.io/agent-sandbox@v1.0.6` |
| **Go Dotenv Loader** | `github.com/joho/godotenv` | `v1.5.1` | `v1.5.1` | Optional local `.env` configuration loader (`internal/config`) |
| **GKE Cluster Version** | `min_master_version` / release baseline | `1.36.4-gke.2046000` | `1.36.3-gke.1767000` (`v1beta1` CRDs) | [Enable Agent Sandbox on GKE](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/how-install-agent-sandbox) & `gcloud container get-server-config --region=us-central1` |
| **Agent Sandbox Core CRD** | `sandboxes.agents.x-k8s.io` | `agents.x-k8s.io/v1beta1` | `v1beta1` | `sigs.k8s.io/agent-sandbox/api/v1beta1` |
| **Agent Sandbox Extensions CRDs** | `sandboxtemplates`, `sandboxwarmpools`, `sandboxclaims` | `extensions.agents.x-k8s.io/v1beta1` | `v1beta1` | `sigs.k8s.io/agent-sandbox/extensions/api/v1beta1` |
| **Sandbox Router Image** | `registry.k8s.io/agent-sandbox/sandbox-router-go` | `v1.0.6` (`sha256:b98a440f12bd9dd0eeb00b729a9ef3c873bf5b9248da6b88d8e47281a8f8` index) | `v1.0.0+` (`linux/amd64`, `linux/arm64`) | `docker buildx imagetools inspect registry.k8s.io/agent-sandbox/sandbox-router-go:v1.0.6` |
| **Go ADK Agent Base** | `gcr.io/distroless/static-debian12:nonroot` | `nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab` | Multi-platform index (`linux/amd64`, `linux/arm64`) | `docker buildx imagetools inspect gcr.io/distroless/static-debian12:nonroot` |
| **Go Sandbox Runtime Base** | `golang` | `1.27.2-bookworm@sha256:5cf287a799e6b94384bad13d16b14904c531f51ba65792237e122ce42b392f61` | Multi-platform index (`linux/amd64`, `linux/arm64`, `go 1.27.2`) | `docker buildx imagetools inspect golang:1.27.2-bookworm` |
| **Terraform CLI** | `terraform` | `v1.16.4` (`>= 1.9.0`) | `>= 1.9.0` | Local `terraform version` |
| **Terraform Google Provider** | `hashicorp/google` & `hashicorp/google-beta` | `~> 7.0` | Supports `agent_sandbox_config` | [terraform-provider-google](https://github.com/hashicorp/terraform-provider-google) |

---

## 2. Mandatory Compatibility Gate Findings

### 2.1 SDK & Managed GKE Add-on Compatibility (`v1beta1` & `1.36.4-gke.2046000`)
- **Status:** **Verified in Schema & `us-central1` `RAPID` Channel Availability (`1.36.4-gke.2046000`)**
- **Evidence:**
  - Official GKE documentation (`https://docs.cloud.google.com/kubernetes-engine/docs/how-to/how-install-agent-sandbox`) requires GKE version `1.36.3-gke.1767000` or later (`RAPID` channel) for `v1beta1` CRD support (`sandboxes.agents.x-k8s.io`, `sandboxtemplates.extensions.agents.x-k8s.io`, `sandboxwarmpools.extensions.agents.x-k8s.io`, `sandboxclaims.extensions.agents.x-k8s.io`).
  - Read-only inspection of `gcloud container get-server-config --region=us-central1 --flatten="channels" --filter="channels.channel=RAPID"` confirmed that `1.36.3-gke.1767000` is superseded in `us-central1` `RAPID` by `1.36.4-gke.1495000` (`defaultVersion`) and `1.36.4-gke.2046000` (`validVersions` also lists `1.37.0-gke.3503000`).
  - `1.36.4-gke.2046000` is selected as the configurable default (`min_master_version` in `terraform/modules/gke/main.tf` and `gke_min_master_version` in `terraform/environments/dev/variables.tf`) because it stays on the `1.36` minor line, satisfies the official `>= 1.36.3-gke.1767000` requirement, and is explicitly valid in `us-central1` `RAPID`.
  - In `v1beta1`, `SandboxClaim` **requires** `spec.warmPoolRef.name` (replacing the `v1alpha1` `spec.sandboxTemplateRef`), and the live GKE `1.36.4-gke.2046000` `SandboxTemplate.spec` supports `service: true`, `networkPolicyManagement: Unmanaged`, `envVarsInjectionPolicy: Disallowed`, and `volumeClaimTemplates` (omitted so no PVCs are provisioned).
  - `sigs.k8s.io/agent-sandbox@v1.0.6` (`clients/go/sandbox/k8s.go`) natively creates `extv1beta1.SandboxClaim` with `Spec.WarmPoolRef.Name`, optional `Spec.Lifecycle.ShutdownTime` (`ShutdownPolicyDelete`), and watches `SandboxClaim` -> `Sandbox` readiness conditions.

### 2.2 In-Sandbox Runtime Protocol (`RuntimeLegacyPython` vs `RuntimeSandboxd`) & Wire Contract
- **Status:** **Compatible via Explicit `RuntimeLegacyPython` HTTP `:8888` Wire Contract + Pure-Go Runtime Daemon (Verified)**
- **Evidence from `sigs.k8s.io/agent-sandbox@v1.0.6/clients/go/sandbox` (`options.go`, `commands.go`, `files.go`, `connector.go`):**
  - The upstream Go SDK supports two in-sandbox wire protocols, and `internal/sandbox/adapter.go` (`BuildSDKOptions`) **explicitly configures** `opts.Runtime = k8ssandbox.RuntimeLegacyPython` rather than relying on an implicit SDK default:
    1. `RuntimeLegacyPython` (`"legacy-python"`): A single-port HTTP/JSON+multipart protocol on port `8888` (`GET /` health check, `POST /upload`, `POST /execute`, `GET /download/{path}`, `GET /list/{path}`, `GET /exists/{path}`). Despite its historical constant name, the wire protocol is language-agnostic HTTP.
    2. `RuntimeSandboxd` (`"sandboxd"`, KEP-539.2): Hybrid REST filesystem on `:8080` + gRPC `ProcessService` on `:9090`.
  - **Why `RuntimeLegacyPython` is used instead of `RuntimeSandboxd`:**
    1. **Router & Direct URL Incompatibility in `RuntimeSandboxd`:** In `options.go:424-436` and `commands.go:118-164`, `RuntimeSandboxd` rejects `GatewayName` and returns `ErrUnsupportedByRuntime` on `sb.Run()` when `APIURL` (`DirectStrategy` / `sandbox-router`) is configured because `sandbox-router` only proxies a single HTTP port (`:8888`), not hybrid REST `:8080` + gRPC `:9090`.
    2. **gVisor Port-Forward Incompatibility in `RuntimeSandboxd`:** `options.go:81-84` documents: *"With RuntimeSandboxd the forward targets the sandbox pod itself, which does not work for Kata or gVisor pods: their workload does not listen in the pod's host-side network namespace."*
    3. **Arbitrary Shell Wrapping in `RuntimeSandboxd`:** `commands.go:130` wraps every `RuntimeSandboxd` command in `Command: []string{"/bin/sh", "-c", command}` over gRPC. By contrast, using `RuntimeLegacyPython` with our pure-Go `cmd/sandbox-runtime` (`internal/runtime/server.go`) allows `POST /execute` to **reject all arbitrary shell commands (`400 Bad Request`)** and accept **only** the structured, base64-encoded `run-go <base64-json>` protocol.
  - **SDK Redirect Disabling (`connector.go:132-137`):**
    - The SDK's `http.Client` sets `CheckRedirect: func(req *http.Request, via []*http.Request) error { return http.ErrUseLastResponse }` and percent-encodes `.` as `%2E` (`GET /list/%2E`, `GET /exists/%2E`). Standard Go `http.ServeMux` normalizes `/list/.` and responds with `301 Moved Permanently`, which the SDK treats as an error. `internal/runtime/server.go` (`Handler()`) dispatches `/download/`, `/list/`, and `/exists/` before `http.ServeMux` path-cleaning so percent-encoded paths return `200 OK` directly without redirects.

### 2.3 File Upload & Per-Execution Isolation Contract
- **Status:** **Verified**
- **Evidence from `clients/go/sandbox/files.go` (`validateLegacyWritePath`):**
  - `sb.Write(ctx, filename, content)` requires `filename` to be a plain base name without `/` directory separators (`base != path` is rejected client-side).
  - Both `internal/runtime/server.go` (`POST /upload`) and `internal/runtime/runner.go` (`validateStagedFilename`) enforce that staged filenames are plain `.go` base names without path separators or `..` traversal.
  - To prevent concurrent executions or repeated runs from sharing mutable work directories:
    1. The adapter uploads source using a unique per-execution staging filename (`src_<random-hex>.go`) via `sb.Write`.
    2. `Runner.RunGoStaged` reads and deletes the staged file, creates a fresh temporary directory (`os.MkdirTemp`), validates `package main` via `go/parser`, compiles `./sandbox-app` with `CGO_ENABLED=0 GOPROXY=off GONOSUMDB=* GOTOOLCHAIN=local`, executes `./sandbox-app` in its own process group (`Setpgid: true`), and removes the entire temporary directory via `defer`.

### 2.4 Sandbox Router Routing, Cache, DNS Fallback & Authorization (`v1.0.6`)
- **Status:** **Verified in Upstream Source (`sigs.k8s.io/agent-sandbox@v1.0.6`); Live GKE Managed Controller Pod Label Behavior Requires Live Cluster Check**
- **Evidence from `clients/go/sandbox` (`options.go:108-115`, `connector.go:371-388`) and `sandbox-router` (`proxy/resolve.go:83-130`, `cache/cache.go`, `authz/tokenreview.go`):**
  1. **Explicit `DisablePodIPRouting=true` (`SANDBOX_DISABLE_POD_IP_ROUTING=true`):**
     - By default in `v1.0.6`, the Go SDK sets `DisablePodIPRouting: false` and sends `X-Sandbox-Pod-IP: <state.PodIP>`, which causes `sandbox-router` (`proxy/resolve.go:92-94`) to dial the raw `X-Sandbox-Pod-IP` directly (`SourcePodIP`), bypassing both cache and DNS.
     - `BuildSDKOptions` (`internal/sandbox/adapter.go`) explicitly sets `opts.DisablePodIPRouting = cfg.DisablePodIPRouting` (default `true`), and `bearerTokenRoundTripper` rejects any outbound request carrying `X-Sandbox-Pod-IP` when `DisablePodIPRouting` is enabled. Every request is routed via `X-Sandbox-ID: <sandboxName>` and `X-Sandbox-Namespace: agent-sandbox` (both validated as RFC 1123 DNS labels).
  2. **Defense-in-Depth Target Resolution (Namespace-Scoped Pod-IP Cache + Per-Sandbox Headless Service DNS Fallback):**
     - **Priority 2 (`--cache-enabled=true --cache-namespace=agent-sandbox`):** In `sandbox-router/cache/cache.go`, the router watches Pods in `agent-sandbox` matching `agents.x-k8s.io/sandbox-name-hash` (`status.podIP != ""`), extracts the owning `Sandbox` CR from `pod.OwnerReferences` (`kind: Sandbox`, `controller: true` — documented in [GKE Agent Sandbox docs](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/agent-sandbox)), and indexes claimed warm-pool pods in `byName` (`SourceCacheName`).
     - **Priority 3 (Automatic DNS Fallback via `SandboxTemplate.spec.service: true`):** In `sandbox-router/proxy/resolve.go:115-120`, if the Pod-IP cache ever misses (or if a GKE managed controller version differs in pod label metadata), `Target.Resolve` automatically falls back to `<id>.<namespace>.svc.cluster.local:8888` (`SourceDNS`). Setting `spec.service: true` in `deploy/base/sandbox-template.yaml` (`api/v1beta1/sandbox_types.go:280`) instructs the `Sandbox` controller to create a per-sandbox headless `Service` (`<sandbox-name>.agent-sandbox.svc.cluster.local`), guaranteeing DNS resolution works both as a router fallback and for the `SANDBOX_CONNECTIVITY=in-cluster-service` alternative (`ConnectivityInClusterService`, which dials `sandbox.Status.ServiceFQDN` directly).
  3. **TokenReview Authentication & Authorization Boundary:**
     - `deploy/base/sandbox-router.yaml` explicitly sets `--authz-mode=tokenreview`, `--authz-tokenreview-require-token=true` (overriding the upstream `false` default in `config/flags.go:153`), and `--authz-tokenreview-audiences=sandbox-router`.
     - `bearerTokenRoundTripper` in `internal/sandbox/adapter.go` reads `/var/run/secrets/sandbox-router/token` (`audience: sandbox-router`) and fails closed if the file is missing, unreadable, or empty/whitespace.
     - **Explicit Boundary (`sandbox-router/authz/tokenreview.go:88-95`):** `TokenReviewAuthorizer` authenticates the caller identity via Kubernetes `TokenReview` and strips `Authorization` before proxying, but it does **not** perform per-sandbox ownership authorization (`SubjectAccessReview`). Network reachability to `sandbox-router-svc:8080` is restricted to `adk-agent` pods via `NetworkPolicy` (`deploy/base/networkpolicies.yaml`).

### 2.5 Kubernetes RBAC Requirements for Agent and Router Identities
- **Status:** **Verified from `clients/go/sandbox/k8s.go` and `sandbox-router/cache/cache.go`**
- **Evidence:**
  - **`adk-agent-ksa` (Namespace `Role` `adk-agent-sandbox-claimer` in `agent-sandbox`):**
    - `extensions.agents.x-k8s.io`: `sandboxclaims` -> `create`, `get`, `list`, `watch`, `delete`.
    - `agents.x-k8s.io`: `sandboxes` -> `get`, `list`, `watch`.
    - No `ClusterRole` or `pods/exec` permission is granted to the agent.
  - **`sandbox-router-ksa`:**
    - `ClusterRole` `sandbox-router-authz-delegator`: `authentication.k8s.io` `tokenreviews` -> `create`.
    - Namespace `Role` `sandbox-router-cache-reader` (in `agent-sandbox` only, matching `--cache-namespace=agent-sandbox`): `core/v1` `pods` -> `get`, `list`, `watch`. No cluster-wide Pod list/watch permission is granted.

### 2.6 GKE Validating Admission Policy (VAP) Requirements
- **Status:** **Verified from GKE Official Documentation**
- **Evidence:** GKE rejects `Sandbox` / `SandboxTemplate` manifests unless they include:
  - `runtimeClassName: gvisor`
  - `automountServiceAccountToken: false`
  - `securityContext.runAsNonRoot: true`
  - `containers[*].securityContext.capabilities.drop: ["ALL"]`
  - Explicit `containers[*].resources.limits` (CPU and memory)
  - `nodeSelector: { "sandbox.gke.io/runtime": "gvisor" }`
  - `tolerations: [{ key: "sandbox.gke.io/runtime", value: "gvisor", effect: "NoSchedule" }]`
  - No `hostNetwork`, `hostPID`, `hostIPC`, `privileged: true`, `HostPath`, `capabilities.add`, `hostPort`, custom `sysctls`, or projected SA token volumes.

### 2.7 Controller & Router Metrics Availability on GKE Autopilot
- **Status:** **Partially Managed / Verified Workaround Implemented**
- **Evidence:**
  - Upstream `agent-sandbox-controller` defines 8 Prometheus metrics (`agent_sandboxes`, `agent_sandbox_warmpool_size`, `agent_sandbox_claim_creation_total`, `agent_sandbox_claim_controller_startup_latency_ms`, `agent_sandbox_claim_startup_latency_ms`, `agent_sandbox_client_claim_startup_latency_ms`, `agent_sandbox_creation_latency_ms`, `agent_sandbox_build_info`).
  - However, when enabled via the GKE-managed add-on (`--enable-agent-sandbox`), the controller runs in the Google-managed control plane (leader lease in `gke-managed-agentsandbox`) rather than as a user-scrapable pod in `agent-sandbox-system`.
  - Therefore:
    1. Application-side metrics (`adk_sandbox_*`, including warm-pool claim wait latency and active sandboxes) and `sandbox-router` metrics (`sandbox_router_*`) are directly scraped via GKE Managed Service for Prometheus `PodMonitoring` resources.
    2. GKE system metrics (`kubernetes.io/container/*` and `kubernetes.io/pod/*`) provide real-time pod inventory, CPU, and memory panels for warm-pool and claimed sandbox pods.
    3. Upstream controller metrics (`agent_sandboxes`, `agent_sandbox_warmpool_size`) are documented and included as optional/reference queries in `docs/MONITORING.md`.

---

## 3. Authoritative Sources Consulted

- [Enable Agent Sandbox on GKE](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/how-install-agent-sandbox)
- [Isolate AI code execution with Agent Sandbox on GKE](https://docs.cloud.google.com/kubernetes-engine/docs/how-to/agent-sandbox)
- [kubernetes-sigs/agent-sandbox (v1.0.6)](https://github.com/kubernetes-sigs/agent-sandbox/tree/v1.0.6)
- [Agent Sandbox Go SDK (`clients/go/sandbox`)](https://github.com/kubernetes-sigs/agent-sandbox/tree/v1.0.6/clients/go/sandbox)
- [Agent Sandbox Router (`sandbox-router`)](https://github.com/kubernetes-sigs/agent-sandbox/tree/v1.0.6/sandbox-router)
- [Google ADK for Go (`google/adk-go` v2.5.0)](https://github.com/google/adk-go)
- [Google Cloud Managed Service for Prometheus](https://docs.cloud.google.com/stackdriver/docs/managed-prometheus)
- [Terraform Google Provider `google_container_cluster`](https://registry.terraform.io/providers/hashicorp/google/latest/docs/resources/container_cluster)
