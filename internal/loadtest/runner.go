package loadtest

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/agent"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/genai"
	k8ssandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

// Dependencies bundles the shared, thread-safe dependencies used by the load-test stage runner.
type Dependencies struct {
	LLM            model.LLM
	ClaimFactory   sandbox.ClaimFactory
	Policy         execution.Policy
	CleanupTimeout time.Duration
	Recorder       *metrics.Recorder
	Logger         *slog.Logger
}

// FormatTaskID formats the canonical unique task identifier (e.g., "load-025-017").
func FormatTaskID(concurrency, taskIndex int) string {
	return fmt.Sprintf("load-%03d-%03d", concurrency, taskIndex)
}

// ExpectedTaskMessage returns the unique Hello World stdout line expected from a task.
func ExpectedTaskMessage(taskID string) string {
	return fmt.Sprintf("Hello, World! task=%s", taskID)
}

// BuildAgentPrompt constructs the user prompt for an end-to-end ADK agent task.
func BuildAgentPrompt(expectedMessage string) string {
	return fmt.Sprintf(
		"Write a minimal standalone Go program (package main) using only the Go standard library that prints the exact line %q using fmt.Println. "+
			"Call the execute_go_code tool once to run it in the sandbox (do not retry if it fails) and report the stdout.",
		expectedMessage,
	)
}

// DeterministicHelloSource returns the minimal Go program used in sandbox-only mode.
func DeterministicHelloSource(expectedMessage string) string {
	return fmt.Sprintf("package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(%q)\n}\n", expectedMessage)
}

type inFlightTracker struct {
	current atomic.Int64
	peak    atomic.Int64
}

func (t *inFlightTracker) enter() {
	cur := t.current.Add(1)
	for {
		prevPeak := t.peak.Load()
		if cur <= prevPeak || t.peak.CompareAndSwap(prevPeak, cur) {
			break
		}
	}
}

func (t *inFlightTracker) leave() {
	t.current.Add(-1)
}

func (t *inFlightTracker) max() int {
	return int(t.peak.Load())
}

// RunStage executes a single concurrency stage using a bounded worker pool and returns the raw task results and peak in-flight counts.
func RunStage(ctx context.Context, cfg StageConfig, deps Dependencies) (results []TaskResult, maxInFlight, maxModelInFlight, maxSandboxInFlight int, startedAt, completedAt time.Time, err error) {
	if cfg.Concurrency <= 0 {
		return nil, 0, 0, 0, time.Time{}, time.Time{}, errors.New("concurrency must be > 0")
	}
	if cfg.TaskCount <= 0 {
		cfg.TaskCount = cfg.Concurrency
	}
	if cfg.TaskTimeout <= 0 {
		cfg.TaskTimeout = 120 * time.Second
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeEndToEnd
	}
	if cfg.Mode != ModeEndToEnd && cfg.Mode != ModeSandboxOnly {
		return nil, 0, 0, 0, time.Time{}, time.Time{}, fmt.Errorf("unsupported mode %q (want %q or %q)", cfg.Mode, ModeEndToEnd, ModeSandboxOnly)
	}
	if cfg.Strategy == "" {
		cfg.Strategy = StrategyWarmPool
	}
	if deps.ClaimFactory == nil {
		return nil, 0, 0, 0, time.Time{}, time.Time{}, errors.New("ClaimFactory must not be nil")
	}
	if cfg.Mode == ModeEndToEnd && deps.LLM == nil {
		return nil, 0, 0, 0, time.Time{}, time.Time{}, errors.New("LLM model must not be nil in end-to-end mode")
	}
	if deps.CleanupTimeout <= 0 {
		deps.CleanupTimeout = 30 * time.Second
	}

	var (
		taskTracker    inFlightTracker
		modelTracker   inFlightTracker
		sandboxTracker inFlightTracker
	)

	type jobItem struct {
		idx      int
		queuedAt time.Time
	}

	acceptedAt := time.Now().UTC()
	results = make([]TaskResult, cfg.TaskCount)
	jobs := make(chan jobItem)

	var wg sync.WaitGroup
	workerCount := min(cfg.Concurrency, cfg.TaskCount)
	for range workerCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for item := range jobs {
				taskTracker.enter()
				res := executeSingleTask(ctx, cfg, item.idx+1, acceptedAt, item.queuedAt, deps, &modelTracker, &sandboxTracker)
				taskTracker.leave()
				results[item.idx] = res
				if cfg.OnTaskUpdate != nil {
					cfg.OnTaskUpdate(res)
				}
			}
		}()
	}

	startedAt = time.Now().UTC()
	startMonotonic := time.Now()

