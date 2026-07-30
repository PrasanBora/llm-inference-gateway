package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

func caps(t *testing.T, model string) canonical.ModelCapabilities {
	t.Helper()
	mc, ok := declaredModels()[model]
	if !ok {
		t.Fatalf("model %q is not declared", model)
	}
	return mc
}

func target(model string) provider.Target {
	return provider.Target{Provider: ProviderName, Model: model}
}

// The system prompt is a message role canonically but a top-level field here.
// Lifting it is the single most visible translation the adapter performs
// (06 §5).
func TestTranslateRequestLiftsSystemPrompt(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleSystem, Content: canonical.TextContent("be terse")},
			{Role: canonical.RoleUser, Content: canonical.TextContent("hello")},
			{Role: canonical.RoleSystem, Content: canonical.TextContent("and precise")},
		},
	}

	params, err := TranslateRequest(req, target("claude-sonnet-5"), caps(t, "claude-sonnet-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	if len(params.System) != 2 {
		t.Fatalf("system blocks = %d, want 2 (both system turns lifted)", len(params.System))
	}
	if params.System[0].Text != "be terse" || params.System[1].Text != "and precise" {
		t.Errorf("system blocks lost their order: %+v", params.System)
	}
	if len(params.Messages) != 1 {
		t.Errorf("messages = %d, want 1 — system turns must not remain in the conversation",
			len(params.Messages))
	}
}

// max_tokens is optional canonically but required by the provider, so the
// adapter must supply one — and must clamp it to the target's ceiling rather
// than letting the provider reject it (05 §5.1).
func TestTranslateRequestSuppliesAndClampsMaxTokens(t *testing.T) {
	base := func() *canonical.Request {
		return &canonical.Request{
			Model:    canonical.Target{Logical: "chat-default"},
			Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
		}
	}

	t.Run("supplies a default", func(t *testing.T) {
		params, err := TranslateRequest(base(), target("claude-sonnet-5"), caps(t, "claude-sonnet-5"))
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if params.MaxTokens != defaultMaxTokens {
			t.Errorf("max_tokens = %d, want the default %d", params.MaxTokens, defaultMaxTokens)
		}
	})

	t.Run("clamps to the model ceiling", func(t *testing.T) {
		req := base()
		huge := 999_999_999
		req.MaxTokens = &huge

		mc := caps(t, "claude-haiku-4-5")
		params, err := TranslateRequest(req, target("claude-haiku-4-5"), mc)
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if int(params.MaxTokens) != mc.MaxOutputTokens {
			t.Errorf("max_tokens = %d, want it clamped to %d", params.MaxTokens, mc.MaxOutputTokens)
		}
	})
}

// A generation parameter the target does not accept must be an explicit
// capability_unsupported, never a silent drop (05 §5.1).
func TestTranslateRequestRejectsUnsupportedSamplingParams(t *testing.T) {
	temp := 0.5
	req := &canonical.Request{
		Model:       canonical.Target{Logical: "chat-default"},
		Messages:    []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
		Temperature: &temp,
	}

	_, err := TranslateRequest(req, target("claude-sonnet-5"), caps(t, "claude-sonnet-5"))
	if err == nil {
		t.Fatal("expected a capability error; a silently-dropped temperature changes " +
			"the answer without telling the caller")
	}
	ce := canonical.AsError(err)
	if ce.Code != canonical.CodeCapabilityUnsupported {
		t.Errorf("code = %q, want capability_unsupported", ce.Code)
	}
	if !strings.Contains(ce.Message, string(canonical.CapSamplingParams)) {
		t.Errorf("message %q should name the missing capability", ce.Message)
	}
}

// Tool declarations differ structurally: canonical nests under `function` with
// `parameters`; the provider is flat with `input_schema` (06 §5).
func TestTranslateRequestTranslatesToolSchema(t *testing.T) {
	req := &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("weather?")}},
		Tools: []canonical.Tool{{
			Type: "function",
			Function: canonical.ToolFunction{
				Name:        "get_weather",
				Description: "Get current weather.",
				Parameters: json.RawMessage(`{
					"type":"object",
					"properties":{"location":{"type":"string"}},
					"required":["location"]
				}`),
			},
		}},
		ToolChoice: &canonical.ToolChoice{Mode: "required"},
	}

	params, err := TranslateRequest(req, target("claude-sonnet-5"), caps(t, "claude-sonnet-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if len(params.Tools) != 1 || params.Tools[0].OfTool == nil {
		t.Fatalf("tools = %+v", params.Tools)
	}
	tool := params.Tools[0].OfTool
	if tool.Name != "get_weather" {
		t.Errorf("name = %q", tool.Name)
	}
	if len(tool.InputSchema.Required) != 1 || tool.InputSchema.Required[0] != "location" {
		t.Errorf("required = %v, want [location]", tool.InputSchema.Required)
	}
	if tool.InputSchema.Properties == nil {
		t.Error("properties were not carried across")
	}
	// "required" maps to the provider's any-tool choice.
	if params.ToolChoice.OfAny == nil {
		t.Errorf("tool_choice = %+v, want the any variant", params.ToolChoice)
	}
}

