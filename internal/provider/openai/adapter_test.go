package openai

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// These tests cover what the shared conformance suite cannot: the translations
// that are specific to THIS wire format. Anything asserted here is a claim about
// one provider's shape; anything asserted in the suite is a claim about the
// canonical contract.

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

func baseRequest() *canonical.Request {
	return &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
	}
}

// The mirror image of the Anthropic adapter's system-prompt test: here the system
// turn must STAY in the conversation as its own role (06 §5.1). The same
// canonical request produces structurally opposite bodies, which is the whole
// heterogeneity the abstraction absorbs.
func TestTranslateRequestKeepsSystemPromptAsAMessageRole(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleSystem, Content: canonical.TextContent("be terse")},
			{Role: canonical.RoleUser, Content: canonical.TextContent("hello")},
			{Role: canonical.RoleSystem, Content: canonical.TextContent("and precise")},
		},
	}

	body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	if len(body.Messages) != 3 {
		t.Fatalf("messages = %d, want 3 — system turns are messages here and must not be "+
			"lifted out", len(body.Messages))
	}
	if body.Messages[0].Role != roleSystem || body.Messages[2].Role != roleSystem {
		t.Errorf("system turns lost their role or their order: %+v", body.Messages)
	}
	if body.Messages[0].Content != "be terse" {
		t.Errorf("system content = %v", body.Messages[0].Content)
	}
}

// The declaration that differs most from the first adapter: this provider ACCEPTS
// sampling parameters, so they must be forwarded rather than rejected. Both
// behaviors are correct for their provider, and the capability model is what makes
// them expressible from one canonical request (06 §3).
func TestTranslateRequestForwardsSamplingParameters(t *testing.T) {
	temp, topP := 0.4, 0.9
	seed := int64(7)
	freq, pres := 0.5, -0.5

	req := baseRequest()
	req.Temperature = &temp
	req.TopP = &topP
	req.Seed = &seed
	req.FrequencyPenalty = &freq
	req.PresencePenalty = &pres

	body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	if body.Temperature == nil || *body.Temperature != temp {
		t.Errorf("temperature = %v, want %v", body.Temperature, temp)
	}
	if body.TopP == nil || *body.TopP != topP {
		t.Errorf("top_p = %v, want %v", body.TopP, topP)
	}
	if body.Seed == nil || *body.Seed != seed {
		t.Errorf("seed = %v, want %v", body.Seed, seed)
	}
	if body.FrequencyPenalty == nil || body.PresencePenalty == nil {
		t.Error("frequency/presence penalties were dropped")
	}
}

// The legacy max_tokens field is rejected on current models, so only the current
// name may be emitted — and it is clamped to the target's ceiling rather than
// letting the provider reject it (05 §5.1).
func TestTranslateRequestEmitsAndClampsMaxCompletionTokens(t *testing.T) {
	t.Run("emits the current field name", func(t *testing.T) {
		req := baseRequest()
		n := 128
		req.MaxTokens = &n

		body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if body.MaxCompletionTokens == nil || *body.MaxCompletionTokens != n {
			t.Fatalf("max_completion_tokens = %v, want %d", body.MaxCompletionTokens, n)
		}

		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(raw), `"max_tokens"`) {
			t.Errorf("the retired parameter name reached the wire: %s", raw)
		}
	})

	t.Run("clamps to the model ceiling", func(t *testing.T) {
		req := baseRequest()
		huge := 999_999_999
		req.MaxTokens = &huge

		mc := caps(t, "gpt-4.1")
		body, err := TranslateRequest(req, target("gpt-4.1"), mc)
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if *body.MaxCompletionTokens != mc.MaxOutputTokens {
			t.Errorf("max_completion_tokens = %d, want it clamped to %d",
				*body.MaxCompletionTokens, mc.MaxOutputTokens)
		}
	})

	t.Run("omits the field when the caller set nothing", func(t *testing.T) {
		body, err := TranslateRequest(baseRequest(), target("gpt-5"), caps(t, "gpt-5"))
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if body.MaxCompletionTokens != nil {
			t.Errorf("max_completion_tokens = %v, want absent — the canonical field is "+
				"optional and the provider has its own default",
				*body.MaxCompletionTokens)
		}
	})
}

