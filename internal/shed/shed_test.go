package shed

import (
	"math"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// testClock is a manually advanced time source.
//
// Every property this package has is a timing property — the interval the
// standing delay is minimised over, the dwell that stops the engaged state
// flapping, the rate the floor relaxes at. Asserting those by sleeping would
// make the suite both slow and flaky, and "after exactly one interval" is not
// expressible with a real clock at all.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 8, 1, 9, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// fixture is a shedder on a fake clock, plus the effective policy so tests can
// express themselves in intervals rather than in literal milliseconds.
type fixture struct {
	t     *testing.T
	clock *testClock
	s     *Shedder
	pol   Policy
}

func newFixture(t *testing.T, p Policy) *fixture {
	t.Helper()
	clock := newTestClock()
	s, err := New(p, WithClock(clock.Now))
	if err != nil {
		t.Fatalf("New(%+v) = %v, want a shedder", p, err)
	}
	return &fixture{t: t, clock: clock, s: s, pol: s.Policy()}
}

// arrive submits one request that waited `delay` between accept and start,
// releases whatever slot it got, and returns the decision.
func (f *fixture) arrive(class string, a Attempt, delay time.Duration) Decision {
	f.t.Helper()
	dec := f.hold(class, a, delay)
	dec.Ticket.Release()
	return dec
}

// hold is arrive without the release, for tests about the in-flight ceiling.
func (f *fixture) hold(class string, a Attempt, delay time.Duration) Decision {
	f.t.Helper()
	return f.s.Admit(Request{
		Class:      class,
		Attempt:    a,
		EnqueuedAt: f.clock.Now().Add(-delay),
	})
}

// soak advances one full interval and feeds one observation at `delay`, which
// is exactly what it takes for the standing minimum to publish. Two soaks move
// a cold shedder to a published standing delay of `delay`.
//
// The probe class is deliberately not one the assertions look at, so soaking
// never pollutes a per-class counter.
func (f *fixture) soak(delay time.Duration) {
	f.t.Helper()
	f.clock.Advance(f.pol.Interval)
	f.arrive("probe", AttemptFirst, delay)
}

// overload drives the published standing delay to `delay` and leaves it there.
func (f *fixture) overload(delay time.Duration) {
	f.t.Helper()
	f.soak(delay)
	f.soak(delay)
}

func (f *fixture) engaged() bool {
	f.t.Helper()
	on, _ := f.s.Engaged()
	return on
}

func TestADrainedQueueShedsNothingAtAll(t *testing.T) {
	f := newFixture(t, Policy{})

	// The lowest band in the whole order — a batch retry — is admitted while the
	// process is keeping up. Shedding is a response to evidence, and there is
	// none here.
	for i := 0; i < 20; i++ {
		if dec := f.arrive("batch", AttemptRetry, 0); !dec.Admitted {
			t.Fatalf("arrival %d shed on a drained queue: reason=%s floor=%d", i, dec.Reason, dec.Priority)
		}
		f.clock.Advance(f.pol.Interval)
	}
	if f.engaged() {
		t.Fatal("shedder engaged with a standing delay of zero")
	}
}

func TestSheddingEngagesUnderSustainedOverloadAndDisengagesOnRecovery(t *testing.T) {
	f := newFixture(t, Policy{})

	if dec := f.arrive("batch", AttemptRetry, 0); !dec.Admitted {
		t.Fatal("a batch retry was shed before any overload existed")
	}

	// Four target-delays of standing backlog: the process is not keeping up, and
	// keeps not keeping up for a full interval.
	f.overload(4 * f.pol.TargetDelay)

	if !f.engaged() {
		t.Fatalf("not engaged at a standing delay of %s against a target of %s",
			f.s.Snapshot().StandingDelay, f.pol.TargetDelay)
	}
	if dec := f.arrive("batch", AttemptRetry, 4*f.pol.TargetDelay); dec.Admitted {
		t.Fatal("a batch retry was admitted under sustained overload")
	} else if dec.Reason != ReasonSaturated {
		t.Fatalf("shed reason = %s, want %s: the delay signal refused this, not the ceiling", dec.Reason, ReasonSaturated)
	}

	// Recovery, part one: the queue drains, but the shedder does not stand down
	// on the first clear reading. That reading is evidence the shedding WORKED,
	// not evidence the overload ended.
	f.soak(0)
	f.soak(0)
	if !f.engaged() {
		t.Fatalf("stood down after %s, before MinEngaged (%s) elapsed", 2*f.pol.Interval, f.pol.MinEngaged)
	}

	// Recovery, part two: a drained queue held past the dwell.
	f.clock.Advance(f.pol.MinEngaged)
	f.soak(0)
	if f.engaged() {
		t.Fatal("still engaged after a drained queue held past MinEngaged")
	}
	if dec := f.arrive("batch", AttemptRetry, 0); !dec.Admitted {
		t.Fatalf("a batch retry is still shed after recovery: reason=%s", dec.Reason)
	}
}

func TestHysteresisPreventsFlappingAtTheBoundary(t *testing.T) {
	f := newFixture(t, Policy{})
	f.overload(2 * f.pol.TargetDelay)
	if !f.engaged() {
		t.Fatal("failed to engage under a standing delay of twice the target")
	}

	// The pathological input: a delay parked in the dead band between the clear
	// and target thresholds, for far longer than MinEngaged. Under a single
	// threshold this is the flap — shedding drops the delay below the line,
	// admission pushes it back over, and every caller gets a 503 about half the
	// time instead of a stable subset being refused.
	between := (f.pol.ClearDelay + f.pol.TargetDelay) / 2
	for i := 0; i < 40; i++ {
		f.soak(between)
		if !f.engaged() {
			t.Fatalf("stood down at soak %d on a standing delay of %s, which is above the clear threshold of %s",
				i, between, f.pol.ClearDelay)
		}
	}

	if got := f.s.Snapshot().Episodes; got != 1 {
		t.Fatalf("episodes = %d after one overload, want 1: every extra episode is a flap", got)
	}

	// Only a genuine drain below the clear threshold stands it down.
	f.soak(f.pol.ClearDelay / 2)
	f.soak(f.pol.ClearDelay / 2)
	if f.engaged() {
		t.Fatal("still engaged after the standing delay fell below the clear threshold past the dwell")
	}
}

func TestAnInFlightStreamIsNeverShed(t *testing.T) {
	// Both gates set as hostile as they go: a ceiling of one, already occupied,
	// and a backlog two hundred times the target.
	f := newFixture(t, Policy{MaxInFlight: 1})
	occupant := f.hold("interactive", AttemptFirst, 0)
	if !occupant.Admitted {
		t.Fatal("the first request was shed against an empty ceiling")
	}
	defer occupant.Ticket.Release()

	f.overload(200 * f.pol.TargetDelay)

	// The most valuable sheddable work there is — a fresh interactive request —
	// is refused. That establishes the floor is at its maximum.
	if dec := f.arrive("interactive", AttemptFirst, 200*f.pol.TargetDelay); dec.Admitted {
		t.Fatal("an interactive first attempt was admitted at the deepest rung of the ladder")
	}

	// The continuation is admitted anyway: under the floor, over the ceiling.
	// There is no honest error to send a caller holding half an answer.
	dec := f.hold("batch", AttemptContinuation, 200*f.pol.TargetDelay)
	if !dec.Admitted {
		t.Fatalf("a continuation was shed (reason=%s); a response already streaming must never be shed mid-flight", dec.Reason)
	}
	if dec.Priority != PriorityNeverShed {
		t.Fatalf("continuation priority = %d, want the never-shed sentinel %d", dec.Priority, PriorityNeverShed)
	}
	defer dec.Ticket.Release()

	// And the documented consequence: the ceiling is overshot, boundedly, by the
	// continuations it refused to kill.
	if got := f.s.Snapshot().InFlight; got != 2 {
		t.Fatalf("in-flight = %d with a ceiling of 1 plus one continuation, want 2", got)
	}
}

func TestARetryIsShedBeforeAFirstAttemptOfTheSameClass(t *testing.T) {
	cases := []struct {
		name    string
		class   string
		backlog time.Duration // in units of TargetDelay
	}{
		{name: "the lowest class, at the shallowest rung", class: "batch", backlog: 1},
		{name: "the highest class, once the ladder reaches it", class: "interactive", backlog: 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, Policy{})
			// A backlog of exactly n targets lands on rung n; the extra half keeps
			// the arithmetic off the boundary the test is not about.
			delay := tc.backlog*f.pol.TargetDelay + f.pol.TargetDelay/2
			f.overload(delay)

			if dec := f.arrive(tc.class, AttemptRetry, delay); dec.Admitted {
				t.Fatalf("a %s retry was admitted; a retry is additional load from a caller already served once", tc.class)
			}
			if dec := f.arrive(tc.class, AttemptFirst, delay); !dec.Admitted {
				t.Fatalf("a %s first attempt was shed at the same rung that sheds its retries (reason=%s); "+
					"refusing a caller who has had nothing before one who has had a turn inverts the order", tc.class, dec.Reason)
			}
		})
	}
}

