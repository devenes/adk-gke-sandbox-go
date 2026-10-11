package execution

import (
	"context"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"log/slog"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
)

const truncationSuffix = "\n... [output truncated]"

// Stage identifies which phase of execution produced the final status.
type Stage string

const (
	StageValidation  Stage = "validation"
	StageCompilation Stage = "compilation"
	StageRun         Stage = "run"
)

// Request represents a request to compile and run a standalone Go program inside an isolated sandbox.
type Request struct {
	// Source is the complete Go program source code (must belong to `package main`).
	Source string `json:"source"`
	// Args are optional command-line arguments passed to the compiled binary.
	Args []string `json:"args,omitempty"`
	// Timeout overrides the default execution timeout when positive and smaller than Policy.MaxTimeout.
	Timeout time.Duration `json:"timeout,omitempty"`
}

// Result contains the bounded output and metadata of a sandbox execution.
type Result struct {
	Stdout      string        `json:"stdout"`
	Stderr      string        `json:"stderr"`
	ExitCode    int           `json:"exit_code"`
	Duration    time.Duration `json:"duration"`
	Stage       Stage         `json:"stage"`
	Truncated   bool          `json:"truncated"`
	ClaimName   string        `json:"claim_name,omitempty"`
	SandboxName string        `json:"sandbox_name,omitempty"`

	// Extended lifecycle telemetry populated when available.
	LaunchType           string        `json:"launch_type,omitempty"`
	WarmPoolName         string        `json:"warm_pool_name,omitempty"`
	PodName              string        `json:"pod_name,omitempty"`
	PodIP                string        `json:"pod_ip,omitempty"`
	NodeName             string        `json:"node_name,omitempty"`
	ClaimRequestedAt     *time.Time    `json:"claim_requested_at,omitempty"`
	ClaimCreatedAt       *time.Time    `json:"claim_created_at,omitempty"`
	PodScheduledAt       *time.Time    `json:"pod_scheduled_at,omitempty"`
	ContainerReadyAt     *time.Time    `json:"container_ready_at,omitempty"`
	SandboxReadyAt       *time.Time    `json:"sandbox_ready_at,omitempty"`
	ClaimFulfilledAt     *time.Time    `json:"claim_fulfilled_at,omitempty"`
	ExecStartedAt        *time.Time    `json:"exec_started_at,omitempty"`
	ExecCompletedAt      *time.Time    `json:"exec_completed_at,omitempty"`
	CleanupCompletedAt   *time.Time    `json:"cleanup_completed_at,omitempty"`
	ProvisioningDuration time.Duration `json:"provisioning_duration,omitempty"`
	CodeExecDuration     time.Duration `json:"code_exec_duration,omitempty"`
	CleanupDuration      time.Duration `json:"cleanup_duration,omitempty"`
}

// Executor is the low-level interface implemented by the GKE Agent Sandbox SDK adapter
// (or an in-process/HTTP runtime adapter in local development and unit tests).
type Executor interface {
	Execute(ctx context.Context, req Request) (Result, error)
	Close() error
}

// Policy defines safety bounds enforced before and after every sandbox execution.
type Policy struct {
	DefaultTimeout      time.Duration
	MaxTimeout          time.Duration
	ProvisioningTimeout time.Duration
	MaxSourceBytes      int
	MaxOutputBytes      int
	MaxArgs             int
	MaxArgBytes         int
}

// DefaultPolicy returns conservative production defaults for sandbox code execution.
func DefaultPolicy() Policy {
	return Policy{
		DefaultTimeout: 15 * time.Second,
		MaxTimeout:     60 * time.Second,
		MaxSourceBytes: 64 * 1024, // 64 KiB
		MaxOutputBytes: 64 * 1024, // 64 KiB
		MaxArgs:        16,
		MaxArgBytes:    1024,
	}
}

// ValidateRequest validates the Go source code and arguments against the Policy.
// It checks size limits, UTF-8 validity, null bytes, and parses the Go AST header
// to confirm the source declares `package main`.
func (p Policy) ValidateRequest(req Request) error {
	trimmed := strings.TrimSpace(req.Source)
	if trimmed == "" {
		return NewError(CategoryValidation, "source code must not be empty", nil)
	}
	if len(req.Source) > p.MaxSourceBytes {
		return NewError(
			CategoryValidation,
			fmt.Sprintf("source code size (%d bytes) exceeds maximum allowed (%d bytes)", len(req.Source), p.MaxSourceBytes),
			nil,
		)
	}
	if !utf8.ValidString(req.Source) {
		return NewError(CategoryValidation, "source code must be valid UTF-8", nil)
	}
	if strings.ContainsRune(req.Source, '\x00') {
		return NewError(CategoryValidation, "source code must not contain null bytes", nil)
	}

	maxArgs := p.MaxArgs
	if maxArgs <= 0 {
		maxArgs = 16
	}
	if len(req.Args) > maxArgs {
		return NewError(
			CategoryValidation,
			fmt.Sprintf("argument count (%d) exceeds maximum allowed (%d)", len(req.Args), maxArgs),
			nil,
		)
	}

	maxArgBytes := p.MaxArgBytes
	if maxArgBytes <= 0 {
		maxArgBytes = 1024
	}
	for i, arg := range req.Args {
		if len(arg) > maxArgBytes {
			return NewError(
				CategoryValidation,
				fmt.Sprintf("argument[%d] length (%d bytes) exceeds maximum allowed (%d bytes)", i, len(arg), maxArgBytes),
				nil,
			)
		}
		if strings.ContainsRune(arg, '\x00') {
			return NewError(CategoryValidation, fmt.Sprintf("argument[%d] must not contain null bytes", i), nil)
		}
	}

	fset := token.NewFileSet()
	fileAST, err := parser.ParseFile(fset, "main.go", req.Source, parser.PackageClauseOnly)
	if err != nil {
		return NewError(CategoryValidation, "invalid Go package declaration", err)
	}
	if fileAST.Name == nil || fileAST.Name.Name != "main" {
		pkgName := ""
		if fileAST.Name != nil {
			pkgName = fileAST.Name.Name
		}
		return NewError(CategoryValidation, fmt.Sprintf("Go program must declare package main (got %q)", pkgName), nil)
	}

	return nil
}

