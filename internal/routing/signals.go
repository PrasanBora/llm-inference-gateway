package routing

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
)

// The signals the router consumes (08-routing-engine §5).
//
// One rule governs every interface in this file: the router makes NO NETWORK
// CALL to decide where to make a network call. Every signal is read from a local
// in-process snapshot that the component owning the ground truth refreshes OUT OF
// BAND. That is not an optimization — a router that round-trips to a metrics
// store or a budget ledger to rank three candidates has spent more of the
// NFR-LAT-001 budget deciding than the decision can possibly save.
//
// The consequence is bounded staleness, and the design accepts it explicitly:
// "a circuit that tripped 500ms ago and is not yet reflected simply means one
// request may be routed to a target that then fails and is caught by failover —
// a self-correcting miss, not a correctness violation" (08 §5). What the design
// does NOT accept is staleness that nobody can see, so every reading carries an
// AsOf and the decision records which signals were read past their freshness
// bound (§10).
//
// Interfaces rather than concrete types because the router must be testable
// without a breaker, a price table, and a limiter standing behind it — and
// because the freshness discipline is a property of the READ, not of any one
// producer.

// Freshness bounds how old a signal may be before its use is recorded as stale.
//
// A bound is a REPORTING threshold, never a blocking one. Exceeding it does not
// make the router wait for a fresher value — there is nothing to wait for on the
// request path — it makes the router say so in the decision. The bounds differ by
// two orders of magnitude between signals because their tolerance genuinely does:
// a latency percentile minutes old still ranks correctly, while a circuit state
// minutes old is describing a different outage.
type Freshness struct {
	Health  time.Duration `yaml:"health"`
	Latency time.Duration `yaml:"latency"`
	Budget  time.Duration `yaml:"budget"`
	Price   time.Duration `yaml:"price"`
}

// Default freshness bounds, per the freshness column of 08 §5.
const (
	defaultHealthFreshness  = 15 * time.Second
	defaultLatencyFreshness = 5 * time.Minute
	defaultBudgetFreshness  = 30 * time.Second
	defaultPriceFreshness   = 48 * time.Hour
)

func (f Freshness) withDefaults() Freshness {
	if f.Health <= 0 {
		f.Health = defaultHealthFreshness
	}
	if f.Latency <= 0 {
		f.Latency = defaultLatencyFreshness
	}
	if f.Budget <= 0 {
		f.Budget = defaultBudgetFreshness
	}
	if f.Price <= 0 {
		f.Price = defaultPriceFreshness
	}
	return f
}

// Staleness records one signal read past its freshness bound (08 §5, §10).
//
// It is carried on the decision rather than logged here because the question it
// answers — "was this route chosen on stale information?" — is only ever asked
// about a specific request, after the fact.
type Staleness struct {
	Signal string
	Age    time.Duration
	Bound  time.Duration
}

// CapabilitySource is the provider registry's capability index (06 §3).
//
// *provider.Registry satisfies it directly. It is the CAPABLE filter's only
// input and the one signal that is effectively free: an in-memory map read
// refreshed on registry change, not per request.
type CapabilitySource interface {
	Capabilities(provider, model string) (canonical.ModelCapabilities, bool)
	All() []canonical.ModelCapabilities
}

// HealthState mirrors the circuit-breaker vocabulary of 12 §2 deliberately.
//
// The strings are the breaker's own so a routing drop reason and a breaker state
// gauge describing the same target read identically. Inventing a second
// vocabulary here would mean an operator correlating "why was this skipped?"
// against the breaker dashboard has to translate between them.
type HealthState string

const (
	// HealthUnknown means no health has been observed for this target yet. It is
	// treated as ELIGIBLE: a target nobody has called is not a target known to be
	// bad, and excluding it would make a cold instance unable to route at all.
	HealthUnknown HealthState = "unknown"

	// HealthClosed is healthy and conducting traffic.
	HealthClosed HealthState = "closed"

	// HealthOpen is tripped. An OPEN circuit means known-bad and is the one
	// health verdict that removes a candidate from the ELIGIBLE set (08 §3.3).
	HealthOpen HealthState = "open"

	// HealthHalfOpen is measuring recovery. Eligible but deprioritized (08 §5,
	// §9) — it is allowed to serve, but ranking it first would aim the full
	// pending load at a provider that has just admitted it might be back.
	HealthHalfOpen HealthState = "half_open"
)

