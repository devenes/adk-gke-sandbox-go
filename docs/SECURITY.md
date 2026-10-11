# Security Boundaries & Threat Controls

## 1. Kernel & Container Isolation (`gVisor` + PodSecurity `restricted`)

All untrusted Go compilation and execution runs inside pods provisioned from `deploy/base/sandbox-template.yaml`:

- **gVisor Sandbox (`runtimeClassName: gvisor`):** Enforced both in `SandboxTemplate` and by GKE's built-in `ValidatingAdmissionPolicy` (`gke-agent-sandbox-pod-Write-validation`). User-space kernel interception isolates the host Linux kernel from syscalls made by compiled Go binaries.
- **Non-Root Execution:** Runs as UID/GID `65532` (`runAsNonRoot: true`, `runAsUser: 65532`, `runAsGroup: 65532`, `fsGroup: 65532`).
- **Read-Only Root Filesystem:** `readOnlyRootFilesystem: true` with size-bounded `emptyDir` mounts (`workspace: 256Mi`, `gocache: 512Mi`, `tmp: 256Mi`).
- **Dropped Capabilities & Seccomp:** `allowPrivilegeEscalation: false`, `capabilities.drop: ["ALL"]`, `seccompProfile.type: RuntimeDefault`, `hostNetwork: false`, `hostPID: false`, `hostIPC: false`.

---

## 2. Zero Credential Exposure Inside Sandboxes

Untrusted code inside the sandbox has **zero access** to Google Cloud or Kubernetes credentials:

| Identity | Used By | Kubernetes RBAC | Google Cloud Workload Identity | `automountServiceAccountToken` |
|---|---|---|---|---|
| `adk-agent-ksa` | ADK Go Agent (`adk-agent`) | Namespace `Role` (`sandboxclaims`, `sandboxes` in `agent-sandbox`) | Bound to `adk-sandbox-agent` GSA (`roles/aiplatform.user`, `roles/monitoring.metricWriter`, `roles/logging.logWriter`) | `true` (+ projected `audience: sandbox-router` token at `/var/run/secrets/sandbox-router/token`) |
| `sandbox-router-ksa` | Sandbox Router (`sandbox-router`) | `ClusterRole` (`authentication.k8s.io/tokenreviews` `create`) + Namespace `Role` (`core/v1` `pods` `get`, `list`, `watch` in `agent-sandbox` only) | None | `true` |
| `sandbox-runtime-ksa` | Sandbox Pods (`go-runtime-template`) | **None** | **None** | **`false`** |

Additionally:
- `SandboxTemplate.spec` sets `envVarsInjectionPolicy: Disallowed` and omits `volumeClaimTemplates`.
- `sandbox-router` strips the `Authorization` header before proxying requests to the sandbox pod.
- `internal/runtime/runner.go` strips the child process environment when executing the compiled binary (`./sandbox-app`), passing only `PATH`, `HOME`, and `TMPDIR`.

---

## 3. Network Isolation (`deploy/base/networkpolicies.yaml` & `deploy/base/sandbox-template.yaml`)

1. **`SandboxTemplate.spec.networkPolicyManagement: Unmanaged`:** Prevents the Agent Sandbox controller from generating a default permissive `NetworkPolicy` that would allow public internet egress from sandbox pods.
2. **`default-deny-all`:** Denies all ingress and egress traffic in the `agent-sandbox` namespace by default.
3. **`sandbox-pods-isolation`:**
   - **Ingress:** Allows TCP `8888` **only** from `sandbox-router` pods within `agent-sandbox`.
   - **Egress:** `[]` (completely empty). Sandbox pods cannot reach the public internet, cannot download Go modules (`GOPROXY=off`), cannot reach the Kubernetes API server, cannot query the GKE metadata server (`169.254.169.254` / `metadata.google.internal`), and cannot reach peer pods.
4. **`sandbox-router-network-policy`:**
   - **Ingress:** Allows TCP `8080` only from `adk-agent` pods, TCP `9090` for Prometheus metrics scraping, and TCP `8081` for kubelet health probes.
   - **Egress:** Allows TCP `8888` to `sandbox-pod`, DNS (`53`) to `kube-system`, and HTTPS (`443`) to the Kubernetes API server for `TokenReview` and namespace-scoped Pod watch (explicitly excluding `169.254.169.254/32`).
5. **Internal-Only Router Service:** `sandbox-router-svc` is a `ClusterIP` Service. No `Gateway`, `Ingress`, `LoadBalancer`, or `NodePort` exposes the router outside the cluster.

---

## 4. Authenticated Router Proxy, `DisablePodIPRouting`, and Authorization Boundaries