// Tool results differ structurally too: canonical uses a dedicated `tool` role
// correlated by id; the provider expresses it as a tool_result block inside a
// user turn (06 §5).
func TestTranslateRequestMapsToolResultsIntoUserTurns(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleUser, Content: canonical.TextContent("weather?")},
			{Role: canonical.RoleAssistant, Content: canonical.TextContent(""), ToolCalls: []canonical.ToolCall{{
				ID: "call_1", Type: "function",
				Function: canonical.ToolCallFunction{Name: "get_weather", Arguments: `{"location":"Paris"}`},
			}}},
			{Role: canonical.RoleTool, ToolCallID: "call_1", Content: canonical.TextContent("14C, clear")},
		},
	}

	params, err := TranslateRequest(req, target("claude-sonnet-5"), caps(t, "claude-sonnet-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if len(params.Messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(params.Messages))
	}
	if params.Messages[2].Role != sdk.MessageParamRoleUser {
		t.Errorf("the tool result must ride in a user turn, got role %q", params.Messages[2].Role)
	}
}

func TestTranslateRequestRejectsToolMessageWithoutID(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleTool, Content: canonical.TextContent("result")},
		},
	}
	_, err := TranslateRequest(req, target("claude-sonnet-5"), caps(t, "claude-sonnet-5"))
	if canonical.AsError(err).Code != canonical.CodeInvalidRequest {
		t.Errorf("err = %v, want invalid_request", err)
	}
}

func TestTranslateRequestRejectsMalformedToolCallArguments(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleUser, Content: canonical.TextContent("hi")},
			{Role: canonical.RoleAssistant, ToolCalls: []canonical.ToolCall{{
				ID: "call_1", Function: canonical.ToolCallFunction{Name: "f", Arguments: "{not json"},
			}}},
		},
	}
	_, err := TranslateRequest(req, target("claude-sonnet-5"), caps(t, "claude-sonnet-5"))
	if canonical.AsError(err).Code != canonical.CodeInvalidRequest {
		t.Errorf("err = %v, want invalid_request", err)
	}
}

// The escape hatch is namespaced and applies only on this provider (05 §5.1).
func TestProviderOptionsAreApplied(t *testing.T) {
	req := &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
		ProviderOptions: map[string]json.RawMessage{
			ProviderName:   json.RawMessage(`{"top_k": 5}`),
			"someone-else": json.RawMessage(`{"nonsense": true}`),
		},
	}

	params, err := TranslateRequest(req, target("claude-sonnet-5"), caps(t, "claude-sonnet-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if params.TopK.Value != 5 {
		t.Errorf("top_k = %v, want the escape-hatch value 5", params.TopK)
	}
}

// Every provider stop reason must land in the closed canonical set (05 §6.2).
func TestFinishReasonNormalizationIsTotal(t *testing.T) {
	tests := map[sdk.StopReason]canonical.FinishReason{
		sdk.StopReasonEndTurn:                    canonical.FinishStop,
		sdk.StopReasonStopSequence:               canonical.FinishStop,
		sdk.StopReasonMaxTokens:                  canonical.FinishLength,
		sdk.StopReasonModelContextWindowExceeded: canonical.FinishLength,
		sdk.StopReasonToolUse:                    canonical.FinishToolCalls,
		sdk.StopReasonRefusal:                    canonical.FinishContentFilter,
		// A paused turn is complete-but-partial. Reporting `stop` would claim
		// natural completion for a truncated answer.
		sdk.StopReasonPauseTurn: canonical.FinishLength,
	}

	valid := map[canonical.FinishReason]bool{
		canonical.FinishStop: true, canonical.FinishLength: true,
		canonical.FinishToolCalls: true, canonical.FinishContentFilter: true,
		canonical.FinishError: true,
	}

	for in, want := range tests {
		if got := TranslateFinishReason(in); got != want {
			t.Errorf("TranslateFinishReason(%q) = %q, want %q", in, got, want)
		}
	}

	// An unrecognized value must still land inside the closed set rather than
	// passing a vendor string through.
	got := TranslateFinishReason(sdk.StopReason("something_new_2027"))
	if !valid[got] {
		t.Errorf("an unknown provider stop reason produced %q, which is outside "+
			"the closed canonical set", got)
	}
}

