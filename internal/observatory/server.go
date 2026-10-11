package observatory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/loadtest"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
	"google.golang.org/adk/v2/model"
)

var AllowedAgentCounts = []int{1, 2, 5, 10, 25, 50, 100}

// ServerOptions bundles the dependencies required to construct an Observatory HTTP server.
type ServerOptions struct {
	Config       config.Config
	Inspector    *ClusterInspector
	Store        *Store
	ClaimFactory sandbox.ClaimFactory
	LLM          model.LLM
	Policy       execution.Policy
	Recorder     *metrics.Recorder
	Logger       *slog.Logger
	StaticFS     fs.FS
	StaticDir    string
}

// Server serves the Agent Sandbox Observatory REST API, Server-Sent Events (SSE) stream, and SPA frontend.
type Server struct {
	cfg          config.Config
	inspector    *ClusterInspector
	store        *Store
	claimFactory sandbox.ClaimFactory
	llm          model.LLM
	policy       execution.Policy
	recorder     *metrics.Recorder
	logger       *slog.Logger
	staticFS     fs.FS
	staticDir    string

	mu            sync.RWMutex
	activeRun     *BenchmarkRun
	activeCancel  context.CancelFunc
	lastCluster   ClusterOverview
	recentEvents  []BenchmarkEvent
	subSeq        atomic.Int64
	subscribersMu sync.Mutex
	subscribers   map[int64]chan StreamEnvelope
}

// NewServer constructs an Observatory Server and starts its background cluster/SSE ticker.
func NewServer(ctx context.Context, opts ServerOptions) (*Server, error) {
	if opts.Inspector == nil {
		return nil, errors.New("inspector must not be nil")
	}
	if opts.Store == nil {
		st, err := NewStore(opts.Config.BenchmarkStorePath)
		if err != nil {
			return nil, err
		}
		opts.Store = st
	}
	if opts.Recorder == nil {
		opts.Recorder = metrics.NewRecorder(nil)
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.StaticFS == nil && opts.StaticDir == "" {
		opts.StaticFS = DefaultStaticFS()
	}

	s := &Server{
		cfg:          opts.Config,
		inspector:    opts.Inspector,
		store:        opts.Store,
		claimFactory: opts.ClaimFactory,
		llm:          opts.LLM,
		policy:       opts.Policy,
		recorder:     opts.Recorder,
		logger:       opts.Logger,
		staticFS:     opts.StaticFS,
		staticDir:    opts.StaticDir,
		subscribers:  make(map[int64]chan StreamEnvelope),
	}

	// Capture initial cluster snapshot synchronously so immediate GET /api/v1/cluster/overview requests succeed fast.
	s.refreshCluster(ctx)
	go s.backgroundLoop(ctx)

	return s, nil
}

// Handler returns the root http.Handler for the Observatory server.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Health & Prometheus metrics
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.Handle("GET /metrics", s.recorder.Handler())

	// Cluster & Sandbox inventory endpoints
	mux.HandleFunc("GET /api/v1/cluster/overview", s.handleClusterOverview)
	mux.HandleFunc("GET /api/v1/sandboxes", s.handleListSandboxes)
	mux.HandleFunc("GET /api/v1/sandboxes/{name}", s.handleGetSandboxDetail)
	mux.HandleFunc("POST /api/v1/warmpool/scale", s.handleScaleWarmPool)

	// Benchmark management & comparison endpoints
	mux.HandleFunc("GET /api/v1/benchmarks", s.handleListBenchmarks)
	mux.HandleFunc("POST /api/v1/benchmarks", s.handleStartBenchmark)
	mux.HandleFunc("GET /api/v1/benchmarks/compare", s.handleCompareBenchmarks)
	mux.HandleFunc("GET /api/v1/benchmarks/{id}", s.handleGetBenchmark)
	mux.HandleFunc("POST /api/v1/benchmarks/{id}/cancel", s.handleCancelBenchmark)

	// Live SSE stream endpoints (~1s updates + instant lifecycle events)
	mux.HandleFunc("GET /api/v1/stream", s.handleSSEStream)
	mux.HandleFunc("GET /api/v1/events", s.handleListEvents)

	// SPA Frontend fallback
	mux.HandleFunc("/", s.handleSPA)

	return corsMiddleware(mux)
}

func (s *Server) backgroundLoop(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	tickCount := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tickCount++
			s.mu.RLock()
			hasActive := s.activeRun != nil && s.activeRun.Status == "running"
			hasSubs := s.subscriberCount() > 0
			s.mu.RUnlock()

			// Refresh every 1s during active benchmark runs or when UI subscribers are connected (every 2s when idle).
			if hasActive || (hasSubs && tickCount%2 == 0) || tickCount%5 == 0 {
				s.refreshCluster(ctx)
			}

			if hasActive {
				s.recordActiveTimelineSample()
			}

			if hasSubs {
				s.mu.RLock()
				clusterCopy := s.lastCluster
				var activeCopy *BenchmarkRun
				if s.activeRun != nil {
					activeCopy = cloneBenchmarkRun(s.activeRun)
				}
				s.mu.RUnlock()

				s.broadcast(StreamEnvelope{
					Type:      "snapshot",
					Timestamp: time.Now().UTC(),
					Cluster:   &clusterCopy,
					ActiveRun: activeCopy,
				})
			}
		}
	}
}

