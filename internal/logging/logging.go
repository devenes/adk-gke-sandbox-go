package logging

import (
	"io"
	"log/slog"
	"strings"
)

// RedactedValue is the replacement string emitted when a sensitive attribute key is logged.
const RedactedValue = "[REDACTED]"

var sensitiveKeys = map[string]struct{}{
	"code":                {},
	"source":              {},
	"source_code":         {},
	"stdout":              {},
	"stderr":              {},
	"token":               {},
	"bearer_token":        {},
	"router_bearer_token": {},
	"authorization":       {},
	"secret":              {},
	"password":            {},
	"credential":          {},
	"credentials":         {},
	"api_key":             {},
}

// New creates a structured slog.Logger that automatically redacts source code,
// raw execution streams, and credentials from log attributes.
func New(w io.Writer, levelStr, format string) *slog.Logger {
	level := parseLevel(levelStr)
	opts := &slog.HandlerOptions{
		Level:       level,
		ReplaceAttr: redactAttr,
	}

	var handler slog.Handler
	if strings.EqualFold(format, "text") {
		handler = slog.NewTextHandler(w, opts)
	} else {
		handler = slog.NewJSONHandler(w, opts)
	}
	return slog.New(handler)
}

func parseLevel(s string) slog.Level {
	switch strings.ToUpper(strings.TrimSpace(s)) {
	case "DEBUG":
		return slog.LevelDebug
	case "WARN", "WARNING":
		return slog.LevelWarn
	case "ERROR":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

func redactAttr(_ []string, a slog.Attr) slog.Attr {
	key := strings.ToLower(strings.TrimSpace(a.Key))
	if _, found := sensitiveKeys[key]; found {
		return slog.String(a.Key, RedactedValue)
	}
	if a.Value.Kind() == slog.KindGroup {
		attrs := a.Value.Group()
		replaced := make([]slog.Attr, len(attrs))
		for i, sub := range attrs {
			replaced[i] = redactAttr(nil, sub)
		}
		return slog.Attr{Key: a.Key, Value: slog.GroupValue(replaced...)}
	}
	return a
}
