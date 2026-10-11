package observatory

import (
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/loadtest"
)

// SandboxLifecycleSummary provides non-overlapping lifecycle state counts for all sandboxes in the namespace.
type SandboxLifecycleSummary struct {
	TotalSandboxes   int `json:"total_sandboxes"`
	ReadySandboxes   int `json:"ready_sandboxes"`
	UnreadySandboxes int `json:"unready_sandboxes"`
	WarmIdle         int `json:"warm_idle"`
	Replenishing     int `json:"replenishing"`
	ClaimedWarm      int `json:"claimed_warm"`
	ClaimedCold      int `json:"claimed_cold"`
	ProvisioningCold int `json:"provisioning_cold"`
	Terminating      int `json:"terminating"`
	ActiveClaims     int `json:"active_claims"`
	TotalPods        int `json:"total_pods"`
	RunningPods      int `json:"running_pods"`
	PendingPods      int `json:"pending_pods"`
	GvisorNodes      int `json:"gvisor_nodes"`
	TotalNodes       int `json:"total_nodes"`
}

// WarmPoolInfo represents a SandboxWarmPool custom resource in the cluster.
type WarmPoolInfo struct {
	Name         string            `json:"name"`
	Namespace    string            `json:"namespace"`
	TemplateName string            `json:"template_name"`
	Desired      int               `json:"desired"`
	Ready        int               `json:"ready"`
	Available    int               `json:"available"`
	Replenishing int               `json:"replenishing"`
	PoolRole     string            `json:"pool_role"` // "warm-pool" or "cold-pool"
	Labels       map[string]string `json:"labels,omitempty"`
	CreatedAt    time.Time         `json:"created_at"`
}

// TemplateInfo represents a SandboxTemplate custom resource in the cluster.
type TemplateInfo struct {
	Name               string            `json:"name"`
	Namespace          string            `json:"namespace"`
	RuntimeClassName   string            `json:"runtime_class_name"`
	Image              string            `json:"image"`
	CPURequest         string            `json:"cpu_request"`
	CPULimit           string            `json:"cpu_limit"`
	MemoryRequest      string            `json:"memory_request"`
	MemoryLimit        string            `json:"memory_limit"`
	NetworkPolicyMode  string            `json:"network_policy_mode"`
	EnvInjectionPolicy string            `json:"env_injection_policy"`
	AutomountToken     bool              `json:"automount_token"`
	Labels             map[string]string `json:"labels,omitempty"`
	CreatedAt          time.Time         `json:"created_at"`
}

// ConditionItem represents a Kubernetes status condition on a Sandbox, SandboxClaim, or Pod.
type ConditionItem struct {
	Type               string    `json:"type"`
	Status             string    `json:"status"`
	Reason             string    `json:"reason,omitempty"`
	Message            string    `json:"message,omitempty"`
	LastTransitionTime time.Time `json:"last_transition_time,omitempty"`
}

