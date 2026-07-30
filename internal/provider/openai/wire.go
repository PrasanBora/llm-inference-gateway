package openai

import (
	"encoding/json"
	"fmt"
)

// The Chat Completions wire types.
//
// These are the vendor types of 06-provider-abstraction §4.2 and every one of
// them is UNEXPORTED, which is the mechanical form of "a vendor type never
// escapes the adapter": a caller in another package cannot name one, so it
// cannot accidentally depend on one. The translate functions are the only bridge
// between these and the canonical model.
//
// They are hand-written rather than taken from a vendor SDK. That is a deliberate
// cost: it means this file must be maintained against the provider's API
// (06 §9), and in exchange the adapter has no hidden retry policy, no hidden
// timeout, and no dependency whose own version churn can change gateway
// behavior without a gateway change.

type chatRequest struct {
	Model    string        `json:"model"`
	Messages []chatMessage `json:"messages"`

	// Pointers throughout: a caller's explicit temperature=0 is meaningful and
	// must not be confused with absent (05 §5.1).
	MaxCompletionTokens *int     `json:"max_completion_tokens,omitempty"`
	Temperature         *float64 `json:"temperature,omitempty"`
	TopP                *float64 `json:"top_p,omitempty"`
	FrequencyPenalty    *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty     *float64 `json:"presence_penalty,omitempty"`
	Seed                *int64   `json:"seed,omitempty"`

	Stop           []string        `json:"stop,omitempty"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`

	Tools      []tool `json:"tools,omitempty"`
	ToolChoice any    `json:"tool_choice,omitempty"`

	Stream        bool           `json:"stream,omitempty"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`

	User string `json:"user,omitempty"`

	// extra carries the provider_options escape hatch. It is merged at the JSON
	// layer by MarshalJSON rather than being a typed field, so a knob this
	// adapter has never heard of still reaches the provider (05 §5.1, 06 §10.3).
	extra map[string]json.RawMessage
}

// MarshalJSON serializes the typed request and overlays the escape hatch.
//
// The overlay is last-writer-wins on purpose: a caller who has opted out of
// portability to set a raw parameter has also accepted responsibility for it,
// and silently refusing to let them override a translated field would make the
// escape hatch useless for the one case it exists for.
func (r chatRequest) MarshalJSON() ([]byte, error) {
	type plain chatRequest
	body, err := json.Marshal(plain(r))
	if err != nil {
		return nil, fmt.Errorf("encode request: %w", err)
	}
	if len(r.extra) == 0 {
		return body, nil
	}

	var merged map[string]json.RawMessage
	if err := json.Unmarshal(body, &merged); err != nil {
		return nil, fmt.Errorf("re-decode request for escape-hatch merge: %w", err)
	}
	for k, v := range r.extra {
		merged[k] = v
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return nil, fmt.Errorf("encode request with provider options: %w", err)
	}
	return out, nil
}

type chatMessage struct {
	Role string `json:"role"`

	// Content is a bare string for text, a part array for multimodal, and absent
	// on an assistant turn that only requested tools.
	Content any `json:"content,omitempty"`

	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

// imageURL carries both a real URL and inline bytes: inline media is encoded as
// a data: URL rather than a structured source object, which is this provider's
// own convention and nothing the canonical model should know (06 §5.7).
type imageURL struct {
	URL string `json:"url"`
}

type tool struct {
	Type     string       `json:"type"`
	Function toolFunction `json:"function"`
}

type toolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type namedToolChoice struct {
	Type     string    `json:"type"`
	Function namedTool `json:"function"`
}

type namedTool struct {
	Name string `json:"name"`
}

type toolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function toolCallFunction `json:"function"`
}

type toolCallFunction struct {
	Name string `json:"name"`
	// Arguments is a JSON string on this wire, not an object.
	Arguments string `json:"arguments"`
}

type responseFormat struct {
	Type       string            `json:"type"`
	JSONSchema *jsonSchemaFormat `json:"json_schema,omitempty"`
}

type jsonSchemaFormat struct {
	Name   string          `json:"name"`
	Schema json.RawMessage `json:"schema"`
	Strict bool            `json:"strict"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatResponse struct {
	ID      string       `json:"id"`
	Object  string       `json:"object"`
	Created int64        `json:"created"`
	Model   string       `json:"model"`
	Choices []chatChoice `json:"choices"`
	Usage   *usage       `json:"usage"`
}

type chatChoice struct {
	Index        int            `json:"index"`
	Message      chatMessageOut `json:"message"`
	FinishReason string         `json:"finish_reason"`
}

type chatMessageOut struct {
	Role      string     `json:"role"`
	Content   *string    `json:"content"`
	ToolCalls []toolCall `json:"tool_calls"`
	// Refusal is a safety surface distinct from finish_reason: the content is
	// nulled and the explanation lands here instead (06 §5.5).
	Refusal *string `json:"refusal"`
}

type usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`

	PromptTokensDetails *struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`

	CompletionTokensDetails *struct {
		ReasoningTokens int `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

// streamChunk is one frame of the streaming response. Note that `choices` is
// EMPTY on the final usage-carrying chunk, so an adapter that indexes choices[0]
// unconditionally panics on a perfectly normal stream.
type streamChunk struct {
	ID      string              `json:"id"`
	Object  string              `json:"object"`
	Model   string              `json:"model"`
	Choices []streamChunkChoice `json:"choices"`
	Usage   *usage              `json:"usage"`
}

type streamChunkChoice struct {
	Index        int         `json:"index"`
	Delta        streamDelta `json:"delta"`
	FinishReason *string     `json:"finish_reason"`
}

type streamDelta struct {
	Role      string           `json:"role"`
	Content   *string          `json:"content"`
	Refusal   *string          `json:"refusal"`
	ToolCalls []streamToolCall `json:"tool_calls"`
}

// streamToolCall is a tool-call fragment. Index — not id — is what correlates
// fragments to a call, because id and name arrive only on the first fragment.
type streamToolCall struct {
	Index    int    `json:"index"`
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type errorEnvelope struct {
	Error struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    string `json:"code"`
	} `json:"error"`
}
