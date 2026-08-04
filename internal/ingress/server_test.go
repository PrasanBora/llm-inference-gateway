package ingress_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

const (
	devKey     = "glw_local_dev_key"
	devKeyHash = "1a183c2552fb6bdf85b058dae8cd87621bcd05e63ab74349125aaa63b3e2c438"
	// providerSecret is the credential the gateway holds for the upstream. The
	// credential-hygiene test asserts this string never reaches a log line or
	// an error body.
	//
	// It is deliberately NOT shaped like a real provider key: the CI credential
	// scan greps for real key shapes across the whole tree, and a realistic
	// literal here would trip that gate on every run, training everyone to
	// ignore it. A distinctive non-credential string tests the same property.
	providerSecret = "GATEWAY-TEST-UPSTREAM-CREDENTIAL-must-never-appear"
)

// syncBuffer is a concurrency-safe log sink.
//
// The server writes logs from its own goroutines while the test reads them, so
// a bare bytes.Buffer is a data race — one the race detector correctly flags.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type harness struct {
	t        *testing.T
	server   *httptest.Server
	mock     *mockprovider.Server
	logBuf   *syncBuffer
	upstream *httptest.Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()

	mock := mockprovider.New()
	mock.ChunkDelay = time.Millisecond
	upstream := mock.Start()
	t.Cleanup(upstream.Close)

	cfg := config.Defaults()
	cfg.Version = 7
	cfg.Providers = map[string]config.Provider{
		"anthropic": {Type: "anthropic", BaseURL: upstream.URL},
	}
	cfg.Models = map[string]config.Model{
		"chat-default": {
			Description: "test model",
			Candidates:  []config.Candidate{{Provider: "anthropic", Model: "claude-sonnet-5"}},
		},
	}
	cfg.Server.StreamTimeouts = config.StreamTimeouts{
		TimeToFirstToken: 2 * time.Second,
		InterTokenIdle:   500 * time.Millisecond,
		TotalDuration:    10 * time.Second,
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test config is invalid: %v", err)
	}

	// Capture logs so credential-hygiene and observability assertions can
	// inspect real output rather than trusting the code by reading it.
	logBuf := &syncBuffer{}
	log := slog.New(slog.NewJSONHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))

	registry := provider.NewRegistry(
		anthropic.New(
			anthropic.WithAPIKey(providerSecret),
			anthropic.WithBaseURL(upstream.URL),
		),
	)

	store := auth.NewStaticStore([]auth.KeyRecord{{
		KeyHash: devKeyHash,
		Principal: auth.Principal{
			Team: "platform", Product: "test", Environment: "development", KeyID: "local-dev",
		},
	}})

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: registry,
		Auth:     auth.NewAuthenticator(store),
		Log:      log,
		// nil telemetry -> obs.Disabled(): tests must not need a collector.
		Telemetry: nil,
		Cache:     nil, // measuring the gateway, not the cache
		Semantic:  nil,
		Limiter:   nil, // LimiterStage is a pass-through
		Health:    nil,
		Executor:  nil, // single-attempt path
		Ready:     func() bool { return true },
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	return &harness{t: t, server: ts, mock: mock, logBuf: logBuf, upstream: upstream}
}

func (h *harness) post(t *testing.T, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+devKey)
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	return resp
}

// behave selects the upstream failure mode for this test.
//
// It configures the MOCK, not the inbound request, because the gateway does not
// forward client headers upstream — a header-based selector would silently
// exercise the happy path and every failure-mode assertion would pass for the
// wrong reason.
func (h *harness) behave(b mockprovider.Behavior) *harness {
	h.mock.DefaultBehavior = b
	return h
}

// --- Phase 1 gate: a non-streaming request completes end-to-end -------------