func TestClassifyErrorMapsUpstreamStatuses(t *testing.T) {
	tests := []struct {
		status int
		want   canonical.Code
		retry  bool
	}{
		{400, canonical.CodeInvalidRequest, false},
		{404, canonical.CodeInvalidRequest, false},
		{413, canonical.CodeInvalidRequest, false},
		// The gateway's own credential being bad is not the caller's auth
		// problem; leaking it as 401 sends them chasing their own key.
		{401, canonical.CodeInternal, false},
		{403, canonical.CodeInternal, false},
		{408, canonical.CodeTimeout, true},
		{429, canonical.CodeRateLimited, true},
		{500, canonical.CodeProviderUnavailable, true},
		{529, canonical.CodeProviderUnavailable, true},
	}

	for _, tc := range tests {
		got := classifyStatus(tc.status, errors.New("upstream detail"))
		if got.Code != tc.want {
			t.Errorf("status %d -> %q, want %q", tc.status, got.Code, tc.want)
		}
		if got.Retryable != tc.retry {
			t.Errorf("status %d retryable = %v, want %v", tc.status, got.Retryable, tc.retry)
		}
		if strings.Contains(got.Message, "upstream detail") {
			t.Errorf("status %d: the upstream message leaked into the caller-visible "+
				"message %q", tc.status, got.Message)
		}
	}
}

// A cancelled or timed-out context is not a provider fault, and the two must be
// distinguished: a deadline is a caller-visible timeout, a cancellation means
// the caller has already left.
func TestClassifyErrorDistinguishesContextFailures(t *testing.T) {
	deadlineCtx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Hour))
	defer cancel()
	if got := ClassifyError(deadlineCtx, errors.New("boom")); got.Code != canonical.CodeTimeout {
		t.Errorf("deadline exceeded -> %q, want timeout", got.Code)
	}

	cancelCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if got := ClassifyError(cancelCtx, errors.New("boom")); got.Code != canonical.CodeInternal {
		t.Errorf("cancelled -> %q, want internal", got.Code)
	}

	// A plain transport error with a live context is an unreachable provider.
	if got := ClassifyError(context.Background(), errors.New("dial tcp: refused")); got.Code != canonical.CodeProviderUnavailable {
		t.Errorf("transport failure -> %q, want provider_unavailable", got.Code)
	}
}

// Declared capabilities must not overstate support (06 §3, §4.1).
func TestDeclaredCapabilitiesDoNotOverstateSupport(t *testing.T) {
	a := New(WithBaseURL("http://127.0.0.1:1"))

	declared := a.DeclareCapabilities()
	if len(declared) == 0 {
		t.Fatal("no models declared")
	}

	for _, mc := range declared {
		if mc.Provider != ProviderName {
			t.Errorf("model %q declares provider %q", mc.Model, mc.Provider)
		}
		if mc.SystemPromptStyle != canonical.SystemAsTopLevelParam {
			t.Errorf("model %q: system prompt style = %q, but the adapter lifts "+
				"the system prompt to a top-level field", mc.Model, mc.SystemPromptStyle)
		}
		// The whole point of CapSamplingParams: these models reject temperature
		// rather than ignoring it, so declaring support would break callers.
		if mc.Has(canonical.CapSamplingParams) {
			t.Errorf("model %q declares sampling_params, but the provider rejects "+
				"temperature and top_p", mc.Model)
		}
		if !mc.Has(canonical.CapStreaming) {
			t.Errorf("model %q should declare streaming", mc.Model)
		}
		if mc.MaxOutputTokens <= 0 || mc.MaxContextTokens <= 0 {
			t.Errorf("model %q has unset token limits: %+v", mc.Model, mc)
		}
	}
}

func TestReportUsageExtractsProviderCounts(t *testing.T) {
	msg := &sdk.Message{}
	msg.Usage.InputTokens = 100
	msg.Usage.OutputTokens = 25
	msg.Usage.CacheReadInputTokens = 10

	got := ReportUsage(msg)
	if got.PromptTokens != 100 || got.CompletionTokens != 25 {
		t.Errorf("usage = %+v", got)
	}
	if got.TotalTokens != 125 {
		t.Errorf("total = %d, want 125", got.TotalTokens)
	}
	if got.CachedTokens != 10 {
		t.Errorf("cached = %d, want 10", got.CachedTokens)
	}

	// Never fabricate counts the provider did not report.
	if empty := ReportUsage(nil); empty.TotalTokens != 0 {
		t.Errorf("nil message produced usage %+v", empty)
	}
}
