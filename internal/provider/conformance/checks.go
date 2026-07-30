package conformance

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// closedFinishReasons is the canonical set from 05 §6.2. It is closed: callers
// branch on it exhaustively, so an adapter producing anything else — including a
// vendor string it did not recognize — breaks every one of them.
var closedFinishReasons = map[canonical.FinishReason]bool{
	canonical.FinishStop:          true,
	canonical.FinishLength:        true,
	canonical.FinishToolCalls:     true,
	canonical.FinishContentFilter: true,
	canonical.FinishError:         true,
}

// RunCapabilityDeclarations checks the declaration itself, before any request.
//
// A declaration is a PROMISE routing filters on (06 §3), so a malformed one does
// its damage upstream of anything this suite can observe in a response: routing
// sends a request to a target that cannot serve it, and the caller gets an opaque
// vendor error at the worst possible moment.
func RunCapabilityDeclarations(t *testing.T, s Subject) {
	t.Helper()
	h := newHarness(t, s, nil)

	declared := h.adapter.DeclareCapabilities()
	if len(declared) == 0 {
		t.Fatal("the adapter declares no models, so routing can never select it")
	}

	validStyles := map[canonical.SystemPromptStyle]bool{
		canonical.SystemAsMessageRole:   true,
		canonical.SystemAsTopLevelParam: true,
		canonical.SystemAsInstruction:   true,
	}

	for _, mc := range declared {
		if mc.Provider != h.adapter.Name() {
			t.Errorf("model %q declares provider %q but the adapter is named %q",
				mc.Model, mc.Provider, h.adapter.Name())
		}
		if !validStyles[mc.SystemPromptStyle] {
			t.Errorf("model %q declares system prompt style %q, which is not one of the "+
				"three the canonical model knows about (06 §5.1)", mc.Model, mc.SystemPromptStyle)
		}
		if !mc.Has(canonical.CapStreaming) {
			t.Errorf("model %q does not declare streaming; every provider in scope supports "+
				"it, so this is almost certainly a declaration bug rather than a real gap",
				mc.Model)
		}
		if mc.MaxContextTokens <= 0 || mc.MaxOutputTokens <= 0 {
			t.Errorf("model %q has unset token limits (%+v); routing cannot filter on a "+
				"context window of zero", mc.Model, mc)
		}
		if mc.MaxStopSequences <= 0 {
			t.Errorf("model %q declares no stop-sequence limit, so the negotiator cannot "+
				"tell a supported count from an unsupported one", mc.Model)
		}
	}
}

