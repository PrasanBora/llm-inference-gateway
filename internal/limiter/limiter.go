package limiter

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// The reserve → settle → reconcile protocol (09 §3, ADR-0006).
//
// To admit a request the limiter must decrement a counter by the request's token
// cost. At admission only INPUT tokens are known; output tokens — usually the
// majority of both the token count and the money — are unknowable until the
// provider finishes generating. Deferring the decision until then is not an
// option, because the entire point of running before normalization and routing is
// to reject before the expensive call. So the limiter commits on an estimate and
// corrects afterwards:
//
//  1. RESERVE (pre-call, synchronous). Atomically check-and-decrement every
//     counter on the request's lineage by the estimate. If any would go short,
//     reject now — cheaply, before any provider work.
//  2. ACCRUE (per chunk, streams only). As output arrives, convert part of the
//     hold into real consumption. This keeps counters near truth during a stream
//     that may run for tens of seconds, and lets the limiter STOP a stream that is
//     overrunning its estimate — enforcement a batch-only model cannot do.
//  3. SETTLE (post-call). The provider reports the actual. Refund the unused hold
//     or charge the overage.
//
// The invariant that makes it sound: EVERY RESERVATION IS SETTLED EXACTLY ONCE,
// whether by completion, error, timeout, or cancellation. A reservation never
// settled is a permanent quota leak that throttles a subject which consumed
// nothing, which is why settlement is a reliability concern and why the TTL sweep
// (09 §3.5) exists as its backstop.

// Pricer is the narrow interface the limiter needs from the cost package.
//
// # The assumption this encodes
//
// Cost is a DERIVED dimension, not an independent one (09 §2.1): cost = tokens ×
// the price of the model that served the request. The limiter does not own price
// tables, attribution, or rollups — internal/cost does — and it deliberately does
// not keep a cost counter that could drift from the token counter. It asks for a
// figure and meters that.
//
// The awkward part, stated plainly: the limiter runs BEFORE routing, so the model
// that will serve the request is not chosen yet. modelHint is therefore the
// logical model or a candidate, and an implementation must price it
// CONSERVATIVELY — the most expensive plausible candidate — because a hard cost
// ceiling reserved against an optimistic price can be breached before settle
// notices (09 §3.3).
//
// ok is false when no price is known. That is not an edge case to shrug at: a
// hard cost ceiling that cannot price a request cannot enforce itself, which is
// the same blindness as a store outage and takes the same fail-closed posture.
type Pricer interface {
	EstimateCost(modelHint string, inputTokens, outputTokens int) (cost MicroCents, ok bool)
}

// OutputEstimator predicts a request's output length (09 §3.2).
//
// It is an interface because estimate quality is a tunable, measurable quantity
// and the sources form a preference order: the caller-declared max_tokens (a hard
// ceiling, never an under-estimate), a historical distribution per (product,
// model, prompt shape) read at a high percentile, or a prompt-conditioned
// heuristic. Its error distribution is itself a metric (09 §11) — the one metric a
// request-count limiter has nothing to put in.
type OutputEstimator interface {
	EstimateOutput(req Request, bias ReserveBias) int
}

// Request is the limiter's input: what is known about a request at admission,
// which is deliberately less than the canonical form (04 §2.3).
type Request struct {
	RequestID string
	Principal auth.Principal

	// ProviderAccount names the vendor account whose quota this request will draw
	// on, when it is known. Empty omits the provider-account rung of the lineage.
	ProviderAccount string

	// Class is the workload class used to select a partitioned capacity share —
	// "interactive", "batch" (09 §9.1). Empty draws only on unclassed limits.
	Class string

	Stream bool

	// EstInputTokens is the pre-flight input estimate. Exact when a tokenizer ran,
	// coarse when derived from body size (Policy.EstimateInputTokens).
	EstInputTokens int

	// MaxTokens is the caller-declared output ceiling. It is the safest reserve
	// available at this point — often a large over-estimate, never an
	// under-estimate (09 §3.2).
	MaxTokens int

	// ModelHint is the logical or candidate model used to price the estimate.
	ModelHint string
}

// Usage is settled truth: what a request actually consumed.
type Usage struct {
	InputTokens  int
	OutputTokens int

	// Cost is the priced figure from internal/cost. It is a pointer so that "the
	// cost record has not arrived" is distinguishable from "the request cost
	// nothing" — the same discipline gateway.Accounting uses for its True* fields.
	// When nil the limiter prices the tokens itself via the Pricer, and records
	// that provenance rather than silently substituting.
	Cost *MicroCents
}

