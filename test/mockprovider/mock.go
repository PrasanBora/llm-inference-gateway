// Package mockprovider emulates provider wire formats, latency, streaming, and
// failure modes.
//
// Per TODO Phase 0 this is "the backbone of deterministic testing for every
// later phase". Real providers cannot be made to fail on demand, so every
// reliability guarantee the design makes — retry-storm suppression, circuit
// breaking, failover, degradation-ladder behavior — is only testable against a
// server that can be told to fail in a specific way at a specific moment.
//
// One Server speaks all three wire formats at once, on the paths each provider
// really uses. That is deliberate: the conformance suite (06 §8) runs the same
// canonical request through every adapter, and giving each adapter its own mock
// process would let the mocks drift apart until "the same request" no longer
// meant the same thing.
//
// Behavior is selected either by the Server.DefaultBehavior field or, for
// callers talking to the mock directly, by an X-Mock-Behavior request header.
// Gateway tests must use the field: a gateway does not forward arbitrary client
// headers upstream, so a header set on the inbound request never arrives here.
package mockprovider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"time"
)

// Behavior selects a failure or timing mode.
type Behavior string

const (
	// BehaviorOK is a normal successful response.
	BehaviorOK Behavior = ""

	// BehaviorRateLimited returns 429 — should map to canonical rate_limited
	// and be retryable.
	BehaviorRateLimited Behavior = "429"

	// BehaviorServerError returns 500 — should map to provider_unavailable.
	BehaviorServerError Behavior = "500"

	// BehaviorOverloaded returns 529, Anthropic's overload status. It is served
	// on every wire format even though only one provider uses that number,
	// because the canonical mapping under test is "any 5xx the taxonomy has not
	// specifically named still becomes provider_unavailable".
	BehaviorOverloaded Behavior = "529"

	// BehaviorBadRequest returns 400 — must map to invalid_request and must
	// NOT be failed over (11-failover §4): retrying a malformed request on
	// another provider only wastes spend.
	BehaviorBadRequest Behavior = "400"

	// BehaviorUnauthorized returns 401 — the GATEWAY's provider credential is
	// bad. Must surface to the caller as internal, never as their own 401.
	BehaviorUnauthorized Behavior = "401"

	// BehaviorSlow delays the response, for time-to-first-token testing.
	BehaviorSlow Behavior = "slow"

	// BehaviorStall opens a stream, emits one token, then stops sending
	// without closing — the case the inter-token idle timeout exists for.
	BehaviorStall Behavior = "stall"

	// BehaviorTruncate emits deltas then closes the connection mid-stream
	// WITHOUT a terminal event. The gateway must report this as a terminal
	// error, not as a clean done (10 §2.5).
	BehaviorTruncate Behavior = "truncate"

	// BehaviorToolCall returns a tool-call response instead of text.
	BehaviorToolCall Behavior = "tool_call"

	// BehaviorMaxTokens finishes with the provider's output-limit stop reason,
	// which must normalize to canonical `length`.
	BehaviorMaxTokens Behavior = "max_tokens"

	// BehaviorRefusal finishes with the provider's safety stop reason, which
	// must normalize to canonical `content_filter`. Each wire format signals
	// this differently — a stop reason, an enum value, or a separate refusal
	// field — which is the point of exercising it on all three.
	BehaviorRefusal Behavior = "refusal"

	// BehaviorUnknownStop finishes with a stop reason no adapter has ever seen.
	//
	// This is the forward-compatibility case that matters: a provider can add a
	// stop reason at any time, and canonical FinishReason is a CLOSED set
	// (05 §6.2). An adapter that passes an unrecognized vendor string through
	// breaks every caller that branches on finish_reason, so the conformance
	// suite injects one and asserts the result still lands inside the set.
	BehaviorUnknownStop Behavior = "unknown_stop"

	// BehaviorPromptBlocked returns HTTP 200 with a pre-generation safety block
	// and no candidates — one of the failures that does not look like a failure
	// (06 §7.2). Only one wire format can express it, so it is exercised in that
	// adapter's own tests rather than in the shared suite.
	BehaviorPromptBlocked Behavior = "prompt_blocked"
)

