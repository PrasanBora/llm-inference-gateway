package gemini

import (
	"encoding/json"
	"fmt"
)

// The generateContent wire types.
//
// These are the vendor types of 06-provider-abstraction §4.2 and every one of
// them is UNEXPORTED, which is the mechanical form of "a vendor type never
// escapes the adapter". The translate functions are the only bridge between
// these and the canonical model.
//
// Read this file next to the canonical request in internal/canonical and the
// distance between them is the point: there is no `messages` array, no system
// role, no tool-call id, arguments are an object rather than a string, and the
// stop reason is an upper-case enum. Every one of those is a place a naive
// gateway either leaks or breaks (06 §5).

type generateRequest struct {
	Contents []content `json:"contents"`

	// SystemInstruction is a whole separate object rather than a turn in the
	// conversation, and it carries no role.
	SystemInstruction *content `json:"systemInstruction,omitempty"`

	// Tools is a LIST of declaration groups, not a list of tools. All tools go
	// in one group's functionDeclarations.
	Tools      []toolGroup `json:"tools,omitempty"`
	ToolConfig *toolConfig `json:"toolConfig,omitempty"`

	// GenerationConfig nests every sampling and stopping parameter, which the
	// other two wire formats keep at the top level.
	GenerationConfig *generationConfig `json:"generationConfig,omitempty"`

	// extra carries the provider_options escape hatch, merged at the JSON layer
	// by MarshalJSON so a knob this adapter has never heard of still reaches the
	// provider (05 §5.1, 06 §10.3).
	extra map[string]json.RawMessage
}

// MarshalJSON serializes the typed request and overlays the escape hatch.
//
// The overlay is last-writer-wins on purpose: a caller who has opted out of
// portability to set a raw parameter has also accepted responsibility for it.
func (r generateRequest) MarshalJSON() ([]byte, error) {
	type plain generateRequest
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

type content struct {
	// Role is "user" or "model". There is no system role, and no assistant —
	// both canonical names have to be renamed on the way out.
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

// part is a union in a language without unions: exactly one field is set, and
// which one determines what the part means.
type part struct {
	Text             string            `json:"text,omitempty"`
	InlineData       *blob             `json:"inlineData,omitempty"`
	FunctionCall     *functionCall     `json:"functionCall,omitempty"`
	FunctionResponse *functionResponse `json:"functionResponse,omitempty"`
}

type blob struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type functionCall struct {
	Name string `json:"name"`
	// Args is a parsed OBJECT here, where the canonical model and one other
	// provider carry a JSON string (05 §6.2, 06 §5.2b).
	Args json.RawMessage `json:"args,omitempty"`
}

// functionResponse is keyed by function NAME, not by a call id — there is no
// call id anywhere in this protocol. Re-deriving the name is the hardest part of
// the multi-turn tool loop on this provider (06 §5.2c).
type functionResponse struct {
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type toolGroup struct {
	FunctionDeclarations []functionDeclaration `json:"functionDeclarations"`
}

type functionDeclaration struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type toolConfig struct {
	FunctionCallingConfig functionCallingConfig `json:"functionCallingConfig"`
}

type functionCallingConfig struct {
	// Mode is AUTO / NONE / ANY — upper case, and "ANY" rather than "required".
	Mode                 string   `json:"mode"`
	AllowedFunctionNames []string `json:"allowedFunctionNames,omitempty"`
}

type generationConfig struct {
	MaxOutputTokens *int     `json:"maxOutputTokens,omitempty"`
	Temperature     *float64 `json:"temperature,omitempty"`
	TopP            *float64 `json:"topP,omitempty"`
	StopSequences   []string `json:"stopSequences,omitempty"`

	// Structured output is a MIME type plus an optional schema, not a mode enum.
	ResponseMimeType string          `json:"responseMimeType,omitempty"`
	ResponseSchema   json.RawMessage `json:"responseSchema,omitempty"`
}

// isZero reports whether the caller set nothing, so the adapter can omit the
// object entirely rather than sending an empty one.
func (g *generationConfig) isZero() bool {
	return g.MaxOutputTokens == nil && g.Temperature == nil && g.TopP == nil &&
		len(g.StopSequences) == 0 && g.ResponseMimeType == "" && len(g.ResponseSchema) == 0
}

type generateResponse struct {
	Candidates []candidate `json:"candidates"`

	// PromptFeedback carries a PRE-generation safety block, delivered with HTTP
	// 200 and no candidates — a failure that does not look like one (06 §7.2).
	PromptFeedback *promptFeedback `json:"promptFeedback"`

	UsageMetadata *usageMetadata `json:"usageMetadata"`
	ModelVersion  string         `json:"modelVersion"`
	ResponseID    string         `json:"responseId"`
}

type candidate struct {
	Index   int      `json:"index"`
	Content *content `json:"content"`
	// FinishReason is "STOP" even when the model emitted a function call, so
	// canonical tool_calls must be derived from the parts (06 §5.4).
	FinishReason  string         `json:"finishReason"`
	SafetyRatings []safetyRating `json:"safetyRatings"`
}

type promptFeedback struct {
	BlockReason   string         `json:"blockReason"`
	SafetyRatings []safetyRating `json:"safetyRatings"`
}

type safetyRating struct {
	Category    string `json:"category"`
	Probability string `json:"probability"`
}

type usageMetadata struct {
	PromptTokenCount        int `json:"promptTokenCount"`
	CandidatesTokenCount    int `json:"candidatesTokenCount"`
	CachedContentTokenCount int `json:"cachedContentTokenCount"`
	// ThoughtsTokenCount is billed but never delivered, and is NOT included in
	// CandidatesTokenCount — see ReportUsage for why that matters to the bill.
	ThoughtsTokenCount int `json:"thoughtsTokenCount"`
	TotalTokenCount    int `json:"totalTokenCount"`
}

type errorEnvelope struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}