func TestUnaryRequestCompletesEndToEnd(t *testing.T) {
	h := newHarness(t)

	resp := h.post(t, `{
		"model": "chat-default",
		"messages": [
			{"role": "system", "content": "You are terse."},
			{"role": "user", "content": "Hello"}
		]
	}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, body)
	}

	var got canonical.Response
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("decode response: %v", err)
	}

	if got.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", got.Object)
	}
	// The response must echo the LOGICAL model, not the concrete one (05 §6.1).
	if got.Model != "chat-default" {
		t.Errorf("model = %q, want the logical id chat-default", got.Model)
	}
	if len(got.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(got.Choices))
	}
	if got.Choices[0].FinishReason != canonical.FinishStop {
		t.Errorf("finish_reason = %q, want stop", got.Choices[0].FinishReason)
	}
	if got.Choices[0].Message.Content == nil || *got.Choices[0].Message.Content == "" {
		t.Error("expected non-empty assistant content")
	}
	if got.Usage.PromptTokens == 0 || got.Usage.CompletionTokens == 0 {
		t.Errorf("usage not reported: %+v", got.Usage)
	}
	if got.Usage.TotalTokens != got.Usage.PromptTokens+got.Usage.CompletionTokens {
		t.Errorf("total_tokens is not the sum: %+v", got.Usage)
	}

	// The gateway metadata block must reveal what actually happened (05 §6.4).
	if got.Gateway.RequestID == "" {
		t.Error("gateway.request_id is empty")
	}
	if got.Gateway.RequestID != got.ID {
		t.Errorf("gateway.request_id %q must mirror top-level id %q", got.Gateway.RequestID, got.ID)
	}
	if got.Gateway.ServedBy == nil || got.Gateway.ServedBy.Model != "claude-sonnet-5" {
		t.Errorf("served_by = %+v, want the concrete model", got.Gateway.ServedBy)
	}
	if len(got.Gateway.Attempts) != 1 || got.Gateway.Attempts[0].Outcome != "success" {
		t.Errorf("attempts = %+v, want one successful attempt", got.Gateway.Attempts)
	}
	if resp.Header.Get("X-Request-Id") == "" {
		t.Error("X-Request-Id header is missing")
	}
}

// The system prompt is a message role in the canonical contract even though the
// provider carries it as a top-level field. This asserts the adapter lifted it
// rather than passing it through as a conversation turn (06 §5).
func TestSystemPromptIsLiftedNotForwardedAsAMessage(t *testing.T) {
	h := newHarness(t)

	var captured map[string]any
	h.mock.OnRequest = func(body map[string]any) { captured = body }

	resp := h.post(t, `{
		"model": "chat-default",
		"messages": [
			{"role": "system", "content": "SYSTEM-MARKER"},
			{"role": "user", "content": "hi"}
		]
	}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	if captured == nil {
		t.Fatal("the adapter made no upstream request")
	}

	system, ok := captured["system"].([]any)
	if !ok || len(system) == 0 {
		t.Fatalf("upstream request has no top-level system field: %+v", captured)
	}
	first, _ := system[0].(map[string]any)
	if first["text"] != "SYSTEM-MARKER" {
		t.Errorf("system text = %v, want SYSTEM-MARKER", first["text"])
	}

	messages, _ := captured["messages"].([]any)
	if len(messages) != 1 {
		t.Fatalf("messages = %d, want 1 (the system turn must be lifted out)", len(messages))
	}
	if m, _ := messages[0].(map[string]any); m["role"] != "user" {
		t.Errorf("remaining message role = %v, want user", m["role"])
	}
}

// --- Phase 1 gate: streaming with correct ordering and clean termination ----

type sseEvent struct {
	Name string
	Data string
}

func readSSE(t *testing.T, r io.Reader) []sseEvent {
	t.Helper()
	var events []sseEvent
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var name string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			events = append(events, sseEvent{Name: name, Data: strings.TrimPrefix(line, "data: ")})
			name = ""
		}
	}
	return events
}

