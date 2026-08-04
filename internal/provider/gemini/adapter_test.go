package gemini

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// These tests cover what the shared conformance suite cannot: the translations
// specific to THIS wire format — which is the one that agrees with the canonical
// model least, and therefore the one where a translation bug is most likely.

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

const testModel = "gemini-2.5-flash"

func baseRequest() *canonical.Request {
	return &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
	}
}

// A third system-prompt convention: not a message role, not a top-level string,
// but a distinct object with its own parts list (06 §5.1). Multiple system turns
// concatenate because there is only one slot.
func TestTranslateRequestLiftsSystemPromptIntoAnInstructionObject(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleSystem, Content: canonical.TextContent("be terse")},
			{Role: canonical.RoleUser, Content: canonical.TextContent("hello")},
			{Role: canonical.RoleSystem, Content: canonical.TextContent("and precise")},
		},
	}

	body, err := TranslateRequest(req, target(testModel), caps(t, testModel))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}

	if body.SystemInstruction == nil {
		t.Fatal("the system turn was dropped: without systemInstruction the model is " +
			"unconditioned and every answer is silently wrong")
	}
	if len(body.SystemInstruction.Parts) != 2 {
		t.Fatalf("instruction parts = %d, want both system turns", len(body.SystemInstruction.Parts))
	}
	if body.SystemInstruction.Parts[0].Text != "be terse" ||
		body.SystemInstruction.Parts[1].Text != "and precise" {
		t.Errorf("system turns lost their order: %+v", body.SystemInstruction.Parts)
	}
	if body.SystemInstruction.Role != "" {
		t.Errorf("the instruction object carries role %q; it has no role on this wire",
			body.SystemInstruction.Role)
	}

	// There is genuinely no system role in `contents`, so leaving one there would
	// be a hard 400 rather than a soft degradation.
	if len(body.Contents) != 1 {
		t.Fatalf("contents = %d, want 1", len(body.Contents))
	}
	if body.Contents[0].Role != roleUser {
		t.Errorf("content role = %q, want user", body.Contents[0].Role)
	}
}

// The assistant role is spelled differently on this wire, and getting it wrong is
// a 400 rather than a silent mistranslation.
func TestTranslateRequestRenamesTheAssistantRole(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleUser, Content: canonical.TextContent("hi")},
			{Role: canonical.RoleAssistant, Content: canonical.TextContent("hello")},
		},
	}

	body, err := TranslateRequest(req, target(testModel), caps(t, testModel))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if body.Contents[1].Role != roleModel {
		t.Errorf("assistant role = %q, want %q", body.Contents[1].Role, roleModel)
	}
}

// Tool declarations nest under a single functionDeclarations group — one group
// holding every tool, not one group per tool (06 §5.2a).
func TestTranslateRequestGroupsAllToolsIntoOneDeclarationList(t *testing.T) {
	req := baseRequest()
	req.Tools = []canonical.Tool{
		{Type: "function", Function: canonical.ToolFunction{
			Name: "get_weather", Description: "Weather.",
			Parameters: json.RawMessage(`{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}`),
		}},
		{Type: "function", Function: canonical.ToolFunction{
			Name: "get_time", Parameters: json.RawMessage(`{"type":"object"}`),
		}},
	}

	body, err := TranslateRequest(req, target(testModel), caps(t, testModel))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if len(body.Tools) != 1 {
		t.Fatalf("tool groups = %d, want 1 group holding both declarations", len(body.Tools))
	}
	if len(body.Tools[0].FunctionDeclarations) != 2 {
		t.Fatalf("declarations = %d, want 2", len(body.Tools[0].FunctionDeclarations))
	}

	// The schema must survive the dialect down-conversion with its constraints
	// intact, and with types in this dialect's casing.
	var schema map[string]any
	if err := json.Unmarshal(body.Tools[0].FunctionDeclarations[0].Parameters, &schema); err != nil {
		t.Fatalf("schema: %v", err)
	}
	if schema["type"] != "OBJECT" {
		t.Errorf("schema type = %v, want the upper-case dialect spelling", schema["type"])
	}
	if _, ok := schema["properties"]; !ok {
		t.Error("the schema lost its properties")
	}
	if req, ok := schema["required"].([]any); !ok || len(req) != 1 {
		t.Errorf("the schema lost its required list: %v", schema["required"])
	}
}

