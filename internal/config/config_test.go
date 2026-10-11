package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefaultConfigValid(t *testing.T) {
	t.Parallel()
	cfg := Default()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("Default().Validate() unexpected error: %v", err)
	}
	if cfg.ProjectID != "" {
		t.Fatalf("Default().ProjectID = %q, want empty (no hardcoded project ID)", cfg.ProjectID)
	}
	if !cfg.DisablePodIPRouting {
		t.Fatalf("Default().DisablePodIPRouting = false, want true")
	}
	if cfg.RouterAudience != "sandbox-router" {
		t.Fatalf("Default().RouterAudience = %q, want %q", cfg.RouterAudience, "sandbox-router")
	}
	if err := cfg.ValidateProjectID(); err == nil {
		t.Fatal("Default().ValidateProjectID() expected error when GOOGLE_CLOUD_PROJECT is unset")
	}
	if err := cfg.ValidateForVertex(); err == nil {
		t.Fatal("Default().ValidateForVertex() expected error when GOOGLE_CLOUD_PROJECT is unset")
	}
}

func TestFromLookupOverridesAndValidation(t *testing.T) {
	t.Parallel()
	env := map[string]string{
		"GOOGLE_CLOUD_PROJECT":           "my-prod-project",
		"GOOGLE_CLOUD_LOCATION":          "europe-west1",
		"GEMINI_MODEL":                   "gemini-2.5-pro",
		"SANDBOX_MODE":                   ModeSDK,
		"SANDBOX_NAMESPACE":              "custom-ns",
		"SANDBOX_WARM_POOL_NAME":         "custom-warmpool",
		"SANDBOX_TEMPLATE_NAME":          "custom-template",
		"SANDBOX_CONNECTIVITY":           ConnectivityPortForward,
		"SANDBOX_SERVER_PORT":            "9999",
		"SANDBOX_DISABLE_POD_IP_ROUTING": "false",
		"SANDBOX_ROUTER_AUDIENCE":        "custom-router-aud",
		"SANDBOX_ROUTER_BEARER_TOKEN":    "super-secret-token",
		"EXECUTION_TIMEOUT":              "10s",
		"MAX_EXECUTION_TIMEOUT":          "30s",
		"CLEANUP_TIMEOUT":                "20s",
		"SANDBOX_READY_TIMEOUT":          "45s",
		"MAX_SOURCE_BYTES":               "16384",
		"MAX_OUTPUT_BYTES":               "8192",
		"LOG_LEVEL":                      "DEBUG",
		"LOG_FORMAT":                     "text",
	}

	cfg, err := FromLookup(func(k string) (string, bool) {
		v, ok := env[k]
		return v, ok
	})
	if err != nil {
		t.Fatalf("FromLookup unexpected error: %v", err)
	}
	if err := cfg.ValidateForVertex(); err != nil {
		t.Fatalf("ValidateForVertex unexpected error: %v", err)
	}
	if cfg.ProjectID != "my-prod-project" || cfg.ServerPort != 9999 || cfg.ExecutionTimeout != 10*time.Second {
		t.Fatalf("unexpected parsed config: %+v", cfg)
	}
	if cfg.DisablePodIPRouting {
		t.Fatalf("expected DisablePodIPRouting=false when overridden")
	}
	if cfg.RouterAudience != "custom-router-aud" {
		t.Fatalf("RouterAudience = %q, want %q", cfg.RouterAudience, "custom-router-aud")
	}

	redacted := cfg.RedactedMap()
	for k, v := range redacted {
		if s, ok := v.(string); ok && strings.Contains(s, "super-secret-token") {
			t.Fatalf("RedactedMap leaked bearer token in key %q", k)
		}
	}
	if redacted["router_bearer_token_set"] != true {
		t.Fatalf("expected router_bearer_token_set=true, got %v", redacted["router_bearer_token_set"])
	}
	if redacted["sandbox_disable_pod_ip_routing"] != false {
		t.Fatalf("expected sandbox_disable_pod_ip_routing=false, got %v", redacted["sandbox_disable_pod_ip_routing"])
	}
}

func TestValidateRejectsInvalidSettings(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name:   "invalid mode",
			mutate: func(c *Config) { c.SandboxMode = "invalid" },
		},
		{
			name:   "invalid namespace",
			mutate: func(c *Config) { c.SandboxNamespace = "BAD_NAMESPACE" },
		},
		{
			name:   "namespace with dot",
			mutate: func(c *Config) { c.SandboxNamespace = "ns.with.dot" },
		},
		{
			name:   "invalid warmpool name",
			mutate: func(c *Config) { c.WarmPoolName = "-bad-pool-" },
		},
		{
			name:   "warmpool name with dot rejected as DNS label",
			mutate: func(c *Config) { c.WarmPoolName = "pool.evil.com" },
		},
		{
			name:   "invalid connectivity",
			mutate: func(c *Config) { c.Connectivity = "magic" },
		},
		{
			name:   "invalid router URL in direct mode",
			mutate: func(c *Config) { c.RouterURL = "ftp://bad" },
		},
		{
			name:   "empty router audience in direct mode",
			mutate: func(c *Config) { c.RouterAudience = "   " },
		},
		{
			name:   "execution timeout exceeds max",
			mutate: func(c *Config) { c.ExecutionTimeout = 90 * time.Second; c.MaxExecutionTimeout = 30 * time.Second },
		},
		{
			name:   "oversized max source bytes",
			mutate: func(c *Config) { c.MaxSourceBytes = 100 << 20 },
		},
		{
			name:   "invalid port",
			mutate: func(c *Config) { c.ServerPort = 70000 },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := Default()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected error for case %q, got nil", tc.name)
			}
		})
	}
}

