package routing

import (
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// The routing decision itself (08-routing-engine §3).
//
// Everything else in this package is a piece of this function: policy.go
// compiles the inputs, signals.go reads the world, precedence.go folds the four
// ranks into one per-request view, strategy.go and weighted.go order what
// survives, and decision.go renders the result. Route is where the ORDER of
// those steps is fixed, and the order is the design:
//
//	filter for CORRECTNESS   — capability. Non-negotiable, no signal involved.
//	filter for AVAILABILITY  — health, budget, residency, scope, latency bound.
//	RANK what survived       — the strategy, and only here.
//	SHAPE the plan           — sticky, pin, zero-weight, breadth bound.
//
// Ranking cannot resurrect a filtered candidate because it never sees one: Rank
// receives a slice of survivors and may only permute it. That is 08 §3's central
// claim — "a preference may never overrule a constraint" — expressed as a data
// flow rather than as a rule someone has to remember.
//
// # Why one pass produces a PLAN and not a pick
//
// The router is not re-entered between attempts (08 §11). Everything failover
// might need is therefore decided here, once: the full ordered plan, the breadth
// bound, what to do on exhaustion. Re-ranking per attempt would add latency to
// every retry, make the total attempt budget unbounded, and produce decisions
// nobody can reconstruct after the fact.

// Request is everything Route needs about one request.
//
// It is a struct rather than a parameter list because the fields are not
// interchangeable and several are optional; a nine-argument call site is one
// transposition away from routing on the wrong principal.
type Request struct {
	// Canonical is the request being routed. Required.
	Canonical *canonical.Request

	// Principal is the authenticated caller. Its scopes are hard constraints
	// (precedence rank 2) and its policy_ref selects the bundle (rank 3).
	Principal auth.Principal

	// EstInputTokens is normalization's input estimate, reused rather than
	// recomputed (08 §5). Zero falls back to a character heuristic — see
	// estimateFootprint on why an order-preserving error is enough for RANKING.
	EstInputTokens int

	// BudgetSubject is the pre-rendered subject the budget view is keyed by.
	// Rendering it once here rather than per candidate is deliberate: the lookup
	// is per candidate and the value is per request.
	BudgetSubject string

	// Degradation is the caller's or operator's opt-in to lesser forms. The zero
	// value permits nothing, so a candidate that could only serve this request
	// degraded is simply not capable of it — which is the correct default
	// (06 §10.4) and the reason this field is not a pointer.
	Degradation provider.DegradationPolicy

	// RequestID seeds every random-looking choice this router makes: tie
	// jitter, the weighted draw, and shadow sampling.
	//
	// It is an INPUT rather than something generated here, and that is what
	// makes a decision reproducible: given the request id and the policy
	// version, the same plan can be recomputed offline to answer "why did this
	// request go there?" A router that rolled its own dice could only ever be
	// believed, never checked.
	RequestID string

	// Now is the clock for freshness accounting. Zero means time.Now.
	Now time.Time
}

// Route produces the ordered failover plan for one request (08 §3).
//
// The error is always a *NoRouteError or a *canonical.Error, so the pipeline's
// existing mapping turns a capability failure into 422 and an availability
// failure into a retryable 503 with no special case at the call site.
func Route(c *Compiled, sig Signals, strategies *Strategies, in Request) (*Decision, error) {
	if c == nil {
		return nil, canonical.Newf(canonical.CodeInternal, "routing: no compiled policy")
	}
	if in.Canonical == nil {
		return nil, canonical.Newf(canonical.CodeInternal, "routing: no canonical request")
	}
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	started := now

	if strategies == nil {
		strategies = DefaultStrategies()
	}
	fresh := sig.Freshness.withDefaults()

	logical := in.Canonical.Model.Logical
	pol, pool, err := c.poolFor(logical, in.Principal.PolicyRef)
	if err != nil {
		return nil, err
	}

	eff, err := resolveEffective(pol, in.Canonical, in.Principal, strategies)
	if err != nil {
		return nil, err
	}

	// One seed per request drives jitter, the weighted draw, and shadow
	// sampling. Deriving all three from one seed keeps them independent (each
	// gets its own salt) while making the whole decision reproducible from the
	// request id alone — which is what makes "why did this request go there?"
	// answerable rather than merely plausible.
	seed := mix(0, in.RequestID)

	rc := &RankContext{
		Seed:       seed,
		StickySeed: stickySeed(pol.sticky, in.Canonical.Metadata),
		Cost:       pol.cost,
		Now:        now,
	}

	f := Funnel{Registered: len(pool)}
	footprint := estimateFootprint(in.Canonical, in.EstInputTokens, pol.cost)

	// --- Stage 1: CAPABLE. Correctness only; no live signal may participate.
	capable := make([]Scored, 0, len(pool))
	for i, cand := range pool {
		s, ok := capabilityOf(sig.Capabilities, cand, i, in)
		if !ok.ok {
			f.Drops = append(f.Drops, Drop{
				Target: cand.target, Stage: StageCapable,
				Reason: ok.reason, Missing: ok.missing, Detail: ok.detail,
			})
			continue
		}
		capable = append(capable, s)
	}
	f.Capable = len(capable)
	if len(capable) == 0 {
		return nil, newNoRoute(KindNoCapable, logical, f, eff.notes)
	}

	// --- Stage 2: ELIGIBLE. Usable right now, for this caller.
	var stale []Staleness
	eligible := capable[:0:0]
	for i := range capable {
		s := &capable[i]
		if d, dropped := eligibilityOf(s, &eff, sig, fresh, now, in, &stale); dropped {
			f.Drops = append(f.Drops, d)
			continue
		}
		scoreCandidate(s, sig, footprint, in, seed)
		eligible = append(eligible, *s)
	}
	f.Eligible = len(eligible)
	if len(eligible) == 0 {
		return nil, newNoRoute(KindNoEligible, logical, f, eff.notes)
	}

	// --- Rank. The only step that reorders, and it can do nothing else.
	ranker := eff.ranker
	if ranker == nil {
		ranker, _ = strategies.Lookup(eff.strategy)
	}
	if ranker != nil {
		ranker.Rank(rc, eligible)
	}

	// --- Shape. Each of these reorders or truncates; none may admit anything.
	//
	// The order below is precedence, not convenience. A pin is a manual
	// operator assertion and outranks stickiness; stickiness is a preference
	// and outranks the strategy's order; the strategy already ran. Applying
	// them in any other order would let a weaker statement overwrite a stronger
	// one at position 1.
	sticky := false
	if applyPreferThenPin(&eff, eligible) {
		// A pin took position 1; stickiness must not move it back.
	} else if rc.StickySeed != 0 {
		sticky = applySticky(eligible, rc.StickySeed, pol.sticky.RecoveringDampingPercent)
	}

	plan, planDrops := shapePlan(eligible, pol, eff.strategy)
	f.Drops = append(f.Drops, planDrops...)
	if len(plan) == 0 {
		return nil, newNoRoute(KindNoEligible, logical, f, eff.notes)
	}

	return &Decision{
		LogicalModel:   logical,
		PolicyID:       pol.id,
		PolicyVersion:  c.version,
		PolicyRevision: c.policyRev,
		Strategy:       eff.strategy,
		Plan:           plan,
		Shadow:         selectShadow(pol.shadow, seed),
		Funnel:         f,
		Hints:          eff.notes,
		Sticky:         sticky,
		MaxCandidates:  pol.fallback.MaxCandidates,
		OnExhaustion:   pol.fallback.OnExhaustion,
		DegradedAlias:  pol.fallback.DegradedAlias,
		PriceVersion:   priceVersion(sig.Prices, plan),
		Stale:          stale,
		Latency:        time.Since(started),
	}, nil
}

// poolFor resolves the candidate pool for a logical model, or the whole
// registered universe for a capability-selector request.
//
// A selector names no alias and therefore has no configured pool (08 §3.1), so
// it seeds from the universe — which is sorted at compile time precisely so this
// path is as reproducible as the configured one.
func (c *Compiled) poolFor(logical, policyRef string) (*compiledPolicy, []*compiledCandidate, error) {
	if logical == "" {
		if len(c.universe) == 0 {
			return nil, nil, newNoRoute(KindUnknownModel, "", Funnel{}, nil)
		}
		// The selector borrows the global default policy's knobs when one
		// exists, so a deployment's fallback breadth and cost tuning apply to
		// selector requests too rather than silently reverting to zero values.
		pol := c.global[defaultPolicyKey]
		if pol == nil {
			pol = &compiledPolicy{id: "capability-selector", strategy: StrategyConfiguredOrder, cost: c.cost}
		}
		return pol, c.universe, nil
	}

	pol, ok := c.forPrincipal(logical, policyRef)
	if !ok {
		return nil, nil, newNoRoute(KindUnknownModel, logical, Funnel{}, nil)
	}
	return pol, pol.candidates, nil
}

// defaultPolicyKey is the alias a capability-selector request borrows knobs
// from. It is a convention rather than a requirement: absent, the selector uses
// the package defaults.
const defaultPolicyKey = "default"

// capVerdict is one candidate's Stage-1 outcome.
type capVerdict struct {
	ok      bool
	reason  DropReason
	missing []canonical.Capability
	detail  string
}

// capabilityOf runs the Stage-1 correctness gate for one candidate.
//
// Two outcomes count as capable, and the difference between them is carried on
// the Scored rather than resolved here: a target that can serve the request
// UNCHANGED (exact), and one reachable only by walking a permitted degradation
// ladder. Both are capable; the second ranks behind every instance of the first,
// which mirrors provider.NegotiateRoute's two-pass walk so the target the router
// ranks first is the target negotiation actually picks.
func capabilityOf(src CapabilitySource, cand *compiledCandidate, order int, in Request) (Scored, capVerdict) {
	s := Scored{cand: cand, order: order, exact: true}

	// No capability source means no capability claims to check against. That
	// degrades toward keeping traffic flowing, which is correct for a signal
	// that is normally an in-memory map: a registry that has not loaded is a
	// deployment problem, not a per-request capability failure.
	if src == nil {
		return s, capVerdict{ok: true}
	}

	mc, known := src.Capabilities(cand.target.Provider, cand.target.Model)
	if !known {
		return s, capVerdict{reason: DropUnknownCandidate}
	}

	missing := canonical.Missing(mc, in.Canonical)
	overStop := mc.MaxStopSequences > 0 && len(in.Canonical.Stop) > mc.MaxStopSequences

	if len(missing) == 0 && !overStop {
		return s, capVerdict{ok: true}
	}

	// Pass two, per candidate: is every shortfall covered by a ladder the caller
	// or the operator actually permitted? Nothing here rewrites the request —
	// the router decides, negotiation executes (08 §6) — so this asks only
	// whether the rewrite WOULD be permitted.
	for _, m := range missing {
		if !in.Degradation.Permits(m) {
			return s, capVerdict{reason: DropCapabilityMissing, missing: missing}
		}
	}
	if overStop && !in.Degradation.AllowStopSequenceTruncation {
		return s, capVerdict{reason: DropStopSequences, detail: "over the target's stop-sequence limit"}
	}

	s.exact = false
	return s, capVerdict{ok: true}
}

// eligibilityOf runs the Stage-2 filter for one candidate.
//
// Every branch removes; none may admit. The nil-source behaviour is uniform and
// deliberate: an absent signal cannot exclude anything, because "the health
// feed is down" must not become a way to route to a target a working feed would
// have refused — and equally must not take the gateway down (08, Signals).
func eligibilityOf(
	s *Scored,
	eff *effective,
	sig Signals,
	fresh Freshness,
	now time.Time,
	in Request,
	stale *[]Staleness,
) (Drop, bool) {
	drop := func(r DropReason, detail string) (Drop, bool) {
		return Drop{Target: s.cand.target, Stage: StageEligible, Reason: r, Detail: detail}, true
	}

	// The caller's own narrowing is checked first: it is free, it is always
	// honored, and a candidate the caller excluded should not cost a signal read.
	if eff.excluded(s.cand) {
		return drop(DropExcludedByHint, "")
	}
	if !eff.providerPermitted(s.cand) {
		return drop(DropProviderNotPermitted, "")
	}
	if !eff.residencyPermitted(s.cand) {
		return drop(DropResidency, "")
	}

	if sig.Health != nil {
		h := sig.Health.Health(s.cand.target)
		noteStale(stale, "health", h.AsOf, fresh.Health, now)
		if h.State == HealthOpen {
			return drop(DropCircuitOpen, string(h.State))
		}
		s.health = h.Score
		s.recovering = h.Recovering || h.State == HealthHalfOpen
	}

	if sig.Budget != nil {
		b := sig.Budget.RemainingBudget(in.BudgetSubject, s.cand.target)
		noteStale(stale, "budget", b.AsOf, fresh.Budget, now)
		if b.Exhausted {
			return drop(DropBudgetExhausted, "")
		}
	}

	if sig.Latency != nil {
		l := sig.Latency.LatencyP95(s.cand.target)
		noteStale(stale, "latency", l.AsOf, fresh.Latency, now)
		if l.Known {
			s.latency, s.latencyKnown = l.P95, true
			// An unmeasured candidate is KEPT: absence of evidence that a target
			// is slow is not evidence that it is, and excluding unmeasured
			// targets would make a cold instance route to nothing.
			if eff.maxLatency > 0 && l.P95 > eff.maxLatency {
				return drop(DropLatencyBound, l.P95.String())
			}
		}
	}

	return Drop{}, false
}

// scoreCandidate gathers the remaining ranking metrics for a survivor.
//
// It runs only on candidates that passed Stage 2, so a price lookup is never
// paid for a target that was already excluded — and, more importantly, a ranker
// physically cannot reach a signal source, so no strategy can re-enter the
// filter it has already been past.
func scoreCandidate(s *Scored, sig Signals, f tokenFootprint, in Request, seed uint64) {
	s.weight, s.weighted = s.cand.weight, s.cand.weighted
	s.tier = s.cand.tier
	s.jitter = uint32(mix(mix(seed, jitterSalt), s.cand.key))

	if sig.Prices == nil {
		return
	}
	p, ok := sig.Prices.Price(s.cand.target)
	if !ok {
		// Unpriced ranks last and is never dropped: a missing price row says
		// nothing about whether the target can serve the request, and excluding
		// it would let a price-table gap silently shrink a workload's redundancy.
		return
	}

	maxOut := 0
	if sig.Capabilities != nil {
		if mc, known := sig.Capabilities.Capabilities(s.cand.target.Provider, s.cand.target.Model); known {
			maxOut = mc.MaxOutputTokens
		}
	}
	s.costMicro = int64(estimateCost(p, f, maxOut))
	s.costKnown = true
}

// applyPreferThenPin folds the two reorderings that outrank the strategy.
//
// Returns true when a PIN took position 1, which is the one case stickiness must
// not override: a pin is a manual assertion made during an incident, and a hash
// of a conversation id is not grounds to overrule it.
func applyPreferThenPin(eff *effective, cands []Scored) bool {
	applyPrefer(eff, cands)
	if eff.pin == nil {
		return false
	}
	return applyPin(cands, *eff.pin)
}

// shapePlan turns the ranked survivors into the plan, recording what policy
// chose not to plan for.
//
// Both exclusions here are POLICY decisions about a viable candidate, which is a
// different fact from incapable or unhealthy and is recorded as its own funnel
// stage (StagePlan). An operator asking "why is this canary getting no traffic?"
// gets zero_weight, not silence.
func shapePlan(cands []Scored, pol *compiledPolicy, strategy StrategyName) ([]Planned, []Drop) {
	var drops []Drop

	max := pol.fallback.MaxCandidates
	if max <= 0 {
		max = len(cands)
	}

	plan := make([]Planned, 0, min(len(cands), max))
	for i := range cands {
		s := &cands[i]

		// A zero-weight candidate is the final state of a completed cutover: it
		// is still configured, still healthy, and deliberately gets nothing.
		if pol.weighted && s.weighted && s.weight == 0 {
			drops = append(drops, Drop{
				Target: s.cand.target, Stage: StagePlan, Reason: DropZeroWeight,
			})
			continue
		}

		if len(plan) >= max {
			drops = append(drops, Drop{
				Target: s.cand.target, Stage: StagePlan, Reason: DropBeyondMaxCandidates,
			})
			continue
		}

		plan = append(plan, Planned{
			Target:        s.cand.target,
			Reason:        positionReason(len(plan), strategy),
			EstimatedCost: cost.Money(s.costMicro),
			CostKnown:     s.costKnown,
			Degraded:      !s.exact,
		})
	}
	return plan, drops
}

// positionReason names why a candidate holds its position: the strategy at
// position 1, a fallback rank after it (08 §2).
//
// The distinction is not cosmetic. Position 1 is a CHOICE the strategy made and
// is the thing to question when the cost is surprising; positions 2+ are the
// failover order, and attributing them to the strategy would invite an operator
// to tune a strategy over a decision it did not make.
func positionReason(i int, strategy StrategyName) string {
	if i == 0 {
		return string(strategy)
	}
	return "fallback"
}

func noteStale(out *[]Staleness, signal string, asOf time.Time, bound time.Duration, now time.Time) {
	// A zero AsOf means the source does not timestamp its readings. That is not
	// staleness — it is an absent claim — and reporting it as stale on every
	// request would bury the real ones.
	if asOf.IsZero() || bound <= 0 {
		return
	}
	if age := now.Sub(asOf); age > bound {
		*out = append(*out, Staleness{Signal: signal, Age: age, Bound: bound})
	}
}

// priceVersion reports the table version the plan's estimates came from, so a
// ranking can be reproduced from the same table (15 §4.2).
func priceVersion(src PriceSource, plan []Planned) string {
	if src == nil || len(plan) == 0 {
		return ""
	}
	if p, ok := src.Price(plan[0].Target); ok {
		return p.Version
	}
	return ""
}

// stickySeed hashes the stability key, or returns zero when the request carries
// none. Zero is the "not sticky" signal throughout, which is why the key is
// hashed here and the key ITSELF never reaches the decision — it is caller data,
// and the decision record flows to telemetry (08 §9).
func stickySeed(spec StickySpec, meta map[string]string) uint64 {
	key := stickyKeyFor(spec, meta)
	if key == "" {
		return 0
	}
	// Salted so a stability key and a request id that happened to be equal
	// would not produce the same draw.
	return mix(mix(0, "\x04sticky"), key)
}
