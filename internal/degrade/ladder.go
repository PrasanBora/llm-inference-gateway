// Package degrade implements the degradation ladder of 04-system-design §9 as a
// first-class object.
//
// The ladder exists in the design as an ordered contract — "what the gateway
// does as each dependency degrades, from most-graceful to most-severe" — and its
// value comes from being ordered, not from the individual postures. Scattered
// across the pipeline as per-stage conditionals, the postures survive but the
// ORDER does not: nothing states that shedding the cache precedes rejecting for
// an unverifiable spend cap, so nothing can catch a change that inverts them.
// Reifying the ladder makes the sequence assertable and makes "which rungs are
// currently degraded" a single question with a single answer.
//
// What this package deliberately does NOT do is decide anything. Each rung's
// posture is already decided in 04 §9 and, for the limiter, in ADR-0013 and
// internal/limiter/failure.go. This package declares those decisions, records
// when they are taken, and reports the result; the stages still own their own
// behavior. A ladder that also enforced would be a second copy of every stage's
// failure logic, and two copies of a posture is how they come to disagree.
package degrade

import (
	"fmt"
	"sort"
)

// Dependency is an external thing whose failure the ladder has a posture for
// (04 §9.7's first column).
//
// These are the failure DOMAINS, not the pipeline stages that notice them: the
// vector index is a separate dependency from the exact cache even though 04 §9.1
// gives them one rung, because they fail independently and an operator needs to
// know which one did.
type Dependency string

const (
	// DepCache is the exact-tier cache store (04 §5.3, §9.1).
	DepCache Dependency = "cache"

	// DepVectorIndex is the semantic tier's index and its embedding call
	// (04 §5.4, §9.1).
	DepVectorIndex Dependency = "vector_index"

	// DepConfigStore is the versioned config/policy store (04 §5.5, §9.2).
	DepConfigStore Dependency = "config_store"

	// DepTelemetry is the traces/logs/metrics backend (04 §5.7, §9.3).
	DepTelemetry Dependency = "telemetry"

	// DepMetering is the durable cost ledger (04 §5.7, §9.3). It is separate
	// from DepTelemetry because the two have different consequences on loss: a
	// dropped span costs debuggability, a dropped meter event costs an invoice
	// line, and 15-cost-tracking §10 treats the second as reconstructible from
	// request logs precisely because it matters more.
	DepMetering Dependency = "metering"

	// DepLimiterStore is the shared counter store behind rate limits and
	// budgets (04 §5.1, §9.4; ADR-0005).
	//
	// It is ONE dependency with TWO postures, which is the whole content of
	// ADR-0013: the posture is chosen by what the limit protects, not by what
	// failed. Hence the Class dimension below.
	DepLimiterStore Dependency = "limiter_store"

	// DepSecrets is the secret manager holding provider credentials
	// (04 §5.6, §9.5; ADR-0009).
	DepSecrets Dependency = "secrets"

	// DepProvider is an upstream model provider (04 §9.6).
	DepProvider Dependency = "provider"
)

// Class subdivides a dependency whose posture depends on what is being
// protected rather than on what failed.
//
// Only DepLimiterStore has classes, and it has them because ADR-0013's split is
// not a special case to be tidied away: the same store outage must fail open for
// a rate limit and closed for a hard spend cap. A model with one posture per
// dependency cannot express that, so the ladder carries the extra dimension
// rather than picking one of ADR-0013's two halves and losing the other.
type Class string

const (
	// ClassNone is the only class of every rung except the limiter's.
	ClassNone Class = ""

	// ClassRate is the rate/fairness/smoothing half of ADR-0013 — 04 §9.7's
	// "Rate limit counter" row. It protects contention, which is recoverable.
	ClassRate Class = "rate"

	// ClassBudget is the hard-ceiling half — 04 §9.7's "Hard budget cap" row.
	// It protects money, which is not.
	ClassBudget Class = "budget"
)

// Posture is what the gateway does when a dependency has failed.
//
// The set is closed and comes from 04 §9's "Rung behavior" and "Open/Closed"
// columns. It is closed on purpose: a posture that is not one of these is a
// posture the design has not reasoned about, and the failure mode of inventing
// one is that a rung gets a behavior nobody weighed the cost of.
type Posture string

