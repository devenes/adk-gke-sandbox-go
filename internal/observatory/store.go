package observatory

import (
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/devenes/adk-gke-sandbox-go/internal/loadtest"
)

// Store persists BenchmarkRun history on disk and pre-seeds baseline runs from existing loadtest JSON artifacts.
type Store struct {
	mu   sync.RWMutex
	path string
	runs map[string]*BenchmarkRun
}

// NewStore initializes a Store at path, loading any persisted runs and importing legacy loadtest baseline artifacts if present.
func NewStore(path string) (*Store, error) {
	s := &Store{
		path: path,
		runs: make(map[string]*BenchmarkRun),
	}
	if strings.TrimSpace(path) != "" {
		if raw, err := os.ReadFile(path); err == nil && len(raw) > 0 {
			var list []*BenchmarkRun
			if json.Unmarshal(raw, &list) == nil {
				for _, r := range list {
					if r != nil && r.ID != "" {
						// Mark any stale "running" entry from a previous process crash as "canceled".
						if r.Status == "running" {
							r.Status = "canceled"
						}
						s.runs[r.ID] = r
					}
				}
			}
		}
	}

	s.seedLegacyBaselines()
	return s, nil
}

func (s *Store) seedLegacyBaselines() {
	candidates := []struct {
		file  string
		id    string
		title string
		notes string
	}{
		{
			file:  "loadtest-sandbox-only-results.json",
			id:    "baseline-pre-fix-sandbox-c10",
			title: "Pre-Fix Baseline: 10 Agents Sandbox-Only (Coupled 15s Timeout, Pool=2)",
			notes: "Historical pre-fix run from loadtest-sandbox-only-results.json. Only 2 warm-pool tasks and 2 early cold-start tasks succeeded (40%); 6 cold-start tasks provisioned in 13.2s-14.3s and timed out during go build when the coupled 15s EXECUTION_TIMEOUT expired.",
		},
		{
			file:  "loadtest-results.json",
			id:    "baseline-pre-fix-e2e-c10",
			title: "Pre-Fix Baseline: 10 Agents End-to-End ADK (Coupled 15s Timeout, Pool=2)",
			notes: "Historical pre-fix run from loadtest-results.json. Only 3/10 tasks succeeded (30%); 7 cold-start tasks timed out at 15.2s waiting for GKE Autopilot node scale-up and coupled 15s execution timeout.",
		},
	}

	changed := false
	for _, cand := range candidates {
		if _, exists := s.runs[cand.id]; exists {
			continue
		}
		raw, err := os.ReadFile(cand.file)
		if err != nil {
			continue
		}
		var suite loadtest.SuiteReport
		if json.Unmarshal(raw, &suite) != nil || len(suite.Stages) == 0 {
			continue
		}
		stage := suite.Stages[0]
		run := convertStageToBenchmarkRun(cand.id, cand.title, cand.notes, "baseline-history", stage)
		s.runs[run.ID] = run
		changed = true
	}

	if changed {
		_ = s.flushLocked()
	}
}

