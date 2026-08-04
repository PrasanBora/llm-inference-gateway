package canonical

import (
	"errors"
	"fmt"
	"net/http"
)

// Code is a stable, provider-neutral error code (05 §8.2).
//
// Like FinishReason this is a CLOSED enumeration — callers branch on it
// exhaustively, so growing it is a breaking change. That is precisely why the
// taxonomy is small: providers emit dozens of distinct failures, and collapsing
// them into ten neutral codes is what makes caller error-handling portable.
//
// Two rules govern the mapping (05 §8.3):
//  1. Distinguish only what changes the caller's action. RateLimited and
//     BudgetExceeded are both HTTP 429 but separate codes, because the correct
//     response differs: back off and retry, versus stop and raise the budget.
//     Conversely a provider 500, a connection refusal, and an open circuit all
//     become ProviderUnavailable — the caller's correct action is identical.
//  2. Never invent detail that is not portable into a code. Provider nuance
//     goes in the non-contractual Message and ProviderContext.
type Code string

const (
	CodeUnauthenticated       Code = "unauthenticated"
	CodePermissionDenied      Code = "permission_denied"
	CodeInvalidRequest        Code = "invalid_request"
	CodeCapabilityUnsupported Code = "capability_unsupported"

	// CodeContextLength is a request that is well-formed but too long for the
	// target's context window (06 §7.1).
	//
	// It is separate from InvalidRequest because the caller's correct action is
	// different and specific: shorten the prompt, or ask for a larger-context
	// model. "Invalid request" sends them looking for a schema error they will
	// not find. It is also the one 4xx that may legitimately FAIL OVER — to a
	// model with a bigger window — which no other non-retryable code does.
	CodeContextLength       Code = "context_length"
	CodeRateLimited         Code = "rate_limited"
	CodeBudgetExceeded      Code = "budget_exceeded"
	CodeProviderUnavailable Code = "provider_unavailable"
	CodeTimeout             Code = "timeout"
	CodeContentFiltered     Code = "content_filtered"
	CodeInternal            Code = "internal"
)

// codeDefaults holds the contract-defined HTTP status and retryability for each
// code (05 §8.2). Retryable is part of the contract precisely so callers do not
// re-derive retryability from status codes and provider quirks — the gateway,
// which has the provider knowledge, makes that call once. This is how the
// client-side retry storm of 01-problem-statement §4.1 is designed out.
var codeDefaults = map[Code]struct {
	status    int
	retryable bool
}{
	CodeUnauthenticated:       {http.StatusUnauthorized, false},
	CodePermissionDenied:      {http.StatusForbidden, false},
	CodeInvalidRequest:        {http.StatusBadRequest, false},
	CodeCapabilityUnsupported: {http.StatusUnprocessableEntity, false},
	// 413 rather than 422: the request is semantically valid and simply too
	// large, which is exactly what "Content Too Large" means. Not retryable —
	// the same prompt will not fit on a retry — though routing may still reach
	// a larger-context candidate, which is a failover and not a retry.
	CodeContextLength:       {http.StatusRequestEntityTooLarge, false},
	CodeRateLimited:         {http.StatusTooManyRequests, true},
	CodeBudgetExceeded:      {http.StatusTooManyRequests, false},
	CodeProviderUnavailable: {http.StatusServiceUnavailable, true},
	CodeTimeout:             {http.StatusGatewayTimeout, true},
	CodeContentFiltered:     {http.StatusUnprocessableEntity, false},
	CodeInternal:            {http.StatusInternalServerError, false},
}

// Error is the canonical error. It implements Go's error interface so it can
// flow through the pipeline as an ordinary error value, and serializes to the
// contract envelope of 05 §8.1.
type Error struct {
	Code    Code   `json:"code"`
	Message string `json:"message"`
	Status  int    `json:"http_status"`

	Retryable    bool `json:"retryable"`
	RetryAfterMS int  `json:"retry_after_ms,omitempty"`

	RequestID string `json:"request_id,omitempty"`

	// ProviderContext is optional, non-contractual debugging detail — the
	// error-model counterpart to the gateway metadata block (05 §8.1).
	ProviderContext *ProviderContext `json:"provider_context,omitempty"`

	// wrapped carries the underlying cause for server-side logging. It is
	// deliberately unexported and never serialized: an upstream error body can
	// contain a provider credential or prompt content, and neither may reach
	// the caller (14-security §6, §7).
	wrapped error
}

// ProviderContext describes what failed upstream, for humans.
type ProviderContext struct {
	Attempts []AttemptError `json:"attempts,omitempty"`
}

// AttemptError is one upstream failure record.
type AttemptError struct {
	Provider       string `json:"provider"`
	ErrorClass     string `json:"error_class,omitempty"`
	UpstreamStatus int    `json:"upstream_status,omitempty"`
}

// ErrorEnvelope is the wire shape: every error, on every endpoint, is
// {"error": {...}} (05 §8.1).
type ErrorEnvelope struct {
	Error *Error `json:"error"`
}

func (e *Error) Error() string {
	if e.wrapped != nil {
		return fmt.Sprintf("%s: %s: %v", e.Code, e.Message, e.wrapped)
	}
	return fmt.Sprintf("%s: %s", e.Code, e.Message)
}

// Unwrap exposes the underlying cause to errors.Is / errors.As without
// exposing it to the caller over the wire.
func (e *Error) Unwrap() error { return e.wrapped }

// Envelope wraps the error for serialization.
func (e *Error) Envelope() ErrorEnvelope { return ErrorEnvelope{Error: e} }

// Newf constructs a canonical error with the contract-defined status and
// retryability for its code.
func Newf(code Code, format string, args ...any) *Error {
	d, ok := codeDefaults[code]
	if !ok {
		d = codeDefaults[CodeInternal]
		code = CodeInternal
	}
	return &Error{
		Code:      code,
		Message:   fmt.Sprintf(format, args...),
		Status:    d.status,
		Retryable: d.retryable,
	}
}

// Wrap constructs a canonical error carrying an underlying cause. The cause is
// available to server-side logs via errors.Unwrap but is never serialized.
func Wrap(code Code, cause error, format string, args ...any) *Error {
	e := Newf(code, format, args...)
	e.wrapped = cause
	return e
}

// WithRetryAfter sets the suggested backoff. Only meaningful when Retryable.
func (e *Error) WithRetryAfter(ms int) *Error {
	e.RetryAfterMS = ms
	return e
}

// WithRequestID stamps the correlation id used to tie the error to a trace.
func (e *Error) WithRequestID(id string) *Error {
	e.RequestID = id
	return e
}

// WithProviderContext attaches non-contractual upstream detail.
func (e *Error) WithProviderContext(pc *ProviderContext) *Error {
	e.ProviderContext = pc
	return e
}

// AsError extracts a *Error from an error chain, or synthesizes an internal
// error if the cause is not already canonical. Every error leaving the gateway
// passes through here, so an unmapped internal failure can never escape as a
// raw Go error string.
func AsError(err error) *Error {
	if err == nil {
		return nil
	}
	var ce *Error
	if errors.As(err, &ce) {
		return ce
	}
	return Wrap(CodeInternal, err, "an unexpected internal error occurred")
}
