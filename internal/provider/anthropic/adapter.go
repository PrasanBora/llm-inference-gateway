// Package anthropic implements the provider adapter for Anthropic's Messages
// API.
//
// This package is the ONLY place in the gateway that knows Anthropic exists.
// Per 06-provider-abstraction §4.2, no type or string defined here may escape
// into canonical form, and no canonical type carries an Anthropic field.
//
// The six responsibilities of 06 §4.1 appear here as named functions with
// distinct correctness stakes:
//
//	declare_capabilities -> Adapter.DeclareCapabilities
//	translate_request    -> TranslateRequest
//	translate_response   -> TranslateResponse
//	translate_stream     -> stream.translate (see stream.go)
//	classify_error       -> ClassifyError
//	report_usage         -> ReportUsage
package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// ProviderName is the stable identifier used in routing config and telemetry.
const ProviderName = "anthropic"

// defaultMaxTokens is used when the caller does not specify one.
//
// Anthropic requires max_tokens; the canonical contract makes it optional
// (05 §5.1). The adapter must therefore supply a value, and it must be generous:
// on current models thinking is on by default and shares this budget with the
// response text, so a tight default truncates answers mid-thought.
const defaultMaxTokens = 8192

// placeholderCredential stands in when no provider key is configured, which is
// legitimate only when a BaseURL override points at a non-authenticating mock.
// It is never a real credential and is written to be obvious in a packet
// capture or a proxy log.
const placeholderCredential = "placeholder-no-credential-configured"

// Adapter is the Anthropic provider adapter.
type Adapter struct {
	client sdk.Client
	models map[string]canonical.ModelCapabilities
}

// Option configures the adapter.
type Option func(*config)

type config struct {
	apiKey  string
	baseURL string
}

// WithAPIKey sets the provider credential.
//
// The key is held only inside this adapter and its HTTP client. It is never
// placed on the request context and never logged (04 §3, 14 §6).
func WithAPIKey(k string) Option { return func(c *config) { c.apiKey = k } }

// WithBaseURL points the adapter at an alternate endpoint — used by the mock
// provider server in tests and by the local dev environment.
func WithBaseURL(u string) Option { return func(c *config) { c.baseURL = u } }

