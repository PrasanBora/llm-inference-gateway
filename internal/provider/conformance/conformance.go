// Package conformance is the provider-adapter conformance suite
// (06-provider-abstraction §8).
//
// # What this is for
//
// 06 §8 makes a claim the rest of the design leans on: onboarding provider N+1
// is bounded, mechanical work. The conformance suite is the mechanism that makes
// that claim true rather than aspirational. It is "a fixed battery of canonical
// requests exercising every capability and every §5 translation, run against the
// new adapter", and the promise it encodes is exact:
//
//	an adapter that passes conformance is BY DEFINITION swappable, because
//	conformance is exactly the set of promises the canonical contract makes.
//
// New providers do not get to define new behavior. They get to satisfy the
// existing contract.
//
// # How to run a new adapter through it
//
// Add one entry to adapters_test.go in this package:
//
//	conformance.Run(t, conformance.Subject{
//	    New:   func(baseURL string) provider.Adapter { return myprovider.New(...) },
//	    Model: "the-concrete-model-id",
//	    SentSystemPrompt:    func(body map[string]any) bool { ... },
//	    SentSamplingParams:  func(body map[string]any) bool { ... },
//	    SentToolDeclaration: func(body map[string]any, name string) bool { ... },
//	    VendorVocabulary:    []string{ /* this provider's own spellings */ },
//	})
//
// # Why the Subject carries vendor-aware predicates
//
// Most of this suite is deliberately vendor-blind: it drives the exported
// Adapter interface and inspects only canonical values, which is what lets one
// body of assertions apply to every provider. But three of the §5 translations —
// did the system prompt actually arrive, did the sampling parameters actually
// arrive, did the tool schema actually arrive — are only checkable by looking at
// the UPSTREAM request, whose field names are vendor-specific by definition.
//
// Rather than teach this package every wire format (which would put provider
// knowledge outside an adapter and break 06 §4.2), the Subject supplies a small
// predicate per check. The predicate lives in the adapter's own test file, which
// is allowed to know its vendor's spellings. The suite keeps the assertions and
// the reasons; the adapter contributes only the lookup.
//
// Without these, an adapter could pass the whole suite while silently dropping
// the system prompt — every response would still be well-formed canonical JSON,
// and every answer would be unconditioned.
package conformance

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// LogicalModel is the alias every fixture targets.
//
// It is a LOGICAL id on purpose: the suite asserts the canonical response echoes
// this and not the concrete model, which is the 05 §6.1 promise that a caller
// asking for "chat-default" gets "chat-default" back no matter who served it.
const LogicalModel = "chat-default"

// SystemPrompt is the fixture's system turn. Its text is distinctive so a
// predicate can find it in an upstream body without matching prompt content by
// accident.
const SystemPrompt = "You are a terse assistant. Answer in one sentence."

// ToolName is the tool the fixtures declare.
const ToolName = "get_weather"

// FixtureTemperature is the sampling value the capability-promise checks send.
const FixtureTemperature = 0.25

// Subject describes one adapter under test.
type Subject struct {
	// New builds the adapter pointed at the mock provider's ROOT url. The
	// adapter appends its own versioned path, so this is never a full endpoint.
	New func(baseURL string) provider.Adapter

	// Model is the concrete model id to exercise. It must be one the adapter
	// declares, which the suite checks first — a subject naming an undeclared
	// model would silently exercise a zero-value capability set and pass tests
	// that prove nothing.
	Model string

	// SentSystemPrompt reports whether the upstream body carries the canonical
	// system turn, in whatever form this provider uses for it (06 §5.1).
	SentSystemPrompt func(body map[string]any) bool

	// SentSamplingParams reports whether the upstream body carries the caller's
	// temperature (06 §2.2.2). Only consulted when the model declares
	// sampling_params.
	SentSamplingParams func(body map[string]any) bool

	// SentToolDeclaration reports whether the upstream body declares a tool by
	// name, in this provider's tool dialect (06 §5.2a).
	SentToolDeclaration func(body map[string]any, name string) bool

	// VendorVocabulary is this provider's own stop-reason, error, and field
	// spellings. The suite asserts none of them appear in any canonical value
	// (06 §4.2). It is additive to the shared list every adapter is checked
	// against, so a leak of ANOTHER provider's vocabulary also fails.
	VendorVocabulary []string
}

