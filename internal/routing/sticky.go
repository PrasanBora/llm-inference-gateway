package routing

// Determinism, stickiness, and fairness (08-routing-engine §9).
//
// The default is stateless and per-request: each request is routed independently
// from current signals. That default is what lets the router adapt instantly to
// health and price changes and needs no shared session state, and it should be
// left alone unless cross-request consistency has a concrete value — typically a
// multi-turn conversation where two providers' tool-calling dialects or response
// styles differ subtly even though the canonical form normalizes the wire shape.
//
// # Hashed, not stored
//
// Stickiness is a HASH of a stability key mapped onto the candidate list, never a
// session→target table. That keeps the request path stateless (ADR-0002) while
// making the output stable for a given key, and it means a fleet of N instances
// agrees on where a conversation goes without any of them coordinating.
//
// The mapping is rendezvous (highest-random-weight) hashing rather than a
// modulo over the list, and the difference matters exactly when a candidate
// drops out: with modulo, removing one candidate reshuffles EVERY key; with
// rendezvous, only the keys that pointed at the removed candidate move. Sticky
// routing whose whole value is stability must not lose stability across the
// event it exists to survive.
//
// # Stickiness yields to correctness
//
// The hash runs over the ELIGIBLE set, which is to say after the filter. If the
// target a conversation used to land on has an open circuit or an exhausted
// budget, it is simply not in the slice and the key rehashes onto what remains.
// Stickiness is a preference, subordinate to the Stage-2 filter, exactly like
// every other preference in this design.

// stickyDamping is the default score multiplier, in percent, applied to a
// just-recovered target's rendezvous weight.
//
// It is the stickiness half of 08 §9's thundering-herd mitigation. When a
// popular target's circuit closes, every conversation that had been rehashed
// away from it would otherwise snap back in the same instant and re-trip it.
// Damping the weight means the keys return gradually as the target leaves its
// recovery window, which combines with the breaker's own gradual re-admission
// ramp instead of fighting it.
const stickyDamping = 25

// stickyKeyFor extracts the stability key from a request's metadata.
//
// Metadata rather than a dedicated field because the key is workload-specific —
// a conversation id, a session id, a document id — and 05 §5.1 already carries
// caller-supplied attribution there. The policy names WHICH metadata field, so
// two workloads can be sticky on different things through the same gateway.
func stickyKeyFor(spec StickySpec, meta map[string]string) string {
	if !spec.Enabled || spec.Key == "" {
		return ""
	}
	return meta[spec.Key]
}

// applySticky promotes the rendezvous-selected candidate to position 1.
//
// It runs AFTER the strategy has ranked, and deliberately changes only position
// 1: the tail keeps the strategy's order, so a sticky request that fails over
// still falls back to the cheapest (or fastest, or healthiest) alternative the
// policy would have chosen anyway. Discarding the whole ranking for a hash would
// throw away the strategy on every sticky request.
//
// Returns true when a sticky choice was made, which the decision records so
// "why did this request not go to the cheapest target?" has an answer (§10).
func applySticky(cands []Scored, seed uint64, dampingPct int) bool {
	if len(cands) < 2 || seed == 0 {
		return false
	}
	if dampingPct <= 0 || dampingPct > 100 {
		dampingPct = stickyDamping
	}

	// Only exact-capable candidates are sticky targets. Pinning a conversation
	// to a target that can only serve it in degraded form would make the
	// degradation persistent rather than incidental.
	best := -1
	var bestScore uint64
	for i := range cands {
		if !cands[i].exact {
			continue
		}
		score := mix(seed, cands[i].cand.key)
		if cands[i].recovering {
			// Integer scaling, not a float multiply: the whole point of the hash
			// is that every instance in the fleet computes the same number.
			score = score / 100 * uint64(dampingPct)
		}
		if best < 0 || score > bestScore {
			best, bestScore = i, score
		}
	}
	if best <= 0 {
		return best == 0
	}
	promote(cands, best)
	return true
}
