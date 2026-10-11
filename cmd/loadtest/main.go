package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/agent"
	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/loadtest"
	"github.com/devenes/adk-gke-sandbox-go/internal/logging"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/observatory"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
	"google.golang.org/adk/v2/model"
)

const defaultExpectedContext = ""

func main() {
	var (
		concurrency     int
		tasksCount      int
		stagesCSV       string
		taskTimeout     time.Duration
		readyTimeout    time.Duration
		execTimeout     time.Duration
		stagger         time.Duration
		modeStr         string
		strategyStr     string
		outputPath      string
		appendOutput    bool
		expectedContext string
	)

	flag.IntVar(&concurrency, "concurrency", 10, "Number of simultaneously active worker tasks")
	flag.IntVar(&tasksCount, "tasks", 0, "Total number of agent tasks to execute (defaults to -concurrency when 0)")
	flag.StringVar(&stagesCSV, "stages", "", "Optional comma-separated sequential concurrency stages (e.g. 10,25,50); overrides -concurrency when set")
	flag.DurationVar(&taskTimeout, "timeout", 180*time.Second, "Per-task overall deadline")
	flag.DurationVar(&readyTimeout, "ready-timeout", 120*time.Second, "Per-task sandbox claim provisioning/readiness deadline")
	flag.DurationVar(&execTimeout, "exec-timeout", 30*time.Second, "Per-task Go compilation and execution deadline")
	flag.DurationVar(&stagger, "stagger", 0, "Optional delay between task launches (default 0 for burst test)")
	flag.StringVar(&modeStr, "mode", string(loadtest.ModeEndToEnd), "Load test mode: end-to-end | sandbox-only")
	flag.StringVar(&strategyStr, "strategy", string(loadtest.StrategyWarmPool), "Allocation strategy: warm-pool | cold-start | mixed")
	flag.StringVar(&outputPath, "output", "loadtest-results.json", "Path for the JSON results file")
	flag.BoolVar(&appendOutput, "append-output", false, "Append executed stage(s) to an existing JSON results file if present")
	flag.StringVar(&expectedContext, "expected-context", defaultExpectedContext, "Expected Kubernetes context name to verify before running (optional; empty skips context name check)")
	flag.Parse()

	mode := loadtest.Mode(strings.TrimSpace(modeStr))
	if mode != loadtest.ModeEndToEnd && mode != loadtest.ModeSandboxOnly {
		fmt.Fprintf(os.Stderr, "invalid -mode=%q (supported: %q, %q)\n", modeStr, loadtest.ModeEndToEnd, loadtest.ModeSandboxOnly)
		os.Exit(2)
	}

	strategy := loadtest.Strategy(strings.TrimSpace(strategyStr))
	switch strategy {
	case loadtest.StrategyWarmPool, loadtest.StrategyColdStart, loadtest.StrategyMixed:
	default:
		fmt.Fprintf(os.Stderr, "invalid -strategy=%q (supported: warm-pool, cold-start, mixed)\n", strategyStr)
		os.Exit(2)
	}

	stageConcurrencies, err := parseStages(stagesCSV, concurrency)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid stage configuration: %v\n", err)
		os.Exit(2)
	}

	cfg, err := config.FromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		os.Exit(1)
	}
	if readyTimeout > 0 {
		cfg.SandboxReadyTimeout = readyTimeout
	}
	if execTimeout > 0 {
		cfg.ExecutionTimeout = execTimeout
		if cfg.MaxExecutionTimeout < execTimeout {
			cfg.MaxExecutionTimeout = execTimeout
		}
	}
	if mode == loadtest.ModeEndToEnd {
		if err := cfg.ValidateForVertex(); err != nil {
			fmt.Fprintf(os.Stderr, "Vertex AI configuration error: %v\n", err)
			os.Exit(1)
		}
	} else if config.IsPlaceholderProjectID(cfg.ProjectID) {
		cfg.ProjectID = ""
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := runLoadTestSuite(ctx, cfg, stageConcurrencies, tasksCount, taskTimeout, readyTimeout, execTimeout, stagger, mode, strategy, outputPath, appendOutput, expectedContext); err != nil {
		fmt.Fprintf(os.Stderr, "load test error: %v\n", err)
		os.Exit(1)
	}
}

