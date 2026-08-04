package shed

import (
	"testing"
	"time"
)

func TestMetricsAttributeShedsByReasonAndClass(t *testing.T) {
	f := newFixture(t, Policy{MaxInFlight: 1})

	// Rung two: batch is entirely under the floor, interactive is entirely above
	// it, and the ceiling is available to refuse independently.
	delay := 2*f.pol.TargetDelay + f.pol.TargetDelay/2
	f.overload(delay)

	f.arrive("batch", AttemptRetry, delay)
	f.arrive("batch", AttemptRetry, delay)
	f.arrive("batch", AttemptFirst, delay)
	f.arrive("interactive", AttemptFirst, delay)

	// Fill the ceiling, then take one more so a concurrency shed lands on a
	// request the delay ladder would have admitted.
	held := f.hold("interactive", AttemptFirst, delay)
	if !held.Admitted {
		t.Fatalf("the ceiling refused the first holder: %s", held.Reason)
	}
	defer held.Ticket.Release()
	f.arrive("interactive", AttemptFirst, delay)

	snap := f.s.Snapshot()

	// The "whom?" question, which is the one the priority order exists to
	// control and therefore the one the metric must be able to answer.
	byClass := snap.ShedByClass()
	if byClass["batch"] != 3 {
		t.Fatalf("shed batch = %d, want 3", byClass["batch"])
	}
	if byClass["interactive"] != 1 {
		t.Fatalf("shed interactive = %d, want 1 (the ceiling shed, not a ladder shed)", byClass["interactive"])
	}

	// The "why?" question. Saturation and the ceiling are different incidents
	// with opposite fixes, so they must not share a counter.
	byReason := snap.ShedByReason()
	if byReason[ReasonSaturated] != 3 {
		t.Fatalf("saturated sheds = %d, want 3", byReason[ReasonSaturated])
	}
	if byReason[ReasonConcurrency] != 1 {
		t.Fatalf("concurrency sheds = %d, want 1", byReason[ReasonConcurrency])
	}

	// And the attempt dimension survives to the label set, so "did we protect
	// first attempts?" is answerable without re-running the incident.
	if got := snap.Outcomes[Labels{Class: "batch", Attempt: AttemptRetry, Reason: ReasonSaturated}]; got != 2 {
		t.Fatalf("shed batch retries = %d, want 2", got)
	}
	if got := snap.Outcomes[Labels{Class: "batch", Attempt: AttemptFirst, Reason: ReasonSaturated}]; got != 1 {
		t.Fatalf("shed batch first attempts = %d, want 1", got)
	}
	if got := snap.Outcomes[Labels{Class: "interactive", Attempt: AttemptFirst, Reason: ReasonAdmitted}]; got != 2 {
		t.Fatalf("admitted interactive first attempts = %d, want 2", got)
	}
}

func TestAdmitsAndShedsShareOneDenominator(t *testing.T) {
	f := newFixture(t, Policy{})
	delay := 2*f.pol.TargetDelay + f.pol.TargetDelay/2
	f.overload(delay)

	before := f.s.Snapshot()
	for i := 0; i < 6; i++ {
		f.arrive("batch", AttemptFirst, delay) // under the floor
		f.arrive("interactive", AttemptFirst, delay)
	}
	after := f.s.Snapshot()

	if got := after.Shed - before.Shed; got != 6 {
		t.Fatalf("sheds = %d, want 6", got)
	}
	if got := after.Admitted - before.Admitted; got != 6 {
		t.Fatalf("admits = %d, want 6", got)
	}

	rate, shed, total := after.ShedRate()
	if shed+(total-shed) != total || total != after.Admitted+after.Shed {
		t.Fatalf("shed rate denominators disagree: %d shed of %d total, counters say %d + %d",
			shed, total, after.Admitted, after.Shed)
	}
	if rate <= 0 || rate >= 1 {
		t.Fatalf("shed rate = %v, want a fraction strictly between 0 and 1", rate)
	}
}

func TestContinuationsCountAsDecisionsEvenThoughTheyAreNeverShed(t *testing.T) {
	f := newFixture(t, Policy{})
	f.overload(4 * f.pol.TargetDelay)

	before := f.s.Snapshot().Admitted
	for i := 0; i < 5; i++ {
		f.arrive("batch", AttemptContinuation, 4*f.pol.TargetDelay)
	}
	snap := f.s.Snapshot()

	if got := snap.Admitted - before; got != 5 {
		t.Fatalf("admitted continuations = %d, want 5: excluding them would flatter the shed rate on "+
			"exactly the traffic shape where an operator most wants the truth", got)
	}
	if got := snap.Outcomes[Labels{Class: "batch", Attempt: AttemptContinuation, Reason: ReasonAdmitted}]; got != 5 {
		t.Fatalf("continuation admits = %d, want 5", got)
	}
}