func TestStreamingContractOrderingAndTermination(t *testing.T) {
	h := newHarness(t)

	resp := h.post(t, `{
		"model": "chat-default",
		"messages": [{"role": "user", "content": "Hello"}],
		"stream": true
	}`)
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}

	events := readSSE(t, resp.Body)
	if len(events) < 3 {
		t.Fatalf("expected several events, got %d: %+v", len(events), events)
	}

	// Contract: exactly one `open`, first (10 §2.2).
	if events[0].Name != string(canonical.EventOpen) {
		t.Errorf("first event = %q, want open", events[0].Name)
	}
	opens := 0
	for _, e := range events {
		if e.Name == string(canonical.EventOpen) {
			opens++
		}
	}
	if opens != 1 {
		t.Errorf("open events = %d, want exactly 1", opens)
	}

	// Contract: exactly one terminal event, and it is `done` here.
	var terminals []string
	for _, e := range events {
		if e.Name == string(canonical.EventDone) || e.Name == string(canonical.EventError) {
			terminals = append(terminals, e.Name)
		}
	}
	if len(terminals) != 1 || terminals[0] != string(canonical.EventDone) {
		t.Fatalf("terminal events = %v, want exactly one done", terminals)
	}

	// Contract: the [DONE] sentinel follows the terminal event (05 §7.1).
	last := events[len(events)-1]
	if last.Data != "[DONE]" {
		t.Errorf("last data line = %q, want [DONE]", last.Data)
	}

	// Contract: no content event may follow the terminal event.
	terminalIdx := -1
	for i, e := range events {
		if e.Name == string(canonical.EventDone) {
			terminalIdx = i
		}
	}
	for _, e := range events[terminalIdx+1:] {
		if e.Name != "" {
			t.Errorf("event %q appears after the terminal event", e.Name)
		}
	}

	// Contract: seq is monotonically increasing (10 §2.4).
	var lastSeq int64 = -1
	var assembled strings.Builder
	for _, e := range events {
		if e.Data == "[DONE]" {
			continue
		}
		var probe struct {
			Seq   int64 `json:"seq"`
			Delta struct {
				Text string `json:"text"`
			} `json:"delta"`
		}
		if err := json.Unmarshal([]byte(e.Data), &probe); err != nil {
			t.Fatalf("event %q payload is not valid JSON: %v", e.Name, err)
		}
		if e.Name == string(canonical.EventDelta) {
			assembled.WriteString(probe.Delta.Text)
		}
		if e.Name == string(canonical.EventOpen) {
			continue // open carries no seq
		}
		if probe.Seq <= lastSeq {
			t.Errorf("seq %d is not greater than previous %d (event %q)", probe.Seq, lastSeq, e.Name)
		}
		lastSeq = probe.Seq
	}

	// Concatenating deltas in arrival order must reconstruct the message
	// without the caller reordering anything (05 §7.2).
	if got := assembled.String(); got != h.mock.Text {
		t.Errorf("assembled deltas = %q, want %q", got, h.mock.Text)
	}

	// The terminal done carries the authoritative usage and the gateway block.
	var done canonical.DoneEvent
	for _, e := range events {
		if e.Name == string(canonical.EventDone) {
			if err := json.Unmarshal([]byte(e.Data), &done); err != nil {
				t.Fatalf("decode done: %v", err)
			}
		}
	}
	if done.FinishReason != canonical.FinishStop {
		t.Errorf("finish_reason = %q, want stop", done.FinishReason)
	}
	if done.Usage.CompletionTokens == 0 {
		t.Errorf("done carries no authoritative usage: %+v", done.Usage)
	}
	if done.Gateway == nil || done.Gateway.ServedBy == nil {
		t.Error("done event is missing the gateway metadata block")
	}
}

// --- Phase 1 gate: VERIFIED upstream cancellation on client disconnect ------