// EffectiveTimeout computes the bounded execution timeout for a request.
func (p Policy) EffectiveTimeout(requested time.Duration) time.Duration {
	timeout := requested
	if timeout <= 0 {
		timeout = p.DefaultTimeout
	}
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if p.MaxTimeout > 0 && timeout > p.MaxTimeout {
		timeout = p.MaxTimeout
	}
	return timeout
}

// TruncateString bounds s to maxBytes while preserving valid UTF-8 and appending a truncation marker.
func TruncateString(s string, maxBytes int) (string, bool) {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s, false
	}
	if maxBytes <= len(truncationSuffix) {
		return s[:maxBytes], true
	}
	cut := maxBytes - len(truncationSuffix)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + truncationSuffix, true
}

// Service wraps an Executor with policy validation, timeout enforcement, output truncation,
// structured logging, and Prometheus metrics recording.
type Service struct {
	executor Executor
	policy   Policy
	metrics  *metrics.Recorder
	logger   *slog.Logger
}

// NewService constructs a policy-enforcing execution Service.
func NewService(executor Executor, policy Policy, recorder *metrics.Recorder, logger *slog.Logger) (*Service, error) {
	if executor == nil {
		return nil, errors.New("executor must not be nil")
	}
	if recorder == nil {
		recorder = metrics.NewRecorder(nil)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		executor: executor,
		policy:   policy,
		metrics:  recorder,
		logger:   logger,
	}, nil
}

// Execute validates req, applies timeout and output bounds, delegates to the underlying Executor,
// and records metrics and structured logs.
func (s *Service) Execute(ctx context.Context, req Request) (Result, error) {
	start := time.Now()
	s.metrics.IncActive()
	defer s.metrics.DecActive()

	if err := s.policy.ValidateRequest(req); err != nil {
		duration := time.Since(start)
		s.metrics.RecordExecution("error", string(CategoryOf(err)), -1, duration)
		s.logger.WarnContext(ctx, "sandbox request validation failed",
			slog.String("category", string(CategoryOf(err))),
			slog.String("error", err.Error()),
		)
		return Result{
			Stage:    StageValidation,
			ExitCode: -1,
			Duration: duration,
		}, err
	}

	timeout := s.policy.EffectiveTimeout(req.Timeout)
	req.Timeout = timeout

	outerTimeout := timeout
	if s.policy.ProvisioningTimeout > 0 {
		outerTimeout = s.policy.ProvisioningTimeout + timeout
	}

	execCtx, cancel := context.WithTimeout(ctx, outerTimeout)
	defer cancel()

	res, err := s.executor.Execute(execCtx, req)
	if res.Duration <= 0 {
		res.Duration = time.Since(start)
	}

	var outTrunc, errTrunc bool
	res.Stdout, outTrunc = TruncateString(res.Stdout, s.policy.MaxOutputBytes)
	res.Stderr, errTrunc = TruncateString(res.Stderr, s.policy.MaxOutputBytes)
	if outTrunc || errTrunc {
		res.Truncated = true
		s.metrics.RecordTruncation()
	}

	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(execCtx.Err(), context.DeadlineExceeded) {
			if CategoryOf(err) != CategoryTimeout {
				err = NewError(CategoryTimeout, fmt.Sprintf("execution exceeded timeout of %s", timeout), err)
			}
		}
		cat := CategoryOf(err)
		s.metrics.RecordExecution("error", string(cat), res.ExitCode, res.Duration)
		s.logger.WarnContext(ctx, "sandbox execution failed",
			slog.String("category", string(cat)),
			slog.String("stage", string(res.Stage)),
			slog.Int("exit_code", res.ExitCode),
			slog.Duration("duration", res.Duration),
			slog.String("claim_name", res.ClaimName),
			slog.String("sandbox_name", res.SandboxName),
			slog.Bool("truncated", res.Truncated),
			slog.String("error", err.Error()),
		)
		return res, err
	}

	status := "success"
	category := ""
	if res.ExitCode != 0 {
		status = "nonzero_exit"
		if res.Stage == StageCompilation {
			category = string(CategoryCompilation)
		} else {
			category = string(CategoryExecution)
		}
	}

	s.metrics.RecordExecution(status, category, res.ExitCode, res.Duration)
	s.logger.InfoContext(ctx, "sandbox execution completed",
		slog.String("status", status),
		slog.String("stage", string(res.Stage)),
		slog.Int("exit_code", res.ExitCode),
		slog.Duration("duration", res.Duration),
		slog.String("claim_name", res.ClaimName),
		slog.String("sandbox_name", res.SandboxName),
		slog.Bool("truncated", res.Truncated),
	)

	return res, nil
}

// Close closes the underlying Executor.
func (s *Service) Close() error {
	return s.executor.Close()
}
