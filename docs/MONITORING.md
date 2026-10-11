# Cloud Monitoring & Observability

This project uses **Google Cloud Monitoring**, **Google Cloud Managed Service for Prometheus (GMP)**, and **Cloud Logging** without installing Grafana or third-party observability stacks.

---

## 1. Application & Observatory Metrics (`internal/metrics/metrics.go`)

Exposed by `cmd/agent` on `GET :9090/metrics` (`containerPort: 9090`, port name `metrics`, and also on the Observatory HTTP server `:8080/metrics`) and scraped every `30s` by `PodMonitoring/adk-agent-monitoring` (`selector: app.kubernetes.io/name=adk-agent, app.kubernetes.io/component=adk-agent`, `port: metrics`):

| Metric Name (GMP Type: `prometheus.googleapis.com/<name>/<suffix>`) | Type | Labels | Description |
|---|---|---|---|
| `adk_sandbox_execution_requests_total` (`/counter`) | Counter | `status`, `category` | Total Go sandbox execution requests by outcome (`success`, `nonzero_exit`, `error`) and error category (`none`, `validation`, `provisioning`, `compilation`, `execution`, `timeout`, `router`, `cleanup`). |
| `adk_sandbox_execution_duration_seconds` (`/histogram`) | Histogram | `status`, `exit_code` | End-to-end execution duration in seconds. |
| `adk_sandbox_claim_provisioning_duration_seconds` (`/histogram`) | Histogram | — | Time spent creating a `SandboxClaim` and waiting for a ready sandbox pod. |
| `adk_sandbox_claim_provisioning_by_type_duration_seconds` (`/histogram`) | Histogram | `launch_type` | Claim provisioning duration segmented by `launch_type` (`warm` vs `cold`). |
| `adk_sandbox_cleanup_total` (`/counter`) | Counter | `result` | Sandbox claim deletion outcomes (`success`, `error`). |
| `adk_sandbox_output_truncations_total` (`/counter`) | Counter | — | Count of executions where `stdout` or `stderr` exceeded `MAX_OUTPUT_BYTES`. |
| `adk_sandbox_active_executions` (`/gauge`) | Gauge | — | Number of currently in-flight sandbox executions. |
| `adk_sandbox_warm_pool_replicas` (`/gauge`) | Gauge | `pool`, `state` | Live `SandboxWarmPool` replica counts for `go-runtime-warmpool` and `go-runtime-coldpool` by state (`desired`, `ready`, `available`, `replenishing`). |
| `adk_sandbox_cluster_sandboxes` (`/gauge`) | Gauge | `state` | Live `Sandbox` and `SandboxClaim` counts in `agent-sandbox` by lifecycle state (`warm_idle`, `claimed_warm`, `claimed_cold`, `unready`, `active_claims`). |
| `adk_sandbox_benchmark_runs_total` (`/counter`) | Counter | `strategy`, `status` | Total Observatory benchmark runs by allocation strategy (`warm-pool`, `cold-start`, `mixed`) and status. |
| `adk_sandbox_benchmark_tasks_total` (`/counter`) | Counter | `strategy`, `launch_type`, `status` | Total Observatory benchmark tasks by strategy, `launch_type` (`warm`, `cold`), and outcome. |

### Continuous Telemetry & External Claim Observation

To ensure Cloud Monitoring histogram and rate panels never show empty gaps (`NaN` when `ALIGN_DELTA` sample count is `0`) whether benchmarks are run in-cluster or from a local workstation:
1. **Per-Launch-Type Claim Latency (`internal/sandbox/adapter.go`):** `Adapter.Execute` records both `ObserveClaimDuration` and `ObserveClaimDurationByType("warm" | "cold")` on every sandbox claim.
2. **External Benchmark Claim Observer (`internal/observatory/k8s_inspector.go`):** When benchmarks are triggered from an external client (such as a local `localhost:8080` server or `./bin/loadtest`), the in-cluster `adk-agent` pod's `ClusterInspector` observes `SandboxClaim` creations, readiness transitions (`warm` vs `cold`), execution completions, and claim cleanups in Kubernetes and records them into the in-cluster Prometheus registry scraped by GMP.
3. **Continuous Idle Canary (`cmd/agent/main.go`):** When no benchmark is active, the in-cluster `adk-agent` pod runs a lightweight warm-pool probe every `30s` and a cold-start probe every `90s` (`runContinuousSandboxCanary`), keeping all p95/mean latency histograms, execution rates, cleanup rates, and router metrics continuously populated across every `120s` alignment window.

---

## 2. Sandbox Router Metrics (`sigs.k8s.io/agent-sandbox@v1.0.6/sandbox-router/observability/metrics.go`)

Exposed by `sandbox-router` on `GET :9090/metrics` (`--metrics-bind-address=:9090`, `containerPort: 9090`, port name `metrics`) and scraped every `30s` by `PodMonitoring/sandbox-router-monitoring` (`selector: app.kubernetes.io/name=sandbox-router, app.kubernetes.io/component=sandbox-router`, `port: metrics`):

- `sandbox_router_requests_total{method, code, sandbox_namespace}` (`/counter`)
- `sandbox_router_request_duration_seconds` (`/histogram`)
- `sandbox_router_inflight_requests` (`/gauge`)
- `sandbox_router_upstream_errors_total{sandbox_namespace, reason}` (`/counter`)
- `sandbox_router_authz_decisions_total{sandbox_namespace, decision}` (`/counter`)