// HasActiveRun reports whether a benchmark run is currently in progress.
func (s *Server) HasActiveRun() bool {
	if s == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeRun != nil && s.activeRun.Status == "running"
}

func (s *Server) refreshCluster(ctx context.Context) ClusterOverview {
	s.mu.RLock()
	activeID := ""
	if s.activeRun != nil && s.activeRun.Status == "running" {
		activeID = s.activeRun.ID
	}
	s.mu.RUnlock()

	snap := s.inspector.Inspect(ctx, activeID)
	s.mu.Lock()
	s.lastCluster = snap
	s.mu.Unlock()
	return snap
}

func (s *Server) recordActiveTimelineSample() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.activeRun == nil || s.activeRun.Status != "running" {
		return
	}
	now := time.Now().UTC()
	elapsedSec := roundOneDecimal(now.Sub(s.activeRun.StartedAt).Seconds())
	s.activeRun.ElapsedMs = math.Round(now.Sub(s.activeRun.StartedAt).Seconds()*1000*10) / 10
	if elapsedSec > 0 && s.activeRun.Counters.Succeeded > 0 {
		s.activeRun.ThroughputTasksPerSec = math.Round((float64(s.activeRun.Counters.Succeeded)/elapsedSec)*100) / 100
	}

	sample := TimelineSample{
		Timestamp:    now,
		ElapsedSec:   elapsedSec,
		Queued:       s.activeRun.Counters.Queued,
		Provisioning: s.activeRun.Counters.Provisioning,
		Executing:    s.activeRun.Counters.Executing,
		Completed:    s.activeRun.Counters.Completed,
		Failed:       s.activeRun.Counters.Failed,
		WarmIdle:     s.lastCluster.SandboxSummary.WarmIdle,
		ClaimedWarm:  s.lastCluster.SandboxSummary.ClaimedWarm,
		ClaimedCold:  s.lastCluster.SandboxSummary.ClaimedCold,
		Replenishing: s.lastCluster.SandboxSummary.Replenishing,
	}
	if len(s.activeRun.Timeline) < 600 {
		s.activeRun.Timeline = append(s.activeRun.Timeline, sample)
	}
}

func (s *Server) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "ok",
		"service": "agent-sandbox-observatory",
	})
}

func (s *Server) handleClusterOverview(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("refresh") == "true" {
		snap := s.refreshCluster(r.Context())
		writeJSON(w, http.StatusOK, snap)
		return
	}
	s.mu.RLock()
	snap := s.lastCluster
	s.mu.RUnlock()
	if snap.CapturedAt.IsZero() || time.Since(snap.CapturedAt) > 3*time.Second {
		snap = s.refreshCluster(r.Context())
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Server) handleListSandboxes(w http.ResponseWriter, r *http.Request) {
	snap := s.refreshCluster(r.Context())
	stateFilter := strings.TrimSpace(r.URL.Query().Get("state"))
	launchFilter := strings.TrimSpace(r.URL.Query().Get("launch_type"))

	var filtered []SandboxResourceItem
	for _, sb := range snap.Sandboxes {
		if stateFilter != "" && stateFilter != "all" && sb.LifecycleState != stateFilter {
			continue
		}
		if launchFilter != "" && launchFilter != "all" && sb.LaunchType != launchFilter {
			continue
		}
		filtered = append(filtered, sb)
	}
	if filtered == nil {
		filtered = []SandboxResourceItem{}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"summary":    snap.SandboxSummary,
		"warm_pools": snap.WarmPools,
		"templates":  snap.Templates,
		"sandboxes":  filtered,
		"claims":     snap.Claims,
		"pods":       snap.Pods,
	})
}

