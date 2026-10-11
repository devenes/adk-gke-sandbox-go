package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/joho/godotenv"
)

const (
	ModeSDK  = "sdk"
	ModeHTTP = "http"

	ConnectivityDirect           = "direct"
	ConnectivityPortForward      = "port-forward"
	ConnectivityInClusterService = "in-cluster-service"

	PlaceholderProjectID = "your-gcp-project-id"
	DefaultDotenvPath    = ".env"
)

// Config holds the runtime configuration for the ADK agent and sandbox execution adapter.
type Config struct {
	ProjectID   string
	Location    string
	GeminiModel string

	SandboxMode      string
	SandboxNamespace string
	WarmPoolName     string
	ColdPoolName     string
	TemplateName     string

	Connectivity        string
	RouterURL           string
	ServerPort          int
	DisablePodIPRouting bool
	RouterAudience      string
	RouterTokenFile     string
	RouterBearerToken   string

	KubeQPS   float32
	KubeBurst int

	ClaimTTL            time.Duration
	ExecutionTimeout    time.Duration
	MaxExecutionTimeout time.Duration
	CleanupTimeout      time.Duration
	SandboxReadyTimeout time.Duration

	MaxSourceBytes int
	MaxOutputBytes int

	MetricsListenAddr     string
	ObservatoryListenAddr string
	BenchmarkStorePath    string
	LogLevel              string
	LogFormat             string
}

// Default returns a Config populated with safe, conservative defaults.
func Default() Config {
	return Config{
		Location:              "us-central1",
		GeminiModel:           "gemini-2.5-flash",
		SandboxMode:           ModeSDK,
		SandboxNamespace:      "agent-sandbox",
		WarmPoolName:          "go-runtime-warmpool",
		ColdPoolName:          "go-runtime-coldpool",
		TemplateName:          "go-runtime-template",
		Connectivity:          ConnectivityDirect,
		RouterURL:             "http://sandbox-router-svc.agent-sandbox.svc.cluster.local:8080",
		ServerPort:            8888,
		DisablePodIPRouting:   true,
		RouterAudience:        "sandbox-router",
		KubeQPS:               100,
		KubeBurst:             200,
		ClaimTTL:              5 * time.Minute,
		ExecutionTimeout:      15 * time.Second,
		MaxExecutionTimeout:   60 * time.Second,
		CleanupTimeout:        30 * time.Second,
		SandboxReadyTimeout:   60 * time.Second,
		MaxSourceBytes:        64 * 1024, // 64 KiB
		MaxOutputBytes:        32 * 1024, // 32 KiB
		MetricsListenAddr:     ":9090",
		ObservatoryListenAddr: ":8080",
		BenchmarkStorePath:    "data/benchmark-history.json",
		LogLevel:              "INFO",
		LogFormat:             "json",
	}
}

// FromEnv loads configuration from process environment variables and an optional local .env file
// (explicit process environment variables take precedence over .env values).
func FromEnv() (Config, error) {
	dotenvPath := DefaultDotenvPath
	if customPath, ok := os.LookupEnv("ENV_FILE"); ok && strings.TrimSpace(customPath) != "" {
		dotenvPath = strings.TrimSpace(customPath)
	}
	return FromEnvWithDotenv(dotenvPath, os.LookupEnv)
}

// FromEnvWithDotenv loads configuration using envLookup first and falls back to values parsed
// from dotenvPath if the file exists. Missing dotenv files are ignored.
func FromEnvWithDotenv(dotenvPath string, envLookup func(string) (string, bool)) (Config, error) {
	var dotenvMap map[string]string
	if trimmed := strings.TrimSpace(dotenvPath); trimmed != "" {
		parsed, err := godotenv.Read(trimmed)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return Default(), fmt.Errorf("read dotenv file %q: %w", trimmed, err)
			}
		} else {
			dotenvMap = parsed
		}
	}

	return FromLookup(func(key string) (string, bool) {
		if envLookup != nil {
			if v, ok := envLookup(key); ok && strings.TrimSpace(v) != "" {
				return v, true
			}
		}
		if dotenvMap != nil {
			if v, ok := dotenvMap[key]; ok && strings.TrimSpace(v) != "" {
				return v, true
			}
		}
		return "", false
	})
}