// Health is a target's live health as the router sees it.
type Health struct {
	State HealthState

	// Score is a blended health figure in [0,100] — the availability-weighted
	// ranker's input (08 §4). 100 is "no observed failures".
	Score int

	// Recovering marks a target that has just come back. It is separate from
	// State because the thundering-herd mitigation of 08 §9 must apply through
	// the Half-Open → Closed transition, not stop at it: a target restored to
	// position 1 the instant its circuit closes is a target about to re-trip.
	Recovering bool

	AsOf time.Time
}

// HealthSource reports live per-target health for the eligibility filter.
//
// The read MUST be O(1) against process memory (08 §5). The breaker's own
// Allow() is deliberately NOT the surface used here: Allow consumes a half-open
// probe permit, and the router is a reader of health, never a mutator of it
// (08 §3.3). The breaker is gated again at attempt time by the reliability layer
// (11 §3 contract 3), which is where a permit belongs.
type HealthSource interface {
	Health(t Target) Health
}

// Latency is an observed latency percentile for a target.
type Latency struct {
	Known bool
	P95   time.Duration
	AsOf  time.Time
}

// LatencySource reports observed latency percentiles (08 §5).
//
// "Periodically pushed into an in-process table; router reads the snapshot,
// never queries a metrics store inline."
type LatencySource interface {
	LatencyP95(t Target) Latency
}

// Price is a target's current price row, for cost-aware ranking (§7).
//
// The whole cost.Rate is carried rather than two extracted numbers so the
// estimate is computed by the same exported arithmetic that meters the actual
// spend (15 §4.3). Re-deriving per-million-token math here would give the
// gateway two implementations of what a token costs, and the one place they
// could disagree is the comparison FinOps uses to check that routing's estimates
// track the invoice.
type Price struct {
	Rate    cost.Rate
	Version string
	AsOf    time.Time
}

// PriceSource reports the live price table's row for a target.
//
// Prices are looked up "as of now" by construction: the router is deciding what
// a call about to be made will cost. Pricing a HISTORICAL record against the
// table version it was stamped with is metering's job (15 §4.2) and deliberately
// not expressible here — a router that could price the past would invite ranking
// against a rate that is no longer offered.
type PriceSource interface {
	Price(t Target) (Price, bool)
}

// Budget is a caller's remaining allowance against one target.
type Budget struct {
	// Known distinguishes "measured and there is room" from "no reading".
	Known bool

	// Exhausted is the only field that removes a candidate. It is deliberately a
	// verdict rather than a number: the router reads REMAINING budget, it does
	// not decrement it, and reproducing the limiter's arithmetic here would give
	// the gateway two places that decide what "over budget" means (08 §3.3).
	Exhausted bool

	Remaining int64
	AsOf      time.Time
}

// BudgetSource reports remaining budget from a fast local view (08 §5).
//
// Budget is the sensitive signal: a stale latency percentile is harmless, a
// stale budget risks overspend. The resolution is NOT a strongly-consistent read
// on the hot path — 09-rate-limiter resolves that tradeoff toward a conservative,
// eventually-consistent view that may briefly under-admit rather than overspend.
//
// The subject is passed pre-rendered because it is per REQUEST while the lookup
// is per CANDIDATE: rendering the principal inside the loop would allocate once
// per candidate to produce the same string every time.
type BudgetSource interface {
	RemainingBudget(subject string, t Target) Budget
}

// ResidencySource reports the residency tags a deployment satisfies (08 §5).
//
// It is consulted at COMPILE time, not per request, which is the correct
// freshness class for it: residency is a property of where a deployment lives,
// it changes on a deploy, and a per-request lookup would pay a map read on every
// candidate for data that has not moved since the process started.
type ResidencySource interface {
	ResidencyTags(t Target) []string
}