// RunUnary asserts the fixed canonical request is served correctly, unchanged.
func RunUnary(t *testing.T, s Subject) {
	t.Helper()
	h := newHarness(t, s, nil)

	resp, err := h.adapter.Complete(context.Background(), ChatRequest(), h.target)
	if err != nil {
		t.Fatalf("the canonical request was not served: %v", err)
	}

	if resp.Object != "chat.completion" {
		t.Errorf("object = %q, want chat.completion", resp.Object)
	}
	// The response id belongs to the GATEWAY (05 §6.1) and ingress stamps it. An
	// adapter that writes a provider id here produces a value that is dead — it is
	// always overwritten — but that looks authoritative to anyone reading the
	// adapter, and would become an opaque vendor string in a contract field the
	// moment ingress stopped overwriting it.
	if resp.ID != "" {
		t.Errorf("the adapter set id = %q; the canonical id is gateway-issued (05 §6.1) "+
			"and there is nowhere in the canonical response for a provider's own id", resp.ID)
	}
	// The caller asked for a LOGICAL model and that is what must echo back; the
	// concrete model belongs in gateway.served_by, which the adapter does not
	// set (05 §6.1).
	if resp.Model != LogicalModel {
		t.Errorf("model = %q, want the logical id %q — echoing the concrete model would "+
			"leak the routing decision into the contract-stable payload", resp.Model, LogicalModel)
	}
	if len(resp.Choices) != 1 {
		t.Fatalf("choices = %d, want 1", len(resp.Choices))
	}

	choice := resp.Choices[0]
	if choice.Message.Role != canonical.RoleAssistant {
		t.Errorf("role = %q, want assistant", choice.Message.Role)
	}
	if choice.Message.Content == nil || *choice.Message.Content != h.mock.Text {
		t.Errorf("content = %v, want %q", choice.Message.Content, h.mock.Text)
	}
	if choice.FinishReason != canonical.FinishStop {
		t.Errorf("finish_reason = %q, want stop", choice.FinishReason)
	}

	// Provider-reported counts, surfaced exactly (06 §5.6). An adapter that
	// re-tokenized locally and reported its own number would pass a
	// "usage is non-zero" check and corrupt every cost report.
	if resp.Usage.PromptTokens != h.mock.InputTokens {
		t.Errorf("prompt_tokens = %d, want the provider-reported %d",
			resp.Usage.PromptTokens, h.mock.InputTokens)
	}
	if resp.Usage.CompletionTokens != h.mock.OutputTokens {
		t.Errorf("completion_tokens = %d, want the provider-reported %d",
			resp.Usage.CompletionTokens, h.mock.OutputTokens)
	}
	if resp.Usage.TotalTokens != resp.Usage.PromptTokens+resp.Usage.CompletionTokens {
		t.Errorf("total_tokens = %d, want %d", resp.Usage.TotalTokens,
			resp.Usage.PromptTokens+resp.Usage.CompletionTokens)
	}

	// Exactly ONE upstream call. This is the adapters-do-not-decide invariant
	// (06 §4.3) measured rather than assumed: a vendor SDK with retries left on,
	// or a hand-rolled loop, shows up here as 2+ and would make the Phase 3
	// outbound-amplification gate unverifiable.
	if got := h.mock.Requests(); got != 1 {
		t.Errorf("upstream requests = %d, want exactly 1 — an adapter must make one "+
			"attempt and leave retry to the reliability layer (06 §4.3)", got)
	}

	// The system prompt has to actually arrive, in whatever form this provider
	// uses for it (06 §5.1).
	if !s.SentSystemPrompt(h.lastBody(t)) {
		t.Error("the canonical system turn did not reach the provider; an adapter that " +
			"drops it still returns well-formed canonical JSON, and every answer is " +
			"silently unconditioned (06 §5.1)")
	}
}

// RunStreaming asserts the same fixed request streams correctly.
func RunStreaming(t *testing.T, s Subject) {
	t.Helper()
	h := newHarness(t, s, nil)

	req := ChatRequest()
	req.Stream = true

	stream, err := h.adapter.Stream(context.Background(), req, h.target)
	if err != nil {
		t.Fatalf("the canonical request would not stream: %v", err)
	}

	tr := Drain(t, stream)

	// Deltas must concatenate to the same full message the unary path returns.
	// This is the property that makes streaming a delivery mode rather than a
	// different answer.
	if tr.Text != h.mock.Text {
		t.Errorf("concatenated deltas = %q, want %q", tr.Text, h.mock.Text)
	}
	if len(tr.Events) < 3 {
		t.Errorf("the stream produced %d events; a genuinely incremental translation of a "+
			"multi-word response cannot be that short (06 §4.1)", len(tr.Events))
	}
	if tr.Terminal.Type != canonical.EventDone {
		t.Fatalf("terminal event = %q, want done", tr.Terminal.Type)
	}
	if tr.FinishReason != canonical.FinishStop {
		t.Errorf("finish_reason = %q, want stop", tr.FinishReason)
	}

	// The usage on `done` is AUTHORITATIVE and is what billing settles against
	// (10 §2.4, §6). A stream that reports no tokens is a stream nobody can bill.
	if tr.Usage.PromptTokens != h.mock.InputTokens || tr.Usage.CompletionTokens != h.mock.OutputTokens {
		t.Errorf("terminal usage = %+v, want prompt=%d completion=%d — usage on a stream "+
			"often requires an opt-in the adapter must set at translate time (06 §5.6)",
			tr.Usage, h.mock.InputTokens, h.mock.OutputTokens)
	}

	if got := h.mock.Requests(); got != 1 {
		t.Errorf("upstream requests = %d, want exactly 1", got)
	}
	if !s.SentSystemPrompt(h.lastBody(t)) {
		t.Error("the canonical system turn did not reach the provider on the streaming path")
	}
}

