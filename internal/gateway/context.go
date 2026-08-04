// Package gateway holds the request pipeline: the per-request context object
// and the stage envelope that wraps every stage.
package gateway

import (
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/classify"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// Ctx is the in-flight state of a single request (04-system-design §3).
//
// It is created at ingress, mutated by each stage under the read/write
// discipline of 04 §2.1, and discarded at egress. It is the ONLY per-request
// state in the data plane: it lives entirely in memory for the life of one
// request and is never shared between requests or persisted. That is what
// allows the request path to be stateless *between* requests (ADR-0002) while
// still carrying rich state *within* one.
//
// Two invariants the type enforces:
//
//   - Ctx NEVER holds a secret. Provider keys are fetched by the adapter from
//     the secret cache at call time and held only in the local call scope.
//     Putting a secret here would risk it into logs and traces (04 §3).
//   - Ctx is append-mostly. Stages add their outputs; they rarely mutate a
//     predecessor's fields. This makes it cheap to snapshot for a trace.
type Ctx struct {
	// RequestID is the correlation id — the join key across every log, span,
	// and meter event.
	RequestID string

	// ReceivedAt is the wall-clock start; the basis of end-to-end latency.
	ReceivedAt time.Time

	// Deadline is the ABSOLUTE instant by which the request must complete
	// (ADR-0012). It is threaded through every stage and every attempt, so
	// retry × failover cannot silently blow the end-to-end promise. In Go this
	// rides on the request context.Context; this field records it for telemetry
	// and for stages that need to compute remaining budget.
	Deadline time.Time

	// Stream is fixed at ingress and honored end to end.
	Stream bool

	// Principal is present and trustworthy after ingress, or the request was
	// rejected. No stage after ingress re-checks the credential (04 §2.2).
	Principal auth.Principal

	// Classification is the operator-declared shape of this request: its
	// workload class and the correctness-floor flags the canonical request
	// cannot express (package classify). Assigned once by ClassifyStage from
	// the principal and the logical target, and read by the limiter and by both
	// cache tiers — one vocabulary, so a class means the same thing everywhere.
	Classification classify.Verdict

	// Canonical is the spine: the vendor-free request. Everything after
	// normalization consumes this and never re-parses the raw body.
	Canonical *canonical.Request

	// Route is the ordered failover plan produced by routing — a plan, not a
	// single pick, which is what makes failover a data-plane concern rather
	// than a router re-entry (04 §2.6).
	Route []Candidate

	// Decision is the router's full output when a routing policy is configured,
	// and nil when the capability-only path ran.
	//
	// It is carried WHOLE rather than reduced to Route, because the plan is only
	// the part failover consumes. The funnel, the hint dispositions, and the
	// stale-signal list are what make "why did this request go there?" a lookup
	// instead of an investigation (08 §10) — and 08 is explicit that those
	// belong on the SUCCESS path, since the fleet-level questions they answer
	// are all about requests that succeeded.
	//
	// Typed as any so this package does not depend on the routing package's
	// concrete types, matching how Reservation and LimitSignal are carried.
	Decision any

	// Ledger accumulates this request's metering records (15 §2.2), or is nil
	// when no meter is configured.
	//
	// It is per-request in-memory state with the same lifetime as this Ctx, and
	// it is the ONE place a cost figure is computed: the limiter settles against
	// a Settlement derived from it, the response reports from it, and the
	// exporter emits it. Computing spend twice is how three systems come to hold
	// three different numbers for the same request (13 §7.1).
	//
	// Typed as any so this package does not depend on the cost package's
	// concrete types, matching Reservation and Decision.
	Ledger any

	// CostAttempt is the metering attempt currently open, when one is.
	//
	// It exists because a STREAM's attempt cannot close where it opened: output
	// accrues chunk by chunk from the pump goroutine, and the true token count
	// is not known until the stream terminates (15 §3.3). The unary path opens
	// and closes within one call and never sets this.
	CostAttempt any

	// MeteringEmitted guards against double emission. See Server.finishMetering
	// on why an overcount is the worse failure of the two.
	MeteringEmitted bool

	// Attempts is the full history of every provider attempt: the audit trail
	// for failover and post-hoc debugging.
	Attempts []canonical.Attempt

	// Response is the result in canonical form. Egress does not know which
	// vendor served it.
	Response *canonical.Response

	// ReliabilityStream, when set, is the same object as StreamHandle typed so
	// egress can report the stream's terminal outcome back as provider health.
	// A stream's success is only known when it ends, so the breaker cannot be
	// updated at open time without counting every cancelled stream as a fault.
	ReliabilityStream any

	// StreamHandle is the live upstream stream for a streaming request. Exactly
	// one of Response and StreamHandle is set on success. Egress owns closing
	// it — the stage that opened it must not, because the pump outlives the
	// stage that started it.
	StreamHandle provider.Stream

	// Cache records the cache stage's outcome.
	Cache canonical.CacheOutcome

	// ServedByOverride names the concrete backing when it cannot be derived
	// from Attempts.
	//
	// A cache hit is exactly that case: it makes no upstream attempt, so the
	// scan in GatewayMeta finds nothing — yet 10 §8.2 requires the stream's
	// `open` event to name the model that ORIGINALLY produced the cached
	// answer. Fabricating a synthetic Attempt would be worse than leaving it
	// nil: two entries in Attempts is how failover is detected, so a synthetic
	// one would report a failover that never happened.
	ServedByOverride *canonical.ServedBy

	// CacheWriteback carries the write token minted by the cache read.
	//
	// The read produces the token deliberately: it pins the key and TTL that
	// the lookup actually used, so the write path cannot re-derive a key that
	// differs from the one it missed on. It is nil whenever the response must
	// not be stored — a deny/readonly directive, an ineligible request, or a
	// hit (re-writing a hit would renew its TTL past its own staleness bound).
	CacheWriteback any

	// SemanticWriteback is the semantic tier's write token, kept separate from
	// CacheWriteback because the two tiers are written independently: a response
	// can be eligible for exact storage and ineligible for semantic (the
	// semantic floor is strictly stricter, 07 §6), and writing one must never
	// imply the other.
	SemanticWriteback any

	// RawBodyBytes is the inbound body size, set by ingress.
	//
	// It is what the limiter's coarse gate estimates from (ADR-0016 phase 1):
	// pre-routing there is no provider tokenizer to use, so a length-based
	// figure is the honest input. It is deliberately a size and not a parsed
	// token count — see LimiterStage on why the gate must stay cheap.
	RawBodyBytes int

	// Accounting carries token and cost state through reserve-then-reconcile
	// (04 §2.3, ADR-0006).
	Accounting Accounting

	// Reservation is the limiter's admission token, carried from the limiter
	// stage to egress so the estimate can be settled against the actual
	// (ADR-0006, ADR-0016 phase 3). Typed as any so this package does not
	// depend on the limiter's concrete types.
	Reservation any

	// LimitSignal carries the quota/budget headers the response must surface
	// (09 §8). Typed as any for the same reason.
	LimitSignal any

	// Spans is the per-stage timing and status ledger — the runtime form of the
	// latency budget in 04 §8.
	Spans []Span

	// PolicySnapshotVersion records which config version served this request
	// (ADR-0014), making "was this decided under stale policy?" answerable.
	PolicySnapshotVersion int64

	// Degradations records every fail-open / last-known-good / best-effort
	// event taken while serving this request (04 §9). It is a first-class
	// field, not an afterthought: it turns the degradation ladder from a
	// design-doc concept into a per-request observable.
	Degradations []canonical.Degradation

	mu sync.Mutex
}

// Candidate is one concrete target in the routing plan (04 §2.6).
type Candidate struct {
	Provider string
	Model    string
	Region   string
	// Reason records why the router chose this candidate and its position in
	// the failover order (08-routing-engine §10).
	Reason string
}

// Accounting is the token/cost state for reserve-then-reconcile (04 §2.3).
//
// The limiter reserves against a pre-flight estimate before normalization has
// even run, then egress reconciles to the true count once the provider reports.
// Estimated values are never presented as actual (06 §4.1).
type Accounting struct {
	ReservationID string

	EstInputTokens int

	// True* are filled in post-response. Pointers distinguish "not yet
	// reconciled" from "reconciled to zero".
	TrueInputTokens *int
	OutputTokens    *int

	PriceSnapshot string
	CostAmount    string
	Currency      string
}

// Span is one stage's timing and outcome record.
type Span struct {
	Stage  string
	Start  time.Time
	End    time.Time
	Status StageStatus
	Err    error
}

// Duration returns the span's elapsed time.
func (s Span) Duration() time.Duration { return s.End.Sub(s.Start) }

// StageStatus is a stage's outcome (04 §2.1).
type StageStatus string

const (
	StatusOK       StageStatus = "ok"
	StatusDegraded StageStatus = "degraded"
	StatusError    StageStatus = "error"
)

// NewCtx seeds a context at ingress.
func NewCtx(requestID string, now time.Time, deadline time.Time) *Ctx {
	return &Ctx{
		RequestID:  requestID,
		ReceivedAt: now,
		Deadline:   deadline,
		Cache:      canonical.CacheOutcome{Outcome: "bypass"},
	}
}

// RecordSpan appends a stage span. Safe for concurrent use because streaming
// stages may record from the pump goroutine.
func (c *Ctx) RecordSpan(s Span) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Spans = append(c.Spans, s)
}