dispatchLoop:
	for i := range cfg.TaskCount {
		if i > 0 && cfg.Stagger > 0 {
			timer := time.NewTimer(cfg.Stagger)
			select {
			case <-ctx.Done():
				timer.Stop()
				// Record remaining undispatched tasks as canceled so result count matches TaskCount.
				for rem := i; rem < cfg.TaskCount; rem++ {
					taskID := FormatTaskID(cfg.TaskCount, rem+1)
					if cfg.TaskCount == cfg.Concurrency {
						taskID = FormatTaskID(cfg.Concurrency, rem+1)
					}
					now := time.Now().UTC()
					canceledRes := TaskResult{
						RunID:            cfg.RunID,
						TaskID:           taskID,
						StageConcurrency: cfg.Concurrency,
						TaskIndex:        rem + 1,
						Mode:             cfg.Mode,
						Strategy:         cfg.Strategy,
						ExpectedMessage:  ExpectedTaskMessage(taskID),
						AcceptedAt:       acceptedAt,
						QueuedAt:         now,
						StartedAt:        now,
						CompletedAt:      now,
						ResultRecordedAt: now,
						Success:          false,
						FinalStatus:      "canceled",
						FailureReason:    "context canceled before task dispatch",
						ErrorMessage:     ctx.Err().Error(),
						IsCanceled:       true,
						ExitCode:         -1,
					}
					results[rem] = canceledRes
					if cfg.OnTaskUpdate != nil {
						cfg.OnTaskUpdate(canceledRes)
					}
				}
				break dispatchLoop
			case <-timer.C:
			}
		}
		queuedAt := time.Now().UTC()
		if cfg.OnTaskUpdate != nil {
			taskID := FormatTaskID(cfg.TaskCount, i+1)
			if cfg.TaskCount == cfg.Concurrency {
				taskID = FormatTaskID(cfg.Concurrency, i+1)
			}
			cfg.OnTaskUpdate(TaskResult{
				RunID:            cfg.RunID,
				TaskID:           taskID,
				StageConcurrency: cfg.Concurrency,
				TaskIndex:        i + 1,
				Mode:             cfg.Mode,
				Strategy:         cfg.Strategy,
				ExpectedMessage:  ExpectedTaskMessage(taskID),
				AcceptedAt:       acceptedAt,
				QueuedAt:         queuedAt,
				FinalStatus:      "queued",
				ExitCode:         -1,
			})
		}
		jobs <- jobItem{idx: i, queuedAt: queuedAt}
	}
	close(jobs)
	wg.Wait()

	completedAt = startedAt.Add(time.Since(startMonotonic))
	return results, taskTracker.max(), modelTracker.max(), sandboxTracker.max(), startedAt, completedAt, nil
}

func resolveTaskWarmPool(cfg StageConfig, taskIndex int) (poolName string, expectedLaunch string) {
	warmPool := strings.TrimSpace(cfg.WarmPoolName)
	if warmPool == "" {
		warmPool = "go-runtime-warmpool"
	}
	coldPool := strings.TrimSpace(cfg.ColdPoolName)
	if coldPool == "" {
		coldPool = "go-runtime-coldpool"
	}

	switch cfg.Strategy {
	case StrategyColdStart:
		return coldPool, "cold"
	case StrategyMixed:
		if taskIndex%2 == 1 {
			return warmPool, "warm"
		}
		return coldPool, "cold"
	default:
		return warmPool, "warm"
	}
}

