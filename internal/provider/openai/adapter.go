// Package openai implements the provider adapter for OpenAI's Chat Completions
// API.
//
// This package is the ONLY place in the gateway that knows OpenAI exists. Per
// 06-provider-abstraction §4.2, no type or string defined here may escape into
// canonical form, and no canonical type carries an OpenAI field.
//
// The six responsibilities of 06 §4.1 appear here as named functions with
// distinct correctness stakes, mirroring the Anthropic adapter:
//
//	declare_capabilities -> Adapter.DeclareCapabilities
//	translate_request    -> TranslateRequest
//	translate_response   -> TranslateResponse
//	translate_stream     -> stream.translate (see stream.go)
//	classify_error       -> ClassifyError
//	report_usage         -> ReportUsage
//
// # Why this provider is the second adapter
//
// It disagrees with the first on almost every axis 06 §5 names, and in the
// opposite direction each time: the system prompt is a message role rather than
// a top-level field, tool results are a dedicated `tool` role rather than a
// block inside a user turn, and — the one with teeth — sampling parameters are
// ACCEPTED here. CapSamplingParams is therefore true in this adapter and false
// in the Anthropic one, from the same canonical request. If the capability model
// could not express that, it would be flattening exactly the difference it
// exists to represent.
package openai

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
const ProviderName = "openai"

// defaultBaseURL is the API root. Adapters append their own versioned path, so
// a BaseURL override in config is always the ROOT and never includes a version
// — that keeps one config shape working across providers whose versioning
// conventions differ.
const defaultBaseURL = "https://api.openai.com"

// chatCompletionsPath pins the API version explicitly rather than tracking
// "latest" (06 §9): a provider silently changing behavior must not silently
// change the gateway's. Moving this pin is a deliberate, tested step.
const chatCompletionsPath = "/v1/chat/completions"

// maxErrorBodyBytes bounds how much of an upstream error body is read for
// classification. The body is never returned to the caller (14 §6), only
// wrapped for server-side logs, so there is no reason to hold more than enough
// to identify the failure.
const maxErrorBodyBytes = 8 << 10

const (
	roleSystem    = "system"
	roleUser      = "user"
	roleAssistant = "assistant"
	roleTool      = "tool"

	typeFunction = "function"
)

