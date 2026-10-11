package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	stdruntime "runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/agent"
	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/loadtest"
	"github.com/devenes/adk-gke-sandbox-go/internal/logging"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/observatory"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
	"google.golang.org/adk/v2/model"
	k8ssandbox "sigs.k8s.io/agent-sandbox/clients/go/sandbox"
)

func main() {
	var (
		mode                string
		filePath            string
		argsCSV             string
		prompt              string
		runtimeURL          string
		localRuntime        bool
		listenAddr          string
		ociArchive          string
		ociBinary           string
		ociPlatforms        string
		ociRequireCacheSeed bool
	)

	flag.StringVar(&mode, "mode", "agent", "Execution mode: check | local-exec | verify-oci | agent | server | observatory")
	flag.StringVar(&filePath, "file", "examples/hello-go/main.go", "Go source file to execute in -mode=local-exec (local runtime/protocol test)")
	flag.StringVar(&argsCSV, "args", "", "Comma-separated arguments passed to the Go binary in -mode=local-exec")
	flag.StringVar(&prompt, "prompt", "", "Optional prompt to run once in -mode=agent")
	flag.StringVar(&runtimeURL, "runtime-url", "", "Optional HTTP base URL of an external sandbox-runtime server for -mode=local-exec")
	flag.BoolVar(&localRuntime, "local-runtime", false, "Use an in-process Go sandbox runtime server instead of a live GKE cluster")
	flag.StringVar(&listenAddr, "listen-addr", "", "Optional HTTP listen address override for -mode=server (defaults to OBSERVATORY_LISTEN_ADDR or :8080)")
	flag.StringVar(&ociArchive, "oci-archive", "", "Path to OCI Image Layout tar archive for -mode=verify-oci")
	flag.StringVar(&ociBinary, "oci-binary", "/usr/local/bin/agent", "Container binary path to inspect inside -mode=verify-oci archive")
	flag.StringVar(&ociPlatforms, "oci-platforms", "linux/amd64,linux/arm64", "Comma-separated required platforms for -mode=verify-oci")
	flag.BoolVar(&ociRequireCacheSeed, "oci-require-gocache-seed", false, "Require platform-matched /usr/local/share/gocache-seed/.seed-platform in -mode=verify-oci")
	flag.Parse()

	cfg, err := config.FromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "configuration error: %v\n", err)
		os.Exit(1)
	}
	if strings.TrimSpace(listenAddr) != "" {
		cfg.ObservatoryListenAddr = strings.TrimSpace(listenAddr)
	}

	logger := logging.New(os.Stderr, cfg.LogLevel, cfg.LogFormat)
	recorder := metrics.NewRecorder(nil)
	policy := execution.Policy{
		DefaultTimeout:      cfg.ExecutionTimeout,
		MaxTimeout:          cfg.MaxExecutionTimeout,
		ProvisioningTimeout: cfg.SandboxReadyTimeout,
		MaxSourceBytes:      cfg.MaxSourceBytes,
		MaxOutputBytes:      cfg.MaxOutputBytes,
		MaxArgs:             16,
		MaxArgBytes:         1024,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch mode {
	case "check":
		if err := runCheck(cfg, policy, recorder, logger); err != nil {
			logger.Error("configuration check failed", slog.String("error", err.Error()))
			os.Exit(1)
		}
		fmt.Printf("agent configuration and ADK tool registration check passed (platform=%s/%s)\n", stdruntime.GOOS, stdruntime.GOARCH)

	case "local-exec", "local-protocol":
		if err := runLocalExec(ctx, filePath, argsCSV, runtimeURL, policy, recorder, logger); err != nil {
			logger.Error("local runtime/protocol test failed", slog.String("error", err.Error()))
			os.Exit(1)
		}

	case "verify-oci":
		if err := runVerifyOCI(ociArchive, ociBinary, ociPlatforms, ociRequireCacheSeed); err != nil {
			logger.Error("OCI multi-platform manifest verification failed", slog.String("error", err.Error()))
			os.Exit(1)
		}

	case "agent":
		if err := runAgent(ctx, cfg, policy, recorder, logger, prompt, localRuntime); err != nil {
			logger.Error("agent execution failed", slog.String("error", err.Error()))
			os.Exit(1)
		}

	case "server", "observatory":
		if err := runObservatoryServer(ctx, cfg, policy, recorder, logger, localRuntime); err != nil {
			logger.Error("observatory server failed", slog.String("error", err.Error()))
			os.Exit(1)
		}

	default:
		fmt.Fprintf(os.Stderr, "unknown -mode=%q (supported: check, local-exec, local-protocol, verify-oci, agent, server, observatory)\n", mode)
		os.Exit(2)
	}
}

