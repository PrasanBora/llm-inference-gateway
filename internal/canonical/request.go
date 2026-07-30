// Package canonical defines the provider-neutral request, response, error, and
// stream types that form the gateway's internal spine.
//
// Per 06-provider-abstraction §4.2, the invariant these types enforce is
// mechanical: nothing in this package may name a vendor or carry a vendor field.
// Provider-specific knowledge lives behind the adapter interface and never
// escapes it. A provider name appearing outside an adapter is a defect
// regardless of behavior, because it is a future migration break.
package canonical

import (
	"encoding/json"
	"fmt"
)

// Role is the provider-neutral superset of message roles (05 §5.2).
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// Request is the canonical chat-completion request (05 §5).
//
// Every field is provider-neutral by construction. The same Request, unchanged,
// must be servable by any adapter that declares the required capabilities.
type Request struct {
	// Model is the routing target: a logical model id, or a capability-based
	// selector. Never a raw vendor model name.
	Model Target `json:"model"`

	// Messages is the ordered conversation.
	Messages []Message `json:"messages"`

	// Generation parameters. Pointers distinguish "unset" from "explicitly
	// zero" — temperature=0 is meaningful and must not be confused with absent.
	MaxTokens        *int     `json:"max_tokens,omitempty"`
	Temperature      *float64 `json:"temperature,omitempty"`
	TopP             *float64 `json:"top_p,omitempty"`
	Stop             []string `json:"stop,omitempty"`
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty"`
	Seed             *int64   `json:"seed,omitempty"`

	ResponseFormat *ResponseFormat `json:"response_format,omitempty"`

	Tools      []Tool      `json:"tools,omitempty"`
	ToolChoice *ToolChoice `json:"tool_choice,omitempty"`

	// Stream selects SSE delivery (05 §7). Fixed at ingress, honored end to end.
	Stream bool `json:"stream,omitempty"`

	Routing *RoutingHints `json:"routing,omitempty"`
	Cache   *CacheControl `json:"cache,omitempty"`

	// Metadata refines attribution; it can never claim a different principal
	// than the API key grants (05 §3).
	Metadata map[string]string `json:"metadata,omitempty"`
	User     string            `json:"user,omitempty"`

	// ProviderOptions is the namespaced escape hatch (05 §5.1). Applied only if
	// the request lands on the named provider; ignored otherwise. Using it is a
	// documented decision to couple to a provider.
	ProviderOptions map[string]json.RawMessage `json:"provider_options,omitempty"`
}

// Target is the routing target: either a logical model id or a capability
// selector. It marshals as a bare string in the common case so the wire format
// stays `"model": "chat-default"`.
type Target struct {
	// Logical is the logical model id, e.g. "chat-default". Empty when Select
	// is used.
	Logical string

	// Select is the capability-based selector, e.g.
	// {"requires": ["tool_calling"], "optimize": "cost", "min_context": 128000}.
	Select *Selector
}

// Selector resolves at request time to the cheapest/fastest concrete model
// satisfying its constraints (05 §5.1, 08-routing-engine).
type Selector struct {
	Requires   []Capability `json:"requires,omitempty"`
	Optimize   string       `json:"optimize,omitempty"` // "cost" | "latency" | "quality"
	MinContext int          `json:"min_context,omitempty"`
}

func (t Target) MarshalJSON() ([]byte, error) {
	if t.Select != nil {
		return json.Marshal(struct {
			Select *Selector `json:"select"`
		}{Select: t.Select})
	}
	return json.Marshal(t.Logical)
}