// tool_choice has no name-a-tool mode, so a pinned tool becomes "force some call"
// plus an allow-list of exactly one.
func TestTranslateRequestMapsToolChoice(t *testing.T) {
	for _, tc := range []struct {
		choice canonical.ToolChoice
		mode   string
		allow  int
	}{
		{canonical.ToolChoice{Mode: "auto"}, "AUTO", 0},
		{canonical.ToolChoice{Mode: ""}, "AUTO", 0},
		{canonical.ToolChoice{Mode: "none"}, "NONE", 0},
		{canonical.ToolChoice{Mode: "required"}, "ANY", 0},
		{canonical.ToolChoice{Name: "get_weather"}, "ANY", 1},
	} {
		req := baseRequest()
		choice := tc.choice
		req.ToolChoice = &choice

		body, err := TranslateRequest(req, target(testModel), caps(t, testModel))
		if err != nil {
			t.Fatalf("choice %+v: %v", tc.choice, err)
		}
		cfg := body.ToolConfig.FunctionCallingConfig
		if cfg.Mode != tc.mode {
			t.Errorf("choice %+v -> mode %q, want %q", tc.choice, cfg.Mode, tc.mode)
		}
		if len(cfg.AllowedFunctionNames) != tc.allow {
			t.Errorf("choice %+v -> allowed %v, want %d entries",
				tc.choice, cfg.AllowedFunctionNames, tc.allow)
		}
	}
}

// The hardest translation in the whole adapter (06 §5.2c, §5.2d): a tool RESULT is
// keyed by function NAME, and the protocol has no call id anywhere, so the id the
// caller returns has to be resolved from the conversation itself.
func TestTranslateRequestResolvesToolResultsToFunctionNames(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleUser, Content: canonical.TextContent("weather?")},
			{Role: canonical.RoleAssistant, ToolCalls: []canonical.ToolCall{{
				ID: "call_0_get_weather", Type: "function",
				Function: canonical.ToolCallFunction{Name: "get_weather", Arguments: `{"location":"Paris"}`},
			}}},
			{Role: canonical.RoleTool, ToolCallID: "call_0_get_weather", Content: canonical.TextContent("14C, clear")},
		},
	}

	body, err := TranslateRequest(req, target(testModel), caps(t, testModel))
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	if len(body.Contents) != 3 {
		t.Fatalf("contents = %d, want 3", len(body.Contents))
	}

	// The assistant turn's tool call becomes a functionCall part with args as an
	// OBJECT, not the canonical JSON string.
	call := body.Contents[1].Parts[0].FunctionCall
	if call == nil || call.Name != "get_weather" {
		t.Fatalf("assistant turn = %+v, want a functionCall part", body.Contents[1].Parts)
	}
	var args map[string]any
	if err := json.Unmarshal(call.Args, &args); err != nil || args["location"] != "Paris" {
		t.Errorf("functionCall args = %s", call.Args)
	}

	// The result rides in a USER turn as a functionResponse keyed by name.
	result := body.Contents[2]
	if result.Role != roleUser {
		t.Errorf("tool result role = %q, want user", result.Role)
	}
	fr := result.Parts[0].FunctionResponse
	if fr == nil {
		t.Fatalf("tool result = %+v, want a functionResponse part", result.Parts)
	}
	if fr.Name != "get_weather" {
		t.Errorf("functionResponse name = %q, want the resolved function name — the id the "+
			"caller sent has no meaning on this wire", fr.Name)
	}
	if fr.Response == nil {
		t.Error("the functionResponse payload is empty; a bare string is rejected here so " +
			"the canonical text must be wrapped in an object")
	}
}