// RecordDegradation appends a degradation event (04 §9).
func (c *Ctx) RecordDegradation(stage, kind, reason string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Degradations = append(c.Degradations, canonical.Degradation{
		Stage: stage, Kind: kind, Reason: reason,
	})
}

// SetAttempts REPLACES the attempt history.
//
// A streaming request needs this where a unary one does not. Its history is not
// final when the provider stage returns: the stream has only OPENED, and
// failover before the first byte can add attempts afterwards (11 §8). So egress
// re-reads the reliability stream's history once the pump ends, and appending
// would duplicate everything already recorded at open time.
func (c *Ctx) SetAttempts(attempts []canonical.Attempt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Attempts = append(c.Attempts[:0:0], attempts...)
}

// RecordAttempt appends an upstream attempt record.
func (c *Ctx) RecordAttempt(a canonical.Attempt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.Attempts = append(c.Attempts, a)
}

// Snapshot returns copies of the mutable slices, for telemetry emission without
// racing an in-flight stage.
func (c *Ctx) Snapshot() (spans []Span, attempts []canonical.Attempt, degradations []canonical.Degradation) {
	c.mu.Lock()
	defer c.mu.Unlock()
	spans = append(spans, c.Spans...)
	attempts = append(attempts, c.Attempts...)
	degradations = append(degradations, c.Degradations...)
	return spans, attempts, degradations
}

