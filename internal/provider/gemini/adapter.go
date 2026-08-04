// Package gemini implements the provider adapter for Google's Gemini
// generateContent API.
//
// This package is the ONLY place in the gateway that knows Gemini exists. Per
// 06-provider-abstraction §4.2, no type or string defined here may escape into
// canonical form, and no canonical type carries a Gemini field.
//
// The six responsibilities of 06 §4.1 appear here as named functions with
// distinct correctness stakes, mirroring the other adapters:
//
//	declare_capabilities -> Adapter.DeclareCapabilities
//	translate_request    -> TranslateRequest
//	translate_response   -> TranslateResponse
//	translate_stream     -> stream.translate (see stream.go)
//	classify_error       -> ClassifyError
//	report_usage         -> ReportUsage
//
// # Why this provider is the third adapter, and why by hand
//
// It was chosen precisely because it disagrees with the canonical model in the
// most places, so it is the strongest available test of whether that model is a
// genuine abstraction or a re-spelling of one vendor: `contents` and `parts`
// instead of messages, a distinct `systemInstruction` object, tool declarations
// nested under `functionDeclarations`, tool results keyed by function NAME
// because the protocol has no call id at all, tool-call arguments as a parsed
// object, a stop reason that says STOP even when a tool was called, and a stream
// with neither event names nor a terminal frame.
//
// It is written against raw net/http rather than a vendor SDK on purpose. An SDK
// would smooth over exactly the shapes that make this a useful stress test, and
// it would bring its own retry and timeout policy — which 06 §4.3 forbids an
// adapter from owning.
package gemini

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// ProviderName is the stable identifier used in routing config and telemetry.
const ProviderName = "gemini"

// defaultBaseURL is the API root. Adapters append their own versioned path, so
// a BaseURL override in config is always the ROOT and never includes a version.
const defaultBaseURL = "https://generativelanguage.googleapis.com"

// apiVersion is pinned rather than tracking "latest" (06 §9): a provider
// silently changing behavior must not silently change the gateway's. Moving this
// pin is a deliberate, tested step. v1beta is the pin because systemInstruction
// and functionDeclarations are only there.
const apiVersion = "v1beta"

const (
	actionGenerate = "generateContent"
	actionStream   = "streamGenerateContent"
)

// maxErrorBodyBytes bounds how much of an upstream error body is read for
// classification. The body is never returned to the caller (14 §6), only wrapped
// for server-side logs.
const maxErrorBodyBytes = 8 << 10

const (
	roleUser  = "user"
	roleModel = "model"
)

// Adapter is the Gemini provider adapter.
type Adapter struct {
	http    *http.Client
	apiKey  string
	baseURL string
	models  map[string]canonical.ModelCapabilities
}

// Option configures the adapter.
type Option func(*Adapter)

// WithAPIKey sets the provider credential.
//
// The key is held only inside this adapter and its HTTP client. It is never
// placed on the request context and never logged (04 §3, 14 §6).
func WithAPIKey(k string) Option { return func(a *Adapter) { a.apiKey = k } }

// WithBaseURL points the adapter at an alternate API root — used by the mock
// provider server in tests and by the local dev environment.
func WithBaseURL(u string) Option {
	return func(a *Adapter) { a.baseURL = strings.TrimSuffix(u, "/") }
}

// WithHTTPClient overrides the HTTP client, for tests that need to observe the
// transport.
func WithHTTPClient(c *http.Client) Option { return func(a *Adapter) { a.http = c } }

// New constructs the adapter.
//
// # No retries, by construction
//
// Nothing here loops, and the adapter deliberately does not set an
// Idempotency-Key header — the one thing that would make net/http's transport
// willing to replay a POST the server may already have seen. Retry, backoff, and
// failover are the reliability layer's job and must be uniform across providers
// (06 §4.3); a hidden per-adapter retry would also make the Phase 3
// outbound-amplification gate unverifiable, because the gateway could no longer
// account for how many upstream calls one inbound request produced.
//
// There is no client Timeout either: the absolute deadline rides on the context
// (ADR-0012), and a second, independent client-level clock would silently cap a
// legitimate long stream.
func New(opts ...Option) *Adapter {
	a := &Adapter{
		http:    &http.Client{},
		baseURL: defaultBaseURL,
		models:  declaredModels(),
	}
	for _, o := range opts {
		o(a)
	}
	return a
}