// A tool result with no preceding call cannot be translated at all, and guessing a
// function name would send the result to the wrong tool.
func TestTranslateRequestRejectsAnUncorrelatedToolResult(t *testing.T) {
	req := &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleUser, Content: canonical.TextContent("hi")},
			{Role: canonical.RoleTool, ToolCallID: "call_from_another_conversation",
				Content: canonical.TextContent("result")},
		},
	}

	_, err := TranslateRequest(req, target(testModel), caps(t, testModel))
	ce := canonical.AsError(err)
	if ce.Code != canonical.CodeInvalidRequest {
		t.Fatalf("err = %v, want invalid_request", err)
	}
	if !strings.Contains(ce.Message, "call_from_another_conversation") {
		t.Errorf("message %q should name the id that could not be resolved", ce.Message)
	}
}

func TestTranslateRequestRejectsToolMessageWithoutID(t *testing.T) {
	req := &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleTool, Content: canonical.TextContent("result")}},
	}
	_, err := TranslateRequest(req, target(testModel), caps(t, testModel))
	if canonical.AsError(err).Code != canonical.CodeInvalidRequest {
		t.Errorf("err = %v, want invalid_request", err)
	}
}

// The synthesized call id must survive a round trip through the caller, because
// the request path is stateless (ADR-0002) and there is nowhere to keep a mapping
// between turns. Deriving the id from the call's position and name is what makes
// that possible.
func TestSynthesizedToolCallIDsRoundTrip(t *testing.T) {
	resp := &generateResponse{
		Candidates: []candidate{{
			FinishReason: "STOP",
			Content: &content{Role: roleModel, Parts: []part{{
				FunctionCall: &functionCall{Name: "get_weather", Args: json.RawMessage(`{"location":"Paris"}`)},
			}}},
		}},
	}

	out, err := TranslateResponse(resp, baseRequest(), target(testModel))
	if err != nil {
		t.Fatalf("translate response: %v", err)
	}
	call := out.Choices[0].Message.ToolCalls[0]
	if call.ID == "" {
		t.Fatal("no id was synthesized, so the caller cannot correlate a tool result")
	}

	// Feed it straight back, exactly as a caller would.
	next := baseRequest()
	next.Messages = append(next.Messages,
		canonical.Message{Role: canonical.RoleAssistant, ToolCalls: []canonical.ToolCall{call}},
		canonical.Message{Role: canonical.RoleTool, ToolCallID: call.ID,
			Content: canonical.TextContent("14C")},
	)

	body, err := TranslateRequest(next, target(testModel), caps(t, testModel))
	if err != nil {
		t.Fatalf("the adapter could not resolve its own synthesized id: %v", err)
	}
	last := body.Contents[len(body.Contents)-1]
	if last.Parts[0].FunctionResponse.Name != "get_weather" {
		t.Errorf("the round trip lost the function name: %+v", last.Parts[0].FunctionResponse)
	}
}

