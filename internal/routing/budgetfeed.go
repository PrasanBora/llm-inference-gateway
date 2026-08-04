package routing

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
)

// The adapter behind BudgetView (08 §5).
//
// BudgetView is the read half — the "fast local budget view" the router indexes
// per candidate. This file is the half that fills it, and it exists because
// budget is the one signal 08 §5 singles out as sensitive: "a stale latency
// percentile is harmless, a stale budget risks overspend."
//
// The resolution 08 names is NOT a strongly-consistent read on the hot path. It
// is the availability-vs-consistency tradeoff 09 already resolved: a
// conservative, fast, eventually-consistent view. So this feed does the one
// thing the router may never do — it TALKS TO THE LIMITER'S STORE, potentially
// over the network — and it does it on a timer, off the request path, writing
// the answer where an O(1) map read can find it.
//
// # What Exhausted is allowed to come from
//
// Budget.Exhausted is a verdict rather than a number, "because the router reads
// REMAINING budget, it does not decrement it, and reproducing the limiter's
// arithmetic here would give the gateway two places that decide what 'over
// budget' means" (signals.go). Honoring that draws a precise line:
//
//   - ALLOWED: reading the limiter's own MeterState.Remaining, which the store
//     produced under the same refill-and-window logic Admit runs against. That
//     is not a second implementation, it is the first one's answer.
//   - FORBIDDEN: estimating this request's charge and subtracting it. That
//     arithmetic is Reserve's, it depends on the price table, the output
//     estimator, and the reservation bias, and a copy of it here would drift
//     from the original the first time either was tuned.
//
// The feed therefore only ever reports "the limiter says this meter has nothing
// left", never "I calculate that the next request will not fit".
//
// # Which meter counts as a verdict
//
// Not every empty meter removes a candidate, and treating them alike would be
// the easy bug. A SOFT limit at zero warns and admits (09 §6.2). A hard ceiling
// whose action is degrade hands routing a cost-tier cap and expects it to keep
// serving (09 §6.4); one whose action is queue is backpressure, not exclusion.
// Only a hard ceiling that guards irreversible spend AND rejects on breach means
// "this candidate is off the table" — which is what Budget.Exhausted does, since
// its single effect in route.go is a DropBudgetExhausted.
//
// limiter.Limit.IsSpendCeiling is the predicate for the first half and it is the
// limiter's OWN (ADR-0013): the same line that decides which limits fail closed
// when the store goes dark. Re-deriving "is this money?" here would be the
// second definition this design is trying not to have.

// Defaults for a BudgetFeed.
const (
	// DefaultBudgetProbeTimeout bounds one Peek. A budget probe that hangs is a
	// probe that stops refreshing every OTHER subject behind it, so the sweep
	// gives up on a slow store rather than letting one subject stall the view
	// into staleness the router would then have to report.
	DefaultBudgetProbeTimeout = 2 * time.Second

	// DefaultBudgetRefreshInterval is a third of defaultBudgetFreshness, so a
	// reading is well inside its own bound when the router reads it and the
	// decision's Stale list reports a real stall rather than the sweep cadence.
	DefaultBudgetRefreshInterval = 10 * time.Second
)

// BudgetMeter is the limiter surface this feed reads. *limiter.Limiter
// satisfies it directly.
//
// It is an interface for the reason signals.go gives for all of them: the
// routing package must be testable without a limiter, a store, and a price table
// standing behind it. Peek is the right method and Reserve is emphatically not —
// Reserve MUTATES, and a background feed that took a hold every ten seconds
// against every tracked subject would be a budget monitor that consumed the
// budget it was monitoring.
//
// Guard is part of the surface because Peek alone is ambiguous; see read.
type BudgetMeter interface {
	Peek(ctx context.Context, req limiter.Request) (limiter.Signal, error)
	Guard() *limiter.Guard
}