// UnknownStopReason is the novel stop reason BehaviorUnknownStop emits. It is
// spelled per wire format by each handler; this is the shared suffix so a test
// can assert the vendor string did not leak into a canonical value.
const UnknownStopReason = "something_new_2027"

// UpstreamDetail appears in every mock error body.
//
// A provider error body can echo prompt content or a credential (14 §6, §7), so
// no adapter may copy it into the caller-visible message. Planting a known
// marker makes that assertable instead of assumed.
const UpstreamDetail = "mock-upstream-detail"

// ToolName is the tool the mock claims to call when it cannot infer one from
// the request.
const ToolName = "get_weather"

// Server is a mock provider.
type Server struct {
	// Text is the response body emitted for a successful completion.
	Text string

	// DefaultBehavior applies to every request that does not carry an explicit
	// X-Mock-Behavior header.
	//
	// This field, not the header, is the mechanism a gateway test should use.
	// A gateway deliberately does not forward arbitrary client headers
	// upstream, so a header set on the inbound request never reaches here —
	// which is correct gateway behavior and would otherwise make every
	// failure-mode test silently exercise the happy path.
	DefaultBehavior Behavior

	// OnRequest, when set, receives the decoded upstream request body. It lets
	// a test assert on what the adapter actually sent — system-prompt lifting,
	// tool-schema translation — without standing up a proxy.
	OnRequest func(body map[string]any)

	// ChunkDelay is the pause between streamed deltas.
	ChunkDelay time.Duration

	// SlowDelay is how long BehaviorSlow waits before responding.
	SlowDelay time.Duration

	// InputTokens and OutputTokens are the reported usage counts.
	InputTokens  int
	OutputTokens int

	// requests counts served requests, so a test can assert on outbound
	// amplification — the measurement the Phase 3 retry-storm gate needs.
	requests atomic.Int64

	// cancellations counts streams where the client disconnected before the
	// generation finished. This is what makes the wasted-token guarantee of
	// 10 §5 assertable rather than assumed.
	cancellations atomic.Int64
}

// New returns a mock provider with sensible defaults.
func New() *Server {
	return &Server{
		Text:         "Hello from the mock provider.",
		ChunkDelay:   time.Millisecond,
		SlowDelay:    2 * time.Second,
		InputTokens:  42,
		OutputTokens: 7,
	}
}

// Requests returns the number of requests served.
func (s *Server) Requests() int64 { return s.requests.Load() }

// Cancellations returns the number of streams abandoned by the client.
func (s *Server) Cancellations() int64 { return s.cancellations.Load() }

// Reset zeroes the counters.
func (s *Server) Reset() {
	s.requests.Store(0)
	s.cancellations.Store(0)
}

// Start launches the mock on an ephemeral port and returns the httptest server.
func (s *Server) Start() *httptest.Server {
	return httptest.NewServer(s.Handler())
}

// Handler returns the HTTP handler, serving every emulated wire format.
//
// The paths are the providers' real ones, so an adapter's own URL construction
// is under test too — a mock that accepted any path would hide a wrong endpoint
// until production.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Anthropic Messages API.
	mux.HandleFunc("POST /v1/messages", s.handleMessages)

	// OpenAI Chat Completions API.
	mux.HandleFunc("POST /v1/chat/completions", s.handleChatCompletions)

	// Gemini generateContent. The model id and the action share one path
	// segment ("gemini-x:generateContent"), which is why this is a single
	// wildcard rather than two.
	mux.HandleFunc("POST /v1beta/models/{spec}", s.handleGenerateContent)

	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

