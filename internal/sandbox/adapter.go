package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	k8ssandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

// ClaimedSandbox is the minimal handle interface required by Adapter for per-execution lifecycle management.
// *k8ssandbox.Sandbox satisfies ClaimedSandbox directly.
type ClaimedSandbox interface {
	ClaimName() string
	SandboxName() string
	Write(ctx context.Context, path string, content []byte, opts ...k8ssandbox.CallOption) error
	Run(ctx context.Context, command string, opts ...k8ssandbox.CallOption) (*k8ssandbox.ExecutionResult, error)
	Close(ctx context.Context) error
}

// Compile-time check that *k8ssandbox.Sandbox satisfies ClaimedSandbox.
var _ ClaimedSandbox = (*k8ssandbox.Sandbox)(nil)

// ClaimFactory provisions and opens a ready sandbox claim for a single execution.
type ClaimFactory func(ctx context.Context) (ClaimedSandbox, error)

// BuildSDKOptions translates application Config into upstream sigs.k8s.io/agent-sandbox/clients/go/sandbox Options.
func BuildSDKOptions(cfg config.Config) (k8ssandbox.Options, error) {
	if !config.IsValidDNSLabel(cfg.SandboxNamespace) {
		return k8ssandbox.Options{}, fmt.Errorf("SANDBOX_NAMESPACE %q is not a valid RFC 1123 DNS label", cfg.SandboxNamespace)
	}
	if !config.IsValidDNSLabel(cfg.WarmPoolName) {
		return k8ssandbox.Options{}, fmt.Errorf("SANDBOX_WARM_POOL_NAME %q is not a valid RFC 1123 DNS label", cfg.WarmPoolName)
	}

	opts := k8ssandbox.Options{
		WarmPoolName:        cfg.WarmPoolName,
		Namespace:           cfg.SandboxNamespace,
		Runtime:             k8ssandbox.RuntimeLegacyPython,
		ServerPort:          cfg.ServerPort,
		DisablePodIPRouting: cfg.DisablePodIPRouting,
		ShutdownAfter:       cfg.ClaimTTL,
		SandboxReadyTimeout: cfg.SandboxReadyTimeout,
		CleanupTimeout:      cfg.CleanupTimeout,
		RequestTimeout:      cfg.MaxExecutionTimeout + 5*time.Second,
		Quiet:               true,
	}

	switch cfg.Connectivity {
	case config.ConnectivityDirect:
		if strings.TrimSpace(cfg.RouterURL) == "" {
			return opts, errors.New("SANDBOX_ROUTER_URL must be set when SANDBOX_CONNECTIVITY=direct")
		}
		// Upstream options.go requires Connectivity to remain ConnectivityPortForward when APIURL is set;
		// sandbox.New checks opts.APIURL first and uses DirectStrategy against the router URL.
		opts.Connectivity = k8ssandbox.ConnectivityPortForward
		opts.APIURL = cfg.RouterURL
	case config.ConnectivityInClusterService:
		opts.Connectivity = k8ssandbox.ConnectivityInClusterService
	case config.ConnectivityPortForward:
		opts.Connectivity = k8ssandbox.ConnectivityPortForward
	default:
		return opts, fmt.Errorf("unsupported connectivity mode %q", cfg.Connectivity)
	}

	if cfg.RouterTokenFile != "" || cfg.RouterBearerToken != "" || cfg.Connectivity == config.ConnectivityDirect {
		baseTransport := opts.HTTPTransport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		opts.HTTPTransport = &bearerTokenRoundTripper{
			base:                baseTransport,
			tokenFile:           cfg.RouterTokenFile,
			staticToken:         cfg.RouterBearerToken,
			requireAuth:         cfg.RouterTokenFile != "" || cfg.RouterBearerToken != "",
			disablePodIPRouting: cfg.DisablePodIPRouting,
		}
	}

	return opts, nil
}

// NewSDKClaimFactory creates a ClaimFactory backed by the upstream Agent Sandbox Go SDK client.
func NewSDKClaimFactory(ctx context.Context, cfg config.Config) (ClaimFactory, error) {
	opts, err := BuildSDKOptions(cfg)
	if err != nil {
		return nil, err
	}
	client, err := k8ssandbox.NewClient(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("initialize Agent Sandbox SDK client: %w", err)
	}

	return func(claimCtx context.Context) (ClaimedSandbox, error) {
		sb, createErr := client.CreateSandbox(claimCtx, cfg.WarmPoolName, cfg.SandboxNamespace)
		if createErr != nil {
			return nil, createErr
		}
		return sb, nil
	}, nil
}

// Adapter implements execution.Executor using a ClaimFactory (backed by sigs.k8s.io/agent-sandbox/clients/go/sandbox).
type Adapter struct {
	claimFactory ClaimFactory
	cleanupTime  time.Duration
	metrics      *metrics.Recorder
	logger       *slog.Logger
}