// Name implements provider.Adapter.
func (a *Adapter) Name() string { return ProviderName }

// DeclareCapabilities implements provider.Adapter.
func (a *Adapter) DeclareCapabilities() []canonical.ModelCapabilities {
	out := make([]canonical.ModelCapabilities, 0, len(a.models))
	for _, mc := range a.models {
		out = append(out, mc)
	}
	return out
}

// declaredModels is the capability registry for the models this adapter serves.
//
// Every entry is a promise the translate functions keep (06 §3). Two are worth
// reading closely:
//
// CapSeed is FALSE. A seed parameter is not part of the pinned API version's
// generationConfig, and declaring it would route determinism-sensitive traffic
// here on the strength of a parameter that would be dropped — the silent
// degradation 06 §3.5 forbids.
//
// CapParallelToolCalls is FALSE. Support is model-dependent and, on the pinned
// version, unreliable enough that promising it would be an overstatement.
// Declaring it false costs this provider some traffic; declaring it true would
// cost a caller a wrong answer.
func declaredModels() map[string]canonical.ModelCapabilities {
	base := func(model string, maxCtx, maxOut int, audio bool) canonical.ModelCapabilities {
		return canonical.ModelCapabilities{
			Provider: ProviderName,
			Model:    model,
			Capabilities: map[canonical.Capability]bool{
				canonical.CapStreaming: true,
				canonical.CapTools:     true,
				// Both structured-output mechanisms exist here: a response MIME
				// type for object mode and a response schema for strict mode.
				canonical.CapJSONMode:       true,
				canonical.CapJSONSchema:     true,
				canonical.CapVision:         true,
				canonical.CapAudioInput:     audio,
				canonical.CapSamplingParams: true,
				// Temperature and top_p yes, penalties no — which is exactly why
				// these are two capabilities and not one. Folding them together
				// would make a temperature-only request unroutable here, and
				// this model can serve it perfectly well.
				canonical.CapPenalties:     false,
				canonical.CapPromptCaching: true,

				canonical.CapParallelToolCalls: false,
				canonical.CapSeed:              false,
				canonical.CapLogprobs:          false,
			},
			// The system prompt is a distinct instruction object, so
			// TranslateRequest lifts it out of the conversation into its own
			// field — a third convention, different from both other adapters.
			SystemPromptStyle: canonical.SystemAsInstruction,
			MaxContextTokens:  maxCtx,
			MaxOutputTokens:   maxOut,
			MaxStopSequences:  5,
		}
	}

	models := []canonical.ModelCapabilities{
		base("gemini-2.5-pro", 1_048_576, 65_536, true),
		base("gemini-2.5-flash", 1_048_576, 65_536, true),
		base("gemini-2.0-flash", 1_048_576, 8_192, true),
	}

	out := make(map[string]canonical.ModelCapabilities, len(models))
	for _, m := range models {
		out[m.Model] = m
	}
	return out
}

// Complete implements provider.Adapter — exactly one non-streaming attempt.
func (a *Adapter) Complete(ctx context.Context, req *canonical.Request, target provider.Target) (*canonical.Response, error) {
	body, err := TranslateRequest(req, target, a.models[target.Model])
	if err != nil {
		return nil, err
	}

	resp, err := a.post(ctx, target.Model, actionGenerate, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, classifyResponse(resp)
	}

	var decoded generateResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, canonical.Wrap(canonical.CodeInternal, err,
			"the provider returned a response the adapter could not decode")
	}

	return TranslateResponse(&decoded, req, target)
}