func runVerifyOCI(archivePath, binaryPath, platformsCSV string, requireCacheSeed bool) error {
	if strings.TrimSpace(archivePath) == "" {
		return errors.New("-oci-archive is required for -mode=verify-oci")
	}
	var platforms []string
	for _, p := range strings.Split(platformsCSV, ",") {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			platforms = append(platforms, trimmed)
		}
	}
	if len(platforms) == 0 {
		return errors.New("-oci-platforms must specify at least one platform")
	}
	rep, err := runtime.VerifyMultiArchOCIArchive(archivePath, binaryPath, platforms, requireCacheSeed)
	if err != nil {
		return err
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(rep)
}

func runCheck(cfg config.Config, policy execution.Policy, recorder *metrics.Recorder, logger *slog.Logger) error {
	if _, err := sandbox.BuildSDKOptions(cfg); err != nil {
		return fmt.Errorf("build SDK options: %w", err)
	}
	noopFactory := func(_ context.Context) (sandbox.ClaimedSandbox, error) {
		return nil, errors.New("noop claim factory")
	}
	adapter, err := sandbox.NewAdapter(noopFactory, cfg.CleanupTimeout, recorder, logger)
	if err != nil {
		return err
	}
	svc, err := execution.NewService(adapter, policy, recorder, logger)
	if err != nil {
		return err
	}
	if _, _, err := agent.NewExecuteGoTool(svc); err != nil {
		return fmt.Errorf("register ADK tool: %w", err)
	}
	return nil
}