func TestEpisodesCountEngagementsSoFlappingIsVisible(t *testing.T) {
	f := newFixture(t, Policy{})

	for i := 1; i <= 3; i++ {
		f.overload(4 * f.pol.TargetDelay)
		if got := f.s.Snapshot().Episodes; got != int64(i) {
			t.Fatalf("episodes = %d after %d overloads, want %d", got, i, i)
		}
		f.clock.Advance(f.pol.MinEngaged)
		f.soak(0)
		f.soak(0)
		if f.engaged() {
			t.Fatalf("failed to stand down after overload %d", i)
		}
	}

	// A rising episode count with a small shed count is the flapping signature,
	// and it is a different problem from sustained overload even though the shed
	// counter looks similar. Neither is visible without the other.
	snap := f.s.Snapshot()
	if snap.Episodes != 3 {
		t.Fatalf("episodes = %d, want 3", snap.Episodes)
	}
	if snap.Engaged {
		t.Fatal("snapshot reports engaged after the last recovery")
	}
	if snap.Floor != noFloor {
		t.Fatalf("floor = %d while disengaged, want %d", snap.Floor, noFloor)
	}
}

func TestTheSnapshotCarriesTheEvidenceForItsOwnVerdict(t *testing.T) {
	f := newFixture(t, Policy{MaxInFlight: 4})
	delay := 3*f.pol.TargetDelay + f.pol.TargetDelay/2
	f.overload(delay)
	f.soak(delay) // one interval of episode, with the backlog unchanged

	snap := f.s.Snapshot()
	if !snap.Engaged {
		t.Fatal("not engaged")
	}
	if snap.EngagedFor <= 0 {
		t.Fatalf("engaged for %s, want a positive duration", snap.EngagedFor)
	}
	if snap.StandingDelay != delay {
		t.Fatalf("standing delay = %s, want the %s that justified engaging", snap.StandingDelay, delay)
	}
	if snap.TargetDelay != f.pol.TargetDelay {
		t.Fatalf("target delay = %s, want %s: the threshold must travel with the reading it is judged against",
			snap.TargetDelay, f.pol.TargetDelay)
	}
	if snap.Level != 3 || snap.Floor != 2 {
		t.Fatalf("level/floor = %d/%d, want 3/2", snap.Level, snap.Floor)
	}
	if snap.MaxInFlight != 4 {
		t.Fatalf("max in-flight = %d, want 4", snap.MaxInFlight)
	}
	if snap.DelaySamples == 0 {
		t.Fatal("delay samples = 0 while engaged on a delay signal")
	}
}

func TestZeroDelaySamplesRevealAnUnwiredEnqueuedAt(t *testing.T) {
	f := newFixture(t, Policy{})

	// The single misconfiguration that makes this package silently do nothing.
	// It is invisible in every other counter — admits look healthy, sheds are
	// zero because nothing is wrong — so the sample count is the only place it
	// can show up.
	for i := 0; i < 10; i++ {
		f.s.Admit(Request{Class: "interactive"}).Ticket.Release()
		f.clock.Advance(time.Second)
	}
	snap := f.s.Snapshot()
	if snap.Admitted != 10 {
		t.Fatalf("admitted = %d, want 10", snap.Admitted)
	}
	if snap.DelaySamples != 0 {
		t.Fatalf("delay samples = %d, want 0", snap.DelaySamples)
	}

	// One correctly stamped arrival is enough to show the wiring is live.
	f.arrive("interactive", AttemptFirst, time.Millisecond)
	if got := f.s.Snapshot().DelaySamples; got != 1 {
		t.Fatalf("delay samples = %d after one stamped arrival, want 1", got)
	}
}

func TestSnapshotCopiesRatherThanAliasingTheCounters(t *testing.T) {
	f := newFixture(t, Policy{})
	f.arrive("batch", AttemptFirst, 0)

	first := f.s.Snapshot()
	f.arrive("batch", AttemptFirst, 0)
	second := f.s.Snapshot()

	key := Labels{Class: "batch", Attempt: AttemptFirst, Reason: ReasonAdmitted}
	if first.Outcomes[key] != 1 {
		t.Fatalf("the first snapshot moved under the second: %d, want 1", first.Outcomes[key])
	}
	if second.Outcomes[key] != 2 {
		t.Fatalf("the second snapshot = %d, want 2", second.Outcomes[key])
	}
}