// This is the gate that closes the wasted-token leak (Scenario D). It asserts
// the property at the upstream boundary — that the provider observed the
// disconnect — rather than merely that the gateway returned.
func TestClientDisconnectCancelsUpstreamGeneration(t *testing.T) {
	h := newHarness(t)
	h.mock.ChunkDelay = 40 * time.Millisecond
	h.mock.Text = strings.Repeat("token ", 200)
	h.mock.Reset()

	ctx, cancel := context.WithCancel(context.Background())

	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(`{
			"model": "chat-default",
			"messages": [{"role": "user", "content": "Hello"}],
			"stream": true
		}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+devKey)

	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}

	// Read just enough to know the generation is genuinely under way, then
	// hang up mid-stream the way a user navigating away would.
	buf := make([]byte, 256)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		n, err := resp.Body.Read(buf)
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		if strings.Contains(string(buf[:n]), "stream.delta") {
			break
		}
	}

	cancel()
	resp.Body.Close()

	// The mock records a cancellation only when its own request context is
	// cancelled — i.e. when the gateway actually tore down the UPSTREAM
	// connection. A gateway that returned to the client but leaked the
	// provider stream would fail here.
	waitFor(t, 3*time.Second, func() bool { return h.mock.Cancellations() > 0 })

	if got := h.mock.Cancellations(); got == 0 {
		t.Fatal("upstream generation was not cancelled: the provider kept generating " +
			"after the client disconnected, which is the wasted-token leak (10 §5)")
	}

	// Cancellation stops further spend; it does not make already-consumed
	// tokens free (05 §7.4, 15-cost-tracking §3). Settling a cancelled stream
	// at zero would silently drop real spend from attribution, so the input
	// tokens the provider already charged for must still be accounted.
	waitFor(t, 2*time.Second, func() bool {
		return strings.Contains(h.logBuf.String(), "stream cancelled by client")
	})

	var settled bool
	for _, line := range strings.Split(strings.TrimSpace(h.logBuf.String()), "\n") {
		var entry map[string]any
		if line == "" || json.Unmarshal([]byte(line), &entry) != nil {
			continue
		}
		if entry["msg"] != "stream cancelled by client" {
			continue
		}
		settled = true
		prompt, _ := entry["prompt_tokens"].(float64)
		if prompt <= 0 {
			t.Errorf("a cancelled stream settled at %v prompt tokens; the input was "+
				"consumed and billed, so accounting it as zero loses real spend", prompt)
		}
	}
	if !settled {
		t.Errorf("no cancellation was recorded; got logs:\n%s", h.logBuf.String())
	}
}

func waitFor(t *testing.T, limit time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A stall mid-stream must terminate with an `error` event, and once content has
// been delivered that error must NOT be retryable (10 §7).
func TestStalledStreamTerminatesWithNonRetryableError(t *testing.T) {
	h := newHarness(t)

	resp := h.behave(mockprovider.BehaviorStall).post(t, `{
		"model": "chat-default",
		"messages": [{"role": "user", "content": "Hello"}],
		"stream": true
	}`)
	defer resp.Body.Close()

	events := readSSE(t, resp.Body)

	var errEvent *canonical.ErrorEvent
	for _, e := range events {
		if e.Name == string(canonical.EventError) {
			var ev canonical.ErrorEvent
			if err := json.Unmarshal([]byte(e.Data), &ev); err != nil {
				t.Fatalf("decode error event: %v", err)
			}
			errEvent = &ev
		}
	}
	if errEvent == nil {
		t.Fatalf("expected a terminal error event, got: %+v", events)
	}
	if errEvent.Error.Type != canonical.CodeTimeout {
		t.Errorf("error type = %q, want timeout", errEvent.Error.Type)
	}
	if !errEvent.Error.DeliveredContent {
		t.Error("delivered_content should be true: a delta was emitted before the stall")
	}
	if errEvent.Error.Retryable {
		t.Error("a mid-stream error after delivered content must not be retryable (10 §7)")
	}
}

// A provider that disconnects without a terminal event must surface as an
// error, never as a clean done — claiming done would tell the caller a
// truncated answer was complete (10 §2.5).
func TestTruncatedUpstreamStreamIsReportedAsError(t *testing.T) {
	h := newHarness(t)

	resp := h.behave(mockprovider.BehaviorTruncate).post(t, `{
		"model": "chat-default",
		"messages": [{"role": "user", "content": "Hello"}],
		"stream": true
	}`)
	defer resp.Body.Close()

	events := readSSE(t, resp.Body)

	var sawDone, sawError bool
	for _, e := range events {
		switch e.Name {
		case string(canonical.EventDone):
			sawDone = true
		case string(canonical.EventError):
			sawError = true
		}
	}
	if sawDone {
		t.Error("a truncated upstream stream must not terminate with done")
	}
	if !sawError {
		t.Errorf("expected a terminal error event, got: %+v", events)
	}
}

// Tool-call argument fragments must concatenate to valid JSON by the terminal
// event (05 §7.2).
func TestStreamedToolCallArgumentsConcatenateToValidJSON(t *testing.T) {
	h := newHarness(t)

	resp := h.behave(mockprovider.BehaviorToolCall).post(t, `{
		"model": "chat-default",
		"messages": [{"role": "user", "content": "Weather in Paris?"}],
		"tools": [{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"location":{"type":"string"}}}}}],
		"stream": true
	}`)
	defer resp.Body.Close()

	events := readSSE(t, resp.Body)

	var name, id string
	var args strings.Builder
	for _, e := range events {
		if e.Name != string(canonical.EventToolCallDelta) {
			continue
		}
		var ev canonical.ToolCallDeltaEvent
		if err := json.Unmarshal([]byte(e.Data), &ev); err != nil {
			t.Fatalf("decode tool_call.delta: %v", err)
		}
		if ev.ToolCall.Name != "" {
			name = ev.ToolCall.Name
		}
		if ev.ToolCall.ID != "" {
			id = ev.ToolCall.ID
		}
		args.WriteString(ev.ToolCall.ArgumentsDelta)
	}

	if name != "get_weather" || id == "" {
		t.Errorf("tool call identity not delivered: name=%q id=%q", name, id)
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(args.String()), &parsed); err != nil {
		t.Fatalf("concatenated arguments %q are not valid JSON: %v", args.String(), err)
	}
	if parsed["location"] != "Paris" {
		t.Errorf("arguments = %v, want location=Paris", parsed)
	}
}

// --- Error taxonomy ---------------------------------------------------------

func TestErrorTaxonomyMapping(t *testing.T) {
	tests := []struct {
		name       string
		behavior   mockprovider.Behavior
		wantStatus int
		wantCode   canonical.Code
		retryable  bool
	}{
		{"upstream 429 maps to rate_limited", mockprovider.BehaviorRateLimited,
			http.StatusTooManyRequests, canonical.CodeRateLimited, true},
		{"upstream 500 maps to provider_unavailable", mockprovider.BehaviorServerError,
			http.StatusServiceUnavailable, canonical.CodeProviderUnavailable, true},
		{"upstream 529 maps to provider_unavailable", mockprovider.BehaviorOverloaded,
			http.StatusServiceUnavailable, canonical.CodeProviderUnavailable, true},
		{"upstream 400 maps to invalid_request and is not retryable", mockprovider.BehaviorBadRequest,
			http.StatusBadRequest, canonical.CodeInvalidRequest, false},
		// A bad GATEWAY credential is not the caller's auth problem. Leaking it
		// as a 401 would send them chasing their own key.
		{"upstream 401 maps to internal, never to caller 401", mockprovider.BehaviorUnauthorized,
			http.StatusInternalServerError, canonical.CodeInternal, false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			resp := h.behave(tc.behavior).post(t,
				`{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`)
			defer resp.Body.Close()

			if resp.StatusCode != tc.wantStatus {
				t.Errorf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}

			var env canonical.ErrorEnvelope
			if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
				t.Fatalf("decode error envelope: %v", err)
			}
			if env.Error == nil {
				t.Fatal("response has no error object")
			}
			if env.Error.Code != tc.wantCode {
				t.Errorf("code = %q, want %q", env.Error.Code, tc.wantCode)
			}
			if env.Error.Retryable != tc.retryable {
				t.Errorf("retryable = %v, want %v", env.Error.Retryable, tc.retryable)
			}
			if env.Error.RequestID == "" {
				t.Error("error is missing request_id")
			}
		})
	}
}

func TestFinishReasonNormalization(t *testing.T) {
	tests := []struct {
		behavior mockprovider.Behavior
		want     canonical.FinishReason
	}{
		{mockprovider.BehaviorOK, canonical.FinishStop},
		{mockprovider.BehaviorMaxTokens, canonical.FinishLength},
		{mockprovider.BehaviorRefusal, canonical.FinishContentFilter},
		{mockprovider.BehaviorToolCall, canonical.FinishToolCalls},
	}

	for _, tc := range tests {
		t.Run(string(tc.want), func(t *testing.T) {
			h := newHarness(t)
			resp := h.behave(tc.behavior).post(t,
				`{"model":"chat-default","messages":[{"role":"user","content":"hi"}],
				"tools":[{"type":"function","function":{"name":"get_weather"}}]}`)
			defer resp.Body.Close()

			var got canonical.Response
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(got.Choices) == 0 {
				t.Fatal("no choices returned")
			}
			if got.Choices[0].FinishReason != tc.want {
				t.Errorf("finish_reason = %q, want %q", got.Choices[0].FinishReason, tc.want)
			}
		})
	}
}

// --- Capability enforcement -------------------------------------------------

// A generation parameter the target does not support must be an explicit
// capability_unsupported, not a silent drop (05 §5.1).
func TestUnsupportedSamplingParameterIsRejectedExplicitly(t *testing.T) {
	h := newHarness(t)

	resp := h.post(t, `{
		"model": "chat-default",
		"messages": [{"role": "user", "content": "hi"}],
		"temperature": 0.7
	}`)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusUnprocessableEntity {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, want 422; body = %s", resp.StatusCode, body)
	}

	var env canonical.ErrorEnvelope
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Error.Code != canonical.CodeCapabilityUnsupported {
		t.Errorf("code = %q, want capability_unsupported", env.Error.Code)
	}
	// The failure must be caught before any provider call — paying an upstream
	// round trip to learn something routing already knew is waste.
	if h.mock.Requests() != 0 {
		t.Errorf("provider was called %d times; a capability mismatch must be "+
			"caught before the upstream request", h.mock.Requests())
	}
}

// --- Authentication ---------------------------------------------------------

func TestAuthenticationRejections(t *testing.T) {
	tests := []struct {
		name   string
		header string
	}{
		{"missing header", ""},
		{"malformed scheme", "Basic abc"},
		{"empty bearer", "Bearer "},
		{"unknown key", "Bearer glw_not_a_real_key"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)

			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
				h.server.URL+"/v1/chat/completions",
				strings.NewReader(`{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`))
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			resp, err := h.server.Client().Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", resp.StatusCode)
			}

			var env canonical.ErrorEnvelope
			_ = json.NewDecoder(resp.Body).Decode(&env)
			if env.Error == nil || env.Error.Code != canonical.CodeUnauthenticated {
				t.Errorf("code = %+v, want unauthenticated", env.Error)
			}
			// Every rejection reason must be indistinguishable, so key-probing
			// yields no information (05 §3).
			if env.Error.Message != "missing or invalid API key" {
				t.Errorf("message = %q; all rejection reasons must be identical",
					env.Error.Message)
			}
			if h.mock.Requests() != 0 {
				t.Error("an unauthenticated request must never reach the provider")
			}
		})
	}
}

// --- Phase 1 gate: credentials never appear in logs or error bodies ---------

func TestProviderCredentialNeverLeaks(t *testing.T) {
	h := newHarness(t)

	// Exercise both a success and a failure path, since error handling is where
	// upstream detail is most likely to be echoed back.
	ok := h.post(t, `{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`)
	okBody, _ := io.ReadAll(ok.Body)
	ok.Body.Close()

	failed := h.behave(mockprovider.BehaviorUnauthorized).post(t, `{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`)
	failBody, _ := io.ReadAll(failed.Body)
	failed.Body.Close()

	unauth, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`))
	unauth.Header.Set("Authorization", "Bearer "+devKey)
	uresp, _ := h.server.Client().Do(unauth)
	uBody, _ := io.ReadAll(uresp.Body)
	uresp.Body.Close()

	logs := h.logBuf.String()

	for name, haystack := range map[string]string{
		"success response body": string(okBody),
		"error response body":   string(failBody),
		"caller-auth body":      string(uBody),
		"logs":                  logs,
	} {
		if strings.Contains(haystack, providerSecret) {
			t.Errorf("the provider credential leaked into %s", name)
		}
		if strings.Contains(haystack, devKey) {
			t.Errorf("the caller's API key leaked into %s", name)
		}
	}

	if logs == "" {
		t.Fatal("no logs were emitted; every request must produce a structured log (13 §2)")
	}
}

// --- Phase 1 gate: every request emits a structured log --------------------

func TestEveryRequestEmitsAStructuredLogWithCorrelationID(t *testing.T) {
	h := newHarness(t)

	resp := h.post(t, `{"model":"chat-default","messages":[{"role":"user","content":"hi"}]}`)
	defer resp.Body.Close()
	requestID := resp.Header.Get("X-Request-Id")

	var found bool
	for _, line := range strings.Split(strings.TrimSpace(h.logBuf.String()), "\n") {
		if line == "" {
			continue
		}
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("log line is not structured JSON: %q", line)
		}
		if entry["msg"] == "request completed" {
			found = true
			if entry["request_id"] != requestID {
				t.Errorf("log request_id = %v, want %v (must match the header)",
					entry["request_id"], requestID)
			}
			for _, key := range []string{"team", "product", "environment",
				"prompt_tokens", "completion_tokens", "total_ms", "gateway_overhead_ms"} {
				if _, ok := entry[key]; !ok {
					t.Errorf("completion log is missing dimension %q", key)
				}
			}
		}
	}
	if !found {
		t.Errorf("no completion log emitted; got:\n%s", h.logBuf.String())
	}
}