// RunToolCall asserts a tool-call response normalizes correctly.
func RunToolCall(t *testing.T, s Subject) {
	t.Helper()
	if !hasTools(t, s) {
		t.Skip("this model does not declare tool calling")
	}
	h := newHarness(t, s, func(m *mockprovider.Server) {
		m.DefaultBehavior = mockprovider.BehaviorToolCall
	})

	resp, err := h.adapter.Complete(context.Background(), ToolRequest(), h.target)
	if err != nil {
		t.Fatalf("the canonical tool request was not served: %v", err)
	}

	choice := resp.Choices[0]
	if choice.FinishReason != canonical.FinishToolCalls {
		t.Errorf("finish_reason = %q, want tool_calls — a caller that saw `stop` here would "+
			"end the exchange with the tool never run (06 §5.4)", choice.FinishReason)
	}
	// Content is null when the model chose to call a tool instead of speaking
	// (05 §6.2).
	if choice.Message.Content != nil {
		t.Errorf("content = %q, want null on a tool-call turn (05 §6.2)", *choice.Message.Content)
	}
	if len(choice.Message.ToolCalls) != 1 {
		t.Fatalf("tool_calls = %d, want 1", len(choice.Message.ToolCalls))
	}

	tc := choice.Message.ToolCalls[0]
	if tc.ID == "" {
		t.Error("the tool call has no id, so a tool result cannot be correlated back to it " +
			"on the next turn (05 §5.2)")
	}
	if tc.Type != "function" {
		t.Errorf("tool call type = %q, want function", tc.Type)
	}
	if tc.Function.Name != ToolName {
		t.Errorf("tool call name = %q, want %q", tc.Function.Name, ToolName)
	}
	// Arguments are a JSON string canonically, whatever the provider sent
	// (05 §6.2, 06 §5.2b: one provider sends a string, another an object).
	var args map[string]any
	if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err != nil {
		t.Fatalf("tool call arguments %q are not valid JSON: %v", tc.Function.Arguments, err)
	}
	if args["location"] != "Paris" {
		t.Errorf("tool call arguments = %v, want location=Paris", args)
	}

	if !s.SentToolDeclaration(h.lastBody(t), ToolName) {
		t.Errorf("the tool declaration for %q did not reach the provider in its own tool "+
			"dialect (06 §5.2a)", ToolName)
	}
}

// RunStreamingToolCall asserts streamed tool-call fragments reassemble.
func RunStreamingToolCall(t *testing.T, s Subject) {
	t.Helper()
	if !hasTools(t, s) {
		t.Skip("this model does not declare tool calling")
	}
	h := newHarness(t, s, func(m *mockprovider.Server) {
		m.DefaultBehavior = mockprovider.BehaviorToolCall
	})

	req := ToolRequest()
	req.Stream = true

	stream, err := h.adapter.Stream(context.Background(), req, h.target)
	if err != nil {
		t.Fatalf("the canonical tool request would not stream: %v", err)
	}

	tr := Drain(t, stream)
	tr.AssertToolArgumentsAreValidJSON(t)

	if tr.Terminal.Type != canonical.EventDone {
		t.Fatalf("terminal event = %q, want done", tr.Terminal.Type)
	}
	if tr.FinishReason != canonical.FinishToolCalls {
		t.Errorf("finish_reason = %q, want tool_calls", tr.FinishReason)
	}

	tc, ok := tr.ToolCalls[0]
	if !ok {
		t.Fatalf("no tool call was streamed at index 0; got indexes %v", keys(tr.ToolCalls))
	}
	if tc.ID == "" || tc.Name != ToolName {
		t.Errorf("streamed tool call = %+v, want a non-empty id and name %q", tc, ToolName)
	}

	var args map[string]any
	if err := json.Unmarshal([]byte(tc.Arguments), &args); err != nil {
		t.Fatalf("reassembled arguments %q are not valid JSON: %v", tc.Arguments, err)
	}
	if args["location"] != "Paris" {
		t.Errorf("reassembled arguments = %v, want location=Paris", args)
	}
}