// Charge is an amount expressed across the dimensions a request moves.
type Charge struct {
	Requests int64
	Tokens   int64
	Cost     MicroCents
}

// DegradeDirective is the cost-tier ceiling the limiter hands to routing when a
// budget's on-exceed action is degrade (09 §6.4).
//
// The limiter does not pick a model. It caps what routing may spend, and routing
// — which owns model knowledge — chooses within that cap. Keeping the two
// separate is what lets "fall back to a cheaper model when the budget is tight" be
// a policy rather than a hard-coded model list in the limiter.
type DegradeDirective struct {
	CostTier string
	Reason   string
}

// Decision is the limiter's admission outcome.
type Decision struct {
	Admitted bool

	// Reservation is the hold to settle. Non-nil exactly when Admitted.
	Reservation *Reservation

	// Err is the canonical rejection, non-nil exactly when not Admitted.
	Err *canonical.Error

	// Signal is the quota state for the response headers, present either way
	// (09 §8.1).
	Signal Signal

	// Degradations records every fail-open, fail-closed, and unpriced decision
	// taken (04 §9, ADR-0013). The caller appends these to the request context so
	// the ladder is a per-request observable rather than a design-doc concept.
	Degradations []canonical.Degradation

	// Degrade is set when a budget's action is degrade rather than reject.
	Degrade *DegradeDirective

	// QueueFor is set when the binding limit's action is queue: the request was
	// not admitted, but waiting this long would let it through, so a
	// latency-tolerant workload can absorb the limit as backpressure instead of a
	// rejection (09 §6.4).
	QueueFor time.Duration

	// NearLimit lists meters past their soft warning threshold, for the
	// near-limit alerts that give tenants runway before the wall (09 §6.2, §11).
	NearLimit []SignalEntry
}

// reservedMeterRef is one meter this reservation holds, with the policy it came
// from so settlement can price it and errors can name it.
type reservedMeterRef struct {
	key     string
	bound   boundLimit
	release bool
}

// Reservation is a live hold. It is safe for concurrent use because a streaming
// request accrues from the pump goroutine while the request goroutine may settle.
type Reservation struct {
	ID string

	// Estimate is what was reserved, kept for the estimate-error metric (09 §11).
	Estimate Charge

	// meters and local are set once, before the reservation is handed to the
	// caller, and never mutated afterwards — so they are read without the mutex
	// from the pump goroutine. accrued and settled ARE mutated after hand-off and
	// are always guarded.
	meters []reservedMeterRef
	local  bool

	mu      sync.Mutex
	accrued Charge
	settled bool
}

// Accrued returns the consumption observed so far.
func (r *Reservation) Accrued() Charge {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.accrued
}

// Settled reports whether this reservation has already been closed.
func (r *Reservation) Settled() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settled
}

// Outcome is the result of settling or cancelling a reservation.
type Outcome struct {
	// Settled is false when the reservation was already closed or had been swept
	// as an orphan — the exactly-once guard, reported rather than hidden.
	Settled bool

	Refunded map[string]int64
	Charged  map[string]int64

	// Deferred is true when settlement could not reach the store and the
	// reservation was left for the TTL sweep. The counter stays depressed for at
	// most one TTL instead of forever (09 §3.5).
	Deferred bool

	// TokenEstimateError is actual − estimate on the token dimension: the signal
	// that tells an operator whether the estimator is biased, and by how much
	// (09 §11).
	TokenEstimateError int64

	Degradations []canonical.Degradation
}

// AccrueOutcome is the result of a per-chunk accrual.
type AccrueOutcome struct {
	// Live is false when the reservation is gone; the accrual was dropped.
	Live bool

	// ExceededHard names hard ceilings the accrued total has crossed. A non-empty
	// value is the instruction to cancel upstream and terminate the stream with
	// budget_exceeded — the streaming teeth behind token-aware limiting
	// (10 §6.1).
	ExceededHard []string

	// ExceededSoft names soft thresholds crossed. These warn; they do not stop.
	ExceededSoft []string

	Degradations []canonical.Degradation
}

// Options configures a Limiter.
type Options struct {
	// Store is the shared counter store. Required.
	Store Store

	// Pricer prices token estimates. Optional; without it, cost-dimension limits
	// cannot be enforced and are handled per their fail posture.
	Pricer Pricer

	// Estimator predicts output length. Optional; the default derives it from
	// EstimatePolicy.
	Estimator OutputEstimator

	// Now and NewID are injectable so the reserve/settle protocol — whose whole
	// difficulty is time and identity — is testable without sleeping.
	Now   func() time.Time
	NewID func() string
}