const (
	// PostureFailOpen proceeds without the dependency (04 §9.1, §9.4-rate).
	//
	// The string value is limiter.FailOpen's verbatim, so the shipped limiter's
	// posture and the ladder's declaration of it are one vocabulary rather than
	// two spellings of the same thing that a dashboard has to union.
	PostureFailOpen Posture = "open"

	// PostureFailClosed refuses the affected work (04 §9.4-budget, §9.5).
	// Value shared with limiter.FailClosed for the same reason.
	PostureFailClosed Posture = "closed"

	// PostureLastKnownGood keeps serving the last good state indefinitely
	// (04 §9.2). It is distinct from PostureFailOpen because fail-open proceeds
	// with the capability ABSENT while last-known-good proceeds with it STALE —
	// the risk is acting on withdrawn policy, not acting without policy, and
	// ADR-0014 accepts the first and refuses the second.
	PostureLastKnownGood Posture = "last_known_good"

	// PostureBestEffortDrop buffers and then discards (04 §9.3).
	PostureBestEffortDrop Posture = "best_effort_drop"

	// PostureFailover retries, breaks the circuit, and walks the candidate plan
	// (04 §9.6).
	//
	// 04 §9.7 leaves this row's Open/Closed cell as "(designed)" rather than
	// naming a posture, because absorbing provider failure is not a degradation
	// of the gateway — it is what the gateway is for. The constant is named for
	// the doc's own Behavior column so the rung is representable at all; a
	// ladder that stopped at the secrets rung would omit the one dependency
	// whose failure is expected.
	PostureFailover Posture = "failover"
)

// Degradation kinds — the Kind field of every canonical.Degradation this
// package mints (04 §3, §9).
//
// The two limiter kinds are NOT new names: they are the exact strings
// internal/limiter/failure.go already emits, duplicated here rather than
// imported so that internal/limiter keeps its independence from this package.
// Duplication is the wrong default and is accepted only here, and only because
// ladder_test.go pins the two spellings against the limiter's own constants —
// an unpinned duplicate is how one side gets renamed.
const (
	KindCacheMissThrough    = "cache_miss_through"
	KindSemanticMissThrough = "semantic_miss_through"
	KindConfigLastKnownGood = "config_last_known_good"
	KindTelemetryDropped    = "telemetry_dropped"
	KindMeteringDropped     = "metering_dropped"
	KindLimiterFailOpen     = "limiter_fail_open"
	KindLimiterFailClosed   = "limiter_fail_closed"
	KindSecretsFailClosed   = "secrets_fail_closed"
	KindProviderFailover    = "provider_failover"
)

// Stage attribution for each rung's degradation record.
//
// The rule, applied once here so it is not re-litigated per rung: a rung is
// attributed to the PIPELINE STAGE where it is taken when one exists, and to the
// ambient service (04 §2.9) when none does. So the secrets rung is "provider" —
// a missing credential is felt at the provider call, and 04 §9.5 says routing
// and failover react there — while the config rung is "config", because every
// stage reads policy and attributing it to one would be arbitrary.
const (
	stageCache     = "cache"
	stageConfig    = "config"
	stageTelemetry = "telemetry"
	stageMetering  = "metering"
	stageLimiter   = "limiter"
	stageProvider  = "provider"
)

// Rung is one step of the ladder: a dependency's failure, the posture taken, and
// where in the sequence it sits.
type Rung struct {
	// Order is the rung's position, 1-based, in 04 §9's sequence. Lower means
	// cheaper: the capability shed at order 1 costs money and latency, the one
	// shed at order 7 costs availability for a principal.
	Order int

	// Section is the design clause this rung implements, so a reader of a
	// degradation record can go read the argument for it.
	Section string

	Dep   Dependency
	Class Class

	// Posture is what happens when Dep fails. It is data, not a knob: see
	// NewLadder.
	Posture Posture

	// Kind and Stage are the canonical.Degradation fields this rung produces.
	Kind  string
	Stage string

	// Silent marks a rung taken automatically, with no operator judgment and no
	// alert — 04 §9.1's "(fail-open, silent)".
	//
	// Silent means UNALARMED, not unrecorded. 04 §9's preamble requires every
	// degradation to append to ctx.degradations, and §9.7 gives even the cache
	// rung a metric; what §9.1 is saying is that nobody needs to be woken for a
	// cache miss. Reading "silent" as "do not record" would make the cheapest
	// rung the only invisible one, which is backwards — it is the rung most
	// likely to be masking a slow degradation of hit rate.
	Silent bool

	// Behavior and Cost are 04 §9.7's own words for this row. They are carried
	// so the readiness surface can explain a degradation to an on-call reader
	// without them having the doc open, which is the difference between a
	// health endpoint and a runbook lookup.
	Behavior string
	Cost     string
}

// Ladder is 04 §9's ordered contract.
type Ladder struct {
	rungs []Rung
	index map[rungKey]int
}

type rungKey struct {
	dep   Dependency
	class Class
}