// --- Operational endpoints --------------------------------------------------

func TestHealthAndReadiness(t *testing.T) {
	h := newHarness(t)

	// Liveness must not require a credential and must not check dependencies.
	resp, err := h.server.Client().Get(h.server.URL + "/health")
	if err != nil {
		t.Fatalf("health: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/health status = %d, want 200", resp.StatusCode)
	}

	ready, err := h.server.Client().Get(h.server.URL + "/health/ready")
	if err != nil {
		t.Fatalf("ready: %v", err)
	}
	defer ready.Body.Close()
	if ready.StatusCode != http.StatusOK {
		t.Errorf("/health/ready status = %d, want 200", ready.StatusCode)
	}

	var hr canonical.HealthResponse
	if err := json.NewDecoder(ready.Body).Decode(&hr); err != nil {
		t.Fatalf("decode readiness: %v", err)
	}
	if hr.Checks["config"] != "ok" || hr.Checks["providers"] != "ok" {
		t.Errorf("readiness checks = %+v", hr.Checks)
	}
}

func TestDrainingFailsReadinessButNotLiveness(t *testing.T) {
	mock := mockprovider.New()
	upstream := mock.Start()
	defer upstream.Close()

	cfg := config.Defaults()
	cfg.Providers = map[string]config.Provider{"anthropic": {Type: "anthropic", BaseURL: upstream.URL}}
	cfg.Models = map[string]config.Model{"chat-default": {
		Candidates: []config.Candidate{{Provider: "anthropic", Model: "claude-sonnet-5"}},
	}}

	srv := ingress.New(ingress.Deps{
		Snapshot:  config.NewSnapshot(cfg),
		Registry:  provider.NewRegistry(anthropic.New(anthropic.WithBaseURL(upstream.URL))),
		Auth:      auth.NewAuthenticator(auth.NewStaticStore(nil)),
		Log:       slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Telemetry: nil,
		Cache:     nil,
		Semantic:  nil,
		Limiter:   nil,
		Health:    nil,
		Executor:  nil,
		Ready:     func() bool { return false }, // draining
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	live, err := ts.Client().Get(ts.URL + "/health")
	if err != nil {
		t.Fatalf("liveness probe: %v", err)
	}
	defer live.Body.Close()
	if live.StatusCode != http.StatusOK {
		t.Errorf("liveness = %d during drain, want 200: a draining instance "+
			"must not be restarted", live.StatusCode)
	}

	ready, err := ts.Client().Get(ts.URL + "/health/ready")
	if err != nil {
		t.Fatalf("readiness probe: %v", err)
	}
	defer ready.Body.Close()
	if ready.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("readiness = %d during drain, want 503", ready.StatusCode)
	}
}

func TestModelsEndpointReportsLogicalModelsAndCapabilities(t *testing.T) {
	h := newHarness(t)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet,
		h.server.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+devKey)
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("models: %v", err)
	}
	defer resp.Body.Close()

	var out canonical.ModelsResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(out.Data) != 1 || out.Data[0].ID != "chat-default" {
		t.Fatalf("data = %+v, want the logical model chat-default", out.Data)
	}

	m := out.Data[0]
	if m.Status != "active" {
		t.Errorf("status = %q, want active", m.Status)
	}

	has := func(c canonical.Capability) bool {
		for _, got := range m.Capabilities {
			if got == c {
				return true
			}
		}
		return false
	}
	if !has(canonical.CapStreaming) || !has(canonical.CapTools) {
		t.Errorf("capabilities = %v, want streaming and tools", m.Capabilities)
	}
	// The concrete model must not be discoverable — the whole point of the
	// logical layer is that callers never learn which vendor backs a model.
	if strings.Contains(strings.ToLower(m.ID), "claude") {
		t.Errorf("logical model id %q leaks the vendor model", m.ID)
	}
}

