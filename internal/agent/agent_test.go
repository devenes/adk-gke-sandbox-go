package agent_test

import (
	"context"
	"fmt"
	"iter"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/agent"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
	"google.golang.org/adk/v2/model"
	"google.golang.org/genai"
)

type scriptedLLM struct {
	sourceToRun string
	turns       int
}

func (s *scriptedLLM) Name() string {
	return "scripted-gemini"
}

func (s *scriptedLLM) GenerateContent(_ context.Context, req *model.LLMRequest, _ bool) iter.Seq2[*model.LLMResponse, error] {
	return func(yield func(*model.LLMResponse, error) bool) {
		s.turns++
		// On turn 1, emit a FunctionCall to execute_go_code.
		if s.turns == 1 {
			resp := &model.LLMResponse{
				Content: &genai.Content{
					Role: genai.RoleModel,
					Parts: []*genai.Part{
						{
							FunctionCall: &genai.FunctionCall{
								ID:   "call-1",
								Name: agent.ExecuteGoToolName,
								Args: map[string]any{
									"source": s.sourceToRun,
								},
							},
						},
					},
				},
				TurnComplete: true,
			}
			yield(resp, nil)
			return
		}

		// On turn 2, inspect the FunctionResponse in req.Contents and return a final text summary.
		var stdoutVal any
		for _, content := range req.Contents {
			if content == nil {
				continue
			}
			for _, part := range content.Parts {
				if part != nil && part.FunctionResponse != nil && part.FunctionResponse.Name == agent.ExecuteGoToolName {
					stdoutVal = part.FunctionResponse.Response["stdout"]
				}
			}
		}

		finalText := fmt.Sprintf("Sandbox result stdout: %v", stdoutVal)
		yield(&model.LLMResponse{
			Content:      genai.NewContentFromText(finalText, genai.RoleModel),
			TurnComplete: true,
		}, nil)
	}
}

func TestAgentToolExecutionThroughADKRunner(t *testing.T) {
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

	llm := &scriptedLLM{
		sourceToRun: "package main\nimport \"fmt\"\nfunc main() { fmt.Print(\"adk-v2-tool-verified\") }\n",
	}

	adkAgent, _, err := agent.NewAgent(llm, execSvc)
	if err != nil {
		t.Fatalf("NewAgent: %v", err)
	}

	finalResp, err := agent.RunPrompt(context.Background(), adkAgent, "Run a Go program that prints adk-v2-tool-verified")
	if err != nil {
		t.Fatalf("RunPrompt: %v", err)
	}
	if !strings.Contains(finalResp, "adk-v2-tool-verified") {
		t.Fatalf("finalResp = %q, expected 'adk-v2-tool-verified'", finalResp)
	}
}

func TestToolHandlerValidationAndCompilationResults(t *testing.T) {
	rtCfg := runtime.DefaultConfig()
	rtCfg.WorkspaceDir = t.TempDir()
	rtSrv, err := runtime.NewServer(rtCfg, nil)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	ts := httptest.NewServer(rtSrv.Handler())
	defer ts.Close()

	adapter, _ := sandbox.NewAdapter(sandbox.NewDirectHTTPClaimFactory(ts.URL, ts.Client()), 5*time.Second, nil, nil)
	execSvc, _ := execution.NewService(adapter, execution.DefaultPolicy(), nil, nil)
	_, handler, err := agent.NewExecuteGoTool(execSvc)
	if err != nil {
		t.Fatalf("NewExecuteGoTool: %v", err)
	}

	t.Run("validation error returns structured ErrorCategory", func(t *testing.T) {
		out, err := handler.Handle(context.Background(), agent.ToolInput{
			Source: "package notmain\n",
		})
		if err != nil {
			t.Fatalf("unexpected Go error: %v", err)
		}
		if out.ErrorCategory != string(execution.CategoryValidation) {
			t.Fatalf("ErrorCategory = %q, want %q", out.ErrorCategory, execution.CategoryValidation)
		}
	})

	t.Run("compilation failure returns StageCompilation", func(t *testing.T) {
		out, err := handler.Handle(context.Background(), agent.ToolInput{
			Source: "package main\nfunc main() { syntaxErrorHere( }\n",
		})
		if err != nil {
			t.Fatalf("unexpected Go error: %v", err)
		}
		if out.Stage != string(execution.StageCompilation) && out.ErrorCategory != string(execution.CategoryValidation) {
			t.Fatalf("unexpected stage=%q error_category=%q", out.Stage, out.ErrorCategory)
		}
	})
}