func TestFromEnvWithDotenvAndPrecedence(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	dotenvPath := filepath.Join(tmpDir, ".env")
	dotenvContent := strings.Join([]string{
		"# Local .env test file",
		"GOOGLE_CLOUD_PROJECT=dotenv-project-123",
		"GOOGLE_CLOUD_LOCATION=us-west1",
		"GEMINI_MODEL=gemini-2.5-flash",
		"SANDBOX_NAMESPACE=dotenv-ns",
		"SANDBOX_SERVER_PORT=9123",
	}, "\n") + "\n"
	if err := os.WriteFile(dotenvPath, []byte(dotenvContent), 0o600); err != nil {
		t.Fatalf("WriteFile(%s): %v", dotenvPath, err)
	}

	t.Run("loads values from dotenv when env is unset", func(t *testing.T) {
		t.Parallel()
		cfg, err := FromEnvWithDotenv(dotenvPath, func(string) (string, bool) {
			return "", false
		})
		if err != nil {
			t.Fatalf("FromEnvWithDotenv unexpected error: %v", err)
		}
		if cfg.ProjectID != "dotenv-project-123" {
			t.Fatalf("ProjectID = %q, want %q", cfg.ProjectID, "dotenv-project-123")
		}
		if cfg.Location != "us-west1" {
			t.Fatalf("Location = %q, want %q", cfg.Location, "us-west1")
		}
		if cfg.SandboxNamespace != "dotenv-ns" {
			t.Fatalf("SandboxNamespace = %q, want %q", cfg.SandboxNamespace, "dotenv-ns")
		}
		if cfg.ServerPort != 9123 {
			t.Fatalf("ServerPort = %d, want 9123", cfg.ServerPort)
		}
		if err := cfg.ValidateForVertex(); err != nil {
			t.Fatalf("ValidateForVertex unexpected error: %v", err)
		}
	})

	t.Run("explicit environment variables override dotenv values", func(t *testing.T) {
		t.Parallel()
		explicitEnv := map[string]string{
			"GOOGLE_CLOUD_PROJECT":  "shell-override-project",
			"GOOGLE_CLOUD_LOCATION": "asia-northeast1",
		}
		cfg, err := FromEnvWithDotenv(dotenvPath, func(k string) (string, bool) {
			v, ok := explicitEnv[k]
			return v, ok
		})
		if err != nil {
			t.Fatalf("FromEnvWithDotenv unexpected error: %v", err)
		}
		if cfg.ProjectID != "shell-override-project" {
			t.Fatalf("ProjectID = %q, want %q (explicit env must override .env)", cfg.ProjectID, "shell-override-project")
		}
		if cfg.Location != "asia-northeast1" {
			t.Fatalf("Location = %q, want %q", cfg.Location, "asia-northeast1")
		}
		// Non-overridden values still come from .env
		if cfg.SandboxNamespace != "dotenv-ns" {
			t.Fatalf("SandboxNamespace = %q, want %q from .env", cfg.SandboxNamespace, "dotenv-ns")
		}
	})

	t.Run("missing dotenv file is ignored and uses explicit env or defaults", func(t *testing.T) {
		t.Parallel()
		missingPath := filepath.Join(tmpDir, "nonexistent.env")
		cfg, err := FromEnvWithDotenv(missingPath, func(k string) (string, bool) {
			if k == "GOOGLE_CLOUD_PROJECT" {
				return "env-only-project", true
			}
			return "", false
		})
		if err != nil {
			t.Fatalf("FromEnvWithDotenv with missing file unexpected error: %v", err)
		}
		if cfg.ProjectID != "env-only-project" {
			t.Fatalf("ProjectID = %q, want %q", cfg.ProjectID, "env-only-project")
		}
		if cfg.Location != "us-central1" {
			t.Fatalf("Location = %q, want default %q", cfg.Location, "us-central1")
		}
	})
}

func TestValidateProjectIDRejectsPlaceholders(t *testing.T) {
	t.Parallel()
	for _, invalid := range []string{
		"",
		"   ",
		PlaceholderProjectID,
		"PROJECT_ID",
		"REPLACE_WITH_PROJECT_ID",
	} {
		cfg := Default()
		cfg.ProjectID = invalid
		if !IsPlaceholderProjectID(invalid) {
			t.Fatalf("IsPlaceholderProjectID(%q) = false, want true", invalid)
		}
		if err := cfg.ValidateProjectID(); err == nil {
			t.Fatalf("ValidateProjectID(%q) expected error, got nil", invalid)
		}
		if err := cfg.ValidateForVertex(); err == nil {
			t.Fatalf("ValidateForVertex(%q) expected error, got nil", invalid)
		}
	}
}