// SharedVendorVocabulary is every provider spelling the suite forbids in
// canonical values, across all adapters.
//
// # The curation rule
//
// A string belongs here if and only if it is a provider spelling that is NOT
// also a legitimate canonical value. That exclusion is not a loophole, it is the
// whole reason the list is hand-written rather than generated: one provider's
// stop reason really is the literal string "stop", which is also the canonical
// finish reason, so forbidding it would fail every correct adapter. Anything
// where the two vocabularies genuinely coincide cannot be caught by string
// search and is covered instead by the closed-set membership check in
// RunFinishReasons.
//
// Every entry is checked against ALL adapters, not just the one that owns it.
// That is deliberate: an adapter leaking a competitor's vocabulary is at least
// as alarming as leaking its own.
var SharedVendorVocabulary = []string{
	// Stop reasons that are not canonical finish reasons.
	"end_turn", "tool_use", "refusal", "max_tokens",
	"STOP", "MAX_TOKENS", "SAFETY", "RECITATION", "MALFORMED_FUNCTION_CALL",
	// Stream and payload framing.
	"chat.completion.chunk", "message_start", "message_stop",
	"content_block_delta", "input_json_delta", "text_delta",
	"candidates", "usageMetadata", "promptTokenCount", "candidatesTokenCount",
	"systemInstruction", "functionDeclarations", "functionCall", "functionResponse",
	"generationConfig", "responseMimeType", "max_completion_tokens", "stream_options",
	// Error vocabularies.
	"invalid_request_error", "rate_limit_error", "overloaded_error",
	"authentication_error", "insufficient_quota", "context_length_exceeded",
	"INVALID_ARGUMENT", "RESOURCE_EXHAUSTED", "FAILED_PRECONDITION", "UNAUTHENTICATED",
	// The mock's novel stop reason, in both spellings it is emitted in.
	mockprovider.UnknownStopReason, strings.ToUpper(mockprovider.UnknownStopReason),
	// Upstream error detail, which must never reach a caller (14 §6, §7).
	mockprovider.UpstreamDetail,
}

// Run drives an adapter through the whole battery.
//
// Every check is a subtest so a failure names the promise that broke rather than
// just the adapter that broke it.
func Run(t *testing.T, s Subject) {
	t.Helper()
	s.validate(t)

	t.Run("declared_capabilities_are_honest", func(t *testing.T) { RunCapabilityDeclarations(t, s) })
	t.Run("unary_serves_the_canonical_request", func(t *testing.T) { RunUnary(t, s) })
	t.Run("streaming_serves_the_canonical_request", func(t *testing.T) { RunStreaming(t, s) })
	t.Run("unary_tool_call", func(t *testing.T) { RunToolCall(t, s) })
	t.Run("streaming_tool_call", func(t *testing.T) { RunStreamingToolCall(t, s) })
	t.Run("tool_result_round_trip", func(t *testing.T) { RunToolResultRoundTrip(t, s) })
	t.Run("finish_reasons_land_in_the_closed_set", func(t *testing.T) { RunFinishReasons(t, s) })
	t.Run("upstream_statuses_map_to_canonical_codes", func(t *testing.T) { RunErrorMapping(t, s) })
	t.Run("truncated_stream_terminates_with_error", func(t *testing.T) { RunTruncatedStream(t, s) })
	t.Run("client_disconnect_cancels_upstream", func(t *testing.T) { RunCancellation(t, s) })
	t.Run("declared_capabilities_are_kept", func(t *testing.T) { RunCapabilityPromises(t, s) })
	t.Run("no_vendor_string_reaches_canonical_form", func(t *testing.T) { RunVendorLeakage(t, s) })
}

func (s Subject) validate(t *testing.T) {
	t.Helper()
	switch {
	case s.New == nil:
		t.Fatal("Subject.New is required")
	case s.Model == "":
		t.Fatal("Subject.Model is required")
	case s.SentSystemPrompt == nil:
		t.Fatal("Subject.SentSystemPrompt is required: an adapter that silently drops the " +
			"system prompt passes every other check in this suite")
	case s.SentSamplingParams == nil:
		t.Fatal("Subject.SentSamplingParams is required")
	case s.SentToolDeclaration == nil:
		t.Fatal("Subject.SentToolDeclaration is required")
	}
}

