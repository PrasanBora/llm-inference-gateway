package routing

import (
	"strconv"
	"strings"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
)

// Decision emission (08-routing-engine §10).
//
// "A routing decision that cannot be explained after the fact is an operational
// liability: when someone asks 'why did this request go to Provider B and cost
// 3× what I expected?', the answer must be a lookup, not an investigation."
//
// So the decision carries not only the answer but the derivation: how many
// candidates entered each funnel stage, WHICH ones were dropped and WHY, what
// every per-request hint did, and which signals were read past their freshness
// bound. That is also what turns the two empty-set failures of §2 into
// diagnosable events rather than a bare "no viable route" — the difference
// between a 3am investigation and a 3am lookup.
//
// # Why the funnel is on the SUCCESS path too
//
// It would be cheaper to record exclusions only when routing fails. But the
// fleet-level questions 08 §10 wants answered — which capabilities cause the
// most exclusions, which providers are chronically circuit-open, whether a
// canary weight is actually being honored — are all questions about requests
// that SUCCEEDED. A funnel that only appears on failures cannot answer any of
// them.

// FunnelStage names where in the funnel a candidate was dropped.
type FunnelStage string

const (
	// StageCapable is the Stage-1 capability filter: a hard correctness gate.
	StageCapable FunnelStage = "capable"

	// StageEligible is the Stage-2 filter: usable right now, for this caller.
	StageEligible FunnelStage = "eligible"

	// StagePlan is plan shaping after ranking — zero-weight exclusion and the
	// max_candidates bound. Dropped here means the candidate was viable and the
	// POLICY chose not to plan for it, which is a different fact from being
	// incapable or unhealthy and is recorded as one.
	StagePlan FunnelStage = "plan"
)

// DropReason is why a candidate left the funnel.
//
// A closed vocabulary rather than free text, because these are aggregated: 08 §10
// wants "which capabilities are causing the most exclusions" answerable as a
// group-by, and free-form reasons make that a text-mining problem.
type DropReason string

const (
	// DropUnknownCandidate — configured, but no registered adapter declares it.
	DropUnknownCandidate DropReason = "unknown_candidate"

	// DropCapabilityMissing — the target cannot do what the request requires.
	DropCapabilityMissing DropReason = "capability_missing"

	// DropContextWindow — the target's context window is below the policy's or
	// the selector's declared minimum.
	DropContextWindow DropReason = "context_window"

	// DropStopSequences — the request declares more stop sequences than the
	// target accepts, and truncating them was not opted into.
	DropStopSequences DropReason = "stop_sequences"

	// DropCircuitOpen — the breaker for this target is OPEN (12 §2).
	DropCircuitOpen DropReason = "circuit_open"

	// DropBudgetExhausted — the caller's budget against this target is spent.
	DropBudgetExhausted DropReason = "budget_exhausted"

	// DropResidency — the deployment does not satisfy the residency regime.
	DropResidency DropReason = "residency"

	// DropProviderNotPermitted — the principal's scopes do not admit this
	// provider.
	DropProviderNotPermitted DropReason = "provider_not_permitted"

	// DropLatencyBound — observed p95 exceeds the effective latency bound.
	DropLatencyBound DropReason = "latency_bound"

	// DropExcludedByHint — the caller excluded it. Narrowing is always honored.
	DropExcludedByHint DropReason = "excluded_by_hint"

	// DropZeroWeight — policy gives this candidate no traffic share. It is the
	// final state of a completed cutover.
	DropZeroWeight DropReason = "zero_weight"

	// DropBeyondMaxCandidates — eligible and ranked, but past the depth the
	// policy lets failover walk (08 §6).
	DropBeyondMaxCandidates DropReason = "beyond_max_candidates"
)

// Drop is one candidate's exclusion, with the reason that makes it actionable.
type Drop struct {
	Target Target
	Stage  FunnelStage
	Reason DropReason

	// Missing names the capabilities the target lacked. It is a slice rather
	// than a rendered string so the common path formats nothing: a drop is
	// recorded on every filtered candidate, and the message is only ever built
	// for the ones a human reads.
	Missing []canonical.Capability

	// Detail is a short, low-cardinality qualifier — a circuit state, a bound.
	Detail string
}

// Funnel is the auditable record of candidate narrowing (08 §10).
type Funnel struct {
	// Registered is how many candidates the pool (or, for a capability
	// selector, the registry) offered.
	Registered int

	// Capable survived the Stage-1 correctness gate.
	Capable int

	// Eligible survived the Stage-2 filter.
	Eligible int

	// Drops is every exclusion, in the order it was decided.
	Drops []Drop
}

// Summary renders the funnel counts compactly, e.g. "6 registered, 4 capable,
// 2 eligible".
func (f Funnel) Summary() string {
	var b strings.Builder
	b.Grow(48)
	b.WriteString(strconv.Itoa(f.Registered))
	b.WriteString(" registered, ")
	b.WriteString(strconv.Itoa(f.Capable))
	b.WriteString(" capable, ")
	b.WriteString(strconv.Itoa(f.Eligible))
	b.WriteString(" eligible")
	return b.String()
}