// --- Request validation -----------------------------------------------------

func TestMalformedRequestsAreRejectedAtIngress(t *testing.T) {
	tests := []struct {
		name string
		body string
		code canonical.Code
	}{
		{"not JSON", `{`, canonical.CodeInvalidRequest},
		{"unknown field", `{"model":"chat-default","messages":[],"nope":1}`, canonical.CodeInvalidRequest},
		{"no messages", `{"model":"chat-default","messages":[]}`, canonical.CodeInvalidRequest},
		{"no model", `{"messages":[{"role":"user","content":"hi"}]}`, canonical.CodeInvalidRequest},
		{"unknown model", `{"model":"nope","messages":[{"role":"user","content":"hi"}]}`, canonical.CodeInvalidRequest},
		{"bad role", `{"model":"chat-default","messages":[{"role":"wizard","content":"hi"}]}`, canonical.CodeInvalidRequest},
		{"tool message without id", `{"model":"chat-default","messages":[{"role":"tool","content":"x"}]}`, canonical.CodeInvalidRequest},
		{"top_p out of range", `{"model":"chat-default","messages":[{"role":"user","content":"hi"}],"top_p":9}`, canonical.CodeInvalidRequest},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			resp := h.post(t, tc.body)
			defer resp.Body.Close()

			var env canonical.ErrorEnvelope
			_ = json.NewDecoder(resp.Body).Decode(&env)
			if env.Error == nil || env.Error.Code != tc.code {
				t.Fatalf("error = %+v, want code %q", env.Error, tc.code)
			}
			if env.Error.Retryable {
				t.Error("a malformed request must not be marked retryable")
			}
			if h.mock.Requests() != 0 {
				t.Error("a malformed request must never reach the provider (no wasted spend)")
			}
		})
	}
}