---

## 3. GKE-Managed Controller Metrics Design Note

In upstream `sigs.k8s.io/agent-sandbox`, the standalone controller defines metrics such as `agent_sandboxes` and `agent_sandbox_warmpool_size`. However, when using the **GKE-managed Agent Sandbox add-on** (`agent_sandbox_config { enabled = true }`), the controller runs in the Google-managed control plane where flags and user-namespace `PodMonitoring` targets are not user-configurable.

Instead of relying on unexposed control-plane endpoints, `ClusterInspector` in `adk-agent` queries the live Kubernetes `SandboxWarmPool`, `Sandbox`, and `SandboxClaim` CRDs and exports `adk_sandbox_warm_pool_replicas` and `adk_sandbox_cluster_sandboxes` directly to GMP, while pod resource utilization in `agent-sandbox` is measured via standard GKE system metrics (`kubernetes.io/container/cpu/core_usage_time` and `kubernetes.io/container/memory/used_bytes`).

---

## 4. Cloud Monitoring Dashboard (`dashboards/agent-sandbox-dashboard.json`)

Provisioned via `terraform/modules/monitoring` (`google_monitoring_dashboard`), the dashboard contains **12 tiles** using a `120s` alignment period (4x the `30s` `PodMonitoring` scrape interval) for all Prometheus rate and histogram queries:

1. **ADK Sandbox Execution Rate (by Status & Category)** — `adk_sandbox_execution_requests_total/counter` (`ALIGN_RATE`, `REDUCE_SUM`)
2. **ADK Sandbox Execution Duration (p95 & Mean)** — `adk_sandbox_execution_duration_seconds/histogram` (`ALIGN_DELTA`, `REDUCE_PERCENTILE_95` & `REDUCE_MEAN`)
3. **Sandbox Claim Provisioning Latency (p95 & Mean)** — `adk_sandbox_claim_provisioning_duration_seconds/histogram` (`ALIGN_DELTA`, `REDUCE_PERCENTILE_95` & `REDUCE_MEAN`)
4. **Active Executions, Cleanup Outcomes & Output Truncations** — `adk_sandbox_active_executions/gauge`, `adk_sandbox_cleanup_total/counter`, `adk_sandbox_output_truncations_total/counter`
5. **Sandbox Router Requests, In-Flight & Upstream Errors** — `sandbox_router_requests_total/counter`, `sandbox_router_inflight_requests/gauge`, `sandbox_router_upstream_errors_total/counter`
6. **Sandbox Router Latency (p95) & TokenReview Authz Decisions** — `sandbox_router_request_duration_seconds/histogram`, `sandbox_router_authz_decisions_total/counter`
7. **GKE Sandbox Namespace Container CPU Usage** — `kubernetes.io/container/cpu/core_usage_time`
8. **GKE Sandbox Namespace Container Memory Usage** — `kubernetes.io/container/memory/used_bytes`
9. **Warm Pool vs. Cold Start Claim Latency (p95 by Launch Type)** — `adk_sandbox_claim_provisioning_by_type_duration_seconds/histogram` (`groupBy: metric.label.launch_type`)
10. **Warm Pool Capacity & Cluster Sandbox Lifecycle States** — `adk_sandbox_warm_pool_replicas/gauge`, `adk_sandbox_cluster_sandboxes/gauge`
11. **Observatory Benchmark Task Rate (by Strategy & Launch Type)** — `adk_sandbox_benchmark_tasks_total/counter` (`groupBy: strategy, launch_type`)
12. **GMP Scrape Target Health & Samples Scraped** — `prometheus.googleapis.com/up/gauge`, `prometheus.googleapis.com/scrape_samples_scraped/gauge`

### Verifying Live GMP Ingestion via Cloud Monitoring API

You can verify that GKE Managed Service for Prometheus is actively scraping `PodMonitoring/adk-agent-monitoring` and `PodMonitoring/sandbox-router-monitoring` using read-only Cloud Monitoring API queries:

```bash
# List registered Prometheus metric descriptors for adk_sandbox_* and sandbox_router_*
curl -s -H "Authorization: Bearer $(gcloud auth print-access-token)" \
  "https://monitoring.googleapis.com/v3/projects/${GOOGLE_CLOUD_PROJECT}/metricDescriptors?filter=metric.type%3Dstarts_with(%22prometheus.googleapis.com/%22)" \
  | jq -r '.metricDescriptors[].type' | sort
```

---

## 5. Structured Logging & Redaction (`internal/logging`)

Both `cmd/agent` and `cmd/sandbox-runtime` emit structured JSON logs (`log/slog`) to stdout/stderr for ingestion by GKE Cloud Logging (`SYSTEM_COMPONENTS` and `WORKLOADS`).
The `ReplaceAttr` filter in `internal/logging/logging.go` automatically replaces values for sensitive keys (`code`, `source`, `source_code`, `stdout`, `stderr`, `token`, `bearer_token`, `router_bearer_token`, `authorization`, `secret`, `password`, `credential`, `credentials`, `api_key`) with `"[REDACTED]"`.