// Limiter is the token-aware rate-limiting and budget stage.
type Limiter struct {
	store     Store
	pricer    Pricer
	estimator OutputEstimator
	guard     *Guard
	now       func() time.Time
	newID     func() string

	// compiled is swapped atomically on policy reload, so a config change never
	// leaves a request observing a half-applied policy (04 §6, ADR-0014).
	compiled atomic.Pointer[Compiled]
}

// New builds a Limiter over a compiled policy.
func New(p Policy, opts Options) (*Limiter, error) {
	if opts.Store == nil {
		return nil, fmt.Errorf("limiter: a store is required")
	}
	compiled, err := p.Compile()
	if err != nil {
		return nil, err
	}

	l := &Limiter{
		store:     opts.Store,
		pricer:    opts.Pricer,
		estimator: opts.Estimator,
		guard:     NewGuard(compiled.policy.Degraded),
		now:       opts.Now,
		newID:     opts.NewID,
	}
	if l.now == nil {
		l.now = time.Now
	}
	if l.newID == nil {
		l.newID = randomID
	}
	if l.estimator == nil {
		l.estimator = policyEstimator{est: compiled.policy.Estimate}
	}
	l.compiled.Store(compiled)
	return l, nil
}

// SetPolicy swaps the active policy (hot reload, ADR-0014).
//
// Reservations already held against the old policy settle against the NEW one's
// capacities, because the store holds only counters and the spec travels with the
// operation. A refund therefore clamps to the new ceiling — the honest behavior
// when an operator lowers a limit mid-flight, since the alternative is refunding
// capacity above a ceiling that now exists.
func (l *Limiter) SetPolicy(p Policy) error {
	compiled, err := p.Compile()
	if err != nil {
		return err
	}
	l.compiled.Store(compiled)
	return nil
}

// Guard exposes the degraded-operation state for metrics and health reporting.
func (l *Limiter) Guard() *Guard { return l.guard }

// Policy returns the active compiled policy.
func (l *Limiter) Policy() Policy { return l.compiled.Load().policy }

// Reserve makes the admission decision (09 §3.1).
//
// It returns a Decision rather than an error because rejection is a normal,
// expected outcome carrying structured detail — which limit bound, how long until
// it clears, whether waiting helps — and collapsing that into an error value would
// throw away the parts the caller needs.
func (l *Limiter) Reserve(ctx context.Context, req Request) Decision {
	now := l.now()
	cfg := l.compiled.Load()

	account := req.ProviderAccount
	if account == "" {
		account = cfg.policy.ProviderAccount
	}
	lineage := Lineage(req.Principal, account)
	bound := cfg.resolve(lineage, req.Class)
	if len(bound) == 0 {
		// No policy applies. Admitting with an empty reservation is correct and
		// must stay cheap: an unlimited principal should not pay for a store
		// round-trip to discover it has no limits.
		return Decision{Admitted: true, Reservation: &Reservation{ID: l.id(req)}}
	}

	dec := Decision{}
	groups, charges, degradations, blocked := l.buildCharges(cfg, req, bound, now)
	dec.Degradations = degradations
	if blocked != nil {
		l.guard.RecordFailClosed()
		dec.Err = blocked
		return dec
	}
	if len(groups) == 0 {
		return Decision{Admitted: true, Reservation: &Reservation{ID: l.id(req)}, Degradations: degradations}
	}

	id := l.id(req)
	res, err := l.store.Admit(ctx, AdmitOp{
		ID:     id,
		TTL:    cfg.policy.Reservation.TTL,
		Now:    now,
		Groups: groups,
	})
	if err != nil {
		if !IsStoreOutage(err) {
			l.guard.MarkHealthy()
			dec.Err = canonical.Wrap(canonical.CodeInternal, err, "the limiter could not evaluate this request")
			return dec
		}
		return l.degraded(dec, cfg, charges, id, now, err)
	}
	l.guard.MarkHealthy()

	entries := zipStates(charges, res.States)
	dec.Signal = BuildSignal(cfg.policy.Currency, entries)
	dec.NearLimit = nearLimit(entries)

	if !res.Admitted {
		bl, ok := chargeFor(charges, res.Binding)
		if !ok {
			dec.Err = canonical.Newf(canonical.CodeRateLimited,
				"a rate limit was exceeded").WithRetryAfter(retryAfterMS(res.RetryAfter))
			return dec
		}
		if bl.bound.Limit.action() == ActionQueue {
			// Queue turns the limit into backpressure for a workload that can
			// absorb it. The limiter reports the wait; whether to hold the request
			// is the caller's call, bounded by its own deadline (ADR-0012).
			dec.QueueFor = res.RetryAfter
		}
		dec.Err = Reject(bl.bound.Limit, bl.bound.Subject, stateFor(res.States, res.Binding), res.RetryAfter)
		return dec
	}

	reservation := &Reservation{ID: id, Estimate: chargeTotals(charges, res.Chosen)}
	for _, key := range res.Chosen {
		if c, ok := chargeFor(charges, key); ok {
			reservation.meters = append(reservation.meters, reservedMeterRef{
				key:     key,
				bound:   c.bound,
				release: c.charge.ReleaseOnSettle,
			})
		}
	}

	// An overdrawn meter is a breach that was admitted on purpose: a soft
	// threshold warns, a degrade action caps what routing may spend.
	for _, key := range res.Overdrawn {
		c, ok := chargeFor(charges, key)
		if !ok {
			continue
		}
		if c.bound.Limit.action() == ActionDegrade && dec.Degrade == nil {
			dec.Degrade = &DegradeDirective{
				CostTier: c.bound.Limit.DegradeTier,
				Reason:   fmt.Sprintf("%s %s budget exhausted", c.bound.Subject, c.bound.Limit.Dimension),
			}
		}
	}

	dec.Admitted = true
	dec.Reservation = reservation
	return dec
}

