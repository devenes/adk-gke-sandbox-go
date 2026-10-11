package observatory

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/loadtest"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
)

func TestValidateBenchmarkRequest(t *testing.T) {
	validReq := BenchmarkRequest{
		RequestedAgents: 25,
		Concurrency:     10,
		Strategy:        loadtest.StrategyWarmPool,
		Mode:            loadtest.ModeSandboxOnly,
	}
	if err := ValidateBenchmarkRequest(&validReq); err != nil {
		t.Fatalf("expected valid request to pass, got %v", err)
	}
	if validReq.ReadyTimeoutSec != 120 || validReq.ExecTimeoutSec != 30 {
		t.Fatalf("expected default timeouts 120s/30s, got %d/%d", validReq.ReadyTimeoutSec, validReq.ExecTimeoutSec)
	}

	invalidCount := BenchmarkRequest{RequestedAgents: 13}
	if err := ValidateBenchmarkRequest(&invalidCount); err == nil {
		t.Fatal("expected invalid requested_agents=13 to be rejected")
	}

	invalidConcurrency := BenchmarkRequest{RequestedAgents: 100, Concurrency: 75}
	if err := ValidateBenchmarkRequest(&invalidConcurrency); err == nil {
		t.Fatal("expected concurrency=75 (>50) to be rejected")
	}

	invalidStrategy := BenchmarkRequest{RequestedAgents: 5, Concurrency: 5, Strategy: "invalid-strategy"}
	if err := ValidateBenchmarkRequest(&invalidStrategy); err == nil {
		t.Fatal("expected invalid strategy to be rejected")
	}
}

func TestObservatoryServerEndToEndWithLocalRuntime(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	tmpDir := t.TempDir()
	storePath := filepath.Join(tmpDir, "benchmarks.json")

	rtCfg := runtime.DefaultConfig()
	rtCfg.WorkspaceDir = filepath.Join(tmpDir, "workspace")
	rtSrv, err := runtime.NewServer(rtCfg, nil)
	if err != nil {
		t.Fatalf("create local runtime server: %v", err)
	}
	tsRuntime := httptest.NewServer(rtSrv.Handler())
	defer tsRuntime.Close()

	claimFactory := sandbox.NewDirectHTTPClaimFactory(tsRuntime.URL, tsRuntime.Client())
	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("config.FromEnv: %v", err)
	}
	cfg.BenchmarkStorePath = storePath

	recorder := metrics.NewRecorder(nil)
	inspector := NewClusterInspector(cfg, nil, recorder, true)
	store, err := NewStore(storePath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	srv, err := NewServer(ctx, ServerOptions{
		Config:       cfg,
		Inspector:    inspector,
		Store:        store,
		ClaimFactory: claimFactory,
		Policy:       execution.DefaultPolicy(),
		Recorder:     recorder,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	// 1. Verify embedded UI serves index.html
	uiResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	defer func() { _ = uiResp.Body.Close() }()
	if uiResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for GET /, got %d", uiResp.StatusCode)
	}

	// 2. Verify cluster overview endpoint
	ovResp, err := http.Get(ts.URL + "/api/v1/cluster/overview")
	if err != nil {
		t.Fatalf("GET /api/v1/cluster/overview: %v", err)
	}
	defer func() { _ = ovResp.Body.Close() }()
	var ov ClusterOverview
	if err := json.NewDecoder(ovResp.Body).Decode(&ov); err != nil {
		t.Fatalf("decode ClusterOverview: %v", err)
	}
	if !ov.Connected || ov.Mode != "local-runtime" {
		t.Fatalf("expected connected local-runtime overview, got connected=%v mode=%q", ov.Connected, ov.Mode)
	}

	// 3. Start a 2-agent warm-pool benchmark via POST /api/v1/benchmarks
	reqBody := `{"title":"Unit Test 2 Agents","requested_agents":2,"concurrency":2,"strategy":"warm-pool","mode":"sandbox-only"}`
	startResp, err := http.Post(ts.URL+"/api/v1/benchmarks", "application/json", bytes.NewBufferString(reqBody))
	if err != nil {
		t.Fatalf("POST /api/v1/benchmarks: %v", err)
	}
	defer func() { _ = startResp.Body.Close() }()
	if startResp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202 Accepted, got %d", startResp.StatusCode)
	}
	var started BenchmarkRun
	if err := json.NewDecoder(startResp.Body).Decode(&started); err != nil {
		t.Fatalf("decode started BenchmarkRun: %v", err)
	}
	if !strings.HasPrefix(started.ID, "run-") {
		t.Fatalf("unexpected run ID %q", started.ID)
	}

	// 4. Poll GET /api/v1/benchmarks/{id} until completed
	deadline := time.Now().Add(20 * time.Second)
	var finalRun BenchmarkRun
	for time.Now().Before(deadline) {
		r, gErr := http.Get(ts.URL + "/api/v1/benchmarks/" + started.ID)
		if gErr != nil {
			t.Fatalf("GET benchmark: %v", gErr)
		}
		_ = json.NewDecoder(r.Body).Decode(&finalRun)
		_ = r.Body.Close()
		if finalRun.Status == "completed" || finalRun.Status == "failed" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if finalRun.Status != "completed" {
		t.Fatalf("expected benchmark to complete, got status=%q", finalRun.Status)
	}
	if finalRun.Counters.Succeeded != 2 {
		t.Fatalf("expected 2 succeeded tasks, got %+v", finalRun.Counters)
	}

	// 5. Verify persistence across Store reload
	reloadedStore, err := NewStore(storePath)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	persisted, ok := reloadedStore.Get(started.ID)
	if !ok || persisted.Counters.Succeeded != 2 {
		t.Fatalf("expected reloaded store to contain completed run %q", started.ID)
	}
}

func TestClusterInspectorProjectPrecedence(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("explicitly configured ProjectID overrides GKE context project", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		cfg.ProjectID = "explicit-configured-project"
		ci := NewClusterInspector(cfg, nil, nil, false)
		ci.contextName = "gke_context-project_us-east1_my-cluster"
		ov := ci.Inspect(ctx, "")
		if ov.ProjectID != "explicit-configured-project" {
			t.Fatalf("ProjectID = %q, want %q", ov.ProjectID, "explicit-configured-project")
		}
		if ov.ClusterName != "my-cluster" {
			t.Fatalf("ClusterName = %q, want %q", ov.ClusterName, "my-cluster")
		}
	})

	t.Run("subordinate fallback extracts project from valid GKE context when ProjectID is unset", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		ci := NewClusterInspector(cfg, nil, nil, false)
		ci.contextName = "gke_my-gke-project_europe-west1_autopilot-cluster"
		ov := ci.Inspect(ctx, "")
		if ov.ProjectID != "my-gke-project" {
			t.Fatalf("ProjectID = %q, want %q", ov.ProjectID, "my-gke-project")
		}
	})

	t.Run("placeholder ProjectID is not returned and non-GKE context leaves ProjectID empty", func(t *testing.T) {
		t.Parallel()
		cfg := config.Default()
		cfg.ProjectID = config.PlaceholderProjectID
		ci := NewClusterInspector(cfg, nil, nil, false)
		ci.contextName = "kind-local-dev"
		ov := ci.Inspect(ctx, "")
		if ov.ProjectID != "" {
			t.Fatalf("ProjectID = %q, want empty when placeholder and non-GKE context", ov.ProjectID)
		}
	})
}
