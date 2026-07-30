package canonical

// The canonical stream contract (10-streaming §2, 05-api-specification §7).
//
// Exactly six event types. Every provider's differing stream shape normalizes
// into these; nothing provider-specific leaks upward. A well-formed stream is:
// one `open`, then any interleaving of `delta` / `tool_call.delta` / `usage`,
// then EXACTLY ONE terminal event — `done` or `error`, never both, never
// neither (10 §2.2).
type EventType string

const (
	EventOpen          EventType = "open"
	EventDelta         EventType = "delta"
	EventToolCallDelta EventType = "tool_call.delta"
	EventUsage         EventType = "usage"
	EventDone          EventType = "done"
	EventError         EventType = "error"
)

// FinishCancelled is an accounting-only finish reason (10 §2.4).
//
// It is deliberately NOT part of the FinishReason enumeration in response.go:
// that set is the closed vocabulary a *caller* branches on, and a caller never
// observes this value — by definition they have disconnected. It exists so the
// metering path can settle a cancelled stream distinctly from a completed one
// (10 §6, 15-cost-tracking §3): cancellation does not make already-generated
// tokens free, and conflating it with `stop` would misreport why spend stopped.
const FinishCancelled = "cancelled"

// OpenEvent is emitted exactly once, before any content.
type OpenEvent struct {
	ID     string `json:"id"`
	Object string `json:"object"` // "stream.open"
	Model  string `json:"model"`  // the model routing actually selected
	// Provider is informational; callers must not branch on it (05 §6.5).
	Provider string `json:"provider,omitempty"`
	Created  int64  `json:"created"`
}

// DeltaEvent carries an incremental unit of assistant content.
//
// Deltas are additive and never retracted (10 §2.4, content monotonicity).
// Once a delta is on the wire it is a promise — which is exactly why mid-stream
// failover is unsafe (10 §7).
type DeltaEvent struct {
	ID     string       `json:"id"`
	Object string       `json:"object"` // "stream.delta"
	Index  int          `json:"index"`
	Delta  DeltaContent `json:"delta"`
	Seq    int64        `json:"seq"`
}

// DeltaContent is one incremental content part.
type DeltaContent struct {
	Type string `json:"type"` // "text" today; typed parts for multimodal
	Text string `json:"text,omitempty"`
}

// ToolCallDeltaEvent carries an incremental fragment of a tool call. The id and
// name arrive once, on the first delta for that call; arguments stream as
// incremental fragments of the arguments JSON *text* and concatenate to valid
// JSON by the time the terminal event arrives (05 §7.2).
type ToolCallDeltaEvent struct {
	ID       string            `json:"id"`
	Object   string            `json:"object"` // "stream.tool_call.delta"
	Index    int               `json:"index"`
	ToolCall ToolCallDeltaBody `json:"tool_call"`
	Seq      int64             `json:"seq"`
}

// ToolCallDeltaBody is the incremental tool-call payload.
type ToolCallDeltaBody struct {
	ID             string `json:"id,omitempty"`   // first delta only
	Name           string `json:"name,omitempty"` // first delta only
	ArgumentsDelta string `json:"arguments_delta,omitempty"`
}

// UsageEvent is a cumulative accounting snapshot. Intermediate usage events are
// best-effort progress; the usage inside `done` is authoritative and is what
// billing settles against (10 §2.4, §6).
//
// Emitting these lets a caller enforce a live budget ceiling mid-stream — e.g.
// cancel once a per-request cost threshold is crossed — rather than discovering
// the overrun only after paying for it (05 §7.3).
type UsageEvent struct {
	ID     string `json:"id"`
	Object string `json:"object"` // "stream.usage"
	Usage  Usage  `json:"usage"`
	// Estimated is true when the gateway is counting locally because the
	// provider has not reported yet. Never present an estimate as
	// provider-reported (06 §4.1).
	Estimated bool  `json:"estimated"`
	Seq       int64 `json:"seq"`
}

// DoneEvent is the clean terminal event.
//
// `done` means the answer is complete and correct as far as the provider is
// concerned. FinishReason explains why it stopped — and `length` and
// `content_filter` are complete, honest outcomes, not errors (10 §2.5).
type DoneEvent struct {
	ID           string       `json:"id"`
	Object       string       `json:"object"` // "stream.done"
	FinishReason FinishReason `json:"finish_reason"`
	Usage        Usage        `json:"usage"` // AUTHORITATIVE final accounting
	Gateway      *GatewayMeta `json:"gateway,omitempty"`
	Seq          int64        `json:"seq"`
}

// ErrorEvent is the failure terminal event.
//
// `error` means the stream did not complete and any content already delivered
// should be treated as partial. DeliveredContent is the load-bearing flag: it
// tells the caller whether this is a clean failure (nothing shown yet — safe to
// retry the whole request) or a dirty one (a partial answer is already on
// screen — see 10 §7).
type ErrorEvent struct {
	ID     string          `json:"id"`
	Object string          `json:"object"` // "stream.error"
	Error  StreamErrorBody `json:"error"`
	Seq    int64           `json:"seq"`
}

// StreamErrorBody is the in-stream error payload.
type StreamErrorBody struct {
	Type    Code   `json:"type"` // canonical taxonomy (05 §8.2)
	Code    string `json:"code,omitempty"`
	Message string `json:"message"`
	// Retryable is almost always false for a mid-stream error (10 §7): once
	// content has been delivered, a transparent retry would duplicate or splice
	// two different generations into one incoherent answer.
	Retryable        bool  `json:"retryable"`
	DeliveredContent bool  `json:"delivered_content"`
	Usage            Usage `json:"usage"`
}