func executeSingleTask(
	parentCtx context.Context,
	cfg StageConfig,
	taskIndex int,
	acceptedAt, queuedAt time.Time,
	deps Dependencies,
	modelTracker *inFlightTracker,
	sandboxTracker *inFlightTracker,
) TaskResult {
	taskID := FormatTaskID(cfg.TaskCount, taskIndex)
	if cfg.TaskCount == cfg.Concurrency {
		taskID = FormatTaskID(cfg.Concurrency, taskIndex)
	}
	expectedMsg := ExpectedTaskMessage(taskID)
	startedAt := time.Now().UTC()
	taskStart := time.Now()
	queueWait := startedAt.Sub(queuedAt)
	if queueWait < 0 {
		queueWait = 0
	}

	targetPool, expectedLaunch := resolveTaskWarmPool(cfg, taskIndex)

	res := TaskResult{
		RunID:               cfg.RunID,
		TaskID:              taskID,
		StageConcurrency:    cfg.Concurrency,
		TaskIndex:           taskIndex,
		Mode:                cfg.Mode,
		Strategy:            cfg.Strategy,
		LaunchType:          expectedLaunch,
		WarmPoolName:        targetPool,
		ExpectedMessage:     expectedMsg,
		AcceptedAt:          acceptedAt,
		QueuedAt:            queuedAt,
		StartedAt:           startedAt,
		QueueWaitDurationMs: durationMsPtr(queueWait),
		FinalStatus:         "provisioning",
		ExitCode:            -1,
	}

	if cfg.OnTaskUpdate != nil {
		cfg.OnTaskUpdate(res)
	}

	taskCtx, cancel := context.WithTimeout(parentCtx, cfg.TaskTimeout)
	defer cancel()

	labels := map[string]string{
		"app.kubernetes.io/managed-by": "agent-sandbox-observatory",
		"observatory.adk.dev/task-id":  taskID,
		"observatory.adk.dev/strategy": string(cfg.Strategy),
		"observatory.adk.dev/mode":     string(cfg.Mode),
	}
	if cfg.RunID != "" {
		labels["observatory.adk.dev/run-id"] = cfg.RunID
	}

	taskCtx = sandbox.WithClaimOptions(taskCtx, sandbox.ClaimRequestOptions{
		WarmPoolName: targetPool,
		Labels:       labels,
		ReadyTimeout: cfg.ReadyTimeout,
		MaxRetries:   cfg.MaxRetries,
	})

	obs := &taskObserver{
		sandboxTracker: sandboxTracker,
		baseTask:       res,
		onUpdate:       cfg.OnTaskUpdate,
	}

	wrappedClaimFactory := obs.wrapClaimFactory(deps.ClaimFactory)
	adapter, err := sandbox.NewAdapter(wrappedClaimFactory, deps.CleanupTimeout, deps.Recorder, deps.Logger)
	if err != nil {
		res.CompletedAt = startedAt.Add(time.Since(taskStart))
		res.ResultRecordedAt = time.Now().UTC()
		res.EndToEndDurationMs = roundMs(float64(time.Since(taskStart).Nanoseconds()) / 1e6)
		res.FinalStatus = "error"
		res.FailureReason = fmt.Sprintf("create sandbox adapter: %v", err)
		res.ErrorMessage = err.Error()
		res.IsSandboxError = true
		return res
	}
	if cfg.ReadyTimeout > 0 {
		adapter.SetReadyTimeout(cfg.ReadyTimeout)
	}

	policy := deps.Policy
	if cfg.ReadyTimeout > 0 && policy.ProvisioningTimeout <= 0 {
		policy.ProvisioningTimeout = cfg.ReadyTimeout
	}
	if cfg.ExecTimeout > 0 {
		policy.DefaultTimeout = cfg.ExecTimeout
		if policy.MaxTimeout < cfg.ExecTimeout {
			policy.MaxTimeout = cfg.ExecTimeout
		}
	}

	wrappedExec := obs.wrapExecutor(adapter)
	execSvc, err := execution.NewService(wrappedExec, policy, deps.Recorder, deps.Logger)
	if err != nil {
		res.CompletedAt = startedAt.Add(time.Since(taskStart))
		res.ResultRecordedAt = time.Now().UTC()
		res.EndToEndDurationMs = roundMs(float64(time.Since(taskStart).Nanoseconds()) / 1e6)
		res.FinalStatus = "error"
		res.FailureReason = fmt.Sprintf("create execution service: %v", err)
		res.ErrorMessage = err.Error()
		res.IsSandboxError = true
		return res
	}

	var runErr error
	switch cfg.Mode {
	case ModeEndToEnd:
		obsLLM := &observedLLM{
			base:    deps.LLM,
			tracker: modelTracker,
		}
		var adkAgent adkagent.Agent
		adkAgent, _, err = agent.NewAgent(obsLLM, execSvc)
		if err != nil {
			res.CompletedAt = startedAt.Add(time.Since(taskStart))
			res.ResultRecordedAt = time.Now().UTC()
			res.EndToEndDurationMs = roundMs(float64(time.Since(taskStart).Nanoseconds()) / 1e6)
			res.FinalStatus = "error"
			res.FailureReason = fmt.Sprintf("create ADK agent: %v", err)
			res.ErrorMessage = err.Error()
			res.IsModelError = true
			return res
		}

		prompt := BuildAgentPrompt(expectedMsg)
		var agentText string
		agentText, runErr = runIsolatedADKPrompt(taskCtx, adkAgent, taskID, prompt)
		res.AgentResponse = agentText

		calls, modelDur, llmErr := obsLLM.snapshot()
		res.ModelCalls = calls
		if calls > 0 {
			res.ModelDurationMs = durationMsPtr(modelDur)
		}
		if runErr == nil && llmErr != nil {
			runErr = llmErr
		}

	case ModeSandboxOnly:
		source := DeterministicHelloSource(expectedMsg)
		_, runErr = execSvc.Execute(taskCtx, execution.Request{
			Source:  source,
			Timeout: cfg.ExecTimeout,
		})
	}

	totalDur := time.Since(taskStart)
	res.CompletedAt = startedAt.Add(totalDur)
	res.ResultRecordedAt = time.Now().UTC()
	res.EndToEndDurationMs = roundMs(float64(totalDur.Nanoseconds()) / 1e6)

	obs.populateTaskResult(&res)
	evaluateTaskOutcome(&res, taskCtx.Err(), runErr)
	if deps.Recorder != nil {
		deps.Recorder.RecordBenchmarkTask(string(res.Strategy), res.LaunchType, res.FinalStatus)
	}
	return res
}