// Adapter is the OpenAI provider adapter.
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
// This adapter speaks HTTP directly rather than through a vendor SDK, so there
// is no built-in retry to switch off — but the same obligation applies (06 §4.3,
// and see the Anthropic adapter's WithMaxRetries(0) note). Two things keep it
// true: nothing here loops, and the adapter deliberately does not set an
// Idempotency-Key header. That header is the one thing that would make
// net/http's transport willing to replay a POST the server may already have
// seen. Idempotency keys are Phase 3's mechanism and must be accounted by the
// reliability layer, not consumed invisibly by the transport — otherwise the
// outbound-amplification gate cannot tell how many upstream calls one inbound
// request produced.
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
// Every entry is a promise the translate functions keep (06 §3). The
// declarations that matter are the ones that differ from the other adapters:
// CapSamplingParams is true because this provider accepts temperature and top_p,
// CapJSONMode is true because a bare object mode exists as its own request flag,
// and CapSeed is true because a seed is accepted as a best-effort hint — never a
// guarantee, which is why the capability says "accepted", not "honored".
func declaredModels() map[string]canonical.ModelCapabilities {
	base := func(model string, maxCtx, maxOut int, vision bool) canonical.ModelCapabilities {
		return canonical.ModelCapabilities{
			Provider: ProviderName,
			Model:    model,
			Capabilities: map[canonical.Capability]bool{
				canonical.CapStreaming:         true,
				canonical.CapTools:             true,
				canonical.CapParallelToolCalls: true,
				canonical.CapJSONMode:          true,
				canonical.CapJSONSchema:        true,
				canonical.CapVision:            vision,
				canonical.CapPromptCaching:     true,
				canonical.CapSamplingParams:    true,
				// This provider accepts both penalties, and the adapter passes
				// them through — see TranslateRequest.
				canonical.CapPenalties: true,
				canonical.CapSeed:      true,
				canonical.CapLogprobs:  true,

				canonical.CapAudioInput: false,
			},
			// The system prompt is an ordinary message here, so TranslateRequest
			// keeps it in the conversation instead of lifting it out.
			SystemPromptStyle: canonical.SystemAsMessageRole,
			MaxContextTokens:  maxCtx,
			MaxOutputTokens:   maxOut,
			MaxStopSequences:  4,
		}
	}

	models := []canonical.ModelCapabilities{
		base("gpt-5", 400_000, 128_000, true),
		base("gpt-5-mini", 400_000, 128_000, true),
		base("gpt-4.1", 1_047_576, 32_768, true),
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

	resp, err := a.post(ctx, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, classifyResponse(resp)
	}

	var decoded chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		// A 200 whose body is not the documented shape is a provider fault, not
		// a caller fault, and it is not retryable as-is — the response was
		// already produced and paid for.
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
	body.Stream = true
	// Usage is withheld on the streaming path unless the request opts in, and an
	// adapter that forgets the flag produces a stream with no token counts at
	// all — every cost record for a streamed request silently wrong (06 §5.6).
	// Setting it here, at translate time, is the obligation that doc names.
	body.StreamOptions = &streamOptions{IncludeUsage: true}

	streamCtx, cancel := context.WithCancel(ctx)

	resp, err := a.post(streamCtx, body)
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

func (a *Adapter) post(ctx context.Context, body *chatRequest) (*http.Response, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, canonical.Wrap(canonical.CodeInternal, err,
			"the adapter could not encode the upstream request")
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, a.baseURL+chatCompletionsPath,
		bytes.NewReader(raw))
	if err != nil {
		return nil, canonical.Wrap(canonical.CodeInternal, err,
			"the adapter could not build the upstream request")
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("Authorization", "Bearer "+a.apiKey)

	resp, err := a.http.Do(httpReq)
	if err != nil {
		return nil, ClassifyError(ctx, err)
	}
	return resp, nil
}

// TranslateRequest maps a canonical request onto the Chat Completions wire
// format (06 §4.1 translate_request, §5 translation challenges).
//
// It must not leak vendor concepts back into the canonical object — the
// canonical request is read-only here.
func TranslateRequest(req *canonical.Request, target provider.Target, mc canonical.ModelCapabilities) (*chatRequest, error) {
	if missing := canonical.Missing(mc, req); len(missing) > 0 {
		return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
			"model %q does not support the required capabilities: %v", target.Model, missing)
	}

	out := &chatRequest{Model: target.Model}

	for _, m := range req.Messages {
		switch m.Role {
		// The system prompt stays in the conversation as its own role. This is
		// the opposite of a top-level-system provider, and it is why the caller
		// must never encode either convention (06 §5.1).
		case canonical.RoleSystem, canonical.RoleUser, canonical.RoleAssistant:
			content, err := translateContent(m.Content)
			if err != nil {
				return nil, err
			}
			msg := chatMessage{Role: string(m.Role), Content: content}

			for _, tc := range m.ToolCalls {
				// Arguments cross this wire as a JSON STRING, which is also the
				// canonical spelling (05 §6.2) — so the string is forwarded
				// verbatim rather than parsed and re-encoded, and a caller's
				// exact bytes survive the round trip.
				args := tc.Function.Arguments
				if args == "" {
					args = "{}"
				}
				if !json.Valid([]byte(args)) {
					return nil, canonical.Newf(canonical.CodeInvalidRequest,
						"tool call %q has arguments that are not valid JSON", tc.ID)
				}
				msg.ToolCalls = append(msg.ToolCalls, toolCall{
					ID:       tc.ID,
					Type:     typeFunction,
					Function: toolCallFunction{Name: tc.Function.Name, Arguments: args},
				})
			}
			// An assistant turn that only requested tools has no text, and the
			// field must be absent rather than an empty string — an empty
			// content alongside tool_calls is rejected upstream.
			if msg.Role == roleAssistant && len(msg.ToolCalls) > 0 && isEmptyContent(msg.Content) {
				msg.Content = nil
			}
			out.Messages = append(out.Messages, msg)

		case canonical.RoleTool:
			// A tool result is its own role correlated by id here — the same
			// shape the canonical model uses, so this is the one provider where
			// the mapping is an identity. That is worth noticing rather than
			// celebrating: it is a symptom of the canonical tool protocol having
			// been drawn from this vendor's spelling (see 06 §10.1).
			if m.ToolCallID == "" {
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"a message with role %q must carry tool_call_id", canonical.RoleTool)
			}
			out.Messages = append(out.Messages, chatMessage{
				Role:       roleTool,
				ToolCallID: m.ToolCallID,
				Content:    m.Content.String(),
			})

		default:
			return nil, canonical.Newf(canonical.CodeInvalidRequest,
				"unknown message role %q", m.Role)
		}
	}

	if len(out.Messages) == 0 {
		return nil, canonical.Newf(canonical.CodeInvalidRequest, "messages must not be empty")
	}

	if req.MaxTokens != nil {
		maxTokens := *req.MaxTokens
		// Clamp to the target's ceiling rather than letting the provider reject
		// it (05 §5.1: "Clamped to the target's max_output_tokens").
		if mc.MaxOutputTokens > 0 && maxTokens > mc.MaxOutputTokens {
			maxTokens = mc.MaxOutputTokens
		}
		// The legacy field name is rejected outright on current models, so the
		// adapter emits only the current one.
		out.MaxCompletionTokens = &maxTokens
	}

	// Sampling parameters ARE forwarded here — the capability check above
	// admitted them because this provider accepts them. Both canonical ranges
	// match this provider's native ones, so no rescaling is needed; a provider
	// with a narrower range would rescale here (06 §2.2.2).
	out.Temperature = req.Temperature
	out.TopP = req.TopP
	out.FrequencyPenalty = req.FrequencyPenalty
	out.PresencePenalty = req.PresencePenalty
	out.Seed = req.Seed
	out.User = req.User

	if len(req.Stop) > 0 {
		if mc.MaxStopSequences > 0 && len(req.Stop) > mc.MaxStopSequences {
			return nil, canonical.Newf(canonical.CodeInvalidRequest,
				"at most %d stop sequences are supported on %q, got %d",
				mc.MaxStopSequences, target.Model, len(req.Stop))
		}
		out.Stop = req.Stop
	}

	if req.ResponseFormat != nil {
		rf, err := translateResponseFormat(req.ResponseFormat)
		if err != nil {
			return nil, err
		}
		out.ResponseFormat = rf
	}

	if len(req.Tools) > 0 {
		out.Tools = translateTools(req.Tools)
	}
	if req.ToolChoice != nil {
		out.ToolChoice = translateToolChoice(*req.ToolChoice)
	}

	// The escape hatch (05 §5.1): namespaced, explicitly non-portable knobs,
	// applied only when the request lands on this provider. It merges at the
	// JSON layer rather than into the typed struct so a knob this adapter has
	// never heard of still reaches the provider — which is the entire point of
	// a pressure-release valve (06 §10.3).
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

func isEmptyContent(c any) bool {
	s, ok := c.(string)
	return c == nil || (ok && s == "")
}

// translateContent maps canonical content onto this provider's content shape.
//
// Text-only content is a bare string; anything multimodal becomes a part array.
// Base64 media rides inside a data: URL rather than a structured source object —
// a different convention from the first adapter's, absorbed here so no caller
// ever encodes either one (06 §5.7).
func translateContent(c canonical.Content) (any, error) {
	if c.IsText() {
		return c.Text, nil
	}

	parts := make([]contentPart, 0, len(c.Parts))
	for _, p := range c.Parts {
		switch p.Type {
		case canonical.PartText:
			parts = append(parts, contentPart{Type: "text", Text: p.Text})

		case canonical.PartImage:
			if p.Source == nil {
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"image content part requires a source")
			}
			switch p.Source.Kind {
			case canonical.SourceURL:
				parts = append(parts, contentPart{
					Type:     "image_url",
					ImageURL: &imageURL{URL: p.Source.URL},
				})
			case canonical.SourceBase64:
				if p.Source.MediaType == "" {
					return nil, canonical.Newf(canonical.CodeInvalidRequest,
						"inline image content part requires a media_type")
				}
				parts = append(parts, contentPart{
					Type: "image_url",
					ImageURL: &imageURL{
						URL: "data:" + p.Source.MediaType + ";base64," + p.Source.Data,
					},
				})
			default:
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"unknown image source kind %q", p.Source.Kind)
			}

		default:
			// Reaching here means the capability gate let through a modality
			// this adapter cannot express. That is a declaration bug, and it is
			// reported as capability_unsupported rather than silently dropping
			// the part — a silently-degraded multimodal answer is worse than an
			// honest failure (05 §5.4).
			return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
				"content part type %q is not supported by provider %q", p.Type, ProviderName)
		}
	}
	return parts, nil
}

