// Package obs holds observability primitives: structured logging, request-id
// generation, and the canonical telemetry dimensions.
//
// Two rules from 13-observability govern everything here:
//
//   - Telemetry is NEVER a synchronous dependency on the request path (04 §2.9).
//     A telemetry sink that is down must not fail or block a request.
//   - Prompt and completion content is opt-in and governed (13 §6, 14 §7).
//     Nothing in this package logs message content unless explicitly enabled,
//     and credentials are never loggable at all.
package obs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"os"
	"strings"
)

// ctxKey is the private context key type for request-scoped values.
type ctxKey int

const (
	ctxKeyRequestID ctxKey = iota
	ctxKeyLogger
)

// NewLogger builds the process logger.
//
// Output is structured JSON so every line is queryable, which is what makes the
// per-request log of 13 §2 useful rather than decorative.
func NewLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}

	handler := slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level:       lvl,
		ReplaceAttr: redact,
	})
	return slog.New(handler)
}

// sensitiveKeys are attribute names that must never appear in output, whatever
// a caller passes. This is a backstop, not the primary control: the primary
// control is that credentials never enter the request context in the first
// place (04 §3). Defense in depth, because a key in a log is a key leaked, and
// the Phase 1 gate is an automated check that this never happens.
var sensitiveKeys = map[string]bool{
	"authorization":     true,
	"api_key":           true,
	"apikey":            true,
	"x-api-key":         true,
	"key":               true,
	"secret":            true,
	"token":             true,
	"password":          true,
	"credential":        true,
	"anthropic_api_key": true,
}

func redact(_ []string, a slog.Attr) slog.Attr {
	if sensitiveKeys[strings.ToLower(a.Key)] {
		return slog.String(a.Key, "[REDACTED]")
	}
	return a
}

// NewRequestID generates a correlation id.
//
// It is the join key across every log, span, and meter event for one request
// (04 §3), and it is echoed to the caller so a support ticket can cite it.
func NewRequestID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A failure here is not worth failing a request over; fall back to a
		// value that is still unique enough to correlate within a process.
		return "req_fallback_" + hex.EncodeToString(b[:4])
	}
	return "req_" + hex.EncodeToString(b[:])
}

// WithRequestID attaches a request id to the context.
func WithRequestID(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKeyRequestID, id)
}

// RequestID reads the request id from the context.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKeyRequestID).(string)
	return id
}

// WithLogger attaches a request-scoped logger.
func WithLogger(ctx context.Context, l *slog.Logger) context.Context {
	return context.WithValue(ctx, ctxKeyLogger, l)
}

// Logger returns the request-scoped logger, or the default if none is set.
func Logger(ctx context.Context) *slog.Logger {
	if l, ok := ctx.Value(ctxKeyLogger).(*slog.Logger); ok {
		return l
	}
	return slog.Default()
}
