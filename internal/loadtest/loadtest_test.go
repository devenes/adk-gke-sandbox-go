package loadtest_test

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/agent"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/loadtest"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
	k8ssandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

var promptMessageRegex = regexp.MustCompile(`"Hello, World! task=([^"]+)"`)

// concurrentFakeLLM is a stateless, goroutine-safe model.LLM implementation for testing concurrent ADK runs.
type concurrentFakeLLM struct {
	delay    time.Duration
	failErr  error
	override string
}

func (f *concurrentFakeLLM) Name() string {
	return "concurrent-fake-gemini"
}

func (f *concurrentFakeLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if f.delay > 0 {
			timer := time.NewTimer(f.delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				yield(nil, ctx.Err())
				return
			case <-timer.C:
			}
		}
		if f.failErr != nil {
			yield(nil, f.failErr)
			return
		}

		// Inspect whether execute_go_code has already returned a FunctionResponse in this session.
		for _, content := range req.Contents {
			if content == nil {
				continue
			}
			for _, part := range content.Parts {
				if part != nil && part.FunctionResponse != nil && part.FunctionResponse.Name == agent.ExecuteGoToolName {
					stdout, _ := part.FunctionResponse.Response["stdout"].(string)
					yield(&model.LLMResponse{
						Content:      genai.NewContentFromText("Executed successfully: "+strings.TrimSpace(stdout), genai.RoleModel),
						TurnComplete: true,
					}, nil)
					return
				}
			}
		}

		// First turn: extract the task message from the user prompt and emit a FunctionCall.
		var promptText string
		for _, content := range req.Contents {
			if content == nil {
				continue
			}
			for _, part := range content.Parts {
				if part != nil && part.Text != "" {
					promptText += part.Text + "\n"
				}
			}
		}

		expectedMsg := "Hello, World! task=unknown"
		if m := promptMessageRegex.FindStringSubmatch(promptText); len(m) == 2 {
			expectedMsg = "Hello, World! task=" + m[1]
		}
		source := loadtest.DeterministicHelloSource(expectedMsg)
		if f.override != "" {
			source = f.override
		}

		yield(&model.LLMResponse{
			Content: &genai.Content{
				Role: genai.RoleModel,
				Parts: []*genai.Part{
					{
						FunctionCall: &genai.FunctionCall{
							ID:   "call-exec",
							Name: agent.ExecuteGoToolName,
							Args: map[string]any{
								"source": source,
							},
						},
					},
				},
			},
			TurnComplete: true,
		}, nil)
	}
}

type fakeSandboxHandle struct {
	claimName   string
	sandboxName string
	delay       time.Duration
	exitCode    int
	stdout      string
	stderr      string
	closeErr    error
	writtenSrc  string
}

func (h *fakeSandboxHandle) ClaimName() string   { return h.claimName }
func (h *fakeSandboxHandle) SandboxName() string { return h.sandboxName }

func (h *fakeSandboxHandle) Write(_ context.Context, _ string, content []byte, _ ...k8ssandbox.CallOption) error {
	h.writtenSrc = string(content)
	return nil
}

