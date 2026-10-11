package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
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

// ClaimMetadata holds Kubernetes lifecycle timestamps and pod/node placement details for a claimed sandbox.
type ClaimMetadata struct {
	WarmPoolName     string
	LaunchType       string // "warm" or "cold"
	PodName          string
	PodIP            string
	NodeName         string
	ClaimRequestedAt time.Time
	ClaimCreatedAt   *time.Time
	PodScheduledAt   *time.Time
	ContainerReadyAt *time.Time
	SandboxReadyAt   *time.Time
	ClaimFulfilledAt time.Time
}

// MetadataProvider is an optional interface implemented by ClaimedSandbox handles that capture Kubernetes metadata.
type MetadataProvider interface {
	ClaimMetadata() ClaimMetadata
}

// ClaimRequestOptions allows per-task overrides for the target WarmPoolName, SandboxClaim labels, and readiness timeout.
type ClaimRequestOptions struct {
	WarmPoolName string
	Labels       map[string]string
	ReadyTimeout time.Duration
	MaxRetries   int
}

type claimOptsCtxKey struct{}

// WithClaimOptions attaches per-task ClaimRequestOptions to ctx.
func WithClaimOptions(ctx context.Context, opts ClaimRequestOptions) context.Context {
	return context.WithValue(ctx, claimOptsCtxKey{}, opts)
}

// ClaimOptionsFromContext extracts ClaimRequestOptions from ctx if present.
func ClaimOptionsFromContext(ctx context.Context) (ClaimRequestOptions, bool) {
	if ctx == nil {
		return ClaimRequestOptions{}, false
	}
	v, ok := ctx.Value(claimOptsCtxKey{}).(ClaimRequestOptions)
	return v, ok
}

// ClaimFactory provisions and opens a ready sandbox claim for a single execution.
type ClaimFactory func(ctx context.Context) (ClaimedSandbox, error)

// LoadKubeRestConfig loads the active Kubernetes rest.Config (in-cluster or kubeconfig) and applies high QPS/Burst limits
// to eliminate client-side rate limiter throttling during concurrent sandbox benchmarks.
func LoadKubeRestConfig(cfg config.Config) (*rest.Config, error) {
	rc, err := rest.InClusterConfig()
	if err != nil {
		loadingRules := clientcmd.NewDefaultClientConfigLoadingRules()
		configOverrides := &clientcmd.ConfigOverrides{}
		kubeConfig := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(loadingRules, configOverrides)
		rc, err = kubeConfig.ClientConfig()
		if err != nil {
			return nil, fmt.Errorf("load kubernetes config: %w", err)
		}
	}
	qps := cfg.KubeQPS
	if qps <= 0 {
		qps = 100
	}
	burst := cfg.KubeBurst
	if burst <= 0 {
		burst = 200
	}
	rc.QPS = qps
	rc.Burst = burst
	return rc, nil
}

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

	if rc, err := LoadKubeRestConfig(cfg); err == nil {
		opts.RestConfig = rc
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
	factory, _, err := NewSDKClaimFactoryWithHelper(ctx, cfg)
	return factory, err
}

// NewSDKClaimFactoryWithHelper creates a ClaimFactory and returns the shared high-throughput *k8ssandbox.K8sHelper.
func NewSDKClaimFactoryWithHelper(_ context.Context, cfg config.Config) (ClaimFactory, *k8ssandbox.K8sHelper, error) {
	baseOpts, err := BuildSDKOptions(cfg)
	if err != nil {
		return nil, nil, err
	}
	k8sHelper, err := k8ssandbox.NewK8sHelper(baseOpts.RestConfig, logr.Discard())
	if err != nil {
		return nil, nil, fmt.Errorf("initialize Agent Sandbox Kubernetes helper: %w", err)
	}
	baseOpts.K8sHelper = k8sHelper

	factory := func(claimCtx context.Context) (ClaimedSandbox, error) {
		opts := baseOpts
		reqOpts, hasReqOpts := ClaimOptionsFromContext(claimCtx)
		if hasReqOpts {
			if strings.TrimSpace(reqOpts.WarmPoolName) != "" {
				opts.WarmPoolName = strings.TrimSpace(reqOpts.WarmPoolName)
			}
			if len(reqOpts.Labels) > 0 {
				cloned := make(map[string]string, len(reqOpts.Labels))
				maps.Copy(cloned, reqOpts.Labels)
				opts.Labels = cloned
			}
			if reqOpts.ReadyTimeout > 0 {
				opts.SandboxReadyTimeout = reqOpts.ReadyTimeout
			}
		}

		maxAttempts := 1
		if hasReqOpts && reqOpts.MaxRetries > 0 {
			maxAttempts = 1 + reqOpts.MaxRetries
		}

		var lastErr error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			reqAt := time.Now().UTC()
			sb, newErr := k8ssandbox.New(claimCtx, opts)
			if newErr != nil {
				return nil, newErr
			}
			openErr := sb.Open(claimCtx)
			if openErr == nil {
				fulfilledAt := time.Now().UTC()
				meta := inspectClaimMetadata(claimCtx, k8sHelper, opts.Namespace, opts.WarmPoolName, cfg.ColdPoolName, sb.ClaimName(), sb.SandboxName(), reqAt, fulfilledAt)
				return &sdkClaimedSandbox{
					Sandbox: sb,
					meta:    meta,
				}, nil
			}
			lastErr = openErr
			if claimCtx.Err() != nil || attempt == maxAttempts {
				break
			}
			select {
			case <-claimCtx.Done():
				return nil, claimCtx.Err()
			case <-time.After(time.Duration(attempt*250) * time.Millisecond):
			}
		}
		return nil, lastErr
	}

	return factory, k8sHelper, nil
}

