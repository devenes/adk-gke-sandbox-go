package config

import (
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
	if !cfg.DisablePodIPRouting {
		t.Fatalf("Default().DisablePodIPRouting = false, want true")
	}
	if cfg.RouterAudience != "sandbox-router" {
		t.Fatalf("Default().RouterAudience = %q, want %q", cfg.RouterAudience, "sandbox-router")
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
