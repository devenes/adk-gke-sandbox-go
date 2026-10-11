//go:build vertexsmoke

package agent_test

import (
	"context"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/agent"
	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
)

func TestVertexAIGeminiSmokeWithLocalRuntime(t *testing.T) {
	if os.Getenv("RUN_VERTEX_SMOKE_TESTS") != "true" {
		t.Skip("skipping Vertex AI smoke test; set RUN_VERTEX_SMOKE_TESTS=true to run")
	}

	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if err := cfg.ValidateForVertex(); err != nil {
		t.Fatalf("ValidateForVertex: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	llm, err := agent.NewVertexModel(ctx, cfg)
	if err != nil {
		t.Fatalf("NewVertexModel: %v", err)
	}

	rtCfg := runtime.DefaultConfig()
	rtCfg.WorkspaceDir = t.TempDir()
	rtSrv, err := runtime.NewServer(rtCfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(rtSrv.Handler())
	defer ts.Close()

	adapter, err := sandbox.NewAdapter(sandbox.NewDirectHTTPClaimFactory(ts.URL, ts.Client()), 5*time.Second, nil, nil)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	execSvc, err := execution.NewService(adapter, execution.DefaultPolicy(), nil, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	adkAgent, _, err := agent.NewAgent(llm, execSvc)
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	resp, err := agent.RunPrompt(ctx, adkAgent, "Write and execute a Go program that computes 21 * 2 and prints 'RESULT=42'.")
	if err != nil {
		t.Fatalf("RunPrompt: %v", err)
	}
	if !strings.Contains(resp, "42") {
		t.Fatalf("expected response to mention 42; got: %s", resp)
	}
}

func TestVertexAIGeminiSmokeWithGKESandbox(t *testing.T) {
	if os.Getenv("RUN_VERTEX_SMOKE_TESTS") != "true" || os.Getenv("RUN_GKE_SANDBOX_INTEGRATION_TESTS") != "true" {
		t.Skip("skipping live Vertex AI + GKE Agent Sandbox smoke test; set RUN_VERTEX_SMOKE_TESTS=true and RUN_GKE_SANDBOX_INTEGRATION_TESTS=true to run")
	}

	cfg, err := config.FromEnv()
	if err != nil {
		t.Fatalf("FromEnv: %v", err)
	}
	if err := cfg.ValidateForVertex(); err != nil {
		t.Fatalf("ValidateForVertex: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	llm, err := agent.NewVertexModel(ctx, cfg)
	if err != nil {
		t.Fatalf("NewVertexModel: %v", err)
	}

	factory, err := sandbox.NewSDKClaimFactory(ctx, cfg)
	if err != nil {
		t.Fatalf("NewSDKClaimFactory: %v", err)
	}

	adapter, err := sandbox.NewAdapter(factory, cfg.CleanupTimeout, nil, nil)
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}

	execSvc, err := execution.NewService(adapter, execution.DefaultPolicy(), nil, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	adkAgent, _, err := agent.NewAgent(llm, execSvc)
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	resp, err := agent.RunPrompt(ctx, adkAgent, "Use the execute_go tool to run a short Go program that prints 'VERTEX_GKE_SANDBOX_RESULT=84' and the Go version, then report the exact output.")
	if err != nil {
		t.Fatalf("RunPrompt: %v", err)
	}
	t.Logf("Live Vertex AI + GKE Agent Sandbox response: %s", resp)
	if !strings.Contains(resp, "84") {
		t.Fatalf("expected response to mention 84; got: %s", resp)
	}
}