// Stream implements provider.Adapter — exactly one streaming attempt.
//
// Cancellation: the request context is derived from ctx and stored on the
// stream, so both a client disconnect (ctx cancelled by ingress) and an explicit
// Close tear down the upstream HTTP connection and stop the generation. That is
// the mechanism behind the wasted-token guarantee of 10-streaming §5.
func (a *Adapter) Stream(ctx context.Context, req *canonical.Request, target provider.Target) (provider.Stream, error) {
	body, err := TranslateRequest(req, target, a.models[target.Model])
	if err != nil {
		return nil, err
	}

	streamCtx, cancel := context.WithCancel(ctx)

	resp, err := a.post(streamCtx, target.Model, actionStream, body)
	if err != nil {
		cancel()
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		ce := classifyResponse(resp)
		_ = resp.Body.Close()
		cancel()
		return nil, ce
	}

	return newStream(streamCtx, cancel, resp.Body), nil
}

// post issues the upstream call.
//
// The model id and the action share one path segment, and streaming additionally
// requires alt=sse — without it this endpoint returns a JSON array that no SSE
// reader can consume incrementally, which would silently defeat the whole
// streaming path (10 §2.1).
func (a *Adapter) post(ctx context.Context, model, action string, body *generateRequest) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, canonical.Wrap(canonical.CodeInternal, err,
			"the adapter could not encode the upstream request")
	}

	url := fmt.Sprintf("%s/%s/models/%s:%s", a.baseURL, apiVersion, model, action)
	if action == actionStream {
		url += "?alt=sse"
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return nil, canonical.Wrap(canonical.CodeInternal, err,
			"the adapter could not build the upstream request")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	// The credential goes in a header even though this API also accepts it as a
	// query parameter. A key in a URL lands in access logs, proxy logs, and
	// error reports at every hop (14 §6), and no convenience is worth that.
	httpReq.Header.Set("x-goog-api-key", a.apiKey)

	resp, err := a.http.Do(httpReq)
	if err != nil {
		return nil, ClassifyError(ctx, err)
	}
	return resp, nil
}