// degraded applies the split failure posture when the store could not answer
// (ADR-0013, 09 §7).
//
// Every bound limit is classified independently, and the ORDER of resolution is
// the design: a single fail-closed ceiling rejects the request outright, whatever
// the fail-open limits would have allowed. That asymmetry is the point — it is
// what stops "most of your limits are fine" from becoming "so we spent the money".
func (l *Limiter) degraded(dec Decision, cfg *Compiled, charges []meterCharge, id string, now time.Time, cause error) Decision {
	outage := l.guard.MarkUnavailable(now)

	// Pass one: any hard ceiling that cannot be verified rejects. This runs to
	// completion before any fail-open admission is considered.
	for _, c := range charges {
		if l.guard.Posture(c.bound.Limit, outage) != FailClosed {
			continue
		}
		l.guard.RecordFailClosed()
		dec.Degradations = append(dec.Degradations, degradation(DegradeFailClosed, c.key, outage,
			"posture=closed cause="+storeCause(cause)))
		dec.Err = RejectUnverifiable(c.bound.Limit, c.bound.Subject, cfg.policy.Degraded.TightenAfter)
		return dec
	}

	// Pass two: fail-open limits fall back to a conservative per-instance bucket.
	// "Fail-open" is never truly open — the local cap still bounds the fleet's
	// aggregate admission, it just bounds it without coordination.
	for _, c := range charges {
		admitted, retry := l.guard.AdmitLocal(c.bound.Limit, c.key, c.charge.Amount, now, outage)
		if admitted {
			dec.Degradations = append(dec.Degradations, degradation(DegradeFailOpen, c.key, outage,
				fmt.Sprintf("posture=open local_bucket=1/%d", cfg.policy.Degraded.ExpectedInstances)))
			continue
		}
		dec.Degradations = append(dec.Degradations, degradation(DegradeLocalReject, c.key, outage,
			"posture=open rejected_by=local_bucket"))
		dec.Err = Reject(c.bound.Limit, c.bound.Subject, MeterState{Limit: c.bound.Limit.Allowance}, retry)
		return dec
	}

	// Admitted blind. The reservation is marked local so settlement does not go
	// looking for a hold that was never created in the shared store, and the
	// degradations above record for how long and against which meters enforcement
	// was degraded (09 §11).
	//
	// Decision.Signal is deliberately left empty on this path: the quota headers
	// describe shared counters that could not be read, and emitting a stale or
	// locally-invented figure would tell a cooperative client to pace itself
	// against a number that is not the limit.
	dec.Admitted = true
	dec.Reservation = &Reservation{ID: id, local: true, Estimate: chargeTotalsAll(charges)}
	return dec
}

