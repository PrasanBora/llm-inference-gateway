// Package mockprovider emulates provider wire formats, latency, streaming, and
// failure modes.
//
// Per TODO Phase 0 this is "the backbone of deterministic testing for every
// later phase". Real providers cannot be made to fail on demand, so every
// reliability guarantee the design makes — retry-storm suppression, circuit
// breaking, failover, degradation-ladder behavior — is only testable against a
// server that can be told to fail in a specific way at a specific moment.
//
// Behavior is selected either by the Server.DefaultBehavior field or, for
// callers talking to the mock directly, by an X-Mock-Behavior request header.
// Gateway tests must use the field: a gateway does not forward arbitrary client
// headers upstream, so a header set on the inbound request never arrives here.
package mockprovider

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

	// BehaviorOverloaded returns 529, Anthropic's overload status.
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
	// WITHOUT a message_stop. The gateway must report this as a terminal
	// error, not as a clean done (10 §2.5).
	BehaviorTruncate Behavior = "truncate"

	// BehaviorToolCall returns a tool-use response instead of text.
	BehaviorToolCall Behavior = "tool_call"

	// BehaviorMaxTokens finishes with stop_reason max_tokens, which must
	// normalize to canonical `length`.
	BehaviorMaxTokens Behavior = "max_tokens"

	// BehaviorRefusal finishes with stop_reason refusal, which must normalize
	// to canonical `content_filter`.
	BehaviorRefusal Behavior = "refusal"
)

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

// Handler returns the HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/messages", s.handleMessages)
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	return mux
}