// NewLadder returns the ladder of 04 §9.
//
// There is no constructor that takes overrides, and that absence is deliberate.
// A posture is not policy: each one is an ADR-level judgment about which of two
// unrecoverable-in-opposite-directions mistakes to prefer, argued at length in
// §9.4 and ADR-0013, and an operator flipping it from a YAML file would be
// re-deciding that argument without seeing it. The one override the design does
// sanction — a per-limit FailPosture, because 09 §7 accepts that an organization
// may value spend-safety differently per product — already exists inside
// internal/limiter, at the granularity where it can be reasoned about. Config
// that can silently invert a safety posture is worse than no config.
//
// The ORDER below is 04 §9's own sequence (§9.1 → §9.6) and is the part most
// worth protecting: it runs from degradations that cost only money and
// observability to ones that cost correctness and availability, so an
// implementation that sheds in this order always gives up the cheapest thing it
// can. Inverting any pair means paying a larger cost than necessary — rejecting
// a request for an unverifiable budget while the semantic cache is still burning
// embedding calls is exactly the mistake the sequence prevents.
func NewLadder() *Ladder {
	rungs := []Rung{
		{
			Order: 1, Section: "04 §9.1", Dep: DepCache, Class: ClassNone,
			Posture: PostureFailOpen,
			Kind:    KindCacheMissThrough, Stage: stageCache, Silent: true,
			Behavior: "treat as a miss and call the provider",
			Cost:     "slightly higher latency and spend",
		},
		{
			Order: 1, Section: "04 §9.1", Dep: DepVectorIndex, Class: ClassNone,
			Posture: PostureFailOpen,
			Kind:    KindSemanticMissThrough, Stage: stageCache, Silent: true,
			Behavior: "treat as a miss and fall through to the exact tier",
			Cost:     "slightly higher latency and spend",
		},
		{
			Order: 2, Section: "04 §9.2", Dep: DepConfigStore, Class: ClassNone,
			Posture: PostureLastKnownGood,
			Kind:    KindConfigLastKnownGood, Stage: stageConfig,
			Behavior: "serve on the last-known-good snapshot; a cold instance stays unready",
			Cost:     "policy changes stop propagating",
		},
		{
			Order: 3, Section: "04 §9.3", Dep: DepTelemetry, Class: ClassNone,
			Posture: PostureBestEffortDrop,
			Kind:    KindTelemetryDropped, Stage: stageTelemetry,
			Behavior: "buffer, then drop when the buffer fills",
			Cost:     "gap in the observability record",
		},
		{
			Order: 4, Section: "04 §9.3", Dep: DepMetering, Class: ClassNone,
			Posture: PostureBestEffortDrop,
			Kind:    KindMeteringDropped, Stage: stageMetering,
			Behavior: "buffer, then drop; partially reconstructible from request logs",
			Cost:     "gap in the cost record",
		},
		{
			Order: 5, Section: "04 §9.4", Dep: DepLimiterStore, Class: ClassRate,
			Posture: PostureFailOpen,
			Kind:    KindLimiterFailOpen, Stage: stageLimiter,
			Behavior: "admit against a conservative per-instance local bucket",
			Cost:     "bounded fleet-wide over-admission",
		},
		{
			Order: 6, Section: "04 §9.4", Dep: DepLimiterStore, Class: ClassBudget,
			Posture: PostureFailClosed,
			Kind:    KindLimiterFailClosed, Stage: stageLimiter,
			Behavior: "reject requests against a ceiling that cannot be verified",
			Cost:     "availability for that principal",
		},
		{
			Order: 7, Section: "04 §9.5", Dep: DepSecrets, Class: ClassNone,
			Posture: PostureFailClosed,
			Kind:    KindSecretsFailClosed, Stage: stageProvider,
			Behavior: "serve from the short-TTL cache, then reject calls to the affected provider",
			Cost:     "that provider unavailable after its cache TTL",
		},
		{
			Order: 8, Section: "04 §9.6", Dep: DepProvider, Class: ClassNone,
			Posture: PostureFailover,
			Kind:    KindProviderFailover, Stage: stageProvider,
			Behavior: "bounded retry, circuit-break, fail over to the next candidate",
			Cost:     "latency of the extra attempts",
		},
	}

	l := &Ladder{rungs: rungs, index: make(map[rungKey]int, len(rungs))}
	for i, r := range rungs {
		l.index[rungKey{r.Dep, r.Class}] = i
	}
	return l
}

// Rungs returns the ladder in order, cheapest degradation first.
func (l *Ladder) Rungs() []Rung {
	out := make([]Rung, len(l.rungs))
	copy(out, l.rungs)
	return out
}

// Rung looks up one rung. The zero Class is correct for every dependency except
// DepLimiterStore, whose two classes are ADR-0013's split.
func (l *Ladder) Rung(dep Dependency, class Class) (Rung, bool) {
	i, ok := l.index[rungKey{dep, class}]
	if !ok {
		return Rung{}, false
	}
	return l.rungs[i], true
}