// RunToolResultRoundTrip closes the multi-turn tool loop.
//
// This is the check that finds what a single-turn test cannot: the adapter must
// be able to translate its OWN canonical output back into a provider request.
// Providers disagree on how a tool result is fed back — a dedicated role
// correlated by id, a result block inside a user turn, or a response part keyed
// by function NAME with no id in the protocol at all (06 §5.2c, §5.2d) — and the
// last of those means the adapter has to recover the name from the conversation.
// An adapter that emits an id it cannot later resolve passes every single-turn
// test and breaks the second turn of every tool-using conversation.
func RunToolResultRoundTrip(t *testing.T, s Subject) {
	t.Helper()
	if !hasTools(t, s) {
		t.Skip("this model does not declare tool calling")
	}
	h := newHarness(t, s, func(m *mockprovider.Server) {
		m.DefaultBehavior = mockprovider.BehaviorToolCall
	})

	first, err := h.adapter.Complete(context.Background(), ToolRequest(), h.target)
	if err != nil {
		t.Fatalf("first turn: %v", err)
	}
	call := first.Choices[0].Message.ToolCalls[0]

	// Build turn two exactly as a caller would: echo the assistant's tool-call
	// turn back, then the result, correlated by the id the gateway handed out.
	second := ToolRequest()
	second.Messages = append(second.Messages,
		canonical.Message{
			Role:      canonical.RoleAssistant,
			ToolCalls: []canonical.ToolCall{call},
		},
		canonical.Message{
			Role:       canonical.RoleTool,
			ToolCallID: call.ID,
			Content:    canonical.TextContent("14C, clear"),
		},
	)

	h.mock.DefaultBehavior = mockprovider.BehaviorOK
	if _, err := h.adapter.Complete(context.Background(), second, h.target); err != nil {
		t.Fatalf("second turn: the adapter could not translate its own tool call back into "+
			"a request, so a multi-turn tool conversation is impossible on this provider "+
			"(06 §5.2c): %v", err)
	}
}

// RunFinishReasons asserts every provider stop vocabulary lands in the closed
// canonical set — on both the unary and the streaming path.
//
// The unrecognized case is the one that matters most. A provider can add a stop
// reason at any time, canonical FinishReason is closed (05 §9.2), and an adapter
// that passes an unknown vendor string through breaks every caller that branches
// on it. Only membership is asserted for that case: which member an adapter picks
// for a value it has never seen is a judgment call, but leaving the set is not.
func RunFinishReasons(t *testing.T, s Subject) {
	t.Helper()

	cases := []struct {
		behavior mockprovider.Behavior
		want     canonical.FinishReason
		// anyValid relaxes the assertion to set membership.
		anyValid bool
		why      string
	}{
		{behavior: mockprovider.BehaviorOK, want: canonical.FinishStop,
			why: "a natural completion"},
		{behavior: mockprovider.BehaviorMaxTokens, want: canonical.FinishLength,
			why: "truncation by the output limit; reporting `stop` would make downstream " +
				"truncation detection blind (06 §5.4)"},
		{behavior: mockprovider.BehaviorRefusal, want: canonical.FinishContentFilter,
			why: "a safety stop, which is a COMPLETE and honest outcome, not an error (10 §2.5)"},
		{behavior: mockprovider.BehaviorToolCall, want: canonical.FinishToolCalls,
			why: "the model is requesting a tool"},
		{behavior: mockprovider.BehaviorUnknownStop, anyValid: true,
			why: "an unrecognized provider stop reason must still land inside the closed set"},
	}

	for _, tc := range cases {
		name := string(tc.behavior)
		if name == "" {
			name = "ok"
		}

		t.Run("unary_"+name, func(t *testing.T) {
			if tc.behavior == mockprovider.BehaviorToolCall && !hasTools(t, s) {
				t.Skip("this model does not declare tool calling")
			}
			h := newHarness(t, s, func(m *mockprovider.Server) { m.DefaultBehavior = tc.behavior })

			req := ChatRequest()
			if tc.behavior == mockprovider.BehaviorToolCall {
				req = ToolRequest()
			}
			resp, err := h.adapter.Complete(context.Background(), req, h.target)
			if err != nil {
				t.Fatalf("behavior %q: %v", name, err)
			}
			assertFinishReason(t, resp.Choices[0].FinishReason, tc.want, tc.anyValid, tc.why)
		})

		t.Run("streaming_"+name, func(t *testing.T) {
			if tc.behavior == mockprovider.BehaviorToolCall && !hasTools(t, s) {
				t.Skip("this model does not declare tool calling")
			}
			h := newHarness(t, s, func(m *mockprovider.Server) { m.DefaultBehavior = tc.behavior })

			req := ChatRequest()
			if tc.behavior == mockprovider.BehaviorToolCall {
				req = ToolRequest()
			}
			req.Stream = true

			stream, err := h.adapter.Stream(context.Background(), req, h.target)
			if err != nil {
				t.Fatalf("behavior %q: %v", name, err)
			}
			tr := Drain(t, stream)
			if tr.Terminal.Type != canonical.EventDone {
				t.Fatalf("behavior %q terminated with %q; a stop reason is a successful "+
					"outcome, not a failure (10 §2.5)", name, tr.Terminal.Type)
			}
			assertFinishReason(t, tr.FinishReason, tc.want, tc.anyValid, tc.why)
		})
	}
}