// The schema dialect is a SUBSET, and the two kinds of unsupported keyword are
// treated differently on purpose (06 §5.2a): cosmetic keywords are dropped because
// dropping them cannot change an answer; structural ones are refused because
// dropping them would.
func TestSanitizeSchemaDropsCosmeticAndRefusesStructuralKeywords(t *testing.T) {
	t.Run("drops cosmetic keywords", func(t *testing.T) {
		raw := json.RawMessage(`{
			"$schema": "https://json-schema.org/draft/2020-12/schema",
			"title": "Weather",
			"type": "object",
			"properties": {"location": {"type": "string", "examples": ["Paris"]}},
			"required": ["location"]
		}`)

		out, err := SanitizeSchema(raw, "tool get_weather")
		if err != nil {
			t.Fatalf("sanitize: %v", err)
		}

		var schema map[string]any
		if err := json.Unmarshal(out, &schema); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		for _, dropped := range []string{"$schema", "title"} {
			if _, ok := schema[dropped]; ok {
				t.Errorf("cosmetic keyword %q survived and will be rejected upstream", dropped)
			}
		}
		if schema["type"] != "OBJECT" {
			t.Errorf("type = %v, want the dialect's upper-case spelling", schema["type"])
		}
		props, ok := schema["properties"].(map[string]any)
		if !ok {
			t.Fatalf("properties = %v", schema["properties"])
		}
		loc, ok := props["location"].(map[string]any)
		if !ok {
			t.Fatalf("location = %v", props["location"])
		}
		if _, ok := loc["examples"]; ok {
			t.Error("a nested cosmetic keyword survived; sanitization must be recursive")
		}
		if loc["type"] != "STRING" {
			t.Errorf("nested type = %v, want STRING", loc["type"])
		}
	})

	// Property NAMES are caller data, not keywords. A blind recursive filter
	// deletes them and turns a fully-specified schema into an empty object — the
	// model then returns whatever it likes and the caller's contract is gone.
	t.Run("preserves property names and leaf constraints", func(t *testing.T) {
		raw := json.RawMessage(`{
			"type": "object",
			"properties": {
				"unit": {"type": "string", "enum": ["c", "f"], "description": "Scale."},
				"days": {"type": "array", "items": {"type": "integer"}, "maxItems": 7}
			},
			"required": ["unit"]
		}`)

		out, err := SanitizeSchema(raw, "tool get_weather")
		if err != nil {
			t.Fatalf("sanitize: %v", err)
		}

		var schema struct {
			Properties map[string]struct {
				Type     string   `json:"type"`
				Enum     []string `json:"enum"`
				MaxItems int      `json:"maxItems"`
				Items    struct {
					Type string `json:"type"`
				} `json:"items"`
			} `json:"properties"`
			Required []string `json:"required"`
		}
		if err := json.Unmarshal(out, &schema); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}

		unit, ok := schema.Properties["unit"]
		if !ok {
			t.Fatalf("the property name was eaten as if it were a keyword: %s", out)
		}
		if len(unit.Enum) != 2 || unit.Enum[0] != "c" {
			t.Errorf("enum = %v, want the caller's values unchanged", unit.Enum)
		}
		days, ok := schema.Properties["days"]
		if !ok {
			t.Fatalf("missing property days: %s", out)
		}
		if days.Items.Type != "INTEGER" {
			t.Errorf("items type = %q, want the nested schema down-converted too", days.Items.Type)
		}
		if days.MaxItems != 7 {
			t.Errorf("maxItems = %d, want 7", days.MaxItems)
		}
		if len(schema.Required) != 1 || schema.Required[0] != "unit" {
			t.Errorf("required = %v, want [unit]", schema.Required)
		}
	})

	// A structural keyword buried inside a property schema is just as
	// meaning-changing as one at the top, so the refusal must be recursive.
	t.Run("refuses a structural keyword nested in a property", func(t *testing.T) {
		raw := json.RawMessage(`{"type":"object","properties":{"x":{"oneOf":[{"type":"string"}]}}}`)

		_, err := SanitizeSchema(raw, "tool get_weather")
		if canonical.AsError(err).Code != canonical.CodeInvalidRequest {
			t.Fatalf("err = %v, want invalid_request", err)
		}
	})

	for _, keyword := range []string{"$ref", "oneOf", "allOf", "not", "additionalProperties", "const"} {
		t.Run("refuses "+keyword, func(t *testing.T) {
			raw := json.RawMessage(`{"type":"object","` + keyword + `":{}}`)

			_, err := SanitizeSchema(raw, "tool get_weather")
			ce := canonical.AsError(err)
			if ce == nil || ce.Code != canonical.CodeInvalidRequest {
				t.Fatalf("err = %v, want invalid_request: silently dropping %q would let the "+
					"model return data that does not match the contract the caller wrote",
					err, keyword)
			}
			if !strings.Contains(ce.Message, keyword) {
				t.Errorf("message %q should name the offending keyword", ce.Message)
			}
			if !strings.Contains(ce.Message, "tool get_weather") {
				t.Errorf("message %q should say WHICH schema is at fault", ce.Message)
			}
		})
	}
}

