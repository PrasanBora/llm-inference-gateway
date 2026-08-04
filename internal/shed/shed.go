// Package shed implements adaptive, priority-aware load shedding — the
// gateway's self-preservation stage (04 §9, 09 §9.2).
//
// # This is not the rate limiter, and the distinction is the whole package
//
// internal/limiter answers "is this principal within THEIR limits?" That is a
// fairness and budget question (09 §1): the meter hangs off a subject, the
// answer depends entirely on who is asking, and a request that fails it fails
// with rate_limited because a caller has spent an allowance that belongs to
// them.
//
// This package answers a different question: "is this PROCESS about to fall
// over?" The meter is global, the answer does not depend on who is asking, and
// a shed request is refused because of load that nobody in particular caused. A
// principal comfortably inside every limit it owns can still be shed; a
// principal over no limit at all can still be shed. So the two stages are not
// redundant and neither subsumes the other: the limiter bounds each tenant, and
// nothing bounds the SUM of well-behaved tenants until this stage does.
//
// # Why refusing work is the availability-preserving move
//
// A gateway that accepts more work than it can complete does not degrade
// gracefully; it converts a LATENCY problem into an AVAILABILITY problem. The
// queue grows, every in-flight request's completion time grows with it, and the
// requests at the head time out just before they would have finished — so the
// capacity already spent on them is wasted, which lengthens the queue further.
// The terminal state is a process spending all of its capacity on requests
// whose callers have already hung up. Nobody is served, and NFR-AVAIL-001's
// 99.95% is missed not because a dependency failed but because the gateway
// accepted its own destruction.
//
// Shedding buys out of that with the only currency available: a small number of
// fast, honest rejections. The trade is deliberately lopsided — a shed request
// costs one caller one retry, and the requests it protects are ALREADY PAID
// FOR, having consumed provider tokens the gateway will be billed for whether
// or not it manages to deliver the answer.
//
// # The load signal is queue delay, not a request count
//
// The signal that decides is the delay between a request being accepted and
// work starting on it, and specifically the MINIMUM of that delay over a
// rolling interval (signal.go). The reasoning is in signal.go and is the most
// consequential choice here; the summary is that queue delay measures whether
// the process is KEEPING UP, while a request count measures only how busy it
// is, and those diverge exactly when it matters. A concurrency ceiling is kept
// as a second, independent gate because it catches a failure the delay signal
// structurally cannot see — also argued in signal.go.
//
// # What a shed request gets
//
// A 503 with a Retry-After, retryable per the contract's own table, and never
// a 500 (05 §8.2). An overloaded gateway is not a broken one, and reporting it
// as an internal error would tell every caller's retry policy to give up at the
// exact moment retrying is the correct behavior. The code choice is argued at
// shedError.
//
// # Relationship to internal/reliability.Shedder
//
// reliability.Shedder is a fixed in-flight ceiling that the reliability phase
// shipped as its own minimum, and its comment says so: "Phase 7 owns the full
// load-shedding story (queue-depth signals, latency-based shedding, priority
// classes derived from policy)." This package is that story. The two answer the
// same question at different fidelity and a deployment wants one of them; both
// report the same canonical code, so a dashboard reads coherently either way.
package shed