func assertFinishReason(t *testing.T, got, want canonical.FinishReason, anyValid bool, why string) {
	t.Helper()
	if !closedFinishReasons[got] {
		t.Fatalf("finish_reason = %q, which is OUTSIDE the closed canonical set %v — a "+
			"vendor string reached a canonical value (05 §6.2)", got, keysOf(closedFinishReasons))
	}
	if !anyValid && got != want {
		t.Errorf("finish_reason = %q, want %q: %s", got, want, why)
	}
}

// RunErrorMapping asserts every upstream failure lands on the right canonical
// code, on both the unary and the streaming path.
func RunErrorMapping(t *testing.T, s Subject) {
	t.Helper()

	cases := []struct {
		behavior  mockprovider.Behavior
		want      canonical.Code
		retryable bool
		why       string
	}{
		{mockprovider.BehaviorBadRequest, canonical.CodeInvalidRequest, false,
			"a malformed request fails again on retry and must NOT be failed over — that " +
				"would burn spend on a request no provider can serve (11 §4)"},
		{mockprovider.BehaviorUnauthorized, canonical.CodeInternal, false,
			"the GATEWAY's provider credential is bad. Surfacing the caller's own 401 sends " +
				"them chasing a key that is not the problem"},
		{mockprovider.BehaviorRateLimited, canonical.CodeRateLimited, true,
			"quota exceeded; retryable after a delay"},
		{mockprovider.BehaviorServerError, canonical.CodeProviderUnavailable, true,
			"a provider internal error"},
		{mockprovider.BehaviorOverloaded, canonical.CodeProviderUnavailable, true,
			"provider saturation, whatever status number the provider chose for it"},
	}

	for _, tc := range cases {
		t.Run("unary_"+string(tc.behavior), func(t *testing.T) {
			h := newHarness(t, s, func(m *mockprovider.Server) { m.DefaultBehavior = tc.behavior })

			_, err := h.adapter.Complete(context.Background(), ChatRequest(), h.target)
			ce := wantCode(t, err, tc.want, "behavior "+string(tc.behavior)+": "+tc.why)

			if ce.Retryable != tc.retryable {
				t.Errorf("retryable = %v, want %v: callers obey this boolean instead of "+
					"re-deriving retryability, so getting it wrong is what produces a "+
					"retry storm (05 §8.3)", ce.Retryable, tc.retryable)
			}
			// A provider error body can echo prompt content or a credential
			// (14 §6, §7), so none of it may reach the caller-visible message.
			if strings.Contains(ce.Message, mockprovider.UpstreamDetail) {
				t.Errorf("the upstream error body leaked into the caller-visible message: %q",
					ce.Message)
			}
			if tc.want == canonical.CodeRateLimited && ce.RetryAfterMS <= 0 {
				t.Error("a rate_limited error carries no retry_after; a retryable error with " +
					"no delay invites the retry storm the gateway exists to prevent (01 §4.1)")
			}
			// The classification must carry the upstream status for humans, in
			// the non-contractual context block (05 §8.1).
			if ce.ProviderContext == nil || len(ce.ProviderContext.Attempts) == 0 {
				t.Error("the error carries no provider_context, so an operator cannot tell " +
					"what the upstream actually returned")
			}
		})

		t.Run("streaming_"+string(tc.behavior), func(t *testing.T) {
			h := newHarness(t, s, func(m *mockprovider.Server) { m.DefaultBehavior = tc.behavior })

			req := ChatRequest()
			req.Stream = true
			ce := streamError(t, h, req)
			if ce.Code != tc.want {
				t.Errorf("code = %q, want %q: %s", ce.Code, tc.want, tc.why)
			}
			if strings.Contains(ce.Message, mockprovider.UpstreamDetail) {
				t.Errorf("the upstream error body leaked into the caller-visible message: %q",
					ce.Message)
			}
		})
	}

	// A request that runs out of time is a canonical timeout, not a provider
	// fault: the provider was answering, just not fast enough.
	t.Run("deadline_exceeded", func(t *testing.T) {
		h := newHarness(t, s, func(m *mockprovider.Server) {
			m.DefaultBehavior = mockprovider.BehaviorSlow
			m.SlowDelay = 2 * time.Second
		})

		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err := h.adapter.Complete(ctx, ChatRequest(), h.target)
		wantCode(t, err, canonical.CodeTimeout, "a request that exceeded its deadline")
	})
}

