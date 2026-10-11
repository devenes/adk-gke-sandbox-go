package loadtest

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
)

// SummarizeLatencies computes min, avg, p50, p95, p99, and max in milliseconds from a slice of samples.
func SummarizeLatencies(samples []float64) LatencySummary {
	if len(samples) == 0 {
		return LatencySummary{Available: false, Count: 0}
	}
	sorted := make([]float64, len(samples))
	copy(sorted, samples)
	slices.Sort(sorted)

	var sum float64
	for _, v := range sorted {
		sum += v
	}

	note := ""
	if len(sorted) < 10 {
		note = fmt.Sprintf("small sample (n=%d < 10); p95/p99 reflect sample maximum", len(sorted))
	}

	return LatencySummary{
		Available:      true,
		Count:          len(sorted),
		MinMs:          roundMs(sorted[0]),
		AvgMs:          roundMs(sum / float64(len(sorted))),
		P50Ms:          roundMs(percentileSorted(sorted, 0.50)),
		P95Ms:          roundMs(percentileSorted(sorted, 0.95)),
		P99Ms:          roundMs(percentileSorted(sorted, 0.99)),
		MaxMs:          roundMs(sorted[len(sorted)-1]),
		SampleSizeNote: note,
	}
}

func percentileSorted(sorted []float64, p float64) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	if n == 1 || p <= 0 {
		return sorted[0]
	}
	if p >= 1 {
		return sorted[n-1]
	}
	// Nearest-rank percentile index (ceil(p * N) - 1).
	rank := int(math.Ceil(p*float64(n))) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= n {
		rank = n - 1
	}
	return sorted[rank]
}

func roundMs(v float64) float64 {
	return math.Round(v*100) / 100
}

func durationMsPtr(d time.Duration) *float64 {
	v := roundMs(float64(d.Nanoseconds()) / 1e6)
	return &v
}

// IsRateLimitError reports whether an error string indicates an HTTP 429 or quota/rate-limit condition.
func IsRateLimitError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "429") ||
		strings.Contains(lower, "resource_exhausted") ||
		strings.Contains(lower, "resource exhausted") ||
		strings.Contains(lower, "rate limit") ||
		strings.Contains(lower, "ratelimit") ||
		strings.Contains(lower, "quota exceeded") ||
		strings.Contains(lower, "too many requests")
}

// IsAuthError reports whether an error string indicates an authentication or authorization failure.
func IsAuthError(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "401") ||
		strings.Contains(lower, "403") ||
		strings.Contains(lower, "unauthorized") ||
		strings.Contains(lower, "unauthenticated") ||
		strings.Contains(lower, "forbidden") ||
		strings.Contains(lower, "permission_denied") ||
		strings.Contains(lower, "tokenreview") ||
		strings.Contains(lower, "bearer token")
}

// IsTimeoutMessage reports whether an error string indicates a deadline or timeout failure.
func IsTimeoutMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "deadline exceeded") ||
		strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "timeout") ||
		strings.Contains(lower, "exit=124")
}

// IsCanceledMessage reports whether an error string indicates context cancellation.
func IsCanceledMessage(msg string) bool {
	lower := strings.ToLower(msg)
	return strings.Contains(lower, "context canceled") ||
		strings.Contains(lower, "request cancelled")
}

