package routing

import (
	"slices"
	"time"
)

// Strategies are RANKING functions over the ELIGIBLE set (08-routing-engine §3).
//
// The invariant that makes the whole design safe: a strategy never changes
// MEMBERSHIP, only ORDER. Filtering already decided who is in the set (funnel.go)
// and no strategy, however aggressive its optimization, can add to it. That is
// what structurally guarantees no optimization can select an incapable,
// unhealthy, over-budget, or residency-violating target — the guarantee is a
// property of where the code runs, not of every ranker remembering to check.
//
// # Why a registry and not a switch
//
// Strategy is DATA: a policy names a strategy string and the registry resolves
// it (ADR-0008). A switch statement would mean every new strategy edits a
// function in the middle of the router, and would make a strategy something only
// this package can define. With a registry, adding `predictive` later — the
// roadmap layer of 08 §11 that must rank WITHIN eligible and never dissolve the
// filter — is a Register call, and the filter it is forbidden to touch is not
// even reachable from a Ranker.

// StrategyName is the configured identifier of a ranking function.
type StrategyName string

// The built-in strategies of 08 §3.1.
const (
	// StrategyCheapest ranks ascending by estimated unit cost for this request.
	// Gives up latency predictability.
	StrategyCheapest StrategyName = "cheapest-capable"

	// StrategyLowestLatency ranks ascending by observed p95. Gives up cost
	// control.
	StrategyLowestLatency StrategyName = "lowest-latency"

	// StrategyAvailabilityWeighted ranks by blended health so traffic tilts
	// toward the currently-healthiest target. Gives up determinism.
	StrategyAvailabilityWeighted StrategyName = "availability-weighted"

	// StrategyCapabilityFirst ranks by the operator's configured quality tier,
	// then by cost. Gives up cost predictability, deliberately.
	StrategyCapabilityFirst StrategyName = "capability-first"

	// StrategyResidency denotes a policy whose defining property is a hard
	// residency constraint, with cost as the secondary ranker over the compliant
	// survivors. The constraint itself is enforced as a Stage-2 FILTER, not here
	// (08 §3.1) — this name exists because operators think of "the EU policy" as
	// a first-class thing.
	StrategyResidency StrategyName = "data-residency-constrained"

	// StrategyWeighted splits traffic by explicit fractional weights — the
	// migration and experimentation mechanism of 08 §8.
	StrategyWeighted StrategyName = "weighted"

	// StrategyCanary is an alias for weighted, because a 95/5 split and a canary
	// are the same mechanism and operators name it both ways.
	StrategyCanary StrategyName = "canary"

	// StrategyPinned forces one target to position 1, bypassing ranking. It
	// still passes every filter (08 §3.1).
	StrategyPinned StrategyName = "pinned"

	// StrategyConfiguredOrder is the floor: the pool's configured order, which
	// needs no live signal to compute. It is the global default so a gateway
	// with no health, price, or latency source still routes deterministically
	// rather than arbitrarily.
	StrategyConfiguredOrder StrategyName = "configured-order"
)

// Scored is one eligible candidate with every metric a ranker may read, all
// gathered once by the funnel.
//
// Metrics are collected before ranking rather than pulled by each ranker so that
// a signal is read exactly once per candidate per request no matter how many
// comparators the strategy composes — and so that a ranker physically cannot
// reach a signal source and re-enter the filter.
type Scored struct {
	cand *compiledCandidate

	// order is the candidate's index in the configured pool. It is the final,
	// total tiebreaker: without it two candidates equal on every metric would
	// order by whatever the sort happened to do, and a decision that is not
	// reproducible from its inputs is not auditable (08 §10).
	order int

	// exact is true when the target can serve the request UNCHANGED. A candidate
	// reachable only through a permitted degradation ladder (06 §3.5) is still
	// capable, but ranks behind every exact one — mirroring NegotiateRoute's
	// two-pass walk, so the target the router ranks first is the target
	// negotiation actually picks.
	exact bool

	costMicro int64
	costKnown bool

	latency      time.Duration
	latencyKnown bool

	health     int
	recovering bool

	weight   int
	weighted bool

	tier int

	// jitter is a per-request, per-candidate hash. It breaks ties differently on
	// each request so tied candidates receive traffic PROPORTIONALLY across the
	// fleet instead of every instance piling onto the same "cheapest" target
	// (08 §9's correlated tie-breaking).
	jitter uint32
}