// New constructs the adapter.
//
// MaxRetries is pinned to 0 deliberately. The SDK will retry 429s and 5xx by
// default, and an adapter that retries on its own directly violates 06 §4.3:
// retry, backoff, and failover are the reliability layer's job, and they must
// be uniform across providers. A hidden per-adapter retry would also make the
// outbound-amplification gate in Phase 3 unverifiable, because the gateway
// could no longer account for how many upstream calls one inbound request
// produced — which is precisely the retry-storm failure mode of
// 01-problem-statement §4.1.
func New(opts ...Option) *Adapter {
	var c config
	for _, o := range opts {
		o(&c)
	}

	reqOpts := []option.RequestOption{option.WithMaxRetries(0)}

	key := c.apiKey
	if key == "" {
		// The SDK refuses to build a request with no credential, failing
		// client-side before any HTTP call. That is correct for production, but
		// it breaks the one legitimate no-credential case: a BaseURL override
		// pointing at the mock provider, which does not authenticate.
		//
		// Supplying an obviously-fake placeholder keeps that path working
		// without weakening production, because the startup guard in
		// cmd/gateway already refuses to construct this adapter with an empty
		// credential unless BaseURL is set. The value is deliberately
		// self-describing so it is unmistakable in a capture.
		key = placeholderCredential
	}
	reqOpts = append(reqOpts, option.WithAPIKey(key))

	if c.baseURL != "" {
		reqOpts = append(reqOpts, option.WithBaseURL(c.baseURL))
	}

	return &Adapter{
		client: sdk.NewClient(reqOpts...),
		models: declaredModels(),
	}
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
// Every entry is a promise the translate functions keep (06 §3). Note that
// CapSamplingParams is false across the board: current Claude models reject
// temperature and top_p rather than ignoring them, so declaring support would
// be an overstatement that converts a caller's working request into a 400.
func declaredModels() map[string]canonical.ModelCapabilities {
	base := func(model string, maxCtx, maxOut int, vision bool) canonical.ModelCapabilities {
		return canonical.ModelCapabilities{
			Provider: ProviderName,
			Model:    model,
			Capabilities: map[canonical.Capability]bool{
				canonical.CapStreaming:         true,
				canonical.CapTools:             true,
				canonical.CapParallelToolCalls: true,
				canonical.CapJSONSchema:        true,
				canonical.CapVision:            vision,
				canonical.CapPromptCaching:     true,

				// Deliberately unsupported — see the doc comment above.
				canonical.CapSamplingParams: false,
				// No penalty parameters exist on this API. Declared FALSE rather
				// than left undeclared so a request that sets one is refused or
				// routed elsewhere, instead of being answered under settings the
				// caller did not ask for (05 §1.1 principle 3).
				canonical.CapPenalties: false,
				// No seed parameter on this provider.
				canonical.CapSeed: false,
				// JSON-object mode is expressed via schema, not a bare mode flag.
				canonical.CapJSONMode:   false,
				canonical.CapAudioInput: false,
				canonical.CapLogprobs:   false,
			},
			// The system prompt is a top-level field here, not a message role.
			// TranslateRequest lifts it out so the caller sees one uniform shape.
			SystemPromptStyle: canonical.SystemAsTopLevelParam,
			MaxContextTokens:  maxCtx,
			MaxOutputTokens:   maxOut,
			MaxStopSequences:  4,
		}
	}

	models := []canonical.ModelCapabilities{
		base("claude-opus-5", 1_000_000, 128_000, true),
		base("claude-sonnet-5", 1_000_000, 128_000, true),
		base("claude-haiku-4-5", 200_000, 64_000, true),
	}

	out := make(map[string]canonical.ModelCapabilities, len(models))
	for _, m := range models {
		out[m.Model] = m
	}
	return out
}

// Complete implements provider.Adapter — exactly one non-streaming attempt.
func (a *Adapter) Complete(ctx context.Context, req *canonical.Request, target provider.Target) (*canonical.Response, error) {
	params, err := TranslateRequest(req, target, a.models[target.Model])
	if err != nil {
		return nil, err
	}

	msg, apiErr := a.client.Messages.New(ctx, *params)
	if apiErr != nil {
		return nil, ClassifyError(ctx, apiErr)
	}

	return TranslateResponse(msg, req, target)
}

// Stream implements provider.Adapter — exactly one streaming attempt.
//
// Cancellation: the SDK stream is bound to ctx, so cancelling ctx (which
// happens when the client disconnects, because ingress derives it from the
// inbound request context) tears down the upstream HTTP connection and stops
// the generation. That is the mechanism behind the wasted-token guarantee of
// 10-streaming §5 — it is not bolted on, it is the standard-library behavior.
func (a *Adapter) Stream(ctx context.Context, req *canonical.Request, target provider.Target) (provider.Stream, error) {
	params, err := TranslateRequest(req, target, a.models[target.Model])
	if err != nil {
		return nil, err
	}

	raw := a.client.Messages.NewStreaming(ctx, *params)
	return newStream(ctx, raw), nil
}

// TranslateRequest maps a canonical request onto Anthropic's wire format
// (06 §4.1 translate_request, §5 translation challenges).
//
// It must not leak vendor concepts back into the canonical object — the
// canonical request is read-only here.
func TranslateRequest(req *canonical.Request, target provider.Target, mc canonical.ModelCapabilities) (*sdk.MessageNewParams, error) {
	if missing := canonical.Missing(mc, req); len(missing) > 0 {
		return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
			"model %q does not support the required capabilities: %v", target.Model, missing)
	}

	maxTokens := defaultMaxTokens
	if req.MaxTokens != nil {
		maxTokens = *req.MaxTokens
	}
	// Clamp to the target's ceiling rather than letting the provider reject it
	// (05 §5.1: "Clamped to the target's max_output_tokens").
	if mc.MaxOutputTokens > 0 && maxTokens > mc.MaxOutputTokens {
		maxTokens = mc.MaxOutputTokens
	}

	params := &sdk.MessageNewParams{
		Model:     sdk.Model(target.Model),
		MaxTokens: int64(maxTokens),
	}

	// System-prompt lifting (06 §5). Anthropic carries the system prompt as a
	// separate top-level field, so every system-role message is hoisted out of
	// the conversation. Multiple system messages concatenate in order; the
	// caller never has to know this happened.
	var systemBlocks []sdk.TextBlockParam
	var messages []sdk.MessageParam

	for _, m := range req.Messages {
		switch m.Role {
		case canonical.RoleSystem:
			systemBlocks = append(systemBlocks, sdk.TextBlockParam{Text: m.Content.String()})

		case canonical.RoleUser:
			blocks, err := translateContent(m.Content)
			if err != nil {
				return nil, err
			}
			messages = append(messages, sdk.NewUserMessage(blocks...))

		case canonical.RoleAssistant:
			blocks, err := translateContent(m.Content)
			if err != nil {
				return nil, err
			}
			// An assistant turn that requested tools carries them as tool_use
			// blocks alongside any text.
			for _, tc := range m.ToolCalls {
				var input any
				if tc.Function.Arguments != "" {
					if err := json.Unmarshal([]byte(tc.Function.Arguments), &input); err != nil {
						return nil, canonical.Wrap(canonical.CodeInvalidRequest, err,
							"tool call %q has arguments that are not valid JSON", tc.ID)
					}
				}
				blocks = append(blocks, sdk.NewToolUseBlock(tc.ID, input, tc.Function.Name))
			}
			if len(blocks) > 0 {
				messages = append(messages, sdk.NewAssistantMessage(blocks...))
			}

		case canonical.RoleTool:
			// Tool-result shape differs structurally (06 §5): canonical uses a
			// dedicated `tool` role correlated by tool_call_id; Anthropic
			// expresses the same thing as a tool_result block inside a USER
			// turn. Absorbing this asymmetry is exactly what the adapter is for.
			if m.ToolCallID == "" {
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"a message with role %q must carry tool_call_id", canonical.RoleTool)
			}
			messages = append(messages, sdk.NewUserMessage(
				sdk.NewToolResultBlock(m.ToolCallID, m.Content.String(), false),
			))

		default:
			return nil, canonical.Newf(canonical.CodeInvalidRequest,
				"unknown message role %q", m.Role)
		}
	}

	if len(messages) == 0 {
		return nil, canonical.Newf(canonical.CodeInvalidRequest,
			"messages must contain at least one non-system message")
	}

	params.Messages = messages
	if len(systemBlocks) > 0 {
		params.System = systemBlocks
	}

	// Stop sequences, bounded by the provider's limit.
	if len(req.Stop) > 0 {
		stop := req.Stop
		if mc.MaxStopSequences > 0 && len(stop) > mc.MaxStopSequences {
			return nil, canonical.Newf(canonical.CodeInvalidRequest,
				"at most %d stop sequences are supported on %q, got %d",
				mc.MaxStopSequences, target.Model, len(stop))
		}
		params.StopSequences = stop
	}

	// Sampling parameters are NOT forwarded. The capability check above has
	// already rejected the request if the caller set them, so reaching here
	// with a non-nil Temperature is impossible; forwarding would 400 anyway.

	if len(req.Tools) > 0 {
		tools, err := translateTools(req.Tools)
		if err != nil {
			return nil, err
		}
		params.Tools = tools
	}
	if req.ToolChoice != nil {
		params.ToolChoice = translateToolChoice(*req.ToolChoice)
	}

	// The escape hatch (05 §5.1): namespaced, explicitly non-portable knobs,
	// applied only when the request lands on this provider.
	if raw, ok := req.ProviderOptions[ProviderName]; ok {
		if err := json.Unmarshal(raw, params); err != nil {
			return nil, canonical.Wrap(canonical.CodeInvalidRequest, err,
				"provider_options.%s is not a valid options object", ProviderName)
		}
	}

	return params, nil
}