// TranslateRequest maps a canonical request onto the generateContent wire format
// (06 §4.1 translate_request, §5 translation challenges).
//
// It must not leak vendor concepts back into the canonical object — the
// canonical request is read-only here.
func TranslateRequest(req *canonical.Request, target provider.Target, mc canonical.ModelCapabilities) (*generateRequest, error) {
	if missing := canonical.Missing(mc, req); len(missing) > 0 {
		return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
			"model %q does not support the required capabilities: %v", target.Model, missing)
	}

	out := &generateRequest{}

	// toolNames maps a canonical tool_call_id to the function name it invoked.
	//
	// This is 06 §5.2c's call-id problem in its sharpest form: a tool RESULT on
	// this wire is keyed by function name, and the protocol has no call id at
	// all, so the id the caller sends back has to be resolved to a name.
	//
	// The mapping is rebuilt from the conversation on every turn rather than held
	// in the adapter, because the request path is stateless between requests
	// (ADR-0002) — there is no adapter-side place to keep it that survives to the
	// next turn, and inventing one would put per-conversation state in the data
	// plane. The conversation already contains the assistant turn that requested
	// the call, so the information is there for free.
	toolNames := map[string]string{}

	for _, m := range req.Messages {
		switch m.Role {
		case canonical.RoleSystem:
			// System-prompt lifting into a distinct instruction object (06 §5.1).
			// Multiple system messages concatenate in order into one object,
			// because there is only one slot; the caller never has to know.
			if out.SystemInstruction == nil {
				out.SystemInstruction = &content{}
			}
			out.SystemInstruction.Parts = append(out.SystemInstruction.Parts,
				part{Text: m.Content.String()})

		case canonical.RoleUser:
			parts, err := translateContent(m.Content)
			if err != nil {
				return nil, err
			}
			out.Contents = append(out.Contents, content{Role: roleUser, Parts: parts})

		case canonical.RoleAssistant:
			parts, err := translateContent(m.Content)
			if err != nil {
				return nil, err
			}
			for _, tc := range m.ToolCalls {
				toolNames[tc.ID] = tc.Function.Name

				// Arguments are an OBJECT here where canonical carries a JSON
				// string, so the string is parsed on the way out (06 §5.2b).
				args := json.RawMessage(tc.Function.Arguments)
				if len(args) == 0 {
					args = json.RawMessage(`{}`)
				}
				if !json.Valid(args) {
					return nil, canonical.Newf(canonical.CodeInvalidRequest,
						"tool call %q has arguments that are not valid JSON", tc.ID)
				}
				parts = append(parts, part{FunctionCall: &functionCall{
					Name: tc.Function.Name,
					Args: args,
				}})
			}
			if len(parts) == 0 {
				continue
			}
			// The assistant role is spelled "model" on this wire.
			out.Contents = append(out.Contents, content{Role: roleModel, Parts: parts})

		case canonical.RoleTool:
			if m.ToolCallID == "" {
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"a message with role %q must carry tool_call_id", canonical.RoleTool)
			}
			name, ok := toolNames[m.ToolCallID]
			if !ok {
				// Without a preceding assistant turn naming the call there is no
				// way to build a functionResponse, and guessing a name would send
				// the result to the wrong tool. An explicit rejection is the only
				// honest outcome.
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"tool result %q does not correspond to any tool call in this "+
						"conversation, so the provider cannot be told which tool it answers",
					m.ToolCallID)
			}
			// A tool result rides in a USER turn as a functionResponse part, and
			// the payload must be an object — a bare string is rejected — so the
			// canonical text is wrapped under a neutral key.
			out.Contents = append(out.Contents, content{
				Role: roleUser,
				Parts: []part{{FunctionResponse: &functionResponse{
					Name:     name,
					Response: map[string]any{"result": m.Content.String()},
				}}},
			})

		default:
			return nil, canonical.Newf(canonical.CodeInvalidRequest,
				"unknown message role %q", m.Role)
		}
	}

	if len(out.Contents) == 0 {
		return nil, canonical.Newf(canonical.CodeInvalidRequest,
			"messages must contain at least one non-system message")
	}

	cfg := &generationConfig{
		Temperature: req.Temperature,
		TopP:        req.TopP,
	}
	if req.MaxTokens != nil {
		maxTokens := *req.MaxTokens
		// Clamp to the target's ceiling rather than letting the provider reject
		// it (05 §5.1: "Clamped to the target's max_output_tokens").
		if mc.MaxOutputTokens > 0 && maxTokens > mc.MaxOutputTokens {
			maxTokens = mc.MaxOutputTokens
		}
		cfg.MaxOutputTokens = &maxTokens
	}
	if len(req.Stop) > 0 {
		if mc.MaxStopSequences > 0 && len(req.Stop) > mc.MaxStopSequences {
			return nil, canonical.Newf(canonical.CodeInvalidRequest,
				"at most %d stop sequences are supported on %q, got %d",
				mc.MaxStopSequences, target.Model, len(req.Stop))
		}
		cfg.StopSequences = req.Stop
	}
	if req.ResponseFormat != nil {
		if err := applyResponseFormat(cfg, req.ResponseFormat); err != nil {
			return nil, err
		}
	}
	// frequency_penalty and presence_penalty exist on this API but are not
	// declared as capabilities and are therefore not forwarded. Forwarding an
	// undeclared parameter would make the declaration a lie in the generous
	// direction, which is the same defect as the stingy direction.
	if !cfg.isZero() {
		out.GenerationConfig = cfg
	}

	if len(req.Tools) > 0 {
		decls, err := translateTools(req.Tools)
		if err != nil {
			return nil, err
		}
		// One group holding every declaration — not one group per tool.
		out.Tools = []toolGroup{{FunctionDeclarations: decls}}
	}
	if req.ToolChoice != nil {
		out.ToolConfig = translateToolChoice(*req.ToolChoice)
	}

	// The escape hatch (05 §5.1): namespaced, explicitly non-portable knobs,
	// applied only when the request lands on this provider.
	if raw, ok := req.ProviderOptions[ProviderName]; ok {
		var extra map[string]json.RawMessage
		if err := json.Unmarshal(raw, &extra); err != nil {
			return nil, canonical.Wrap(canonical.CodeInvalidRequest, err,
				"provider_options.%s is not a valid options object", ProviderName)
		}
		out.extra = extra
	}

	return out, nil
}

