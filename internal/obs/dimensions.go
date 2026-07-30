package obs

import (
	"go.opentelemetry.io/otel/attribute"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// The canonical telemetry dimension vocabulary (13-observability §3.1).
//
// One shared vocabulary across all three pillars is what makes the org-wide view
// JOINABLE: a metric, a span, and a log line describing the same request agree
// on what they call the team, the model, and the outcome. Spelling these as
// constants rather than inline strings is not tidiness — a typo in a label name
// silently forks a time series, and the fork is invisible until a dashboard
// shows half the traffic.
const (
	DimTeam        = "principal.team"
	DimProduct     = "principal.product"
	DimEnvironment = "principal.environment"
	DimAPIKeyID    = "principal.api_key_id"

	DimModelLogical  = "model.logical"
	DimProvider      = "provider.name"
	DimProviderModel = "provider.model"

	DimCacheOutcome = "cache.outcome"

	DimRoutingStrategy = "routing.strategy"
	DimRoutingReason   = "routing.decision_reason"

	DimAttemptNumber = "attempt.number"
	DimIsFailover    = "attempt.is_failover"
	DimCircuitState  = "circuit.state"

	DimRegion     = "region"
	DimStatusCode = "status.code"
	DimErrorCode  = "error.code"
	DimStreaming  = "streaming"

	DimRequestID = "request_id"
	DimUser      = "user"
)

// StatusOK is the `status.code` value for a request the gateway served without
// fault. Every other value is one of the canonical error codes of 05 §8.2, which
// makes `status.code` the alerting backbone of 13 §9 and the availability SLI of
// 13 §10.1 without a second taxonomy to keep in sync.
const StatusOK = "ok"

// ErrorCodeOther is the overflow bucket for `error.code` on the metrics path.
//
// 13 §3.5 requires high-cardinality fields to be reduced to a bounded form "at
// the source": metrics see a top-N class, logs and spans keep the raw value.
// Without the bucket, a provider that starts emitting novel error ids would
// multiply the series count of errors_total without limit — and it would do it
// exactly during the incident when the metric matters most.
const ErrorCodeOther = "other"

// metricLabelAllowlist is the enforced cardinality boundary of 13 §3.5.
//
// A metric time series exists for every distinct COMBINATION of label values, so
// a metric's cost is the PRODUCT of its labels' cardinalities, not the sum
// (13 §3.2). Admitting one unbounded label — request_id, or a caller-supplied
// user id — turns a metric that costs dollars a month into one that costs
// thousands. Discipline that is only a guideline gets violated the first time
// someone is debugging at 3 a.m., so the boundary is a data structure that the
// emit path consults, not a review comment.
//
// Membership is exactly the "Metric label" rows of the 13 §3.1 table. The
// deliberate exclusions are the point of the map:
//
//   - request_id, trace_id, span_id — unbounded by construction, one value per
//     request. These live on spans and logs, and reach a metric only as an
//     exemplar (13 §3.4).
//   - principal.api_key_id — thousands of values, and it is an identifier the
//     gateway is trusted to keep close (14-security §6).
//   - user — caller-supplied free text from the request body (05 §5). Unbounded,
//     and potentially personal data the gateway must not accumulate.
//   - routing.decision_reason — free-form ("failover_from:openai"). Its bounded
//     projection, attempt.is_failover, IS allowed; the raw reason is not.
//
// deploy/otel-collector.yaml deletes request_id and user from the metrics
// pipeline as a second layer, because a leaked label is a cost incident and the
// collector is the last place to catch one before it reaches storage. Two layers
// is deliberate: this one is authoritative, that one is the backstop for
// telemetry the gateway does not own.
var metricLabelAllowlist = map[string]bool{
	DimTeam:        true,
	DimProduct:     true,
	DimEnvironment: true,

	DimModelLogical:  true,
	DimProvider:      true,
	DimProviderModel: true,

	DimCacheOutcome: true,

	DimRoutingStrategy: true,

	DimAttemptNumber: true,
	DimIsFailover:    true,
	DimCircuitState:  true,

	DimRegion:     true,
	DimStatusCode: true,
	DimStreaming:  true,

	// Allowed only in its bucketed form; BucketErrorCode enforces that.
	DimErrorCode: true,
}

// IsMetricLabel reports whether a dimension may be a metric label (13 §3.5).
//
// Exported so a future instrumentation site can assert placement at
// construction time rather than discovering it on a bill.
func IsMetricLabel(key string) bool { return metricLabelAllowlist[key] }

// FilterMetricAttrs drops every attribute that is not an allowlisted metric
// label (13 §3.5).
//
// This is the mechanical enforcement the design doc demands. It is deliberately
// silent — a dropped attribute is not an error, because the alternative
// (returning an error a caller must handle on the request path) would make
// telemetry a source of request failures, which 04 §2.9 forbids outright.
//
// Prefer Dimensions and the typed Metrics methods, which cannot express a
// high-cardinality label at all. This function exists for attribute sets that
// arrive as data rather than as fields.
func FilterMetricAttrs(attrs []attribute.KeyValue) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(attrs))
	for _, a := range attrs {
		if !metricLabelAllowlist[string(a.Key)] {
			continue
		}
		if a.Key == DimErrorCode {
			out = append(out, attribute.String(DimErrorCode, BucketErrorCode(a.Value.AsString())))
			continue
		}
		out = append(out, a)
	}
	return out
}