func (t *Target) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		t.Logical = s
		t.Select = nil
		return nil
	}
	var obj struct {
		Select *Selector `json:"select"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return fmt.Errorf("model must be a logical model id or a selector object: %w", err)
	}
	if obj.Select == nil {
		return fmt.Errorf("model object must contain a \"select\" field")
	}
	t.Select = obj.Select
	t.Logical = ""
	return nil
}

// IsZero reports whether no target was supplied at all.
func (t Target) IsZero() bool { return t.Logical == "" && t.Select == nil }

// Message is one turn of the conversation (05 §5.2).
//
// The system prompt is modeled as a role even for providers that carry it as a
// separate top-level field; lifting it out is the adapter's job, so the caller
// sees one uniform shape.
type Message struct {
	Role    Role    `json:"role"`
	Content Content `json:"content"`

	// ToolCallID correlates a tool result back to the call that requested it.
	// Present only on Role == RoleTool.
	ToolCallID string `json:"tool_call_id,omitempty"`

	// ToolCalls is present on an assistant message that requested tool calls.
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

// Content is a message body: either plain text or an ordered list of typed
// parts (05 §5.4). It round-trips as a bare string when it is text-only, so
// the common case stays readable on the wire.
type Content struct {
	Text  string
	Parts []ContentPart
}

// TextContent builds a text-only Content.
func TextContent(s string) Content { return Content{Text: s} }

// IsText reports whether the content is plain text with no typed parts.
func (c Content) IsText() bool { return len(c.Parts) == 0 }

// String returns the concatenated text of the content, ignoring non-text parts.
// Used for length estimation and logging, never for provider translation.
func (c Content) String() string {
	if c.IsText() {
		return c.Text
	}
	var out []byte
	for _, p := range c.Parts {
		if p.Type == PartText {
			out = append(out, p.Text...)
		}
	}
	return string(out)
}

func (c Content) MarshalJSON() ([]byte, error) {
	if c.IsText() {
		return json.Marshal(c.Text)
	}
	return json.Marshal(c.Parts)
}

func (c *Content) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		c.Text = s
		c.Parts = nil
		return nil
	}
	var parts []ContentPart
	if err := json.Unmarshal(b, &parts); err != nil {
		return fmt.Errorf("content must be a string or an array of content parts: %w", err)
	}
	c.Parts = parts
	c.Text = ""
	return nil
}

// PartType enumerates the content-part kinds (05 §5.4).
type PartType string

const (
	PartText  PartType = "text"
	PartImage PartType = "image"
	PartAudio PartType = "audio"
	PartFile  PartType = "file"
)

// ContentPart is one typed element of a multimodal message.
type ContentPart struct {
	Type   PartType     `json:"type"`
	Text   string       `json:"text,omitempty"`
	Source *MediaSource `json:"source,omitempty"`
}

// SourceKind distinguishes a fetchable reference from inline bytes.
type SourceKind string

const (
	SourceURL    SourceKind = "url"
	SourceBase64 SourceKind = "base64"
)

// MediaSource carries media as a reference or as inline data — never assumed to
// have been uploaded out of band (05 §5.4).
//
// A URL source is fetched by the gateway or the provider; that fetch must be
// SSRF-safe (14-security §9, threat T).
type MediaSource struct {
	Kind      SourceKind `json:"kind"`
	URL       string     `json:"url,omitempty"`
	MediaType string     `json:"media_type,omitempty"`
	Data      string     `json:"data,omitempty"`
}

// ResponseFormat selects text, JSON, or schema-constrained output (05 §5.1).
// JSON and structured modes require the corresponding capability.
type ResponseFormat struct {
	Type   string          `json:"type"` // "text" | "json_object" | "json_schema"
	Schema json.RawMessage `json:"schema,omitempty"`
}

// Tool is a provider-neutral tool declaration (05 §5.3). Parameters are JSON
// Schema, the de facto neutral ground every major provider accepts in some form.
type Tool struct {
	Type     string       `json:"type"` // always "function" today
	Function ToolFunction `json:"function"`
}

// ToolFunction describes a callable tool.
type ToolFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

// ToolChoice controls whether and which tool the model must call. It is a
// string mode ("auto"/"none"/"required") or an object naming a specific tool.
type ToolChoice struct {
	Mode string // "auto" | "none" | "required" | "" when Name is set
	Name string // specific tool name, when the caller pinned one
}

func (tc ToolChoice) MarshalJSON() ([]byte, error) {
	if tc.Name != "" {
		return json.Marshal(struct {
			Type     string `json:"type"`
			Function struct {
				Name string `json:"name"`
			} `json:"function"`
		}{
			Type: "function",
			Function: struct {
				Name string `json:"name"`
			}{Name: tc.Name},
		})
	}
	return json.Marshal(tc.Mode)
}

func (tc *ToolChoice) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		tc.Mode = s
		tc.Name = ""
		return nil
	}
	var obj struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(b, &obj); err != nil {
		return fmt.Errorf("tool_choice must be a mode string or a tool object: %w", err)
	}
	tc.Name = obj.Function.Name
	tc.Mode = ""
	return nil
}

// RoutingHints bias but do not bypass policy (05 §5.1, 08-routing-engine §4).
// The precedence rule is "stronger preference, never weaker guarantee".
type RoutingHints struct {
	Prefer       []string `json:"prefer,omitempty"`
	Exclude      []string `json:"exclude,omitempty"`
	MaxLatencyMS int      `json:"max_latency_ms,omitempty"`
	Optimize     string   `json:"optimize,omitempty"`
}

// CacheControl carries per-request cache directives (05 §5.1, 07-cache-design §6).
type CacheControl struct {
	Mode                  string   `json:"mode,omitempty"` // allow | deny | readonly | refresh
	TTLSeconds            int      `json:"ttl_seconds,omitempty"`
	MaxSimilarityDistance *float64 `json:"max_similarity_distance,omitempty"`
}
