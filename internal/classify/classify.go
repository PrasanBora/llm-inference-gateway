// Package classify assigns the operator-declared properties of a request that
// the request itself cannot express.
//
// # Why this package exists
//
// Three subsystems ask the same question and none of them can answer it:
//
//	the semantic cache   "what workload class is this?" — Policy.SafeClasses is
//	                     an allowlist, and semantic.LookupRequest.Class is the
//	                     value it is checked against. An empty class is never
//	                     eligible, so without an assigner the tier is dead code.
//	the exact cache      "does this need freshness? may it be persisted?" —
//	                     cache.LookupRequest documents both as "the canonical
//	                     request cannot declare this today; the integration sets
//	                     it from policy."
//	the limiter          "which partitioned capacity share?" — limiter.Request
//	                     .Class selects among class-scoped limits (09 §9.1).
//
// One vocabulary answers all three. Two would be a bug: a request that the
// limiter calls "batch" and the cache calls "faq" is a request whose class means
// nothing, and the whole point of an operator-assigned label is that an operator
// can reason about it across the system.
//
// # Where the inputs come from, and where they may never come from
//
// From the PRINCIPAL and the ROUTE. Never from the request body.
//
// 07 §6.3 puts it in terms of consent: caller directives are honored "only
// within the bounds the platform sets, because the caller cannot consent on
// behalf of the end user who would receive a wrong answer." A caller who could
// name their own class could name "faq" and opt themselves into probabilistic
// answers; a caller who could clear NonPersistable could opt their end user's
// regulated content into durable storage. Both are decisions the caller is not
// entitled to make, so neither is reachable from the body — Classify's
// parameters are the whole input, and the canonical request is not among them.
//
// # The default is not neutral, and says so
//
// A request matching no rule gets the zero Verdict, which is asymmetric on
// purpose:
//
//   - Class is empty, so it is INELIGIBLE for the semantic tier. 07 §6.2: "when
//     classification is uncertain, the request is treated as ineligible."
//   - The three escalating flags are false, so the exact tier treats it exactly
//     as it does today.
//
// The asymmetry follows from what each tier can get wrong. A semantic hit on an
// unreviewed request can be a WRONG ANSWER, so silence must mean no. An exact
// hit cannot be wrong, only stale or ill-advised to store — so defaulting those
// to false preserves existing behavior instead of silently disabling the cache
// of every deployment that has not yet written a rule.
//
// An operator who wants the strict default writes it: a rule with an empty Match
// matches everything, so placing one last makes the fallthrough explicit and
// reviewable rather than implied by this comment.
package classify

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
)

// Policy is the ordered rule table. First match wins.
//
// Ordering is significant and deliberately so. Rules overlap in practice — a
// team-wide rule and a model-specific exception both match — and "first match
// wins" makes the resolution readable top to bottom in the config file. The
// alternative, most-specific-wins, requires the reader to hold a specificity
// ranking in their head to predict the outcome.
type Policy struct {
	Rules []Rule `yaml:"rules"`
}

// Rule is one classification: a selector, and what a request it selects is.
type Rule struct {
	// Class is the workload class assigned to matching requests — "faq",
	// "classification", "internal-dev", "batch". It is the value checked against
	// semantic.Policy.SafeClasses and against class-scoped limiter bounds.
	//
	// Empty is legal and useful: a rule may exist solely to set the flags below
	// without making the request semantically eligible.
	Class string `yaml:"class"`

	// Match selects the requests this rule applies to. An empty Match matches
	// every request — that is how a catch-all default is written.
	Match Match `yaml:"match"`

	// RequiresFreshness marks a request whose correct answer depends on *now*
	// (07 §6.2) — a balance, an inventory count, a status. Refused by both cache
	// tiers.
	RequiresFreshness bool `yaml:"requires_freshness"`

	// NonPersistable marks content 14 §7's data classification forbids storing.
	//
	// It is a property of the CONTENT, not a caller preference, which is why it
	// lives here and not in canonical.CacheControl: a caller cannot clear it,
	// and a caller cannot set it on someone else's behalf either.
	NonPersistable bool `yaml:"non_persistable"`

	// HighStakes marks a request whose wrong answer causes disproportionate harm
	// — medical, legal, financial, safety, security, compliance.
	//
	// It gates the SEMANTIC tier only. A high-stakes request may still use the
	// exact tier, because an exact hit cannot be wrong; it is the probabilistic
	// tier whose blast radius 07 §5.4 wants contained.
	HighStakes bool `yaml:"high_stakes"`

	// MaxStalenessSeconds refuses a cache hit older than this (07 §6.3). Zero
	// means the entry's own TTL is the only bound.
	//
	// It is expressed in seconds rather than as a duration string because this
	// is a config surface and a number is unambiguous across YAML parsers.
	MaxStalenessSeconds int `yaml:"max_staleness_seconds"`
}