func runIsolatedADKPrompt(ctx context.Context, a adkagent.Agent, taskID, prompt string) (string, error) {
	r, err := runner.NewInMemory("adk-gke-sandbox-go", a)
	if err != nil {
		return "", fmt.Errorf("create ADK in-memory runner: %w", err)
	}

	userMsg := genai.NewContentFromText(prompt, genai.RoleUser)
	userID := "load-user-" + taskID
	var finalParts []string

	for event, runErr := range r.Run(ctx, userID, "", userMsg, adkagent.RunConfig{}) {
		if runErr != nil {
			return "", fmt.Errorf("ADK runner error: %w", runErr)
		}
		if event == nil || event.Content == nil {
			continue
		}
		if event.IsFinalResponse() {
			for _, part := range event.Content.Parts {
				if part != nil && part.Text != "" {
					finalParts = append(finalParts, part.Text)
				}
			}
		}
	}

	return strings.TrimSpace(strings.Join(finalParts, "\n")), nil
}

func evaluateTaskOutcome(res *TaskResult, ctxErr, runErr error) {
	combinedErrText := ""
	if runErr != nil {
		combinedErrText = runErr.Error()
	}
	if res.ErrorMessage != "" {
		if combinedErrText != "" {
			combinedErrText += "; " + res.ErrorMessage
		} else {
			combinedErrText = res.ErrorMessage
		}
	}

	if IsRateLimitError(combinedErrText) {
		res.IsRateLimit = true
	}
	if IsAuthError(combinedErrText) {
		res.IsAuthError = true
	}
	if errors.Is(runErr, context.Canceled) || errors.Is(ctxErr, context.Canceled) || IsCanceledMessage(combinedErrText) {
		res.IsCanceled = true
	}
	if !res.IsCanceled && (errors.Is(runErr, context.DeadlineExceeded) || errors.Is(ctxErr, context.DeadlineExceeded) ||
		res.ErrorCategory == string(execution.CategoryTimeout) || IsTimeoutMessage(combinedErrText)) {
		res.IsTimeout = true
	}

	// Check if a model/ADK error occurred before or after tool execution.
	if runErr != nil && res.Mode == ModeEndToEnd && res.ErrorCategory == "" {
		res.IsModelError = true
		if res.ErrorMessage == "" {
			res.ErrorMessage = runErr.Error()
		}
	}

	if res.ErrorCategory != "" {
		if res.ErrorCategory == string(execution.CategoryCleanup) {
			res.IsCleanupFailure = true
		} else {
			res.IsSandboxError = true
		}
	}

	// Verify tool invocation in end-to-end mode.
	if res.Mode == ModeEndToEnd && res.OriginalAttempts == 0 {
		res.Success = false
		res.FinalStatus = "failed"
		if runErr != nil {
			res.FailureReason = fmt.Sprintf("agent failed before executing sandbox tool: %v", runErr)
		} else {
			res.IsModelError = true
			res.FailureReason = "agent did not invoke execute_go_code tool"
		}
		return
	}

	if runErr != nil {
		res.Success = false
		res.FinalStatus = "failed"
		res.FailureReason = runErr.Error()
		return
	}

	if res.ErrorCategory != "" {
		res.Success = false
		res.FinalStatus = "failed"
		res.FailureReason = fmt.Sprintf("sandbox %s failure: %s", res.ErrorCategory, res.ErrorMessage)
		return
	}

	if res.ExitCode != 0 {
		res.Success = false
		res.FinalStatus = "nonzero_exit"
		res.IsExitCodeError = true
		res.FailureReason = fmt.Sprintf("program exited with code %d (stage=%s, stderr=%q)", res.ExitCode, res.Stage, strings.TrimSpace(res.Stderr))
		return
	}

	if !strings.Contains(res.Stdout, res.ExpectedMessage) {
		res.Success = false
		res.FinalStatus = "unexpected_stdout"
		res.IsUnexpectedOut = true
		res.FailureReason = fmt.Sprintf("stdout %q did not contain expected message %q", strings.TrimSpace(res.Stdout), res.ExpectedMessage)
		return
	}

	if res.IsCleanupFailure || (res.ClaimName != "" && !res.CleanupSucceeded) {
		res.Success = false
		res.FinalStatus = "cleanup_failed"
		res.IsCleanupFailure = true
		res.FailureReason = "sandbox claim cleanup did not succeed"
		return
	}

	res.Success = true
	res.FinalStatus = "success"
}