func (s *Server) handleGetSandboxDetail(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimSpace(r.PathValue("name"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "resource name is required")
		return
	}
	snap := s.refreshCluster(r.Context())
	ns := snap.Namespace

	resp := SandboxDetailResponse{
		Name:      name,
		Namespace: ns,
		Events:    []KubeEventItem{},
		KubectlCommands: []string{
			fmt.Sprintf("kubectl -n %s get sandbox,sandboxclaim,pod -o wide | grep %s", ns, name),
			fmt.Sprintf("kubectl -n %s describe sandbox %s", ns, name),
			fmt.Sprintf("kubectl -n %s get events --field-selector involvedObject.name=%s", ns, name),
		},
	}

	for i := range snap.Sandboxes {
		if snap.Sandboxes[i].Name == name {
			sb := snap.Sandboxes[i]
			resp.Found = true
			resp.ResourceKind = "Sandbox"
			resp.Sandbox = &sb
			break
		}
	}
	for i := range snap.Claims {
		cl := snap.Claims[i]
		if cl.Name == name || (resp.Sandbox != nil && cl.Name == resp.Sandbox.ClaimName) || cl.SandboxName == name {
			resp.Found = true
			if resp.ResourceKind == "" {
				resp.ResourceKind = "SandboxClaim"
			}
			resp.Claim = &cl
			break
		}
	}
	if resp.Sandbox == nil && resp.Claim != nil && resp.Claim.SandboxName != "" {
		for i := range snap.Sandboxes {
			if snap.Sandboxes[i].Name == resp.Claim.SandboxName {
				sb := snap.Sandboxes[i]
				resp.Sandbox = &sb
				break
			}
		}
	}
	targetPod := name
	if resp.Sandbox != nil && resp.Sandbox.PodName != "" {
		targetPod = resp.Sandbox.PodName
	}
	for i := range snap.Pods {
		if snap.Pods[i].Name == targetPod || snap.Pods[i].Name == name {
			p := snap.Pods[i]
			resp.Found = true
			if resp.ResourceKind == "" {
				resp.ResourceKind = "Pod"
			}
			resp.Pod = &p
			break
		}
	}

	// Correlate events for Sandbox, Claim, or Pod
	matchNames := map[string]bool{name: true, targetPod: true}
	if resp.Sandbox != nil {
		matchNames[resp.Sandbox.Name] = true
	}
	if resp.Claim != nil {
		matchNames[resp.Claim.Name] = true
	}
	for _, ev := range snap.RecentEvents {
		if matchNames[ev.ObjectName] {
			resp.Events = append(resp.Events, ev)
		}
	}

	// Correlate benchmark task from active or stored runs
	resp.AssociatedTask = s.findTaskForResource(name, resp.Sandbox, resp.Claim)
	if resp.AssociatedTask != nil && !resp.Found {
		// Even after claim cleanup deleted the ephemeral K8s objects, return the historical task record!
		resp.Found = true
		resp.ResourceKind = "HistoricalSandboxTask"
	}

	if !resp.Found {
		writeError(w, http.StatusNotFound, fmt.Sprintf("resource %q not found in namespace %q", name, ns))
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) findTaskForResource(name string, sb *SandboxResourceItem, cl *ClaimResourceItem) *loadtest.TaskResult {
	checkTasks := func(tasks []loadtest.TaskResult) *loadtest.TaskResult {
		for i := range tasks {
			t := tasks[i]
			if t.SandboxName == name || t.ClaimName == name || t.PodName == name || t.TaskID == name {
				return &t
			}
			if sb != nil && (t.SandboxName == sb.Name || (sb.ClaimName != "" && t.ClaimName == sb.ClaimName)) {
				return &t
			}
			if cl != nil && (t.ClaimName == cl.Name || (cl.SandboxName != "" && t.SandboxName == cl.SandboxName)) {
				return &t
			}
		}
		return nil
	}

	s.mu.RLock()
	if s.activeRun != nil {
		if found := checkTasks(s.activeRun.Tasks); found != nil {
			s.mu.RUnlock()
			return found
		}
	}
	s.mu.RUnlock()

	for _, run := range s.store.List() {
		if found := checkTasks(run.Tasks); found != nil {
			return found
		}
	}
	return nil
}

func (s *Server) handleScaleWarmPool(w http.ResponseWriter, r *http.Request) {
	var req struct {
		PoolName string `json:"pool_name"`
		Replicas int    `json:"replicas"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON body: %v", err))
		return
	}
	info, err := s.inspector.ScaleWarmPool(r.Context(), req.PoolName, req.Replicas)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	ev := BenchmarkEvent{
		Timestamp: time.Now().UTC(),
		Level:     "info",
		Phase:     "scale",
		Message:   fmt.Sprintf("Scaled SandboxWarmPool %s target replicas to %d", info.Name, info.Desired),
	}
	s.appendEvent(ev)
	snap := s.refreshCluster(r.Context())
	writeJSON(w, http.StatusOK, map[string]any{
		"warm_pool": info,
		"cluster":   snap,
	})
}

func (s *Server) handleListBenchmarks(w http.ResponseWriter, _ *http.Request) {
	runs := s.store.List()
	s.mu.RLock()
	var active *BenchmarkRun
	if s.activeRun != nil && s.activeRun.Status == "running" {
		active = cloneBenchmarkRun(s.activeRun)
	}
	s.mu.RUnlock()

	if active != nil {
		replaced := false
		for i := range runs {
			if runs[i].ID == active.ID {
				runs[i] = active
				replaced = true
				break
			}
		}
		if !replaced {
			runs = append([]*BenchmarkRun{active}, runs...)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"active_run": active,
		"runs":       runs,
	})
}

func (s *Server) handleGetBenchmark(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	s.mu.RLock()
	if s.activeRun != nil && s.activeRun.ID == id {
		active := cloneBenchmarkRun(s.activeRun)
		s.mu.RUnlock()
		writeJSON(w, http.StatusOK, active)
		return
	}
	s.mu.RUnlock()

	run, ok := s.store.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("benchmark run %q not found", id))
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *Server) handleCompareBenchmarks(w http.ResponseWriter, r *http.Request) {
	leftID := strings.TrimSpace(r.URL.Query().Get("left"))
	rightID := strings.TrimSpace(r.URL.Query().Get("right"))
	if leftID == "" || rightID == "" {
		writeError(w, http.StatusBadRequest, "both left and right run IDs are required")
		return
	}
	left, okL := s.store.Get(leftID)
	right, okR := s.store.Get(rightID)
	if !okL || !okR {
		writeError(w, http.StatusNotFound, "one or both benchmark runs were not found")
		return
	}

	var provSpeedup, e2eSpeedup, successRateDeltaPct float64
	if left.Report != nil && right.Report != nil {
		successRateDeltaPct = math.Round((right.Report.SuccessRatePct-left.Report.SuccessRatePct)*100) / 100
		if left.Report.ProvisioningLatency.P50Ms > 0 && right.Report.ProvisioningLatency.P50Ms > 0 {
			provSpeedup = math.Round((left.Report.ProvisioningLatency.P50Ms/right.Report.ProvisioningLatency.P50Ms)*100) / 100
		}
		if left.Report.EndToEndLatencySuccess.P50Ms > 0 && right.Report.EndToEndLatencySuccess.P50Ms > 0 {
			e2eSpeedup = math.Round((left.Report.EndToEndLatencySuccess.P50Ms/right.Report.EndToEndLatencySuccess.P50Ms)*100) / 100
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"left":                   left,
		"right":                  right,
		"success_rate_delta_pct": successRateDeltaPct,
		"provisioning_speedup_x": provSpeedup,
		"e2e_p50_speedup_x":      e2eSpeedup,
	})
}

// ValidateBenchmarkRequest validates user-supplied benchmark controls against safe operational limits.
func ValidateBenchmarkRequest(req *BenchmarkRequest) error {
	if !slices.Contains(AllowedAgentCounts, req.RequestedAgents) {
		return fmt.Errorf("requested_agents must be one of %v, got %d", AllowedAgentCounts, req.RequestedAgents)
	}
	if req.Concurrency <= 0 {
		req.Concurrency = min(req.RequestedAgents, 10)
	}
	if req.Concurrency < 1 || req.Concurrency > 50 {
		return fmt.Errorf("concurrency must be between 1 and 50, got %d", req.Concurrency)
	}
	if req.Concurrency > req.RequestedAgents {
		req.Concurrency = req.RequestedAgents
	}
	if req.Strategy == "" {
		req.Strategy = loadtest.StrategyWarmPool
	}
	switch req.Strategy {
	case loadtest.StrategyWarmPool, loadtest.StrategyColdStart, loadtest.StrategyMixed:
	default:
		return fmt.Errorf("strategy must be warm-pool, cold-start, or mixed (got %q)", req.Strategy)
	}
	if req.Mode == "" {
		req.Mode = loadtest.ModeSandboxOnly
	}
	switch req.Mode {
	case loadtest.ModeSandboxOnly, loadtest.ModeEndToEnd:
	default:
		return fmt.Errorf("mode must be sandbox-only or end-to-end (got %q)", req.Mode)
	}
	if req.WarmPoolTarget != nil {
		if *req.WarmPoolTarget < 0 || *req.WarmPoolTarget > MaxWarmPoolReplicas {
			return fmt.Errorf("warm_pool_target must be between 0 and %d", MaxWarmPoolReplicas)
		}
	}
	if req.ReadyTimeoutSec <= 0 {
		req.ReadyTimeoutSec = 120
	}
	if req.ReadyTimeoutSec < 5 || req.ReadyTimeoutSec > 300 {
		return fmt.Errorf("ready_timeout_sec must be between 5 and 300 seconds, got %d", req.ReadyTimeoutSec)
	}
	if req.ExecTimeoutSec <= 0 {
		req.ExecTimeoutSec = 30
	}
	if req.ExecTimeoutSec < 5 || req.ExecTimeoutSec > 60 {
		return fmt.Errorf("exec_timeout_sec must be between 5 and 60 seconds, got %d", req.ExecTimeoutSec)
	}
	if req.StaggerMs < 0 || req.StaggerMs > 5000 {
		return fmt.Errorf("stagger_ms must be between 0 and 5000 ms, got %d", req.StaggerMs)
	}
	return nil
}

func (s *Server) handleStartBenchmark(w http.ResponseWriter, r *http.Request) {
	var req BenchmarkRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("invalid JSON request: %v", err))
		return
	}
	if err := ValidateBenchmarkRequest(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.claimFactory == nil {
		writeError(w, http.StatusServiceUnavailable, "sandbox ClaimFactory is not initialized; check cluster connectivity")
		return
	}
	if req.Mode == loadtest.ModeEndToEnd && s.llm == nil {
		writeError(w, http.StatusBadRequest, "Vertex AI Gemini LLM is not configured; use sandbox-only mode or configure GOOGLE_CLOUD_PROJECT")
		return
	}

	s.mu.Lock()
	if s.activeRun != nil && s.activeRun.Status == "running" {
		activeID := s.activeRun.ID
		s.mu.Unlock()
		writeError(w, http.StatusConflict, fmt.Sprintf("another benchmark run (%s) is currently in progress; wait for completion or cancel it first", activeID))
		return
	}

	now := time.Now().UTC()
	runID := fmt.Sprintf("run-%s-%da-c%d", now.Format("150405"), req.RequestedAgents, req.Concurrency)
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = fmt.Sprintf("%d Agents • %s • Concurrency %d (%s)", req.RequestedAgents, req.Strategy, req.Concurrency, req.Mode)
	}

	wpTarget := 5
	for _, wp := range s.lastCluster.WarmPools {
		if wp.Name == s.cfg.WarmPoolName {
			wpTarget = wp.Desired
			break
		}
	}
	if req.WarmPoolTarget != nil {
		wpTarget = *req.WarmPoolTarget
	}

	initialTasks := make([]loadtest.TaskResult, req.RequestedAgents)
	for i := range req.RequestedAgents {
		tid := loadtest.FormatTaskID(req.RequestedAgents, i+1)
		if req.RequestedAgents == req.Concurrency {
			tid = loadtest.FormatTaskID(req.Concurrency, i+1)
		}
		initialTasks[i] = loadtest.TaskResult{
			RunID:            runID,
			TaskID:           tid,
			StageConcurrency: req.Concurrency,
			TaskIndex:        i + 1,
			Mode:             req.Mode,
			Strategy:         req.Strategy,
			ExpectedMessage:  loadtest.ExpectedTaskMessage(tid),
			AcceptedAt:       now,
			QueuedAt:         now,
			FinalStatus:      "queued",
			ExitCode:         -1,
		}
	}

	run := &BenchmarkRun{
		ID:              runID,
		Title:           title,
		Source:          "observatory-ui",
		Status:          "running",
		Strategy:        req.Strategy,
		Mode:            req.Mode,
		RequestedAgents: req.RequestedAgents,
		Concurrency:     req.Concurrency,
		WarmPoolTarget:  wpTarget,
		ReadyTimeoutSec: req.ReadyTimeoutSec,
		ExecTimeoutSec:  req.ExecTimeoutSec,
		StaggerMs:       req.StaggerMs,
		AcceptedAt:      now,
		StartedAt:       now,
		Counters: LiveCounters{
			Requested: req.RequestedAgents,
			Queued:    req.RequestedAgents,
		},
		Tasks:    initialTasks,
		Timeline: []TimelineSample{},
		Events:   []BenchmarkEvent{},
	}

	runCtx, cancel := context.WithCancel(context.Background())
	s.activeRun = run
	s.activeCancel = cancel
	runCopy := cloneBenchmarkRun(run)
	s.mu.Unlock()

	_ = s.store.Upsert(runCopy)

	startEv := BenchmarkEvent{
		Timestamp: now,
		RunID:     runID,
		Level:     "info",
		Phase:     "run",
		Message:   fmt.Sprintf("Started benchmark %s: %d agents, concurrency=%d, strategy=%s, mode=%s", runID, req.RequestedAgents, req.Concurrency, req.Strategy, req.Mode),
	}
	s.appendRunEvent(runID, startEv)

	go s.executeBenchmarkRun(runCtx, req, runID)

	writeJSON(w, http.StatusAccepted, runCopy)
}

func (s *Server) executeBenchmarkRun(ctx context.Context, req BenchmarkRequest, runID string) {
	if req.WarmPoolTarget != nil {
		if _, err := s.inspector.ScaleWarmPool(ctx, s.cfg.WarmPoolName, *req.WarmPoolTarget); err != nil {
			s.logger.Warn("failed to scale warm pool before benchmark", slog.String("error", err.Error()))
		}
	}

	preCluster := s.refreshCluster(ctx)
	preSnap := toClusterSnapshot(preCluster)

	readyTimeout := time.Duration(req.ReadyTimeoutSec) * time.Second
	execTimeout := time.Duration(req.ExecTimeoutSec) * time.Second
	taskTimeout := readyTimeout + execTimeout + 30*time.Second

	stageCfg := loadtest.StageConfig{
		RunID:        runID,
		StageNumber:  1,
		Concurrency:  req.Concurrency,
		TaskCount:    req.RequestedAgents,
		TaskTimeout:  taskTimeout,
		ReadyTimeout: readyTimeout,
		ExecTimeout:  execTimeout,
		Stagger:      time.Duration(req.StaggerMs) * time.Millisecond,
		Mode:         req.Mode,
		Strategy:     req.Strategy,
		WarmPoolName: s.cfg.WarmPoolName,
		ColdPoolName: s.cfg.ColdPoolName,
		MaxRetries:   1,
		OnTaskUpdate: func(tr loadtest.TaskResult) {
			s.onTaskProgress(runID, tr)
		},
	}

	tasks, maxIF, maxModelIF, maxSandboxIF, startedAt, completedAt, _ := loadtest.RunStage(ctx, stageCfg, loadtest.Dependencies{
		LLM:            s.llm,
		ClaimFactory:   s.claimFactory,
		Policy:         s.policy,
		CleanupTimeout: s.cfg.CleanupTimeout,
		Recorder:       s.recorder,
		Logger:         s.logger,
	})

	postCluster := s.refreshCluster(context.Background())
	postSnap := toClusterSnapshot(postCluster)

	rep := loadtest.AggregateStage(stageCfg, startedAt, completedAt, maxIF, maxModelIF, maxSandboxIF, tasks, preSnap, postSnap, nil)
	rep.WarmPoolTarget = preCluster.SandboxSummary.WarmIdle
	for _, wp := range preCluster.WarmPools {
		if wp.Name == s.cfg.WarmPoolName {
			rep.WarmPoolTarget = wp.Desired
			break
		}
	}

	s.mu.Lock()
	var finishedRun *BenchmarkRun
	if s.activeRun != nil && s.activeRun.ID == runID {
		s.activeRun.Tasks = tasks
		s.activeRun.Report = &rep
		s.activeRun.CompletedAt = &completedAt
		s.activeRun.ElapsedMs = rep.WallClockMs
		if rep.WallClockMs > 0 {
			s.activeRun.ThroughputTasksPerSec = math.Round((float64(rep.SuccessfulTasks)/(rep.WallClockMs/1000.0))*100) / 100
		}
		recomputeCountersLocked(s.activeRun)

		if ctx.Err() != nil {
			s.activeRun.Status = "canceled"
		} else if rep.FailedTasks > 0 && rep.SuccessfulTasks == 0 {
			s.activeRun.Status = "failed"
		} else {
			s.activeRun.Status = "completed"
		}
		finishedRun = cloneBenchmarkRun(s.activeRun)
		s.activeCancel = nil
	}
	s.mu.Unlock()

	if finishedRun != nil {
		_ = s.store.Upsert(finishedRun)
		s.recorder.RecordBenchmarkRun(string(finishedRun.Strategy), finishedRun.Status)
		level := "success"
		if finishedRun.Status != "completed" || rep.FailedTasks > 0 {
			level = "warn"
		}
		doneEv := BenchmarkEvent{
			Timestamp:  time.Now().UTC(),
			RunID:      runID,
			Level:      level,
			Phase:      "run",
			DurationMs: rep.WallClockMs,
			Message: fmt.Sprintf("Benchmark %s %s: %d/%d succeeded (%.1f%%) in %.1fs (warm=%d, cold=%d, p50=%.0fms)",
				runID, finishedRun.Status, rep.SuccessfulTasks, rep.Requested, rep.SuccessRatePct,
				rep.WallClockMs/1000.0, rep.WarmTasks, rep.ColdTasks, rep.EndToEndLatencyAll.P50Ms),
		}
		s.appendRunEvent(runID, doneEv)
		s.broadcast(StreamEnvelope{
			Type:      "run_update",
			Timestamp: time.Now().UTC(),
			Cluster:   &postCluster,
			ActiveRun: finishedRun,
		})
	}
}

func (s *Server) onTaskProgress(runID string, tr loadtest.TaskResult) {
	var emitEv *BenchmarkEvent
	var snapRun *BenchmarkRun

	s.mu.Lock()
	if s.activeRun != nil && s.activeRun.ID == runID {
		idx := tr.TaskIndex - 1
		if idx >= 0 && idx < len(s.activeRun.Tasks) {
			prevStatus := s.activeRun.Tasks[idx].FinalStatus
			s.activeRun.Tasks[idx] = tr
			recomputeCountersLocked(s.activeRun)
			now := time.Now().UTC()
			s.activeRun.ElapsedMs = math.Round(now.Sub(s.activeRun.StartedAt).Seconds()*1000*10) / 10
			if s.activeRun.ElapsedMs > 0 && s.activeRun.Counters.Succeeded > 0 {
				s.activeRun.ThroughputTasksPerSec = math.Round((float64(s.activeRun.Counters.Succeeded)/(s.activeRun.ElapsedMs/1000.0))*100) / 100
			}

			if prevStatus != tr.FinalStatus {
				switch tr.FinalStatus {
				case "executing":
					provMs := 0.0
					if tr.ProvisioningDurationMs != nil {
						provMs = *tr.ProvisioningDurationMs
					}
					emitEv = &BenchmarkEvent{
						Timestamp:  now,
						RunID:      runID,
						TaskID:     tr.TaskID,
						Level:      "info",
						Phase:      "provision",
						LaunchType: tr.LaunchType,
						Sandbox:    tr.SandboxName,
						Claim:      tr.ClaimName,
						DurationMs: provMs,
						Message:    fmt.Sprintf("Task %s claimed %s sandbox %s in %.0fms", tr.TaskID, tr.LaunchType, tr.SandboxName, provMs),
					}
				case "success":
					emitEv = &BenchmarkEvent{
						Timestamp:  now,
						RunID:      runID,
						TaskID:     tr.TaskID,
						Level:      "success",
						Phase:      "execute",
						LaunchType: tr.LaunchType,
						Sandbox:    tr.SandboxName,
						Claim:      tr.ClaimName,
						DurationMs: tr.EndToEndDurationMs,
						Message:    fmt.Sprintf("Task %s completed on %s (%s) in %.0fms", tr.TaskID, tr.SandboxName, tr.LaunchType, tr.EndToEndDurationMs),
					}
				case "failed", "nonzero_exit", "unexpected_stdout", "cleanup_failed", "error":
					emitEv = &BenchmarkEvent{
						Timestamp:  now,
						RunID:      runID,
						TaskID:     tr.TaskID,
						Level:      "error",
						Phase:      "execute",
						LaunchType: tr.LaunchType,
						Sandbox:    tr.SandboxName,
						Claim:      tr.ClaimName,
						DurationMs: tr.EndToEndDurationMs,
						Message:    fmt.Sprintf("Task %s failed (%s): %s", tr.TaskID, tr.FinalStatus, tr.FailureReason),
					}
				}
			}
			if emitEv != nil && len(s.activeRun.Events) < 250 {
				s.activeRun.Events = append(s.activeRun.Events, *emitEv)
			}
			snapRun = cloneBenchmarkRun(s.activeRun)
		}
	}
	s.mu.Unlock()

	if emitEv != nil {
		s.appendEvent(*emitEv)
	}
	if snapRun != nil {
		s.broadcast(StreamEnvelope{
			Type:      "run_update",
			Timestamp: time.Now().UTC(),
			ActiveRun: snapRun,
			Event:     emitEv,
		})
	}
}

func recomputeCountersLocked(run *BenchmarkRun) {
	var c LiveCounters
	c.Requested = len(run.Tasks)
	for _, t := range run.Tasks {
		switch t.FinalStatus {
		case "queued", "":
			c.Queued++
		case "provisioning":
			c.Started++
			c.Provisioning++
			c.Running++
		case "executing":
			c.Started++
			c.Executing++
			c.Running++
			switch t.LaunchType {
			case "warm":
				c.WarmClaimed++
			case "cold":
				c.ColdClaimed++
			}
		case "success":
			c.Started++
			c.Completed++
			c.Succeeded++
			switch t.LaunchType {
			case "warm":
				c.WarmClaimed++
			case "cold":
				c.ColdClaimed++
			}
		case "canceled":
			c.Completed++
			c.Failed++
			c.Canceled++
		default:
			c.Started++
			c.Completed++
			c.Failed++
			if t.LaunchType == "warm" && t.SandboxName != "" {
				c.WarmClaimed++
			} else if t.LaunchType == "cold" && t.SandboxName != "" {
				c.ColdClaimed++
			}
		}
	}
	run.Counters = c
}

func (s *Server) handleCancelBenchmark(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSpace(r.PathValue("id"))
	s.mu.Lock()
	if s.activeRun == nil || s.activeRun.ID != id || s.activeRun.Status != "running" {
		s.mu.Unlock()
		writeError(w, http.StatusConflict, fmt.Sprintf("benchmark run %q is not currently running", id))
		return
	}
	cancel := s.activeCancel
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	s.appendRunEvent(id, BenchmarkEvent{
		Timestamp: time.Now().UTC(),
		RunID:     id,
		Level:     "warn",
		Phase:     "run",
		Message:   fmt.Sprintf("Cancellation requested for benchmark run %s; draining in-flight claims", id),
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"id":     id,
		"status": "canceling",
	})
}

func (s *Server) handleListEvents(w http.ResponseWriter, r *http.Request) {
	snap := s.refreshCluster(r.Context())
	s.mu.RLock()
	benchEvents := make([]BenchmarkEvent, len(s.recentEvents))
	copy(benchEvents, s.recentEvents)
	s.mu.RUnlock()

	writeJSON(w, http.StatusOK, map[string]any{
		"kubernetes_events": snap.RecentEvents,
		"benchmark_events":  benchEvents,
	})
}

func (s *Server) handleSSEStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, http.StatusInternalServerError, "streaming unsupported by response writer")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	ch := make(chan StreamEnvelope, 32)
	subID := s.subSeq.Add(1)
	s.subscribersMu.Lock()
	s.subscribers[subID] = ch
	s.subscribersMu.Unlock()
	defer func() {
		s.subscribersMu.Lock()
		delete(s.subscribers, subID)
		s.subscribersMu.Unlock()
	}()

	// Immediately send initial state snapshot upon connection.
	s.mu.RLock()
	clusterCopy := s.lastCluster
	var activeCopy *BenchmarkRun
	if s.activeRun != nil {
		activeCopy = cloneBenchmarkRun(s.activeRun)
	}
	s.mu.RUnlock()

	initial := StreamEnvelope{
		Type:      "snapshot",
		Timestamp: time.Now().UTC(),
		Cluster:   &clusterCopy,
		ActiveRun: activeCopy,
	}
	if raw, err := json.Marshal(initial); err == nil {
		_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
		flusher.Flush()
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case env := <-ch:
			raw, err := json.Marshal(env)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func (s *Server) subscriberCount() int {
	s.subscribersMu.Lock()
	defer s.subscribersMu.Unlock()
	return len(s.subscribers)
}

func (s *Server) broadcast(env StreamEnvelope) {
	s.subscribersMu.Lock()
	defer s.subscribersMu.Unlock()
	for _, ch := range s.subscribers {
		select {
		case ch <- env:
		default:
		}
	}
}

func (s *Server) appendEvent(ev BenchmarkEvent) {
	s.mu.Lock()
	s.recentEvents = append([]BenchmarkEvent{ev}, s.recentEvents...)
	if len(s.recentEvents) > 200 {
		s.recentEvents = s.recentEvents[:200]
	}
	s.mu.Unlock()
}

func (s *Server) appendRunEvent(runID string, ev BenchmarkEvent) {
	s.mu.Lock()
	if s.activeRun != nil && s.activeRun.ID == runID && len(s.activeRun.Events) < 250 {
		s.activeRun.Events = append(s.activeRun.Events, ev)
	}
	s.recentEvents = append([]BenchmarkEvent{ev}, s.recentEvents...)
	if len(s.recentEvents) > 200 {
		s.recentEvents = s.recentEvents[:200]
	}
	s.mu.Unlock()
}

func (s *Server) handleSPA(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		writeError(w, http.StatusNotFound, "API endpoint not found")
		return
	}

	cleanPath := strings.TrimPrefix(filepath.Clean(r.URL.Path), "/")
	if cleanPath == "" || cleanPath == "." {
		cleanPath = "index.html"
	}

	if s.staticDir != "" {
		candidate := filepath.Join(s.staticDir, cleanPath)
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			http.ServeFile(w, r, candidate)
			return
		}
		indexFile := filepath.Join(s.staticDir, "index.html")
		if _, err := os.Stat(indexFile); err == nil {
			http.ServeFile(w, r, indexFile)
			return
		}
	}

	if s.staticFS != nil {
		if f, err := s.staticFS.Open(cleanPath); err == nil {
			_ = f.Close()
			http.FileServer(http.FS(s.staticFS)).ServeHTTP(w, r)
			return
		}
		if raw, err := fs.ReadFile(s.staticFS, "index.html"); err == nil {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`<!doctype html><html><head><title>Agent Sandbox Observatory</title></head><body><h1>Agent Sandbox Observatory API is running</h1></body></html>`))
}

func toClusterSnapshot(ov ClusterOverview) *loadtest.ClusterSnapshot {
	claims := make([]string, 0, len(ov.Claims))
	for _, cl := range ov.Claims {
		claims = append(claims, cl.Name)
	}
	wpReady, wpDesired := 0, 0
	for _, wp := range ov.WarmPools {
		if wp.PoolRole == "warm-pool" {
			wpReady = wp.Ready
			wpDesired = wp.Desired
			break
		}
	}
	return &loadtest.ClusterSnapshot{
		CapturedAt:          ov.CapturedAt,
		Context:             ov.Context,
		Namespace:           ov.Namespace,
		AgentDeployment:     ov.AgentDeployment,
		RouterDeployment:    ov.RouterDeployment,
		WarmPoolReady:       wpReady,
		WarmPoolDesired:     wpDesired,
		ActiveSandboxes:     ov.SandboxSummary.TotalSandboxes,
		ActiveSandboxClaims: claims,
		ActiveClaimCount:    len(claims),
		RouterMetrics:       ov.RouterMetrics,
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(payload)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{
		"error": msg,
	})
}

func corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
