package shed

import (
	"testing"
	"time"
)

func TestPriorityOrdersByClassThenByAttempt(t *testing.T) {
	pol := Policy{}.withDefaults()

	// The whole order, written out. Reading it top to bottom is reading the
	// sequence the ladder walks: batch retries go first, continuations never go.
	order := []struct {
		name string
		req  Request
	}{
		{name: "batch retry", req: Request{Class: "batch", Attempt: AttemptRetry}},
		{name: "batch first attempt", req: Request{Class: "batch", Attempt: AttemptFirst}},
		{name: "unclassified retry", req: Request{Attempt: AttemptRetry}},
		{name: "unclassified first attempt", req: Request{Attempt: AttemptFirst}},
		{name: "interactive retry", req: Request{Class: "interactive", Attempt: AttemptRetry}},
		{name: "interactive first attempt", req: Request{Class: "interactive", Attempt: AttemptFirst}},
		{name: "a response already streaming", req: Request{Class: "batch", Attempt: AttemptContinuation}},
	}
	for i := 1; i < len(order); i++ {
		lo, hi := pol.Priority(order[i-1].req), pol.Priority(order[i].req)
		if lo >= hi {
			t.Fatalf("%s (%d) does not rank below %s (%d)", order[i-1].name, lo, order[i].name, hi)
		}
	}
}

func TestAnEmptyAttemptIsTreatedAsAFirstAttempt(t *testing.T) {
	pol := Policy{}.withDefaults()

	// A caller that has not wired attempt tracking must get the SAFE default:
	// its work treated as fresh and shed last, not treated as a retry and shed
	// first because a field was left blank.
	unset := pol.Priority(Request{Class: "interactive"})
	first := pol.Priority(Request{Class: "interactive", Attempt: AttemptFirst})
	if unset != first {
		t.Fatalf("priority with no attempt = %d, want the first-attempt priority %d", unset, first)
	}
}

func TestAnUnlistedClassFallsBackToTheEmptyClassRank(t *testing.T) {
	cases := []struct {
		name    string
		classes map[string]int
		class   string
		want    int
	}{
		{
			name:    "a class the table names",
			classes: map[string]int{"": 1, "batch": 0, "interactive": 2},
			class:   "batch",
			want:    0,
		},
		{
			name:    "a class the table does not name falls back to the empty class",
			classes: map[string]int{"": 1, "batch": 0, "interactive": 2},
			class:   "faq",
			want:    1,
		},
		{
			name:    "classify's no-rule-matched verdict is that same fallback",
			classes: map[string]int{"": 1, "batch": 0, "interactive": 2},
			class:   "",
			want:    1,
		},
		{
			name:    "a table with no fallback entry bottoms out at zero",
			classes: map[string]int{"interactive": 3},
			class:   "faq",
			want:    0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pol := Policy{Classes: tc.classes}.withDefaults()
			if got := pol.rankOf(tc.class); got != tc.want {
				t.Fatalf("rankOf(%q) = %d, want %d", tc.class, got, tc.want)
			}
		})
	}
}

func TestTheDefaultTablePutsUnclassifiedTrafficBetweenBatchAndInteractive(t *testing.T) {
	pol := Policy{}.withDefaults()

	// Ranking unclassified traffic at the bottom would shed the entire traffic
	// of any deployment that has not written classification rules yet; ranking
	// it at the top would make "write no rule" the cheapest way to opt out of
	// shedding.
	batch, unset, interactive := pol.rankOf("batch"), pol.rankOf(""), pol.rankOf("interactive")
	if !(batch < unset && unset < interactive) {
		t.Fatalf("default ranks are batch=%d unclassified=%d interactive=%d, want strictly increasing",
			batch, unset, interactive)
	}
}

func TestTheLadderTakesOneMoreBandPerTargetDelayOfBacklog(t *testing.T) {
	pol := Policy{TargetDelay: 5 * time.Millisecond, ClearDelay: time.Millisecond}.withDefaults()

	cases := []struct {
		name      string
		standing  time.Duration
		wantLevel int
		wantFloor Priority
	}{
		{name: "barely over the target sheds only the lowest band", standing: 6 * time.Millisecond, wantLevel: 1, wantFloor: 0},
		{name: "two targets of backlog takes the next band", standing: 11 * time.Millisecond, wantLevel: 2, wantFloor: 1},
		{name: "five targets reaches the top class's retries", standing: 27 * time.Millisecond, wantLevel: 5, wantFloor: 4},
		{name: "six targets reaches everything sheddable", standing: 32 * time.Millisecond, wantLevel: 6, wantFloor: 5},
		{name: "an absurd backlog stops at everything sheddable", standing: time.Hour, wantLevel: 6, wantFloor: 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			level := pol.levelFor(tc.standing)
			if level != tc.wantLevel {
				t.Fatalf("levelFor(%s) = %d, want %d", tc.standing, level, tc.wantLevel)
			}
			if got := pol.floorFor(level); got != tc.wantFloor {
				t.Fatalf("floorFor(%d) = %d, want %d", level, got, tc.wantFloor)
			}
		})
	}
}

func TestTheShedFloorCanNeverReachTheNeverShedPriority(t *testing.T) {
	for _, pol := range []Policy{
		Policy{}.withDefaults(),
		Policy{Classes: map[string]int{"": 0}}.withDefaults(),
		Policy{Classes: map[string]int{"a": maxRank}}.withDefaults(),
	} {
		for _, delay := range []time.Duration{time.Millisecond, time.Second, time.Hour, 1<<62 - 1} {
			floor := pol.floorFor(pol.levelFor(delay))
			if floor >= PriorityNeverShed {
				t.Fatalf("floor = %d at a standing delay of %s, which reaches the never-shed sentinel", floor, delay)
			}
			if floor > pol.maxSheddable() {
				t.Fatalf("floor = %d, above the highest sheddable priority %d", floor, pol.maxSheddable())
			}
		}
	}
}

func TestLevelOfInvertsFloorFor(t *testing.T) {
	pol := Policy{}.withDefaults()

	// The inverse is what re-derives the reported level after the floor has been
	// slew-limited on the way down, so a drift between the two would misreport
	// the Retry-After a recovering shedder hands out.
	if got := pol.levelOf(noFloor); got != 0 {
		t.Fatalf("levelOf(noFloor) = %d, want 0", got)
	}
	for level := 1; level <= int(pol.maxSheddable())+1; level++ {
		if got := pol.levelOf(pol.floorFor(level)); got != level {
			t.Fatalf("levelOf(floorFor(%d)) = %d, want %d", level, got, level)
		}
	}
}