func TestOversizedRequestIsRejectedAtTheDoor(t *testing.T) {
	mock := mockprovider.New()
	upstream := mock.Start()
	defer upstream.Close()

	cfg := config.Defaults()
	cfg.Server.MaxRequestBytes = 512
	cfg.Providers = map[string]config.Provider{"anthropic": {Type: "anthropic", BaseURL: upstream.URL}}
	cfg.Models = map[string]config.Model{"chat-default": {
		Candidates: []config.Candidate{{Provider: "anthropic", Model: "claude-sonnet-5"}},
	}}

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: provider.NewRegistry(anthropic.New(anthropic.WithBaseURL(upstream.URL))),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash:   devKeyHash,
			Principal: auth.Principal{Team: "t", Product: "p", Environment: "e"},
		}})),
		Log:   slog.New(slog.NewJSONHandler(io.Discard, nil)),
		Ready: func() bool { return true },
	})
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	huge := `{"model":"chat-default","messages":[{"role":"user","content":"` +
		strings.Repeat("x", 4096) + `"}]}`

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
		ts.URL+"/v1/chat/completions", strings.NewReader(huge))
	req.Header.Set("Authorization", "Bearer "+devKey)
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if mock.Requests() != 0 {
		t.Error("an oversized request must never reach the provider")
	}
}

