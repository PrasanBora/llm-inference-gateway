package routing

import (
	"strings"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Precedence (08-routing-engine §4.4).
//
// Three policy inputs can apply to one request. Highest to lowest:
//
//	1  per-request hint / override   (canonical.RoutingHints)
//	2  team / product policy         (the principal's PolicyRef bundle)
//	3  global default                (the alias's policy, or the gateway default)
//
// Ranks 2 and 3 are resolved in policy.go by forPrincipal. This file owns rank 1,
// and rank 1 carries the asymmetry that the entire design leans on:
//
//	PRECEDENCE LETS A CALLER EXPRESS A STRONGER PREFERENCE, NEVER A WEAKER
//	GUARANTEE.
//
// A caller may NARROW the eligible set (exclude a provider, tighten a latency
// bound) and may REORDER within it (prefer a target, change the optimization
// axis). A caller may never WIDEN it: not past a policy constraint, not past a
// residency rule, and not onto a target their principal is not permitted.
//
// The asymmetry is encoded as a shape, not as a rule each hint remembers to
// obey. Every narrowing hint is folded into the effective constraint by taking
// the TIGHTER of the two values, so applying a hint can only ever shrink what
// follows; every reordering hint reaches the plan only after the filter has run,
// so it is handed a slice it cannot add to. A hint that would loosen something is
// therefore not "checked and rejected" in one place that could be forgotten — it
// has nowhere to take effect.
//
// Every hint's fate is recorded (HintNote), because a silently ignored override
// is indistinguishable to the caller from a broken gateway.

// HintAction is what became of a per-request hint.
type HintAction string

const (
	// HintApplied means the hint narrowed or reordered, and took effect.
	HintApplied HintAction = "applied"

	// HintIgnored means the hint named something not in the eligible set. It is
	// not an error: a preference for a target that is down is still a
	// preference, and failing the request over it would turn a hint into a
	// hard requirement the caller never asked for.
	HintIgnored HintAction = "ignored"

	// HintRefused means the hint asked for a WEAKER guarantee than policy gives
	// and was declined. This is the audit trail for the §4.4 asymmetry.
	HintRefused HintAction = "refused"
)

// HintNote records one hint's disposition (08 §4.4, §10).
type HintNote struct {
	Hint   string
	Value  string
	Action HintAction
	Reason string
}

// Scope prefixes the router reads off the principal (14 §4).
//
// Both are HARD, both are narrowing-only, and neither is expressible as a
// request hint — which is the point. They are properties of the credential, and
// a caller who could relax them from the request body would have made the
// credential's constraints advisory.
const (
	// ScopeResidencyPrefix declares the residency regime the principal's data
	// must stay within, e.g. "residency:eu". It is unioned with the policy's
	// residency constraint; the two together are what a candidate must satisfy.
	ScopeResidencyPrefix = "residency:"

	// ScopeProviderPrefix allowlists a provider, e.g. "provider:anthropic".
	// Holding ANY provider scope turns the set into an allowlist; holding none
	// means the principal is unrestricted by provider.
	ScopeProviderPrefix = "provider:"
)

// effective is the policy as it applies to ONE request, after precedence.
//
// It is built once per request and consumed by the funnel and the ranker. Note
// what it does not contain: any way to add a candidate. The pool is the compiled
// policy's, and this type can only ever describe additional reasons to remove
// one or a different order to try them in.
type effective struct {
	policy *compiledPolicy

	strategy StrategyName
	ranker   Ranker

	// requestCaps and policyCaps are kept separate rather than merged, so the
	// common case allocates nothing: merging two slices per request to iterate
	// them once is a pure cost.
	requestCaps []canonical.Capability
	policyCaps  []canonical.Capability

	// residency is the set of tags a candidate must declare. At most two exist —
	// one from policy, one from the principal — so a fixed array holds them
	// without allocating.
	residency  [2]string
	residencyN int

	// providers is the principal's provider allowlist; nil means unrestricted.
	providers []string

	maxLatency time.Duration

	exclude []string
	prefer  []string
	pin     *Target

	notes []HintNote
}

// resolveEffective folds precedence ranks 1 through 3 into one per-request view.
func resolveEffective(
	pol *compiledPolicy,
	req *canonical.Request,
	p auth.Principal,
	strategies *Strategies,
) (effective, error) {
	eff := effective{
		policy:      pol,
		strategy:    pol.strategy,
		ranker:      pol.ranker,
		requestCaps: canonical.RequiredCapabilities(req),
		policyCaps:  pol.constraints.RequiredCapabilities,
		pin:         pol.pin,
	}

	if pol.constraints.MaxLatencyMS > 0 {
		eff.maxLatency = time.Duration(pol.constraints.MaxLatencyMS) * time.Millisecond
	}
	if pol.residency != "" {
		eff.residency[eff.residencyN] = pol.residency
		eff.residencyN++
	}

	// Rank 2 continued: the credential's own hard constraints. These are read
	// from the principal rather than the request precisely so they cannot be
	// restated — or contradicted — by the payload (05 §3).
	if pol.constraints.RequireScope != "" && !p.HasScope(pol.constraints.RequireScope) {
		return eff, canonical.Newf(canonical.CodePermissionDenied,
			"policy %q requires scope %q, which this principal does not hold",
			pol.id, pol.constraints.RequireScope)
	}
	for _, s := range p.Scopes {
		switch {
		case strings.HasPrefix(s, ScopeResidencyPrefix):
			tag := s[len(ScopeResidencyPrefix):]
			if tag != "" && tag != eff.residency[0] && eff.residencyN < len(eff.residency) {
				eff.residency[eff.residencyN] = tag
				eff.residencyN++
			}
		case strings.HasPrefix(s, ScopeProviderPrefix):
			eff.providers = append(eff.providers, s[len(ScopeProviderPrefix):])
		}
	}

	hints := req.Routing
	if hints == nil {
		return eff, nil
	}
	applyHints(&eff, hints, strategies)
	return eff, nil
}

// applyHints folds rank 1 in. Every branch either tightens a bound, records a
// reordering to apply after filtering, or refuses.
func applyHints(eff *effective, hints *canonical.RoutingHints, strategies *Strategies) {
	if len(hints.Exclude) > 0 {
		// Pure narrowing: always honored, with no privilege required. A caller
		// saying "not this provider" can only ever end up with fewer options
		// than policy offered, which is a stronger guarantee, not a weaker one.
		eff.exclude = hints.Exclude
		eff.note("exclude", strings.Join(hints.Exclude, ","), HintApplied,
			"narrows the eligible set")
	}

	if len(hints.Prefer) > 0 {
		// Pure reordering, applied after the filter. Entries naming something
		// outside the eligible set are ignored there, not here, because whether
		// a target is reachable is the funnel's answer to give.
		eff.prefer = hints.Prefer
	}

	if hints.MaxLatencyMS > 0 {
		want := time.Duration(hints.MaxLatencyMS) * time.Millisecond
		switch {
		case eff.maxLatency == 0 || want < eff.maxLatency:
			eff.maxLatency = want
			eff.note("max_latency_ms", hints.Optimize, HintApplied, "tightens the policy bound")
		default:
			// A LOOSER bound than policy set is a request for a weaker
			// guarantee. Declined, and said so.
			eff.note("max_latency_ms", "", HintRefused,
				"policy's tighter latency bound governs; a hint may not relax it")
		}
	}

	if hints.Optimize == "" {
		return
	}
	name, ok := strategyForOptimize(hints.Optimize)
	if !ok {
		eff.note("optimize", hints.Optimize, HintIgnored, "unknown optimization axis")
		return
	}
	// A strategy whose selection is itself a policy ASSERTION ABOUT WHO GETS
	// TRAFFIC is not re-rankable by a caller. Overriding `weighted` would let one
	// caller opt out of a canary and make the ramp's error rate a lie; overriding
	// `pinned` would let a caller escape an operator's incident pin. Both are
	// requests for a weaker guarantee, so both are refused. Overriding
	// `data-residency-constrained` is allowed — it changes only the SECONDARY
	// ranker, while residency itself is a Stage-2 filter this cannot reach.
	switch eff.strategy {
	case StrategyWeighted, StrategyCanary, StrategyPinned:
		eff.note("optimize", hints.Optimize, HintRefused,
			"policy strategy "+string(eff.strategy)+" allocates traffic by policy and is not caller-rankable")
		return
	}
	r, ok := strategies.Lookup(name)
	if !ok {
		eff.note("optimize", hints.Optimize, HintIgnored, "strategy is not registered")
		return
	}
	eff.strategy = name
	eff.ranker = r
	eff.note("optimize", hints.Optimize, HintApplied, "reorders within the eligible set")
}

// strategyForOptimize maps the caller-facing optimization axis of 05 §5.1 onto a
// strategy. The caller names an INTENT ("cost"), never a strategy id, so the
// gateway can change which ranker serves that intent without a caller change —
// the same indirection the logical model gives for provider choice.
func strategyForOptimize(axis string) (StrategyName, bool) {
	switch axis {
	case "cost":
		return StrategyCheapest, true
	case "latency":
		return StrategyLowestLatency, true
	case "quality":
		return StrategyCapabilityFirst, true
	case "availability":
		return StrategyAvailabilityWeighted, true
	default:
		return "", false
	}
}

func (e *effective) note(hint, value string, action HintAction, reason string) {
	e.notes = append(e.notes, HintNote{Hint: hint, Value: value, Action: action, Reason: reason})
}

// excluded reports whether a hint excludes a target.
//
// An entry matches a bare provider name, a "provider/model" pair, or the full
// rendered key. Callers think in all three shapes, and a hint that silently
// matched none of them would be an exclusion the caller believes is in force.
func (e *effective) excluded(c *compiledCandidate) bool {
	for _, ex := range e.exclude {
		if ex == c.target.Provider || ex == c.key {
			return true
		}
		if len(ex) > len(c.target.Provider) &&
			strings.HasPrefix(ex, c.target.Provider) &&
			ex[len(c.target.Provider)] == '/' &&
			ex[len(c.target.Provider)+1:] == c.target.Model {
			return true
		}
	}
	return false
}

// providerPermitted reports whether the principal's allowlist admits a target.
func (e *effective) providerPermitted(c *compiledCandidate) bool {
	if len(e.providers) == 0 {
		return true
	}
	for _, p := range e.providers {
		if p == c.target.Provider {
			return true
		}
	}
	return false
}

// residencyPermitted reports whether a candidate declares every required tag.
func (e *effective) residencyPermitted(c *compiledCandidate) bool {
	for i := 0; i < e.residencyN; i++ {
		if !hasTag(c.residency, e.residency[i]) {
			return false
		}
	}
	return true
}

// preferredRank returns the candidate's position in the caller's prefer list, or
// -1. Preference is a REORDERING applied to the already-filtered plan, which is
// the whole reason it cannot widen anything.
func (e *effective) preferredRank(c *compiledCandidate) int {
	for i, p := range e.prefer {
		if p == c.target.Provider || p == c.key {
			return i
		}
		if len(p) > len(c.target.Provider) &&
			strings.HasPrefix(p, c.target.Provider) &&
			p[len(c.target.Provider)] == '/' &&
			p[len(c.target.Provider)+1:] == c.target.Model {
			return i
		}
	}
	return -1
}

// applyPrefer stably partitions the ranked plan so preferred candidates lead.
//
// Stability is what keeps this a REORDER rather than a re-rank: within the
// preferred group and within the remainder, the strategy's order survives
// untouched. A caller expressing a preference gets their target first and the
// gateway's judgment for everything after it.
func applyPrefer(eff *effective, cands []Scored) (applied, ignored int) {
	if len(eff.prefer) == 0 || len(cands) == 0 {
		return 0, 0
	}

	// Count first: a prefer list that matches nothing eligible must leave the
	// slice untouched and be reported as ignored, not silently applied.
	for i := range cands {
		if eff.preferredRank(cands[i].cand) >= 0 {
			applied++
		}
	}
	if applied == 0 {
		return 0, len(eff.prefer)
	}

	// A stable partition by (preferred, prefer-order), leaving the strategy's
	// order intact inside each group.
	buf := make([]Scored, 0, len(cands))
	for want := range eff.prefer {
		for i := range cands {
			if eff.preferredRank(cands[i].cand) == want {
				buf = append(buf, cands[i])
			}
		}
	}
	for i := range cands {
		if eff.preferredRank(cands[i].cand) < 0 {
			buf = append(buf, cands[i])
		}
	}
	copy(cands, buf)
	return applied, len(eff.prefer) - applied
}