// FromLookup loads configuration using the provided lookup function and validates it.
func FromLookup(lookup func(string) (string, bool)) (Config, error) {
	cfg := Default()

	getString := func(key string, target *string) {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			*target = strings.TrimSpace(v)
		}
	}

	getString("GOOGLE_CLOUD_PROJECT", &cfg.ProjectID)
	getString("GOOGLE_CLOUD_LOCATION", &cfg.Location)
	getString("GEMINI_MODEL", &cfg.GeminiModel)
	getString("SANDBOX_MODE", &cfg.SandboxMode)
	getString("SANDBOX_NAMESPACE", &cfg.SandboxNamespace)
	getString("SANDBOX_WARM_POOL_NAME", &cfg.WarmPoolName)
	getString("SANDBOX_COLD_POOL_NAME", &cfg.ColdPoolName)
	getString("SANDBOX_TEMPLATE_NAME", &cfg.TemplateName)
	getString("SANDBOX_CONNECTIVITY", &cfg.Connectivity)
	getString("SANDBOX_ROUTER_URL", &cfg.RouterURL)
	getString("SANDBOX_ROUTER_AUDIENCE", &cfg.RouterAudience)
	getString("SANDBOX_ROUTER_TOKEN_FILE", &cfg.RouterTokenFile)
	getString("SANDBOX_ROUTER_BEARER_TOKEN", &cfg.RouterBearerToken)
	getString("METRICS_LISTEN_ADDR", &cfg.MetricsListenAddr)
	getString("OBSERVATORY_LISTEN_ADDR", &cfg.ObservatoryListenAddr)
	getString("BENCHMARK_STORE_PATH", &cfg.BenchmarkStorePath)
	getString("LOG_LEVEL", &cfg.LogLevel)
	getString("LOG_FORMAT", &cfg.LogFormat)

	var parseErrs []error

	parseInt := func(key string, target *int) {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				parseErrs = append(parseErrs, fmt.Errorf("invalid integer for %s=%q: %w", key, v, err))
				return
			}
			*target = n
		}
	}

	parseBool := func(key string, target *bool) {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			b, err := strconv.ParseBool(strings.TrimSpace(v))
			if err != nil {
				parseErrs = append(parseErrs, fmt.Errorf("invalid boolean for %s=%q: %w", key, v, err))
				return
			}
			*target = b
		}
	}

	parseFloat32 := func(key string, target *float32) {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 32)
			if err != nil {
				parseErrs = append(parseErrs, fmt.Errorf("invalid float for %s=%q: %w", key, v, err))
				return
			}
			*target = float32(f)
		}
	}

	parseDuration := func(key string, target *time.Duration) {
		if v, ok := lookup(key); ok && strings.TrimSpace(v) != "" {
			d, err := time.ParseDuration(strings.TrimSpace(v))
			if err != nil {
				parseErrs = append(parseErrs, fmt.Errorf("invalid duration for %s=%q: %w", key, v, err))
				return
			}
			*target = d
		}
	}

	parseInt("SANDBOX_SERVER_PORT", &cfg.ServerPort)
	parseInt("MAX_SOURCE_BYTES", &cfg.MaxSourceBytes)
	parseInt("MAX_OUTPUT_BYTES", &cfg.MaxOutputBytes)
	parseInt("KUBE_CLIENT_BURST", &cfg.KubeBurst)
	parseFloat32("KUBE_CLIENT_QPS", &cfg.KubeQPS)

	parseBool("SANDBOX_DISABLE_POD_IP_ROUTING", &cfg.DisablePodIPRouting)

	parseDuration("SANDBOX_CLAIM_TTL", &cfg.ClaimTTL)
	parseDuration("EXECUTION_TIMEOUT", &cfg.ExecutionTimeout)
	parseDuration("MAX_EXECUTION_TIMEOUT", &cfg.MaxExecutionTimeout)
	parseDuration("CLEANUP_TIMEOUT", &cfg.CleanupTimeout)
	parseDuration("SANDBOX_READY_TIMEOUT", &cfg.SandboxReadyTimeout)

	if len(parseErrs) > 0 {
		return cfg, errors.Join(parseErrs...)
	}

	if err := cfg.Validate(); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// Validate checks configuration invariants that apply to all local and cluster modes.