// TestAnUnsupportedPenaltyIsRefusedRatherThanDropped is 05 §1.1 principle 3
// made enforceable.
//
// "Silent capability loss is the single most dangerous failure mode an
// abstraction layer can have." A penalty parameter used to vanish on two of the
// three adapters: the caller set frequency_penalty, the gateway forwarded a
// request without it, and a plausible answer came back generated under settings
// nobody asked for. Nothing anywhere reported it — not an error, not a
// degradation, not a log line.
//
// The fix is the mechanism that already existed for every other capability:
// declare it, derive the requirement from the request, and let routing refuse.
// This test is what keeps the next parameter from being added without one.
func TestAnUnsupportedPenaltyIsRefusedRatherThanDropped(t *testing.T) {
	h := newHarness(t)

	const body = `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}],` +
		`"frequency_penalty":0.5}`

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+devKey)

	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	// The harness serves anthropic, which has no penalty parameters at all.
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("a frequency_penalty was accepted by a provider that has no such "+
			"parameter; it was silently dropped and the caller received an answer "+
			"generated under settings they did not request. body = %s", raw)
	}
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status = %d, want 422 capability_unsupported; body = %s",
			resp.StatusCode, raw)
	}

	var env canonical.ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if env.Error == nil || env.Error.Code != canonical.CodeCapabilityUnsupported {
		t.Errorf("code = %v, want capability_unsupported", env.Error)
	}
	if env.Error != nil && env.Error.Retryable {
		t.Error("a capability mismatch is marked retryable; retrying cannot help")
	}
}
