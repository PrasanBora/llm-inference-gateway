package limiter

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// The split failure mode (ADR-0013, 09 §7, 04 §9.4).
//
// This is the most consequential code in the package, and the reason it is
// consequential is that the correct behavior is NOT SYMMETRIC and both mistakes
// are severe in opposite directions:
//
//   - Fail-open on a hard spend ceiling is an unbounded invoice, incurred
//     precisely when nobody can see the meter. A cap that evaporates the moment
//     the store hiccups is not a cap; it sacrifices the one guarantee that cannot
//     be undone (money spent cannot be un-spent) to protect one that can
//     (throughput).
//   - Fail-closed on a rate limit is a self-inflicted outage. A component whose
//     entire purpose is preventing outages turns a transient dependency blip into
//     a total blackout for every principal, including the overwhelming majority
//     of requests nowhere near any limit.
//
// So the posture is chosen per limit type: rate, fairness, and smoothing limits
// fail OPEN to a conservative local bucket; hard spend and quota ceilings fail
// CLOSED. Inverting either half is a defect, and inverting both is not a
// compensating pair.
//
// Two properties keep this honest:
//
//   - "Fail-open" never means "admit everything." It means fall back to an
//     UNCOORDINATED CONSERVATIVE LOCAL LIMIT of allowance/expected-instances, so
//     that with the shared store gone the fleet's aggregate admission is bounded
//     rather than infinite. Precision is given up (the local caps sum to less than
//     the true limit, so the fleet over-rejects somewhat) to retain a bound with
//     no coordination.
//   - Every decision is recorded as a degradation on the request (04 §3, §9), so
//     "served under a fail-open limiter" and "rejected under a fail-closed budget"
//     are both answerable after the fact. A degradation nobody can count is
//     indistinguishable from a bug.

// FailPosture is what the limiter does for one limit when the shared store cannot
// answer.
type FailPosture string

const (
	// FailOpen admits, subject to a conservative per-instance local bucket. For
	// limits that protect contention and fairness — recoverable things.
	FailOpen FailPosture = "open"

	// FailClosed rejects. For limits that protect irreversible spend and shared
	// vendor quota.
	FailClosed FailPosture = "closed"
)

// Degradation kinds recorded on the request context (04 §9).
const (
	// DegradeFailOpen marks a request admitted while a rate limit could not be
	// verified. Each one is a window of degraded enforcement.
	DegradeFailOpen = "limiter_fail_open"

	// DegradeFailClosed marks a request rejected because a hard ceiling could not
	// be verified. This is availability deliberately traded for spend safety, and
	// it must be visible or it looks like an unexplained outage.
	DegradeFailClosed = "limiter_fail_closed"

	// DegradeLocalReject marks a request that the degraded LOCAL bucket rejected —
	// fail-open still bounding the fleet, not admitting freely.
	DegradeLocalReject = "limiter_local_reject"

	// DegradeSettleLost marks a settlement that could not reach the store. The
	// reservation is then left for the TTL sweep (09 §3.5), so the counter is
	// depressed for at most one TTL instead of permanently.
	DegradeSettleLost = "limiter_settle_lost"

	// DegradeUnpriced marks a request whose cost could not be estimated because
	// no price was available for the target model. For a hard cost ceiling this is
	// the same blindness as a store outage and takes the same posture.
	DegradeUnpriced = "limiter_unpriced"
)