// AggregateStage computes latency percentiles, error breakdowns, router deltas, and stage health gates.
func AggregateStage(
	cfg StageConfig,
	startedAt, completedAt time.Time,
	maxInFlight, maxModelInFlight, maxSandboxInFlight int,
	tasks []TaskResult,
	preCluster, postCluster *ClusterSnapshot,
	remainingClaims []string,
) StageReport {
	var (
		allE2E     []float64
		successE2E []float64
		queueMs    []float64
		modelMs    []float64
		provMs     []float64
		warmProvMs []float64
		coldProvMs []float64
		execMs     []float64
		cleanupMs  []float64

		succeeded        int
		failed           int
		canceled         int
		warmTasks        int
		coldTasks        int
		originalAttempts int
		retryAttempts    int
		errBreakdown     ErrorBreakdown
	)

	for _, t := range tasks {
		allE2E = append(allE2E, t.EndToEndDurationMs)
		originalAttempts += t.OriginalAttempts
		retryAttempts += t.RetryAttempts

		if t.QueueWaitDurationMs != nil {
			queueMs = append(queueMs, *t.QueueWaitDurationMs)
		}
		if t.ModelDurationMs != nil {
			modelMs = append(modelMs, *t.ModelDurationMs)
		}
		if t.ProvisioningDurationMs != nil {
			provMs = append(provMs, *t.ProvisioningDurationMs)
			switch t.LaunchType {
			case "warm":
				warmProvMs = append(warmProvMs, *t.ProvisioningDurationMs)
			case "cold":
				coldProvMs = append(coldProvMs, *t.ProvisioningDurationMs)
			}
		}
		switch t.LaunchType {
		case "warm":
			warmTasks++
		case "cold":
			coldTasks++
		}
		if t.CodeExecutionDurationMs != nil {
			execMs = append(execMs, *t.CodeExecutionDurationMs)
		}
		if t.CleanupDurationMs != nil {
			cleanupMs = append(cleanupMs, *t.CleanupDurationMs)
		}

		if t.IsCleanupFailure {
			errBreakdown.CleanupFailures++
		}

		if t.Success {
			succeeded++
			successE2E = append(successE2E, t.EndToEndDurationMs)
			continue
		}

		failed++
		if t.IsTimeout {
			errBreakdown.TimeoutErrors++
		}
		if t.IsCanceled {
			canceled++
			errBreakdown.CancellationErrors++
		}
		if t.IsAuthError {
			errBreakdown.AuthenticationErrors++
		}
		if t.IsRateLimit {
			errBreakdown.RateLimitErrors++
		}
		if t.IsModelError && !t.IsRateLimit && !t.IsAuthError && !t.IsTimeout && !t.IsCanceled {
			errBreakdown.ModelAPIErrors++
		}
		if t.IsSandboxError {
			switch execution.ErrorCategory(t.ErrorCategory) {
			case execution.CategoryProvisioning:
				errBreakdown.SandboxProvisionErrors++
			case execution.CategoryRouter:
				errBreakdown.SandboxRouterErrors++
			case execution.CategoryTimeout:
				if !t.IsTimeout {
					errBreakdown.TimeoutErrors++
				}
			default:
				errBreakdown.SandboxExecutionErrors++
			}
		}
		if t.IsExitCodeError {
			errBreakdown.ExitCodeFailures++
		}
		if t.IsUnexpectedOut {
			errBreakdown.UnexpectedStdoutErrors++
		}
	}

	var successRate float64
	if len(tasks) > 0 {
		successRate = float64(succeeded) / float64(len(tasks))
	}

	var routerDelta RouterMetricsDelta
	if preCluster != nil && postCluster != nil && preCluster.RouterMetrics.Available && postCluster.RouterMetrics.Available {
		routerDelta = RouterMetricsDelta{
			Available:            true,
			RequestsDelta:        postCluster.RouterMetrics.RequestsTotal - preCluster.RouterMetrics.RequestsTotal,
			UpstreamErrorsDelta:  postCluster.RouterMetrics.UpstreamErrorsTotal - preCluster.RouterMetrics.UpstreamErrorsTotal,
			UpstreamRetriesDelta: postCluster.RouterMetrics.UpstreamRetriesTotal - preCluster.RouterMetrics.UpstreamRetriesTotal,
			AuthzAllowDelta:      postCluster.RouterMetrics.AuthzAllowTotal - preCluster.RouterMetrics.AuthzAllowTotal,
			AuthzDenyDelta:       postCluster.RouterMetrics.AuthzDenyTotal - preCluster.RouterMetrics.AuthzDenyTotal,
		}
	}

	var unavailable []string
	if cfg.Mode == ModeSandboxOnly {
		unavailable = append(unavailable, "model_latency_ms (not applicable in sandbox-only mode)")
	}
	if !routerDelta.Available {
		unavailable = append(unavailable, "router_metrics_delta (sandbox-router metrics endpoint not scraped)")
	}

	if remainingClaims == nil {
		remainingClaims = []string{}
	}
	cleanupVerifiedClean := len(remainingClaims) == 0 && errBreakdown.CleanupFailures == 0

	strategy := cfg.Strategy
	if strategy == "" {
		strategy = StrategyWarmPool
	}
	wpTarget := 0
	if preCluster != nil {
		wpTarget = preCluster.WarmPoolDesired
	}

	rep := StageReport{
		RunID:                   cfg.RunID,
		StageNumber:             cfg.StageNumber,
		Mode:                    cfg.Mode,
		Strategy:                strategy,
		Concurrency:             cfg.Concurrency,
		Requested:               cfg.TaskCount,
		WarmPoolTarget:          wpTarget,
		TaskTimeout:             cfg.TaskTimeout.String(),
		Stagger:                 cfg.Stagger.String(),
		StartedAt:               startedAt,
		CompletedAt:             completedAt,
		WallClockMs:             roundMs(float64(completedAt.Sub(startedAt).Nanoseconds()) / 1e6),
		MaxInFlight:             maxInFlight,
		MaxModelInFlight:        maxModelInFlight,
		MaxSandboxInFlight:      maxSandboxInFlight,
		SuccessfulTasks:         succeeded,
		FailedTasks:             failed,
		CanceledTasks:           canceled,
		WarmTasks:               warmTasks,
		ColdTasks:               coldTasks,
		SuccessRate:             math.Round(successRate*10000) / 10000,
		SuccessRatePct:          math.Round(successRate*10000) / 100,
		OriginalAttemptsTotal:   originalAttempts,
		RetryAttemptsTotal:      retryAttempts,
		EndToEndLatencyAll:      SummarizeLatencies(allE2E),
		EndToEndLatencySuccess:  SummarizeLatencies(successE2E),
		QueueWaitLatency:        SummarizeLatencies(queueMs),
		ModelLatency:            SummarizeLatencies(modelMs),
		ProvisioningLatency:     SummarizeLatencies(provMs),
		WarmProvisioningLatency: SummarizeLatencies(warmProvMs),
		ColdProvisioningLatency: SummarizeLatencies(coldProvMs),
		CodeExecutionLatency:    SummarizeLatencies(execMs),
		CleanupLatency:          SummarizeLatencies(cleanupMs),
		Errors:                  errBreakdown,
		RouterDelta:             routerDelta,
		PreStageCluster:         preCluster,
		PostStageCluster:        postCluster,
		RemainingTestClaims:     remainingClaims,
		CleanupVerifiedClean:    cleanupVerifiedClean,
		UnavailableMetrics:      unavailable,
		Tasks:                   tasks,
	}

	rep.StageHealthy, rep.StopEscalation, rep.StopReasons = EvaluateStageGate(rep)
	return rep
}

