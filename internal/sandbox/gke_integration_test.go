//go:build gkeintegration

package sandbox_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
)

func TestLiveGKESandboxExecution(t *testing.T) {
	if os.Getenv("RUN_GKE_SANDBOX_INTEGRATION_TESTS") != "true" {
		t.Skip("skipping live GKE Agent Sandbox integration test; set RUN_GKE_SANDBOX_INTEGRATION_TESTS=true to run")
	}

	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	recorder := metrics.NewRecorder(nil)
	factory, err := sandbox.NewSDKClaimFactory(ctx, cfg)
	if err != nil {
		t.Fatalf("NewSDKClaimFactory: %v", err)
	}

	adapter, err := sandbox.NewAdapter(factory, cfg.CleanupTimeout, recorder, nil)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	execSvc, err := execution.NewService(adapter, execution.DefaultPolicy(), recorder, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	assertClaimDeleted := func(t *testing.T, namespace, claimName string) {
		t.Helper()
		if claimName == "" {
			t.Fatalf("expected non-empty ClaimName")
		}
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			cmd := exec.CommandContext(ctx, "kubectl", "-n", namespace, "get", "sandboxclaim", claimName, "--ignore-not-found", "-o", "name")
			out, cmdErr := cmd.CombinedOutput()
			if cmdErr == nil && strings.TrimSpace(string(out)) == "" {
				t.Logf("verified SandboxClaim %s/%s deleted after execution", namespace, claimName)
				return
			}
			time.Sleep(500 * time.Millisecond)
		}
		t.Fatalf("SandboxClaim %s/%s still exists after cleanup deadline", namespace, claimName)
	}

	t.Run("SuccessAndClaimCleanup", func(t *testing.T) {
		res, execErr := execSvc.Execute(ctx, execution.Request{
			Source: `package main
import (
	"fmt"
	"os"
	"runtime"
)
func main() {
	fmt.Printf("gke-sandbox-ok go=%s arch=%s/%s args=%v\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, os.Args[1:])
}
`,
			Args:    []string{"alpha", "42"},
			Timeout: 25 * time.Second,
		})
		if execErr != nil {
			t.Fatalf("live GKE Execute failed: %v (stderr=%s)", execErr, res.Stderr)
		}
		if res.ExitCode != 0 {
			t.Fatalf("live GKE ExitCode = %d, stderr = %s", res.ExitCode, res.Stderr)
		}
		if !strings.Contains(res.Stdout, "gke-sandbox-ok") || !strings.Contains(res.Stdout, "[alpha 42]") {
			t.Fatalf("unexpected Stdout: %q", res.Stdout)
		}
		t.Logf("SuccessAndClaimCleanup: claim=%s sandbox=%s duration=%s stdout=%q", res.ClaimName, res.SandboxName, res.Duration, strings.TrimSpace(res.Stdout))
		assertClaimDeleted(t, cfg.SandboxNamespace, res.ClaimName)
	})

	t.Run("CompileErrorAndClaimCleanup", func(t *testing.T) {
		res, execErr := execSvc.Execute(ctx, execution.Request{
			Source: `package main
func main() {
	undefinedGkeSymbol()
}
`,
			Timeout: 25 * time.Second,
		})
		if execErr != nil {
			t.Fatalf("expected structured compilation result without transport error, got: %v", execErr)
		}
		if res.ExitCode == 0 {
			t.Fatalf("expected non-zero exit code for compile error, got 0")
		}
		if res.Stage != execution.StageCompilation {
			t.Fatalf("expected stage=%q, got %q (stderr=%q)", execution.StageCompilation, res.Stage, res.Stderr)
		}
		if !strings.Contains(res.Stderr, "undefined: undefinedGkeSymbol") {
			t.Fatalf("expected compiler error in Stderr, got %q", res.Stderr)
		}
		t.Logf("CompileErrorAndClaimCleanup: claim=%s sandbox=%s stage=%s exit=%d duration=%s", res.ClaimName, res.SandboxName, res.Stage, res.ExitCode, res.Duration)
		assertClaimDeleted(t, cfg.SandboxNamespace, res.ClaimName)
	})

	t.Run("NonZeroExitAndClaimCleanup", func(t *testing.T) {
		res, execErr := execSvc.Execute(ctx, execution.Request{
			Source: `package main
import (
	"fmt"
	"os"
)
func main() {
	fmt.Fprintln(os.Stderr, "expected-nonzero-stderr-7")
	os.Exit(7)
}
`,
			Timeout: 25 * time.Second,
		})
		if execErr != nil {
			t.Fatalf("expected structured non-zero exit result without transport error, got: %v", execErr)
		}
		if res.ExitCode != 7 {
			t.Fatalf("expected ExitCode=7, got %d (stderr=%q)", res.ExitCode, res.Stderr)
		}
		if res.Stage != execution.StageRun {
			t.Fatalf("expected stage=%q, got %q", execution.StageRun, res.Stage)
		}
		if !strings.Contains(res.Stderr, "expected-nonzero-stderr-7") {
			t.Fatalf("expected stderr message, got %q", res.Stderr)
		}
		t.Logf("NonZeroExitAndClaimCleanup: claim=%s sandbox=%s stage=%s exit=%d duration=%s", res.ClaimName, res.SandboxName, res.Stage, res.ExitCode, res.Duration)
		assertClaimDeleted(t, cfg.SandboxNamespace, res.ClaimName)
	})

	t.Run("TimeoutAndClaimCleanup", func(t *testing.T) {
		res, execErr := execSvc.Execute(ctx, execution.Request{
			Source: `package main
import "time"
func main() {
	time.Sleep(15 * time.Second)
}
`,
			Timeout: 2 * time.Second,
		})
		if execErr == nil {
			t.Fatalf("expected timeout error, got nil (result=%+v)", res)
		}
		if execution.CategoryOf(execErr) != execution.CategoryTimeout {
			t.Fatalf("expected category=%q, got %q (err=%v)", execution.CategoryTimeout, execution.CategoryOf(execErr), execErr)
		}
		t.Logf("TimeoutAndClaimCleanup: claim=%s sandbox=%s exit=%d duration=%s err=%v", res.ClaimName, res.SandboxName, res.ExitCode, res.Duration, execErr)
		assertClaimDeleted(t, cfg.SandboxNamespace, res.ClaimName)
	})

	t.Run("RouterAuthFailureMissingToken", func(t *testing.T) {
		if strings.TrimSpace(cfg.RouterURL) == "" {
			t.Skip("SANDBOX_ROUTER_URL not set; skipping direct router auth failure check")
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cfg.RouterURL, "/")+"/", nil)
		if reqErr != nil {
			t.Fatalf("NewRequest: %v", reqErr)
		}
		req.Header.Set("X-Sandbox-ID", "auth-check-sandbox")
		req.Header.Set("X-Sandbox-Namespace", cfg.SandboxNamespace)
		req.Header.Set("X-Sandbox-Port", "8888")

		resp, doErr := http.DefaultClient.Do(req)
		if doErr != nil {
			t.Fatalf("router request without token failed at transport layer: %v", doErr)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusForbidden {
			t.Fatalf("expected 401/403 from sandbox-router when Authorization token is missing, got %d (%s)", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		t.Logf("RouterAuthFailureMissingToken: router rejected unauthenticated request with HTTP %d", resp.StatusCode)
	})

	t.Run("MetricsEndpointAndRecordedMetrics", func(t *testing.T) {
		ts := httptest.NewServer(recorder.Handler())
		defer ts.Close()

		resp, getErr := http.Get(ts.URL + "/metrics")
		if getErr != nil {
			t.Fatalf("GET /metrics: %v", getErr)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET /metrics status = %d", resp.StatusCode)
		}
		raw, _ := io.ReadAll(resp.Body)
		metricsText := string(raw)

		requiredMetrics := []string{
			`adk_sandbox_execution_requests_total{category="none",status="success"} 1`,
			`adk_sandbox_execution_requests_total{category="compilation",status="nonzero_exit"} 1`,
			`adk_sandbox_execution_requests_total{category="execution",status="nonzero_exit"} 1`,
			`adk_sandbox_execution_requests_total{category="timeout",status="error"} 1`,
			`adk_sandbox_cleanup_total{result="success"} 4`,
			`adk_sandbox_claim_provisioning_duration_seconds_count 4`,
		}
		for _, needle := range requiredMetrics {
			if !strings.Contains(metricsText, needle) {
				t.Fatalf("expected metric %q in /metrics output:\n%s", needle, metricsText)
			}
		}
		t.Logf("MetricsEndpointAndRecordedMetrics: verified all execution, provisioning, and cleanup metrics")
	})
}