func TestInteractiveOutranksBatch(t *testing.T) {
	f := newFixture(t, Policy{})
	// Rung two: batch first attempts have joined batch retries under the floor,
	// and nothing above batch has.
	delay := 2*f.pol.TargetDelay + f.pol.TargetDelay/2
	f.overload(delay)

	if dec := f.arrive("batch", AttemptFirst, delay); dec.Admitted {
		t.Fatal("a batch first attempt was admitted at rung two")
	}
	if dec := f.arrive("interactive", AttemptRetry, delay); !dec.Admitted {
		t.Fatalf("an interactive retry was shed (reason=%s) at a rung that only reaches batch; "+
			"class is the primary key and a human is waiting on this one", dec.Reason)
	}
}

func TestAShedOutcomeIsRetryableAndCarriesARetryAfterHint(t *testing.T) {
	f := newFixture(t, Policy{})
	f.overload(4 * f.pol.TargetDelay)

	dec := f.arrive("batch", AttemptRetry, 4*f.pol.TargetDelay)
	if dec.Admitted {
		t.Fatal("expected this request to be shed")
	}
	if dec.Ticket != nil {
		t.Fatal("a shed decision handed out a ticket")
	}
	if dec.Err == nil {
		t.Fatal("a shed decision carried no canonical error")
	}
	if dec.Err.Code == canonical.CodeInternal {
		t.Fatal("shedding reported itself as an internal error; an overloaded gateway is not a broken one")
	}
	if dec.Err.Code != canonical.CodeProviderUnavailable {
		t.Fatalf("code = %s, want %s", dec.Err.Code, canonical.CodeProviderUnavailable)
	}
	if dec.Err.Status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d", dec.Err.Status, http.StatusServiceUnavailable)
	}
	if !dec.Err.Retryable {
		t.Fatal("a shed request was reported as non-retryable; coming back later is exactly the correct behavior")
	}
	if dec.Err.RetryAfterMS <= 0 {
		t.Fatalf("retry_after_ms = %d, want a positive hint: a retryable rejection with no hint invites an immediate retry",
			dec.Err.RetryAfterMS)
	}
	if len(dec.Degradations) != 1 {
		t.Fatalf("degradations = %d, want 1: a shed must be observable per request (04 §9)", len(dec.Degradations))
	}
	if d := dec.Degradations[0]; d.Stage != StageName || d.Kind != DegradeShed {
		t.Fatalf("degradation = %+v, want stage %q kind %q", d, StageName, DegradeShed)
	}
}

