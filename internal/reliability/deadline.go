package reliability

import (
	"context"
	"time"
)

// BudgetConfig is the three-limit bound on one whole request (11 §6.1).
//
// All three bind simultaneously and the tightest wins. A request ends because it
// succeeded, because it ran out of attempts, or because it ran out of time —
// whichever comes first.
type BudgetConfig struct {
	// MaxAttempts caps the TOTAL number of provider attempts for the request,
	// summed across every retry and every failover. This is the single most
	// important number for cost containment (11 §6.1): it caps the cost
	// multiplier of one request at a small constant, no matter how many
	// candidates the router produced.
	MaxAttempts int `yaml:"max_attempts"`

	// PerAttempt bounds one individual network attempt, so a single hung target
	// cannot stall the request until the overall deadline.
	PerAttempt time.Duration `yaml:"per_attempt"`

	// MinViable is the least remaining budget worth starting an attempt with.
	//
	// This is the concrete form of ADR-0012's rejection of Alternative B. An
	// attempt begun with 50ms left is not a chance at success, it is a guaranteed
	// mid-flight cancellation that still spends input tokens — pure waste and
	// pure amplification, applied at the moment the system is least healthy.
	//
	// It is sized to connection setup plus a plausible first byte, NOT to a
	// complete generation. Sizing it to a full generation would mean a request
	// with two seconds left never tries at all, converting a recoverable slow
	// path into a certain failure — the opposite mistake, and the more common one.
	MinViable time.Duration `yaml:"min_viable"`

	// RequestTimeout is the fallback relative budget used only when the inbound
	// context carries no deadline. Ingress normally establishes the absolute
	// deadline (ADR-0012) and this layer only ever narrows it; this field exists
	// so a caller that skipped that step still gets a bound rather than none.
	RequestTimeout time.Duration `yaml:"request_timeout"`

	// LateTimeoutPercent is the share of PerAttempt after which a timeout is
	// treated as LATE, per the 11 §5.2 hazard. A timeout that fired at 95% of its
	// budget is weak evidence that trying the same target again will beat the
	// clock; a timeout that fired because the connection never established is
	// different evidence entirely. Past this mark the layer prefers a fresh
	// candidate over another try at the target that just missed.
	LateTimeoutPercent int `yaml:"late_timeout_percent"`
}

func (c BudgetConfig) withDefaults() BudgetConfig {
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 3
	}
	if c.RequestTimeout <= 0 {
		c.RequestTimeout = 60 * time.Second
	}
	if c.PerAttempt <= 0 {
		c.PerAttempt = c.RequestTimeout
	}
	if c.MinViable <= 0 {
		c.MinViable = 200 * time.Millisecond
	}
	if c.LateTimeoutPercent <= 0 || c.LateTimeoutPercent > 100 {
		c.LateTimeoutPercent = 80
	}
	return c
}

// Budget is a BudgetConfig resolved against one request's absolute deadline.
type Budget struct {
	cfg BudgetConfig

	// Deadline is the ABSOLUTE instant by which the whole request must be done
	// (ADR-0012). Every attempt and every backoff draws from the interval between
	// now and this instant; nothing in this package may move it later.
	Deadline time.Time
}

// StopReason names why the candidate walk ended without a response. It is the
// input to the single normalized error of 11 §13, and it is a distinct type
// because "we ran out of attempts" and "we ran out of time" are different
// operational facts that on-call must be able to tell apart.
type StopReason string

const (
	// StopCandidatesExhausted means every candidate on the router's list was
	// tried or skipped.
	StopCandidatesExhausted StopReason = "candidates_exhausted"

	// StopAttemptBudget means the total attempt cap was reached with candidates
	// still on the list.
	StopAttemptBudget StopReason = "attempt_budget_exhausted"

	// StopDeadline means the absolute deadline passed.
	StopDeadline StopReason = "deadline_exceeded"

	// StopNoViableBudget means time remained but not enough to be worth spending
	// on an attempt that could not finish (BudgetConfig.MinViable).
	StopNoViableBudget StopReason = "insufficient_deadline_budget"

	// StopNotFailoverable means the last failure is one the decision table
	// forbids failing over — an invalid request, a content filter, an auth
	// failure. The walk stopped because advancing would only pay to reproduce the
	// same answer (11 §4.2).
	StopNotFailoverable StopReason = "failure_not_failoverable"

	// StopCancelled means the caller went away. There is no answer to produce and
	// no posture to take.
	StopCancelled StopReason = "cancelled"

	// StopAllOpen means every candidate's breaker was open, so no network call
	// was made at all — the fail-fast total-outage path of 12 §9.
	StopAllOpen StopReason = "all_candidates_open"
)