// StatusCodeFor maps a pipeline error onto the `status.code` dimension.
//
// Success and failure share one dimension on purpose: availability (13 §10.1) is
// a ratio over the same label, so deriving it needs no join between two
// differently-labelled metrics.
func StatusCodeFor(err error) string {
	if err == nil {
		return StatusOK
	}
	return string(canonical.AsError(err).Code)
}

// BucketErrorCode reduces a raw error id to the bounded form metrics may carry
// (13 §3.5).
//
// Anything outside the closed canonical taxonomy of 05 §8.2 collapses to
// ErrorCodeOther. The raw value is not lost — it stays on the span and the log
// line, which is where forensic detail belongs (13 §2).
func BucketErrorCode(raw string) string {
	if raw == "" {
		return ""
	}
	if isCanonicalCode(raw) {
		return raw
	}
	return ErrorCodeOther
}

// isCanonicalCode tests membership in the closed error taxonomy.
//
// canonical.Newf falls back to CodeInternal for a code it does not recognize,
// which makes it a membership test without re-listing the enumeration here. The
// duplicate list is the thing worth avoiding: it would drift silently the first
// time 05 §8.2 grows a code, and the symptom would be a real error class
// quietly bucketed as "other".
func isCanonicalCode(raw string) bool {
	c := canonical.Code(raw)
	return canonical.Newf(c, "").Code == c
}

// Dimensions is one request's values for the canonical dimension set (13 §3.1).
//
// The type is the cardinality control. 13 §3.5 requires that request_id and
// api_key_id be "structurally barred from the metrics path — not by convention
// but by the type of the metrics API the gateway code calls", and that is what
// this struct plus the Metrics methods achieve: the high-cardinality fields have
// nowhere to go on a metric, because MetricAttrs consults the allowlist and the
// Metrics methods choose their own label subsets. A caller cannot pass a label.
//
// Fields are grouped by the pillar they are legal on. That grouping is the
// documentation — reading the struct tells you the placement rule of 13 §3.3
// without looking it up.
//
// This type deliberately has no constructor from gateway.Ctx: internal/gateway
// imports internal/obs, so the reverse import would be a cycle. Callers in the
// pipeline fill it field by field, which also keeps the choice of what to emit
// visible at the emit site.
type Dimensions struct {
	// --- Low cardinality: legal as metric labels, and on spans and logs. ---

	Team        string
	Product     string
	Environment string

	ModelLogical  string
	Provider      string
	ProviderModel string

	CacheOutcome    string
	RoutingStrategy string

	AttemptNumber int
	IsFailover    bool
	CircuitState  string

	Region string

	// StatusCode is StatusOK or a canonical error code. Use StatusCodeFor.
	StatusCode string

	Streaming bool

	// --- High cardinality: spans and logs ONLY (13 §3.1). ---

	// RequestID is the join key that stitches the three pillars together
	// (13 §2, §5.4). It is set as a span attribute so an operator handed a
	// request id from a support ticket can reach the trace directly; it can
	// never become a metric label.
	RequestID string

	// APIKeyID identifies the credential without being the credential (14 §6).
	APIKeyID string

	// ErrorCode is the RAW provider-normalized error id. Metrics see only
	// BucketErrorCode of it.
	ErrorCode string

	// RoutingReason is the full routing rationale ("failover_from:openai").
	// attempt.is_failover is its metric-safe projection (13 §3.1).
	RoutingReason string

	// User is the caller-supplied end-user id from the request body (05 §5).
	// Barred from metrics for cardinality AND because it is data the caller
	// chose, which the gateway should not accumulate by default (14 §7).
	User string
}

// WithPrincipal fills the principal dimensions from an authenticated caller.
//
// It exists so the api_key_id → high-cardinality mapping is made in exactly one
// place. Spread across call sites, that mapping is one copy-paste away from
// landing a per-key label on a metric.
func (d Dimensions) WithPrincipal(p auth.Principal) Dimensions {
	d.Team = p.Team
	d.Product = p.Product
	d.Environment = p.Environment
	d.APIKeyID = p.KeyID
	return d
}

// MetricAttrs selects the named dimensions as metric labels.
//
// Every returned attribute has passed the 13 §3.5 allowlist, INCLUDING when the
// caller named a barred dimension explicitly — asking for request_id here
// returns nothing rather than a label. That is the behavior the doc asks for:
// placement is enforced, not advised.
//
// Empty string values are omitted rather than emitted as "". A request rejected
// before routing genuinely has no provider, and an absent label says so at zero
// cost, where `provider.name=""` would mint a series that means nothing.
func (d Dimensions) MetricAttrs(keys ...string) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(keys))
	for _, k := range keys {
		if !metricLabelAllowlist[k] {
			continue
		}
		if kv, ok := d.metricValue(k); ok {
			out = append(out, kv)
		}
	}
	return out
}