// streamError returns the canonical error a failing stream produced, from
// whichever of the two places it can appear.
//
// Both are legitimate. When the failure status arrives before any event, Stream
// itself returns the error; when it arrives mid-flight, it becomes a terminal
// error event. The suite accepts either rather than forcing a shape, because the
// distinction is a property of when the provider failed, not of adapter quality.
func streamError(t *testing.T, h *harness, req *canonical.Request) *canonical.Error {
	t.Helper()

	stream, err := h.adapter.Stream(context.Background(), req, h.target)
	if err != nil {
		return canonical.AsError(err)
	}
	defer func() { _ = stream.Close() }()

	for stream.Next() {
		if ev := stream.Event(); ev.Type == canonical.EventError {
			if ev.Err == nil {
				t.Fatal("a terminal error event carried no error payload")
			}
			return ev.Err
		}
	}
	if err := stream.Err(); err != nil {
		return canonical.AsError(err)
	}
	t.Fatal("the stream completed cleanly, but the provider was configured to fail")
	return nil
}

// RunTruncatedStream asserts an upstream that dies mid-generation is reported as
// a failure, not as a complete answer.
//
// This is 06 §7.2's silent truncation: a stream that ends after partial content
// with no terminal signal. Claiming `done` here tells the caller a cut-off answer
// was complete, which is Scenario F — the degradation nobody noticed for days.
func RunTruncatedStream(t *testing.T, s Subject) {
	t.Helper()
	h := newHarness(t, s, func(m *mockprovider.Server) {
		m.DefaultBehavior = mockprovider.BehaviorTruncate
		m.Text = "one two three four five six"
	})

	req := ChatRequest()
	req.Stream = true

	stream, err := h.adapter.Stream(context.Background(), req, h.target)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}

	tr := Drain(t, stream)

	if tr.Terminal.Type != canonical.EventError {
		t.Fatalf("terminal event = %q, want error — an upstream that vanished mid-generation "+
			"must never be presented as a clean done (10 §2.5)", tr.Terminal.Type)
	}
	if !tr.DeliveredContent {
		t.Error("no content was delivered before the truncation, so this test is not " +
			"exercising the partial-answer case it exists for")
	}
	if tr.Text == h.mock.Text {
		t.Error("the full text arrived, so the mock did not actually truncate")
	}
}