// DropsAt returns the exclusions recorded at one funnel stage.
func (f Funnel) DropsAt(s FunnelStage) []Drop {
	var out []Drop
	for _, d := range f.Drops {
		if d.Stage == s {
			out = append(out, d)
		}
	}
	return out
}

// Planned is one entry of the ordered plan.
type Planned struct {
	Target

	// Reason is why this candidate holds this position — the strategy name at
	// position 1, a fallback rank after it (08 §2).
	Reason string

	// EstimatedCost is what this candidate was expected to cost for this
	// request. It is an ESTIMATE and is never presented as metered spend; the
	// authoritative figure comes from the provider's reported usage (15 §3.4).
	EstimatedCost cost.Money
	CostKnown     bool

	// Degraded marks a candidate reachable only through a permitted degradation
	// ladder (06 §3.5). Such candidates rank behind every exact one, so this
	// being true at position 1 means no target could serve the request intact.
	Degraded bool
}

// Decision is the router's output: an ORDERED PLAN, not a single pick.
//
// This is the single most important shape in the package. The router picks order
// and primary; failover ([11-failover] §1, §3) decides how far down the list to
// walk. The router is not re-entered mid-request — 08 §11 records re-evaluation
// between attempts as REJECTED, because it reintroduces per-attempt latency,
// makes the total attempt budget unbounded (feeding the retry storm §6 exists to
// prevent), and produces decisions nobody can audit.
type Decision struct {
	LogicalModel string

	// PolicyID and PolicyVersion trace the decision to the exact policy that
	// produced it (08 §4.3). PolicyVersion is the config snapshot epoch;
	// PolicyRevision is the routing document's own version.
	PolicyID       string
	PolicyVersion  int64
	PolicyRevision int

	Strategy StrategyName

	// Plan is the ranked ELIGIBLE set, truncated to the policy's failover
	// breadth. Position 0 is the primary.
	Plan []Planned

	// Shadow lists targets this request should be MIRRORED to, with their
	// responses discarded (08 §8). It is deliberately separate from Plan:
	// appending a shadow to the failover plan would expose a user to a provider
	// that was explicitly being validated without user exposure.
	Shadow []Target

	Funnel Funnel

	// Hints records what became of every per-request routing hint (08 §4.4).
	Hints []HintNote

	// Sticky reports whether stickiness moved the primary (08 §9). The stability
	// KEY is deliberately not carried: it is caller data (a conversation id),
	// and the decision record flows to telemetry.
	Sticky bool

	// MaxCandidates is the breadth bound failover must honor, and OnExhaustion
	// is what policy wants when the walk runs out (08 §6).
	MaxCandidates int
	OnExhaustion  string
	DegradedAlias string

	// PriceVersion identifies the price table the estimates were computed from,
	// so a ranking can be reproduced from the same table version (15 §4.2).
	PriceVersion string

	// Stale lists signals read past their freshness bound. Empty is the normal
	// case; non-empty does not mean the decision is wrong, it means the decision
	// is explainable when it turns out to be (08 §5).
	Stale []Staleness

	// Latency is the decision's own cost, the `decision_latency_us` of 08 §10.
	// Measuring it is what keeps the §5 latency-budget promise honest.
	Latency time.Duration
}

// Chosen returns the primary target.
func (d *Decision) Chosen() (Target, bool) {
	if len(d.Plan) == 0 {
		return Target{}, false
	}
	return d.Plan[0].Target, true
}

// Targets renders the plan as a plain ordered target list — the shape
// provider.NegotiateRoute and the failover walk consume.
func (d *Decision) Targets() []Target {
	out := make([]Target, len(d.Plan))
	for i := range d.Plan {
		out[i] = d.Plan[i].Target
	}
	return out
}

// EstimatedCost is the primary's estimated cost for this request.
func (d *Decision) EstimatedCost() (cost.Money, bool) {
	if len(d.Plan) == 0 {
		return 0, false
	}
	return d.Plan[0].EstimatedCost, d.Plan[0].CostKnown
}

// Reason renders the compact `decision_reason` of 08 §2, e.g.
// "3 capable, 3 eligible; ranked by cheapest-capable".
//
// It is a method rather than a field so the string is built only when something
// reads it — response metadata, a log line, a failure message — and never on a
// request path that discards it.
func (d *Decision) Reason() string {
	var b strings.Builder
	b.Grow(80)
	b.WriteString(d.Funnel.Summary())
	b.WriteString("; ranked by ")
	b.WriteString(string(d.Strategy))
	if d.Sticky {
		b.WriteString("; sticky")
	}
	if len(d.Shadow) > 0 {
		b.WriteString("; shadowed")
	}
	return b.String()
}

