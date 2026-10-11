package agent

import (
	"context"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	adkagent "google.golang.org/adk/v2/agent"
	"google.golang.org/adk/v2/tool"
	"google.golang.org/adk/v2/tool/functiontool"
)

const (
	// ExecuteGoToolName is the canonical ADK function tool name registered on the agent.
	ExecuteGoToolName = "execute_go_code"
)

// ToolInput defines the JSON schema for the `execute_go_code` ADK function tool.
type ToolInput struct {
	Source         string   `json:"source" jsonschema:"Complete standalone Go program source code declaring package main and func main(). Must use only the Go standard library."`
	Args           []string `json:"args,omitempty" jsonschema:"Optional command-line arguments passed to the compiled Go program."`
	TimeoutSeconds int      `json:"timeout_seconds,omitempty" jsonschema:"Optional execution timeout in seconds (bounded by the sandbox policy maximum)."`
}

// ToolOutput defines the structured JSON result returned to the ADK agent after sandbox execution.
type ToolOutput struct {
	Stdout        string `json:"stdout"`
	Stderr        string `json:"stderr"`
	ExitCode      int    `json:"exit_code"`
	DurationMs    int64  `json:"duration_ms"`
	Stage         string `json:"stage"`
	Truncated     bool   `json:"truncated"`
	ClaimName     string `json:"claim_name,omitempty"`
	SandboxName   string `json:"sandbox_name,omitempty"`
	ErrorCategory string `json:"error_category,omitempty"`
	ErrorMessage  string `json:"error_message,omitempty"`
}

// ToolHandler wraps an execution.Service and exposes the typed ADK function tool.
type ToolHandler struct {
	service *execution.Service
}

// NewToolHandler creates a new ToolHandler backed by the given execution.Service.
func NewToolHandler(service *execution.Service) *ToolHandler {
	return &ToolHandler{service: service}
}

// Handle executes the Go source via the execution.Service and returns a bounded ToolOutput.
// Execution, validation, compilation, and timeout failures are returned as structured fields in ToolOutput
// so the Gemini model can inspect diagnostics and report failures accurately without crashing the runner.
func (h *ToolHandler) Handle(ctx context.Context, input ToolInput) (ToolOutput, error) {
	req := execution.Request{
		Source: input.Source,
		Args:   input.Args,
	}
	if input.TimeoutSeconds > 0 {
		req.Timeout = time.Duration(input.TimeoutSeconds) * time.Second
	}

	res, err := h.service.Execute(ctx, req)
	out := ToolOutput{
		Stdout:      res.Stdout,
		Stderr:      res.Stderr,
		ExitCode:    res.ExitCode,
		DurationMs:  res.Duration.Milliseconds(),
		Stage:       string(res.Stage),
		Truncated:   res.Truncated,
		ClaimName:   res.ClaimName,
		SandboxName: res.SandboxName,
	}
	if err != nil {
		out.ErrorCategory = string(execution.CategoryOf(err))
		out.ErrorMessage = err.Error()
	}
	return out, nil
}

// NewExecuteGoTool registers the `execute_go_code` functiontool for Google ADK Go v2.
func NewExecuteGoTool(service *execution.Service) (tool.Tool, *ToolHandler, error) {
	handler := NewToolHandler(service)
	fnTool, err := functiontool.New(
		functiontool.Config{
			Name: ExecuteGoToolName,
			Description: "Compiles and executes a standalone Go (package main) program inside an isolated GKE Agent Sandbox (gVisor) " +
				"using only the Go standard library. Returns bounded stdout, stderr, exit_code, stage, and duration_ms.",
		},
		func(ctx adkagent.Context, input ToolInput) (ToolOutput, error) {
			return handler.Handle(ctx, input)
		},
	)
	if err != nil {
		return nil, nil, err
	}
	return fnTool, handler, nil
}