type sdkClaimedSandbox struct {
	*k8ssandbox.Sandbox
	meta ClaimMetadata
}

func (s *sdkClaimedSandbox) ClaimMetadata() ClaimMetadata {
	return s.meta
}

func inspectClaimMetadata(
	ctx context.Context,
	k8s *k8ssandbox.K8sHelper,
	namespace, warmPoolName, coldPoolName, claimName, sandboxName string,
	reqAt, fulfilledAt time.Time,
) ClaimMetadata {
	meta := ClaimMetadata{
		WarmPoolName:     warmPoolName,
		ClaimRequestedAt: reqAt,
		ClaimFulfilledAt: fulfilledAt,
	}
	// Heuristic fallback for LaunchType before inspecting K8s labels:
	// In v1beta1, cold-created Sandboxes have sandboxName == claimName, while warm-adopted Sandboxes
	// keep their warm pool prefix (go-runtime-warmpool-xxxx != sandbox-claim-yyyy).
	if coldPoolName != "" && warmPoolName == coldPoolName {
		meta.LaunchType = "cold"
	} else if sandboxName != "" && claimName != "" {
		if sandboxName == claimName {
			meta.LaunchType = "cold"
		} else {
			meta.LaunchType = "warm"
		}
	}

	if k8s == nil {
		return meta
	}

	inspectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()

	if k8s.ExtensionsClient != nil && claimName != "" {
		if claimObj, err := k8s.ExtensionsClient.SandboxClaims(namespace).Get(inspectCtx, claimName, metav1.GetOptions{}); err == nil && claimObj != nil {
			if !claimObj.CreationTimestamp.IsZero() {
				t := claimObj.CreationTimestamp.UTC()
				meta.ClaimCreatedAt = &t
			}
		}
	}

	podName := sandboxName
	if k8s.AgentsClient != nil && sandboxName != "" {
		if sbObj, err := k8s.AgentsClient.Sandboxes(namespace).Get(inspectCtx, sandboxName, metav1.GetOptions{}); err == nil && sbObj != nil {
			if lt := strings.TrimSpace(sbObj.Labels["agents.x-k8s.io/launch-type"]); lt != "" {
				meta.LaunchType = lt
			}
			if annPod := strings.TrimSpace(sbObj.Annotations["agents.x-k8s.io/pod-name"]); annPod != "" {
				podName = annPod
			}
			for _, cond := range sbObj.Status.Conditions {
				if cond.Type == "Ready" && cond.Status == metav1.ConditionTrue && !cond.LastTransitionTime.IsZero() {
					t := cond.LastTransitionTime.UTC()
					meta.SandboxReadyAt = &t
				}
			}
		}
	}
	meta.PodName = podName

	if k8s.CoreClient != nil && podName != "" {
		if podObj, err := k8s.CoreClient.Pods(namespace).Get(inspectCtx, podName, metav1.GetOptions{}); err == nil && podObj != nil {
			meta.PodIP = podObj.Status.PodIP
			meta.NodeName = podObj.Spec.NodeName
			for _, cond := range podObj.Status.Conditions {
				if cond.Status != corev1.ConditionTrue || cond.LastTransitionTime.IsZero() {
					continue
				}
				t := cond.LastTransitionTime.UTC()
				switch cond.Type {
				case corev1.PodScheduled:
					meta.PodScheduledAt = &t
				case corev1.ContainersReady:
					meta.ContainerReadyAt = &t
				}
			}
		}
	}

	return meta
}

