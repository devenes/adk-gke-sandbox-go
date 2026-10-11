package metrics

import (
	"net/http"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Recorder registers and records Prometheus metrics for the ADK Go Sandbox Executor.
type Recorder struct {
	registry          *prometheus.Registry
	requestsTotal     *prometheus.CounterVec
	executionDuration *prometheus.HistogramVec
	claimDuration     prometheus.Histogram
	cleanupTotal      *prometheus.CounterVec
	outputTruncations prometheus.Counter
	activeExecutions  prometheus.Gauge
}

// NewRecorder creates a new isolated Prometheus Recorder and registers all application metrics.
func NewRecorder(reg *prometheus.Registry) *Recorder {
	if reg == nil {
		reg = prometheus.NewRegistry()
	}

	r := &Recorder{
		registry: reg,
		requestsTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "adk_sandbox",
				Name:      "execution_requests_total",
				Help:      "Total number of Go sandbox execution requests by status and error category.",
			},
			[]string{"status", "category"},
		),
		executionDuration: prometheus.NewHistogramVec(
			prometheus.HistogramOpts{
				Namespace: "adk_sandbox",
				Name:      "execution_duration_seconds",
				Help:      "End-to-end duration of Go sandbox code executions in seconds.",
				Buckets:   []float64{0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 15, 30, 60},
			},
			[]string{"status", "exit_code"},
		),
		claimDuration: prometheus.NewHistogram(
			prometheus.HistogramOpts{
				Namespace: "adk_sandbox",
				Name:      "claim_provisioning_duration_seconds",
				Help:      "Duration spent claiming and waiting for a ready sandbox from the warm pool.",
				Buckets:   []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30},
			},
		),
		cleanupTotal: prometheus.NewCounterVec(
			prometheus.CounterOpts{
				Namespace: "adk_sandbox",
				Name:      "cleanup_total",
				Help:      "Total number of sandbox claim cleanup operations by outcome.",
			},
			[]string{"result"},
		),
		outputTruncations: prometheus.NewCounter(
			prometheus.CounterOpts{
				Namespace: "adk_sandbox",
				Name:      "output_truncations_total",
				Help:      "Total number of sandbox executions whose stdout or stderr was truncated due to size limits.",
			},
		),
		activeExecutions: prometheus.NewGauge(
			prometheus.GaugeOpts{
				Namespace: "adk_sandbox",
				Name:      "active_executions",
				Help:      "Number of currently active sandbox code executions.",
			},
		),
	}

	reg.MustRegister(
		r.requestsTotal,
		r.executionDuration,
		r.claimDuration,
		r.cleanupTotal,
		r.outputTruncations,
		r.activeExecutions,
	)

	// Pre-initialize common vector label sets so all metric families are immediately
	// exposed for scraping even before the first execution completes.
	for _, pair := range [][2]string{
		{"success", "none"},
		{"nonzero_exit", "compilation"},
		{"nonzero_exit", "execution"},
		{"error", "validation"},
		{"error", "provisioning"},
		{"error", "timeout"},
		{"error", "router"},
		{"error", "cleanup"},
	} {
		r.requestsTotal.WithLabelValues(pair[0], pair[1])
	}
	r.executionDuration.WithLabelValues("success", "0")
	r.cleanupTotal.WithLabelValues("success")
	r.cleanupTotal.WithLabelValues("error")

	return r
}

// Registry returns the underlying Prometheus registry.
func (r *Recorder) Registry() *prometheus.Registry {
	return r.registry
}

// Handler returns an HTTP handler that exposes registered Prometheus metrics.
func (r *Recorder) Handler() http.Handler {
	return promhttp.HandlerFor(r.registry, promhttp.HandlerOpts{})
}

// IncActive increments the active execution gauge.
func (r *Recorder) IncActive() {
	r.activeExecutions.Inc()
}

// DecActive decrements the active execution gauge.
func (r *Recorder) DecActive() {
	r.activeExecutions.Dec()
}

// ObserveClaimDuration records the time spent acquiring a ready sandbox claim.
func (r *Recorder) ObserveClaimDuration(d time.Duration) {
	r.claimDuration.Observe(d.Seconds())
}

// RecordCleanup records whether a sandbox claim cleanup succeeded or failed.
func (r *Recorder) RecordCleanup(err error) {
	if err != nil {
		r.cleanupTotal.WithLabelValues("error").Inc()
		return
	}
	r.cleanupTotal.WithLabelValues("success").Inc()
}

// RecordTruncation increments the output truncation counter.
func (r *Recorder) RecordTruncation() {
	r.outputTruncations.Inc()
}

// RecordExecution records the outcome, category, exit code, and duration of an execution.
func (r *Recorder) RecordExecution(status, category string, exitCode int, duration time.Duration) {
	if category == "" {
		category = "none"
	}
	r.requestsTotal.WithLabelValues(status, category).Inc()
	r.executionDuration.WithLabelValues(status, strconv.Itoa(exitCode)).Observe(duration.Seconds())
}