// translateResponseFormat maps the canonical response format onto this
// provider's two structured-output mechanisms.
func translateResponseFormat(rf *canonical.ResponseFormat) (*responseFormat, error) {
	switch rf.Type {
	case "", "text":
		return &responseFormat{Type: "text"}, nil
	case "json_object":
		return &responseFormat{Type: "json_object"}, nil
	case "json_schema":
		if len(rf.Schema) == 0 {
			return nil, canonical.Newf(canonical.CodeInvalidRequest,
				"response_format json_schema requires a schema")
		}
		// Strict mode is what makes the declared json_schema capability a
		// promise rather than a hint: without it the model is merely encouraged
		// to match the schema, which is the silent-degradation outcome 06 §3.5
		// forbids.
		return &responseFormat{
			Type: "json_schema",
			JSONSchema: &jsonSchemaFormat{
				Name:   "response",
				Schema: rf.Schema,
				Strict: true,
			},
		}, nil
	default:
		return nil, canonical.Newf(canonical.CodeInvalidRequest,
			"unknown response_format type %q", rf.Type)
	}
}

// translateTools maps canonical tool declarations onto this provider's dialect.
//
// The nesting is identical to the canonical shape, so this is very nearly a
// copy. Keeping the translation explicit anyway matters: the moment it is
// short-circuited to a cast, the canonical type and the vendor type are the same
// type, and the seam of 06 §4.2 is gone.
func translateTools(tools []canonical.Tool) []tool {
	out := make([]tool, 0, len(tools))
	for _, t := range tools {
		out = append(out, tool{
			Type: typeFunction,
			Function: toolFunction{
				Name:        t.Function.Name,
				Description: t.Function.Description,
				Parameters:  t.Function.Parameters,
			},
		})
	}
	return out
}