// SandboxResourceItem represents a live Sandbox CR and its correlated backing Pod and Owner (WarmPool or Claim).
type SandboxResourceItem struct {
	Name             string            `json:"name"`
	Namespace        string            `json:"namespace"`
	UID              string            `json:"uid"`
	CreatedAt        time.Time         `json:"created_at"`
	AgeSec           float64           `json:"age_sec"`
	Ready            bool              `json:"ready"`
	LifecycleState   string            `json:"lifecycle_state"` // "warm-idle", "claimed-warm", "claimed-cold", "replenishing", "provisioning-cold", "terminating"
	StatusLabel      string            `json:"status_label"`
	LaunchType       string            `json:"launch_type"` // "warm", "cold", "pool"
	OwnerKind        string            `json:"owner_kind"`  // "SandboxWarmPool" or "SandboxClaim"
	OwnerName        string            `json:"owner_name"`
	ClaimName        string            `json:"claim_name,omitempty"`
	WarmPoolName     string            `json:"warm_pool_name,omitempty"`
	TemplateName     string            `json:"template_name,omitempty"`
	PodName          string            `json:"pod_name,omitempty"`
	PodPhase         string            `json:"pod_phase,omitempty"`
	PodIP            string            `json:"pod_ip,omitempty"`
	NodeName         string            `json:"node_name,omitempty"`
	RuntimeClassName string            `json:"runtime_class_name,omitempty"`
	ServiceFQDN      string            `json:"service_fqdn,omitempty"`
	RunID            string            `json:"run_id,omitempty"`
	TaskID           string            `json:"task_id,omitempty"`
	PodScheduledAt   *time.Time        `json:"pod_scheduled_at,omitempty"`
	ContainerReadyAt *time.Time        `json:"container_ready_at,omitempty"`
	SandboxReadyAt   *time.Time        `json:"sandbox_ready_at,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	Annotations      map[string]string `json:"annotations,omitempty"`
	Conditions       []ConditionItem   `json:"conditions,omitempty"`
}

// ClaimResourceItem represents a live SandboxClaim CR in the namespace.
type ClaimResourceItem struct {
	Name         string            `json:"name"`
	Namespace    string            `json:"namespace"`
	UID          string            `json:"uid"`
	CreatedAt    time.Time         `json:"created_at"`
	AgeSec       float64           `json:"age_sec"`
	WarmPoolName string            `json:"warm_pool_name"`
	SandboxName  string            `json:"sandbox_name,omitempty"`
	LaunchType   string            `json:"launch_type,omitempty"`
	Ready        bool              `json:"ready"`
	StatusReason string            `json:"status_reason,omitempty"`
	RunID        string            `json:"run_id,omitempty"`
	TaskID       string            `json:"task_id,omitempty"`
	Strategy     string            `json:"strategy,omitempty"`
	Labels       map[string]string `json:"labels,omitempty"`
	Conditions   []ConditionItem   `json:"conditions,omitempty"`
}

// PodResourceItem represents a Pod in the agent-sandbox namespace.
type PodResourceItem struct {
	Name             string            `json:"name"`
	Namespace        string            `json:"namespace"`
	Phase            string            `json:"phase"`
	Ready            bool              `json:"ready"`
	PodIP            string            `json:"pod_ip,omitempty"`
	NodeName         string            `json:"node_name,omitempty"`
	RuntimeClassName string            `json:"runtime_class_name,omitempty"`
	Component        string            `json:"component,omitempty"`
	OwnerKind        string            `json:"owner_kind,omitempty"`
	OwnerName        string            `json:"owner_name,omitempty"`
	Restarts         int               `json:"restarts"`
	CreatedAt        time.Time         `json:"created_at"`
	PodScheduledAt   *time.Time        `json:"pod_scheduled_at,omitempty"`
	ContainerReadyAt *time.Time        `json:"container_ready_at,omitempty"`
	Labels           map[string]string `json:"labels,omitempty"`
	Conditions       []ConditionItem   `json:"conditions,omitempty"`
}

// KubeEventItem represents a Kubernetes Event in the agent-sandbox namespace.
type KubeEventItem struct {
	Timestamp  time.Time `json:"timestamp"`
	Type       string    `json:"type"` // "Normal" or "Warning"
	Reason     string    `json:"reason"`
	ObjectKind string    `json:"object_kind"`
	ObjectName string    `json:"object_name"`
	Message    string    `json:"message"`
	Count      int32     `json:"count"`
}

// ClusterOverview is the complete real-time GKE cluster & Agent Sandbox inventory snapshot.
type ClusterOverview struct {
	Connected        bool                           `json:"connected"`
	Mode             string                         `json:"mode"` // "live-gke", "local-runtime", "disconnected"
	StatusMessage    string                         `json:"status_message,omitempty"`
	ProjectID        string                         `json:"project_id"`
	Location         string                         `json:"location"`
	ClusterName      string                         `json:"cluster_name"`
	Context          string                         `json:"context"`
	Namespace        string                         `json:"namespace"`
	GeminiModel      string                         `json:"gemini_model"`
	CapturedAt       time.Time                      `json:"captured_at"`
	AgentDeployment  loadtest.WorkloadStatus        `json:"agent_deployment"`
	RouterDeployment loadtest.WorkloadStatus        `json:"router_deployment"`
	RouterMetrics    loadtest.RouterMetricsSnapshot `json:"router_metrics"`
	WarmPools        []WarmPoolInfo                 `json:"warm_pools"`
	Templates        []TemplateInfo                 `json:"templates"`
	SandboxSummary   SandboxLifecycleSummary        `json:"sandbox_summary"`
	Sandboxes        []SandboxResourceItem          `json:"sandboxes"`
	Claims           []ClaimResourceItem            `json:"claims"`
	Pods             []PodResourceItem              `json:"pods"`
	RecentEvents     []KubeEventItem                `json:"recent_events"`
	ActiveRunID      string                         `json:"active_run_id,omitempty"`
}

// SandboxDetailResponse returns deep inspection details for a specific Sandbox, SandboxClaim, or Pod.
type SandboxDetailResponse struct {
	Found           bool                 `json:"found"`
	ResourceKind    string               `json:"resource_kind"`
	Name            string               `json:"name"`
	Namespace       string               `json:"namespace"`
	Sandbox         *SandboxResourceItem `json:"sandbox,omitempty"`
	Claim           *ClaimResourceItem   `json:"claim,omitempty"`
	Pod             *PodResourceItem     `json:"pod,omitempty"`
	Events          []KubeEventItem      `json:"events"`
	AssociatedTask  *loadtest.TaskResult `json:"associated_task,omitempty"`
	KubectlCommands []string             `json:"kubectl_commands"`
}

// LiveCounters tracks real-time agent task and sandbox counts during a benchmark run.
type LiveCounters struct {
	Requested    int `json:"requested"`
	Queued       int `json:"queued"`
	Started      int `json:"started"`
	Provisioning int `json:"provisioning"`
	Executing    int `json:"executing"`
	Running      int `json:"running"`
	Completed    int `json:"completed"`
	Succeeded    int `json:"succeeded"`
	Failed       int `json:"failed"`
	Canceled     int `json:"canceled"`
	WarmClaimed  int `json:"warm_claimed"`
	ColdClaimed  int `json:"cold_claimed"`
}

// TimelineSample captures a 1-second point-in-time snapshot of task progress and cluster sandbox capacity.
type TimelineSample struct {
	Timestamp    time.Time `json:"timestamp"`
	ElapsedSec   float64   `json:"elapsed_sec"`
	Queued       int       `json:"queued"`
	Provisioning int       `json:"provisioning"`
	Executing    int       `json:"executing"`
	Completed    int       `json:"completed"`
	Failed       int       `json:"failed"`
	WarmIdle     int       `json:"warm_idle"`
	ClaimedWarm  int       `json:"claimed_warm"`
	ClaimedCold  int       `json:"claimed_cold"`
	Replenishing int       `json:"replenishing"`
}

// BenchmarkEvent records a timestamped lifecycle milestone during a benchmark run.
type BenchmarkEvent struct {
	Timestamp  time.Time `json:"timestamp"`
	RunID      string    `json:"run_id"`
	TaskID     string    `json:"task_id,omitempty"`
	Level      string    `json:"level"` // "info", "success", "warn", "error"
	Phase      string    `json:"phase"` // "run", "queue", "provision", "execute", "cleanup", "scale"
	LaunchType string    `json:"launch_type,omitempty"`
	Sandbox    string    `json:"sandbox,omitempty"`
	Claim      string    `json:"claim,omitempty"`
	DurationMs float64   `json:"duration_ms,omitempty"`
	Message    string    `json:"message"`
}

// BenchmarkRequest defines the user-configurable parameters for starting a benchmark run.
type BenchmarkRequest struct {
	Title           string            `json:"title,omitempty"`
	RequestedAgents int               `json:"requested_agents"`
	Concurrency     int               `json:"concurrency"`
	Strategy        loadtest.Strategy `json:"strategy"`
	Mode            loadtest.Mode     `json:"mode"`
	WarmPoolTarget  *int              `json:"warm_pool_target,omitempty"`
	ReadyTimeoutSec int               `json:"ready_timeout_sec,omitempty"`
	ExecTimeoutSec  int               `json:"exec_timeout_sec,omitempty"`
	StaggerMs       int               `json:"stagger_ms,omitempty"`
}

// BenchmarkRun represents an active or completed benchmark run with full lifecycle telemetry.
type BenchmarkRun struct {
	ID                    string                `json:"id"`
	Title                 string                `json:"title"`
	Notes                 string                `json:"notes,omitempty"`
	Source                string                `json:"source"` // "observatory-ui", "cli", "baseline-history"
	Status                string                `json:"status"` // "running", "completed", "failed", "canceled"
	Strategy              loadtest.Strategy     `json:"strategy"`
	Mode                  loadtest.Mode         `json:"mode"`
	RequestedAgents       int                   `json:"requested_agents"`
	Concurrency           int                   `json:"concurrency"`
	WarmPoolTarget        int                   `json:"warm_pool_target"`
	ReadyTimeoutSec       int                   `json:"ready_timeout_sec"`
	ExecTimeoutSec        int                   `json:"exec_timeout_sec"`
	StaggerMs             int                   `json:"stagger_ms"`
	AcceptedAt            time.Time             `json:"accepted_at"`
	StartedAt             time.Time             `json:"started_at"`
	CompletedAt           *time.Time            `json:"completed_at,omitempty"`
	ElapsedMs             float64               `json:"elapsed_ms"`
	ThroughputTasksPerSec float64               `json:"throughput_tasks_per_sec"`
	Counters              LiveCounters          `json:"counters"`
	Report                *loadtest.StageReport `json:"report,omitempty"`
	Tasks                 []loadtest.TaskResult `json:"tasks"`
	Timeline              []TimelineSample      `json:"timeline,omitempty"`
	Events                []BenchmarkEvent      `json:"events,omitempty"`
}

// StreamEnvelope is the Server-Sent Events (SSE) payload pushed to connected UI clients every ~1s and on task transitions.
type StreamEnvelope struct {
	Type      string           `json:"type"` // "snapshot", "run_update", "event"
	Timestamp time.Time        `json:"timestamp"`
	Cluster   *ClusterOverview `json:"cluster,omitempty"`
	ActiveRun *BenchmarkRun    `json:"active_run,omitempty"`
	Event     *BenchmarkEvent  `json:"event,omitempty"`
}