func (c Config) Validate() error {
	var errs []error

	if c.SandboxMode != ModeSDK && c.SandboxMode != ModeHTTP {
		errs = append(errs, fmt.Errorf("SANDBOX_MODE must be %q or %q, got %q", ModeSDK, ModeHTTP, c.SandboxMode))
	}

	if !IsValidDNSLabel(c.SandboxNamespace) {
		errs = append(errs, fmt.Errorf("SANDBOX_NAMESPACE %q is not a valid RFC 1123 DNS label", c.SandboxNamespace))
	}
	if !IsValidDNSLabel(c.WarmPoolName) {
		errs = append(errs, fmt.Errorf("SANDBOX_WARM_POOL_NAME %q is not a valid RFC 1123 DNS label", c.WarmPoolName))
	}
	if c.ColdPoolName != "" && !IsValidDNSLabel(c.ColdPoolName) {
		errs = append(errs, fmt.Errorf("SANDBOX_COLD_POOL_NAME %q is not a valid RFC 1123 DNS label", c.ColdPoolName))
	}
	if !IsValidDNSLabel(c.TemplateName) {
		errs = append(errs, fmt.Errorf("SANDBOX_TEMPLATE_NAME %q is not a valid RFC 1123 DNS label", c.TemplateName))
	}

	switch c.Connectivity {
	case ConnectivityDirect, ConnectivityPortForward, ConnectivityInClusterService:
	default:
		errs = append(errs, fmt.Errorf("SANDBOX_CONNECTIVITY must be %q, %q, or %q, got %q",
			ConnectivityDirect, ConnectivityPortForward, ConnectivityInClusterService, c.Connectivity))
	}

	if c.Connectivity == ConnectivityDirect || c.SandboxMode == ModeHTTP {
		if err := validateHTTPURL(c.RouterURL); err != nil {
			errs = append(errs, fmt.Errorf("SANDBOX_ROUTER_URL invalid: %w", err))
		}
	}
	if c.Connectivity == ConnectivityDirect && strings.TrimSpace(c.RouterAudience) == "" {
		errs = append(errs, errors.New("SANDBOX_ROUTER_AUDIENCE must not be empty when SANDBOX_CONNECTIVITY=direct"))
	}

	if c.ServerPort < 1 || c.ServerPort > 65535 {
		errs = append(errs, fmt.Errorf("SANDBOX_SERVER_PORT must be in [1, 65535], got %d", c.ServerPort))
	}

	if c.ExecutionTimeout <= 0 {
		errs = append(errs, errors.New("EXECUTION_TIMEOUT must be > 0"))
	}
	if c.MaxExecutionTimeout <= 0 {
		errs = append(errs, errors.New("MAX_EXECUTION_TIMEOUT must be > 0"))
	}
	if c.ExecutionTimeout > c.MaxExecutionTimeout {
		errs = append(errs, fmt.Errorf("EXECUTION_TIMEOUT (%s) must not exceed MAX_EXECUTION_TIMEOUT (%s)",
			c.ExecutionTimeout, c.MaxExecutionTimeout))
	}
	if c.CleanupTimeout <= 0 {
		errs = append(errs, errors.New("CLEANUP_TIMEOUT must be > 0"))
	}
	if c.SandboxReadyTimeout <= 0 {
		errs = append(errs, errors.New("SANDBOX_READY_TIMEOUT must be > 0"))
	}
	if c.ClaimTTL < 0 {
		errs = append(errs, errors.New("SANDBOX_CLAIM_TTL must not be negative"))
	}

	if c.MaxSourceBytes < 64 || c.MaxSourceBytes > 4<<20 {
		errs = append(errs, fmt.Errorf("MAX_SOURCE_BYTES must be between 64 and 4194304 bytes, got %d", c.MaxSourceBytes))
	}
	if c.MaxOutputBytes < 256 || c.MaxOutputBytes > 8<<20 {
		errs = append(errs, fmt.Errorf("MAX_OUTPUT_BYTES must be between 256 and 8388608 bytes, got %d", c.MaxOutputBytes))
	}

	switch strings.ToUpper(c.LogLevel) {
	case "DEBUG", "INFO", "WARN", "ERROR":
	default:
		errs = append(errs, fmt.Errorf("LOG_LEVEL must be DEBUG, INFO, WARN, or ERROR, got %q", c.LogLevel))
	}

	switch strings.ToLower(c.LogFormat) {
	case "json", "text":
	default:
		errs = append(errs, fmt.Errorf("LOG_FORMAT must be json or text, got %q", c.LogFormat))
	}

	return errors.Join(errs...)
}