func TestTranslateRequestTranslatesToolsAndToolChoice(t *testing.T) {
	req := baseRequest()
	req.Tools = []canonical.Tool{{
		Type: "function",
		Function: canonical.ToolFunction{
			Name:        "get_weather",
			Description: "Get current weather.",
			Parameters:  json.RawMessage(`{"type":"object","properties":{"location":{"type":"string"}}}`),
		},
	}}
	req.ToolChoice = &canonical.ToolChoice{Name: "get_weather"}

	body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	if len(body.Tools) != 1 || body.Tools[0].Type != typeFunction {
		t.Fatalf("tools = %+v", body.Tools)
	}
	if body.Tools[0].Function.Name != "get_weather" {
		t.Errorf("name = %q", body.Tools[0].Function.Name)
	}
	// The parameters schema is forwarded byte-for-byte: this dialect accepts the
	// canonical JSON Schema unchanged, unlike a provider that needs a subset.
	if !json.Valid(body.Tools[0].Function.Parameters) {
		t.Error("the parameters schema did not survive translation")
	}

	named, ok := body.ToolChoice.(namedToolChoice)
	if !ok {
		t.Fatalf("tool_choice = %#v, want the named-tool object form", body.ToolChoice)
	}
	if named.Function.Name != "get_weather" {
		t.Errorf("tool_choice names %q", named.Function.Name)
	}
}

func TestTranslateRequestToolChoiceModes(t *testing.T) {
	for mode, want := range map[string]string{
		"auto":     "auto",
		"none":     "none",
		"required": "required",
		"":         "auto",
	} {
		req := baseRequest()
		req.ToolChoice = &canonical.ToolChoice{Mode: mode}

		body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
		if err != nil {
			t.Fatalf("mode %q: %v", mode, err)
		}
		if got := body.ToolChoice; got != want {
			t.Errorf("mode %q -> %v, want %q", mode, got, want)
		}
	}
}

// Tool results are a dedicated role correlated by id on this wire — the same
// shape the canonical model uses. The identity is worth asserting anyway: it is
// the one place where a shortcut ("just cast it") would erase the seam of
// 06 §4.2 without any test noticing.
func TestTranslateRequestMapsToolResultsToTheToolRole(t *testing.T) {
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

	body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if len(body.Messages) != 3 {
		t.Fatalf("messages = %d, want 3", len(body.Messages))
	}

	assistant := body.Messages[1]
	if len(assistant.ToolCalls) != 1 || assistant.ToolCalls[0].ID != "call_1" {
		t.Fatalf("assistant tool calls = %+v", assistant.ToolCalls)
	}
	// Arguments stay a JSON STRING, byte-identical to what the caller sent — no
	// parse-and-re-encode round trip that could reorder keys.
	if assistant.ToolCalls[0].Function.Arguments != `{"location":"Paris"}` {
		t.Errorf("arguments = %q, want the caller's bytes unchanged",
			assistant.ToolCalls[0].Function.Arguments)
	}
	// An assistant turn that only requested tools must carry no content: an empty
	// string alongside tool_calls is rejected upstream.
	if assistant.Content != nil {
		t.Errorf("content = %v, want absent on a tool-only assistant turn", assistant.Content)
	}

	result := body.Messages[2]
	if result.Role != roleTool || result.ToolCallID != "call_1" {
		t.Errorf("tool result = %+v, want role tool with the call id", result)
	}
}

func TestTranslateRequestRejectsToolMessageWithoutID(t *testing.T) {
	req := &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleTool, Content: canonical.TextContent("result")}},
	}
	_, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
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
	_, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if canonical.AsError(err).Code != canonical.CodeInvalidRequest {
		t.Errorf("err = %v, want invalid_request", err)
	}
}