// RoutingInfo renders the decision into the response-metadata shape of 05 §6.4.
//
// # A contract gap worth naming
//
// canonical.RoutingInfo carries only Target and Decision, while 08 §10 asks the
// response to also carry policy_id, policy_version, and a decision_reason so a
// caller can see why their request was routed as it was "without access to
// gateway internals". Widening the canonical type is an API-contract change
// (05 §9.2) and not this package's to make, so the strategy and policy id are
// packed into the Decision string — legible, but not structured. The full record
// reaches telemetry intact either way.
func (d *Decision) RoutingInfo() *canonical.RoutingInfo {
	target := d.LogicalModel
	if target == "" {
		target = "capability-selector"
	}
	return &canonical.RoutingInfo{
		Target:   target,
		Decision: string(d.Strategy),

		// Structured rather than packed into Decision, since ADR-0018's
		// precedent: a caller charting routing behaviour should be able to
		// group by policy without parsing prose.
		PolicyID:      d.PolicyID,
		PolicyVersion: d.PolicyVersion,
		Reason:        d.Reason(),
	}
}

// fallbackReason names a candidate's position below the primary. The strings are
// preallocated because they are the common case: every request with a fallback
// plan renders one per candidate, and formatting them would allocate on a path
// that is otherwise allocation-free.
var fallbackReason = [...]string{
	"", "fallback-rank-2", "fallback-rank-3", "fallback-rank-4",
	"fallback-rank-5", "fallback-rank-6", "fallback-rank-7", "fallback-rank-8",
}

func reasonForRank(rank int, strategy StrategyName) string {
	if rank == 0 {
		return string(strategy)
	}
	if rank < len(fallbackReason) {
		return fallbackReason[rank]
	}
	return "fallback-rank-" + strconv.Itoa(rank+1)
}

// ---------------------------------------------------------------------------
// Typed failures
// ---------------------------------------------------------------------------

// NoRouteKind distinguishes the empty-set failures of 08 §2.
//
// Conflating them hides the actual problem, because the operator remedy is
// different: for no_capable, add a capable model to the alias; for no_eligible,
// investigate the outage, raise the budget, or add a residency-compliant
// deployment.
type NoRouteKind string

const (
	// KindUnknownModel — the alias resolves to no policy at all.
	KindUnknownModel NoRouteKind = "unknown_model"

	// KindNoCapable — capable targets do not exist for this request.
	KindNoCapable NoRouteKind = "no_capable_candidate"

	// KindNoEligible — capable targets exist but are all currently down, over
	// budget, residency-excluded, or excluded by the caller.
	KindNoEligible NoRouteKind = "no_eligible_candidate"
)

// NoRouteError is the typed routing failure. It carries the funnel, so the
// explanation travels with the error rather than having to be reconstructed
// from logs — "no viable route" with no explanation is an operator's worst 3am.
//
// It unwraps to a *canonical.Error so the pipeline's existing error handling
// maps it to the right code and status with no special case: capability failures
// surface as capability_unsupported (422), eligibility failures as
// provider_unavailable (503, retryable), which is the correct client action for
// each.
type NoRouteError struct {
	Kind         NoRouteKind
	LogicalModel string
	Funnel       Funnel
	Hints        []HintNote

	err *canonical.Error
}

func (e *NoRouteError) Error() string { return e.err.Error() }

// Unwrap exposes the canonical error to errors.As, which is how canonical.AsError
// and the egress mapper find it.
func (e *NoRouteError) Unwrap() error { return e.err }

// Canonical returns the wire-shaped error.
func (e *NoRouteError) Canonical() *canonical.Error { return e.err }

// newNoRoute builds the typed failure, rendering the per-candidate exclusion
// breakdown into the message.
//
// The message names WHAT WAS DROPPED AND WHY rather than restating that nothing
// was found, because the two failures have different remedies and an operator
// reading the error should not have to go looking for the difference.
func newNoRoute(kind NoRouteKind, logical string, f Funnel, hints []HintNote) *NoRouteError {
	code := canonical.CodeProviderUnavailable
	if kind == KindNoCapable {
		code = canonical.CodeCapabilityUnsupported
	}

	var b strings.Builder
	b.Grow(160)
	switch kind {
	case KindNoCapable:
		b.WriteString("no candidate for model ")
		b.WriteString(strconv.Quote(logical))
		b.WriteString(" can serve this request")
	case KindNoEligible:
		b.WriteString("model ")
		b.WriteString(strconv.Quote(logical))
		b.WriteString(" has ")
		b.WriteString(strconv.Itoa(f.Capable))
		b.WriteString(" capable candidate(s), none of them currently usable")
	case KindUnknownModel:
		b.WriteString("unknown model ")
		b.WriteString(strconv.Quote(logical))
	}

	if len(f.Drops) > 0 {
		b.WriteString(" (")
		for i, d := range f.Drops {
			if i > 0 {
				b.WriteString("; ")
			}
			b.WriteString(targetKey(d.Target))
			b.WriteString(": ")
			b.WriteString(string(d.Reason))
			switch {
			case len(d.Missing) > 0:
				b.WriteString(" ")
				for j, m := range d.Missing {
					if j > 0 {
						b.WriteString(",")
					}
					b.WriteString(string(m))
				}
			case d.Detail != "":
				b.WriteString(" ")
				b.WriteString(d.Detail)
			}
		}
		b.WriteString(")")
	}

	return &NoRouteError{
		Kind:         kind,
		LogicalModel: logical,
		Funnel:       f,
		Hints:        hints,
		err:          canonical.Newf(code, "%s", b.String()),
	}
}