// RunCancellation asserts a client disconnect cancels the UPSTREAM generation.
//
// The assertion is at the upstream boundary — the mock records a cancellation
// only when its OWN request context is torn down — because every weaker check
// passes while the wasted-token leak ships. A gateway that returned to the client
// but left the provider generating looks correct from the outside and bills for
// tokens nobody will read (10 §5, 01 Scenario D).
//
// Both teardown paths are exercised, because ingress uses both: it cancels the
// context on disconnect AND closes the stream on the deferred path.
func RunCancellation(t *testing.T, s Subject) {
	t.Helper()

	// The stall behavior makes this deterministic: the mock emits one delta and
	// then holds the connection open until its context ends, so there is no race
	// between the test cancelling and the generation finishing on its own.
	newStalled := func(t *testing.T) *harness {
		return newHarness(t, s, func(m *mockprovider.Server) {
			m.DefaultBehavior = mockprovider.BehaviorStall
			m.Text = "one two three four five"
		})
	}

	t.Run("context_cancellation", func(t *testing.T) {
		h := newStalled(t)

		ctx, cancel := context.WithCancel(context.Background())
		req := ChatRequest()
		req.Stream = true

		stream, err := h.adapter.Stream(ctx, req, h.target)
		if err != nil {
			cancel()
			t.Fatalf("stream: %v", err)
		}
		readUntilFirstDelta(t, stream)

		cancel()
		_ = stream.Close()

		waitFor(t, 3*time.Second, func() bool { return h.mock.Cancellations() > 0 },
			"the upstream generation was not cancelled: the provider kept generating after "+
				"the client disconnected, which is the wasted-token leak (10 §5)")
	})

	t.Run("close_without_cancellation", func(t *testing.T) {
		h := newStalled(t)

		req := ChatRequest()
		req.Stream = true

		// A live context, closed explicitly. This is the path ingress takes on
		// its deferred Close, and an adapter that relies only on ctx would leak
		// the generation here while passing the test above.
		stream, err := h.adapter.Stream(context.Background(), req, h.target)
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		readUntilFirstDelta(t, stream)

		if err := stream.Close(); err != nil {
			t.Logf("Close returned %v (acceptable: the connection was torn down mid-response)", err)
		}

		waitFor(t, 3*time.Second, func() bool { return h.mock.Cancellations() > 0 },
			"Close did not cancel the upstream generation; closing the response body alone "+
				"is not enough when the request context is still live (10 §5)")
	})
}

func readUntilFirstDelta(t *testing.T, stream provider.Stream) {
	t.Helper()
	for stream.Next() {
		if stream.Event().Type == canonical.EventDelta {
			return
		}
	}
	t.Fatal("the stream produced no content delta, so there was no live generation to cancel")
}