func parseStages(stagesCSV string, singleConcurrency int) ([]int, error) {
	if strings.TrimSpace(stagesCSV) == "" {
		if singleConcurrency <= 0 {
			return nil, errors.New("-concurrency must be > 0")
		}
		return []int{singleConcurrency}, nil
	}
	var out []int
	for _, part := range strings.Split(stagesCSV, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed == "" {
			continue
		}
		n, err := strconv.Atoi(trimmed)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("invalid stage concurrency %q", part)
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, errors.New("at least one stage concurrency must be specified")
	}
	return out, nil
}

func runLoadTestSuite(
	ctx context.Context,
	cfg config.Config,
	stageConcurrencies []int,
	explicitTasksCount int,
	taskTimeout time.Duration,
	readyTimeout time.Duration,
	execTimeout time.Duration,
	stagger time.Duration,
	mode loadtest.Mode,
	strategy loadtest.Strategy,
	outputPath string,
	appendOutput bool,
	expectedContext string,
) error {
	verifiedCtx, err := loadtest.VerifyClusterContext(ctx, expectedContext, cfg.SandboxNamespace)
	if err != nil {
		return fmt.Errorf("preflight cluster verification failed: %w", err)
	}
	fmt.Fprintf(os.Stderr, "Verified Kubernetes context=%s namespace=%s mode=%s strategy=%s\n", verifiedCtx, cfg.SandboxNamespace, mode, strategy)

	// If running outside the cluster with the default in-cluster router URL and no bearer token,
	// start a self-cleaning kubectl port-forward and mint a short-lived ServiceAccount token in memory.
	var bridge *loadtest.PortForwardBridge
	if needsLocalPortForward(cfg) {
		var pfErr error
		bridge, pfErr = loadtest.StartPortForwardBridge(
			ctx,
			cfg.SandboxNamespace,
			"sandbox-router-svc",
			"adk-agent-ksa",
			cfg.RouterAudience,
		)
		if pfErr != nil {
			return fmt.Errorf("start local port-forward bridge: %w", pfErr)
		}
		defer func() {
			_ = bridge.Close()
		}()
		cfg.RouterURL = bridge.LocalURL
		cfg.RouterBearerToken = bridge.Token
		fmt.Fprintf(os.Stderr, "Established ephemeral port-forward to sandbox-router-svc on %s\n", bridge.LocalURL)
	}

	// Quiet application logger during load test so per-task logs do not flood stdout; structured results are captured in JSON.
	quietLogger := logging.New(io.Discard, "ERROR", cfg.LogFormat)
	recorder := metrics.NewRecorder(nil)
	policy := execution.Policy{
		DefaultTimeout:      cfg.ExecutionTimeout,
		MaxTimeout:          cfg.MaxExecutionTimeout,
		ProvisioningTimeout: cfg.SandboxReadyTimeout,
		MaxSourceBytes:      cfg.MaxSourceBytes,
		MaxOutputBytes:      cfg.MaxOutputBytes,
		MaxArgs:             16,
		MaxArgBytes:         1024,
	}

	claimFactory, err := sandbox.NewSDKClaimFactory(ctx, cfg)
	if err != nil {
		return fmt.Errorf("initialize Agent Sandbox SDK claim factory: %w", err)
	}

	var llmModel model.LLM
	if mode == loadtest.ModeEndToEnd {
		llmModel, err = agent.NewVertexModel(ctx, cfg)
		if err != nil {
			return fmt.Errorf("initialize Vertex AI Gemini model: %w", err)
		}
	}

	suite := loadExistingSuiteIfRequested(outputPath, appendOutput, cfg, verifiedCtx)

	for idx, c := range stageConcurrencies {
		stageNum := len(suite.Stages) + 1
		taskCount := c
		if explicitTasksCount > 0 && len(stageConcurrencies) == 1 {
			taskCount = explicitTasksCount
		}
		fmt.Fprintf(os.Stderr, "\n=== Stage %d (mode=%s, strategy=%s, tasks=%d, concurrency=%d, timeout=%s, stagger=%s) ===\n",
			stageNum, mode, strategy, taskCount, c, taskTimeout, stagger)

		preSnap, snapErr := loadtest.CaptureClusterSnapshot(ctx, cfg.SandboxNamespace, cfg.WarmPoolName)
		if snapErr != nil {
			return fmt.Errorf("capture pre-stage cluster snapshot: %w", snapErr)
		}
		if preSnap.ActiveClaimCount > 0 {
			return fmt.Errorf("refusing to start stage %d: %d pre-existing SandboxClaim(s) present in %s: %v",
				stageNum, preSnap.ActiveClaimCount, cfg.SandboxNamespace, preSnap.ActiveSandboxClaims)
		}
		if !preSnap.AgentDeployment.Healthy || !preSnap.RouterDeployment.Healthy {
			return fmt.Errorf("refusing to start stage %d: cluster deployments unhealthy (adk-agent=%+v, sandbox-router=%+v)",
				stageNum, preSnap.AgentDeployment, preSnap.RouterDeployment)
		}

		stageCfg := loadtest.StageConfig{
			RunID:        fmt.Sprintf("cli-%d-s%d", time.Now().Unix(), stageNum),
			StageNumber:  stageNum,
			Concurrency:  c,
			TaskCount:    taskCount,
			TaskTimeout:  taskTimeout,
			ReadyTimeout: readyTimeout,
			ExecTimeout:  execTimeout,
			Stagger:      stagger,
			Mode:         mode,
			Strategy:     strategy,
			WarmPoolName: cfg.WarmPoolName,
			ColdPoolName: cfg.ColdPoolName,
			MaxRetries:   1,
		}

		tasks, maxIF, maxModelIF, maxSandboxIF, startedAt, completedAt, runErr := loadtest.RunStage(ctx, stageCfg, loadtest.Dependencies{
			LLM:            llmModel,
			ClaimFactory:   claimFactory,
			Policy:         policy,
			CleanupTimeout: cfg.CleanupTimeout,
			Recorder:       recorder,
			Logger:         quietLogger,
		})
		if runErr != nil {
			return fmt.Errorf("stage %d execution error: %w", stageNum, runErr)
		}

		remainingClaims, cleanupCheckErr := loadtest.WaitForTestClaimsCleanup(ctx, cfg.SandboxNamespace, tasks, 25*time.Second)
		if cleanupCheckErr != nil {
			fmt.Fprintf(os.Stderr, "warning: check remaining claims after stage %d: %v\n", stageNum, cleanupCheckErr)
		}

		postSnap, postSnapErr := loadtest.CaptureClusterSnapshot(ctx, cfg.SandboxNamespace, cfg.WarmPoolName)
		if postSnapErr != nil {
			return fmt.Errorf("capture post-stage cluster snapshot: %w", postSnapErr)
		}

		stageRep := loadtest.AggregateStage(
			stageCfg,
			startedAt,
			completedAt,
			maxIF,
			maxModelIF,
			maxSandboxIF,
			tasks,
			preSnap,
			postSnap,
			remainingClaims,
		)

		suite.Stages = append(suite.Stages, stageRep)
		printStageSummary(os.Stderr, stageRep)

		if obsStore, stErr := observatory.NewStore(cfg.BenchmarkStorePath); stErr == nil {
			runStatus := "completed"
			if stageRep.FailedTasks > 0 && stageRep.SuccessfulTasks == 0 {
				runStatus = "failed"
			}
			var tps float64
			if stageRep.WallClockMs > 0 {
				tps = float64(stageRep.SuccessfulTasks) / (stageRep.WallClockMs / 1000.0)
			}
			repCopy := stageRep
			doneTime := completedAt
			_ = obsStore.Upsert(&observatory.BenchmarkRun{
				ID:                    fmt.Sprintf("cli-%s-%da-c%d-%s", startedAt.Format("150405"), taskCount, c, strategy),
				Title:                 fmt.Sprintf("CLI: %d Agents • %s • Concurrency %d (%s)", taskCount, strategy, c, mode),
				Source:                "cli",
				Status:                runStatus,
				Strategy:              strategy,
				Mode:                  mode,
				RequestedAgents:       taskCount,
				Concurrency:           c,
				WarmPoolTarget:        preSnap.WarmPoolDesired,
				ReadyTimeoutSec:       int(readyTimeout.Seconds()),
				ExecTimeoutSec:        int(execTimeout.Seconds()),
				StaggerMs:             int(stagger.Milliseconds()),
				AcceptedAt:            startedAt,
				StartedAt:             startedAt,
				CompletedAt:           &doneTime,
				ElapsedMs:             stageRep.WallClockMs,
				ThroughputTasksPerSec: tps,
				Counters: observatory.LiveCounters{
					Requested:   stageRep.Requested,
					Started:     stageRep.Requested,
					Completed:   stageRep.Requested,
					Succeeded:   stageRep.SuccessfulTasks,
					Failed:      stageRep.FailedTasks,
					Canceled:    stageRep.CanceledTasks,
					WarmClaimed: stageRep.WarmTasks,
					ColdClaimed: stageRep.ColdTasks,
				},
				Report: &repCopy,
				Tasks:  tasks,
			})
		}

		if stageRep.StopEscalation {
			suite.StoppedEarly = true
			suite.StoppedEarlyReason = fmt.Sprintf("Stage %d (concurrency=%d, mode=%s) triggered stop gate: %s",
				stageNum, c, mode, strings.Join(stageRep.StopReasons, "; "))
			_, _ = fmt.Fprintf(os.Stderr, "STOP GATE TRIGGERED after Stage %d: %s\n", stageNum, suite.StoppedEarlyReason)
			if idx < len(stageConcurrencies)-1 {
				break
			}
		}
	}

	suite.GeneratedAt = time.Now().UTC()
	if err := writeSuiteReport(outputPath, suite); err != nil {
		return fmt.Errorf("write results to %q: %w", outputPath, err)
	}
	fmt.Fprintf(os.Stderr, "Wrote JSON results to %s\n", outputPath)
	return nil
}