// Accrue converts observed consumption into charge mid-flight (09 §3.4,
// 10 §6.1).
//
// delta is the INCREMENT since the last accrual, not a running total. Callers
// that only learn usage at end-of-stream should accrue their locally-counted
// deltas anyway: without accrual a cancelled stream refunds tokens the provider
// really generated, which trades a reliability problem for an accounting one
// (10 §6.2).
func (l *Limiter) Accrue(ctx context.Context, res *Reservation, delta Usage) (AccrueOutcome, error) {
	if res == nil || len(res.meters) == 0 {
		return AccrueOutcome{Live: false}, nil
	}
	if res.local {
		// Nothing in the shared store to accrue against. The local bucket already
		// charged the estimate and cannot be reconciled; recording that honestly
		// beats pretending the accrual landed.
		return AccrueOutcome{Live: false}, nil
	}

	now := l.now()
	inc := l.deltaCharge(delta)

	res.mu.Lock()
	if res.settled {
		res.mu.Unlock()
		return AccrueOutcome{Live: false}, nil
	}
	res.accrued.Requests += inc.Requests
	res.accrued.Tokens += inc.Tokens
	res.accrued.Cost += inc.Cost
	byMeter := amountsFor(res.meters, inc)
	res.mu.Unlock()

	out, err := l.store.Accrue(ctx, AccrueOp{ID: res.ID, Now: now, Delta: byMeter})
	if err != nil {
		if IsStoreOutage(err) {
			outage := l.guard.MarkUnavailable(now)
			// A lost accrual is not a rejection: the request is already in flight
			// and killing it now would waste the tokens already generated. It
			// becomes an under-count that the final settle corrects, or that the
			// sweep bounds.
			return AccrueOutcome{
				Live:         true,
				Degradations: []canonical.Degradation{degradation(DegradeFailOpen, res.ID, outage, "phase=accrue")},
			}, nil
		}
		return AccrueOutcome{}, fmt.Errorf("limiter: accrue: %w", err)
	}
	l.guard.MarkHealthy()

	outcome := AccrueOutcome{Live: out.Live}
	for _, key := range out.Exceeded {
		for _, m := range res.meters {
			if m.key != key {
				continue
			}
			if m.bound.Limit.Enforcement == EnforceHard && m.bound.Limit.action() == ActionReject {
				outcome.ExceededHard = append(outcome.ExceededHard, key)
			} else {
				outcome.ExceededSoft = append(outcome.ExceededSoft, key)
			}
		}
	}
	return outcome, nil
}

// Settle closes a reservation against the provider-reported truth (09 §3.1).
func (l *Limiter) Settle(ctx context.Context, res *Reservation, usage Usage) (Outcome, error) {
	return l.close(ctx, res, l.totalCharge(usage))
}

// Cancel closes a reservation for a stream that was aborted (10 §5.2, §6.1).
//
// It settles at whatever was ACCRUED, which is exactly the required semantics: a
// cancelled stream must not be billed for tokens never generated, but must still
// be charged for what WAS generated. The un-generated tail of the reservation is
// refunded promptly, because a cancellation that does not reach the limiter leaks
// reserved quota — the limiter's version of the cost leak the streaming stage
// exists to prevent (Scenario D).
//
// A reservation that was never accrued refunds in full, which is correct: nothing
// was observed as generated.
func (l *Limiter) Cancel(ctx context.Context, res *Reservation) (Outcome, error) {
	if res == nil {
		return Outcome{}, nil
	}
	consumed := res.Accrued()
	consumed.Requests = 1
	return l.close(ctx, res, consumed)
}

func (l *Limiter) close(ctx context.Context, res *Reservation, consumed Charge) (Outcome, error) {
	if res == nil || len(res.meters) == 0 {
		return Outcome{Settled: false}, nil
	}

	res.mu.Lock()
	if res.settled {
		res.mu.Unlock()
		// Exactly-once is enforced here as well as in the store, so a duplicate
		// settle costs nothing — not even a round-trip.
		return Outcome{Settled: false}, nil
	}
	res.settled = true
	local := res.local
	estimate := res.Estimate
	byMeter := amountsFor(res.meters, consumed)
	res.mu.Unlock()

	if local {
		return Outcome{Settled: false, TokenEstimateError: consumed.Tokens - estimate.Tokens}, nil
	}

	now := l.now()
	out, err := l.store.Settle(ctx, SettleOp{ID: res.ID, Now: now, Consumed: byMeter})
	if err != nil {
		if IsStoreOutage(err) {
			outage := l.guard.MarkUnavailable(now)
			// The hold is left for the TTL sweep rather than retried inline:
			// settlement is off the critical path (09 §10) and the sweep is the
			// mechanism that already exists for exactly this loss (09 §3.5).
			return Outcome{
				Deferred:           true,
				TokenEstimateError: consumed.Tokens - estimate.Tokens,
				Degradations: []canonical.Degradation{
					degradation(DegradeSettleLost, res.ID, outage, "left_for=ttl_sweep"),
				},
			}, nil
		}
		return Outcome{}, fmt.Errorf("limiter: settle: %w", err)
	}
	l.guard.MarkHealthy()

	return Outcome{
		Settled:            out.Settled,
		Refunded:           out.Refunded,
		Charged:            out.Charged,
		TokenEstimateError: consumed.Tokens - estimate.Tokens,
	}, nil
}