// EscalationPolicy tunes degraded operation (09 §7).
type EscalationPolicy struct {
	// ExpectedInstances divides a shared allowance into the per-instance local
	// cap used while the store is unavailable. It is deliberately the fleet's
	// EXPECTED size rather than its observed size, because discovering the fleet
	// size requires the coordination that just became unavailable.
	ExpectedInstances int `yaml:"expected_instances"`

	// TightenAfter is how long the outage must last before the local cap tightens
	// further. A momentary blip is different from a store that has been down for
	// minutes: the longer the blindness, the more the spend risk dominates the
	// availability benefit.
	TightenAfter time.Duration `yaml:"tighten_after"`

	// TightenFactor divides the local cap once TightenAfter has elapsed.
	TightenFactor int `yaml:"tighten_factor"`

	// FailClosedAfter is the end of the ladder: past this, even limits that would
	// have failed open reject. Zero disables the final rung, which is a deliberate
	// choice an operator may make for an availability-critical product and should
	// make consciously.
	FailClosedAfter time.Duration `yaml:"fail_closed_after"`

	// GaugeWindow is the interval a degraded concurrency limit is enforced over.
	// With no shared store the fleet cannot count in-flight requests, so a gauge
	// necessarily degrades into a coarse arrival-rate cap — bounded rather than
	// infinite, which is the whole content of "fail-open is never truly open".
	GaugeWindow time.Duration `yaml:"gauge_window"`
}

func (e EscalationPolicy) withDefaults() EscalationPolicy {
	if e.ExpectedInstances <= 0 {
		e.ExpectedInstances = 1
	}
	if e.TightenAfter <= 0 {
		e.TightenAfter = 30 * time.Second
	}
	if e.TightenFactor <= 1 {
		e.TightenFactor = 2
	}
	if e.GaugeWindow <= 0 {
		e.GaugeWindow = time.Second
	}
	return e
}

// GuardStats are the fail-open/fail-closed counters 09 §11 requires be visible.
//
// Every activation is a window of degraded enforcement. The design CHOSE to
// permit bounded over-admission during an outage; it is therefore obliged to
// measure it rather than assume it stayed inside the tolerance.
type GuardStats struct {
	// OutageActive reports whether the store is currently believed unavailable.
	OutageActive bool

	// OutageFor is how long the current outage has run.
	OutageFor time.Duration

	// FailOpenAdmits counts admissions granted without shared verification.
	FailOpenAdmits int64

	// FailOpenRejects counts requests the degraded local bucket rejected —
	// evidence that fail-open is still bounding the fleet.
	FailOpenRejects int64

	// FailClosedRejects counts requests rejected to protect an unverifiable hard
	// ceiling. This is the number an operator weighs against the spend it saved.
	FailClosedRejects int64
}

// Guard owns the degraded-operation state: how long the store has been
// unavailable, and the per-instance local buckets that bound traffic while it is.
//
// It is a separate type from Limiter because its state outlives any one request
// and is shared by all of them: the outage clock and the local buckets are
// process-wide, which is exactly what makes the local cap a per-INSTANCE bound
// rather than a per-request one.
type Guard struct {
	policy EscalationPolicy

	mu          sync.Mutex
	outageSince time.Time
	local       map[string]*localMeter

	failOpenAdmits    atomic.Int64
	failOpenRejects   atomic.Int64
	failClosedRejects atomic.Int64
}

// localMeter is one degraded per-instance bucket.
type localMeter struct {
	state    BucketState
	capacity int64
	refill   int64
	window   time.Duration
}

// NewGuard builds a Guard over an escalation policy.
func NewGuard(p EscalationPolicy) *Guard {
	return &Guard{policy: p.withDefaults(), local: make(map[string]*localMeter)}
}

// MarkHealthy records a successful store operation, clearing the outage clock.
//
// One success clears it. The alternative — requiring a streak of successes before
// leaving degraded mode — would keep the fleet in the tighter local caps after the
// store has recovered, which converts a store outage into a longer,
// limiter-caused one.
func (g *Guard) MarkHealthy() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.outageSince.IsZero() {
		g.outageSince = time.Time{}
		// The local buckets are dropped so that a later outage starts from full
		// per-instance allowances rather than from a level left over from the
		// last one. Carrying it forward would make the second outage in a day
		// stricter than the first for no principled reason.
		g.local = make(map[string]*localMeter)
	}
}