// vocabulary returns the shared list plus this subject's own.
func (s Subject) vocabulary() []string {
	out := make([]string, 0, len(SharedVendorVocabulary)+len(s.VendorVocabulary))
	out = append(out, SharedVendorVocabulary...)
	out = append(out, s.VendorVocabulary...)
	return out
}

// harness is one adapter wired to one mock provider.
//
// A fresh harness per check keeps the mock's behavior field from being written
// by one subtest while another subtest's in-flight handler reads it — the kind
// of shared-fixture race the race detector is non-optional for (ADR-0015).
type harness struct {
	mock    *mockprovider.Server
	server  *httptest.Server
	adapter provider.Adapter
	target  provider.Target
	caps    canonical.ModelCapabilities

	mu     sync.Mutex
	bodies []map[string]any
}

func newHarness(t *testing.T, s Subject, configure func(*mockprovider.Server)) *harness {
	t.Helper()

	h := &harness{mock: mockprovider.New()}
	if configure != nil {
		configure(h.mock)
	}
	h.mock.OnRequest = func(body map[string]any) {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.bodies = append(h.bodies, body)
	}

	h.server = h.mock.Start()
	t.Cleanup(h.server.Close)

	h.adapter = s.New(h.server.URL)
	h.target = provider.Target{Provider: h.adapter.Name(), Model: s.Model}

	for _, mc := range h.adapter.DeclareCapabilities() {
		if mc.Model == s.Model {
			h.caps = mc
		}
	}
	if h.caps.Model == "" {
		t.Fatalf("adapter %q does not declare model %q, so this subject would exercise an "+
			"empty capability set", h.adapter.Name(), s.Model)
	}
	return h
}

// lastBody returns the most recent upstream request body the mock decoded.
func (h *harness) lastBody(t *testing.T) map[string]any {
	t.Helper()
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.bodies) == 0 {
		t.Fatal("the mock provider never received a request body")
	}
	return h.bodies[len(h.bodies)-1]
}

// ChatRequest is THE canonical request of 06 §8: one fixed body that every
// adapter must serve, unchanged, with equivalent results.
//
// It deliberately sets no temperature. Sampling parameters are exactly the axis
// where the three adapters disagree — one provider REJECTS them — so putting one
// in the shared fixture would make the shared fixture unserviceable by a
// conforming adapter. The parameter is exercised instead by
// RunCapabilityPromises, which branches on the declaration.
func ChatRequest() *canonical.Request {
	maxTokens := 256
	return &canonical.Request{
		Model: canonical.Target{Logical: LogicalModel},
		Messages: []canonical.Message{
			{Role: canonical.RoleSystem, Content: canonical.TextContent(SystemPrompt)},
			{Role: canonical.RoleUser, Content: canonical.TextContent("What is the weather in Paris?")},
		},
		MaxTokens: &maxTokens,
	}
}

// ToolRequest is the canonical tool-calling fixture.
func ToolRequest() *canonical.Request {
	req := ChatRequest()
	req.Tools = []canonical.Tool{{
		Type: "function",
		Function: canonical.ToolFunction{
			Name:        ToolName,
			Description: "Get the current weather for a location.",
			Parameters: json.RawMessage(`{
				"type": "object",
				"properties": {
					"location": {"type": "string", "description": "City name."},
					"unit": {"type": "string", "enum": ["c", "f"]}
				},
				"required": ["location"]
			}`),
		},
	}}
	req.ToolChoice = &canonical.ToolChoice{Mode: "auto"}
	return req
}

// wantCode asserts an error is canonical and carries the expected code.
func wantCode(t *testing.T, err error, want canonical.Code, context string) *canonical.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected a %q error, got success", context, want)
	}
	ce := canonical.AsError(err)
	if ce.Code != want {
		t.Fatalf("%s: code = %q, want %q (message: %s)", context, ce.Code, want, ce.Message)
	}
	return ce
}