// Sweep reclaims reservations whose settle never arrived (09 §3.5).
//
// It is meant to run from a background ticker, not from the request path. Bucket
// meters largely self-heal — an orphaned hold is refilled away within one window —
// but calendar windows and concurrency gauges do not refill, so without this a
// crashed instance permanently depresses a monthly budget and permanently consumes
// a concurrency slot.
func (l *Limiter) Sweep(ctx context.Context) (int, error) {
	cfg := l.compiled.Load()
	n, err := l.store.Sweep(ctx, l.now(), cfg.policy.Reservation.SweepBatch)
	if err != nil {
		if IsStoreOutage(err) {
			l.guard.MarkUnavailable(l.now())
			return 0, nil
		}
		return 0, fmt.Errorf("limiter: sweep: %w", err)
	}
	l.guard.MarkHealthy()
	return n, nil
}

// Peek reads the quota state for a request without reserving, for signalling on
// responses that did not pass through Reserve (a cache hit, or an admission taken
// under the degraded local bucket).
func (l *Limiter) Peek(ctx context.Context, req Request) (Signal, error) {
	now := l.now()
	cfg := l.compiled.Load()

	account := req.ProviderAccount
	if account == "" {
		account = cfg.policy.ProviderAccount
	}
	bound := cfg.resolve(Lineage(req.Principal, account), req.Class)
	if len(bound) == 0 {
		return Signal{Currency: cfg.policy.Currency}, nil
	}

	specs := make([]MeterSpec, 0, len(bound))
	for _, b := range bound {
		specs = append(specs, cfg.spec(b, now))
	}
	states, err := l.store.Peek(ctx, now, specs)
	if err != nil {
		if IsStoreOutage(err) {
			l.guard.MarkUnavailable(now)
			return Signal{Currency: cfg.policy.Currency}, nil
		}
		return Signal{}, fmt.Errorf("limiter: peek: %w", err)
	}
	l.guard.MarkHealthy()

	entries := make([]SignalEntry, 0, len(states))
	for i, b := range bound {
		if i < len(states) {
			entries = append(entries, SignalEntry{Limit: b.Limit, Subject: b.Subject, State: states[i]})
		}
	}
	return BuildSignal(cfg.policy.Currency, entries), nil
}

// meterCharge is a resolved limit, its meter spec, and the amount to reserve.
type meterCharge struct {
	key    string
	bound  boundLimit
	charge MeterCharge
}

// buildCharges turns the resolved limit matrix into the atomic admission's
// groups.
//
// The per-limit reserve amount is NOT a single global estimate: a hard limit
// reserves worst-case and a soft limit reserves typical, because the two have
// opposite costs of being wrong (09 §3.3). One request therefore decrements
// different meters by different amounts, and each is settled against the same
// actual — the hard meter gets a refund, the soft meter gets charged the delta.
func (l *Limiter) buildCharges(cfg *Compiled, req Request, bound []boundLimit, now time.Time) (
	groups [][]MeterCharge, charges []meterCharge, degradations []canonical.Degradation, blocked *canonical.Error) {

	order := make([]string, 0, len(bound))
	byGroup := make(map[string][]MeterCharge, len(bound))

	for _, b := range bound {
		amount, ok, deg := l.amountFor(req, b)
		if deg != nil {
			degradations = append(degradations, *deg)
		}
		if !ok {
			// The only way a charge is unresolvable is an unpriced cost limit. A
			// hard ceiling that cannot price the request cannot enforce itself, so
			// it fails closed for the same reason a store outage does.
			if b.Limit.IsSpendCeiling() {
				return nil, nil, degradations, RejectUnpriced(b.Limit, b.Subject, req.ModelHint)
			}
			continue
		}
		if amount <= 0 {
			continue
		}

		mc := MeterCharge{
			Meter:           cfg.spec(b, now),
			Amount:          amount,
			MinLevel:        b.Limit.Floor,
			ReleaseOnSettle: b.Limit.Dimension == DimConcurrency,
			Overdraft:       b.Limit.Enforcement == EnforceSoft || b.Limit.action() == ActionDegrade,
		}

		key := b.Limit.Group
		if key == "" {
			// A limit that stands alone is its own group, keyed by its meter so two
			// ungrouped limits never accidentally become alternatives.
			key = "solo:" + mc.Meter.Key
		}
		if _, seen := byGroup[key]; !seen {
			order = append(order, key)
		}
		byGroup[key] = append(byGroup[key], mc)
		charges = append(charges, meterCharge{key: mc.Meter.Key, bound: b, charge: mc})
	}

	groups = make([][]MeterCharge, 0, len(order))
	for _, key := range order {
		groups = append(groups, byGroup[key])
	}
	return groups, charges, degradations, nil
}