// MarkUnavailable records a failed store operation and returns how long the
// current outage has run.
//
// The clock starts on the FIRST failure rather than after a streak, because this
// request must take a posture now: there is no version of the decision that gets
// to wait for more evidence.
func (g *Guard) MarkUnavailable(now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.outageSince.IsZero() {
		g.outageSince = now
	}
	return now.Sub(g.outageSince)
}

// OutageFor reports the current outage duration, zero when healthy.
func (g *Guard) OutageFor(now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.outageSince.IsZero() {
		return 0
	}
	return now.Sub(g.outageSince)
}

// Stats snapshots the degradation counters.
func (g *Guard) Stats(now time.Time) GuardStats {
	g.mu.Lock()
	active := !g.outageSince.IsZero()
	var since time.Duration
	if active {
		since = now.Sub(g.outageSince)
	}
	g.mu.Unlock()
	return GuardStats{
		OutageActive:      active,
		OutageFor:         since,
		FailOpenAdmits:    g.failOpenAdmits.Load(),
		FailOpenRejects:   g.failOpenRejects.Load(),
		FailClosedRejects: g.failClosedRejects.Load(),
	}
}

// Posture is ADR-0013's fork: what to do with one limit that could not be
// verified.
//
// The order of the three rules is the decision, so it is spelled out rather than
// collapsed:
//
//  1. An explicit posture on the limit record wins over the default. 09 §7 makes
//     the posture a field precisely because an organization may value availability
//     or spend-safety differently for a given product.
//  2. Otherwise it is derived from the limit's own character:
//     Limit.IsSpendCeiling decides, and its definition is the pivot of this whole
//     design.
//  3. A limit that would fail OPEN escalates to CLOSED once the outage has run
//     past FailClosedAfter. This rung applies even to an explicit fail-open,
//     because "prefer availability" is a statement about blips, not about a store
//     that has been dark for minutes while spend continues unmetered. Escalation
//     never runs the other way: a fail-closed ceiling does not relax with time.
func (g *Guard) Posture(l Limit, outage time.Duration) FailPosture {
	posture := l.FailPosture
	if posture == "" {
		if l.IsSpendCeiling() {
			posture = FailClosed
		} else {
			posture = FailOpen
		}
	}
	if posture == FailOpen && g.policy.FailClosedAfter > 0 && outage >= g.policy.FailClosedAfter {
		return FailClosed
	}
	return posture
}

// AdmitLocal enforces the degraded per-instance bucket for a fail-open limit.
//
// The local cap is allowance/expected-instances, halved again once the outage has
// run past TightenAfter. It is deliberately too strict: it ignores that other
// instances exist and cannot coordinate with them, which means the fleet's caps
// sum to LESS than the true shared limit and some legitimate traffic is rejected
// during the outage. That over-rejection is the price of a spend bound that needs
// no coordination, and it is the right price — the alternative on offer is not
// "exactly right", it is "unbounded".
func (g *Guard) AdmitLocal(l Limit, meterKey string, cost int64, now time.Time, outage time.Duration) (bool, time.Duration) {
	capacity, refill, window := g.localShape(l, outage)
	if capacity <= 0 {
		// The allowance does not divide into a usable per-instance share (a limit
		// of 3 across 20 instances). Admitting one request is the lesser evil
		// against blacking out a limit that was never a spend ceiling, and the
		// degradation record says so.
		capacity, refill = 1, 1
	}

	g.mu.Lock()
	m, ok := g.local[meterKey]
	if !ok {
		m = &localMeter{state: BucketState{}, capacity: capacity, refill: refill, window: window}
		g.local[meterKey] = m
	} else if m.capacity != capacity {
		// The escalation ladder tightened (or the policy changed) under us. Clamp
		// rather than reset, so tightening cannot hand out a fresh full bucket.
		m.capacity, m.refill, m.window = capacity, refill, window
		if m.state.Level > capacity {
			m.state.Level = capacity
		}
	}
	next, admitted, retry := bucketAdmit(m.state, m.capacity, m.refill, m.window, cost, 0, now.UnixNano())
	m.state = next
	g.mu.Unlock()

	if admitted {
		g.failOpenAdmits.Add(1)
	} else {
		g.failOpenRejects.Add(1)
	}
	return admitted, retry
}