// Posture reports what the gateway does when dep fails. An unknown dependency
// returns the empty posture rather than a guess: a default here would answer a
// question the design has not been asked, and the caller needs to know it is off
// the ladder.
func (l *Ladder) Posture(dep Dependency, class Class) Posture {
	r, ok := l.Rung(dep, class)
	if !ok {
		return ""
	}
	return r.Posture
}

// Order reports a rung's position in the sequence, or 0 if it is not on the
// ladder.
func (l *Ladder) Order(dep Dependency, class Class) int {
	r, ok := l.Rung(dep, class)
	if !ok {
		return 0
	}
	return r.Order
}

// Precedes reports whether a's capability is shed before b's.
//
// This is the ladder's ordering made callable, so a stage deciding between two
// available degradations can ask rather than assume — the load-shedding work
// that consumes this needs "what is the cheapest thing I can still give up",
// which is this predicate and not a list of postures.
func (l *Ladder) Precedes(a Dependency, aClass Class, b Dependency, bClass Class) bool {
	oa, ob := l.Order(a, aClass), l.Order(b, bClass)
	if oa == 0 || ob == 0 {
		return false
	}
	return oa < ob
}

// ShedBefore returns the rungs that 04 §9 gives up before dep's, in order.
//
// A rung sharing dep's Order is not included: 04 §9.1 puts the exact cache and
// the vector index on the SAME rung, meaning neither is shed before the other,
// and reporting one as a prerequisite of the other would invent a sequence the
// doc does not have.
func (l *Ladder) ShedBefore(dep Dependency, class Class) []Rung {
	o := l.Order(dep, class)
	if o == 0 {
		return nil
	}
	var out []Rung
	for _, r := range l.rungs {
		if r.Order < o {
			out = append(out, r)
		}
	}
	return out
}

// Validate checks the ladder's own invariants.
//
// It exists because the ladder is a hand-written table and a table can be edited
// into incoherence. Running it in a test is what makes the ordering claim in
// NewLadder's comment enforced rather than aspirational.
func (l *Ladder) Validate() error {
	if len(l.rungs) == 0 {
		return fmt.Errorf("ladder is empty")
	}

	seenKind := make(map[string]rungKey, len(l.rungs))
	prev := 0
	for i, r := range l.rungs {
		if r.Order < prev {
			return fmt.Errorf("rung %d (%s/%s) has order %d after %d: the slice must be in ladder order",
				i, r.Dep, r.Class, r.Order, prev)
		}
		prev = r.Order

		if r.Posture == "" {
			return fmt.Errorf("rung %s/%s has no posture", r.Dep, r.Class)
		}
		if r.Kind == "" || r.Stage == "" {
			return fmt.Errorf("rung %s/%s must set kind and stage: a degradation nobody can attribute is not observable", r.Dep, r.Class)
		}
		if other, dup := seenKind[r.Kind]; dup {
			return fmt.Errorf("rungs %s/%s and %s/%s share kind %q", other.dep, other.class, r.Dep, r.Class, r.Kind)
		}
		seenKind[r.Kind] = rungKey{r.Dep, r.Class}
	}

	// The risk posture of 04 §9.7's closing sentence: fail-open for accelerators
	// and fairness, fail-closed only for money and credentials. Stated as an
	// ordering, every availability-preserving rung must come before every
	// availability-sacrificing one — otherwise the gateway would reject traffic
	// while a cheaper capability was still there to be given up.
	lastOpen, firstClosed := 0, 0
	for _, r := range l.rungs {
		switch r.Posture {
		case PostureFailOpen, PostureLastKnownGood, PostureBestEffortDrop:
			if r.Order > lastOpen {
				lastOpen = r.Order
			}
		case PostureFailClosed:
			if firstClosed == 0 || r.Order < firstClosed {
				firstClosed = r.Order
			}
		case PostureFailover:
			// 04 §9.6 is the designed-for case and sits outside the open/closed
			// split, so it constrains neither bound.
		}
	}
	if firstClosed != 0 && firstClosed < lastOpen {
		return fmt.Errorf("fail-closed rung at order %d precedes a fail-open rung at order %d: 04 §9.7 sheds every recoverable capability before an unrecoverable one",
			firstClosed, lastOpen)
	}
	return nil
}

// sortRungs orders rungs by ladder position, then dependency, so a report is
// stable across calls. Map iteration order would otherwise make the readiness
// body differ between two scrapes of an unchanged instance.
func sortRungs(rungs []Rung) {
	sort.Slice(rungs, func(i, j int) bool {
		if rungs[i].Order != rungs[j].Order {
			return rungs[i].Order < rungs[j].Order
		}
		if rungs[i].Dep != rungs[j].Dep {
			return rungs[i].Dep < rungs[j].Dep
		}
		return rungs[i].Class < rungs[j].Class
	})
}