// translateContent maps canonical content onto this provider's parts.
func translateContent(c canonical.Content) ([]part, error) {
	if c.IsText() {
		if c.Text == "" {
			return nil, nil
		}
		return []part{{Text: c.Text}}, nil
	}

	parts := make([]part, 0, len(c.Parts))
	for _, p := range c.Parts {
		switch p.Type {
		case canonical.PartText:
			parts = append(parts, part{Text: p.Text})

		case canonical.PartImage, canonical.PartAudio:
			if p.Source == nil {
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"%s content part requires a source", p.Type)
			}
			switch p.Source.Kind {
			case canonical.SourceBase64:
				if p.Source.MediaType == "" {
					return nil, canonical.Newf(canonical.CodeInvalidRequest,
						"inline %s content part requires a media_type", p.Type)
				}
				parts = append(parts, part{InlineData: &blob{
					MimeType: p.Source.MediaType,
					Data:     p.Source.Data,
				}})

			case canonical.SourceURL:
				// This provider does not fetch arbitrary URLs: media must be
				// inline bytes or a handle already uploaded to its own files
				// API. 06 §5.7 says the adapter should fetch-and-inline, but a
				// gateway-side fetch of a caller-supplied URL is an SSRF sink
				// (14 §9, threat T) and the safe fetcher is an open item on the
				// security workstream.
				//
				// Until it exists, this is an explicit rejection rather than a
				// silent drop of the image: a silently-degraded multimodal
				// answer is worse than an honest failure (05 §5.4).
				return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
					"provider %q requires inline media bytes; a %s part given as a "+
						"URL cannot be delivered until gateway-side fetching is available",
					ProviderName, p.Type)

			default:
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"unknown %s source kind %q", p.Type, p.Source.Kind)
			}

		default:
			// Reaching here means the capability gate let through a modality
			// this adapter cannot express. That is a declaration bug, reported
			// as capability_unsupported rather than silently dropping the part.
			return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
				"content part type %q is not supported by provider %q", p.Type, ProviderName)
		}
	}
	return parts, nil
}

// applyResponseFormat maps the canonical response format onto a MIME type plus
// an optional schema.
func applyResponseFormat(cfg *generationConfig, rf *canonical.ResponseFormat) error {
	switch rf.Type {
	case "", "text":
		return nil
	case "json_object":
		cfg.ResponseMimeType = "application/json"
		return nil
	case "json_schema":
		if len(rf.Schema) == 0 {
			return canonical.Newf(canonical.CodeInvalidRequest,
				"response_format json_schema requires a schema")
		}
		schema, err := SanitizeSchema(rf.Schema, "response_format.schema")
		if err != nil {
			return err
		}
		cfg.ResponseMimeType = "application/json"
		cfg.ResponseSchema = schema
		return nil
	default:
		return canonical.Newf(canonical.CodeInvalidRequest,
			"unknown response_format type %q", rf.Type)
	}
}

// translateTools maps canonical tool declarations onto functionDeclarations.
func translateTools(tools []canonical.Tool) ([]functionDeclaration, error) {
	out := make([]functionDeclaration, 0, len(tools))
	for _, t := range tools {
		decl := functionDeclaration{
			Name:        t.Function.Name,
			Description: t.Function.Description,
		}
		if len(t.Function.Parameters) > 0 {
			schema, err := SanitizeSchema(t.Function.Parameters, "tool "+t.Function.Name)
			if err != nil {
				return nil, err
			}
			decl.Parameters = schema
		}
		out = append(out, decl)
	}
	return out, nil
}