import (
	"fmt"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// StageName is the pipeline stage shed degradations are attributed to.
//
// It duplicates gateway.StageIngress' neighbours rather than importing the
// gateway package: the gateway imports this package to build the stage, so
// importing back would be a cycle. limiter.StageName makes the same trade for
// the same reason — one duplicated constant in exchange for a package that
// stays independently testable.
const StageName = "shed"

// DegradeShed marks a request refused to protect the process (04 §9).
//
// It is recorded as a degradation and not merely as an error because 04 §9's
// discipline is that every fallback path is observable per request. A rejection
// that looks identical to a limiter rejection in a trace is a rejection an
// on-call engineer will spend the first ten minutes of an incident
// misdiagnosing.
const DegradeShed = "load_shed"

// Attempt is where a unit of work sits in a request's life.
//
// The set is closed and ordered by how much has already been invested in the
// caller, which is the axis that decides who is refused first. It is a separate
// dimension from the workload class because the two are genuinely independent:
// a batch job's first attempt and an interactive retry are different requests
// on both axes, and collapsing them into one label would make the priority
// order unstatable.
type Attempt string

const (
	// AttemptFirst is fresh inbound work — a request that has had no service at
	// all.
	AttemptFirst Attempt = "first"

	// AttemptRetry is work that exists only because something already failed: a
	// client retry, a failover to the next candidate in the plan, a half-open
	// probe. It is additional load from a caller the gateway has already served
	// once (11 §2).
	AttemptRetry Attempt = "retry"

	// AttemptContinuation is work that continues a response ALREADY BEING
	// DELIVERED — a mid-stream failover, a resumed pump, any admission check
	// taken after the first byte has reached the caller.
	//
	// It is never shed. See Admit.
	AttemptContinuation Attempt = "continuation"
)

// Reason is why the shedder decided as it did (13 §3.2: a closed, low-
// cardinality label set).
//
// The two shed reasons are kept separate because they are different incidents
// with different fixes. Saturation means the process cannot keep up with the
// work it has — the fix is capacity or a cheaper path. The ceiling means too
// many requests are parked waiting on something else, usually a slow provider —
// the fix is upstream, and adding gateway capacity would make it worse by
// parking more of them.
type Reason string

const (
	// ReasonAdmitted is the non-shed outcome. It is a Reason value rather than
	// an absent label so that admits and sheds share one counter and one label
	// set, and "what fraction of interactive first attempts survived?" is a
	// ratio over two rows rather than a join across two metrics.
	ReasonAdmitted Reason = "admitted"

	// ReasonSaturated is the delay-driven shed: the standing queue delay says
	// the process is not keeping up, and this request's priority is at or below
	// the current shed floor.
	ReasonSaturated Reason = "saturated"

	// ReasonConcurrency is the ceiling-driven shed: in-flight work has reached
	// Policy.MaxInFlight.
	ReasonConcurrency Reason = "concurrency"
)

// Request is everything the shedder needs to decide, which is deliberately
// almost nothing.
//
// There is no principal here and no canonical request. Shedding is a statement
// about the process, not about the caller, and giving the decision access to
// identity would invite exactly the drift this package exists to avoid: a
// second, accidental rate limiter that sheds by tenant and calls it
// self-preservation. Whose request it is has already been decided by the
// limiter; all that survives into this stage is how valuable the work is and
// how much has been spent on it.
type Request struct {
	// Class is the workload class from internal/classify — "interactive",
	// "batch", "faq", or empty when no rule matched.
	//
	// It is a plain string rather than an enum because classify's vocabulary is
	// operator-defined and open; Policy.Classes is where this package attaches
	// meaning to it. An unknown class is not an error, it is a class the
	// operator has not ranked yet, and Policy.rankOf says what happens then.
	Class string

	// Attempt is the request's position in its own retry/failover history.
	// Empty is read as AttemptFirst, so a caller that has not wired attempt
	// tracking gets the SAFE default: its work is treated as fresh and is shed
	// last rather than first.
	Attempt Attempt

	// EnqueuedAt is the instant this request was accepted — read off the
	// socket, pulled from a queue, handed to the pipeline. It is the load
	// signal's only input: Admit records now−EnqueuedAt as the accept-to-start
	// delay (signal.go).
	//
	// Zero means "no sample", not "zero delay". A caller that never sets it
	// gets a shedder that observes nothing and therefore never engages the
	// delay ladder, which is the correct direction to fail — a shedder guessing
	// at saturation it cannot measure would refuse traffic for no reason — and
	// Snapshot.DelaySamples is how that misconfiguration becomes visible rather
	// than silent.
	EnqueuedAt time.Time
}

// attempt returns the effective attempt kind.
func (r Request) attempt() Attempt {
	if r.Attempt == "" {
		return AttemptFirst
	}
	return r.Attempt
}

// Decision is the shedder's admission outcome.
//
// It is a struct rather than an (error) return for the reason limiter.Decision
// is: a rejection here is a normal, expected outcome carrying structured detail
// — which gate refused, how loaded the process was, how long to wait — and
// collapsing it into an error value throws away the parts the caller logs and
// the parts an operator needs at 3am.
type Decision struct {
	Admitted bool

	// Ticket holds the in-flight slot. Non-nil exactly when Admitted.
	//
	// Ticket.Release is nil-safe, so `defer dec.Ticket.Release()` immediately
	// after Admit is correct on both branches. That is deliberate: the one
	// mistake that breaks a shedder permanently is a leaked in-flight count,
	// and an API where the safe wiring is also the obvious wiring is worth a
	// nil check.
	Ticket *Ticket

	// Err is the canonical rejection, non-nil exactly when not Admitted.
	Err *canonical.Error

	// Reason is the outcome label, set on both branches.
	Reason Reason

	// Priority is the value this request was judged at, for logs that need to
	// explain why one request survived and its neighbour did not.
	Priority Priority

	// Load is the signal reading the decision was taken against.
	Load Reading

	// Degradations records the shed as an observable event on the request
	// (04 §9). Empty on the admitted path, on purpose: a degradation describes
	// a request whose HANDLING changed, and an admitted request's handling did
	// not. Whether the shedder is currently engaged is a process-level fact and
	// is answered by Snapshot, not by stamping every surviving request.
	Degradations []canonical.Degradation
}

// Ticket is an admitted request's in-flight slot.
//
// It exists to make the release site obvious. The alternative — a Release
// method on the Shedder taking the request back — puts the decrement somewhere
// other than the admission point, and an in-flight gauge whose decrement lives
// in a different function is a gauge that leaks on the error path. A leaked
// gauge sheds a little more of everything, forever, and looks exactly like
// genuine load.
//
// There is deliberately no Revoke. See Admit on why an issued ticket is a
// commitment.
type Ticket struct {
	s        *Shedder
	priority Priority
	once     sync.Once
}

// Release gives the in-flight slot back. It is idempotent and nil-safe.
func (t *Ticket) Release() {
	if t == nil || t.s == nil {
		return
	}
	t.once.Do(t.s.release)
}

// Priority reports the value this ticket was admitted at.
func (t *Ticket) Priority() Priority {
	if t == nil {
		return PriorityNeverShed
	}
	return t.priority
}

// Option configures a Shedder.
type Option func(*Shedder)

// WithClock injects the time source.
//
// Every interesting property of this package is a timing property — the
// interval the standing delay is measured over, the dwell that stops the
// engaged state from flapping, the slew rate the floor relaxes at. A test that
// asserted those by sleeping would be slow and flaky in exactly the ways that
// make people delete the test; advancing an injected clock asserts "after
// precisely one interval" instead of "after roughly that, probably".
func WithClock(f func() time.Time) Option {
	return func(s *Shedder) {
		if f != nil {
			s.now = f
		}
	}
}

// Shedder is the gateway's self-preservation gate.
type Shedder struct {
	now func() time.Time

	// mu guards everything below. One uncontended mutex acquire per Admit and
	// one per Release is the entire request-path cost of this stage, which is
	// the right budget: the shedder must be dramatically cheaper than the work
	// it protects (04 §8.2), and it must be cheap on the SHED path especially —
	// rejection that costs as much as admission protects nothing (09 §1).
	//
	// Splitting the in-flight count out into an atomic was considered and
	// rejected: the engage/disengage decision reads the count, the standing
	// delay, and the engaged state together, and a torn read across those three
	// produces a floor that no consistent state ever justified.
	mu       sync.Mutex
	policy   Policy
	signal   loadSignal
	engaged  bool
	since    time.Time
	floor    Priority
	fellAt   time.Time
	level    int
	episodes int64

	metrics metrics
}

// New builds a Shedder over a policy, applying defaults and rejecting a policy
// that cannot mean what it says.
func New(p Policy, opts ...Option) (*Shedder, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	p = p.withDefaults()

	s := &Shedder{
		now:    time.Now,
		policy: p,
		signal: newLoadSignal(p.Interval),
		floor:  noFloor,
	}
	s.metrics.init()
	for _, o := range opts {
		o(s)
	}
	return s, nil
}

// SetPolicy swaps the active policy (hot reload, 04 §6.2).
//
// The engaged state and the current floor SURVIVE the swap rather than being
// reset. A config push during an incident is not evidence that the incident
// ended, and resetting to "not shedding" would re-admit the traffic that caused
// it at the least convenient possible moment. The floor is only clamped down to
// what the new class table can express.
func (s *Shedder) SetPolicy(p Policy) error {
	if err := p.Validate(); err != nil {
		return err
	}
	p = p.withDefaults()

	s.mu.Lock()
	defer s.mu.Unlock()
	s.policy = p
	s.signal.setInterval(p.Interval)
	if top := p.maxSheddable(); s.floor > top {
		s.floor = top
	}
	return nil
}

// Policy returns the active policy.
func (s *Shedder) Policy() Policy {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.policy
}

// Admit is the decision function: admit or shed.
//
// The order of the gates is the design, so it is spelled out rather than left
// to be inferred from the code:
//
//  1. A CONTINUATION is admitted unconditionally, before any gate. A response
//     that has already put bytes on the wire cannot be refused — there is no
//     honest error to send a caller who has half an answer, and turning a slow
//     response into a truncated one trades a latency complaint for a
//     correctness bug. The overshoot this permits is bounded by the number of
//     tickets already outstanding, so it cannot run away.
//  2. The CONCURRENCY CEILING, if configured. It is checked before the delay
//     ladder because it is an exact count of a real resource rather than an
//     estimate of saturation, and because the thing it prevents — running out
//     of memory, sockets, or file descriptors — is not survivable the way
//     slowness is.
//  3. The DELAY LADDER, when engaged: refuse everything at or below the current
//     shed floor. This is the priority-aware half, and priority.go owns the
//     order it walks.
//
// A request that survives all three gets a Ticket, and a Ticket is a
// COMMITMENT. There is no method on this type that takes an admitted request
// back, which is how "a request already streaming is never shed mid-flight"
// becomes a structural property of the API rather than a rule someone has to
// remember. Killing work already in progress is also the worst available trade
// on its own terms: the tokens are already billed, so cancelling recovers
// nothing that was spent and forfeits everything that was earned.
func (s *Shedder) Admit(r Request) Decision {
	now := s.now()

	s.mu.Lock()
	if !r.EnqueuedAt.IsZero() {
		// The sample is taken BEFORE the decision and includes requests about to
		// be shed. Sampling only survivors is the subtle way a shedder blinds
		// itself: shedding removes exactly the observations that would justify
		// continuing to shed, and the signal decays toward "healthy" as a
		// consequence of the shedding rather than of any recovery.
		s.signal.observe(now, now.Sub(r.EnqueuedAt))
	}
	reading := s.signal.reading(now)
	pol := s.policy
	priority := pol.Priority(r)
	reason := s.decide(now, pol, reading, priority)

	var ticket *Ticket
	if reason == ReasonAdmitted {
		s.signal.enter()
		reading.InFlight = s.signal.inFlight
		ticket = &Ticket{s: s, priority: priority}
	}
	level, floor := s.level, s.floor
	s.mu.Unlock()

	s.metrics.record(Labels{Class: r.Class, Attempt: r.attempt(), Reason: reason})

	dec := Decision{
		Admitted: reason == ReasonAdmitted,
		Ticket:   ticket,
		Reason:   reason,
		Priority: priority,
		Load:     reading,
	}
	if dec.Admitted {
		return dec
	}

	retryAfter := pol.retryAfter(level)
	dec.Err = shedError(reason, retryAfter)
	dec.Degradations = []canonical.Degradation{{
		Stage: StageName,
		Kind:  DegradeShed,
		Reason: fmt.Sprintf("reason=%s class=%s attempt=%s priority=%d floor=%d standing_delay=%s in_flight=%d",
			reason, r.Class, r.attempt(), priority, floor, reading.StandingDelay.Round(time.Microsecond), reading.InFlight),
	}}
	return dec
}

// decide runs the three gates and advances the hysteresis state. It assumes
// s.mu is held and never blocks.
func (s *Shedder) decide(now time.Time, pol Policy, reading Reading, priority Priority) Reason {
	if priority == PriorityNeverShed {
		// Deliberately before evaluate: a continuation neither consults the
		// ladder nor is affected by it, and running the state machine here would
		// only make the decision look conditional when it is not.
		return ReasonAdmitted
	}

	s.evaluate(now, pol, reading)

	if pol.MaxInFlight > 0 && reading.InFlight >= pol.MaxInFlight {
		return ReasonConcurrency
	}
	if s.engaged && priority <= s.floor {
		return ReasonSaturated
	}
	return ReasonAdmitted
}

// evaluate advances the engaged/floor state machine — the hysteresis.
//
// Two thresholds and two dwells, and the asymmetry between them is the point.
//
// ENGAGING is immediate once the standing delay crosses Policy.TargetDelay. The
// standing delay is already a minimum over a full interval (signal.go), so the
// evidence requirement is met by the statistic itself; adding a further dwell
// before engaging would mean continuing to accept work for that dwell precisely
// while the process is known to be behind, which is how a recoverable slowdown
// becomes an unrecoverable one.
//
// DISENGAGING requires both a LOWER threshold (Policy.ClearDelay) and a minimum
// time in the engaged state (Policy.MinEngaged). A single threshold cannot
// work here, because shedding removes the load that justified it: the delay
// falls below the threshold as a DIRECT CONSEQUENCE of the shedding, admission
// resumes, the delay climbs again, and the loop oscillates at the measurement
// period. What an operator sees is not a stable subset of traffic being
// refused, but every caller getting a 503 roughly half the time — the worst
// possible distribution of the same rejection budget.
//
// The FLOOR moves fast up and slow down for the same reason at a finer grain,
// with one extra consideration: a floor that could only rise would latch, so a
// momentary spike would leave the gateway shedding everything until the whole
// episode ended. Relaxing by one band per interval bounds both failures — the
// cost of tightening too fast is a few extra 503s to the least valuable work,
// and the cost of loosening too fast is re-entering the overload just escaped,
// which is what makes an incident last.
func (s *Shedder) evaluate(now time.Time, pol Policy, reading Reading) {
	switch {
	case !s.engaged:
		if reading.StandingDelay > pol.TargetDelay {
			s.engaged = true
			s.since = now
			s.episodes++
			s.level = pol.levelFor(reading.StandingDelay)
			s.floor = pol.floorFor(s.level)
			s.fellAt = now
		}
		return

	case reading.StandingDelay <= pol.ClearDelay && now.Sub(s.since) >= pol.MinEngaged:
		s.engaged = false
		s.level = 0
		s.floor = noFloor
		return
	}

	want := pol.floorFor(pol.levelFor(reading.StandingDelay))
	switch {
	case want > s.floor:
		s.floor = want
		s.fellAt = now
	case want < s.floor && now.Sub(s.fellAt) >= pol.Interval:
		s.floor--
		s.fellAt = now
	}
	s.level = pol.levelOf(s.floor)
}

// release returns an in-flight slot.
func (s *Shedder) release() {
	s.mu.Lock()
	s.signal.exit()
	s.mu.Unlock()
}

// Engaged reports whether the shedder is currently refusing work, and how long
// it has been.
//
// It is separate from Snapshot because a health endpoint asks this one question
// on a schedule and should not pay for a copy of every counter to get it
// (05 §4.4).
func (s *Shedder) Engaged() (bool, time.Duration) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.engaged {
		return false, 0
	}
	return true, now.Sub(s.since)
}