func runLocalExec(ctx context.Context, filePath, argsCSV, runtimeURL string, policy execution.Policy, recorder *metrics.Recorder, logger *slog.Logger) error {
	sourceBytes, err := os.ReadFile(filePath)
	if err != nil {
		return fmt.Errorf("read source file %q: %w", filePath, err)
	}

	var claimFactory sandbox.ClaimFactory
	if strings.TrimSpace(runtimeURL) != "" {
		claimFactory = sandbox.NewDirectHTTPClaimFactory(strings.TrimSpace(runtimeURL), nil)
	} else {
		rtCfg := runtime.DefaultConfig()
		workDir, err := os.MkdirTemp("", "adk-local-runtime-*")
		if err != nil {
			return fmt.Errorf("create temp workspace: %w", err)
		}
		defer func() {
			_ = os.RemoveAll(workDir)
		}()
		rtCfg.WorkspaceDir = workDir
		rtCfg.DefaultTimeout = policy.DefaultTimeout
		rtCfg.MaxTimeout = policy.MaxTimeout
		rtCfg.MaxUploadBytes = int64(policy.MaxSourceBytes)
		rtCfg.MaxOutputBytes = policy.MaxOutputBytes

		rtServer, err := runtime.NewServer(rtCfg, logger)
		if err != nil {
			return fmt.Errorf("create local runtime server: %w", err)
		}
		ts := httptest.NewServer(rtServer.Handler())
		defer ts.Close()

		claimFactory = sandbox.NewDirectHTTPClaimFactory(ts.URL, ts.Client())
	}
	adapter, err := sandbox.NewAdapter(claimFactory, 10*time.Second, recorder, logger)
	if err != nil {
		return err
	}
	svc, err := execution.NewService(adapter, policy, recorder, logger)
	if err != nil {
		return err
	}
	_, toolHandler, err := agent.NewExecuteGoTool(svc)
	if err != nil {
		return err
	}

	var args []string
	if strings.TrimSpace(argsCSV) != "" {
		for _, part := range strings.Split(argsCSV, ",") {
			args = append(args, strings.TrimSpace(part))
		}
	}

	out, err := toolHandler.Handle(ctx, agent.ToolInput{
		Source: string(sourceBytes),
		Args:   args,
	})
	if err != nil {
		return err
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(out); err != nil {
		return err
	}
	if out.ErrorCategory != "" {
		return fmt.Errorf("execution failed with category %s: %s", out.ErrorCategory, out.ErrorMessage)
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("program exited with non-zero code %d", out.ExitCode)
	}
	return nil
}

func runAgent(
	ctx context.Context,
	cfg config.Config,
	policy execution.Policy,
	recorder *metrics.Recorder,
	logger *slog.Logger,
	prompt string,
	localRuntime bool,
) error {
	if err := cfg.ValidateForVertex(); err != nil {
		return err
	}

	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", recorder.Handler())
	metricsMux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	metricsSrv := &http.Server{
		Addr:              cfg.MetricsListenAddr,
		Handler:           metricsMux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logger.Info("starting observability HTTP server", slog.String("addr", cfg.MetricsListenAddr))
		if err := metricsSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("observability HTTP server error", slog.String("error", err.Error()))
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = metricsSrv.Shutdown(shutdownCtx)
	}()

	var claimFactory sandbox.ClaimFactory
	var k8sHelper *k8ssandbox.K8sHelper
	var cleanupFunc func()
	if localRuntime || cfg.SandboxMode == config.ModeHTTP {
		rtCfg := runtime.DefaultConfig()
		workDir, err := os.MkdirTemp("", "adk-agent-runtime-*")
		if err != nil {
			return err
		}
		rtCfg.WorkspaceDir = workDir
		rtSrv, err := runtime.NewServer(rtCfg, logger)
		if err != nil {
			_ = os.RemoveAll(workDir)
			return err
		}
		ts := httptest.NewServer(rtSrv.Handler())
		cleanupFunc = func() {
			ts.Close()
			_ = os.RemoveAll(workDir)
		}
		claimFactory = sandbox.NewDirectHTTPClaimFactory(ts.URL, ts.Client())
	} else {
		var err error
		claimFactory, k8sHelper, err = sandbox.NewSDKClaimFactoryWithHelper(ctx, cfg)
		if err != nil {
			return err
		}
	}
	if cleanupFunc != nil {
		defer cleanupFunc()
	}

	adapter, err := sandbox.NewAdapter(claimFactory, cfg.CleanupTimeout, recorder, logger)
	if err != nil {
		return err
	}
	execSvc, err := execution.NewService(adapter, policy, recorder, logger)
	if err != nil {
		return err
	}

	llmModel, err := agent.NewVertexModel(ctx, cfg)
	if err != nil {
		return err
	}
	adkAgent, _, err := agent.NewAgent(llmModel, execSvc)
	if err != nil {
		return err
	}

	if strings.TrimSpace(prompt) != "" {
		resp, err := agent.RunPrompt(ctx, adkAgent, prompt)
		if err != nil {
			return err
		}
		fmt.Println(resp)
		return nil
	}

	// Start the Agent Sandbox Observatory HTTP server on cfg.ObservatoryListenAddr (default :8080)
	inspector := observatory.NewClusterInspector(cfg, k8sHelper, recorder, localRuntime)
	obsServer, obsErr := observatory.NewServer(ctx, observatory.ServerOptions{
		Config:       cfg,
		Inspector:    inspector,
		ClaimFactory: claimFactory,
		LLM:          llmModel,
		Policy:       policy,
		Recorder:     recorder,
		Logger:       logger,
	})
	if obsErr == nil && cfg.ObservatoryListenAddr != "" && cfg.ObservatoryListenAddr != cfg.MetricsListenAddr {
		obsHTTP := &http.Server{
			Addr:              cfg.ObservatoryListenAddr,
			Handler:           obsServer.Handler(),
			ReadHeaderTimeout: 10 * time.Second,
		}
		go func() {
			logger.Info("starting Agent Sandbox Observatory UI & API server", slog.String("addr", cfg.ObservatoryListenAddr))
			if err := obsHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Error("observatory UI server error", slog.String("error", err.Error()))
			}
		}()
		defer func() {
			shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = obsHTTP.Shutdown(shutdownCtx)
		}()
	}

	logger.Info("ADK Go Sandbox Agent is ready and awaiting requests",
		slog.String("model", cfg.GeminiModel),
		slog.String("vertex_location", cfg.Location),
		slog.String("sandbox_namespace", cfg.SandboxNamespace),
		slog.String("warm_pool", cfg.WarmPoolName),
	)

	if !localRuntime && cfg.SandboxMode == config.ModeSDK {
		go runContinuousSandboxCanary(ctx, cfg, execSvc, inspector, obsServer, recorder, logger)
	}

	<-ctx.Done()
	return nil
}