// Media must be inline bytes here. Returning capability_unsupported for a URL is
// the honest outcome while the SSRF-safe fetcher is still an open security-workstream
// item — a silently-dropped image is worse than a clear failure (05 §5.4).
func TestTranslateRequestMediaDelivery(t *testing.T) {
	withImage := func(src canonical.MediaSource) *canonical.Request {
		return &canonical.Request{
			Model: canonical.Target{Logical: "chat-default"},
			Messages: []canonical.Message{{
				Role: canonical.RoleUser,
				Content: canonical.Content{Parts: []canonical.ContentPart{
					{Type: canonical.PartText, Text: "what is this?"},
					{Type: canonical.PartImage, Source: &src},
				}},
			}},
		}
	}

	t.Run("inline bytes become inlineData", func(t *testing.T) {
		body, err := TranslateRequest(withImage(canonical.MediaSource{
			Kind: canonical.SourceBase64, MediaType: "image/png", Data: "AAAA",
		}), target(testModel), caps(t, testModel))
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		blob := body.Contents[0].Parts[1].InlineData
		if blob == nil || blob.MimeType != "image/png" || blob.Data != "AAAA" {
			t.Errorf("inline data = %+v", blob)
		}
	})

	t.Run("a url source is refused explicitly", func(t *testing.T) {
		_, err := TranslateRequest(withImage(canonical.MediaSource{
			Kind: canonical.SourceURL, URL: "https://example.com/x.png",
		}), target(testModel), caps(t, testModel))

		ce := canonical.AsError(err)
		if ce.Code != canonical.CodeCapabilityUnsupported {
			t.Fatalf("err = %v, want capability_unsupported", err)
		}
		if !strings.Contains(ce.Message, ProviderName) {
			t.Errorf("message %q should say which provider cannot deliver it", ce.Message)
		}
	})
}

// Structured output is a MIME type plus an optional schema, not a mode enum.
func TestTranslateRequestMapsResponseFormat(t *testing.T) {
	t.Run("json_object", func(t *testing.T) {
		req := baseRequest()
		req.ResponseFormat = &canonical.ResponseFormat{Type: "json_object"}

		body, err := TranslateRequest(req, target(testModel), caps(t, testModel))
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if body.GenerationConfig.ResponseMimeType != "application/json" {
			t.Errorf("mime type = %q", body.GenerationConfig.ResponseMimeType)
		}
		if len(body.GenerationConfig.ResponseSchema) != 0 {
			t.Error("json_object must not carry a schema")
		}
	})

	t.Run("json_schema also sanitizes", func(t *testing.T) {
		req := baseRequest()
		req.ResponseFormat = &canonical.ResponseFormat{
			Type:   "json_schema",
			Schema: json.RawMessage(`{"$schema":"x","type":"object","properties":{"city":{"type":"string"}}}`),
		}

		body, err := TranslateRequest(req, target(testModel), caps(t, testModel))
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		if body.GenerationConfig.ResponseMimeType != "application/json" {
			t.Errorf("mime type = %q", body.GenerationConfig.ResponseMimeType)
		}
		if strings.Contains(string(body.GenerationConfig.ResponseSchema), "$schema") {
			t.Error("the response schema was not down-converted to the accepted dialect")
		}
	})
}