// Inline media travels as a data: URL here, not as a structured source object —
// a media-delivery convention the caller must never encode (06 §5.7).
func TestTranslateRequestEncodesInlineImagesAsDataURLs(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{
			Role: canonical.RoleUser,
			Content: canonical.Content{Parts: []canonical.ContentPart{
				{Type: canonical.PartText, Text: "what is this?"},
				{Type: canonical.PartImage, Source: &canonical.MediaSource{
					Kind: canonical.SourceBase64, MediaType: "image/png", Data: "AAAA",
				}},
				{Type: canonical.PartImage, Source: &canonical.MediaSource{
					Kind: canonical.SourceURL, URL: "https://example.com/x.png",
				}},
			}},
		}},
	}

	body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	parts, ok := body.Messages[0].Content.([]contentPart)
	if !ok {
		t.Fatalf("content = %#v, want a part array", body.Messages[0].Content)
	}
	if len(parts) != 3 {
		t.Fatalf("parts = %d, want 3", len(parts))
	}
	if parts[1].ImageURL == nil || parts[1].ImageURL.URL != "data:image/png;base64,AAAA" {
		t.Errorf("inline image = %+v, want a data: URL", parts[1].ImageURL)
	}
	if parts[2].ImageURL == nil || parts[2].ImageURL.URL != "https://example.com/x.png" {
		t.Errorf("url image = %+v, want the url passed through", parts[2].ImageURL)
	}
}

func TestTranslateRequestRejectsInlineImageWithoutMediaType(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{
			Role: canonical.RoleUser,
			Content: canonical.Content{Parts: []canonical.ContentPart{{
				Type:   canonical.PartImage,
				Source: &canonical.MediaSource{Kind: canonical.SourceBase64, Data: "AAAA"},
			}}},
		}},
	}
	_, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if canonical.AsError(err).Code != canonical.CodeInvalidRequest {
		t.Errorf("err = %v, want invalid_request: a data: URL needs the media type", err)
	}
}

// Strict mode is what makes the declared json_schema capability a promise rather
// than a hint (06 §3.5).
func TestTranslateRequestSetsStrictJSONSchema(t *testing.T) {
	req := baseRequest()
	req.ResponseFormat = &canonical.ResponseFormat{
		Type:   "json_schema",
		Schema: json.RawMessage(`{"type":"object"}`),
	}

	body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if body.ResponseFormat == nil || body.ResponseFormat.JSONSchema == nil {
		t.Fatalf("response_format = %+v", body.ResponseFormat)
	}
	if !body.ResponseFormat.JSONSchema.Strict {
		t.Error("strict is false, so the model is merely encouraged to match the schema — " +
			"which is the silent degradation the capability model forbids (06 §3.5)")
	}

	req.ResponseFormat = &canonical.ResponseFormat{Type: "json_schema"}
	if _, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5")); err == nil {
		t.Error("a json_schema request with no schema was accepted")
	}
}