func needsLocalPortForward(cfg config.Config) bool {
	if cfg.RouterBearerToken != "" || cfg.RouterTokenFile != "" {
		return false
	}
	return strings.Contains(cfg.RouterURL, ".svc.cluster.local")
}

func loadExistingSuiteIfRequested(path string, appendOutput bool, cfg config.Config, clusterCtx string) loadtest.SuiteReport {
	projectID := strings.TrimSpace(cfg.ProjectID)
	if config.IsPlaceholderProjectID(projectID) {
		if ctxProj, _, _, ok := observatory.ParseGKEContextName(clusterCtx); ok {
			projectID = ctxProj
		} else {
			projectID = ""
		}
	}
	base := loadtest.SuiteReport{
		GeneratedAt:      time.Now().UTC(),
		ProjectID:        projectID,
		Location:         cfg.Location,
		GeminiModel:      cfg.GeminiModel,
		ClusterContext:   clusterCtx,
		Namespace:        cfg.SandboxNamespace,
		WarmPoolName:     cfg.WarmPoolName,
		ExecutionTimeout: cfg.ExecutionTimeout.String(),
		MaxExecTimeout:   cfg.MaxExecutionTimeout.String(),
		SandboxReadyTime: cfg.SandboxReadyTimeout.String(),
		CleanupTimeout:   cfg.CleanupTimeout.String(),
		Stages:           []loadtest.StageReport{},
	}
	if !appendOutput || strings.TrimSpace(path) == "" {
		return base
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return base
	}
	var existing loadtest.SuiteReport
	if json.Unmarshal(raw, &existing) != nil {
		return base
	}
	return existing
}