type observedLLM struct {
	base    model.LLM
	tracker *inFlightTracker

	mu       sync.Mutex
	calls    int
	duration time.Duration
	lastErr  error
}

func (o *observedLLM) Name() string {
	return o.base.Name()
}

func (o *observedLLM) GenerateContent(ctx context.Context, req *model.LLMRequest, stream bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		if o.tracker != nil {
			o.tracker.enter()
		}
		inTracker := o.tracker != nil
		leaveTracker := func() {
			if inTracker {
				o.tracker.leave()
				inTracker = false
			}
		}
		defer leaveTracker()

		var callElapsed time.Duration
		stepStart := time.Now()
		seq := o.base.GenerateContent(ctx, req, stream)
		defer func() {
			o.mu.Lock()
			o.calls++
			o.duration += callElapsed
			o.mu.Unlock()
		}()
		for resp, err := range seq {
			callElapsed += time.Since(stepStart)
			if err != nil {
				o.mu.Lock()
				o.lastErr = err
				o.mu.Unlock()
			}
			// Leave model in-flight tracker while downstream ADK runner processes the response / tool call.
			leaveTracker()
			cont := yield(resp, err)
			if !cont {
				return
			}
			if o.tracker != nil {
				o.tracker.enter()
				inTracker = true
			}
			stepStart = time.Now()
		}
		callElapsed += time.Since(stepStart)
	}
}

func (o *observedLLM) snapshot() (int, time.Duration, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.calls, o.duration, o.lastErr
}

type taskObserver struct {
	sandboxTracker *inFlightTracker
	baseTask       TaskResult
	onUpdate       func(TaskResult)

	mu               sync.Mutex
	attempts         int
	generatedSource  string
	lastResult       execution.Result
	lastExecErr      error
	hasSandboxTotal  bool
	sandboxTotalDur  time.Duration
	hasProvisionDur  bool
	provisionDur     time.Duration
	hasCodeExecDur   bool
	codeExecDur      time.Duration
	hasCleanupDur    bool
	cleanupDur       time.Duration
	cleanupSucceeded bool
	cleanupErr       error
}