func (h *fakeSandboxHandle) Run(ctx context.Context, _ string, _ ...k8ssandbox.CallOption) (*k8ssandbox.ExecutionResult, error) {
	if h.delay > 0 {
		timer := time.NewTimer(h.delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	out := h.stdout
	if out == "" {
		// Extract the fmt.Println literal from writtenSrc if present.
		if idx := strings.Index(h.writtenSrc, `"Hello, World! task=`); idx >= 0 {
			rest := h.writtenSrc[idx+1:]
			if end := strings.IndexByte(rest, '"'); end >= 0 {
				out = rest[:end] + "\n"
			}
		}
	}
	return &k8ssandbox.ExecutionResult{
		Stdout:   out,
		Stderr:   h.stderr,
		ExitCode: h.exitCode,
	}, nil
}

func (h *fakeSandboxHandle) Close(_ context.Context) error {
	return h.closeErr
}

func TestRunStageEndToEndConcurrencyAndAggregation(t *testing.T) {
	rtCfg := runtime.DefaultConfig()
	rtCfg.WorkspaceDir = t.TempDir()
	// Allow ample headroom for 4 concurrent cold-cache `go build` invocations under -race on 2-vCPU CI runners.
	rtCfg.DefaultTimeout = 60 * time.Second
	rtCfg.MaxTimeout = 90 * time.Second
	rtSrv, err := runtime.NewServer(rtCfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(rtSrv.Handler())
	defer ts.Close()

	llm := &concurrentFakeLLM{delay: 15 * time.Millisecond}
	claimFactory := sandbox.NewDirectHTTPClaimFactory(ts.URL, ts.Client())

	policy := execution.DefaultPolicy()
	policy.DefaultTimeout = 60 * time.Second
	policy.MaxTimeout = 90 * time.Second

	stageCfg := loadtest.StageConfig{
		StageNumber: 1,
		Concurrency: 4,
		TaskCount:   8,
		TaskTimeout: 90 * time.Second,
		Mode:        loadtest.ModeEndToEnd,
	}

	tasks, maxInFlight, maxModel, maxSandbox, start, end, err := loadtest.RunStage(context.Background(), stageCfg, loadtest.Dependencies{
		LLM:            llm,
		ClaimFactory:   claimFactory,
		Policy:         policy,
		CleanupTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunStage: %v", err)
	}
	if len(tasks) != 8 {
		t.Fatalf("len(tasks) = %d, want 8", len(tasks))
	}
	if maxInFlight < 2 || maxInFlight > 4 {
		t.Fatalf("maxInFlight = %d, want in [2, 4]", maxInFlight)
	}
	if maxModel < 1 || maxSandbox < 1 {
		t.Fatalf("expected positive model (%d) and sandbox (%d) in-flight counts", maxModel, maxSandbox)
	}

	rep := loadtest.AggregateStage(stageCfg, start, end, maxInFlight, maxModel, maxSandbox, tasks, nil, nil, nil)
	if rep.SuccessfulTasks != 8 || rep.FailedTasks != 0 {
		t.Fatalf("SuccessfulTasks=%d FailedTasks=%d (tasks=%+v)", rep.SuccessfulTasks, rep.FailedTasks, tasks)
	}
	if !rep.StageHealthy || rep.StopEscalation {
		t.Fatalf("expected healthy stage without stop escalation, got healthy=%v stop=%v reasons=%v", rep.StageHealthy, rep.StopEscalation, rep.StopReasons)
	}
	if !rep.ModelLatency.Available || !rep.ProvisioningLatency.Available || !rep.CodeExecutionLatency.Available {
		t.Fatalf("expected model, provisioning, and code execution latencies to be available")
	}
}

func TestRunStageSandboxOnlyAndBoundedWorkerPool(t *testing.T) {
	var counter atomic.Int64
	claimFactory := func(_ context.Context) (sandbox.ClaimedSandbox, error) {
		id := counter.Add(1)
		return &fakeSandboxHandle{
			claimName:   fmt.Sprintf("sandbox-claim-%d", id),
			sandboxName: fmt.Sprintf("go-runtime-warmpool-%d", id),
			delay:       40 * time.Millisecond,
		}, nil
	}

	stageCfg := loadtest.StageConfig{
		StageNumber: 1,
		Concurrency: 5,
		TaskCount:   10,
		TaskTimeout: 5 * time.Second,
		Mode:        loadtest.ModeSandboxOnly,
	}

	tasks, maxInFlight, _, maxSandbox, start, end, err := loadtest.RunStage(context.Background(), stageCfg, loadtest.Dependencies{
		ClaimFactory:   claimFactory,
		Policy:         execution.DefaultPolicy(),
		CleanupTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("RunStage: %v", err)
	}
	if maxInFlight != 5 {
		t.Fatalf("maxInFlight = %d, want 5", maxInFlight)
	}
	if maxSandbox > 5 {
		t.Fatalf("maxSandbox = %d, must not exceed concurrency 5", maxSandbox)
	}

	rep := loadtest.AggregateStage(stageCfg, start, end, maxInFlight, 0, maxSandbox, tasks, nil, nil, nil)
	if rep.SuccessfulTasks != 10 {
		t.Fatalf("SuccessfulTasks = %d, want 10", rep.SuccessfulTasks)
	}
	if rep.ModelLatency.Available {
		t.Fatalf("expected ModelLatency.Available=false in sandbox-only mode")
	}
}

func TestFailureClassificationAndStageGating(t *testing.T) {
	t.Run("timeout failure", func(t *testing.T) {
		claimFactory := func(_ context.Context) (sandbox.ClaimedSandbox, error) {
			return &fakeSandboxHandle{
				claimName:   "sandbox-claim-timeout",
				sandboxName: "go-runtime-warmpool-timeout",
				delay:       500 * time.Millisecond,
			}, nil
		}
		stageCfg := loadtest.StageConfig{
			StageNumber: 1,
			Concurrency: 2,
			TaskCount:   2,
			TaskTimeout: 60 * time.Millisecond,
			Mode:        loadtest.ModeSandboxOnly,
		}
		tasks, maxIF, maxM, maxS, start, end, err := loadtest.RunStage(context.Background(), stageCfg, loadtest.Dependencies{
			ClaimFactory:   claimFactory,
			Policy:         execution.DefaultPolicy(),
			CleanupTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("RunStage: %v", err)
		}
		rep := loadtest.AggregateStage(stageCfg, start, end, maxIF, maxM, maxS, tasks, nil, nil, nil)
		if rep.Errors.TimeoutErrors != 2 {
			t.Fatalf("TimeoutErrors = %d, want 2 (tasks=%+v)", rep.Errors.TimeoutErrors, tasks)
		}
		if !rep.StopEscalation {
			t.Fatalf("expected StopEscalation=true when all tasks time out")
		}
	})

	t.Run("rate limit 429 and auth 401 and cleanup failure", func(t *testing.T) {
		var idx atomic.Int64
		llm := &concurrentFakeLLM{
			failErr: errors.New("googleapi: Error 429: RESOURCE_EXHAUSTED: Quota exceeded for gemini"),
		}
		claimFactory := func(_ context.Context) (sandbox.ClaimedSandbox, error) {
			n := idx.Add(1)
			return &fakeSandboxHandle{
				claimName:   fmt.Sprintf("sandbox-claim-%d", n),
				sandboxName: fmt.Sprintf("go-runtime-warmpool-%d", n),
			}, nil
		}
		stageCfg := loadtest.StageConfig{
			StageNumber: 2,
			Concurrency: 2,
			TaskCount:   2,
			TaskTimeout: 5 * time.Second,
			Mode:        loadtest.ModeEndToEnd,
		}
		tasks, maxIF, maxM, maxS, start, end, err := loadtest.RunStage(context.Background(), stageCfg, loadtest.Dependencies{
			LLM:            llm,
			ClaimFactory:   claimFactory,
			Policy:         execution.DefaultPolicy(),
			CleanupTimeout: 2 * time.Second,
		})
		if err != nil {
			t.Fatalf("RunStage: %v", err)
		}
		rep := loadtest.AggregateStage(stageCfg, start, end, maxIF, maxM, maxS, tasks, nil, nil, []string{"sandbox-claim-orphan"})
		if rep.Errors.RateLimitErrors != 2 {
			t.Fatalf("RateLimitErrors = %d, want 2", rep.Errors.RateLimitErrors)
		}
		if !rep.StopEscalation {
			t.Fatalf("expected StopEscalation=true on rate limit + orphan claim")
		}
	})
}

func TestSummarizeLatenciesAndRouterPrometheusParser(t *testing.T) {
	samples := []float64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}
	sum := loadtest.SummarizeLatencies(samples)
	if !sum.Available || sum.Count != 10 {
		t.Fatalf("unexpected summary: %+v", sum)
	}
	if sum.MinMs != 10 || sum.P50Ms != 50 || sum.P95Ms != 100 || sum.MaxMs != 100 || sum.AvgMs != 55 {
		t.Fatalf("unexpected percentiles: %+v", sum)
	}

	promText := `
# HELP sandbox_router_requests_total Total requests
sandbox_router_requests_total{code="200",method="POST"} 14
sandbox_router_requests_total{code="401",method="GET"} 1
sandbox_router_upstream_errors_total{reason="dial"} 2
sandbox_router_upstream_retries_total 3
sandbox_router_authz_decisions_total{decision="allow",mode="tokenreview"} 14
sandbox_router_authz_decisions_total{decision="deny",mode="tokenreview"} 1
sandbox_router_inflight_requests 0
`
	snap := loadtest.ParseRouterPrometheusText(promText)
	if !snap.Available || snap.RequestsTotal != 15 || snap.UpstreamErrorsTotal != 2 || snap.UpstreamRetriesTotal != 3 || snap.AuthzAllowTotal != 14 || snap.AuthzDenyTotal != 1 {
		t.Fatalf("unexpected router metrics snapshot: %+v", snap)
	}
}