// translateContent maps canonical content to Anthropic content blocks.
func translateContent(c canonical.Content) ([]sdk.ContentBlockParamUnion, error) {
	if c.IsText() {
		if c.Text == "" {
			return nil, nil
		}
		return []sdk.ContentBlockParamUnion{sdk.NewTextBlock(c.Text)}, nil
	}

	blocks := make([]sdk.ContentBlockParamUnion, 0, len(c.Parts))
	for _, p := range c.Parts {
		switch p.Type {
		case canonical.PartText:
			blocks = append(blocks, sdk.NewTextBlock(p.Text))

		case canonical.PartImage:
			if p.Source == nil {
				return nil, canonical.Newf(canonical.CodeInvalidRequest,
					"image content part requires a source")
			}
			switch p.Source.Kind {
			case canonical.SourceBase64:
				blocks = append(blocks, sdk.NewImageBlockBase64(p.Source.MediaType, p.Source.Data))
			case canonical.SourceURL:
				blocks = append(blocks, sdk.NewImageBlock(sdk.URLImageSourceParam{URL: p.Source.URL}))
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
	return blocks, nil
}

// translateTools maps canonical tool declarations to Anthropic's dialect
// (06 §5). The shapes differ: canonical nests under `function` with a
// `parameters` schema; Anthropic is flat with `input_schema`.
func translateTools(tools []canonical.Tool) ([]sdk.ToolUnionParam, error) {
	out := make([]sdk.ToolUnionParam, 0, len(tools))
	for _, t := range tools {
		schema := sdk.ToolInputSchemaParam{}
		if len(t.Function.Parameters) > 0 {
			var parsed struct {
				Properties any      `json:"properties"`
				Required   []string `json:"required"`
			}
			if err := json.Unmarshal(t.Function.Parameters, &parsed); err != nil {
				return nil, canonical.Wrap(canonical.CodeInvalidRequest, err,
					"tool %q has a parameters schema that is not valid JSON", t.Function.Name)
			}
			schema.Properties = parsed.Properties
			schema.Required = parsed.Required
		}

		tp := sdk.ToolParam{
			Name:        t.Function.Name,
			InputSchema: schema,
		}
		if t.Function.Description != "" {
			tp.Description = sdk.String(t.Function.Description)
		}
		out = append(out, sdk.ToolUnionParam{OfTool: &tp})
	}
	return out, nil
}

// translateToolChoice maps the canonical choice onto Anthropic's union.
func translateToolChoice(tc canonical.ToolChoice) sdk.ToolChoiceUnionParam {
	if tc.Name != "" {
		return sdk.ToolChoiceParamOfTool(tc.Name)
	}
	switch tc.Mode {
	case "none":
		return sdk.ToolChoiceUnionParam{OfNone: &sdk.ToolChoiceNoneParam{}}
	case "required":
		return sdk.ToolChoiceUnionParam{OfAny: &sdk.ToolChoiceAnyParam{}}
	default: // "auto" and the empty default
		return sdk.ToolChoiceUnionParam{OfAuto: &sdk.ToolChoiceAutoParam{}}
	}
}

// TranslateResponse maps an Anthropic message to canonical form
// (06 §4.1 translate_response).
//
// It must not fabricate fields the vendor did not provide, and must not guess
// silently.
func TranslateResponse(msg *sdk.Message, req *canonical.Request, target provider.Target) (*canonical.Response, error) {
	if msg == nil {
		return nil, canonical.Newf(canonical.CodeInternal, "provider returned an empty response")
	}

	var text string
	var toolCalls []canonical.ToolCall

	for _, block := range msg.Content {
		switch v := block.AsAny().(type) {
		case sdk.TextBlock:
			text += v.Text
		case sdk.ToolUseBlock:
			args := string(v.JSON.Input.Raw())
			if args == "" {
				args = "{}"
			}
			toolCalls = append(toolCalls, canonical.ToolCall{
				ID:   v.ID,
				Type: "function",
				Function: canonical.ToolCallFunction{
					Name:      v.Name,
					Arguments: args,
				},
			})
		default:
			// Thinking blocks and other model-internal block types are not part
			// of the canonical contract and are intentionally not surfaced.
		}
	}

	// Content is null when the model chose to call a tool instead of speaking
	// (05 §6.2), which is why it is a pointer.
	var content *string
	if text != "" || len(toolCalls) == 0 {
		content = &text
	}

	logical := req.Model.Logical
	if logical == "" {
		logical = target.Model
	}

	// ID is deliberately LEFT EMPTY. 05 §6.1 defines it as the gateway-issued
	// response id and ingress stamps the request id over whatever an adapter
	// writes, so a provider id here is dead weight that only looks authoritative.
	//
	// The provider's own message id is genuinely useful — it is what a support
	// ticket with the vendor is keyed on — but the canonical response has nowhere
	// to record it: 05 §6.4's gateway block has no field for an upstream id.
	// Rather than smuggle it into a field the contract assigns to the gateway, it
	// is dropped and the gap is recorded.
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
			FinishReason: TranslateFinishReason(msg.StopReason),
		}},
		Usage: ReportUsage(msg),
	}, nil
}