// BudgetProbe is one (subject, target) reading the feed maintains.
//
// Subject is the router's key and Principal is the limiter's — they are separate
// fields because they are separate namespaces. The router is handed a
// pre-rendered subject string per request (Request.BudgetSubject, today the
// principal's team), while the limiter meters against a whole SUBJECT LINEAGE
// derived from the principal (09 §2.2). Collapsing them would force one side to
// guess the other's rendering.
type BudgetProbe struct {
	// Subject must equal the string Request.BudgetSubject will carry, or the
	// reading is filed under a key the router never looks up.
	Subject string

	// Principal is the identity whose limit lineage is metered.
	Principal auth.Principal

	// Target is the candidate this reading applies to.
	//
	// The limiter meters spend per SUBJECT, not per target, so several targets
	// usually share one reading — which is correct rather than lossy: a team's
	// monthly budget constrains every provider it might use. The pair is still
	// the right key because a provider-account limit (09 §2.2) is genuinely
	// per-target, and ProviderAccount is what makes that reading differ.
	Target Target

	// ProviderAccount names the vendor account backing Target. Empty omits the
	// provider-account rung of the lineage, exactly as limiter.Lineage does.
	ProviderAccount string

	// Class is the workload class ("interactive", "batch") whose partitioned
	// share this reading describes. Empty draws only on unclassed limits.
	Class string
}

// BudgetFeedOptions configures a BudgetFeed. The zero value is the documented
// default in every field.
type BudgetFeedOptions struct {
	// Timeout bounds a single Peek.
	Timeout time.Duration
}

// BudgetFeed populates a BudgetView from the limiter, out of band (08 §5).
type BudgetFeed struct {
	view    *BudgetView
	meter   BudgetMeter
	timeout time.Duration

	mu     sync.Mutex
	probes map[budgetProbeKey]BudgetProbe

	// written is what THIS feed put in the view last sweep. It is tracked so an
	// untracked probe can be cleared: without it, a subject that goes away
	// leaves its last reading in the view forever, and a permanently frozen
	// budget reading is the one failure mode this whole file is built to avoid.
	written map[budgetProbeKey]Target
}

type budgetProbeKey struct{ subject, target string }

// NewBudgetFeed builds an adapter from a limiter onto a budget view.
//
// A nil view has one built for it, which is the expected wiring: the feed owns
// the view and hands it to Signals.Budget via View().
func NewBudgetFeed(view *BudgetView, m BudgetMeter, opts BudgetFeedOptions) *BudgetFeed {
	if view == nil {
		view = NewBudgetView()
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultBudgetProbeTimeout
	}
	return &BudgetFeed{
		view:    view,
		meter:   m,
		timeout: opts.Timeout,
		probes:  map[budgetProbeKey]BudgetProbe{},
		written: map[budgetProbeKey]Target{},
	}
}

// View is the read side to hand to Signals.Budget.
func (f *BudgetFeed) View() *BudgetView { return f.view }

// Watch replaces the tracked probe set wholesale.
//
// Wholesale rather than incremental because that is how the rest of this system
// applies operator intent — a policy document is compiled and swapped, never
// patched — and because a diff is the only way removals happen at all. Probes
// dropped here are cleared from the view on the NEXT Refresh, not immediately:
// clearing is a decision about what the router should read, and it belongs in
// the sweep that decides everything else the router reads.
func (f *BudgetFeed) Watch(probes []BudgetProbe) {
	next := make(map[budgetProbeKey]BudgetProbe, len(probes))
	for _, p := range probes {
		if k, ok := budgetKeyOf(p); ok {
			next[k] = p
		}
	}
	f.mu.Lock()
	f.probes = next
	f.mu.Unlock()
}

// Track adds or replaces one probe, for subjects discovered at runtime rather
// than enumerated from config — a tenant the process first sees when its traffic
// arrives has no entry in any document to Watch.
func (f *BudgetFeed) Track(p BudgetProbe) {
	k, ok := budgetKeyOf(p)
	if !ok {
		return
	}
	f.mu.Lock()
	f.probes[k] = p
	f.mu.Unlock()
}

// Forget drops every probe for a subject. It is Track's counterpart: without it,
// a runtime-discovered tenant is probed for the life of the process.
func (f *BudgetFeed) Forget(subject string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.probes {
		if k.subject == subject {
			delete(f.probes, k)
		}
	}
}

