package routing

import "strings"

// Target is one concrete place a request can be sent: a provider, a model on
// that provider, and optionally a region.
//
// It is the unit every signal in this package is keyed by — health, latency,
// price, budget, residency — because those are all properties of a CONCRETE
// backing and not of the logical model a caller asked for. "chat-default is
// slow" is not a fact anyone can act on; "openai:gpt-5-mini@us-east is slow"
// is.
//
// Region is optional and empty is meaningful rather than missing: a deployment
// that does not do regional routing has one unregioned target per model, and
// its keys stay stable if it later adds regions to a DIFFERENT model. Treating
// empty as a wildcard would have made those two cases collide.
//
// The struct is comparable and small, and is passed by value throughout. It
// carries no policy — a Target says where, never whether.
type Target struct {
	Provider string
	Model    string
	Region   string
}

// IsZero reports whether the target names nothing.
func (t Target) IsZero() bool { return t.Provider == "" && t.Model == "" }

// String renders the target for logs and errors. It is the same rendering as
// targetKey, and that identity is deliberate: an operator reading a log line
// should be able to grep the key out of a metric label without translating.
func (t Target) String() string { return targetKey(t) }

// targetKey renders a target as "provider:model@region", the string every
// signal table is indexed by.
//
// The separators are chosen so the key is unambiguous rather than merely
// readable. ':' does not appear in provider names and '@' does not appear in
// model names, so no two distinct targets can render to the same key by
// concatenation — which matters because a collision here is not a display bug,
// it is one target silently reading another's health, latency, and budget.
//
// The region suffix is OMITTED when empty rather than rendered as a trailing
// '@'. An unregioned target and a target whose region happens to be the empty
// string are the same thing, and giving them two spellings would let a table
// written by one code path be unreadable by another.
//
// It is a package-level function rather than a method because it is called in
// the hot path per candidate per request, and because compiledCandidate renders
// it ONCE at compile time (policy.go) precisely so the request path never has
// to. A method would have invited the per-lookup call this design avoids.
func targetKey(t Target) string {
	if t.Region == "" {
		// The common case, built with one allocation rather than three.
		var b strings.Builder
		b.Grow(len(t.Provider) + 1 + len(t.Model))
		b.WriteString(t.Provider)
		b.WriteByte(':')
		b.WriteString(t.Model)
		return b.String()
	}

	var b strings.Builder
	b.Grow(len(t.Provider) + 1 + len(t.Model) + 1 + len(t.Region))
	b.WriteString(t.Provider)
	b.WriteByte(':')
	b.WriteString(t.Model)
	b.WriteByte('@')
	b.WriteString(t.Region)
	return b.String()
}