// amountFor computes what one limit reserves for this request.
func (l *Limiter) amountFor(req Request, b boundLimit) (int64, bool, *canonical.Degradation) {
	switch b.Limit.Dimension {
	case DimRequests:
		return 1, true, nil
	case DimConcurrency:
		return 1, true, nil
	case DimTokens, DimProviderQuota:
		out := l.estimator.EstimateOutput(req, b.Limit.bias())
		return int64(req.EstInputTokens + out), true, nil
	case DimCost:
		if l.pricer == nil {
			deg := degradation(DegradeUnpriced, b.Limit.MeterKey(b.Subject), 0, "reason=no_pricer")
			return 0, false, &deg
		}
		out := l.estimator.EstimateOutput(req, b.Limit.bias())
		cost, ok := l.pricer.EstimateCost(req.ModelHint, req.EstInputTokens, out)
		if !ok {
			deg := degradation(DegradeUnpriced, b.Limit.MeterKey(b.Subject), 0,
				"reason=no_price model="+req.ModelHint)
			return 0, false, &deg
		}
		return int64(cost), true, nil
	default:
		return 0, false, nil
	}
}

// deltaCharge maps an INCREMENT of usage onto the dimensions the meters count.
//
// The requests dimension is deliberately zero. A request is one request however
// many chunks it streams in, so accruing it per chunk would charge the
// request-rate meter once per token — a meter that then measures chattiness
// rather than traffic.
func (l *Limiter) deltaCharge(u Usage) Charge {
	return Charge{Tokens: int64(u.InputTokens + u.OutputTokens), Cost: l.costOf(u)}
}

// totalCharge maps a request's FINAL usage onto the dimensions the meters count.
//
// Requests is one, always. A request that was cancelled, errored, or returned
// nothing still happened, and refunding it to the request-rate meter would let a
// caller generate unlimited admissions by cancelling every one of them.
func (l *Limiter) totalCharge(u Usage) Charge {
	return Charge{Requests: 1, Tokens: int64(u.InputTokens + u.OutputTokens), Cost: l.costOf(u)}
}

func (l *Limiter) costOf(u Usage) MicroCents {
	if u.Cost != nil {
		return *u.Cost
	}
	if l.pricer != nil {
		// No cost record arrived. Pricing it here keeps the cost meter from
		// silently under-counting, and the figure is marked as gateway-derived by
		// the absence of Usage.Cost rather than presented as authoritative.
		if cost, ok := l.pricer.EstimateCost("", u.InputTokens, u.OutputTokens); ok {
			return cost
		}
	}
	return 0
}

func (l *Limiter) id(req Request) string {
	if req.RequestID != "" {
		// Reusing the request id makes a reservation traceable to the request that
		// created it in one join, which is what makes an orphaned hold debuggable
		// rather than merely countable.
		return req.RequestID
	}
	return l.newID()
}

// spec renders a bound limit as the store's meter specification.
func (c *Compiled) spec(b boundLimit, now time.Time) MeterSpec {
	spec := MeterSpec{Key: b.meterKey(), Capacity: b.Limit.Allowance}

	switch {
	case b.Limit.Dimension == DimConcurrency:
		spec.Kind = MeterGauge
	case b.Limit.Window.IsCalendar():
		spec.Kind = MeterWindow
		spec.ResetNanos = c.periodEnd(b.Limit.Window, now).UnixNano()
		spec.Rollover = b.Limit.Window.Rollover
		spec.RolloverCap = b.Limit.Allowance
	default:
		spec.Kind = MeterBucket
		spec.Refill = b.Limit.Allowance
		spec.RefillWindow = b.Limit.Window.Interval
		if b.Limit.Burst > 0 {
			spec.Capacity = b.Limit.Burst
		}
	}
	return spec
}

// amountsFor projects a Charge onto each meter this reservation holds.
func amountsFor(meters []reservedMeterRef, c Charge) map[string]int64 {
	out := make(map[string]int64, len(meters))
	for _, m := range meters {
		switch m.bound.Limit.Dimension {
		case DimRequests:
			out[m.key] = c.Requests
		case DimTokens, DimProviderQuota:
			out[m.key] = c.Tokens
		case DimCost:
			out[m.key] = int64(c.Cost)
		case DimConcurrency:
			// Released in full at settle; the value is ignored by the store.
			out[m.key] = 0
		}
	}
	return out
}