// translateToolChoice maps the canonical choice onto functionCallingConfig.
func translateToolChoice(tc canonical.ToolChoice) *toolConfig {
	if tc.Name != "" {
		// A specific tool is expressed as "force some call" plus an allow-list of
		// exactly one, because there is no name-a-tool mode.
		return &toolConfig{FunctionCallingConfig: functionCallingConfig{
			Mode:                 "ANY",
			AllowedFunctionNames: []string{tc.Name},
		}}
	}
	switch tc.Mode {
	case "none":
		return &toolConfig{FunctionCallingConfig: functionCallingConfig{Mode: "NONE"}}
	case "required":
		return &toolConfig{FunctionCallingConfig: functionCallingConfig{Mode: "ANY"}}
	default:
		return &toolConfig{FunctionCallingConfig: functionCallingConfig{Mode: "AUTO"}}
	}
}

// TranslateResponse maps a generateContent response to canonical form
// (06 §4.1 translate_response).
//
// It must not fabricate fields the vendor did not provide, and must not guess
// silently.
func TranslateResponse(resp *generateResponse, req *canonical.Request, target provider.Target) (*canonical.Response, error) {
	if resp == nil {
		return nil, canonical.Newf(canonical.CodeInternal, "provider returned an empty response")
	}

	// A pre-generation safety block arrives as HTTP 200 with no candidates. It
	// is a canonical content_filtered ERROR, not a finish reason: nothing was
	// generated, and it must not be retried or failed over because the same
	// block applies everywhere (06 §5.5).
	if resp.PromptFeedback != nil && resp.PromptFeedback.BlockReason != "" {
		return nil, canonical.Newf(canonical.CodeContentFiltered,
			"the provider's safety system blocked this request before generation")
	}
	if len(resp.Candidates) == 0 {
		return nil, canonical.Newf(canonical.CodeInternal,
			"the provider returned a response with no candidates")
	}
	cand := resp.Candidates[0]

	var text strings.Builder
	var toolCalls []canonical.ToolCall
	if cand.Content != nil {
		for i, p := range cand.Content.Parts {
			switch {
			case p.FunctionCall != nil:
				toolCalls = append(toolCalls, canonicalToolCall(i, p.FunctionCall))
			case p.Text != "":
				text.WriteString(p.Text)
			}
		}
	}

	// Content is null when the model chose to call a tool instead of speaking
	// (05 §6.2), which is why it is a pointer.
	var content *string
	if s := text.String(); s != "" || len(toolCalls) == 0 {
		content = &s
	}

	logical := req.Model.Logical
	if logical == "" {
		logical = target.Model
	}

	// ID is deliberately LEFT EMPTY: 05 §6.1 assigns it to the gateway, and
	// ingress stamps the request id over whatever an adapter writes. See the same
	// note in the Anthropic adapter for the gap this exposes — there is nowhere
	// canonical to record the provider's own response id.
	return &canonical.Response{
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   logical,
		Choices: []canonical.Choice{{
			Index: 0,
			Message: canonical.ResponseMessage{
				Role:      canonical.RoleAssistant,
				Content:   content,
				ToolCalls: toolCalls,
			},
			FinishReason: TranslateFinishReason(cand.FinishReason, len(toolCalls) > 0),
		}},
		Usage: ReportUsage(resp.UsageMetadata),
	}, nil
}

// canonicalToolCall builds a canonical tool call from a functionCall part.
//
// The id is SYNTHESIZED because this protocol has none (06 §5.2c). It is derived
// from the call's position and name rather than randomly generated, for two
// reasons: it is stable across a retry of the same response translation, and when
// the caller returns a tool result carrying it, TranslateRequest can resolve it
// back to a function name from the conversation alone — no adapter-side state,
// which the stateless request path (ADR-0002) does not have anywhere to put.
func canonicalToolCall(index int, fc *functionCall) canonical.ToolCall {
	args := string(fc.Args)
	if args == "" {
		args = "{}"
	}
	return canonical.ToolCall{
		ID:   fmt.Sprintf("call_%d_%s", index, fc.Name),
		Type: "function",
		Function: canonical.ToolCallFunction{
			Name: fc.Name,
			// Arguments is a JSON string canonically; the provider gave an
			// object, so the object's raw bytes become that string.
			Arguments: args,
		},
	}
}