// Target is the concrete target this candidate names.
func (s Scored) Target() Target { return s.cand.target }

// RankContext carries the per-request inputs a ranker may consult.
type RankContext struct {
	// Seed is the per-request hash seed behind jitter and weighted draws.
	Seed uint64

	// StickySeed is the stability key's hash, zero when the request carries none.
	StickySeed uint64

	// Cost is the policy's cost-estimation tuning (08 §7).
	Cost CostPolicy

	Now time.Time
}

// Ranker orders the eligible set in place.
//
// The contract, and it is enforced by construction rather than by convention:
// Rank receives a slice it may PERMUTE and nothing else. It cannot append,
// cannot reach a signal source, and cannot see the drops the funnel recorded —
// so "a strategy changed membership" is not a bug that can be written here.
type Ranker interface {
	Name() StrategyName
	Rank(rc *RankContext, cands []Scored)
}

// Comparator orders two scored candidates: negative if a ranks first.
type Comparator func(rc *RankContext, a, b *Scored) int

// CompareRanker builds a Ranker from one comparator, wrapping it in the ordering
// prelude and postlude every strategy shares.
//
// The prelude and postlude are not the strategy's business and must not be
// re-implemented by each one:
//
//   - PRELUDE: exact-capable before degradation-capable. This is a consequence
//     of the FILTER (a degraded request is a weaker answer), not a preference,
//     so no strategy gets to trade it away.
//   - POSTLUDE: hash jitter, then configured order. Jitter is the anti-hotspot
//     measure of 08 §9; configured order makes the result total and therefore
//     reproducible.
type CompareRanker struct {
	N   StrategyName
	Cmp Comparator
}

// Name implements Ranker.
func (r CompareRanker) Name() StrategyName { return r.N }

// Rank implements Ranker.
func (r CompareRanker) Rank(rc *RankContext, cands []Scored) {
	slices.SortStableFunc(cands, func(a, b Scored) int {
		if c := compareExactness(&a, &b); c != 0 {
			return c
		}
		// A just-recovered target is eligible but deprioritized (08 §5, §9).
		// Ranking it first would aim all the traffic that had moved away back at
		// a provider that has only just stopped failing, and re-trip it.
		if c := compareRecovering(&a, &b); c != 0 {
			return c
		}
		if r.Cmp != nil {
			if c := r.Cmp(rc, &a, &b); c != 0 {
				return c
			}
		}
		return compareTiebreak(&a, &b)
	})
}

// Compose chains comparators, using each only to break the previous one's ties.
//
// This is how 08 §3.1's composite strategies are expressed without a bespoke
// type each: `capability-first` is tier-then-cost, `data-residency-constrained`
// is cost-then-latency over the residency-compliant survivors the filter left.
func Compose(name StrategyName, cmps ...Comparator) CompareRanker {
	return CompareRanker{N: name, Cmp: func(rc *RankContext, a, b *Scored) int {
		for _, cmp := range cmps {
			if c := cmp(rc, a, b); c != 0 {
				return c
			}
		}
		return 0
	}}
}

func compareExactness(a, b *Scored) int {
	switch {
	case a.exact == b.exact:
		return 0
	case a.exact:
		return -1
	default:
		return 1
	}
}

func compareRecovering(a, b *Scored) int {
	switch {
	case a.recovering == b.recovering:
		return 0
	case a.recovering:
		return 1
	default:
		return -1
	}
}

func compareTiebreak(a, b *Scored) int {
	if a.jitter != b.jitter {
		if a.jitter < b.jitter {
			return -1
		}
		return 1
	}
	return a.order - b.order
}

