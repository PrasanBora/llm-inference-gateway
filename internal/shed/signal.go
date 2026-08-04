package shed

import "time"

// The load signal (04 §8, NFR-LAT-001).
//
// # The signal is queue delay, and the argument for it is the argument of 09 §1
//
// Two candidates were available and only one of them answers the right
// question.
//
// CONCURRENCY IN FLIGHT says how busy the process is. It is exact, free to
// compute, and workload-shape DEPENDENT: two hundred requests parked on a fast
// provider is an idle gateway, while forty requests against a slow one is a
// drowning gateway. The correct ceiling therefore moves whenever the traffic
// mix or the upstream's latency moves — which is precisely the moment nobody is
// available to re-tune it — and it moves in the dangerous direction, because a
// provider slowdown lowers the true safe concurrency at the same time it raises
// the observed one. This is 09 §1's argument transplanted one stage over: a
// request-count meter is wrong for the limiter because LLM requests vary 500×
// in what they consume, and it is wrong here for the same reason.
//
// QUEUE DELAY — the time between a request being accepted and work starting on
// it — says whether the process is KEEPING UP. It is workload-shape
// INDEPENDENT: by Little's Law a growing delay means arrival rate exceeds
// service rate, and that statement holds whether a request costs a microsecond
// or a second. It needs no knowledge of what a request is worth, no per-
// deployment tuning, and it is measured on the gateway's own side of every
// boundary, so it reports the gateway's health rather than an upstream's.
//
// So the delay drives the decision, and the in-flight count is kept as a second
// gate rather than the primary signal — for a reason given below that is not
// redundancy.
//
// # Why the MINIMUM over an interval, not a mean or a percentile
//
// A healthy queue under a burst and a saturated queue look identical in the
// mean and nearly identical at p99. They differ in one place: the healthy queue
// DRAINS between bursts and the saturated one never does. Taking the minimum
// over a rolling interval is what isolates that difference — a queue that
// emptied even once during the interval has a minimum near zero however ugly
// its mean was, and a queue with a standing backlog has a minimum above target
// no matter how briefly it spiked. This is the control law CoDel uses against
// bufferbloat and it transfers unchanged, because it is the same failure: a
// buffer absorbing a persistent overload instead of signalling it.
//
// Shedding on the mean would refuse work during ordinary bursts, and absorbing
// ordinary bursts is most of what this gateway is for.
//
// # Why the threshold is derived rather than tuned
//
// NFR-LAT-001 budgets the gateway ≤3 ms p50 and ≤15 ms p99 of ADDED latency,
// and 04 §8.2 spends ~2–6 ms of that on real work. A standing queue delay of
// 5 ms therefore consumes the entire slack the p99 budget has left before the
// gateway has done anything at all: past that it is spending its whole budget
// waiting rather than working, and the promise that makes the gateway worth
// routing through (01 §11) is already broken. Recovery is declared at 2 ms,
// inside the p50 promise — a deliberately stronger claim than the one that
// engaged the shedder, which is what makes the two thresholds hysteresis rather
// than rounding. Both are Policy fields, but neither is a guess.
//
// # Why the in-flight ceiling survives as a second, independent gate
//
// The delay signal is blind to exactly one failure, and it is a failure this
// gateway is unusually exposed to: requests parked waiting on a slow provider.
// They consume a goroutine, a socket, a request buffer, and a provider
// connection — but no CPU, so they produce no queue delay at all. A provider
// that goes slow-but-not-failing would let in-flight grow without bound while
// the delay signal reported a perfectly healthy process, right up to the
// moment the process ran out of memory or file descriptors.
//
// The two gates answer different questions and neither substitutes for the
// other: the delay asks "are we keeping up?", the ceiling asks "are we about to
// run out of things?". The ceiling is also exact rather than estimated, which
// is why it does not participate in the hysteresis — a semaphore admitting one
// request as another leaves is not oscillation, it is the correct behavior of a
// bound.
//
// # What was considered and rejected
//
//   - An EWMA of the delay. Smooth, cheap, and it has no notion of DRAINING: it
//     cannot distinguish the bursty queue from the standing one, which is the
//     only distinction that matters. LLM latency distributions are tail-heavy
//     enough that the average is dragged around by a handful of long
//     generations.
//   - End-to-end request latency. It is dominated by provider time, which the
//     gateway does not control, so shedding on it would mean shedding the
//     gateway's own traffic because a vendor got slow. That is failover's job
//     (11-failover) and circuit-breaking's (12-circuit-breaker); duplicating it
//     here would have two components reacting to one signal with different
//     remedies.
//   - CPU utilization. It says how busy, never whether behind — 100% CPU with a
//     draining queue is a well-tuned service — and under a cgroup quota the
//     number the process can observe is not the number that governs it.