// TranslateFinishReason normalizes Anthropic's stop vocabulary into the closed
// canonical set (05 §6.2).
//
// This normalization is quietly essential: a caller that branches on
// finish_reason — for example, to detect truncation and continue — must not
// have to know which provider answered.
func TranslateFinishReason(sr sdk.StopReason) canonical.FinishReason {
	switch sr {
	case sdk.StopReasonEndTurn, sdk.StopReasonStopSequence:
		return canonical.FinishStop
	case sdk.StopReasonMaxTokens, sdk.StopReasonModelContextWindowExceeded:
		return canonical.FinishLength
	case sdk.StopReasonToolUse:
		return canonical.FinishToolCalls
	case sdk.StopReasonRefusal:
		// A safety-system stop maps to content_filter, which is a COMPLETE and
		// honest outcome, not an error (10 §2.5).
		return canonical.FinishContentFilter
	case sdk.StopReasonPauseTurn:
		// The turn was paused server-side and is resumable. Canonically this is
		// truncation: the caller got a complete-but-partial answer and the
		// stop reason must not claim natural completion.
		return canonical.FinishLength
	default:
		return canonical.FinishStop
	}
}

// ReportUsage extracts token counts and the billing basis
// (06 §4.1 report_usage, 15-cost-tracking §3).
//
// These are provider-REPORTED counts. An estimate must never be presented as
// provider-reported, which is why nothing here falls back to a local count.
func ReportUsage(msg *sdk.Message) canonical.Usage {
	if msg == nil {
		return canonical.Usage{}
	}
	in := int(msg.Usage.InputTokens)
	out := int(msg.Usage.OutputTokens)
	return canonical.Usage{
		PromptTokens:     in,
		CompletionTokens: out,
		TotalTokens:      in + out,
		CachedTokens:     int(msg.Usage.CacheReadInputTokens),
		// The whole record came from the provider's own usage block, so the
		// strongest provenance available applies (06 §5.6). Nothing here falls
		// back to a local count, which is what makes that claim safe.
		TokenSource: canonical.TokenSourceProvider,
	}
}

