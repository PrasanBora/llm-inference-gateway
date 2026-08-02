package routing

import "slices"

// Weighted and shadow traffic (08-routing-engine §8).
//
// This is the mechanism that makes provider migration a sequence of reversible
// config edits rather than a project — the resolution of 01 Scenario E, where
// moving a workload to a better provider was a two-quarter, eleven-service,
// six-team migration. The recipe the section prescribes is
//
//	shadow to validate  →  weighted-ramp to migrate  →  pin if you must freeze
//
// and every step is a `weight:` or `sample_rate:` edit that hot-reloads. If any
// signal degrades at any step the remedy is to lower the weight back: an instant
// rollback with no deploy and no caller change.
//
// # Why the draw is a hash and not a random number
//
// A per-request hash of the request id is deterministic given its input, so a
// decision is reproducible from the record of it — which is what makes a canary
// auditable ("was the 5% weight actually honored?" is a countable question, and
// "why did THIS request go to the new provider?" has an answer). A math/rand
// draw would give the same distribution and none of that. It is also allocation
// free, which a seeded source per request would not be.

// FNV-1a constants. The hash is written out rather than taken from hash/fnv
// because the standard constructor returns an interface, and that one allocation
// per request buys nothing at these input sizes.
const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

// hashString is FNV-1a over a string, allocation free.
func hashString(s string) uint64 {
	h := fnvOffset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

// mix folds a string into an existing seed, so one request seed can derive
// independent draws (jitter, weighted selection, each shadow's sample) without
// them correlating: a request that lands on the canary must not thereby also be
// the one that gets shadowed.
func mix(seed uint64, s string) uint64 {
	h := seed ^ fnvOffset64
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	// A final avalanche step, because FNV's low bits are weak and both the
	// weighted draw (modulo) and the shadow sample (low 32 bits) read exactly
	// those bits.
	h ^= h >> 33
	h *= 0xff51afd7ed558ccd
	h ^= h >> 33
	return h
}

// weightedSalt and shadowSalt separate the two draws derived from one seed.
const (
	weightedSalt = "\x01weighted"
	shadowSalt   = "\x02shadow"
	jitterSalt   = "\x03jitter"
)

// weightedRanker implements the `weighted` / `canary` strategy.
type weightedRanker struct{ n StrategyName }

func (w weightedRanker) Name() StrategyName { return w.n }

// Rank puts the drawn winner at position 1 and orders the remainder by weight.
//
// The remainder still has to be ordered, and by weight descending is the only
// defensible choice: the plan is also the failover plan, and if the primary
// fails the next-best place to send the request is wherever policy said most of
// the traffic belongs. Ordering the tail by the draw instead would make failover
// order vary per request for no operational benefit.
//
// A weighted split intentionally sends some requests to a target that is not the
// single best choice — that is the whole point of controlled exposure, and it is
// what the strategy gives up (08 §3.1).
func (w weightedRanker) Rank(rc *RankContext, cands []Scored) {
	if len(cands) < 2 {
		return
	}

	slices.SortStableFunc(cands, func(a, b Scored) int {
		if c := compareExactness(&a, &b); c != 0 {
			return c
		}
		if a.weight != b.weight {
			return b.weight - a.weight
		}
		return compareTiebreak(&a, &b)
	})

	// Only the exact-capable head participates in the draw. A candidate
	// reachable only through a degradation ladder is a fallback, not a share of
	// the split, and letting it win the draw would hand a caller a weaker answer
	// because a die came up a certain way.
	head := 0
	for head < len(cands) && cands[head].exact {
		head++
	}
	if head == 0 {
		head = len(cands)
	}

	total := 0
	for i := 0; i < head; i++ {
		total += cands[i].weight
	}
	if total <= 0 {
		return
	}

	draw := mix(rc.Seed, weightedSalt) % uint64(total)
	acc := uint64(0)
	for i := 0; i < head; i++ {
		acc += uint64(cands[i].weight)
		if draw < acc {
			promote(cands, i)
			return
		}
	}
}

// promote moves index i to the front, preserving the relative order of
// everything it passes. A rotation rather than a swap, because the tail is the
// failover order and a swap would randomly demote whatever had been first.
func promote(cands []Scored, i int) {
	if i <= 0 {
		return
	}
	winner := cands[i]
	copy(cands[1:i+1], cands[:i])
	cands[0] = winner
}

// pinnedRanker implements `pinned` / `override`.
//
// The pin is applied AFTER the shared prelude, not instead of it, so a pinned
// target that is only reachable through a degradation ladder does not jump ahead
// of a candidate that can serve the request intact. Everything else about a pin
// is absolute: it is a manual assertion that overrides the router's judgment,
// including the just-recovered deprioritization, because an operator pinning
// during an incident means it.
//
// What a pin can never do is bypass a FILTER. A pin to an incapable,
// unhealthy-open, over-budget, or residency-violating target simply is not in
// the eligible set by the time this runs, so the pin finds nothing to promote
// and the plan falls back to the rest of the ranking (08 §3.1).
type pinnedRanker struct{}

func (pinnedRanker) Name() StrategyName { return StrategyPinned }

func (pinnedRanker) Rank(rc *RankContext, cands []Scored) {
	CompareRanker{N: StrategyPinned}.Rank(rc, cands)
}

// applyPin hoists the policy's or the caller's pinned target to position 1.
//
// It is a function on the plan rather than part of pinnedRanker because a pin
// can arrive from precedence rank 1 (a caller override) under ANY strategy, not
// only under `pinned` — and in that case it must still be subordinate to every
// filter, which it is, because by here the slice contains only eligible targets.
func applyPin(cands []Scored, pin Target) bool {
	for i := range cands {
		if cands[i].cand.target == pin {
			promote(cands, i)
			return true
		}
	}
	return false
}

// compiledShadow is a shadow spec with its sampling threshold pre-scaled.
//
// The float→integer conversion happens at compile time so the request path
// compares two integers. A per-request float division would be a rounding
// question on the hot path, and "was the 5% honored?" deserves an exact answer.
type compiledShadow struct {
	target Target
	key    string

	// threshold is sample_rate scaled to the 32-bit draw space. A request is
	// shadowed when its derived draw falls below it.
	threshold uint64
}

const shadowDrawSpace = 1 << 32

// selectShadow returns the shadow targets this request should be mirrored to.
//
// The router SELECTS shadows; it never calls them. Mirroring the request and
// discarding the response is the execution layer's job, exactly as walking the
// primary plan is — the router decides, it does not call (08 §6). Shadow targets
// are carried on the decision SEPARATELY from the plan and must never be
// appended to it: a shadow that could be failed over to would be a target the
// caller was never supposed to be exposed to.
func selectShadow(shadows []compiledShadow, seed uint64) []Target {
	if len(shadows) == 0 {
		return nil
	}
	var out []Target
	for i := range shadows {
		s := &shadows[i]
		if s.threshold == 0 {
			continue
		}
		if mix(mix(seed, shadowSalt), s.key)&(shadowDrawSpace-1) < s.threshold {
			if out == nil {
				out = make([]Target, 0, len(shadows))
			}
			out = append(out, s.target)
		}
	}
	return out
}