// EvaluateStageGate determines whether a stage is healthy enough to escalate to the next stage.
// It stops escalation on substantial failures (< 80% success rate), authentication errors,
// orphaned SandboxClaim resources, cleanup failures, or unhealthy cluster deployments.
func EvaluateStageGate(rep StageReport) (healthy bool, stopEscalation bool, reasons []string) {
	if rep.Errors.AuthenticationErrors > 0 {
		reasons = append(reasons, fmt.Sprintf("observed %d authentication error(s)", rep.Errors.AuthenticationErrors))
	}
	if rep.Errors.CleanupFailures > 0 {
		reasons = append(reasons, fmt.Sprintf("observed %d sandbox claim cleanup failure(s)", rep.Errors.CleanupFailures))
	}
	if len(rep.RemainingTestClaims) > 0 {
		reasons = append(reasons, fmt.Sprintf("%d orphaned SandboxClaim resource(s) remained after cleanup: %v", len(rep.RemainingTestClaims), rep.RemainingTestClaims))
	}
	if rep.Requested > 0 && rep.SuccessRate < 0.80 {
		reasons = append(reasons, fmt.Sprintf("substantial failure rate: %d/%d tasks failed (success rate %.1f%% < 80.0%% threshold)", rep.FailedTasks, rep.Requested, rep.SuccessRatePct))
	}
	if rep.PostStageCluster != nil {
		if !rep.PostStageCluster.AgentDeployment.Healthy {
			reasons = append(reasons, "adk-agent deployment is not healthy after stage")
		}
		if !rep.PostStageCluster.RouterDeployment.Healthy {
			reasons = append(reasons, "sandbox-router deployment is not healthy after stage")
		}
		if rep.PreStageCluster != nil {
			agentRestarts := rep.PostStageCluster.AgentDeployment.RestartCount - rep.PreStageCluster.AgentDeployment.RestartCount
			routerRestarts := rep.PostStageCluster.RouterDeployment.RestartCount - rep.PreStageCluster.RouterDeployment.RestartCount
			if agentRestarts > 0 || routerRestarts > 0 {
				reasons = append(reasons, fmt.Sprintf("unexpected container restarts during stage (adk-agent=%d, sandbox-router=%d)", agentRestarts, routerRestarts))
			}
		}
	}

	if len(reasons) > 0 {
		return false, true, reasons
	}
	return rep.FailedTasks == 0, false, nil
}
