package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

// The redaction backstop is defense in depth, not the primary control: the
// primary control is that credentials never enter the request context at all
// (04 §3). This asserts the backstop still works, because the Phase 1 gate is
// an automated check that a key never reaches a log.
func TestSensitiveAttributesAreRedacted(t *testing.T) {
	const secret = "sk-ant-SUPERSECRET-VALUE"

	sensitive := []string{
		"authorization", "Authorization", "AUTHORIZATION",
		"api_key", "apikey", "x-api-key", "key",
		"secret", "token", "password", "credential",
	}

	for _, attr := range sensitive {
		t.Run(attr, func(t *testing.T) {
			buf := &bytes.Buffer{}
			log := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{
				ReplaceAttr: redact,
			}))

			log.Info("test", attr, secret)

			out := buf.String()
			if strings.Contains(out, secret) {
				t.Errorf("attribute %q leaked the secret: %s", attr, out)
			}
			if !strings.Contains(out, "[REDACTED]") {
				t.Errorf("attribute %q was not redacted: %s", attr, out)
			}
		})
	}
}

func TestNonSensitiveAttributesArePreserved(t *testing.T) {
	buf := &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(buf, &slog.HandlerOptions{ReplaceAttr: redact}))

	log.Info("request completed",
		"request_id", "req_abc",
		"team", "payments",
		"prompt_tokens", 42,
	)

	var entry map[string]any
	if err := json.Unmarshal(buf.Bytes(), &entry); err != nil {
		t.Fatalf("log output is not structured JSON: %v", err)
	}
	if entry["request_id"] != "req_abc" || entry["team"] != "payments" {
		t.Errorf("non-sensitive attributes were altered: %+v", entry)
	}
}

func TestRequestIDsAreUniqueAndPrefixed(t *testing.T) {
	seen := make(map[string]bool, 1000)
	for i := 0; i < 1000; i++ {
		id := NewRequestID()
		if !strings.HasPrefix(id, "req_") {
			t.Fatalf("id %q lacks the req_ prefix", id)
		}
		if seen[id] {
			t.Fatalf("duplicate request id generated: %q", id)
		}
		seen[id] = true
	}
}

func TestRequestIDRoundTripsThroughContext(t *testing.T) {
	ctx := context.Background()
	if got := RequestID(ctx); got != "" {
		t.Errorf("empty context returned %q", got)
	}

	ctx = WithRequestID(ctx, "req_xyz")
	if got := RequestID(ctx); got != "req_xyz" {
		t.Errorf("RequestID = %q, want req_xyz", got)
	}
}

func TestLoggerFallsBackToDefault(t *testing.T) {
	if Logger(context.Background()) == nil {
		t.Error("Logger returned nil for a context with no logger attached")
	}

	buf := &bytes.Buffer{}
	custom := slog.New(slog.NewJSONHandler(buf, nil))
	ctx := WithLogger(context.Background(), custom)

	Logger(ctx).Info("hello")
	if !strings.Contains(buf.String(), "hello") {
		t.Error("the context logger was not used")
	}
}

func TestLogLevelParsing(t *testing.T) {
	for _, level := range []string{"debug", "DEBUG", "info", "warn", "error", "nonsense"} {
		if NewLogger(level) == nil {
			t.Errorf("NewLogger(%q) returned nil", level)
		}
	}
}
