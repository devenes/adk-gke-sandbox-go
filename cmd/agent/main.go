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
	"syscall"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/agent"
	"github.com/devenes/adk-gke-sandbox-go/internal/config"
	"github.com/devenes/adk-gke-sandbox-go/internal/execution"
	"github.com/devenes/adk-gke-sandbox-go/internal/logging"
	"github.com/devenes/adk-gke-sandbox-go/internal/metrics"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
	"github.com/devenes/adk-gke-sandbox-go/internal/sandbox"
)

func main() {
	var (
		mode                string
		filePath            string
		argsCSV             string
		prompt              string
		runtimeURL          string
		localRuntime        bool
		ociArchive          string
		ociBinary           string
		ociPlatforms        string
		ociRequireCacheSeed bool
	)

	flag.StringVar(&mode, "mode", "agent", "Execution mode: check | local-exec | verify-oci | agent")
	flag.StringVar(&filePath, "file", "examples/hello-go/main.go", "Go source file to execute in -mode=local-exec (local runtime/protocol test)")
	flag.StringVar(&argsCSV, "args", "", "Comma-separated arguments passed to the Go binary in -mode=local-exec")
	flag.StringVar(&prompt, "prompt", "", "Optional prompt to run once in -mode=agent")
	flag.StringVar(&runtimeURL, "runtime-url", "", "Optional HTTP base URL of an external sandbox-runtime server for -mode=local-exec")
	flag.BoolVar(&localRuntime, "local-runtime", false, "Use an in-process Go sandbox runtime server instead of a live GKE cluster")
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

	logger := logging.New(os.Stderr, cfg.LogLevel, cfg.LogFormat)
	recorder := metrics.NewRecorder(nil)
	policy := execution.Policy{
		DefaultTimeout: cfg.ExecutionTimeout,
		MaxTimeout:     cfg.MaxExecutionTimeout,
		MaxSourceBytes: cfg.MaxSourceBytes,
		MaxOutputBytes: cfg.MaxOutputBytes,
		MaxArgs:        16,
		MaxArgBytes:    1024,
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

	default:
		fmt.Fprintf(os.Stderr, "unknown -mode=%q (supported: check, local-exec, local-protocol, verify-oci, agent)\n", mode)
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
		claimFactory, err = sandbox.NewSDKClaimFactory(ctx, cfg)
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

	logger.Info("ADK Go Sandbox Agent is ready and awaiting requests",
		slog.String("model", cfg.GeminiModel),
		slog.String("vertex_location", cfg.Location),
		slog.String("sandbox_namespace", cfg.SandboxNamespace),
		slog.String("warm_pool", cfg.WarmPoolName),
	)

	if !localRuntime && cfg.SandboxMode == config.ModeSDK {
		go func() {
			selfCheckCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			const selfCheckSource = "package main\nimport \"fmt\"\nfunc main() {\n\tfmt.Println(\"adk-agent-startup-selfcheck-ok\")\n}\n"
			if _, selfErr := execSvc.Execute(selfCheckCtx, execution.Request{
				Source:  selfCheckSource,
				Timeout: 25 * time.Second,
			}); selfErr != nil {
				logger.Warn("startup sandbox self-check failed", slog.String("error", selfErr.Error()))
			} else {
				logger.Info("startup sandbox self-check succeeded")
			}
		}()
	}

	<-ctx.Done()
	return nil
}
