# Cloud Monitoring & Observability

This project uses **Google Cloud Monitoring**, **Google Cloud Managed Service for Prometheus (GMP)**, and **Cloud Logging** without installing Grafana or third-party observability stacks.

---

## 1. Confirmed Application Metrics (`internal/metrics/metrics.go`)

Exposed by `cmd/agent` on `GET :9090/metrics` (`containerPort: 9090`, port name `metrics`) and scraped by `PodMonitoring/adk-agent-monitoring` (`selector: app.kubernetes.io/name=adk-agent, app.kubernetes.io/component=adk-agent`, `port: metrics`):

| Metric Name (GMP Type: `prometheus.googleapis.com/<name>/<suffix>`) | Type | Labels | Description |
|---|---|---|---|
| `adk_sandbox_execution_requests_total` (`/counter`) | Counter | `status`, `category` | Total Go sandbox execution requests by outcome (`success`, `nonzero_exit`, `error`) and error category (`none`, `validation`, `provisioning`, `compilation`, `execution`, `timeout`, `router`, `cleanup`). |
| `adk_sandbox_execution_duration_seconds` (`/histogram`) | Histogram | `status`, `exit_code` | End-to-end execution duration in seconds. |
| `adk_sandbox_claim_provisioning_duration_seconds` (`/histogram`) | Histogram | — | Time spent creating a `SandboxClaim` and waiting for a warm sandbox pod. |
| `adk_sandbox_cleanup_total` (`/counter`) | Counter | `result` | Sandbox claim deletion outcomes (`success`, `error`). |
| `adk_sandbox_output_truncations_total` (`/counter`) | Counter | — | Count of executions where `stdout` or `stderr` exceeded `MAX_OUTPUT_BYTES`. |
| `adk_sandbox_active_executions` (`/gauge`) | Gauge | — | Number of currently in-flight sandbox executions. |

---

## 2. Confirmed Sandbox Router Metrics (`sigs.k8s.io/agent-sandbox@v1.0.6/sandbox-router/observability/metrics.go`)

Exposed by `sandbox-router` on `GET :9090/metrics` (`--metrics-bind-address=:9090`, `containerPort: 9090`, port name `metrics`) and scraped by `PodMonitoring/sandbox-router-monitoring` (`selector: app.kubernetes.io/name=sandbox-router, app.kubernetes.io/component=sandbox-router`, `port: metrics`):

- `sandbox_router_requests_total{method, code, sandbox_namespace}` (`/counter`)
- `sandbox_router_request_duration_seconds` (`/histogram`)
- `sandbox_router_inflight_requests` (`/gauge`)
- `sandbox_router_upstream_errors_total{sandbox_namespace, reason}` (`/counter`)
- `sandbox_router_authz_decisions_total{sandbox_namespace, decision}` (`/counter`)

---

## 3. Unverified GKE-Managed Controller Metrics (Not Used in Dashboard)

In upstream `sigs.k8s.io/agent-sandbox`, the standalone controller defines metrics such as `agent_sandboxes` and `agent_sandbox_warmpool_size`. However, when using the **GKE-managed Agent Sandbox add-on** (`agent_sandbox_config { enabled = true }`), the controller runs in the Google-managed control plane where flags and user-namespace `PodMonitoring` targets are not user-configurable.

Therefore, **no unverified managed-controller metrics are queried in `dashboards/agent-sandbox-dashboard.json`**. Instead, warm-pool claim latency is measured directly by the agent (`adk_sandbox_claim_provisioning_duration_seconds`) and pod resource utilization in `agent-sandbox` is measured via standard GKE system metrics (`kubernetes.io/container/cpu/core_usage_time` and `kubernetes.io/container/memory/used_bytes`).

---

## 4. Cloud Monitoring Dashboard (`dashboards/agent-sandbox-dashboard.json`)

Provisioned via `terraform/modules/monitoring` (`google_monitoring_dashboard`), the dashboard contains 8 tiles covering only confirmed metrics:
1. ADK Sandbox Execution Rate (by Status & Category) — `adk_sandbox_execution_requests_total/counter`
2. ADK Sandbox Execution Duration (p95) — `adk_sandbox_execution_duration_seconds/histogram`
3. Sandbox Claim Provisioning Latency (p95) — `adk_sandbox_claim_provisioning_duration_seconds/histogram`
4. Active Executions, Cleanup Outcomes & Output Truncations — `adk_sandbox_active_executions/gauge`, `adk_sandbox_cleanup_total/counter`, `adk_sandbox_output_truncations_total/counter`
5. Sandbox Router Requests & Upstream Errors — `sandbox_router_requests_total/counter`, `sandbox_router_upstream_errors_total/counter`
6. Sandbox Router Latency (p95) & TokenReview Authz Decisions — `sandbox_router_request_duration_seconds/histogram`, `sandbox_router_authz_decisions_total/counter`
7. GKE `agent-sandbox` Namespace Container CPU Usage — `kubernetes.io/container/cpu/core_usage_time`
8. GKE `agent-sandbox` Namespace Container Memory Usage — `kubernetes.io/container/memory/used_bytes`

### Verifying Live GMP Ingestion via Cloud Monitoring API

You can verify that GKE Managed Service for Prometheus is actively scraping `PodMonitoring/adk-agent-monitoring` and `PodMonitoring/sandbox-router-monitoring` using read-only Cloud Monitoring API queries:

```bash
# List registered Prometheus metric descriptors for adk_sandbox_* and sandbox_router_*
curl -s -H "Authorization: Bearer $(gcloud auth print-access-token)" \
  "https://monitoring.googleapis.com/v3/projects/your-gcp-project-id/metricDescriptors?filter=metric.type%3Dstarts_with(%22prometheus.googleapis.com/adk_sandbox_%22)%20OR%20metric.type%3Dstarts_with(%22prometheus.googleapis.com/sandbox_router_%22)" \
  | jq -r '.metricDescriptors[].type'
```

Confirmed live metric descriptors:
- `prometheus.googleapis.com/adk_sandbox_active_executions/gauge`
- `prometheus.googleapis.com/adk_sandbox_claim_provisioning_duration_seconds/histogram`
- `prometheus.googleapis.com/adk_sandbox_cleanup_total/counter`
- `prometheus.googleapis.com/adk_sandbox_execution_duration_seconds/histogram`
- `prometheus.googleapis.com/adk_sandbox_execution_requests_total/counter`
- `prometheus.googleapis.com/adk_sandbox_output_truncations_total/counter`
- `prometheus.googleapis.com/sandbox_router_authz_decisions_total/counter`
- `prometheus.googleapis.com/sandbox_router_inflight_requests/gauge`
- `prometheus.googleapis.com/sandbox_router_request_duration_seconds/histogram`
- `prometheus.googleapis.com/sandbox_router_requests_total/counter`
- `prometheus.googleapis.com/sandbox_router_upstream_errors_total/counter`

---

## 5. Structured Logging & Redaction (`internal/logging`)

Both `cmd/agent` and `cmd/sandbox-runtime` emit structured JSON logs (`log/slog`) to stdout/stderr for ingestion by GKE Cloud Logging (`SYSTEM_COMPONENTS` and `WORKLOADS`).
The `ReplaceAttr` filter in `internal/logging/logging.go` automatically replaces values for sensitive keys (`code`, `source`, `source_code`, `stdout`, `stderr`, `token`, `bearer_token`, `router_bearer_token`, `authorization`, `secret`, `password`, `credential`, `credentials`, `api_key`) with `"[REDACTED]"`.