// TranslateFinishReason normalizes this provider's stop vocabulary into the
// closed canonical set (05 §6.2).
//
// `hasToolCall` is a second input because this provider reports STOP even when
// the model emitted a function call — the stop reason alone cannot distinguish
// "finished talking" from "wants a tool", and a caller that saw `stop` on a
// tool-call turn would end the exchange with the tool never run. Deriving it
// from the parts is the whole reason 06 §5.4 spells this row as
// "TOOL_CALL (functionCall present)" rather than as an enum value.
func TranslateFinishReason(reason string, hasToolCall bool) canonical.FinishReason {
	if hasToolCall {
		return canonical.FinishToolCalls
	}
	switch reason {
	case "STOP":
		return canonical.FinishStop
	case "MAX_TOKENS":
		return canonical.FinishLength
	case "SAFETY", "RECITATION", "BLOCKLIST", "PROHIBITED_CONTENT", "SPII", "IMAGE_SAFETY":
		// A safety-system stop maps to content_filter, which is a COMPLETE and
		// honest outcome, not an error (10 §2.5).
		return canonical.FinishContentFilter
	case "MALFORMED_FUNCTION_CALL":
		// Generation was aborted provider-side mid-turn and produced nothing
		// usable. Canonically that is `error`, not a natural stop.
		return canonical.FinishError
	default:
		// An unrecognized stop reason must still land inside the closed set
		// rather than passing a vendor string through: the set is what callers
		// branch on, and growing it is a breaking change (05 §9.2).
		return canonical.FinishStop
	}
}

// ReportUsage extracts token counts (06 §4.1 report_usage,
// 15-cost-tracking §3).
//
// These are provider-REPORTED counts. An estimate must never be presented as
// provider-reported, which is why nothing here falls back to a local count.
//
// # Why thought tokens are added to completion tokens
//
// This provider bills hidden reasoning tokens and reports them in their own
// field, and — unlike the other adapters' providers — does NOT include them in
// the visible output count. 06 §2.2.6 asks for a separate reasoning_tokens field
// so the split survives, but canonical.Usage does not have one. Of the two
// available choices, dropping them under-reports what the request cost, so they
// are summed into CompletionTokens. That keeps cost correct and loses only the
// breakdown; the alternative keeps a breakdown nobody can read and makes every
// bill wrong.
func ReportUsage(u *usageMetadata) canonical.Usage {
	if u == nil {
		return canonical.Usage{}
	}
	// Thought tokens are reported in their OWN field rather than added into
	// CandidatesTokenCount.
	//
	// They used to be folded in, because a bill that omitted them was wrong and
	// the canonical record had nowhere else to put them — the lesser of two
	// inaccuracies, recorded as such. ADR-0018 removed the choice: the caller
	// now sees delivered output and billed deliberation as the two distinct
	// facts they are, and neither number has to stand in for the other.
	thoughts := u.ThoughtsTokenCount
	out := canonical.Usage{
		PromptTokens:     u.PromptTokenCount,
		CompletionTokens: u.CandidatesTokenCount,
		TotalTokens:      u.TotalTokenCount,
		CachedTokens:     u.CachedContentTokenCount,
		ReasoningTokens:  &thoughts,
		TokenSource:      canonical.TokenSourceProvider,
	}
	if out.TotalTokens == 0 {
		// The total must still include what was BILLED, not merely what was
		// delivered — this is the arithmetic the fold was protecting.
		out.TotalTokens = out.PromptTokens + out.CompletionTokens + thoughts
	}
	return out
}