// behavior resolves which failure mode applies to this request.
func (s *Server) behavior(r *http.Request) Behavior {
	if h := r.Header.Get("X-Mock-Behavior"); h != "" {
		return Behavior(h)
	}
	return s.DefaultBehavior
}

// errorWriter renders a provider's own error envelope.
//
// Each wire format has a different one, and absorbing that difference is
// precisely what ClassifyError is for — so the mock must not normalize them.
type errorWriter func(w http.ResponseWriter, status int, message string)

// preResponse applies the failure modes that happen before any response body.
// It reports whether it has already answered the request.
func (s *Server) preResponse(w http.ResponseWriter, r *http.Request, b Behavior, writeErr errorWriter) bool {
	switch b {
	case BehaviorRateLimited:
		w.Header().Set("Retry-After", "2")
		writeErr(w, http.StatusTooManyRequests, "rate limit exceeded: "+UpstreamDetail)
		return true
	case BehaviorServerError:
		writeErr(w, http.StatusInternalServerError, "internal server error: "+UpstreamDetail)
		return true
	case BehaviorOverloaded:
		writeErr(w, 529, "overloaded: "+UpstreamDetail)
		return true
	case BehaviorBadRequest:
		writeErr(w, http.StatusBadRequest, "bad request: "+UpstreamDetail)
		return true
	case BehaviorUnauthorized:
		writeErr(w, http.StatusUnauthorized, "invalid credential: "+UpstreamDetail)
		return true
	case BehaviorSlow:
		select {
		case <-time.After(s.SlowDelay):
		case <-r.Context().Done():
			s.cancellations.Add(1)
			return true
		}
	}
	return false
}

// sender writes one SSE frame and reports whether the client is still there.
//
// An empty event name produces an unnamed frame, which is what one of the three
// wire formats actually sends. Faking a name would let an adapter that depends
// on event names pass here and fail in production.
type sender func(event string, payload any) bool

// sseSender starts an SSE response and returns a frame writer.
func sseSender(w http.ResponseWriter) (sender, bool) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, false
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	return func(event string, payload any) bool {
		body, err := json.Marshal(payload)
		if err != nil {
			return false
		}
		if event != "" {
			if _, err := fmt.Fprintf(w, "event: %s\n", event); err != nil {
				return false
			}
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", body); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}, true
}

// sseRaw writes a frame whose data is a literal, not JSON — the `[DONE]`
// sentinel one provider terminates its stream with.
func sseRaw(w http.ResponseWriter, data string) {
	_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// pace waits out the inter-token delay, reporting false when the client has
// disconnected. Honoring cancellation here is what makes the wasted-token
// guarantee measurable: the mock stops "generating" and records the teardown
// only when its own request context is cancelled (10 §5).
func (s *Server) pace(r *http.Request) bool {
	select {
	case <-r.Context().Done():
		s.cancellations.Add(1)
		return false
	case <-time.After(s.ChunkDelay):
		return true
	}
}

// argumentFragments is how the mock splits a tool call's arguments JSON.
//
// The split lands mid-key on purpose. The canonical contract promises only that
// the fragments concatenate to valid JSON by the terminal event (05 §7.2), and a
// consumer that parses each fragment independently is the bug this catches.
var argumentFragments = []string{`{"loc`, `ation":`, `"Paris"}`}

// argumentsJSON is the whole arguments payload, for wire formats that deliver a
// tool call's arguments in one piece rather than as fragments.
const argumentsJSON = `{"location":"Paris"}`

// reportRequest hands the decoded upstream body to the test's OnRequest hook.
func (s *Server) reportRequest(raw []byte) {
	if s.OnRequest == nil {
		return
	}
	var decoded map[string]any
	if json.Unmarshal(raw, &decoded) == nil {
		s.OnRequest(decoded)
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

// ParsePort is a helper for the standalone binary.
func ParsePort(s string, def int) int {
	if s == "" {
		return def
	}
	p, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return p
}