func TestTheConcurrencyCeilingShedsWithoutAnyDelaySignal(t *testing.T) {
	f := newFixture(t, Policy{MaxInFlight: 2})

	a := f.hold("interactive", AttemptFirst, 0)
	b := f.hold("interactive", AttemptFirst, 0)
	if !a.Admitted || !b.Admitted {
		t.Fatal("the first two arrivals were shed against a ceiling of two")
	}

	// The delay signal is perfectly healthy — every request started instantly.
	// The ceiling still refuses, because it answers a question the delay cannot:
	// requests parked on a slow upstream cost sockets and buffers but no time.
	dec := f.hold("interactive", AttemptFirst, 0)
	if dec.Admitted {
		t.Fatal("the ceiling admitted a third request")
	}
	if dec.Reason != ReasonConcurrency {
		t.Fatalf("shed reason = %s, want %s", dec.Reason, ReasonConcurrency)
	}
	if f.engaged() {
		t.Fatal("the ceiling engaged the delay ladder; the two gates are independent")
	}

	// And it is a bound, not a latch: a released slot is immediately reusable.
	a.Ticket.Release()
	if dec := f.hold("interactive", AttemptFirst, 0); !dec.Admitted {
		t.Fatalf("a slot freed by a release was not reusable (reason=%s)", dec.Reason)
	}
}