// ClassifyError maps a transport or context failure into the canonical taxonomy
// (06 §4.1 classify_error, 05 §8.3).
//
// It classifies; it does not decide. Whether to retry, fail over, or trip the
// breaker is read off this classification by the shared reliability layer
// (06 §4.3).
func ClassifyError(ctx context.Context, err error) *canonical.Error {
	if err == nil {
		return nil
	}

	// Context cancellation is not a provider fault. Distinguish a deadline
	// (the request ran out of time — canonical timeout) from a cancellation
	// (the client went away — nothing to report to a caller who has left).
	if ctxErr := ctx.Err(); ctxErr != nil {
		switch {
		case errors.Is(ctxErr, context.DeadlineExceeded):
			return canonical.Wrap(canonical.CodeTimeout, err,
				"request deadline exceeded while calling the provider")
		case errors.Is(ctxErr, context.Canceled):
			return canonical.Wrap(canonical.CodeInternal, err,
				"request was cancelled")
		}
	}

	// A transport failure — connection refused, DNS, TLS. The caller's correct
	// action is identical to a provider 5xx, so it maps to the same code
	// (05 §8.3 rule 1).
	return canonical.Wrap(canonical.CodeProviderUnavailable, err,
		"provider %q is unreachable", ProviderName)
}

// classifyResponse reads and classifies a non-200 upstream response.
//
// The upstream message is deliberately NOT propagated into the canonical error's
// user-visible Message: a provider error body can echo prompt content or, worse,
// a credential (14 §6, §7). The cause is wrapped for server-side logs only.
func classifyResponse(resp *http.Response) *canonical.Error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))

	var body errorEnvelope
	_ = json.Unmarshal(raw, &body)

	cause := fmt.Errorf("upstream status %d: %s", resp.StatusCode, string(raw))
	ce := classifyStatus(resp.StatusCode, body.Error.Status, cause)

	if ce.Code == canonical.CodeRateLimited {
		ce.WithRetryAfter(retryAfterMS(resp.Header.Get("Retry-After")))
	}
	ce.ProviderContext = &canonical.ProviderContext{
		Attempts: []canonical.AttemptError{{
			Provider:       ProviderName,
			ErrorClass:     errorClass(resp.StatusCode),
			UpstreamStatus: resp.StatusCode,
		}},
	}
	return ce
}

// classifyStatus maps an upstream status onto the canonical taxonomy.
//
// `status` is the provider's own canonical-status name, consulted only where it
// changes the canonical answer. This provider overloads HTTP 400 for both a
// malformed body and a quota problem, and it overloads 403 for a bad credential
// and for a region restriction, so the name is load-bearing.
func classifyStatus(code int, status string, cause error) *canonical.Error {
	switch {
	case code == 400, code == 404, code == 422:
		if status == "FAILED_PRECONDITION" {
			// Billing or region not enabled for the gateway's own project. The
			// caller can do nothing about it, so it must not look like their
			// mistake.
			return canonical.Wrap(canonical.CodeInternal, cause,
				"the gateway's provider project is not configured to serve this request")
		}
		return canonical.Wrap(canonical.CodeInvalidRequest, cause,
			"the provider rejected the request as invalid")
	case code == 401, code == 403:
		// The GATEWAY's credential for the provider is bad — this is not the
		// caller's authentication problem, so it must not surface as a 401 to
		// them. It is an internal misconfiguration.
		return canonical.Wrap(canonical.CodeInternal, cause,
			"the gateway's provider credential was rejected")
	case code == 413:
		return canonical.Wrap(canonical.CodeInvalidRequest, cause,
			"the request exceeded the provider's size limit")
	case code == 429:
		return canonical.Wrap(canonical.CodeRateLimited, cause,
			"the provider rate-limited this request")
	case code == 408, code == 504:
		return canonical.Wrap(canonical.CodeTimeout, cause,
			"the provider timed out")
	case code >= 500:
		return canonical.Wrap(canonical.CodeProviderUnavailable, cause,
			"the provider is unavailable")
	default:
		return canonical.Wrap(canonical.CodeInternal, cause,
			"unexpected provider response status %d", code)
	}
}

func errorClass(status int) string {
	switch {
	case status == 429:
		return "rate_limited"
	case status >= 500:
		return "5xx"
	case status >= 400:
		return "4xx"
	default:
		return fmt.Sprintf("status_%d", status)
	}
}

// retryAfterMS reads the provider's backoff hint. It falls back to a second
// rather than to zero: a retryable error with no delay invites the retry storm
// the gateway exists to prevent (01 §4.1).
func retryAfterMS(header string) int {
	if secs, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && secs > 0 {
		return secs * 1000
	}
	return 1000
}