// ResolveBudget converts a BudgetConfig and the inbound context into one
// absolute budget for this request.
//
// The context's deadline WINS when it is sooner. That direction is the whole
// point of ADR-0012: ingress established an end-to-end promise, and a
// reliability layer that quietly extended it to fit more failover attempts in
// would make the promise unenforceable — the exact failure mode ADR-0012's
// Alternative A was rejected for.
func ResolveBudget(ctx context.Context, cfg BudgetConfig, now time.Time) Budget {
	cfg = cfg.withDefaults()
	deadline := now.Add(cfg.RequestTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	return Budget{cfg: cfg, Deadline: deadline}
}

// tracker is one request's mutable spend against a Budget.
//
// It is deliberately NOT shared with the circuit breaker's counters. 11 §3
// contract 2 makes this a correctness boundary: the breaker counts outcomes over
// a rolling window across requests to decide health, the tracker counts attempts
// within one request to decide when to stop. Conflating them is how a provider
// gets tripped open by the reliability layer's own retries, or how one network
// round-trip consumes two units of attempt budget.
type tracker struct {
	budget Budget
	used   int
}

func newTracker(b Budget) *tracker { return &tracker{budget: b} }

// remaining is the time left on the absolute deadline.
func (t *tracker) remaining(now time.Time) time.Duration { return t.budget.Deadline.Sub(now) }

// canStart reports whether another attempt may be issued, and if not, why.
//
// The order of the checks is the order of the limits' severity: cancellation
// first (there is nobody to answer), then the hard cost cap, then the clock.
func (t *tracker) canStart(ctx context.Context, now time.Time) StopReason {
	if ctx.Err() != nil {
		return StopCancelled
	}
	if t.used >= t.budget.cfg.MaxAttempts {
		return StopAttemptBudget
	}
	left := t.remaining(now)
	switch {
	case left <= 0:
		return StopDeadline
	case left < t.budget.cfg.MinViable:
		return StopNoViableBudget
	}
	return ""
}

// attemptDeadline is the instant this attempt must be finished by: the sooner of
// the per-attempt timeout and the request's absolute deadline.
//
// Taking the minimum is what makes the two limits compose instead of add. A
// per-attempt timeout applied on its own is ADR-0012's rejected Alternative A —
// three 30s hops legally consuming 90s of a 20s promise.
func (t *tracker) attemptDeadline(now time.Time) time.Time {
	perAttempt := now.Add(t.budget.cfg.PerAttempt)
	if t.budget.Deadline.Before(perAttempt) {
		return t.budget.Deadline
	}
	return perAttempt
}

// spend records that one network attempt was made.
func (t *tracker) spend() { t.used++ }

// wait sleeps for a backoff delay, clamped to the remaining budget, and reports
// whether the request may continue afterwards.
//
// Clamping matters as much as bounding: a 4-second backoff on a request with
// 500ms left must not be served by sleeping past the deadline and then
// discovering it. If the delay does not fit alongside a viable attempt, the walk
// stops here rather than burning the remainder of the caller's budget on a pause.
func (t *tracker) wait(ctx context.Context, now time.Time, delay time.Duration) StopReason {
	left := t.remaining(now)
	if delay+t.budget.cfg.MinViable > left {
		if left <= 0 {
			return StopDeadline
		}
		return StopNoViableBudget
	}
	if delay <= 0 {
		return ""
	}

	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return StopCancelled
	case <-timer.C:
		return ""
	}
}

// lateTimeout reports whether an attempt's elapsed time makes its timeout a LATE
// one, in which case 11 §5.2 prefers a fresh candidate over a retry.
func (t *tracker) lateTimeout(elapsed time.Duration) bool {
	threshold := t.budget.cfg.PerAttempt * time.Duration(t.budget.cfg.LateTimeoutPercent) / 100
	return threshold > 0 && elapsed >= threshold
}