// shedError is the normalized rejection.
//
// The code is CodeProviderUnavailable — 503, retryable by the contract's own
// table, carrying Retry-After — and the choice is worth defending because two
// nearer-looking codes are both wrong:
//
//   - CodeRateLimited (429) would say the CALLER exceeded an allowance. They
//     did not; that is the limiter's sentence and this is a different court.
//     Beyond being untrue, it would make the two rejections indistinguishable
//     on a dashboard, and "which one is firing?" is the first question of the
//     incident: one means tune a tenant's limits, the other means add capacity.
//   - CodeInternal (500) is the failure this package explicitly must not
//     produce. It is non-retryable in the contract (05 §8.2), so it would tell
//     every well-behaved client to give up permanently at the exact moment
//     coming back later is the correct behavior — and it would misreport a
//     healthy gateway making a deliberate decision as a broken one.
//
// Code is a CLOSED enumeration whose growth is a breaking change (05 §8.2), and
// 05 §8.3's rule is to distinguish only what changes the caller's ACTION. Shed
// and provider-unavailable both mean "back off and come back", so a new code
// would partition the taxonomy without changing anyone's behavior. The message
// names the gateway so the two are separable where the distinction actually
// matters, which is in a log rather than in a client branch — and
// reliability.Shedder already reached this same conclusion, so both shed paths
// report one code rather than two.
func shedError(reason Reason, retryAfter time.Duration) *canonical.Error {
	msg := "the gateway is shedding load to protect requests already in flight"
	if reason == ReasonConcurrency {
		msg = "the gateway is at its in-flight ceiling and is shedding load to protect requests already in flight"
	}
	ms := int(retryAfter.Milliseconds())
	if ms < 1 {
		// A retryable rejection with a zero hint is a rejection that invites an
		// immediate retry, and a fleet retrying immediately into an overloaded
		// gateway is the retry storm of 01 §4.1 relocated one hop inward.
		ms = 1
	}
	return canonical.Newf(canonical.CodeProviderUnavailable, "%s", msg).WithRetryAfter(ms)
}

// clampDuration bounds d into [lo, hi].
func clampDuration(d, lo, hi time.Duration) time.Duration {
	if d < lo {
		return lo
	}
	if d > hi {
		return hi
	}
	return d
}