`sandbox-router` (`registry.k8s.io/agent-sandbox/sandbox-router-go:v1.0.6`) is configured in `deploy/base/sandbox-router.yaml` with:
- `--authz-mode=tokenreview`
- `--authz-tokenreview-require-token=true` (critical: upstream defaults this flag to `false`, so setting `true` explicitly guarantees missing bearer tokens are rejected with `401 Unauthorized`)
- `--authz-tokenreview-audiences=sandbox-router`
- `--cache-enabled=true`
- `--cache-namespace=agent-sandbox`

And on the client side (`internal/sandbox/adapter.go` + `deploy/base/agent-deployment.yaml`):
- `DisablePodIPRouting` is explicitly set to `true` (`SANDBOX_DISABLE_POD_IP_ROUTING=true`), and `bearerTokenRoundTripper` rejects any outbound request carrying `X-Sandbox-Pod-IP`, forcing all router traffic through `<namespace>/<sandbox-name>` resolution (`X-Sandbox-Namespace` and `X-Sandbox-ID`, both validated as RFC 1123 DNS labels).
- Every request from `adk-agent` attaches a projected Kubernetes ServiceAccount JWT (`Authorization: Bearer <token>` with `audience: sandbox-router`), and `bearerTokenRoundTripper` fails closed if the configured token file is missing, unreadable, or empty/whitespace.
- `deploy/base/sandbox-template.yaml` sets `spec.service: true` so every `Sandbox` also receives a headless Kubernetes `Service` (`<sandbox-name>.agent-sandbox.svc.cluster.local`), providing automatic DNS fallback in `sandbox-router` (`proxy/resolve.go:115-120`) if the Pod-IP cache ever misses, as well as supporting the optional `SANDBOX_CONNECTIVITY=in-cluster-service` mode.

### Explicit Boundary Between Authentication, Network Reachability, and Sandbox Authorization

| Layer | Enforced By | What It Guarantees | What It Does **Not** Guarantee |
|---|---|---|---|
| **Caller Authentication** | `sandbox-router` `--authz-mode=tokenreview` (`--authz-tokenreview-require-token=true`, `--authz-tokenreview-audiences=sandbox-router`) | Verifies via Kubernetes `authentication.k8s.io/v1` `TokenReview` that the caller holds a valid, unexpired Kubernetes JWT minted for audience `sandbox-router`. | Does **not** verify which specific `Sandbox` CR the caller created or owns (`TokenReviewAuthorizer` in `v1.0.6` does not issue `SubjectAccessReview` or check per-sandbox ownership). |
| **Network-Level Reachability** | `NetworkPolicy` (`sandbox-router-network-policy` & `sandbox-pods-isolation`) + `ClusterIP` `Service` | Restricts TCP `8080` ingress on `sandbox-router` exclusively to `adk-agent` pods in `agent-sandbox`, and restricts TCP `8888` ingress on `sandbox-pod` exclusively to `sandbox-router` pods. | Does not distinguish between multiple tenants if untrusted workloads were co-located with `app.kubernetes.io/component: adk-agent` in the same namespace. |
| **Sandbox-Level Authorization** | Single-tenant `adk-agent` identity + `DisablePodIPRouting=true` + namespace-scoped router cache (`--cache-namespace=agent-sandbox`) | Prevents raw Pod-IP SSRF (`X-Sandbox-Pod-IP` disabled) and restricts target resolution to `Sandbox` resources inside `agent-sandbox`. | Per-sandbox cryptographic token binding requires `--authz-mode=scoped-token` (v2 Ed25519 target tokens), which is not used in this single-agent MVP. |

---

## 5. Application & Runtime Resource Bounds

- **Source Validation:** Both `internal/execution/policy.go` and `internal/runtime/runner.go` reject empty source, invalid UTF-8, null bytes, non-`package main` AST headers (`go/parser`), and sources larger than `MAX_SOURCE_BYTES` (`64 KiB`).
- **Strict Shell-Free `run-go` Protocol:** `POST /execute` in `internal/runtime/server.go` accepts **only** the base64-encoded JSON `run-go <base64-json>` command format and rejects all arbitrary shell commands (`400 Bad Request`). Neither user source code nor CLI arguments are ever passed to `/bin/sh -c`.
- **Path Traversal Protection:** `POST /upload`, `GET /download/`, `GET /list/`, `GET /exists/`, and `validateStagedFilename` reject path traversal (`..`), slashes in staged filenames, and absolute paths outside the workspace.
- **Process Group Termination:** Child processes (`go build` and `./sandbox-app`) are started with `Setpgid: true`. On timeout or context cancellation, `syscall.Kill(-pid, syscall.SIGKILL)` terminates the entire process group and returns `timed_out = true` (`exit_code = 124`).
- **Output Truncation & Log Redaction:** `stdout` and `stderr` are capped at both the runtime buffer layer and the `execution.Service` layer (`MAX_OUTPUT_BYTES`), and `internal/logging` automatically redacts `source`, `code`, `stdout`, `stderr`, `token`, and credential keys from structured logs.