// IsPlaceholderProjectID reports whether projectID is empty or a template placeholder.
func IsPlaceholderProjectID(projectID string) bool {
	switch strings.TrimSpace(projectID) {
	case "", PlaceholderProjectID, "PROJECT_ID", "REPLACE_WITH_PROJECT_ID":
		return true
	default:
		return false
	}
}

// ValidateProjectID checks that ProjectID is set to a real, non-placeholder GCP project ID.
func (c Config) ValidateProjectID() error {
	if IsPlaceholderProjectID(c.ProjectID) {
		return errors.New("GOOGLE_CLOUD_PROJECT must be set to a real GCP project ID (configure it in .env or export GOOGLE_CLOUD_PROJECT)")
	}
	return nil
}

// ValidateForVertex checks additional fields required when calling Gemini on Vertex AI.
func (c Config) ValidateForVertex() error {
	var errs []error
	if err := c.Validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.ValidateProjectID(); err != nil {
		errs = append(errs, err)
	}
	if strings.TrimSpace(c.Location) == "" {
		errs = append(errs, errors.New("GOOGLE_CLOUD_LOCATION must be set for Vertex AI mode"))
	}
	if strings.TrimSpace(c.GeminiModel) == "" {
		errs = append(errs, errors.New("GEMINI_MODEL must be set for Vertex AI mode"))
	}
	return errors.Join(errs...)
}

// RedactedMap returns a diagnostic map with secrets redacted.
func (c Config) RedactedMap() map[string]any {
	hasBearer := c.RouterBearerToken != ""
	project := c.ProjectID
	if project == "" {
		project = "<unset>"
	}
	return map[string]any{
		"google_cloud_project":           project,
		"google_cloud_location":          c.Location,
		"gemini_model":                   c.GeminiModel,
		"sandbox_mode":                   c.SandboxMode,
		"sandbox_namespace":              c.SandboxNamespace,
		"sandbox_warm_pool_name":         c.WarmPoolName,
		"sandbox_cold_pool_name":         c.ColdPoolName,
		"sandbox_template_name":          c.TemplateName,
		"sandbox_connectivity":           c.Connectivity,
		"sandbox_router_url":             c.RouterURL,
		"sandbox_server_port":            c.ServerPort,
		"sandbox_disable_pod_ip_routing": c.DisablePodIPRouting,
		"sandbox_router_audience":        c.RouterAudience,
		"sandbox_router_token_file":      c.RouterTokenFile,
		"router_bearer_token_set":        hasBearer,
		"kube_client_qps":                c.KubeQPS,
		"kube_client_burst":              c.KubeBurst,
		"claim_ttl":                      c.ClaimTTL.String(),
		"execution_timeout":              c.ExecutionTimeout.String(),
		"max_execution_timeout":          c.MaxExecutionTimeout.String(),
		"cleanup_timeout":                c.CleanupTimeout.String(),
		"sandbox_ready_timeout":          c.SandboxReadyTimeout.String(),
		"max_source_bytes":               c.MaxSourceBytes,
		"max_output_bytes":               c.MaxOutputBytes,
		"metrics_listen_addr":            c.MetricsListenAddr,
		"observatory_listen_addr":        c.ObservatoryListenAddr,
		"benchmark_store_path":           c.BenchmarkStorePath,
		"log_level":                      c.LogLevel,
		"log_format":                     c.LogFormat,
	}
}

func validateHTTPURL(raw string) error {
	if raw == "" {
		return errors.New("URL is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("scheme must be http or https, got %q", u.Scheme)
	}
	if u.Host == "" {
		return errors.New("host must not be empty")
	}
	return nil
}

// IsValidDNSLabel reports whether s is a valid RFC 1123 DNS label (1-63 lowercase
// alphanumeric characters or interior hyphens). This matches the validation enforced by
// sandbox-router on X-Sandbox-ID and X-Sandbox-Namespace.
func IsValidDNSLabel(s string) bool {
	if len(s) == 0 || len(s) > 63 {
		return false
	}
	for i, c := range s {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			continue
		}
		if c == '-' && i > 0 && i < len(s)-1 {
			continue
		}
		return false
	}
	return true
}
