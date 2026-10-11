package logging

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

func TestLoggerRedactsSensitiveAttributes(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	logger := New(&buf, "DEBUG", "json")

	secretCode := `package main; func main() { println("top-secret-source") }`
	secretToken := "ya29.super-secret-adc-token"

	logger.Info("executing request",
		slog.String("label", "fib-test"),
		slog.String("code", secretCode),
		slog.String("token", secretToken),
		slog.String("stdout", "unbounded raw output"),
		slog.Group("nested",
			slog.String("authorization", "Bearer "+secretToken),
			slog.Int("code_bytes", len(secretCode)),
		),
	)

	out := buf.String()
	if strings.Contains(out, "top-secret-source") {
		t.Fatalf("log output leaked source code: %s", out)
	}
	if strings.Contains(out, secretToken) {
		t.Fatalf("log output leaked token: %s", out)
	}
	if strings.Contains(out, "unbounded raw output") {
		t.Fatalf("log output leaked raw stdout: %s", out)
	}
	if !strings.Contains(out, RedactedValue) {
		t.Fatalf("expected %q in log output: %s", RedactedValue, out)
	}
	if !strings.Contains(out, "fib-test") {
		t.Fatalf("expected safe attribute label=fib-test to be preserved: %s", out)
	}
}