func chargeFor(charges []meterCharge, key string) (meterCharge, bool) {
	for _, c := range charges {
		if c.key == key {
			return c, true
		}
	}
	return meterCharge{}, false
}

// chargeTotals records what was reserved on the meters actually chosen, per
// dimension, for the estimate-error metric.
func chargeTotals(charges []meterCharge, chosen []string) Charge {
	var out Charge
	for _, key := range chosen {
		c, ok := chargeFor(charges, key)
		if !ok {
			continue
		}
		out = accumulate(out, c)
	}
	return out
}

func chargeTotalsAll(charges []meterCharge) Charge {
	var out Charge
	for _, c := range charges {
		out = accumulate(out, c)
	}
	return out
}

// accumulate takes the LARGEST reserve seen per dimension.
//
// Several meters on one dimension reserve different amounts (hard reserves
// worst-case, soft reserves typical — 09 §3.3), so summing them would report an
// estimate several times the request's actual size and make the estimate-error
// metric meaningless. The largest is the request's effective reserve.
func accumulate(out Charge, c meterCharge) Charge {
	switch c.bound.Limit.Dimension {
	case DimRequests:
		if c.charge.Amount > out.Requests {
			out.Requests = c.charge.Amount
		}
	case DimTokens, DimProviderQuota:
		if c.charge.Amount > out.Tokens {
			out.Tokens = c.charge.Amount
		}
	case DimCost:
		if MicroCents(c.charge.Amount) > out.Cost {
			out.Cost = MicroCents(c.charge.Amount)
		}
	}
	return out
}

func zipStates(charges []meterCharge, states []MeterState) []SignalEntry {
	out := make([]SignalEntry, 0, len(states))
	for _, st := range states {
		if c, ok := chargeFor(charges, st.Key); ok {
			out = append(out, SignalEntry{Limit: c.bound.Limit, Subject: c.bound.Subject, State: st})
		}
	}
	return out
}

func stateFor(states []MeterState, key string) MeterState {
	for _, st := range states {
		if st.Key == key {
			return st
		}
	}
	return MeterState{}
}

// nearLimit selects meters past their soft warning threshold (09 §6.2).
func nearLimit(entries []SignalEntry) []SignalEntry {
	var out []SignalEntry
	for _, e := range entries {
		bp := e.Limit.SoftAtBP
		if bp <= 0 || e.State.Limit <= 0 {
			continue
		}
		used := e.State.Limit - e.State.Remaining
		if used*10_000 >= e.State.Limit*int64(bp) {
			out = append(out, e)
		}
	}
	return out
}

// policyEstimator is the default OutputEstimator: max_tokens for a worst-case
// reserve, a policy constant for a typical one (09 §3.2).
//
// It is intentionally the simplest thing that satisfies the asymmetry the design
// requires. A historical p90 per (product, model, prompt shape) is strictly better
// and is where this seam exists to be replaced; shipping the naive version behind
// the interface keeps the reserve/settle protocol correct now and makes the
// estimator's accuracy a measurable thing to improve rather than a rewrite.
type policyEstimator struct{ est EstimatePolicy }

// EstimateOutput implements OutputEstimator.
func (p policyEstimator) EstimateOutput(req Request, bias ReserveBias) int {
	est := p.est.withDefaults()

	ceiling := req.MaxTokens
	if ceiling <= 0 {
		// No declared ceiling means no safe upper bound, so policy supplies one. A
		// hard limit cannot reserve against "unknown".
		ceiling = est.DefaultMaxOutputTokens
	}
	if bias == BiasWorstCase {
		return ceiling
	}
	if est.TypicalOutputTokens < ceiling {
		return est.TypicalOutputTokens
	}
	return ceiling
}

// storeCause renders the outage cause for the degradation record.
//
// It is the error's own text, not a re-classification: an operator reading
// `degradations` after an incident needs to know whether the store refused, timed
// out, or was unreachable, and the limiter has no better information about that
// than the error it was handed.
func storeCause(err error) string {
	if err == nil {
		return "unknown"
	}
	return err.Error()
}

// randomID generates a reservation id for requests that did not carry one.
func randomID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		// A reservation id only needs to be unique among live reservations, so a
		// time-based fallback is sufficient and is better than failing admission
		// over an entropy hiccup.
		return "res_" + time.Now().Format("20060102150405.000000000")
	}
	return "res_" + hex.EncodeToString(b[:])
}
