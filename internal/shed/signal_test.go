package shed

import (
	"testing"
	"time"
)

const testInterval = 100 * time.Millisecond

func TestTheStandingDelayIsTheIntervalMinimumNotItsMean(t *testing.T) {
	s := newLoadSignal(testInterval)
	t0 := newTestClock().Now()

	// A burst: two long waits and one instant start. The mean of these is over
	// 40ms and the p50 is 50ms, so a shedder driven by either would engage — but
	// the queue DRAINED in the middle of the interval, which is what a burst is
	// and what the gateway exists to absorb.
	s.observe(t0, 50*time.Millisecond)
	s.observe(t0.Add(10*time.Millisecond), 0)
	s.observe(t0.Add(20*time.Millisecond), 80*time.Millisecond)

	if got := s.reading(t0.Add(testInterval)).StandingDelay; got != 0 {
		t.Fatalf("standing delay = %s, want 0: the queue emptied inside the interval", got)
	}
}

func TestAQueueThatNeverDrainsPublishesItsBacklog(t *testing.T) {
	s := newLoadSignal(testInterval)
	t0 := newTestClock().Now()

	// Same spread of samples, but nothing ever started promptly. The floor of
	// the distribution is the backlog, and the backlog is the pathology.
	s.observe(t0, 50*time.Millisecond)
	s.observe(t0.Add(10*time.Millisecond), 30*time.Millisecond)
	s.observe(t0.Add(20*time.Millisecond), 80*time.Millisecond)

	if got := s.reading(t0.Add(testInterval)).StandingDelay; got != 30*time.Millisecond {
		t.Fatalf("standing delay = %s, want 30ms", got)
	}
}

func TestAnIntervalWithNoArrivalsPublishesZero(t *testing.T) {
	s := newLoadSignal(testInterval)
	t0 := newTestClock().Now()

	s.observe(t0, 90*time.Millisecond)
	if got := s.reading(t0.Add(testInterval)).StandingDelay; got != 90*time.Millisecond {
		t.Fatalf("standing delay = %s, want the observed backlog of 90ms", got)
	}

	// Traffic stops. No arrivals means no queue, so the signal decays on its own
	// rather than holding the last bad number — otherwise the shedder would stay
	// engaged after the load ended and refuse the first request of the recovery,
	// which is the worst request in the episode to refuse.
	if got := s.reading(t0.Add(3 * testInterval)).StandingDelay; got != 0 {
		t.Fatalf("standing delay = %s after two silent intervals, want 0", got)
	}
}

func TestASkewedClockCannotManufactureABacklog(t *testing.T) {
	s := newLoadSignal(testInterval)
	t0 := newTestClock().Now()

	// A caller stamping EnqueuedAt from a clock this process does not share can
	// hand in a future timestamp. Clamping to zero is the direction that cannot
	// invent an overload out of a clock disagreement.
	s.observe(t0, -5*time.Second)
	if got := s.reading(t0.Add(testInterval)).StandingDelay; got != 0 {
		t.Fatalf("standing delay = %s from a negative sample, want 0", got)
	}
	if s.samples != 1 {
		t.Fatalf("samples = %d, want the clamped observation still counted", s.samples)
	}
}

func TestTheInFlightGaugeNeverGoesNegative(t *testing.T) {
	s := newLoadSignal(testInterval)
	s.enter()
	s.exit()
	s.exit()
	s.exit()

	if s.inFlight != 0 {
		t.Fatalf("in-flight = %d after over-releasing, want 0: a negative gauge disables the ceiling silently", s.inFlight)
	}
	if s.highWater != 1 {
		t.Fatalf("high water = %d, want 1", s.highWater)
	}
}

func TestReWindowingDiscardsThePartialIntervalButKeepsThePublishedSignal(t *testing.T) {
	s := newLoadSignal(testInterval)
	t0 := newTestClock().Now()

	s.observe(t0, 40*time.Millisecond)
	s.observe(t0.Add(testInterval), 10*time.Millisecond) // rolls: publishes 40ms
	if got := s.standing; got != 40*time.Millisecond {
		t.Fatalf("standing = %s before the swap, want 40ms", got)
	}

	// The 10ms sample was measured under the old window and is not a full
	// interval's evidence under the new one, so it is dropped rather than
	// published as if it were.
	s.setInterval(testInterval / 2)
	if got := s.standing; got != 40*time.Millisecond {
		t.Fatalf("standing = %s after the swap, want the last published 40ms to survive", got)
	}
	if s.curCount != 0 {
		t.Fatalf("partial interval kept %d samples across a re-window", s.curCount)
	}
}
