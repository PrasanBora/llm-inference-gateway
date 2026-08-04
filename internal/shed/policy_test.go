package shed

import (
	"testing"
	"time"
)

func TestValidateRejectsAPolicyThatCannotDoWhatItSays(t *testing.T) {
	cases := []struct {
		name   string
		policy Policy
		wantOK bool
	}{
		{name: "the zero policy is valid and fully defaulted", policy: Policy{}, wantOK: true},
		{
			name:   "equal thresholds are a single threshold and will flap",
			policy: Policy{TargetDelay: 5 * time.Millisecond, ClearDelay: 5 * time.Millisecond},
		},
		{
			name:   "a clear threshold above the target would engage and clear on the same reading",
			policy: Policy{TargetDelay: 5 * time.Millisecond, ClearDelay: 9 * time.Millisecond},
		},
		{
			name:   "a clear threshold set against an unset target is checked after defaults",
			policy: Policy{ClearDelay: 8 * time.Millisecond},
		},
		{
			name:   "a negative duration would be silently replaced by the default",
			policy: Policy{TargetDelay: -time.Second},
		},
		{name: "a negative interval", policy: Policy{Interval: -time.Second}},
		{name: "a negative dwell", policy: Policy{MinEngaged: -time.Second}},
		{name: "a negative ceiling", policy: Policy{MaxInFlight: -1}},
		{
			name:   "a cap below the base it caps",
			policy: Policy{RetryAfter: 5 * time.Second, MaxRetryAfter: time.Second},
		},
		{
			name:   "a negative class rank would sort below the never-shed sentinel arithmetic",
			policy: Policy{Classes: map[string]int{"batch": -1}},
		},
		{
			name:   "a rank large enough to collide with the sentinel",
			policy: Policy{Classes: map[string]int{"batch": maxRank + 1}},
		},
		{
			name:   "a ceiling of zero is a deliberate choice, not an error",
			policy: Policy{MaxInFlight: 0},
			wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.policy.Validate()
			if tc.wantOK && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if !tc.wantOK && err == nil {
				t.Fatal("Validate() = nil, want an error")
			}
			if _, newErr := New(tc.policy); (newErr == nil) != tc.wantOK {
				t.Fatalf("New() = %v, but Validate() disagreed", newErr)
			}
		})
	}
}

func TestTheDefaultThresholdsComeFromTheLatencyBudget(t *testing.T) {
	pol := Policy{}.withDefaults()

	// NFR-LAT-001 budgets the gateway ≤3ms p50 and ≤15ms p99 of added latency,
	// and 04 §8.2 spends 2–6ms of that on real work. Shedding engages once the
	// standing queue delay alone has eaten the slack the p99 budget has left,
	// and stands down only once the queue is back inside the p50 promise. Both
	// numbers are derived; neither is a guess, and a change to either should
	// have to argue with this test.
	if pol.TargetDelay != 5*time.Millisecond {
		t.Fatalf("target delay = %s, want 5ms (the p99 budget less the per-stage work of 04 §8.2)", pol.TargetDelay)
	}
	if pol.ClearDelay != 2*time.Millisecond {
		t.Fatalf("clear delay = %s, want 2ms (inside NFR-LAT-001's p50 promise)", pol.ClearDelay)
	}
	if pol.ClearDelay >= pol.TargetDelay {
		t.Fatal("the default thresholds leave no dead band, so the defaults themselves would flap")
	}
	if pol.MaxInFlight != 0 {
		t.Fatalf("max in-flight = %d, want 0: a concurrency ceiling depends on a deployment's memory and "+
			"descriptor budget, which this package cannot know and must not invent", pol.MaxInFlight)
	}
}

func TestTheDefaultRetryHintOutlastsTheMinimumEngagement(t *testing.T) {
	pol := Policy{}.withDefaults()

	// 11 §7.2 applies equal jitter over [d/2, d] to a server-supplied hint, so a
	// shed caller comes back somewhere in [RetryAfter/2, RetryAfter]. The
	// earliest of those must not land inside the episode that just refused them.
	if pol.RetryAfter/2 < pol.MinEngaged {
		t.Fatalf("the jittered floor of the retry hint (%s) lands inside MinEngaged (%s), so a shed caller "+
			"returns into the same episode", pol.RetryAfter/2, pol.MinEngaged)
	}
	if pol.MaxRetryAfter < pol.RetryAfter {
		t.Fatalf("max retry after (%s) is below the base (%s)", pol.MaxRetryAfter, pol.RetryAfter)
	}
}

func TestAnOperatorClassTableReplacesTheDefaultRatherThanMergingWithIt(t *testing.T) {
	pol := Policy{Classes: map[string]int{"gold": 5, "": 0}}.withDefaults()

	// Merging would leave "batch" carrying a rank the operator never wrote and
	// cannot see in their config, and an invisible priority order is one nobody
	// can predict during an incident.
	if got := pol.rankOf("batch"); got != 0 {
		t.Fatalf("rankOf(\"batch\") = %d under an operator table that does not mention it, want the "+
			"table's own fallback of 0", got)
	}
	if got := pol.rankOf("gold"); got != 5 {
		t.Fatalf("rankOf(\"gold\") = %d, want 5", got)
	}
}

func TestTheDefaultClassTableIsNotMutatedByDefaulting(t *testing.T) {
	// withDefaults installs the shared table by reference, so any future edit
	// that wrote through it would corrupt every other shedder in the process.
	before := len(defaultClasses)
	for i := 0; i < 3; i++ {
		p := Policy{}.withDefaults()
		if len(p.Classes) != before {
			t.Fatalf("the shared default class table changed size to %d", len(p.Classes))
		}
	}
	if len(defaultClasses) != before {
		t.Fatalf("defaultClasses = %d entries, want %d", len(defaultClasses), before)
	}
}