// A pre-generation safety block arrives with HTTP 200 and no candidates — one of
// the failures that does not look like a failure (06 §7.2). It must become a
// canonical content_filtered ERROR, not a finish reason, because nothing was
// generated and retrying or failing over hits the same block (06 §5.5).
func TestTranslateResponseTurnsAPromptBlockIntoAContentFilteredError(t *testing.T) {
	resp := &generateResponse{
		PromptFeedback: &promptFeedback{BlockReason: "SAFETY"},
		UsageMetadata:  &usageMetadata{PromptTokenCount: 12},
	}

	_, err := TranslateResponse(resp, baseRequest(), target(testModel))
	ce := canonical.AsError(err)
	if ce.Code != canonical.CodeContentFiltered {
		t.Fatalf("err = %v, want content_filtered", err)
	}
	if ce.Retryable {
		t.Error("a safety block is not retryable: retrying just burns another provider's " +
			"quota for the same block (06 §5.5)")
	}
	if strings.Contains(ce.Message, "SAFETY") {
		t.Errorf("the provider's block reason leaked into the caller-visible message %q", ce.Message)
	}
}

// The same block, end to end through a real HTTP round trip.
//
// The unit test above proves the mapping; this proves the PATH: an adapter that
// only checks resp.StatusCode never reaches the mapping at all, because the
// status is 200. That is what makes this a failure that does not look like a
// failure (06 §7.2), and only an end-to-end call catches the omission.
func TestCompleteSurfacesAPromptBlockDespiteHTTP200(t *testing.T) {
	mock := mockprovider.New()
	mock.DefaultBehavior = mockprovider.BehaviorPromptBlocked
	server := mock.Start()
	t.Cleanup(server.Close)

	a := New(WithBaseURL(server.URL), WithAPIKey("not-a-real-key-for-tests-only"))

	_, err := a.Complete(context.Background(), baseRequest(), target(testModel))
	ce := canonical.AsError(err)
	if ce.Code != canonical.CodeContentFiltered {
		t.Fatalf("err = %v, want content_filtered — a 200 with no candidates and a block "+
			"reason is a refusal, not a success", err)
	}
	if ce.Retryable {
		t.Error("a safety block must not be retryable (06 §5.5)")
	}
}

func TestTranslateResponseRejectsAnEmptyCandidateList(t *testing.T) {
	_, err := TranslateResponse(&generateResponse{}, baseRequest(), target(testModel))
	if canonical.AsError(err).Code != canonical.CodeInternal {
		t.Errorf("err = %v, want internal", err)
	}
}

// The stop reason says STOP even when a tool was called, so canonical tool_calls
// has to be derived from the parts (06 §5.4). A caller that saw `stop` on a
// tool-call turn would end the exchange with the tool never run.
func TestFinishReasonNormalizationIsTotal(t *testing.T) {
	valid := map[canonical.FinishReason]bool{
		canonical.FinishStop: true, canonical.FinishLength: true,
		canonical.FinishToolCalls: true, canonical.FinishContentFilter: true,
		canonical.FinishError: true,
	}

	for in, want := range map[string]canonical.FinishReason{
		"STOP":                    canonical.FinishStop,
		"MAX_TOKENS":              canonical.FinishLength,
		"SAFETY":                  canonical.FinishContentFilter,
		"RECITATION":              canonical.FinishContentFilter,
		"BLOCKLIST":               canonical.FinishContentFilter,
		"PROHIBITED_CONTENT":      canonical.FinishContentFilter,
		"SPII":                    canonical.FinishContentFilter,
		"MALFORMED_FUNCTION_CALL": canonical.FinishError,
	} {
		if got := TranslateFinishReason(in, false); got != want {
			t.Errorf("TranslateFinishReason(%q) = %q, want %q", in, got, want)
		}
	}

	if got := TranslateFinishReason("STOP", true); got != canonical.FinishToolCalls {
		t.Errorf("STOP with a function call present -> %q, want tool_calls", got)
	}

	for _, unknown := range []string{"", "OTHER", "FINISH_REASON_UNSPECIFIED", "SOMETHING_NEW_2027"} {
		if got := TranslateFinishReason(unknown, false); !valid[got] {
			t.Errorf("an unknown stop reason %q produced %q, which is outside the closed "+
				"canonical set", unknown, got)
		}
	}
}