// Reading is a point-in-time view of the load signal.
type Reading struct {
	// InFlight is the number of outstanding tickets.
	InFlight int

	// StandingDelay is the MINIMUM accept-to-start delay observed over the last
	// completed interval — the delay the queue never got below, and therefore
	// the part of it that is a backlog rather than a burst.
	StandingDelay time.Duration

	// Samples is the total number of delay observations taken. It is here so
	// that "the shedder never engages" can be told apart from "nothing is
	// calling it with an EnqueuedAt", which look identical from every other
	// counter in this package.
	Samples int64
}

// loadSignal accumulates the delay observations and the in-flight gauge.
//
// It carries no lock of its own and every method assumes the Shedder's mutex is
// held. That is not laziness: the engage decision reads the standing delay and
// the in-flight count together, and a signal that locked independently would
// let those two be sampled from different instants — producing a floor that no
// consistent state of the process ever justified.
type loadSignal struct {
	interval time.Duration

	inFlight  int
	highWater int
	samples   int64

	// curStart, curMin, and curCount accumulate the interval in progress.
	curStart time.Time
	curMin   time.Duration
	curCount int

	// standing is the last completed interval's minimum — the published signal.
	standing time.Duration
}

func newLoadSignal(interval time.Duration) loadSignal {
	return loadSignal{interval: interval}
}

// setInterval re-windows the signal on a policy swap.
//
// The interval in progress is discarded and the published standing delay is
// kept. Keeping a partial minimum measured over a different window would report
// it as if it were a full interval's evidence, and the engage decision treats
// the standing delay as exactly that.
func (s *loadSignal) setInterval(d time.Duration) {
	if d == s.interval {
		return
	}
	s.interval = d
	s.curStart = time.Time{}
	s.curMin, s.curCount = 0, 0
}

// observe records one accept-to-start delay.
func (s *loadSignal) observe(now time.Time, delay time.Duration) {
	if delay < 0 {
		// A negative delay means the caller's EnqueuedAt came from a clock this
		// process does not share. Clamping to zero treats it as "no wait
		// observed", which is the direction that cannot manufacture an overload
		// out of a clock disagreement.
		delay = 0
	}
	s.roll(now)
	if s.curCount == 0 || delay < s.curMin {
		s.curMin = delay
	}
	s.curCount++
	s.samples++
}

// reading publishes the signal, rolling the window forward first.
func (s *loadSignal) reading(now time.Time) Reading {
	s.roll(now)
	return Reading{InFlight: s.inFlight, StandingDelay: s.standing, Samples: s.samples}
}

// roll closes the interval in progress if it has elapsed.
//
// It is called from reading as well as from observe, so an idle process's
// standing delay decays on its own rather than waiting for an arrival to
// refresh it. That matters more than it looks: a shedder that stayed engaged
// after traffic stopped would shed the first request of the recovery, which is
// the single worst request in the whole episode to refuse.
func (s *loadSignal) roll(now time.Time) {
	if s.curStart.IsZero() {
		s.curStart = now
		return
	}
	elapsed := now.Sub(s.curStart)
	if elapsed < s.interval {
		return
	}

	// An interval with no arrivals is published as zero delay, not as "unknown"
	// carried forward. No arrivals means no queue; the alternative — holding the
	// last measured value — would let one bad interval keep the shedder engaged
	// indefinitely once the traffic that produced it stopped.
	switch {
	case s.curCount == 0, elapsed >= 2*s.interval:
		s.standing = 0
	default:
		s.standing = s.curMin
	}
	s.curStart = now
	s.curMin, s.curCount = 0, 0
}

// enter takes an in-flight slot.
func (s *loadSignal) enter() {
	s.inFlight++
	if s.inFlight > s.highWater {
		s.highWater = s.inFlight
	}
}

// exit returns an in-flight slot.
//
// The floor at zero is a guard against a double release, which would otherwise
// drive the gauge negative and disable the ceiling silently and permanently.
// Ticket.Release makes that unreachable through the public API; the guard is
// here because a disabled ceiling is invisible until the day it was needed.
func (s *loadSignal) exit() {
	if s.inFlight > 0 {
		s.inFlight--
	}
}