// Adapter implements execution.Executor using a ClaimFactory (backed by sigs.k8s.io/agent-sandbox/clients/go/sandbox).
type Adapter struct {
	claimFactory ClaimFactory
	readyTime    time.Duration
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

// SetReadyTimeout configures an explicit provisioning deadline for claiming a sandbox, separate from code execution timeout.
func (a *Adapter) SetReadyTimeout(d time.Duration) {
	a.readyTime = d
}

// Execute claims a fresh sandbox, uploads the Go source file, invokes the isolated in-sandbox Go compiler
// and runner, collects bounded output, and unconditionally cleans up the SandboxClaim.
func (a *Adapter) Execute(ctx context.Context, req execution.Request) (res execution.Result, retErr error) {
	start := time.Now()
	claimReqAt := time.Now().UTC()
	res.ClaimRequestedAt = &claimReqAt

	claimCtx := ctx
	var claimCancel context.CancelFunc
	readyTimeout := a.readyTime
	if reqOpts, ok := ClaimOptionsFromContext(ctx); ok && reqOpts.ReadyTimeout > 0 {
		readyTimeout = reqOpts.ReadyTimeout
	}
	if readyTimeout > 0 {
		claimCtx, claimCancel = context.WithTimeout(ctx, readyTimeout)
		defer claimCancel()
	}

	claimStart := time.Now()
	sb, err := a.claimFactory(claimCtx)
	provDur := time.Since(claimStart)
	res.ProvisioningDuration = provDur
	a.metrics.ObserveClaimDuration(provDur)
	if err != nil {
		failedLaunchType := "warm"
		if reqOpts, ok := ClaimOptionsFromContext(ctx); ok && strings.Contains(strings.ToLower(reqOpts.WarmPoolName), "cold") {
			failedLaunchType = "cold"
		}
		a.metrics.ObserveClaimDurationByType(failedLaunchType, provDur)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(claimCtx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return res, execution.NewError(execution.CategoryTimeout, "timed out provisioning sandbox claim", err)
		}
		return res, execution.NewError(execution.CategoryProvisioning, "failed to provision sandbox claim from warm pool", err)
	}

	fulfilledAt := time.Now().UTC()
	res.ClaimFulfilledAt = &fulfilledAt
	res.ClaimName = sb.ClaimName()
	res.SandboxName = sb.SandboxName()

	if mp, ok := sb.(MetadataProvider); ok {
		meta := mp.ClaimMetadata()
		res.WarmPoolName = meta.WarmPoolName
		res.LaunchType = meta.LaunchType
		res.PodName = meta.PodName
		res.PodIP = meta.PodIP
		res.NodeName = meta.NodeName
		if !meta.ClaimRequestedAt.IsZero() {
			t := meta.ClaimRequestedAt
			res.ClaimRequestedAt = &t
		}
		res.ClaimCreatedAt = meta.ClaimCreatedAt
		res.PodScheduledAt = meta.PodScheduledAt
		res.ContainerReadyAt = meta.ContainerReadyAt
		res.SandboxReadyAt = meta.SandboxReadyAt
		if !meta.ClaimFulfilledAt.IsZero() {
			t := meta.ClaimFulfilledAt
			res.ClaimFulfilledAt = &t
		}
	} else if res.SandboxName != "" && res.ClaimName != "" {
		if res.SandboxName == res.ClaimName {
			res.LaunchType = "cold"
		} else {
			res.LaunchType = "warm"
		}
	}
	launchType := res.LaunchType
	if launchType == "" {
		if reqOpts, ok := ClaimOptionsFromContext(ctx); ok && strings.Contains(strings.ToLower(reqOpts.WarmPoolName), "cold") {
			launchType = "cold"
		} else {
			launchType = "warm"
		}
		res.LaunchType = launchType
	}
	a.metrics.ObserveClaimDurationByType(launchType, provDur)

	defer func() {
		// Always use a detached context bounded by cleanupTime so canceled execution contexts still clean up claims.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), a.cleanupTime)
		defer cancel()

		cleanupStart := time.Now()
		closeErr := sb.Close(cleanupCtx)
		res.CleanupDuration = time.Since(cleanupStart)
		cleanupDone := time.Now().UTC()
		res.CleanupCompletedAt = &cleanupDone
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

	// Enforce a dedicated execution timeout budget for Write + Run so provisioning time never starves compilation/execution.
	runCtx := ctx
	var runCancel context.CancelFunc
	if req.Timeout > 0 {
		runCtx, runCancel = context.WithTimeout(ctx, req.Timeout)
		defer runCancel()
	}

	execStart := time.Now().UTC()
	res.ExecStartedAt = &execStart
	codeStart := time.Now()

	// Step 1: Upload the Go source code into the sandbox workspace root via the SDK's Write API.
	if err := sb.Write(runCtx, stagedFile, []byte(req.Source)); err != nil {
		res.CodeExecDuration = time.Since(codeStart)
		res.Duration = time.Since(start)
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(runCtx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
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
		res.CodeExecDuration = time.Since(codeStart)
		res.Duration = time.Since(start)
		return res, execution.NewError(execution.CategoryExecution, "failed to encode run-go command", err)
	}

	// Step 3: Execute inside the sandbox via the SDK's Run API.
	execRes, err := sb.Run(runCtx, cmdStr)
	res.CodeExecDuration = time.Since(codeStart)
	execDone := time.Now().UTC()
	res.ExecCompletedAt = &execDone
	res.Duration = time.Since(start)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(runCtx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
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