// Signals bundles the sources the router reads, with their freshness bounds.
//
// Every field is optional. A nil source means "this signal is unavailable", and
// the router degrades in the direction that keeps traffic flowing: an absent
// health source cannot mark anything unhealthy, an absent price source cannot
// rank by cost. It may never degrade in the direction that admits something a
// present source would have excluded — that would make removing a signal a way
// to bypass a correctness gate.
type Signals struct {
	Capabilities CapabilitySource
	Health       HealthSource
	Latency      LatencySource
	Prices       PriceSource
	Budget       BudgetSource
	Residency    ResidencySource

	Freshness Freshness
}

// ---------------------------------------------------------------------------
// In-process implementations
// ---------------------------------------------------------------------------

// BreakerHealth adapts the circuit breaker to the router's HealthSource (12 §7).
//
// It reads two things with two different freshness classes, which is why it is a
// type rather than a closure:
//
//   - Circuit STATE, live, per call. Breaker.State is an O(1) in-memory read and
//     is the surface 12 §7 names for exactly this use.
//   - A blended health SCORE, refreshed out of band by Refresh. The breaker's
//     Snapshot() allocates a slice and walks every target under its lock, so
//     calling it per request would put an O(targets) allocation on the latency
//     budget to produce a number that changes on a timescale of seconds.
type BreakerHealth struct {
	b *reliability.Breaker

	// scores is swapped wholesale by Refresh, so a request-path read is a single
	// atomic load with no lock and no chance of observing a half-built table.
	scores atomic.Pointer[map[string]healthScore]

	// recoveryWindow is how long after a circuit closes a target is still
	// treated as Recovering. 08 §9 requires a just-recovered target be
	// deprioritized rather than instantly restored to position 1; the breaker
	// exposes its own gradual re-admission ramp but not a "how far into it am I"
	// reading, so this window is the router-side proxy for it.
	recoveryWindow time.Duration
}

type healthScore struct {
	score      int
	recovering bool
	asOf       time.Time
}

// DefaultRecoveryWindow is how long a target counts as just-recovered.
const DefaultRecoveryWindow = 60 * time.Second

// NewBreakerHealth adapts a breaker. Refresh must be called periodically from a
// background loop for the blended score to be anything but 100.
func NewBreakerHealth(b *reliability.Breaker) *BreakerHealth {
	h := &BreakerHealth{b: b, recoveryWindow: DefaultRecoveryWindow}
	empty := map[string]healthScore{}
	h.scores.Store(&empty)
	return h
}

// WithRecoveryWindow overrides how long a closed target is treated as recovering.
func (h *BreakerHealth) WithRecoveryWindow(d time.Duration) *BreakerHealth {
	if d > 0 {
		h.recoveryWindow = d
	}
	return h
}

// Refresh rebuilds the blended score table from the breaker's snapshot.
//
// Call it from the same background loop that publishes breaker deltas. It is the
// out-of-band half of 08 §5: the expensive walk happens here, on a timer, and
// the request path pays one atomic pointer load.
func (h *BreakerHealth) Refresh(now time.Time) {
	snap := h.b.Snapshot()
	next := make(map[string]healthScore, len(snap))
	for _, s := range snap {
		score := 100 - s.FailPercent
		if score < 0 {
			score = 0
		}
		next[s.Key] = healthScore{
			score: score,
			// A target that was open within the recovery window is still
			// fragile even once it has closed.
			recovering: !s.OpenedAt.IsZero() && now.Sub(s.OpenedAt) < h.recoveryWindow,
			asOf:       now,
		}
	}
	h.scores.Store(&next)
}

// Health implements HealthSource.
func (h *BreakerHealth) Health(t Target) Health {
	state := h.b.State(reliability.Key{Provider: t.Provider, Model: t.Model, Region: t.Region})

	out := Health{Score: 100}
	switch state {
	case reliability.StateOpen:
		out.State = HealthOpen
	case reliability.StateHalfOpen:
		out.State = HealthHalfOpen
		out.Recovering = true
	case reliability.StateClosed:
		out.State = HealthClosed
	default:
		out.State = HealthUnknown
	}

	if sc, ok := (*h.scores.Load())[targetKey(t)]; ok {
		out.Score = sc.score
		out.Recovering = out.Recovering || sc.recovering
		out.AsOf = sc.asOf
	}
	return out
}