// translateToolChoice maps the canonical choice onto this provider's union of a
// mode string and a named-tool object.
func translateToolChoice(tc canonical.ToolChoice) any {
	if tc.Name != "" {
		return namedToolChoice{
			Type:     typeFunction,
			Function: namedTool{Name: tc.Name},
		}
	}
	switch tc.Mode {
	case "none", "required":
		return tc.Mode
	default:
		return "auto"
	}
}

// TranslateResponse maps a Chat Completions response to canonical form
// (06 §4.1 translate_response).
//
// It must not fabricate fields the vendor did not provide, and must not guess
// silently.
func TranslateResponse(resp *chatResponse, req *canonical.Request, target provider.Target) (*canonical.Response, error) {
	if resp == nil || len(resp.Choices) == 0 {
		return nil, canonical.Newf(canonical.CodeInternal,
			"the provider returned a response with no choices")
	}
	choice := resp.Choices[0]

	var toolCalls []canonical.ToolCall
	for _, tc := range choice.Message.ToolCalls {
		args := tc.Function.Arguments
		if args == "" {
			args = "{}"
		}
		toolCalls = append(toolCalls, canonical.ToolCall{
			ID:   tc.ID,
			Type: typeFunction,
			Function: canonical.ToolCallFunction{
				Name:      tc.Function.Name,
				Arguments: args,
			},
		})
	}

	// A safety intervention arrives as a separate `refusal` field with the
	// content nulled, not as a stop reason — a shape unique to this provider.
	// The refusal text IS the assistant's answer, so it is surfaced as content;
	// suppressing it would leave the caller with an empty completion and no
	// explanation (06 §5.5).
	content := choice.Message.Content
	refused := choice.Message.Refusal != nil && *choice.Message.Refusal != ""
	if refused {
		content = choice.Message.Refusal
	}
	// Content is null when the model chose to call a tool instead of speaking
	// (05 §6.2), which is why it is a pointer.
	if content == nil && len(toolCalls) == 0 {
		empty := ""
		content = &empty
	}
	if len(toolCalls) > 0 && content != nil && *content == "" {
		content = nil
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
			FinishReason: TranslateFinishReason(choice.FinishReason, refused),
		}},
		Usage: ReportUsage(resp.Usage),
	}, nil
}

// TranslateFinishReason normalizes this provider's stop vocabulary into the
// closed canonical set (05 §6.2).
//
// This normalization is quietly essential: a caller that branches on
// finish_reason — for example, to detect truncation and continue — must not have
// to know which provider answered.
//
// `refused` is a second input because this provider can report a safety stop in
// two independent places: the stop reason, and a refusal field on the message.
// Either one must produce canonical content_filter, which is a COMPLETE and
// honest outcome, not an error (10 §2.5).
func TranslateFinishReason(reason string, refused bool) canonical.FinishReason {
	if refused {
		return canonical.FinishContentFilter
	}
	switch reason {
	case "stop":
		return canonical.FinishStop
	case "length":
		return canonical.FinishLength
	case "tool_calls", "function_call":
		return canonical.FinishToolCalls
	case "content_filter":
		return canonical.FinishContentFilter
	default:
		// An unrecognized stop reason must still land inside the closed set
		// rather than passing a vendor string through: the set is what callers
		// branch on, and growing it is a breaking change (05 §9.2). A future
		// value that genuinely means something else will be mapped when the
		// adapter version that knows about it ships (06 §9).
		return canonical.FinishStop
	}
}