// cmpCost ranks ascending by estimated cost, within a tolerance band (08 §7).
//
// Two subtleties, both load-bearing:
//
//   - An UNPRICED candidate ranks last but is never dropped. A missing price row
//     says nothing about whether the target can serve the request, and excluding
//     it would let a price-table gap silently shrink a workload's redundancy.
//     (The limiter's cost CEILING fails closed on the same gap — correctly, and
//     for a different reason: a ceiling that cannot evaluate itself is not being
//     enforced, while a rank that cannot evaluate itself is merely unordered.)
//   - Costs within the tolerance band compare EQUAL, so ranking falls through to
//     the next comparator. 08 §7 is explicit that the output-token estimate
//     cannot resolve sub-cent differences, and pretending otherwise produces a
//     confident order over noise.
func cmpCost(rc *RankContext, a, b *Scored) int {
	switch {
	case a.costKnown && !b.costKnown:
		return -1
	case !a.costKnown && b.costKnown:
		return 1
	case !a.costKnown:
		return 0
	}
	if withinTolerance(a.costMicro, b.costMicro, rc.Cost.TieTolerancePercent) {
		return 0
	}
	if a.costMicro < b.costMicro {
		return -1
	}
	return 1
}

// withinTolerance reports whether two costs are close enough to call equal. The
// comparison is integer cross-multiplication: these are money values and
// introducing a float ratio here would be the one place a rounding difference
// could order two candidates differently on two instances.
func withinTolerance(a, b int64, pct int) bool {
	if a == b {
		return true
	}
	if pct <= 0 {
		return false
	}
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	larger := a
	if b > larger {
		larger = b
	}
	return diff*100 <= larger*int64(pct)
}

// cmpLatency ranks ascending by observed p95. A candidate with no reading ranks
// after every measured one but is never dropped — absence of evidence that a
// target is slow is not evidence that it is, and a cold instance whose latency
// table is empty must still route.
func cmpLatency(_ *RankContext, a, b *Scored) int {
	switch {
	case a.latencyKnown && !b.latencyKnown:
		return -1
	case !a.latencyKnown && b.latencyKnown:
		return 1
	case !a.latencyKnown:
		return 0
	case a.latency < b.latency:
		return -1
	case a.latency > b.latency:
		return 1
	}
	return 0
}

// cmpHealth ranks descending by blended health score (08 §3.1).
func cmpHealth(_ *RankContext, a, b *Scored) int {
	if a.health != b.health {
		return b.health - a.health
	}
	return 0
}

// cmpTier ranks ascending by the operator's configured quality tier.
func cmpTier(_ *RankContext, a, b *Scored) int { return a.tier - b.tier }

// Strategies is the strategy registry: the data-to-code binding of ADR-0008.
type Strategies struct {
	m map[StrategyName]Ranker
}

// NewStrategies builds an empty registry.
func NewStrategies() *Strategies { return &Strategies{m: map[StrategyName]Ranker{}} }

// DefaultStrategies returns a registry holding the built-ins of 08 §3.1.
func DefaultStrategies() *Strategies {
	s := NewStrategies()
	s.Register(CompareRanker{N: StrategyConfiguredOrder})
	s.Register(CompareRanker{N: StrategyCheapest, Cmp: cmpCost})
	s.Register(CompareRanker{N: StrategyLowestLatency, Cmp: cmpLatency})
	s.Register(Compose(StrategyAvailabilityWeighted, cmpHealth, cmpLatency))
	// Tier first, then cost: 08 §3.1's "rank by quality tier, then break ties by
	// cost or latency". Cost is the tiebreaker rather than latency because the
	// workload that asked for capability-first has already declared latency
	// secondary.
	s.Register(Compose(StrategyCapabilityFirst, cmpTier, cmpCost))
	// Residency is a FILTER; what makes this a distinct strategy is only which
	// secondary ranker applies to the compliant survivors.
	s.Register(Compose(StrategyResidency, cmpCost, cmpLatency))
	s.Register(weightedRanker{n: StrategyWeighted})
	s.Register(weightedRanker{n: StrategyCanary})
	s.Register(pinnedRanker{})
	return s
}

// Register adds or replaces a strategy. Replacing is permitted so a deployment
// can substitute its own implementation of a named strategy without forking the
// router.
func (s *Strategies) Register(r Ranker) { s.m[r.Name()] = r }

// Lookup resolves a strategy name.
func (s *Strategies) Lookup(n StrategyName) (Ranker, bool) {
	r, ok := s.m[n]
	return r, ok
}

// Names lists every registered strategy, sorted.
func (s *Strategies) Names() []StrategyName {
	out := make([]StrategyName, 0, len(s.m))
	for n := range s.m {
		out = append(out, n)
	}
	slices.Sort(out)
	return out
}