// LatencyTable is the in-process latency-percentile snapshot of 08 §5.
//
// Telemetry aggregation owns the ground truth and PUSHES into this table; the
// router only ever reads it. The whole map is replaced on publish rather than
// mutated in place so a reader never observes a partially-updated table and
// never takes a lock.
type LatencyTable struct {
	m atomic.Pointer[map[string]Latency]
}

// NewLatencyTable builds an empty table. Until something is published, every
// lookup reports Known=false and the lowest-latency ranker falls through to its
// tiebreaker rather than inventing an order.
func NewLatencyTable() *LatencyTable {
	t := &LatencyTable{}
	empty := map[string]Latency{}
	t.m.Store(&empty)
	return t
}

// Publish replaces the table wholesale.
func (t *LatencyTable) Publish(next map[string]Latency) {
	cp := make(map[string]Latency, len(next))
	for k, v := range next {
		cp[k] = v
	}
	t.m.Store(&cp)
}

// Set updates one target's percentile, copying the table. It is an out-of-band
// convenience for tests and low-frequency updates; a per-request writer would
// make the copy a hot-path cost.
func (t *LatencyTable) Set(target Target, p95 time.Duration, asOf time.Time) {
	cur := *t.m.Load()
	next := make(map[string]Latency, len(cur)+1)
	for k, v := range cur {
		next[k] = v
	}
	next[targetKey(target)] = Latency{Known: true, P95: p95, AsOf: asOf}
	t.m.Store(&next)
}

// LatencyP95 implements LatencySource.
func (t *LatencyTable) LatencyP95(target Target) Latency {
	return (*t.m.Load())[targetKey(target)]
}

// PriceTable adapts the cost package's hot-swappable price store (15 §4).
//
// A price change is therefore a config edit that immediately reshapes routing,
// with no code change — which is the property 08 §7 requires of cost-aware
// routing and the reason the price table is a signal rather than a constant.
type PriceTable struct {
	s *cost.Store
}

// NewPriceTable adapts a price store.
func NewPriceTable(s *cost.Store) *PriceTable { return &PriceTable{s: s} }

// Price implements PriceSource.
func (p *PriceTable) Price(t Target) (Price, bool) {
	tbl := p.s.Table()
	if tbl == nil {
		return Price{}, false
	}
	// The zero instant selects the newest effective row, which is a single map
	// read plus one comparison. Passing a real timestamp would walk the row
	// history to answer a question the router is not asking.
	r, ok := tbl.Lookup(t.Provider, t.Model, time.Time{})
	if !ok {
		return Price{}, false
	}
	return Price{Rate: r, Version: tbl.Version(), AsOf: tbl.PublishedAt()}, true
}

// BudgetView is the fast local budget view of 08 §5.
//
// It is populated out of band from the rate limiter's meters. The map key is a
// comparable struct rather than a concatenated string so a per-candidate lookup
// allocates nothing: joining two strings per candidate to index a map would be a
// per-request allocation for a read that answers "no" almost every time.
type BudgetView struct {
	mu sync.RWMutex
	m  map[budgetKey]Budget
}

type budgetKey struct {
	subject string
	target  string
}

// NewBudgetView builds an empty view. An empty view reports Known=false for
// every target, which keeps every candidate eligible — correct, because the
// limiter, not the router, is the authority that refuses an over-budget request.
func NewBudgetView() *BudgetView {
	return &BudgetView{m: map[budgetKey]Budget{}}
}

// Set records a subject's remaining allowance against a target.
func (v *BudgetView) Set(subject string, t Target, b Budget) {
	b.Known = true
	v.mu.Lock()
	defer v.mu.Unlock()
	v.m[budgetKey{subject: subject, target: targetKey(t)}] = b
}

// Clear drops a subject's recorded allowance against a target.
func (v *BudgetView) Clear(subject string, t Target) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.m, budgetKey{subject: subject, target: targetKey(t)})
}

// RemainingBudget implements BudgetSource.
func (v *BudgetView) RemainingBudget(subject string, t Target) Budget {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.m[budgetKey{subject: subject, target: targetKey(t)}]
}

// StaticResidency is an in-memory residency tag table, for deployments whose
// tags come from the provider registry rather than from routing config.
type StaticResidency map[string][]string

// ResidencyTags implements ResidencySource.
func (s StaticResidency) ResidencyTags(t Target) []string { return s[targetKey(t)] }