func runContinuousSandboxCanary(
	ctx context.Context,
	cfg config.Config,
	execSvc *execution.Service,
	inspector *observatory.ClusterInspector,
	obsServer *observatory.Server,
	recorder *metrics.Recorder,
	logger *slog.Logger,
) {
	const selfCheckSource = "package main\nimport \"fmt\"\nfunc main() {\n\tfmt.Println(\"adk-agent-startup-selfcheck-ok\")\n}\n"

	runProbe := func(poolName, launchType, strategy string) {
		probeCtx, cancel := context.WithTimeout(ctx, cfg.SandboxReadyTimeout+30*time.Second)
		defer cancel()
		probeCtx = sandbox.WithClaimOptions(probeCtx, sandbox.ClaimRequestOptions{
			WarmPoolName: poolName,
			ReadyTimeout: cfg.SandboxReadyTimeout,
			Labels: map[string]string{
				"app.kubernetes.io/managed-by": "adk-agent-canary",
				"observatory.adk.dev/strategy": strategy,
			},
		})
		if _, err := execSvc.Execute(probeCtx, execution.Request{
			Source:  selfCheckSource,
			Timeout: 25 * time.Second,
		}); err != nil {
			logger.Warn("sandbox canary probe failed",
				slog.String("pool", poolName),
				slog.String("launch_type", launchType),
				slog.String("error", err.Error()),
			)
		} else {
			if recorder != nil {
				recorder.RecordBenchmarkTask(strategy, launchType, "success")
			}
			logger.Info("sandbox canary probe succeeded",
				slog.String("pool", poolName),
				slog.String("launch_type", launchType),
			)
		}
	}

	// 1. Immediate startup warm-pool self-check.
	runProbe(cfg.WarmPoolName, "warm", "warm-pool")

	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()

	var coldRunning atomic.Bool
	tick := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick++
			if (obsServer != nil && obsServer.HasActiveRun()) || (inspector != nil && inspector.LastActiveClaims() > 3) {
				continue
			}
			// Warm-pool probe every 30s keeps warm claim latency, execution rate/duration, cleanup, and router metrics fresh.
			runProbe(cfg.WarmPoolName, "warm", "warm-pool")

			// Cold-start probe on tick 1 (T+30s, right after first GMP scrape) and every 3rd tick (90s)
			// keeps cold-start claim latency and active_executions metrics continuously populated.
			if cfg.ColdPoolName != "" && tick%3 == 1 {
				if coldRunning.CompareAndSwap(false, true) {
					go func() {
						defer coldRunning.Store(false)
						runProbe(cfg.ColdPoolName, "cold", "cold-start")
					}()
				}
			}
		}
	}
}