// UpstreamLatency sums the latency of all upstream attempts.
func (c *Ctx) UpstreamLatency() int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var total int64
	for _, a := range c.Attempts {
		total += a.LatencyMS
	}
	return total
}

// GatewayMeta assembles the response metadata block (05 §6.4).
func (c *Ctx) GatewayMeta(now time.Time) canonical.GatewayMeta {
	spans, attempts, degradations := c.Snapshot()

	meta := canonical.GatewayMeta{
		RequestID:    c.RequestID,
		Cache:        c.Cache,
		Attempts:     attempts,
		Degradations: degradations,
		LatencyMS: canonical.LatencyBreakdown{
			Total:    now.Sub(c.ReceivedAt).Milliseconds(),
			Upstream: c.UpstreamLatency(),
		},
	}

	for _, s := range spans {
		if s.Stage == StageCache {
			meta.LatencyMS.CacheLookup = s.Duration().Milliseconds()
		}
	}

	// An explicit override wins over the attempt scan, because a cache hit has
	// no attempts to scan (see Ctx.ServedByOverride).
	if c.ServedByOverride != nil {
		meta.ServedBy = c.ServedByOverride
	} else {
		// ServedBy is the LAST successful attempt — with failover, earlier
		// attempts failed and did not produce the answer.
		for i := len(attempts) - 1; i >= 0; i-- {
			if attempts[i].Outcome == "success" {
				meta.ServedBy = &canonical.ServedBy{
					Provider: attempts[i].Provider,
					Model:    attempts[i].Model,
					Region:   attempts[i].Region,
				}
				break
			}
		}
	}

	// Failover occurred iff more than one attempt was made and the last
	// succeeded on a different target than the first.
	if len(attempts) > 1 {
		first, last := attempts[0], attempts[len(attempts)-1]
		if first.Provider != last.Provider || first.Model != last.Model {
			meta.Failover = &canonical.FailoverInfo{
				Occurred: true,
				Reason:   first.ErrorClass,
				From:     first.Provider,
				To:       last.Provider,
			}
		}
	}

	if c.Canonical != nil {
		target := c.Canonical.Model.Logical
		if target == "" {
			target = "capability-selector"
		}
		// The router's own account when a policy produced one; "static" only
		// when the capability-only walk ran, which genuinely IS a static
		// configured-order decision. Reporting "static" for a live cost-aware
		// choice was a constant that made the routing_strategy telemetry
		// dimension single-valued fleet-wide.
		if d, ok := c.Decision.(interface {
			RoutingInfo() *canonical.RoutingInfo
		}); ok && d != nil {
			meta.Routing = d.RoutingInfo()
		} else {
			meta.Routing = &canonical.RoutingInfo{Target: target, Decision: "static"}
		}
	}

	return meta
}