func TestTheFloorTightensImmediatelyAndRelaxesOneBandPerInterval(t *testing.T) {
	f := newFixture(t, Policy{})

	f.overload(f.pol.TargetDelay + f.pol.TargetDelay/2) // rung 1
	if got := f.s.Snapshot().Floor; got != 0 {
		t.Fatalf("floor = %d at rung one, want 0", got)
	}

	// Fast attack: one published reading five rungs deep moves the floor all the
	// way up, because the cost of tightening late is the outage itself.
	f.overload(5*f.pol.TargetDelay + f.pol.TargetDelay/2)
	if got := f.s.Snapshot().Floor; got != 4 {
		t.Fatalf("floor = %d after the backlog deepened to rung five, want 4 in one step", got)
	}

	// Slow release: the backlog collapses back to rung one, and the floor comes
	// down one band per interval rather than re-admitting everything at once
	// into the overload it just escaped.
	shallow := f.pol.TargetDelay + f.pol.TargetDelay/2
	f.soak(shallow) // publishes the deep interval still
	for want := Priority(3); want >= 0; want-- {
		f.soak(shallow)
		if got := f.s.Snapshot().Floor; got != want {
			t.Fatalf("floor = %d one interval into the relaxation, want %d: the floor may fall one band per interval", got, want)
		}
	}
}

func TestRetryAfterScalesWithTheLadderAndIsCapped(t *testing.T) {
	pol := Policy{RetryAfter: time.Second, MaxRetryAfter: 4 * time.Second}.withDefaults()
	cases := []struct {
		name  string
		level int
		want  time.Duration
	}{
		{name: "an unengaged shed still hints at the base", level: 0, want: time.Second},
		{name: "rung one hints at the base", level: 1, want: time.Second},
		{name: "a deeper rung pushes the caller further out", level: 3, want: 3 * time.Second},
		{name: "the cap holds, so the hint never outlives the caller's deadline", level: 99, want: 4 * time.Second},
		{
			// An overflowed product wraps negative and clamps to the MINIMUM,
			// turning the deepest possible overload into the shortest possible
			// backoff. The multiplier is therefore capped before it is applied.
			name:  "a pathological rung cannot wrap the product into a short hint",
			level: math.MaxInt,
			want:  4 * time.Second,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pol.retryAfter(tc.level); got != tc.want {
				t.Fatalf("retryAfter(%d) = %s, want %s", tc.level, got, tc.want)
			}
		})
	}
}

