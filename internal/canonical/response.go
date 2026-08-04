package canonical

import "encoding/json"

// FinishReason is the normalized stop reason (05 §6.2).
//
// This is a deliberately CLOSED enumeration: callers branch on it exhaustively,
// so adding a value is a breaking change (05 §9.2). Every provider's stop
// vocabulary maps into exactly these five, which is what lets a caller detect
// truncation without knowing who answered.
type FinishReason string

const (
	FinishStop          FinishReason = "stop"
	FinishLength        FinishReason = "length"
	FinishToolCalls     FinishReason = "tool_calls"
	FinishContentFilter FinishReason = "content_filter"
	FinishError         FinishReason = "error"
)

// Response is the canonical non-streaming chat-completion response (05 §6).
type Response struct {
	ID      string `json:"id"`
	Object  string `json:"object"` // always "chat.completion"
	Created int64  `json:"created"`

	// Model echoes the LOGICAL model requested, not the concrete backing model.
	// The caller asked for "chat-default" and that is what returns; the concrete
	// model appears in Gateway.ServedBy (05 §6.1).
	Model string `json:"model"`

	Choices []Choice    `json:"choices"`
	Usage   Usage       `json:"usage"`
	Gateway GatewayMeta `json:"gateway"`
}

// Choice is one generated completion.
type Choice struct {
	Index        int             `json:"index"`
	Message      ResponseMessage `json:"message"`
	FinishReason FinishReason    `json:"finish_reason"`
}

// ResponseMessage is the assistant turn. Content is nil when the model chose to
// call a tool instead of speaking, which is why it is a pointer.
type ResponseMessage struct {
	Role      Role       `json:"role"`
	Content   *string    `json:"content"`
	ToolCalls []ToolCall `json:"tool_calls,omitempty"`
}

// ToolCall is a model-proposed tool invocation (05 §6.2).
type ToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"` // "function"
	Function ToolCallFunction `json:"function"`
}

// ToolCallFunction carries the call name and its arguments. Arguments is a JSON
// *string* (the model's proposed call), not a parsed object — it is correlated
// back on the next turn by a tool message carrying the matching ToolCallID.
type ToolCallFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Usage carries token counts and estimated cost (05 §6.3).
//
// Cost is surfaced in the response, not only in backend telemetry, because a
// caller often needs it at request time — to enforce a per-tenant budget, or to
// decide whether to make a follow-up call.
type Usage struct {
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
	CachedTokens     int `json:"cached_tokens"`

	// ReasoningTokens are billed tokens the caller never sees in the content
	// (06 §5.6). Reasoning models charge for hidden deliberation, so a response
	// whose completion is 200 tokens can be billed for 2,000.
	//
	// It is a POINTER because absent and zero are different facts: a model that
	// does not bill reasoning separately reports nothing, while a reasoning
	// model that happened to deliberate briefly reports zero. Collapsing them
	// would make "does this provider bill hidden tokens?" unanswerable from the
	// data, and that is precisely the question a surprising invoice raises.
	//
	// It is NOT folded into CompletionTokens. A caller comparing completion
	// length across providers is asking about output they received; a caller
	// reconciling cost is asking about tokens they were billed for. One field
	// answering both questions would answer neither honestly.
	ReasoningTokens *int `json:"reasoning_tokens,omitempty"`

	// TokenSource records WHERE these counts came from (06 §5.6).
	//
	// 06 is explicit that token accounting "is where the abstraction is most
	// tempted to lie, and it must not... The canonical usage record's job is to
	// be honest about provenance: it records whether the numbers came from the
	// provider or were estimated by the gateway."
	//
	// Without it, a gateway-side estimate and a provider-reported count are
	// indistinguishable on the wire, and every downstream consumer — the
	// caller's own dashboard, an invoice reconciliation, the estimation-error
	// metric — silently treats a guess as a measurement. That is the one error
	// that makes a cost system worse than no cost system, because it is
	// confidently wrong rather than obviously absent.
	TokenSource TokenSource `json:"token_source,omitempty"`

	EstimatedCost *Cost `json:"estimated_cost,omitempty"`
}

// TokenSource is the provenance of a usage record's counts (06 §5.6).
//
// The values are ordered by strength, and the rule when they mix is to report
// the WEAKEST one: a record whose input came from the provider and whose output
// the gateway tallied is `gateway_counted`, never `provider_reported`.
// Over-claiming provenance on a mixed record is what would let the estimation-
// error metric report its own bug as a provider discrepancy.
type TokenSource string

const (
	// TokenSourceProvider means the provider reported these counts. The
	// strongest claim available, and still not the invoice.
	TokenSourceProvider TokenSource = "provider_reported"

	// TokenSourceGateway means the gateway counted them itself — a streamed
	// response tallied chunk by chunk when the provider sent no usage event.
	TokenSourceGateway TokenSource = "gateway_counted"

	// TokenSourceEstimated means no count was ever observed and these are the
	// pre-call estimate. A caller must not reconcile against this figure, and
	// labelling it plainly is how they know not to.
	TokenSourceEstimated TokenSource = "estimated"
)

// Cost is marked as an estimate on purpose: pricing snapshots and provider
// rounding mean the gateway's figure is authoritative-enough for attribution
// but is not the vendor invoice (05 §6.3).
type Cost struct {
	Currency   string `json:"currency"`
	Amount     string `json:"amount"`
	IsEstimate bool   `json:"is_estimate"`
}

