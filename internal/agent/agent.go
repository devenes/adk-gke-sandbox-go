package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/agent/llmagent"
	"google.golang.org/adk/v2/model"
	"google.golang.org/adk/v2/model/gemini"
	"google.golang.org/adk/v2/runner"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/genai"
)

const (
	// AgentName is the canonical name of the single ADK Go agent.
	AgentName = "go_sandbox_executor_agent"

	// SystemInstruction is the explicit system instruction governing code generation and sandbox tool usage.
	SystemInstruction = `You are a secure Go execution assistant orchestrated by Google ADK for Go.
Follow these strict rules:
1. Generate standalone Go programs (declaring 'package main' and 'func main()') only when needed to answer the user's request.
2. Use ONLY the Go standard library. Never import third-party packages or attempt network downloads.
3. Always call the 'execute_go_code' tool to compile and run Go code inside the isolated GKE Agent Sandbox.
4. Inspect 'stdout', 'stderr', 'exit_code', 'stage', and any 'error_category' returned by 'execute_go_code'.
5. Report compilation or runtime failures honestly using the returned diagnostics. Never fabricate or guess program output.`
)

// NewVertexModel creates a Google ADK v2 Gemini model backed by Vertex AI and Application Default Credentials (ADC).
func NewVertexModel(ctx context.Context, cfg config.Config) (model.LLM, error) {
	if err := cfg.ValidateForVertex(); err != nil {
		return nil, err
	}
	clientCfg := &genai.ClientConfig{
		Project:  cfg.ProjectID,
		Location: cfg.Location,
		Backend:  genai.BackendVertexAI,
	}
	llm, err := gemini.NewModel(ctx, cfg.GeminiModel, clientCfg)
	if err != nil {
		return nil, fmt.Errorf("create Vertex AI Gemini model: %w", err)
	}
	return llm, nil
}

// NewAgent constructs the single ADK v2 LLM agent equipped with the `execute_go_code` function tool.
func NewAgent(llm model.LLM, execService *execution.Service) (adkagent.Agent, *ToolHandler, error) {
	if llm == nil {
		return nil, nil, errors.New("llm model must not be nil")
	}
	if execService == nil {
		return nil, nil, errors.New("execution service must not be nil")
	}

	execTool, handler, err := NewExecuteGoTool(execService)
	if err != nil {
		return nil, nil, fmt.Errorf("create execute_go_code tool: %w", err)
	}

	a, err := llmagent.New(llmagent.Config{
		Name:        AgentName,
		Description: "Executes standalone standard-library Go programs inside an isolated GKE Agent Sandbox.",
		Model:       llm,
		Instruction: SystemInstruction,
		Tools:       []tool.Tool{execTool},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("create ADK llmagent: %w", err)
	}

	return a, handler, nil
}

// RunPrompt executes a single user prompt through the ADK in-memory runner and returns the aggregated final text response.
func RunPrompt(ctx context.Context, a adkagent.Agent, prompt string) (string, error) {
	if strings.TrimSpace(prompt) == "" {
		return "", errors.New("prompt must not be empty")
	}

	r, err := runner.NewInMemory("adk-gke-sandbox-go", a)
	if err != nil {
		return "", fmt.Errorf("create ADK in-memory runner: %w", err)
	}

	userMsg := genai.NewContentFromText(prompt, genai.RoleUser)
	var finalParts []string

	for event, runErr := range r.Run(ctx, "local-user", "", userMsg, adkagent.RunConfig{}) {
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