func writeSuiteReport(path string, suite loadtest.SuiteReport) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	raw, err := json.MarshalIndent(suite, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(raw, '\n'), 0o644)
}

func printStageSummary(w io.Writer, r loadtest.StageReport) {
	_, _ = fmt.Fprintf(w, "Stage %d Summary (mode=%s, concurrency=%d):\n", r.StageNumber, r.Mode, r.Concurrency)
	_, _ = fmt.Fprintf(w, "  Requested: %d | Succeeded: %d | Failed: %d | Success Rate: %.1f%%\n",
		r.Requested, r.SuccessfulTasks, r.FailedTasks, r.SuccessRatePct)
	_, _ = fmt.Fprintf(w, "  Observed Max In-Flight: tasks=%d model=%d sandbox=%d | Wall-Clock: %.0fms\n",
		r.MaxInFlight, r.MaxModelInFlight, r.MaxSandboxInFlight, r.WallClockMs)
	_, _ = fmt.Fprintf(w, "  E2E Latency (all):     p50=%.1fms p95=%.1fms max=%.1fms (min=%.1fms avg=%.1fms)\n",
		r.EndToEndLatencyAll.P50Ms, r.EndToEndLatencyAll.P95Ms, r.EndToEndLatencyAll.MaxMs,
		r.EndToEndLatencyAll.MinMs, r.EndToEndLatencyAll.AvgMs)
	if r.EndToEndLatencySuccess.Available {
		_, _ = fmt.Fprintf(w, "  E2E Latency (success): p50=%.1fms p95=%.1fms max=%.1fms\n",
			r.EndToEndLatencySuccess.P50Ms, r.EndToEndLatencySuccess.P95Ms, r.EndToEndLatencySuccess.MaxMs)
	}
	if r.ModelLatency.Available {
		_, _ = fmt.Fprintf(w, "  Model Latency:         p50=%.1fms p95=%.1fms max=%.1fms\n",
			r.ModelLatency.P50Ms, r.ModelLatency.P95Ms, r.ModelLatency.MaxMs)
	}
	if r.ProvisioningLatency.Available {
		_, _ = fmt.Fprintf(w, "  Provisioning Latency:  p50=%.1fms p95=%.1fms max=%.1fms\n",
			r.ProvisioningLatency.P50Ms, r.ProvisioningLatency.P95Ms, r.ProvisioningLatency.MaxMs)
	}
	if r.CodeExecutionLatency.Available {
		_, _ = fmt.Fprintf(w, "  Code Exec Latency:     p50=%.1fms p95=%.1fms max=%.1fms\n",
			r.CodeExecutionLatency.P50Ms, r.CodeExecutionLatency.P95Ms, r.CodeExecutionLatency.MaxMs)
	}
	_, _ = fmt.Fprintf(w, "  Errors: timeouts=%d rate_limits=%d auth=%d model=%d prov=%d router=%d exit_code=%d unexpected_out=%d cleanup=%d\n",
		r.Errors.TimeoutErrors, r.Errors.RateLimitErrors, r.Errors.AuthenticationErrors,
		r.Errors.ModelAPIErrors, r.Errors.SandboxProvisionErrors, r.Errors.SandboxRouterErrors,
		r.Errors.ExitCodeFailures, r.Errors.UnexpectedStdoutErrors, r.Errors.CleanupFailures)
	_, _ = fmt.Fprintf(w, "  Cleanup: verified_clean=%v remaining_claims=%d\n",
		r.CleanupVerifiedClean, len(r.RemainingTestClaims))
}
