package loadtest

import "time"

// Mode selects the execution path under test.
type Mode string

const (
	// ModeEndToEnd runs the full ADK v2 Gemini agent + execute_go_code tool + GKE Agent Sandbox path.
	ModeEndToEnd Mode = "end-to-end"
	// ModeSandboxOnly runs the deterministic Go program directly through execution.Service -> sandbox.Adapter -> GKE Agent Sandbox without Vertex AI model calls.
	ModeSandboxOnly Mode = "sandbox-only"
)

// StageConfig configures a single concurrency stage of the load test.
type StageConfig struct {
	StageNumber int
	Concurrency int
	TaskCount   int
	TaskTimeout time.Duration
	Stagger     time.Duration
	Mode        Mode
}

// TaskResult captures the complete structured outcome and timing breakdown of one load-test task.
type TaskResult struct {
	TaskID           string `json:"task_id"`
	StageConcurrency int    `json:"stage_concurrency"`
	TaskIndex        int    `json:"task_index"`
	Mode             Mode   `json:"mode"`
	ExpectedMessage  string `json:"expected_message"`

	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`

	Success          bool   `json:"success"`
	FinalStatus      string `json:"final_status"`
	FailureReason    string `json:"failure_reason,omitempty"`
	ErrorCategory    string `json:"error_category,omitempty"`
	ErrorMessage     string `json:"error_message,omitempty"`
	IsTimeout        bool   `json:"is_timeout,omitempty"`
	IsCanceled       bool   `json:"is_canceled,omitempty"`
	IsAuthError      bool   `json:"is_auth_error,omitempty"`
	IsRateLimit      bool   `json:"is_rate_limit,omitempty"`
	IsModelError     bool   `json:"is_model_error,omitempty"`
	IsSandboxError   bool   `json:"is_sandbox_error,omitempty"`
	IsExitCodeError  bool   `json:"is_exit_code_error,omitempty"`
	IsUnexpectedOut  bool   `json:"is_unexpected_stdout,omitempty"`
	IsCleanupFailure bool   `json:"is_cleanup_failure,omitempty"`

	EndToEndDurationMs      float64  `json:"end_to_end_duration_ms"`
	ModelDurationMs         *float64 `json:"model_duration_ms,omitempty"`
	SandboxTotalDurationMs  *float64 `json:"sandbox_total_duration_ms,omitempty"`
	ProvisioningDurationMs  *float64 `json:"provisioning_duration_ms,omitempty"`
	CodeExecutionDurationMs *float64 `json:"code_execution_duration_ms,omitempty"`
	CleanupDurationMs       *float64 `json:"cleanup_duration_ms,omitempty"`

	ModelCalls       int `json:"model_calls"`
	OriginalAttempts int `json:"original_attempts"`
	RetryAttempts    int `json:"retry_attempts"`

	GeneratedSource  string `json:"generated_source,omitempty"`
	Stdout           string `json:"stdout,omitempty"`
	Stderr           string `json:"stderr,omitempty"`
	ExitCode         int    `json:"exit_code"`
	Stage            string `json:"stage,omitempty"`
	ClaimName        string `json:"claim_name,omitempty"`
	SandboxName      string `json:"sandbox_name,omitempty"`
	CleanupSucceeded bool   `json:"cleanup_succeeded"`
	AgentResponse    string `json:"agent_response,omitempty"`
}

// LatencySummary summarizes a latency distribution in milliseconds.
type LatencySummary struct {
	Available bool    `json:"available"`
	Count     int     `json:"count"`
	MinMs     float64 `json:"min_ms,omitempty"`
	AvgMs     float64 `json:"avg_ms,omitempty"`
	P50Ms     float64 `json:"p50_ms,omitempty"`
	P95Ms     float64 `json:"p95_ms,omitempty"`
	MaxMs     float64 `json:"max_ms,omitempty"`
}

// ErrorBreakdown categorizes all failures observed during a stage.
type ErrorBreakdown struct {
	TimeoutErrors          int `json:"timeout_errors"`
	CancellationErrors     int `json:"cancellation_errors"`
	AuthenticationErrors   int `json:"authentication_errors"`
	RateLimitErrors        int `json:"rate_limit_errors"`
	ModelAPIErrors         int `json:"model_api_errors"`
	SandboxProvisionErrors int `json:"sandbox_provisioning_errors"`
	SandboxRouterErrors    int `json:"sandbox_router_errors"`
	SandboxExecutionErrors int `json:"sandbox_execution_errors"`
	ExitCodeFailures       int `json:"exit_code_failures"`
	UnexpectedStdoutErrors int `json:"unexpected_stdout_errors"`
	CleanupFailures        int `json:"cleanup_failures"`
}

// RouterMetricsSnapshot captures Prometheus counters from the in-cluster sandbox-router pods.
type RouterMetricsSnapshot struct {
	Available            bool    `json:"available"`
	RequestsTotal        float64 `json:"requests_total"`
	UpstreamErrorsTotal  float64 `json:"upstream_errors_total"`
	UpstreamRetriesTotal float64 `json:"upstream_retries_total"`
	AuthzAllowTotal      float64 `json:"authz_allow_total"`
	AuthzDenyTotal       float64 `json:"authz_deny_total"`
	InflightRequests     float64 `json:"inflight_requests"`
}

// RouterMetricsDelta reports the change in sandbox-router counters across a stage.
type RouterMetricsDelta struct {
	Available            bool    `json:"available"`
	RequestsDelta        float64 `json:"requests_delta"`
	UpstreamErrorsDelta  float64 `json:"upstream_errors_delta"`
	UpstreamRetriesDelta float64 `json:"upstream_retries_delta"`
	AuthzAllowDelta      float64 `json:"authz_allow_delta"`
	AuthzDenyDelta       float64 `json:"authz_deny_delta"`
}

// WorkloadStatus records readiness and restart counts for a Kubernetes workload.
type WorkloadStatus struct {
	Name          string `json:"name"`
	ReadyReplicas int    `json:"ready_replicas"`
	TotalReplicas int    `json:"total_replicas"`
	RestartCount  int    `json:"restart_count"`
	Healthy       bool   `json:"healthy"`
}

// ClusterSnapshot captures the live GKE cluster state before or after a stage.
type ClusterSnapshot struct {
	CapturedAt          time.Time             `json:"captured_at"`
	Context             string                `json:"context"`
	Namespace           string                `json:"namespace"`
	AgentDeployment     WorkloadStatus        `json:"agent_deployment"`
	RouterDeployment    WorkloadStatus        `json:"router_deployment"`
	WarmPoolReady       int                   `json:"warm_pool_ready"`
	WarmPoolDesired     int                   `json:"warm_pool_desired"`
	ActiveSandboxes     int                   `json:"active_sandboxes"`
	ActiveSandboxClaims []string              `json:"active_sandbox_claims"`
	ActiveClaimCount    int                   `json:"active_claim_count"`
	RecentWarningEvents []string              `json:"recent_warning_events,omitempty"`
	RouterErrorLogs     []string              `json:"router_error_logs,omitempty"`
	RouterMetrics       RouterMetricsSnapshot `json:"router_metrics"`
}

// StageReport holds the complete metrics, cluster snapshots, and per-task results for one stage.
type StageReport struct {
	StageNumber int    `json:"stage_number"`
	Mode        Mode   `json:"mode"`
	Concurrency int    `json:"concurrency"`
	Requested   int    `json:"requested_tasks"`
	TaskTimeout string `json:"task_timeout"`
	Stagger     string `json:"stagger"`

	StartedAt   time.Time `json:"started_at"`
	CompletedAt time.Time `json:"completed_at"`
	WallClockMs float64   `json:"wall_clock_duration_ms"`

	MaxInFlight        int `json:"observed_max_in_flight"`
	MaxModelInFlight   int `json:"observed_max_model_in_flight"`
	MaxSandboxInFlight int `json:"observed_max_sandbox_in_flight"`

	SuccessfulTasks int     `json:"successful_tasks"`
	FailedTasks     int     `json:"failed_tasks"`
	SuccessRate     float64 `json:"success_rate"`
	SuccessRatePct  float64 `json:"success_rate_pct"`

	OriginalAttemptsTotal int `json:"original_attempts_total"`
	RetryAttemptsTotal    int `json:"retry_attempts_total"`

	EndToEndLatencyAll     LatencySummary `json:"end_to_end_latency_all_ms"`
	EndToEndLatencySuccess LatencySummary `json:"end_to_end_latency_success_ms"`
	ModelLatency           LatencySummary `json:"model_latency_ms"`
	ProvisioningLatency    LatencySummary `json:"sandbox_provisioning_latency_ms"`
	CodeExecutionLatency   LatencySummary `json:"code_execution_latency_ms"`
	CleanupLatency         LatencySummary `json:"sandbox_cleanup_latency_ms"`

	Errors               ErrorBreakdown     `json:"errors"`
	RouterDelta          RouterMetricsDelta `json:"router_metrics_delta"`
	PreStageCluster      *ClusterSnapshot   `json:"pre_stage_cluster,omitempty"`
	PostStageCluster     *ClusterSnapshot   `json:"post_stage_cluster,omitempty"`
	RemainingTestClaims  []string           `json:"remaining_test_claims"`
	CleanupVerifiedClean bool               `json:"cleanup_verified_clean"`

	StageHealthy       bool     `json:"stage_healthy"`
	StopEscalation     bool     `json:"stop_escalation"`
	StopReasons        []string `json:"stop_reasons,omitempty"`
	UnavailableMetrics []string `json:"unavailable_metrics,omitempty"`

	Tasks []TaskResult `json:"tasks"`
}

// SuiteReport aggregates one or more sequential load-test stage reports.
type SuiteReport struct {
	GeneratedAt        time.Time     `json:"generated_at"`
	ProjectID          string        `json:"project_id"`
	Location           string        `json:"location"`
	GeminiModel        string        `json:"gemini_model"`
	ClusterContext     string        `json:"cluster_context"`
	Namespace          string        `json:"namespace"`
	WarmPoolName       string        `json:"warm_pool_name"`
	ExecutionTimeout   string        `json:"policy_execution_timeout"`
	MaxExecTimeout     string        `json:"policy_max_execution_timeout"`
	SandboxReadyTime   string        `json:"sandbox_ready_timeout"`
	CleanupTimeout     string        `json:"cleanup_timeout"`
	Stages             []StageReport `json:"stages"`
	StoppedEarly       bool          `json:"stopped_early"`
	StoppedEarlyReason string        `json:"stopped_early_reason,omitempty"`
}