// Match is the selector. Every populated field must match; an empty field
// matches anything.
//
// The dimensions are exactly the trustworthy ones: three come from the
// authenticated principal and one from the routing target. There is deliberately
// no dimension that reads the request body.
type Match struct {
	// Teams, Products, and Environments match the principal's attribution
	// lineage (15 §5.1). "*" is accepted as an explicit any, for operators who
	// prefer to write the wildcard rather than omit the key.
	Teams        []string `yaml:"teams"`
	Products     []string `yaml:"products"`
	Environments []string `yaml:"environments"`

	// Models matches the LOGICAL model name — the target the caller asked for,
	// not the concrete provider model that ends up serving it.
	//
	// Logical rather than concrete because classification must be decided before
	// routing: the limiter needs the class at admission, and the cache needs it
	// before a lookup that is supposed to make routing unnecessary. Keying on the
	// concrete model would make the class depend on a failover decision, so the
	// same request could be "faq" on the primary and unclassified on the backup.
	Models []string `yaml:"models"`
}

// Verdict is what a request was classified as.
type Verdict struct {
	Class             string
	RequiresFreshness bool
	NonPersistable    bool
	HighStakes        bool
	MaxStaleness      time.Duration

	// Rule is the index of the rule that matched, or -1 if none did.
	//
	// It is carried so an operator can answer "why did this request get this
	// class?" with a line number instead of a re-derivation. A classification
	// nobody can explain is a classification nobody will trust enough to tighten.
	Rule int
}

// Classify resolves a request's class and flags from the principal and the
// logical target.
//
// Note the parameters: a principal and a model name. The canonical request is
// not one of them, and that is the enforcement of this package's central rule —
// there is no code path here that could read a caller-supplied field even by
// accident.
func (p Policy) Classify(principal auth.Principal, logicalModel string) Verdict {
	for i, r := range p.Rules {
		if !r.Match.matches(principal, logicalModel) {
			continue
		}
		return Verdict{
			Class:             r.Class,
			RequiresFreshness: r.RequiresFreshness,
			NonPersistable:    r.NonPersistable,
			HighStakes:        r.HighStakes,
			MaxStaleness:      time.Duration(r.MaxStalenessSeconds) * time.Second,
			Rule:              i,
		}
	}
	return Verdict{Rule: -1}
}

// matches reports whether every populated dimension of the selector matches.
func (m Match) matches(principal auth.Principal, logicalModel string) bool {
	return dimensionMatches(m.Teams, principal.Team) &&
		dimensionMatches(m.Products, principal.Product) &&
		dimensionMatches(m.Environments, principal.Environment) &&
		dimensionMatches(m.Models, logicalModel)
}

// dimensionMatches implements one selector dimension: empty matches anything,
// "*" matches anything, otherwise the value must appear in the list.
func dimensionMatches(allowed []string, value string) bool {
	if len(allowed) == 0 {
		return true
	}
	if slices.Contains(allowed, "*") {
		return true
	}
	return slices.Contains(allowed, value)
}

// Validate reports configuration that would not do what it appears to do.
//
// Both checks below catch rules that are silently unreachable. A rule that never
// fires is worse than a missing rule: the config file asserts a policy that is
// not in force, and the reader has no way to tell without simulating the table.
func (p Policy) Validate() error {
	for i, r := range p.Rules {
		if strings.TrimSpace(r.Class) != r.Class {
			return fmt.Errorf("classification rule %d: class %q has leading or "+
				"trailing whitespace, which would never match a safe_classes entry", i, r.Class)
		}
		if r.MaxStalenessSeconds < 0 {
			return fmt.Errorf("classification rule %d: max_staleness_seconds is %d; "+
				"a negative staleness bound would refuse every hit", i, r.MaxStalenessSeconds)
		}

		// A catch-all before the end shadows everything after it. This is the
		// one ordering mistake that "first match wins" makes easy and that no
		// amount of care while reading catches, because the shadowed rules look
		// perfectly correct in isolation.
		if r.Match.isCatchAll() && i != len(p.Rules)-1 {
			return fmt.Errorf("classification rule %d matches every request but "+
				"%d rule(s) follow it; they can never fire — move the catch-all last",
				i, len(p.Rules)-1-i)
		}
	}
	return nil
}

// isCatchAll reports whether a selector constrains nothing.
func (m Match) isCatchAll() bool {
	return dimensionIsAny(m.Teams) && dimensionIsAny(m.Products) &&
		dimensionIsAny(m.Environments) && dimensionIsAny(m.Models)
}

func dimensionIsAny(allowed []string) bool {
	return len(allowed) == 0 || slices.Contains(allowed, "*")
}