// RunCapabilityPromises is the "a declared capability is a promise" check
// (06 §3, §4.1).
//
// It is driven BY the declaration rather than by a hardcoded expectation, which
// is what lets one body of assertions cover providers that genuinely disagree:
// for each capability, a declaration of true must mean the request is served, and
// a declaration of false must mean an explicit capability_unsupported. Silently
// dropping a caller's parameter is forbidden in both directions — it changes the
// answer they get without telling them (05 §5.1).
func RunCapabilityPromises(t *testing.T, s Subject) {
	t.Helper()

	temp := FixtureTemperature
	seed := int64(42)

	cases := []struct {
		name   string
		need   canonical.Capability
		mutate func(*canonical.Request)
		// verify runs only when the capability IS declared, and checks the
		// parameter actually reached the provider.
		verify func(t *testing.T, s Subject, body map[string]any)
	}{
		{
			name:   "sampling_params",
			need:   canonical.CapSamplingParams,
			mutate: func(r *canonical.Request) { r.Temperature = &temp },
			verify: func(t *testing.T, s Subject, body map[string]any) {
				if !s.SentSamplingParams(body) {
					t.Error("sampling_params is declared but the caller's temperature never " +
						"reached the provider; a declared capability that is quietly " +
						"discarded is the same defect as an overstated one (06 §3)")
				}
			},
		},
		{
			name:   "seed",
			need:   canonical.CapSeed,
			mutate: func(r *canonical.Request) { r.Seed = &seed },
		},
		{
			name: "json_mode",
			need: canonical.CapJSONMode,
			mutate: func(r *canonical.Request) {
				r.ResponseFormat = &canonical.ResponseFormat{Type: "json_object"}
			},
		},
		{
			name: "json_schema",
			need: canonical.CapJSONSchema,
			mutate: func(r *canonical.Request) {
				r.ResponseFormat = &canonical.ResponseFormat{
					Type:   "json_schema",
					Schema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}`),
				}
			},
		},
		{
			name: "vision",
			need: canonical.CapVision,
			mutate: func(r *canonical.Request) {
				r.Messages = append(r.Messages, canonical.Message{
					Role: canonical.RoleUser,
					Content: canonical.Content{Parts: []canonical.ContentPart{
						{Type: canonical.PartText, Text: "What is in this image?"},
						{Type: canonical.PartImage, Source: &canonical.MediaSource{
							// Inline bytes, not a URL: providers disagree on
							// whether they will fetch a caller-supplied URL, and
							// that is a media-DELIVERY difference rather than a
							// vision capability (06 §5.7).
							Kind:      canonical.SourceBase64,
							MediaType: "image/png",
							Data:      "iVBORw0KGgo=",
						}},
					}},
				})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, s, nil)

			req := ChatRequest()
			tc.mutate(req)

			_, err := h.adapter.Complete(context.Background(), req, h.target)

			if h.caps.Has(tc.need) {
				if err != nil {
					t.Fatalf("model %q declares %q but the request was refused: %v — a "+
						"declared capability is a promise the translate methods keep "+
						"(06 §4.1)", h.target.Model, tc.need, err)
				}
				if tc.verify != nil {
					tc.verify(t, s, h.lastBody(t))
				}
				return
			}

			ce := wantCode(t, err, canonical.CodeCapabilityUnsupported,
				"model "+h.target.Model+" does not declare "+string(tc.need))
			if !strings.Contains(ce.Message, string(tc.need)) {
				t.Errorf("message %q does not name the missing capability %q; "+
					"\"unsupported\" without saying what is a support ticket, not an "+
					"error message", ce.Message, tc.need)
			}
		})
	}
}

// RunVendorLeakage asserts no provider spelling reaches a canonical value
// (06 §4.2).
//
// It serializes every canonical artifact the adapter produces — responses,
// stream events, errors — and searches for vendor vocabulary. The check is
// mechanical on purpose: "a provider name outside an adapter is a defect
// regardless of behavior", so it must be caught by something that cannot be
// argued with rather than by review.
func RunVendorLeakage(t *testing.T, s Subject) {
	t.Helper()
	vocabulary := s.vocabulary()

	scan := func(t *testing.T, what string, payload any) {
		t.Helper()
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("%s does not serialize: %v", what, err)
		}
		for _, word := range vocabulary {
			if strings.Contains(string(raw), word) {
				t.Errorf("%s contains the provider spelling %q: %s", what, word, raw)
			}
		}
	}

	t.Run("unary_response", func(t *testing.T) {
		h := newHarness(t, s, nil)
		resp, err := h.adapter.Complete(context.Background(), ChatRequest(), h.target)
		if err != nil {
			t.Fatalf("complete: %v", err)
		}
		scan(t, "the canonical response", resp)
		if strings.Contains(mustJSON(t, resp), s.Model) {
			t.Errorf("the canonical response names the concrete model %q; the contract-stable "+
				"payload echoes the LOGICAL model and the concrete one belongs in the "+
				"gateway metadata block (05 §6.1)", s.Model)
		}
	})

	t.Run("stream_events", func(t *testing.T) {
		h := newHarness(t, s, nil)
		req := ChatRequest()
		req.Stream = true

		stream, err := h.adapter.Stream(context.Background(), req, h.target)
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		tr := Drain(t, stream)
		for i, ev := range tr.Canonical {
			scan(t, "canonical stream event "+itoa(i), ev)
		}
	})

	t.Run("errors", func(t *testing.T) {
		for _, behavior := range []mockprovider.Behavior{
			mockprovider.BehaviorBadRequest,
			mockprovider.BehaviorUnauthorized,
			mockprovider.BehaviorRateLimited,
			mockprovider.BehaviorServerError,
		} {
			h := newHarness(t, s, func(m *mockprovider.Server) { m.DefaultBehavior = behavior })
			_, err := h.adapter.Complete(context.Background(), ChatRequest(), h.target)
			if err == nil {
				t.Fatalf("behavior %q produced no error", behavior)
			}
			// The wrapped cause deliberately DOES carry the upstream body for
			// server-side logs; only the serialized envelope the caller receives
			// is scanned (14 §6, §7).
			scan(t, "the canonical error envelope for behavior "+string(behavior),
				canonical.AsError(err).Envelope())
		}
	})
}

func hasTools(t *testing.T, s Subject) bool {
	t.Helper()
	h := newHarness(t, s, nil)
	return h.caps.Has(canonical.CapTools)
}

func waitFor(t *testing.T, limit time.Duration, cond func() bool, message string) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(message)
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

func keys(m map[int]*ToolCallTranscript) []int {
	out := make([]int, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func keysOf(m map[canonical.FinishReason]bool) []canonical.FinishReason {
	out := make([]canonical.FinishReason, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}