func convertStageToBenchmarkRun(id, title, notes, source string, st loadtest.StageReport) *BenchmarkRun {
	warmCount := 0
	coldCount := 0
	tasks := make([]loadtest.TaskResult, len(st.Tasks))
	copy(tasks, st.Tasks)

	var warmSamples, coldSamples []float64
	for i := range tasks {
		t := &tasks[i]
		t.RunID = id
		if t.LaunchType == "" {
			if t.SandboxName != "" && t.ClaimName != "" {
				if t.SandboxName == t.ClaimName {
					t.LaunchType = "cold"
				} else {
					t.LaunchType = "warm"
				}
			} else if strings.HasPrefix(t.SandboxName, "go-runtime-warmpool-") {
				t.LaunchType = "warm"
			} else {
				t.LaunchType = "cold"
			}
		}
		if t.LaunchType == "warm" {
			warmCount++
			if t.ProvisioningDurationMs != nil {
				warmSamples = append(warmSamples, *t.ProvisioningDurationMs)
			}
		} else {
			coldCount++
			if t.ProvisioningDurationMs != nil {
				coldSamples = append(coldSamples, *t.ProvisioningDurationMs)
			}
		}
	}

	st.RunID = id
	st.Tasks = tasks
	st.WarmTasks = warmCount
	st.ColdTasks = coldCount
	if st.Strategy == "" {
		st.Strategy = loadtest.StrategyWarmPool
	}
	if !st.WarmProvisioningLatency.Available && len(warmSamples) > 0 {
		st.WarmProvisioningLatency = loadtest.SummarizeLatencies(warmSamples)
	}
	if !st.ColdProvisioningLatency.Available && len(coldSamples) > 0 {
		st.ColdProvisioningLatency = loadtest.SummarizeLatencies(coldSamples)
	}
	if st.EndToEndLatencyAll.P99Ms == 0 && len(tasks) > 0 {
		var allE2E, succE2E []float64
		for _, t := range tasks {
			allE2E = append(allE2E, t.EndToEndDurationMs)
			if t.Success {
				succE2E = append(succE2E, t.EndToEndDurationMs)
			}
		}
		st.EndToEndLatencyAll = loadtest.SummarizeLatencies(allE2E)
		st.EndToEndLatencySuccess = loadtest.SummarizeLatencies(succE2E)
	}

	wpTarget := st.WarmPoolTarget
	if wpTarget == 0 && st.PreStageCluster != nil {
		wpTarget = st.PreStageCluster.WarmPoolDesired
	}
	completedAt := st.CompletedAt
	var throughput float64
	if st.WallClockMs > 0 {
		throughput = math.Round((float64(st.SuccessfulTasks)/(st.WallClockMs/1000.0))*100) / 100
	}

	status := "completed"
	if st.FailedTasks > 0 && st.SuccessfulTasks == 0 {
		status = "failed"
	}

	return &BenchmarkRun{
		ID:                    id,
		Title:                 title,
		Notes:                 notes,
		Source:                source,
		Status:                status,
		Strategy:              st.Strategy,
		Mode:                  st.Mode,
		RequestedAgents:       st.Requested,
		Concurrency:           st.Concurrency,
		WarmPoolTarget:        wpTarget,
		ReadyTimeoutSec:       60,
		ExecTimeoutSec:        15,
		AcceptedAt:            st.StartedAt,
		StartedAt:             st.StartedAt,
		CompletedAt:           &completedAt,
		ElapsedMs:             st.WallClockMs,
		ThroughputTasksPerSec: throughput,
		Counters: LiveCounters{
			Requested:   st.Requested,
			Started:     st.Requested,
			Completed:   st.Requested,
			Succeeded:   st.SuccessfulTasks,
			Failed:      st.FailedTasks,
			Canceled:    st.CanceledTasks,
			WarmClaimed: warmCount,
			ColdClaimed: coldCount,
		},
		Report: &st,
		Tasks:  tasks,
	}
}

// Upsert saves or updates a BenchmarkRun in memory and flushes it to disk.
func (s *Store) Upsert(run *BenchmarkRun) error {
	if run == nil || run.ID == "" {
		return nil
	}
	cloned := cloneBenchmarkRun(run)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[cloned.ID] = cloned
	return s.flushLocked()
}

// Get retrieves a BenchmarkRun by ID.
func (s *Store) Get(id string) (*BenchmarkRun, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.runs[id]
	if !ok || r == nil {
		return nil, false
	}
	return cloneBenchmarkRun(r), true
}

// List returns all stored BenchmarkRuns sorted newest-first.
func (s *Store) List() []*BenchmarkRun {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*BenchmarkRun, 0, len(s.runs))
	for _, r := range s.runs {
		if r != nil {
			out = append(out, cloneBenchmarkRun(r))
		}
	}
	slices.SortFunc(out, func(a, b *BenchmarkRun) int {
		if c := b.StartedAt.Compare(a.StartedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.ID, a.ID)
	})
	return out
}

func (s *Store) flushLocked() error {
	if strings.TrimSpace(s.path) == "" {
		return nil
	}
	dir := filepath.Dir(s.path)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create benchmark store dir %q: %w", dir, err)
		}
	}
	list := make([]*BenchmarkRun, 0, len(s.runs))
	for _, r := range s.runs {
		if r != nil {
			list = append(list, r)
		}
	}
	slices.SortFunc(list, func(a, b *BenchmarkRun) int {
		return b.StartedAt.Compare(a.StartedAt)
	})
	raw, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmpPath := s.path + ".tmp"
	if err := os.WriteFile(tmpPath, append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmpPath, s.path)
}

func cloneBenchmarkRun(in *BenchmarkRun) *BenchmarkRun {
	if in == nil {
		return nil
	}
	raw, err := json.Marshal(in)
	if err != nil {
		cp := *in
		return &cp
	}
	var out BenchmarkRun
	if err := json.Unmarshal(raw, &out); err != nil {
		cp := *in
		return &cp
	}
	return &out
}