type messagesRequest struct {
	Model     string `json:"model"`
	MaxTokens int    `json:"max_tokens"`
	Stream    bool   `json:"stream"`
	System    []struct {
		Text string `json:"text"`
	} `json:"system"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	Temperature *float64 `json:"temperature"`
	TopP        *float64 `json:"top_p"`
	Tools       []struct {
		Name string `json:"name"`
	} `json:"tools"`
}

func (s *Server) handleMessages(w http.ResponseWriter, r *http.Request) {
	s.requests.Add(1)

	raw, err := io.ReadAll(r.Body)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "unreadable request body")
		return
	}

	if s.OnRequest != nil {
		var decoded map[string]any
		if json.Unmarshal(raw, &decoded) == nil {
			s.OnRequest(decoded)
		}
	}

	var req messagesRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "malformed request body")
		return
	}

	// Faithfully reproduce the real constraint that current Claude models
	// reject sampling parameters rather than ignoring them. Without this the
	// mock would let a translation bug through that production would not.
	if req.Temperature != nil || req.TopP != nil {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error",
			"temperature and top_p are not supported on this model")
		return
	}
	if req.MaxTokens <= 0 {
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error",
			"max_tokens is required and must be positive")
		return
	}

	behavior := s.DefaultBehavior
	if h := r.Header.Get("X-Mock-Behavior"); h != "" {
		behavior = Behavior(h)
	}

	switch behavior {
	case BehaviorRateLimited:
		w.Header().Set("Retry-After", "2")
		writeAPIError(w, http.StatusTooManyRequests, "rate_limit_error", "rate limit exceeded")
		return
	case BehaviorServerError:
		writeAPIError(w, http.StatusInternalServerError, "api_error", "internal server error")
		return
	case BehaviorOverloaded:
		writeAPIError(w, 529, "overloaded_error", "overloaded")
		return
	case BehaviorBadRequest:
		writeAPIError(w, http.StatusBadRequest, "invalid_request_error", "bad request")
		return
	case BehaviorUnauthorized:
		writeAPIError(w, http.StatusUnauthorized, "authentication_error", "invalid x-api-key")
		return
	case BehaviorSlow:
		select {
		case <-time.After(s.SlowDelay):
		case <-r.Context().Done():
			s.cancellations.Add(1)
			return
		}
	}

	if req.Stream {
		s.streamResponse(w, r, req, behavior)
		return
	}
	s.unaryResponse(w, req, behavior)
}

func (s *Server) unaryResponse(w http.ResponseWriter, req messagesRequest, behavior Behavior) {
	stopReason := "end_turn"
	content := []map[string]any{{"type": "text", "text": s.Text}}

	switch behavior {
	case BehaviorToolCall:
		stopReason = "tool_use"
		name := "get_weather"
		if len(req.Tools) > 0 {
			name = req.Tools[0].Name
		}
		content = []map[string]any{{
			"type":  "tool_use",
			"id":    "toolu_mock_1",
			"name":  name,
			"input": map[string]any{"location": "Paris"},
		}}
	case BehaviorMaxTokens:
		stopReason = "max_tokens"
	case BehaviorRefusal:
		stopReason = "refusal"
	}

	body := map[string]any{
		"id":            "msg_mock_1",
		"type":          "message",
		"role":          "assistant",
		"model":         req.Model,
		"content":       content,
		"stop_reason":   stopReason,
		"stop_sequence": nil,
		"usage": map[string]any{
			"input_tokens":                s.InputTokens,
			"output_tokens":               s.OutputTokens,
			"cache_read_input_tokens":     0,
			"cache_creation_input_tokens": 0,
		},
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(body)
}

func (s *Server) streamResponse(w http.ResponseWriter, r *http.Request, req messagesRequest, behavior Behavior) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAPIError(w, http.StatusInternalServerError, "api_error", "streaming unsupported")
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	send := func(event string, payload map[string]any) bool {
		body, _ := json.Marshal(payload)
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, body); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	send("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id":      "msg_mock_stream_1",
			"type":    "message",
			"role":    "assistant",
			"model":   req.Model,
			"content": []any{},
			"usage": map[string]any{
				"input_tokens":                s.InputTokens,
				"output_tokens":               0,
				"cache_read_input_tokens":     0,
				"cache_creation_input_tokens": 0,
			},
		},
	})

	if behavior == BehaviorToolCall {
		s.streamToolCall(r, send, req)
		return
	}

	send("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{"type": "text", "text": ""},
	})

	words := strings.Fields(s.Text)
	for i, word := range words {
		// Honor cancellation. This is what makes the wasted-token guarantee
		// measurable: when the gateway tears down the connection on client
		// disconnect, the mock stops "generating" and records the cancellation.
		select {
		case <-r.Context().Done():
			s.cancellations.Add(1)
			return
		case <-time.After(s.ChunkDelay):
		}

		chunk := word
		if i < len(words)-1 {
			chunk += " "
		}
		if !send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "text_delta", "text": chunk},
		}) {
			s.cancellations.Add(1)
			return
		}

		if behavior == BehaviorTruncate && i == 0 {
			// Close mid-stream without a terminal event. The gateway must
			// report an error, not a clean done.
			return
		}
		if behavior == BehaviorStall && i == 0 {
			// Emit nothing further and hold the connection open until the
			// client gives up — the inter-token idle timeout's reason to exist.
			<-r.Context().Done()
			s.cancellations.Add(1)
			return
		}
	}

	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})

	stopReason := "end_turn"
	switch behavior {
	case BehaviorMaxTokens:
		stopReason = "max_tokens"
	case BehaviorRefusal:
		stopReason = "refusal"
	}

	send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
		"usage": map[string]any{
			"input_tokens":                s.InputTokens,
			"output_tokens":               s.OutputTokens,
			"cache_read_input_tokens":     0,
			"cache_creation_input_tokens": 0,
		},
	})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func (s *Server) streamToolCall(r *http.Request, send func(string, map[string]any) bool, req messagesRequest) {
	name := "get_weather"
	if len(req.Tools) > 0 {
		name = req.Tools[0].Name
	}

	send("content_block_start", map[string]any{
		"type": "content_block_start", "index": 0,
		"content_block": map[string]any{
			"type": "tool_use", "id": "toolu_mock_1", "name": name, "input": map[string]any{},
		},
	})

	// Arguments arrive as fragments that must concatenate to valid JSON by the
	// terminal event (05 §7.2). Splitting mid-token here is deliberate: it is
	// the case a naive consumer gets wrong.
	for _, frag := range []string{`{"loc`, `ation":`, `"Paris"}`} {
		select {
		case <-r.Context().Done():
			s.cancellations.Add(1)
			return
		case <-time.After(s.ChunkDelay):
		}
		if !send("content_block_delta", map[string]any{
			"type": "content_block_delta", "index": 0,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": frag},
		}) {
			s.cancellations.Add(1)
			return
		}
	}

	send("content_block_stop", map[string]any{"type": "content_block_stop", "index": 0})
	send("message_delta", map[string]any{
		"type":  "message_delta",
		"delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil},
		"usage": map[string]any{
			"input_tokens":                s.InputTokens,
			"output_tokens":               s.OutputTokens,
			"cache_read_input_tokens":     0,
			"cache_creation_input_tokens": 0,
		},
	})
	send("message_stop", map[string]any{"type": "message_stop"})
}

func writeAPIError(w http.ResponseWriter, status int, errType, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type": "error",
		"error": map[string]any{
			"type":    errType,
			"message": message,
		},
	})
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