// The escape hatch is namespaced and applies only on this provider (05 §5.1). The
// merge happens at the JSON layer so a knob the adapter has never heard of still
// reaches the provider — the reason 06 §10.3 keeps power users inside the gateway.
func TestProviderOptionsReachTheWireIncludingUnknownKnobs(t *testing.T) {
	req := baseRequest()
	req.ProviderOptions = map[string]json.RawMessage{
		ProviderName:   json.RawMessage(`{"logit_bias":{"50256":-100},"a_knob_from_2027":true}`),
		"someone-else": json.RawMessage(`{"nonsense":true}`),
	}

	body, err := TranslateRequest(req, target("gpt-5"), caps(t, "gpt-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if _, ok := decoded["logit_bias"]; !ok {
		t.Errorf("the escape-hatch parameter did not reach the wire: %s", raw)
	}
	if decoded["a_knob_from_2027"] != true {
		t.Errorf("an unknown escape-hatch knob was dropped; a typed-only merge would make "+
			"the hatch useless for the case it exists for: %s", raw)
	}
	if _, ok := decoded["nonsense"]; ok {
		t.Errorf("another provider's options were applied: %s", raw)
	}
}

func TestTranslateRequestRejectsTooManyStopSequences(t *testing.T) {
	req := baseRequest()
	mc := caps(t, "gpt-5")
	req.Stop = make([]string, mc.MaxStopSequences+1)

	_, err := TranslateRequest(req, target("gpt-5"), mc)
	if canonical.AsError(err).Code != canonical.CodeInvalidRequest {
		t.Errorf("err = %v, want invalid_request", err)
	}
}

// Every provider stop reason must land in the closed canonical set (05 §6.2),
// including one nobody has seen and including the case where the safety signal is
// not a stop reason at all.
func TestFinishReasonNormalizationIsTotal(t *testing.T) {
	valid := map[canonical.FinishReason]bool{
		canonical.FinishStop: true, canonical.FinishLength: true,
		canonical.FinishToolCalls: true, canonical.FinishContentFilter: true,
		canonical.FinishError: true,
	}

	for in, want := range map[string]canonical.FinishReason{
		"stop":           canonical.FinishStop,
		"length":         canonical.FinishLength,
		"tool_calls":     canonical.FinishToolCalls,
		"function_call":  canonical.FinishToolCalls,
		"content_filter": canonical.FinishContentFilter,
	} {
		if got := TranslateFinishReason(in, false); got != want {
			t.Errorf("TranslateFinishReason(%q) = %q, want %q", in, got, want)
		}
	}

	// A refusal is reported in a separate message field with the stop reason
	// still "stop". Reading only the stop reason would report a safety-curtailed
	// answer as a natural completion (06 §5.5).
	if got := TranslateFinishReason("stop", true); got != canonical.FinishContentFilter {
		t.Errorf("a refusal with stop reason %q produced %q, want content_filter", "stop", got)
	}

	for _, unknown := range []string{"", "something_new_2027", "STOP"} {
		if got := TranslateFinishReason(unknown, false); !valid[got] {
			t.Errorf("an unknown stop reason %q produced %q, which is outside the closed "+
				"canonical set", unknown, got)
		}
	}
}

// A refusal must surface as content, not as an empty completion: suppressing it
// leaves the caller with nothing and no explanation (06 §5.5).
func TestTranslateResponseSurfacesRefusalTextAsContent(t *testing.T) {
	refusal := "I can't help with that."
	resp := &chatResponse{
		Choices: []chatChoice{{
			Message:      chatMessageOut{Role: roleAssistant, Refusal: &refusal},
			FinishReason: "content_filter",
		}},
	}

	out, err := TranslateResponse(resp, baseRequest(), target("gpt-5"))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if out.Choices[0].FinishReason != canonical.FinishContentFilter {
		t.Errorf("finish_reason = %q, want content_filter", out.Choices[0].FinishReason)
	}
	if out.Choices[0].Message.Content == nil || *out.Choices[0].Message.Content != refusal {
		t.Errorf("content = %v, want the refusal text", out.Choices[0].Message.Content)
	}
}

func TestTranslateResponseRejectsAnEmptyChoiceList(t *testing.T) {
	_, err := TranslateResponse(&chatResponse{}, baseRequest(), target("gpt-5"))
	if canonical.AsError(err).Code != canonical.CodeInternal {
		t.Errorf("err = %v, want internal", err)
	}
}

func TestClassifyStatusMapsUpstreamStatuses(t *testing.T) {
	tests := []struct {
		status int
		code   string
		want   canonical.Code
		retry  bool
	}{
		{400, "", canonical.CodeInvalidRequest, false},
		{404, "", canonical.CodeInvalidRequest, false},
		{413, "", canonical.CodeInvalidRequest, false},
		// 06 §7.1 names a context_length category that canonical.Code does not
		// have, so it folds into invalid_request — same correct caller action.
		{400, "context_length_exceeded", canonical.CodeInvalidRequest, false},
		// The gateway's own credential being bad is not the caller's auth
		// problem; leaking it as 401 sends them chasing their own key.
		{401, "", canonical.CodeInternal, false},
		{403, "", canonical.CodeInternal, false},
		{408, "", canonical.CodeTimeout, true},
		{429, "", canonical.CodeRateLimited, true},
		// Billing exhaustion is NOT a rate limit: retrying after a backoff can
		// never succeed, so classifying it as rate_limited produces a loop that
		// never resolves.
		{429, "insufficient_quota", canonical.CodeInternal, false},
		{500, "", canonical.CodeProviderUnavailable, true},
		{529, "", canonical.CodeProviderUnavailable, true},
	}

	for _, tc := range tests {
		got := classifyStatus(tc.status, tc.code, errors.New("upstream detail"))
		if got.Code != tc.want {
			t.Errorf("status %d code %q -> %q, want %q", tc.status, tc.code, got.Code, tc.want)
		}
		if got.Retryable != tc.retry {
			t.Errorf("status %d code %q retryable = %v, want %v",
				tc.status, tc.code, got.Retryable, tc.retry)
		}
		if strings.Contains(got.Message, "upstream detail") {
			t.Errorf("status %d: the upstream message leaked into the caller-visible "+
				"message %q", tc.status, got.Message)
		}
	}
}

// A cancelled or timed-out context is not a provider fault, and the two must be
// distinguished: a deadline is a caller-visible timeout, a cancellation means the
// caller has already left.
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

	if got := ClassifyError(context.Background(), errors.New("dial tcp: refused")); got.Code != canonical.CodeProviderUnavailable {
		t.Errorf("transport failure -> %q, want provider_unavailable", got.Code)
	}
}