func TestAnAbsentEnqueuedAtLeavesTheDelayLadderInert(t *testing.T) {
	f := newFixture(t, Policy{})

	// A caller that never stamps EnqueuedAt gives the shedder nothing to measure.
	// It must then refuse nothing rather than invent a saturation it cannot see.
	for i := 0; i < 50; i++ {
		if dec := f.s.Admit(Request{Class: "batch", Attempt: AttemptRetry}); !dec.Admitted {
			t.Fatalf("arrival %d shed with no delay observations at all (reason=%s)", i, dec.Reason)
		} else {
			dec.Ticket.Release()
		}
		f.clock.Advance(f.pol.Interval)
	}
	snap := f.s.Snapshot()
	if snap.Engaged {
		t.Fatal("engaged without a single delay observation")
	}
	if snap.DelaySamples != 0 {
		t.Fatalf("delay samples = %d, want 0", snap.DelaySamples)
	}
}

func TestReleaseIsIdempotentAndNilSafe(t *testing.T) {
	f := newFixture(t, Policy{MaxInFlight: 1})

	// The nil case is the one that matters: `defer dec.Ticket.Release()` sits
	// directly under Admit and runs on the shed branch too.
	var shed Decision
	shed.Ticket.Release()

	dec := f.hold("interactive", AttemptFirst, 0)
	dec.Ticket.Release()
	dec.Ticket.Release()
	dec.Ticket.Release()

	if got := f.s.Snapshot().InFlight; got != 0 {
		t.Fatalf("in-flight = %d after three releases of one ticket, want 0: a gauge driven "+
			"negative would disable the ceiling silently", got)
	}
	if dec := f.hold("interactive", AttemptFirst, 0); !dec.Admitted {
		t.Fatal("the ceiling refused after its only slot was released")
	}
}

func TestConcurrentAdmitAndReleaseLeaveTheGaugeExact(t *testing.T) {
	f := newFixture(t, Policy{MaxInFlight: 8})

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				dec := f.s.Admit(Request{Class: "interactive", Attempt: AttemptFirst, EnqueuedAt: f.clock.Now()})
				dec.Ticket.Release()
			}
		}()
	}
	wg.Wait()

	snap := f.s.Snapshot()
	if snap.InFlight != 0 {
		t.Fatalf("in-flight = %d after every ticket was released, want 0", snap.InFlight)
	}
	if snap.Admitted+snap.Shed != 16*200 {
		t.Fatalf("outcomes = %d, want %d: every decision must be counted exactly once",
			snap.Admitted+snap.Shed, 16*200)
	}
	if snap.HighWaterInFlight > 8 {
		t.Fatalf("high-water in-flight = %d, above the ceiling of 8", snap.HighWaterInFlight)
	}
}

func TestSetPolicyKeepsAnActiveEpisodeRunning(t *testing.T) {
	f := newFixture(t, Policy{})
	f.overload(4 * f.pol.TargetDelay)
	if !f.engaged() {
		t.Fatal("failed to engage")
	}

	// A config push during an incident is not evidence the incident ended.
	if err := f.s.SetPolicy(Policy{MaxInFlight: 32}); err != nil {
		t.Fatalf("SetPolicy = %v", err)
	}
	if !f.engaged() {
		t.Fatal("a policy swap stood the shedder down mid-episode, re-admitting the traffic that caused it")
	}
	if got := f.s.Policy().MaxInFlight; got != 32 {
		t.Fatalf("max in-flight = %d after the swap, want 32", got)
	}
}

func TestSetPolicyRejectsAPolicyThatCannotHysterese(t *testing.T) {
	f := newFixture(t, Policy{})
	before := f.s.Policy()
	if err := f.s.SetPolicy(Policy{TargetDelay: time.Millisecond, ClearDelay: time.Millisecond}); err == nil {
		t.Fatal("SetPolicy accepted equal clear and target thresholds")
	}
	if got := f.s.Policy(); got.TargetDelay != before.TargetDelay {
		t.Fatalf("a rejected policy was partially applied: target delay = %s, want %s", got.TargetDelay, before.TargetDelay)
	}
}