// ClassifyError maps any upstream failure into the canonical taxonomy
// (06 §4.1 classify_error, 05 §8.3).
//
// It classifies; it does not decide. Whether to retry, fail over, or trip the
// breaker is read off this classification by the shared reliability layer
// (06 §4.3).
//
// The upstream message is deliberately NOT propagated into the canonical
// error's user-visible Message: a provider error body can echo prompt content
// or, worse, a credential (14 §6, §7). The cause is wrapped for server-side
// logs only.
func ClassifyError(ctx context.Context, err error) *canonical.Error {
	if err == nil {
		return nil
	}

	// Context cancellation is not a provider fault. Distinguish a deadline
	// (the request ran out of time — canonical timeout) from a cancellation
	// (the client went away — nothing to report to a caller who has left).
	if ctxErr := ctx.Err(); ctxErr != nil {
		switch ctxErr {
		case context.DeadlineExceeded:
			return canonical.Wrap(canonical.CodeTimeout, err,
				"request deadline exceeded while calling the provider")
		case context.Canceled:
			return canonical.Wrap(canonical.CodeInternal, err,
				"request was cancelled")
		}
	}

	var apiErr *sdk.Error
	if !asAPIError(err, &apiErr) {
		// A transport failure — connection refused, DNS, TLS. The caller's
		// correct action is identical to a provider 5xx, so it maps to the
		// same code (05 §8.3 rule 1).
		return canonical.Wrap(canonical.CodeProviderUnavailable, err,
			"provider %q is unreachable", ProviderName)
	}

	status := apiErr.StatusCode
	ce := classifyStatus(status, err)
	ce.ProviderContext = &canonical.ProviderContext{
		Attempts: []canonical.AttemptError{{
			Provider:       ProviderName,
			ErrorClass:     errorClass(status),
			UpstreamStatus: status,
		}},
	}
	return ce
}

func classifyStatus(status int, cause error) *canonical.Error {
	switch {
	case status == 400, status == 404, status == 422:
		// Malformed or unsatisfiable request. Retrying unchanged fails again,
		// and it must NOT be failed over — that would burn spend on a request
		// no provider can serve (11-failover §4).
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
		return canonical.Wrap(canonical.CodeRateLimited, cause,
			"the provider rate-limited this request").WithRetryAfter(1000)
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