// Reasoning tokens are billed but are NOT included in the visible output count on
// this provider, so they must be summed in — dropping them under-reports what the
// request cost (06 §5.6).
// TestReportUsageSeparatesBilledReasoningFromDeliveredOutput asserts the split
// that replaced the old fold.
//
// This provider bills thought tokens the caller never receives, and reports them
// OUTSIDE CandidatesTokenCount. For most of this project the canonical record
// had nowhere to put them, so they were added into CompletionTokens: a bill that
// omitted them was the worse of two inaccuracies, and the fold was documented as
// such rather than pretended away.
//
// ADR-0018 removed the tradeoff. The two facts — what was delivered, what was
// billed — are now reported separately, and neither number has to stand in for
// the other. The total still counts both, because the total is a BILLING figure
// and that is the arithmetic the fold was protecting.
func TestReportUsageSeparatesBilledReasoningFromDeliveredOutput(t *testing.T) {
	got := ReportUsage(&usageMetadata{
		PromptTokenCount:        100,
		CandidatesTokenCount:    20,
		ThoughtsTokenCount:      5,
		CachedContentTokenCount: 10,
		TotalTokenCount:         125,
	})

	if got.PromptTokens != 100 {
		t.Errorf("prompt = %d, want 100", got.PromptTokens)
	}
	if got.CompletionTokens != 20 {
		t.Errorf("completion = %d, want 20 — the tokens actually DELIVERED. Folding "+
			"hidden deliberation in here makes output length disagree with the "+
			"content the caller received", got.CompletionTokens)
	}
	if got.ReasoningTokens == nil {
		t.Fatal("reasoning tokens are nil; billed-but-hidden tokens vanished from the record")
	}
	if *got.ReasoningTokens != 5 {
		t.Errorf("reasoning = %d, want 5", *got.ReasoningTokens)
	}
	if got.CachedTokens != 10 {
		t.Errorf("cached = %d, want 10", got.CachedTokens)
	}
	if got.TotalTokens != 125 {
		t.Errorf("total = %d, want the provider-reported 125", got.TotalTokens)
	}
	if got.TokenSource != canonical.TokenSourceProvider {
		t.Errorf("token source = %q, want provider_reported", got.TokenSource)
	}

	// Never fabricate counts the provider did not report.
	if empty := ReportUsage(nil); empty.TotalTokens != 0 {
		t.Errorf("nil usage produced %+v", empty)
	}

	// A derived total must still include billed deliberation, or the fold's
	// original argument reasserts itself as an under-report.
	derived := ReportUsage(&usageMetadata{
		PromptTokenCount: 3, CandidatesTokenCount: 4, ThoughtsTokenCount: 2,
	})
	if derived.TotalTokens != 9 {
		t.Errorf("derived total = %d, want 9 (3 + 4 + 2 billed) — a total that "+
			"omits hidden tokens under-reports the bill", derived.TotalTokens)
	}
}