// ReportUsage extracts token counts (06 §4.1 report_usage,
// 15-cost-tracking §3).
//
// These are provider-REPORTED counts. An estimate must never be presented as
// provider-reported, which is why nothing here falls back to a local count — a
// response with no usage block yields zeros, and the caller can tell.
//
// Reasoning tokens are reported by this provider in a separate detail field but
// are ALREADY included in completion_tokens, so they are not added again. The
// canonical usage record has nowhere to carry the breakdown (06 §2.2.6 asks for
// a reasoning_tokens field), and since ADR-0018 the canonical record carries it
// too, so the split is visible to the caller rather than only in cost totals.
func ReportUsage(u *usage) canonical.Usage {
	if u == nil {
		return canonical.Usage{}
	}
	out := canonical.Usage{
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
	}
	if out.TotalTokens == 0 {
		out.TotalTokens = out.PromptTokens + out.CompletionTokens
	}
	if u.PromptTokensDetails != nil {
		out.CachedTokens = u.PromptTokensDetails.CachedTokens
	}
	if u.CompletionTokensDetails != nil {
		// Reported SEPARATELY rather than left inside CompletionTokens.
		//
		// This provider counts reasoning tokens within completion_tokens, so a
		// caller comparing output length against the bill sees a gap they
		// cannot explain from the response. Surfacing the reasoning count is
		// what closes it (06 §5.6, ADR-0018) — CompletionTokens keeps the
		// provider's own meaning, and the breakdown is now readable beside it.
		r := u.CompletionTokensDetails.ReasoningTokens
		out.ReasoningTokens = &r
	}
	out.TokenSource = canonical.TokenSourceProvider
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
	ce := classifyStatus(resp.StatusCode, body.Error.Code, cause)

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
// `code` is the provider's own machine-readable error code, consulted only where
// it changes the canonical answer — which is exactly once, and it matters: this
// provider reports a context-window overflow as a 400, indistinguishable by
// status from a malformed body.
func classifyStatus(status int, code string, cause error) *canonical.Error {
	switch {
	case status == 400, status == 404, status == 422:
		if code == "context_length_exceeded" {
			// 06 §7.1 names a `context_length` category, but canonical.Code is a
			// CLOSED enumeration (05 §8.2) that does not have one. invalid_request
			// is the honest fit: the caller's correct action — shrink the prompt,
			// do not retry unchanged — is the same. The distinction is preserved
			// for humans in the message and in provider_context.
			return canonical.Wrap(canonical.CodeInvalidRequest, cause,
				"the request exceeded the model's context window")
		}
		return canonical.Wrap(canonical.CodeInvalidRequest, cause,
			"the provider rejected the request as invalid")
	case status == 401, status == 403:
		// The GATEWAY's credential for the provider is bad — this is not the
		// caller's authentication problem, so it must not surface as a 401 to
		// them. It is an internal misconfiguration.
		return canonical.Wrap(canonical.CodeInternal, cause,
			"the gateway's provider credential was rejected")
	case status == 413:
		return canonical.Wrap(canonical.CodeInvalidRequest, cause,
			"the request exceeded the provider's size limit")
	case status == 429:
		if code == "insufficient_quota" {
			// A billing exhaustion, not a rate limit: retrying after a backoff
			// cannot succeed, so classifying it as rate_limited would produce a
			// retry loop that never resolves. It is the GATEWAY's account that
			// is out of funds, not the caller's budget, so it is internal rather
			// than budget_exceeded — the caller can do nothing about it.
			return canonical.Wrap(canonical.CodeInternal, cause,
				"the gateway's provider account has no remaining quota")
		}
		return canonical.Wrap(canonical.CodeRateLimited, cause,
			"the provider rate-limited this request")
	case status == 408, status == 504:
		return canonical.Wrap(canonical.CodeTimeout, cause,
			"the provider timed out")
	case status >= 500:
		return canonical.Wrap(canonical.CodeProviderUnavailable, cause,
			"the provider is unavailable")
	default:
		return canonical.Wrap(canonical.CodeInternal, cause,
			"unexpected provider response status %d", status)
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