// GatewayMeta exposes what the gateway did (05 §6.4).
//
// This block is for OBSERVATION, NOT FOR LOGIC (05 §6.5). A caller may log it,
// chart it, alert on it, and cite RequestID in a support ticket. A caller must
// not branch application logic on ServedBy.Provider — that re-couples them to a
// provider through the back door, and nothing in the contract's stability
// guarantees covers such a dependency.
type GatewayMeta struct {
	RequestID string           `json:"request_id"`
	ServedBy  *ServedBy        `json:"served_by,omitempty"`
	Cache     CacheOutcome     `json:"cache"`
	Attempts  []Attempt        `json:"attempts,omitempty"`
	Failover  *FailoverInfo    `json:"failover,omitempty"`
	Routing   *RoutingInfo     `json:"routing,omitempty"`
	LatencyMS LatencyBreakdown `json:"latency_ms"`

	// Degradations records every fail-open / last-known-good / best-effort path
	// taken while serving this request (04 §3, §9). Surfacing it turns the
	// degradation ladder from a design concept into a per-request observable.
	Degradations []Degradation `json:"degradations,omitempty"`
}

// ServedBy names the concrete backing that produced the result.
type ServedBy struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Region   string `json:"region,omitempty"`
}

// CacheOutcome reports the cache stage's decision (07-cache-design).
type CacheOutcome struct {
	Outcome    string   `json:"outcome"`              // hit | miss | bypass
	Type       *string  `json:"type"`                 // exact | semantic | null
	Similarity *float64 `json:"similarity,omitempty"` // present on a semantic hit
	AgeSeconds *int     `json:"age_seconds,omitempty"`
}

// Attempt is one upstream try. Length > 1 means failover occurred (11-failover §10).
type Attempt struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`

	// Region records where this attempt was served from. It is not decoration:
	// data residency is enforced via routing (14 §7), so which region actually
	// answered is the auditable fact that enforcement rests on — and with
	// cross-region failover (11 §9) it can differ per attempt.
	Region string `json:"region,omitempty"`

	Outcome    string `json:"outcome"` // success | failed
	ErrorClass string `json:"error_class,omitempty"`
	LatencyMS  int64  `json:"latency_ms"`
	Retry      int    `json:"retry,omitempty"`
}

// FailoverInfo is present when Attempts shows a switch.
type FailoverInfo struct {
	Occurred bool   `json:"occurred"`
	Reason   string `json:"reason,omitempty"`
	From     string `json:"from,omitempty"`
	To       string `json:"to,omitempty"`
}

// RoutingInfo records how the logical target resolved (08-routing-engine §10).
type RoutingInfo struct {
	Target   string `json:"target"`
	Decision string `json:"decision"`

	// PolicyID, PolicyVersion, and Reason let a caller see WHY their request
	// was routed as it was "without access to gateway internals" (08 §10).
	//
	// They were previously packed into Decision as a rendered string, which was
	// legible but not queryable — a caller charting routing behaviour had to
	// parse prose. Widening the type is an additive contract change: all three
	// are omitempty, so a deployment with no routing policy emits exactly the
	// bytes it emitted before.
	PolicyID      string `json:"policy_id,omitempty"`
	PolicyVersion int64  `json:"policy_version,omitempty"`
	Reason        string `json:"reason,omitempty"`

	SeedHonored *bool `json:"seed_honored,omitempty"`
}

// LatencyBreakdown makes the gateway's own overhead visible on purpose: the
// added-latency budget is only enforceable if it is measured (05 §6.4).
// Gateway overhead is Total − Upstream.
type LatencyBreakdown struct {
	Total       int64 `json:"total"`
	Upstream    int64 `json:"upstream"`
	CacheLookup int64 `json:"cache_lookup,omitempty"`
	Queueing    int64 `json:"queueing,omitempty"`
}

// Degradation is one recorded fallback path (04 §9).
type Degradation struct {
	Stage  string `json:"stage"`
	Kind   string `json:"kind"`
	Reason string `json:"reason,omitempty"`
}

// ModelsResponse is the body of GET /v1/models (05 §4.3).
type ModelsResponse struct {
	Object string      `json:"object"`
	Data   []ModelInfo `json:"data"`
}

// ModelInfo describes one logical model the caller may target. It advertises
// capabilities so a caller can discover what is available without trial and
// error, and carries deprecation signals in band (05 §9.3).
type ModelInfo struct {
	ID           string       `json:"id"`
	Object       string       `json:"object"`
	Capabilities []Capability `json:"capabilities"`
	MaxContext   int          `json:"max_context,omitempty"`
	MaxOutput    int          `json:"max_output_tokens,omitempty"`
	Status       string       `json:"status,omitempty"`      // active | deprecated
	SunsetDate   string       `json:"sunset_date,omitempty"` // RFC 3339 date
	Description  string       `json:"description,omitempty"`
}

// HealthResponse is the body of /health and /health/ready (05 §4.4).
type HealthResponse struct {
	Status       string            `json:"status"` // ok | degraded | unavailable
	Version      string            `json:"version,omitempty"`
	Checks       map[string]string `json:"checks,omitempty"`
	Degradations []Degradation     `json:"degradations,omitempty"`
}

// RawJSON is a helper for embedding pre-serialized provider payloads in debug
// fields without re-encoding them.
type RawJSON = json.RawMessage