func (o *taskObserver) wrapClaimFactory(base sandbox.ClaimFactory) sandbox.ClaimFactory {
	return func(ctx context.Context) (sandbox.ClaimedSandbox, error) {
		start := time.Now()
		sb, err := base(ctx)
		elapsed := time.Since(start)

		o.mu.Lock()
		o.hasProvisionDur = true
		o.provisionDur += elapsed
		provDur := o.provisionDur
		o.mu.Unlock()

		if err != nil {
			return nil, err
		}

		if o.onUpdate != nil {
			snap := o.baseTask
			snap.FinalStatus = "executing"
			snap.ClaimName = sb.ClaimName()
			snap.SandboxName = sb.SandboxName()
			snap.ProvisioningDurationMs = durationMsPtr(provDur)
			if mp, ok := sb.(sandbox.MetadataProvider); ok {
				meta := mp.ClaimMetadata()
				if meta.LaunchType != "" {
					snap.LaunchType = meta.LaunchType
				}
				if meta.WarmPoolName != "" {
					snap.WarmPoolName = meta.WarmPoolName
				}
				snap.PodName = meta.PodName
				snap.PodIP = meta.PodIP
				snap.NodeName = meta.NodeName
				if !meta.ClaimRequestedAt.IsZero() {
					t := meta.ClaimRequestedAt
					snap.ClaimRequestedAt = &t
				}
				snap.ClaimCreatedAt = meta.ClaimCreatedAt
				snap.PodScheduledAt = meta.PodScheduledAt
				snap.ContainerReadyAt = meta.ContainerReadyAt
				snap.SandboxReadyAt = meta.SandboxReadyAt
				if !meta.ClaimFulfilledAt.IsZero() {
					t := meta.ClaimFulfilledAt
					snap.ClaimFulfilledAt = &t
				}
			}
			o.onUpdate(snap)
		}

		return &observedClaimedSandbox{
			base: sb,
			obs:  o,
		}, nil
	}
}

func (o *taskObserver) wrapExecutor(base execution.Executor) execution.Executor {
	return &observedExecutor{
		base: base,
		obs:  o,
	}
}

func (o *taskObserver) populateTaskResult(res *TaskResult) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.attempts > 0 {
		res.OriginalAttempts = 1
		if o.attempts > 1 {
			res.RetryAttempts = o.attempts - 1
		}
	}
	res.GeneratedSource = o.generatedSource
	res.Stdout = o.lastResult.Stdout
	res.Stderr = o.lastResult.Stderr
	if o.attempts > 0 {
		res.ExitCode = o.lastResult.ExitCode
	}
	res.Stage = string(o.lastResult.Stage)
	res.ClaimName = o.lastResult.ClaimName
	res.SandboxName = o.lastResult.SandboxName
	if o.lastResult.LaunchType != "" {
		res.LaunchType = o.lastResult.LaunchType
	} else if res.SandboxName != "" && res.ClaimName != "" {
		if res.SandboxName == res.ClaimName {
			res.LaunchType = "cold"
		} else {
			res.LaunchType = "warm"
		}
	}
	if o.lastResult.WarmPoolName != "" {
		res.WarmPoolName = o.lastResult.WarmPoolName
	}
	res.PodName = o.lastResult.PodName
	res.PodIP = o.lastResult.PodIP
	res.NodeName = o.lastResult.NodeName
	res.ClaimRequestedAt = o.lastResult.ClaimRequestedAt
	res.ClaimCreatedAt = o.lastResult.ClaimCreatedAt
	res.PodScheduledAt = o.lastResult.PodScheduledAt
	res.ContainerReadyAt = o.lastResult.ContainerReadyAt
	res.SandboxReadyAt = o.lastResult.SandboxReadyAt
	res.ClaimFulfilledAt = o.lastResult.ClaimFulfilledAt
	res.ExecStartedAt = o.lastResult.ExecStartedAt
	res.ExecCompletedAt = o.lastResult.ExecCompletedAt
	res.CleanupCompletedAt = o.lastResult.CleanupCompletedAt

	if res.LaunchType == "cold" {
		if res.ClaimCreatedAt != nil && res.PodScheduledAt != nil {
			d := res.PodScheduledAt.Sub(*res.ClaimCreatedAt)
			if d >= 0 {
				res.PodScheduleDurationMs = durationMsPtr(d)
			}
		}
		if res.PodScheduledAt != nil && res.ContainerReadyAt != nil {
			d := res.ContainerReadyAt.Sub(*res.PodScheduledAt)
			if d >= 0 {
				res.ContainerInitDurationMs = durationMsPtr(d)
			}
		}
	}

	res.CleanupSucceeded = o.cleanupSucceeded
	if o.cleanupErr != nil {
		res.IsCleanupFailure = true
	}

	if o.hasSandboxTotal {
		res.SandboxTotalDurationMs = durationMsPtr(o.sandboxTotalDur)
	}
	if o.hasProvisionDur {
		res.ProvisioningDurationMs = durationMsPtr(o.provisionDur)
	}
	if o.hasCodeExecDur {
		res.CodeExecutionDurationMs = durationMsPtr(o.codeExecDur)
	}
	if o.hasCleanupDur {
		res.CleanupDurationMs = durationMsPtr(o.cleanupDur)
	}

	if o.lastExecErr != nil {
		res.ErrorCategory = string(execution.CategoryOf(o.lastExecErr))
		res.ErrorMessage = o.lastExecErr.Error()
	}
}