// RecordFailClosed counts a rejection taken to protect an unverifiable ceiling.
func (g *Guard) RecordFailClosed() { g.failClosedRejects.Add(1) }

// localShape derives the degraded bucket's capacity and refill for a limit.
func (g *Guard) localShape(l Limit, outage time.Duration) (capacity, refill int64, window time.Duration) {
	divisor := int64(g.policy.ExpectedInstances)
	if g.policy.TightenAfter > 0 && outage >= g.policy.TightenAfter {
		divisor *= int64(g.policy.TightenFactor)
	}
	if divisor < 1 {
		divisor = 1
	}

	switch {
	case l.Dimension == DimConcurrency:
		// A gauge cannot be enforced locally as a gauge — in-flight counts live in
		// the store that just went away. It degrades to an arrival-rate cap over
		// GaugeWindow, which bounds the damage without pretending to be the same
		// limit.
		window = g.policy.GaugeWindow
	case l.Window.IsCalendar():
		// A calendar budget failing open can only be a SOFT one (a hard one is a
		// spend ceiling and fails closed by definition), so approximating a period
		// with a refilling bucket is acceptable coarseness rather than a breach.
		window = time.Hour
	default:
		window = l.Window.Interval
	}
	if window <= 0 {
		window = time.Second
	}

	allowance := l.Allowance
	if l.Window.IsCalendar() && l.Window.Period == PeriodMonthly {
		// Spread a monthly soft allowance over hours rather than granting a month
		// of budget in one hour.
		allowance = allowance / (30 * 24)
	} else if l.Window.IsCalendar() {
		allowance = allowance / 24
	}

	refill = allowance / divisor
	capacity = refill
	if l.Burst > 0 {
		capacity = l.Burst / divisor
	}
	if capacity < refill {
		capacity = refill
	}
	return capacity, refill, window
}

// IsStoreOutage reports whether an error means the shared store could not answer,
// and therefore that the split posture applies.
//
// The classification is deliberately narrow at one end and broad at the other.
// A cancelled request is NOT an outage — the client is gone, there is no
// admission decision left to make, and treating it as an outage would inflate the
// degradation record with events that had no policy consequence. A duplicate
// reservation id is NOT an outage either; it is a bug, and routing it through the
// degradation ladder would hide the bug behind a plausible-looking metric.
// Everything else — connection refused, timeout, a store that reports itself
// unable to serve — is an outage, because from the limiter's position "I could not
// read the counter" is the only fact that matters and its cause does not change
// the correct response.
func IsStoreOutage(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, ErrDuplicateReservation) {
		return false
	}
	if errors.Is(err, ErrStoreUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	// An unrecognized error from the store is treated as an outage rather than
	// swallowed. The failure mode of guessing wrong here is a request that takes
	// the split posture it would have taken anyway; the failure mode of guessing
	// the other way is an unenforced limit nobody recorded.
	return true
}

// StageName is the pipeline stage these degradations are attributed to.
//
// It duplicates gateway.StageLimiter rather than importing it: the gateway
// imports this package to build the stage, so importing back would be a cycle.
// The two must agree, and the duplication is one constant in exchange for the
// limiter staying independently testable.
const StageName = "limiter"

// degradation formats the observable record for one posture decision (04 §9).
func degradation(kind, meterKey string, outage time.Duration, detail string) canonical.Degradation {
	reason := fmt.Sprintf("meter=%s outage=%s", meterKey, outage.Round(time.Millisecond))
	if detail != "" {
		reason += " " + detail
	}
	return canonical.Degradation{Stage: StageName, Kind: kind, Reason: reason}
}
