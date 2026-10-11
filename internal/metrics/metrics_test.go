package metrics_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
)

func TestRecorderExposesPrometheusMetrics(t *testing.T) {
	rec := metrics.NewRecorder(nil)
	rec.IncActive()
	rec.ObserveClaimDuration(150 * time.Millisecond)
	rec.RecordCleanup(nil)
	rec.RecordCleanup(errors.New("cleanup failed"))
	rec.RecordTruncation()
	rec.RecordExecution("success", "", 0, 250*time.Millisecond)
	rec.RecordExecution("error", "timeout", 124, 5*time.Second)
	rec.DecActive()

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	rec.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}

	body := w.Body.String()
	expected := []string{
		`adk_sandbox_execution_requests_total{category="none",status="success"} 1`,
		`adk_sandbox_execution_requests_total{category="timeout",status="error"} 1`,
		`adk_sandbox_cleanup_total{result="success"} 1`,
		`adk_sandbox_cleanup_total{result="error"} 1`,
		`adk_sandbox_output_truncations_total 1`,
		`adk_sandbox_active_executions 0`,
		`adk_sandbox_claim_provisioning_duration_seconds_count 1`,
	}

	for _, exp := range expected {
		if !strings.Contains(body, exp) {
			t.Errorf("metrics output missing %q; got:\n%s", exp, body)
		}
	}
}