type observedClaimedSandbox struct {
	base sandbox.ClaimedSandbox
	obs  *taskObserver
}

func (s *observedClaimedSandbox) ClaimMetadata() sandbox.ClaimMetadata {
	if mp, ok := s.base.(sandbox.MetadataProvider); ok {
		return mp.ClaimMetadata()
	}
	return sandbox.ClaimMetadata{}
}

func (s *observedClaimedSandbox) ClaimName() string {
	return s.base.ClaimName()
}

func (s *observedClaimedSandbox) SandboxName() string {
	return s.base.SandboxName()
}

func (s *observedClaimedSandbox) Write(ctx context.Context, path string, content []byte, opts ...k8ssandbox.CallOption) error {
	start := time.Now()
	err := s.base.Write(ctx, path, content, opts...)
	elapsed := time.Since(start)

	s.obs.mu.Lock()
	s.obs.hasCodeExecDur = true
	s.obs.codeExecDur += elapsed
	s.obs.mu.Unlock()
	return err
}

func (s *observedClaimedSandbox) Run(ctx context.Context, command string, opts ...k8ssandbox.CallOption) (*k8ssandbox.ExecutionResult, error) {
	start := time.Now()
	res, err := s.base.Run(ctx, command, opts...)
	elapsed := time.Since(start)

	s.obs.mu.Lock()
	s.obs.hasCodeExecDur = true
	s.obs.codeExecDur += elapsed
	s.obs.mu.Unlock()
	return res, err
}

func (s *observedClaimedSandbox) Close(ctx context.Context) error {
	start := time.Now()
	err := s.base.Close(ctx)
	elapsed := time.Since(start)

	s.obs.mu.Lock()
	s.obs.hasCleanupDur = true
	s.obs.cleanupDur += elapsed
	s.obs.cleanupErr = err
	s.obs.cleanupSucceeded = (err == nil)
	s.obs.mu.Unlock()
	return err
}

type observedExecutor struct {
	base execution.Executor
	obs  *taskObserver
}

func (e *observedExecutor) Execute(ctx context.Context, req execution.Request) (execution.Result, error) {
	if e.obs.sandboxTracker != nil {
		e.obs.sandboxTracker.enter()
		defer e.obs.sandboxTracker.leave()
	}

	start := time.Now()
	res, err := e.base.Execute(ctx, req)
	elapsed := time.Since(start)

	e.obs.mu.Lock()
	e.obs.attempts++
	e.obs.generatedSource = req.Source
	e.obs.lastResult = res
	e.obs.lastExecErr = err
	e.obs.hasSandboxTotal = true
	e.obs.sandboxTotalDur += elapsed
	e.obs.mu.Unlock()

	return res, err
}

func (e *observedExecutor) Close() error {
	return e.base.Close()
}