func TestReportUsageExtractsProviderCounts(t *testing.T) {
	u := &usage{PromptTokens: 100, CompletionTokens: 25, TotalTokens: 125}
	u.PromptTokensDetails = &struct {
		CachedTokens int `json:"cached_tokens"`
	}{CachedTokens: 10}

	got := ReportUsage(u)
	if got.PromptTokens != 100 || got.CompletionTokens != 25 || got.TotalTokens != 125 {
		t.Errorf("usage = %+v", got)
	}
	if got.CachedTokens != 10 {
		t.Errorf("cached = %d, want 10", got.CachedTokens)
	}

	// Never fabricate counts the provider did not report.
	if empty := ReportUsage(nil); empty.TotalTokens != 0 {
		t.Errorf("nil usage produced %+v", empty)
	}

	// A provider that omits the total gets one derived from its own parts, which
	// is arithmetic on reported numbers rather than an estimate.
	derived := ReportUsage(&usage{PromptTokens: 3, CompletionTokens: 4})
	if derived.TotalTokens != 7 {
		t.Errorf("derived total = %d, want 7", derived.TotalTokens)
	}
}

// Declared capabilities must not overstate support (06 §3, §4.1).
func TestDeclaredCapabilitiesMatchThisProvider(t *testing.T) {
	a := New(WithBaseURL("http://127.0.0.1:1"))

	for _, mc := range a.DeclareCapabilities() {
		if mc.SystemPromptStyle != canonical.SystemAsMessageRole {
			t.Errorf("model %q: system prompt style = %q, but the adapter keeps the system "+
				"turn in the conversation", mc.Model, mc.SystemPromptStyle)
		}
		// The inverse of the first adapter's declaration, from the same
		// canonical request — this is the heterogeneity the model must absorb.
		if !mc.Has(canonical.CapSamplingParams) {
			t.Errorf("model %q does not declare sampling_params, but this provider accepts "+
				"temperature and top_p, so refusing them would deny a capability the "+
				"target has", mc.Model)
		}
		if !mc.Has(canonical.CapJSONMode) || !mc.Has(canonical.CapJSONSchema) {
			t.Errorf("model %q should declare both structured-output mechanisms", mc.Model)
		}
	}
}