// NewAdapter constructs a sandbox Adapter.
func NewAdapter(claimFactory ClaimFactory, cleanupTimeout time.Duration, recorder *metrics.Recorder, logger *slog.Logger) (*Adapter, error) {
	if claimFactory == nil {
		return nil, errors.New("claimFactory must not be nil")
	}
	if cleanupTimeout <= 0 {
		cleanupTimeout = 15 * time.Second
	}
	if recorder == nil {
		recorder = metrics.NewRecorder(nil)
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Adapter{
		claimFactory: claimFactory,
		cleanupTime:  cleanupTimeout,
		metrics:      recorder,
		logger:       logger,
	}, nil
}

// Execute claims a fresh sandbox, uploads the Go source file, invokes the isolated in-sandbox Go compiler
// and runner, collects bounded output, and unconditionally cleans up the SandboxClaim.
func (a *Adapter) Execute(ctx context.Context, req execution.Request) (res execution.Result, retErr error) {
	start := time.Now()

	claimStart := time.Now()
	sb, err := a.claimFactory(ctx)
	a.metrics.ObserveClaimDuration(time.Since(claimStart))
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, execution.NewError(execution.CategoryTimeout, "timed out provisioning sandbox claim", err)
		}
		return res, execution.NewError(execution.CategoryProvisioning, "failed to provision sandbox claim from warm pool", err)
	}

	res.ClaimName = sb.ClaimName()
	res.SandboxName = sb.SandboxName()

	defer func() {
		// Always use a detached context bounded by cleanupTime so canceled execution contexts still clean up claims.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cleanupTime)
		defer cancel()

		closeErr := sb.Close(cleanupCtx)
		a.metrics.RecordCleanup(closeErr)
		if closeErr != nil {
			a.logger.ErrorContext(cleanupCtx, "failed to close sandbox claim",
				slog.String("claim_name", res.ClaimName),
				slog.String("sandbox_name", res.SandboxName),
				slog.String("error", closeErr.Error()),
			)
			cleanupWrapped := execution.NewError(execution.CategoryCleanup, "failed to delete sandbox claim during cleanup", closeErr)
			if retErr == nil {
				retErr = cleanupWrapped
			} else {
				retErr = errors.Join(retErr, cleanupWrapped)
			}
		}
	}()

	if !config.IsValidDNSLabel(res.SandboxName) {
		return res, execution.NewError(
			execution.CategoryProvisioning,
			fmt.Sprintf("claimed sandbox name %q is not a valid RFC 1123 DNS label", res.SandboxName),
			nil,
		)
	}

	stagedFile, err := randomStagedFilename()
	if err != nil {
		return res, execution.NewError(execution.CategoryExecution, "failed to generate staged filename", err)
	}

	// Step 1: Upload the Go source code into the sandbox workspace root via the SDK's Write API.
	if err := sb.Write(ctx, stagedFile, []byte(req.Source)); err != nil {
		res.Duration = time.Since(start)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, execution.NewError(execution.CategoryTimeout, "timed out uploading source to sandbox", err)
		}
		return res, execution.NewError(execution.CategoryRouter, "failed to upload Go source to sandbox", err)
	}

	// Step 2: Encode a shell-free run-go specification for the in-sandbox runtime server.
	cmdStr, err := runtime.EncodeRunGoCommand(runtime.RunGoSpec{
		StagedFile: stagedFile,
		Args:       req.Args,
		Timeout:    req.Timeout,
	})
	if err != nil {
		res.Duration = time.Since(start)
		return res, execution.NewError(execution.CategoryExecution, "failed to encode run-go command", err)
	}

	// Step 3: Execute inside the sandbox via the SDK's Run API.
	execRes, err := sb.Run(ctx, cmdStr)
	res.Duration = time.Since(start)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			res.Stage = execution.StageRun
			res.ExitCode = 124
			return res, execution.NewError(execution.CategoryTimeout, "sandbox execution timed out", err)
		}
		return res, execution.NewError(execution.CategoryRouter, "failed to execute command via sandbox router", err)
	}

	res.Stdout = execRes.Stdout
	res.Stderr = execRes.Stderr
	res.ExitCode = execRes.ExitCode
	res.Stage = execution.StageRun

	if strings.HasPrefix(res.Stderr, runtime.CompilationFailureMarker) {
		res.Stage = execution.StageCompilation
		res.Stderr = strings.TrimPrefix(res.Stderr, runtime.CompilationFailureMarker)
	}

	if res.ExitCode == 124 && strings.Contains(res.Stderr, "execution timeout exceeded") {
		return res, execution.NewError(execution.CategoryTimeout, "in-sandbox process exceeded execution timeout", context.DeadlineExceeded)
	}

	return res, nil
}

// Close satisfies execution.Executor. Individual sandbox claims are closed per-execution.
func (a *Adapter) Close() error {
	return nil
}

func randomStagedFilename() (string, error) {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "src_" + hex.EncodeToString(b[:]) + ".go", nil
}

type bearerTokenRoundTripper struct {
	base                http.RoundTripper
	tokenFile           string
	staticToken         string
	requireAuth         bool
	disablePodIPRouting bool
}

func (rt *bearerTokenRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if sandboxID := req.Header.Get("X-Sandbox-ID"); sandboxID != "" && !config.IsValidDNSLabel(sandboxID) {
		return nil, fmt.Errorf("invalid X-Sandbox-ID header %q: must be a valid RFC 1123 DNS label", sandboxID)
	}
	if ns := req.Header.Get("X-Sandbox-Namespace"); ns != "" && !config.IsValidDNSLabel(ns) {
		return nil, fmt.Errorf("invalid X-Sandbox-Namespace header %q: must be a valid RFC 1123 DNS label", ns)
	}
	if rt.disablePodIPRouting && req.Header.Get("X-Sandbox-Pod-IP") != "" {
		return nil, errors.New("X-Sandbox-Pod-IP header is forbidden when DisablePodIPRouting is enabled")
	}

	if rt.requireAuth && req.Header.Get("Authorization") == "" {
		token := strings.TrimSpace(rt.staticToken)
		if token == "" && rt.tokenFile != "" {
			raw, err := os.ReadFile(rt.tokenFile)
			if err != nil {
				return nil, fmt.Errorf("read router bearer token file %q: %w", rt.tokenFile, err)
			}
			token = strings.TrimSpace(string(raw))
		}
		if token == "" {
			return nil, errors.New("router bearer token is empty")
		}
		cloned := req.Clone(req.Context())
		cloned.Header.Set("Authorization", "Bearer "+token)
		req = cloned
	}
	return rt.base.RoundTrip(req)
}
