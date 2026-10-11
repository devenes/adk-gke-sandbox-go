package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	stdruntime "runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/devenes/adk-gke-sandbox-go/internal/logging"
	"github.com/devenes/adk-gke-sandbox-go/internal/runtime"
)

func main() {
	var checkOnly bool
	flag.BoolVar(&checkOnly, "check", false, "Validate runtime configuration and Go compiler availability, then exit")
	flag.Parse()

	logger := logging.New(os.Stdout, envOrDefault("LOG_LEVEL", "INFO"), envOrDefault("LOG_FORMAT", "json"))

	cfg := runtime.DefaultConfig()
	if addr := os.Getenv("SANDBOX_RUNTIME_LISTEN_ADDR"); addr != "" {
		cfg.ListenAddr = addr
	}
	if dir := os.Getenv("SANDBOX_RUNTIME_WORKSPACE_DIR"); dir != "" {
		cfg.WorkspaceDir = dir
	}
	if goBin := os.Getenv("SANDBOX_RUNTIME_GO_BINARY"); goBin != "" {
		cfg.GoBinary = goBin
	}
	if v := os.Getenv("SANDBOX_RUNTIME_DEFAULT_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.DefaultTimeout = d
		}
	}
	if v := os.Getenv("SANDBOX_RUNTIME_MAX_TIMEOUT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			cfg.MaxTimeout = d
		}
	}
	if v := os.Getenv("SANDBOX_RUNTIME_MAX_UPLOAD_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
			cfg.MaxUploadBytes = n
		}
	}
	if v := os.Getenv("SANDBOX_RUNTIME_MAX_OUTPUT_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.MaxOutputBytes = n
		}
	}

	srv, err := runtime.NewServer(cfg, logger)
	if err != nil {
		logger.Error("failed to initialize sandbox runtime server", slog.String("error", err.Error()))
		os.Exit(1)
	}

	if checkOnly {
		if _, statErr := os.Stat(cfg.GoBinary); statErr != nil {
			logger.Error("go compiler binary not found", slog.String("go_binary", cfg.GoBinary), slog.String("error", statErr.Error()))
			os.Exit(1)
		}
		if err := runtime.VerifyGoToolchainPlatform(cfg.GoBinary, stdruntime.GOOS, stdruntime.GOARCH); err != nil {
			logger.Error("go compiler platform mismatch", slog.String("go_binary", cfg.GoBinary), slog.String("error", err.Error()))
			os.Exit(1)
		}
		if err := runtime.ValidateGoCacheSeedDir(runtime.PrewarmedGoCacheSeedDir, stdruntime.GOOS, stdruntime.GOARCH, stdruntime.Version()); err != nil {
			logger.Error("gocache seed validation failed", slog.String("error", err.Error()))
			os.Exit(1)
		}
		fmt.Printf("sandbox-runtime check ok (platform=%s/%s, listen=%s, workspace=%s, go=%s)\n", stdruntime.GOOS, stdruntime.GOARCH, cfg.ListenAddr, cfg.WorkspaceDir, cfg.GoBinary)
		return
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      cfg.MaxTimeout + 15*time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting Go sandbox runtime server",
			slog.String("listen_addr", cfg.ListenAddr),
			slog.String("workspace_dir", cfg.WorkspaceDir),
			slog.String("go_binary", cfg.GoBinary),
		)
		if serveErr := httpServer.ListenAndServe(); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutting down Go sandbox runtime server")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = httpServer.Shutdown(shutdownCtx)
	case serveErr := <-errCh:
		if serveErr != nil {
			logger.Error("sandbox runtime server failed", slog.String("error", serveErr.Error()))
			os.Exit(1)
		}
	}
}

func envOrDefault(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