// metricValue resolves one allowlisted dimension to its metric-safe value.
func (d Dimensions) metricValue(key string) (attribute.KeyValue, bool) {
	switch key {
	case DimTeam:
		return nonEmpty(DimTeam, d.Team)
	case DimProduct:
		return nonEmpty(DimProduct, d.Product)
	case DimEnvironment:
		return nonEmpty(DimEnvironment, d.Environment)
	case DimModelLogical:
		return nonEmpty(DimModelLogical, d.ModelLogical)
	case DimProvider:
		return nonEmpty(DimProvider, d.Provider)
	case DimProviderModel:
		return nonEmpty(DimProviderModel, d.ProviderModel)
	case DimCacheOutcome:
		return nonEmpty(DimCacheOutcome, d.CacheOutcome)
	case DimRoutingStrategy:
		return nonEmpty(DimRoutingStrategy, d.RoutingStrategy)
	case DimCircuitState:
		return nonEmpty(DimCircuitState, d.CircuitState)
	case DimRegion:
		return nonEmpty(DimRegion, d.Region)
	case DimStatusCode:
		return nonEmpty(DimStatusCode, d.StatusCode)
	case DimErrorCode:
		return nonEmpty(DimErrorCode, BucketErrorCode(d.ErrorCode))
	case DimAttemptNumber:
		return attribute.Int(DimAttemptNumber, d.AttemptNumber), true
	case DimIsFailover:
		return attribute.Bool(DimIsFailover, d.IsFailover), true
	case DimStreaming:
		return attribute.Bool(DimStreaming, d.Streaming), true
	default:
		return attribute.KeyValue{}, false
	}
}

// SpanAttrs renders the FULL dimension set for a span, high-cardinality fields
// included (13 §5.1).
//
// Carrying what metrics cannot afford is the entire job of a span: the exact
// model version, the raw error code, the routing rationale, and the request id
// that leads to the log line. Sampling (13 §5.3) is what makes that affordable.
//
// What is NOT here is as deliberate as what is: no prompt, no completion, no
// credential. Content in telemetry is opt-in and governed (13 §6.3, 14 §7), and
// a span is a place operators grant broad read access to.
func (d Dimensions) SpanAttrs() []attribute.KeyValue {
	attrs := make([]attribute.KeyValue, 0, 18)

	appendNonEmpty(&attrs, DimTeam, d.Team)
	appendNonEmpty(&attrs, DimProduct, d.Product)
	appendNonEmpty(&attrs, DimEnvironment, d.Environment)
	appendNonEmpty(&attrs, DimAPIKeyID, d.APIKeyID)

	appendNonEmpty(&attrs, DimModelLogical, d.ModelLogical)
	appendNonEmpty(&attrs, DimProvider, d.Provider)
	appendNonEmpty(&attrs, DimProviderModel, d.ProviderModel)

	appendNonEmpty(&attrs, DimCacheOutcome, d.CacheOutcome)
	appendNonEmpty(&attrs, DimRoutingStrategy, d.RoutingStrategy)
	appendNonEmpty(&attrs, DimRoutingReason, d.RoutingReason)
	appendNonEmpty(&attrs, DimCircuitState, d.CircuitState)
	appendNonEmpty(&attrs, DimRegion, d.Region)
	appendNonEmpty(&attrs, DimStatusCode, d.StatusCode)

	// The RAW error code, not the bucket. A span is exactly where the
	// unbucketed value belongs (13 §3.5).
	appendNonEmpty(&attrs, DimErrorCode, d.ErrorCode)

	appendNonEmpty(&attrs, DimRequestID, d.RequestID)
	appendNonEmpty(&attrs, DimUser, d.User)

	attrs = append(attrs,
		attribute.Int(DimAttemptNumber, d.AttemptNumber),
		attribute.Bool(DimIsFailover, d.IsFailover),
		attribute.Bool(DimStreaming, d.Streaming),
	)
	return attrs
}

// LogAttrs renders the dimensions as slog key/value pairs for the one-line
// per-request summary of 13 §6.1.
//
// The field names match the span and metric dimension names exactly, which is
// what lets an operator carry a query from one pillar to another without a
// translation table (13 §2).
func (d Dimensions) LogAttrs() []any {
	out := make([]any, 0, 36)
	for _, kv := range d.SpanAttrs() {
		out = append(out, string(kv.Key), kv.Value.AsInterface())
	}
	return out
}

func nonEmpty(key, value string) (attribute.KeyValue, bool) {
	if value == "" {
		return attribute.KeyValue{}, false
	}
	return attribute.String(key, value), true
}

func appendNonEmpty(dst *[]attribute.KeyValue, key, value string) {
	if value == "" {
		return
	}
	*dst = append(*dst, attribute.String(key, value))
}