func TestClassifyStatusMapsUpstreamStatuses(t *testing.T) {
	tests := []struct {
		code   int
		status string
		want   canonical.Code
		retry  bool
	}{
		{400, "INVALID_ARGUMENT", canonical.CodeInvalidRequest, false},
		{404, "NOT_FOUND", canonical.CodeInvalidRequest, false},
		{413, "", canonical.CodeInvalidRequest, false},
		// This provider overloads 400 for "the gateway's own project is not set
		// up", which the caller can do nothing about.
		{400, "FAILED_PRECONDITION", canonical.CodeInternal, false},
		// The gateway's own credential being bad is not the caller's auth problem.
		{401, "UNAUTHENTICATED", canonical.CodeInternal, false},
		{403, "PERMISSION_DENIED", canonical.CodeInternal, false},
		{408, "", canonical.CodeTimeout, true},
		{429, "RESOURCE_EXHAUSTED", canonical.CodeRateLimited, true},
		{500, "INTERNAL", canonical.CodeProviderUnavailable, true},
		{503, "UNAVAILABLE", canonical.CodeProviderUnavailable, true},
	}

	for _, tc := range tests {
		got := classifyStatus(tc.code, tc.status, errors.New("upstream detail"))
		if got.Code != tc.want {
			t.Errorf("status %d/%q -> %q, want %q", tc.code, tc.status, got.Code, tc.want)
		}
		if got.Retryable != tc.retry {
			t.Errorf("status %d/%q retryable = %v, want %v",
				tc.code, tc.status, got.Retryable, tc.retry)
		}
		if strings.Contains(got.Message, "upstream detail") {
			t.Errorf("status %d: the upstream message leaked into the caller-visible "+
				"message %q", tc.code, got.Message)
		}
	}
}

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

// The escape hatch reaches the wire, including knobs this adapter never modeled —
// safetySettings being the canonical example of provider-specific power the
// canonical model deliberately does not standardize (06 §2.3).
func TestProviderOptionsReachTheWire(t *testing.T) {
	req := baseRequest()
	req.ProviderOptions = map[string]json.RawMessage{
		ProviderName:   json.RawMessage(`{"safetySettings":[{"category":"HARM_CATEGORY_HARASSMENT","threshold":"BLOCK_NONE"}]}`),
		"someone-else": json.RawMessage(`{"nonsense":true}`),
	}

	body, err := TranslateRequest(req, target(testModel), caps(t, testModel))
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
	if _, ok := decoded["safetySettings"]; !ok {
		t.Errorf("the escape-hatch parameter did not reach the wire: %s", raw)
	}
	if _, ok := decoded["nonsense"]; ok {
		t.Errorf("another provider's options were applied: %s", raw)
	}
}

func TestTranslateRequestRejectsTooManyStopSequences(t *testing.T) {
	req := baseRequest()
	mc := caps(t, testModel)
	req.Stop = make([]string, mc.MaxStopSequences+1)

	_, err := TranslateRequest(req, target(testModel), mc)
	if canonical.AsError(err).Code != canonical.CodeInvalidRequest {
		t.Errorf("err = %v, want invalid_request", err)
	}
}

// Declared capabilities must not overstate support (06 §3, §4.1).
func TestDeclaredCapabilitiesMatchThisProvider(t *testing.T) {
	a := New(WithBaseURL("http://127.0.0.1:1"))

	for _, mc := range a.DeclareCapabilities() {
		if mc.SystemPromptStyle != canonical.SystemAsInstruction {
			t.Errorf("model %q: system prompt style = %q, but the adapter lifts the system "+
				"turn into a distinct instruction object", mc.Model, mc.SystemPromptStyle)
		}
		// The pinned API version has no seed parameter, and declaring one would
		// route determinism-sensitive traffic here on a promise it cannot keep.
		if mc.Has(canonical.CapSeed) {
			t.Errorf("model %q declares seed, but the pinned API version has no such "+
				"parameter", mc.Model)
		}
		// Parallel tool calls are model-dependent and unreliable on the pinned
		// version; promising them would cost a caller a wrong answer.
		if mc.Has(canonical.CapParallelToolCalls) {
			t.Errorf("model %q declares parallel_tool_calls, which is not reliably supported "+
				"on the pinned API version", mc.Model)
		}
		if !mc.Has(canonical.CapSamplingParams) {
			t.Errorf("model %q should declare sampling_params: this provider accepts "+
				"temperature and top_p", mc.Model)
		}
	}
}