// Refresh reads every tracked probe and republishes the view.
//
// It applies everything it could read and returns what it could not, joined. A
// probe that failed is written as ABSENCE, never as exhaustion, and the sweep
// carries on to the next one: one subject's unreadable meter must not freeze
// every other subject's reading at whatever it happened to be.
func (f *BudgetFeed) Refresh(ctx context.Context, now time.Time) error {
	probes := f.snapshot()
	if len(probes) == 0 || f.meter == nil {
		// No meter is the nil-source case Signals describes, one layer down: the
		// sweep still runs so that anything a previous meter left in the view is
		// cleared to unknown, because a reading nothing can refresh is worse than
		// no reading at all.
		f.apply(probes, nil)
		return nil
	}

	// One Peek per LINEAGE, not per probe. The limiter's meters are keyed by
	// (subject, dimension, window) and the lineage is derived from the principal
	// and the provider account (09 §2.2), so two probes differing only in Target
	// resolve the same meters and would receive the same answer. Probing per
	// target would multiply store round-trips by the candidate-pool size to
	// produce identical readings — the exact cost this feed exists to keep off
	// the request path, merely relocated.
	readings := make(map[string]Budget, len(probes))
	var errs []error
	for _, p := range probes {
		lk := budgetLineageKey(p)
		if _, done := readings[lk]; done {
			continue
		}
		b, err := f.read(ctx, p, now)
		if err != nil {
			errs = append(errs, err)
		}
		readings[lk] = b
	}

	f.apply(probes, readings)
	return errors.Join(errs...)
}

// Run refreshes on a cadence until the context is cancelled.
//
// A non-positive interval uses DefaultBudgetRefreshInterval. The per-sweep error
// is discarded here because the degradation it describes is ALREADY expressed
// where it matters — every probe it covers is now an unknown reading in the view
// — and there is nothing a ticker loop can do about a store outage but come back
// in ten seconds. A deployment that wants the error logged should drive Refresh
// from its own loop; it is six lines.
func (f *BudgetFeed) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultBudgetRefreshInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()

	_ = f.Refresh(ctx, time.Now())
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			_ = f.Refresh(ctx, now)
		}
	}
}

// read takes one authoritative reading, or reports that it could not.
func (f *BudgetFeed) read(ctx context.Context, p BudgetProbe, now time.Time) (Budget, error) {
	if f.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.timeout)
		defer cancel()
	}

	sig, err := f.meter.Peek(ctx, limiter.Request{
		Principal:       p.Principal,
		ProviderAccount: p.ProviderAccount,
		Class:           p.Class,
	})
	if err != nil {
		return Budget{}, fmt.Errorf("routing: budget probe subject=%s target=%s: %w",
			p.Subject, p.Target, err)
	}

	// Peek FAILS THE READ OPEN: on a store outage it swallows the error, marks
	// the guard, and returns an empty Signal so response headers degrade rather
	// than break. That leaves an empty Signal meaning two incompatible things —
	// "this subject has no limits" and "nothing could be read" — and the whole
	// point of Budget.Known is to tell those apart. The guard is what tells them
	// apart, and it is why Guard is on the BudgetMeter interface at all.
	//
	// Reading the guard AFTER the peek can also catch an outage that some other
	// goroutine's operation reported in between, discarding a reading that was
	// in fact fine. That error is in the safe direction by construction: it
	// yields unknown, and unknown keeps every candidate eligible.
	//
	// OutageActive rather than OutageFor > 0: an outage that started this
	// instant has run for zero nanoseconds, and a check on the DURATION would
	// call the freshest possible outage no outage at all.
	if g := f.meter.Guard(); g != nil && g.Stats(now).OutageActive {
		return Budget{}, nil
	}

	return budgetFromSignal(sig, now), nil
}

// apply writes one sweep's readings into the view and clears what it no longer
// covers.
//
// Per-key writes rather than a wholesale swap, and the asymmetry with
// LatencyFeed.Publish is deliberate. The router reads exactly one (subject,
// target) budget per candidate and never compares two of them, so per-key
// consistency is the only property the decision can observe. Latency is the
// opposite — the ranker compares candidates against each other — which is why
// that table swaps whole and this one does not need to.
func (f *BudgetFeed) apply(probes map[budgetProbeKey]BudgetProbe, readings map[string]Budget) {
	f.mu.Lock()
	defer f.mu.Unlock()

	next := make(map[budgetProbeKey]Target, len(probes))
	for k, p := range probes {
		b := readings[budgetLineageKey(p)]
		if !b.Known {
			// An absent reading is written as absence. Reporting Exhausted from
			// a reading that does not exist would make a missing signal shrink
			// capacity, which 08 forbids of every signal and forbids loudest of
			// this one: the limiter, not the router, is the authority that
			// refuses an over-budget request, and it is still standing behind
			// every candidate this leaves eligible.
			f.view.Clear(p.Subject, p.Target)
			continue
		}
		f.view.Set(p.Subject, p.Target, b)
		next[k] = p.Target
	}

	for k, t := range f.written {
		if _, still := next[k]; !still {
			f.view.Clear(k.subject, t)
		}
	}
	f.written = next
}