func runObservatoryServer(
	ctx context.Context,
	cfg config.Config,
	policy execution.Policy,
	recorder *metrics.Recorder,
	logger *slog.Logger,
	localRuntime bool,
) error {
	if config.IsPlaceholderProjectID(cfg.ProjectID) {
		cfg.ProjectID = ""
	}

	var claimFactory sandbox.ClaimFactory
	var k8sHelper *k8ssandbox.K8sHelper
	var cleanupFunc func()

	if localRuntime || cfg.SandboxMode == config.ModeHTTP {
		rtCfg := runtime.DefaultConfig()
		workDir, err := os.MkdirTemp("", "adk-observatory-runtime-*")
		if err != nil {
			return err
		}
		rtCfg.WorkspaceDir = workDir
		rtSrv, err := runtime.NewServer(rtCfg, logger)
		if err != nil {
			_ = os.RemoveAll(workDir)
			return err
		}
		ts := httptest.NewServer(rtSrv.Handler())
		cleanupFunc = func() {
			ts.Close()
			_ = os.RemoveAll(workDir)
		}
		claimFactory = sandbox.NewDirectHTTPClaimFactory(ts.URL, ts.Client())
	} else {
		// When running outside the GKE cluster with the default in-cluster router URL, automatically establish a port-forward bridge.
		if cfg.RouterBearerToken == "" && cfg.RouterTokenFile == "" && strings.Contains(cfg.RouterURL, ".svc.cluster.local") {
			bridge, pfErr := loadtest.StartPortForwardBridge(
				ctx,
				cfg.SandboxNamespace,
				"sandbox-router-svc",
				"adk-agent-ksa",
				cfg.RouterAudience,
			)
			if pfErr != nil {
				logger.Warn("could not start automatic port-forward bridge to sandbox-router-svc", slog.String("error", pfErr.Error()))
			} else {
				cleanupFunc = func() {
					_ = bridge.Close()
				}
				cfg.RouterURL = bridge.LocalURL
				cfg.RouterBearerToken = bridge.Token
				logger.Info("established local port-forward bridge to GKE sandbox-router-svc", slog.String("local_url", bridge.LocalURL))
			}
		}

		var err error
		claimFactory, k8sHelper, err = sandbox.NewSDKClaimFactoryWithHelper(ctx, cfg)
		if err != nil {
			logger.Warn("could not initialize live GKE SDK claim factory; running in inspection/disconnected mode", slog.String("error", err.Error()))
		}
	}
	if cleanupFunc != nil {
		defer cleanupFunc()
	}

	var llmModel model.LLM
	if err := cfg.ValidateForVertex(); err == nil {
		if m, mErr := agent.NewVertexModel(ctx, cfg); mErr == nil {
			llmModel = m
		} else {
			logger.Warn("Vertex AI Gemini model initialization skipped", slog.String("error", mErr.Error()))
		}
	}

	inspector := observatory.NewClusterInspector(cfg, k8sHelper, recorder, localRuntime)
	obsServer, err := observatory.NewServer(ctx, observatory.ServerOptions{
		Config:       cfg,
		Inspector:    inspector,
		ClaimFactory: claimFactory,
		LLM:          llmModel,
		Policy:       policy,
		Recorder:     recorder,
		Logger:       logger,
	})
	if err != nil {
		return err
	}

	httpSrv := &http.Server{
		Addr:              cfg.ObservatoryListenAddr,
		Handler:           obsServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		logger.Info("Agent Sandbox Observatory listening",
			slog.String("addr", cfg.ObservatoryListenAddr),
			slog.String("url", fmt.Sprintf("http://localhost%s", cfg.ObservatoryListenAddr)),
			slog.String("namespace", cfg.SandboxNamespace),
			slog.String("warm_pool", cfg.WarmPoolName),
			slog.String("cold_pool", cfg.ColdPoolName),
		)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("observatory HTTP server failed", slog.String("error", err.Error()))
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return httpSrv.Shutdown(shutdownCtx)
}