func (f *BudgetFeed) snapshot() map[budgetProbeKey]BudgetProbe {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[budgetProbeKey]BudgetProbe, len(f.probes))
	for k, p := range f.probes {
		out[k] = p
	}
	return out
}

// budgetFromSignal turns the limiter's meter states into the router's reading.
func budgetFromSignal(sig limiter.Signal, now time.Time) Budget {
	// Known is true for an empty Signal too, and that is the honest answer: a
	// subject with no spend ceiling has been MEASURED to have no spend ceiling.
	// The outage case never reaches here.
	b := Budget{Known: true, AsOf: now}
	if sig.Budget != nil {
		b.Remaining = sig.Budget.State.Remaining
	}

	// Signal exposes three binding entries and a spend ceiling can be any of
	// them: the binding COST meter, the binding TOKEN meter (a hard calendar
	// token cap is a spend cap one price table away — IsSpendCeiling says so),
	// or the overall tightest. BuildSignal picks one entry per dimension, so
	// this is a best-effort scan and not an exhaustive one: a hard ceiling at
	// zero can hide behind a proportionally tighter soft one on the same
	// dimension and be missed.
	//
	// Missing it is the acceptable direction. The router then plans a route the
	// limiter refuses at admission — one wasted decision, corrected immediately
	// by the component that owns the answer, which is precisely the
	// "self-correcting miss, not a correctness violation" 08 §5 accepts. The
	// opposite error, reporting exhausted against a subject with room, removes
	// capacity on a guess.
	for _, e := range []*limiter.SignalEntry{sig.Budget, sig.Tokens, sig.Binding} {
		if !budgetExcludes(e) {
			continue
		}
		b.Exhausted = true
		b.Remaining = e.State.Remaining
		break
	}
	return b
}

// budgetExcludes reports whether one meter's state is an authoritative
// instruction to remove a candidate.
func budgetExcludes(e *limiter.SignalEntry) bool {
	if e == nil || e.State.Limit <= 0 {
		return false
	}
	// IsSpendCeiling is the limiter's own "guards irreversible spend rather than
	// recoverable throughput" (ADR-0013). A request-rate or concurrency meter at
	// zero is contention, it refills in seconds, and reporting it as an
	// exhausted budget would take every candidate off the plan for a condition
	// whose correct answer is a 429 with a retry hint — turning a rate limit
	// into a routing failure.
	if !e.Limit.IsSpendCeiling() {
		return false
	}
	// And only a ceiling that REJECTS on breach excludes. Degrade caps the cost
	// tier and expects routing to keep serving (09 §6.4); queue is backpressure.
	// An empty OnExceed is reject, matching the limiter's own default.
	if e.Limit.OnExceed != "" && e.Limit.OnExceed != limiter.ActionReject {
		return false
	}
	return e.State.Remaining <= 0
}

// budgetKeyOf renders a probe's view key, rejecting probes that name nothing.
func budgetKeyOf(p BudgetProbe) (budgetProbeKey, bool) {
	if p.Subject == "" || p.Target.IsZero() {
		return budgetProbeKey{}, false
	}
	return budgetProbeKey{subject: p.Subject, target: targetKey(p.Target)}, true
}

// budgetLineageKey renders the identity a Peek actually answers for, so probes
// that would receive the same answer share one round-trip.
//
// It is built from limiter.Lineage rather than from the principal's fields
// directly, so this feed and the limiter agree on which rungs are present — the
// provider-account rung, notably, is absent when the account is unknown, and a
// key that assumed otherwise would split one reading into two.
func budgetLineageKey(p BudgetProbe) string {
	var b strings.Builder
	for _, s := range limiter.Lineage(p.Principal, p.ProviderAccount) {
		b.WriteString(s.String())
		b.WriteByte('|')
	}
	b.WriteString(p.Class)
	return b.String()
}
