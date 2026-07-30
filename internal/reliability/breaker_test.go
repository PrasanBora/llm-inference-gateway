package reliability

import (
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

var testKey = Key{Provider: "p", Model: "m"}

func breakerFixture(clock *testClock, cfg BreakerConfig) *Breaker {
	return NewBreaker(cfg, WithClock(clock.Now))
}

// feed drives n outcomes through an admitted gate, which is the only legal way to
// report: Allow must precede Report or the probe accounting drifts.
func feed(b *Breaker, k Key, n int, o Observation) {
	for i := 0; i < n; i++ {
		g := b.Allow(k)
		if !g.Admit {
			return
		}
		b.Report(k, g, o)
	}
}

func TestVolumeGateBlocksTrippingOnThinSamples(t *testing.T) {
	clock := newTestClock()
	b := breakerFixture(clock, BreakerConfig{
		VolumeThreshold: 20, TripThresholdPercent: 50, ConsecutiveThreshold: 1 << 20,
	})

	// Nineteen failures out of nineteen is a 100% failure rate and still tells you
	// almost nothing (12 §6.2). This single gate prevents the most common false trip.
	feed(b, testKey, 19, Observation{Code: canonical.CodeProviderUnavailable})
	if got := b.State(testKey); got != StateClosed {
		t.Fatalf("state = %s after 19 failures under a volume gate of 20, want closed", got)
	}

	feed(b, testKey, 1, Observation{Code: canonical.CodeProviderUnavailable})
	if got := b.State(testKey); got != StateOpen {
		t.Fatalf("state = %s once the volume gate is met at a 100%% failure rate, want open", got)
	}
}

func TestConsecutiveFailureFloorTripsWithoutTheWindow(t *testing.T) {
	clock := newTestClock()
	b := breakerFixture(clock, BreakerConfig{VolumeThreshold: 1000, ConsecutiveThreshold: 5})

	feed(b, testKey, 5, Observation{Code: canonical.CodeProviderUnavailable})
	if got := b.State(testKey); got != StateOpen {
		t.Fatalf("state = %s, want open: five straight failures mean the provider is "+
			"plainly unreachable and waiting for a window to fill is pure waste (12 §6.1)", got)
	}
}

func TestCallerFaultsNeverTripTheBreaker(t *testing.T) {
	clock := newTestClock()
	for _, code := range []canonical.Code{
		canonical.CodeInvalidRequest,
		canonical.CodeContentFiltered,
		canonical.CodeUnauthenticated,
		canonical.CodeCapabilityUnsupported,
		canonical.CodeInternal,
	} {
		t.Run(string(code), func(t *testing.T) {
			b := breakerFixture(clock, BreakerConfig{VolumeThreshold: 5, ConsecutiveThreshold: 3})
			feed(b, testKey, 200, Observation{Code: code})
			if got := b.State(testKey); got != StateClosed {
				t.Fatalf("state = %s after 200 %s outcomes, want closed: counting a caller "+
					"fault lets one buggy client trip the breaker for everybody", got, code)
			}
		})
	}
}

// TestIgnoredOutcomesDoNotDiluteTheFailureRate is the subtle half of 12 §3: an
// ignored class must leave the DENOMINATOR alone too, or a hundred 400s would hide a
// genuine outage behind one buggy client.
func TestIgnoredOutcomesDoNotDiluteTheFailureRate(t *testing.T) {
	clock := newTestClock()
	b := breakerFixture(clock, BreakerConfig{
		VolumeThreshold: 10, TripThresholdPercent: 50, ConsecutiveThreshold: 1 << 20,
	})

	feed(b, testKey, 200, Observation{Code: canonical.CodeInvalidRequest})
	feed(b, testKey, 10, Observation{Code: canonical.CodeProviderUnavailable})

	if got := b.State(testKey); got != StateOpen {
		t.Fatalf("state = %s, want open: the 400s must not appear in the denominator", got)
	}
}

func TestRateLimitCountsAtReducedWeight(t *testing.T) {
	cfg := BreakerConfig{VolumeThreshold: 20, TripThresholdPercent: 50, ConsecutiveThreshold: 1 << 20}

	t.Run("half the window rate-limited does not trip", func(t *testing.T) {
		b := breakerFixture(newTestClock(), cfg)
		// At full weight this is exactly the 50% trip threshold. At the reduced
		// weight of 12 §3.2 it is 25%, and the breaker stays closed — which is the
		// point: a 429 is ambiguous evidence and must not carry a 5xx's authority.
		feed(b, testKey, 10, Observation{Success: true})
		feed(b, testKey, 10, Observation{Code: canonical.CodeRateLimited})
		if got := b.State(testKey); got != StateClosed {
			t.Fatalf("state = %s, want closed: a 429 counts, but at reduced weight", got)
		}
		// The same mix with 5xx instead does trip, which isolates the weighting as
		// the cause rather than the volume gate.
		b2 := breakerFixture(newTestClock(), cfg)
		feed(b2, testKey, 10, Observation{Success: true})
		feed(b2, testKey, 10, Observation{Code: canonical.CodeProviderUnavailable})
		if got := b2.State(testKey); got != StateOpen {
			t.Fatalf("state = %s at the same ratio of full-weight failures, want open", got)
		}
	})

	t.Run("sustained rate limiting still trips", func(t *testing.T) {
		b := breakerFixture(newTestClock(), cfg)
		// Every request shed is 50% weighted, which does trip. Under-counting a
		// provider that is shedding load re-admits the storm (12 §3.2).
		feed(b, testKey, 20, Observation{Code: canonical.CodeRateLimited})
		if got := b.State(testKey); got != StateOpen {
			t.Fatalf("state = %s, want open under sustained rate limiting", got)
		}
	})
}

// TestLatencyTrippingCatchesTheDegradedProvider is Scenario F: every request
// "succeeds" while the provider is operationally down.
func TestLatencyTrippingCatchesTheDegradedProvider(t *testing.T) {
	clock := newTestClock()
	b := breakerFixture(clock, BreakerConfig{
		VolumeThreshold:      20,
		TripThresholdPercent: 50,
		ConsecutiveThreshold: 1 << 20,
		LatencyTripThreshold: 5 * time.Second,
		LatencyQuantile:      95,
	})

	feed(b, testKey, 30, Observation{Success: true, Latency: 100 * time.Millisecond})
	if got := b.State(testKey); got != StateClosed {
		t.Fatalf("state = %s on a fast, healthy provider, want closed", got)
	}

	feed(b, testKey, 60, Observation{Success: true, Latency: 30 * time.Second})
	if got := b.State(testKey); got != StateOpen {
		t.Fatalf("state = %s, want open: an error-rate-only breaker is blind to a "+
			"provider that answers every request far too slowly (12 §3.3)", got)
	}
}

func TestHalfOpenClosesOnConsecutiveSuccessesAndRampsTraffic(t *testing.T) {
	clock := newTestClock()
	cfg := BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 3,
		ResetTimeout: 10 * time.Second, SuccessThreshold: 3,
		TrialMaxConcurrent: 3,
		RampSchedule:       []int{10, 50, 100}, RampStep: 5 * time.Second,
	}
	b := breakerFixture(clock, cfg)

	feed(b, testKey, 3, Observation{Code: canonical.CodeProviderUnavailable})
	if b.State(testKey) != StateOpen {
		t.Fatal("expected the breaker to trip")
	}

	// During the cooldown the provider receives ZERO probe traffic: the cooldown IS
	// the recovery window, and probing during it defeats the purpose (12 §2.1).
	clock.Advance(9 * time.Second)
	if g := b.Allow(testKey); g.Admit {
		t.Fatal("no traffic may be admitted before the cooldown elapses")
	}

	// Promotion is lazy: it happens on the next evaluation after the cooldown, not
	// on a background timer.
	clock.Advance(2 * time.Second)
	for i := 0; i < 2; i++ {
		g := b.Allow(testKey)
		if !g.Admit || !g.Probe {
			t.Fatalf("probe %d: admit=%v probe=%v, want an admitted trial", i, g.Admit, g.Probe)
		}
		b.Report(testKey, g, Observation{Success: true})
		if got := b.State(testKey); got != StateHalfOpen {
			t.Fatalf("state = %s after %d clean trials of 3, want half_open (hysteresis)", got, i+1)
		}
	}
	g := b.Allow(testKey)
	b.Report(testKey, g, Observation{Success: true})
	if got := b.State(testKey); got != StateClosed {
		t.Fatalf("state = %s after the success threshold, want closed", got)
	}

	// 12 §8.3: closing must not restore 100% of traffic. At the first rung, one
	// request in ten is admitted and the rest route elsewhere.
	admitted := 0
	for i := 0; i < 100; i++ {
		if b.Allow(testKey).Admit {
			admitted++
		}
	}
	if admitted != 10 {
		t.Fatalf("admitted %d of 100 on the first ramp rung, want 10: slamming a "+
			"just-recovered provider with pent-up traffic re-creates the outage", admitted)
	}

	clock.Advance(5 * time.Second)
	admitted = 0
	for i := 0; i < 100; i++ {
		if b.Allow(testKey).Admit {
			admitted++
		}
	}
	if admitted != 50 {
		t.Fatalf("admitted %d of 100 on the second rung, want 50", admitted)
	}

	clock.Advance(10 * time.Second)
	for i := 0; i < 20; i++ {
		if !b.Allow(testKey).Admit {
			t.Fatal("the ramp must complete to full traffic")
		}
	}
}

func TestFailedProbeReopensWithCooldownBackoff(t *testing.T) {
	clock := newTestClock()
	b := breakerFixture(clock, BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1,
		ResetTimeout: 10 * time.Second, ResetTimeoutMax: time.Minute,
		ResetBackoffFactor: 2, SuccessThreshold: 2,
	})

	feed(b, testKey, 1, Observation{Code: canonical.CodeProviderUnavailable})
	clock.Advance(11 * time.Second)

	g := b.Allow(testKey)
	if !g.Probe {
		t.Fatal("expected a half-open trial after the cooldown")
	}
	b.Report(testKey, g, Observation{Code: canonical.CodeProviderUnavailable})
	if got := b.State(testKey); got != StateOpen {
		t.Fatalf("state = %s, want open: half-open is intentionally pessimistic and a "+
			"single failed trial re-opens it (12 §2.1)", got)
	}

	// The cooldown has doubled, so a persistently sick provider is probed
	// exponentially less often rather than poked every ten seconds (12 §6.4).
	clock.Advance(11 * time.Second)
	if g := b.Allow(testKey); g.Admit {
		t.Fatal("the doubled cooldown must not have elapsed yet")
	}
	clock.Advance(10 * time.Second)
	if g := b.Allow(testKey); !g.Admit {
		t.Fatal("expected a trial once the backed-off cooldown elapsed")
	}
}

func TestProbeConcurrencyIsBounded(t *testing.T) {
	clock := newTestClock()
	b := breakerFixture(clock, BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1,
		ResetTimeout: time.Second, TrialMaxConcurrent: 2, SuccessThreshold: 5,
	})
	feed(b, testKey, 1, Observation{Code: canonical.CodeProviderUnavailable})
	clock.Advance(2 * time.Second)

	first := b.Allow(testKey)
	second := b.Allow(testKey)
	third := b.Allow(testKey)
	if !first.Admit || !second.Admit {
		t.Fatal("the first two trials must be admitted")
	}
	if third.Admit {
		t.Fatal("a third concurrent trial exceeds the probe budget")
	}
	if third.Reason != GateProbeBudget {
		t.Errorf("gate reason = %q, want %q", third.Reason, GateProbeBudget)
	}

	// Abandoning returns the permit; a leaked permit would eventually pin a
	// recovering target in half-open forever.
	b.Abandon(testKey, first)
	if !b.Allow(testKey).Admit {
		t.Fatal("an abandoned probe must release its permit")
	}
}

func TestForcedStatesOverrideMeasuredHealth(t *testing.T) {
	clock := newTestClock()
	b := breakerFixture(clock, BreakerConfig{ConsecutiveThreshold: 1})

	b.Force(testKey, StateOpen, 0)
	if g := b.Allow(testKey); g.Admit || g.Reason != GateForcedOpen {
		t.Fatalf("forced open must drain traffic: admit=%v reason=%q", g.Admit, g.Reason)
	}

	b.ReleaseForced(testKey)
	if !b.Allow(testKey).Admit {
		t.Fatal("releasing the override must restore traffic")
	}

	// Forced closed pins the target open for traffic even while it is failing. It is
	// a deliberate, dangerous override and its whole point is that measurement
	// cannot revoke it.
	b.Force(testKey, StateClosed, time.Minute)
	feed(b, testKey, 50, Observation{Code: canonical.CodeProviderUnavailable})
	if !b.Allow(testKey).Admit {
		t.Fatal("a forced-closed target must keep receiving traffic")
	}
}

func TestTransitionsAreEmitted(t *testing.T) {
	clock := newTestClock()
	var seen []Transition
	b := NewBreaker(BreakerConfig{VolumeThreshold: 1 << 20, ConsecutiveThreshold: 2},
		WithClock(clock.Now), WithBreakerHooks(Hooks{
			OnTransition: func(tr Transition) { seen = append(seen, tr) },
		}))

	feed(b, testKey, 2, Observation{Code: canonical.CodeProviderUnavailable})
	if len(seen) != 1 {
		t.Fatalf("transitions = %d, want 1", len(seen))
	}
	if seen[0].To != StateOpen || seen[0].Reason != TripConsecutive {
		t.Fatalf("transition = %+v, want a consecutive-failure trip to open", seen[0])
	}
	if seen[0].Key != testKey {
		t.Errorf("transition key = %v, want %v", seen[0].Key, testKey)
	}
}

func TestPerTargetGranularityIsolatesFaults(t *testing.T) {
	clock := newTestClock()
	b := breakerFixture(clock, BreakerConfig{VolumeThreshold: 1 << 20, ConsecutiveThreshold: 3})

	vision := Key{Provider: "p", Model: "big-vision"}
	text := Key{Provider: "p", Model: "small-text"}

	feed(b, vision, 3, Observation{Code: canonical.CodeProviderUnavailable})
	if b.State(vision) != StateOpen {
		t.Fatal("the degraded model must trip")
	}
	if got := b.State(text); got != StateClosed {
		t.Fatalf("sibling model state = %s, want closed: providers degrade per-model far "+
			"more often than wholesale, and tripping the provider sheds healthy capacity", got)
	}
}

func TestLatencyQuantileUnderEstimatesWithinABucket(t *testing.T) {
	var h latencyHist
	for i := 0; i < 100; i++ {
		h.observe(400 * time.Millisecond)
	}
	// 400ms lands in the (250ms, 500ms] bucket. The estimate reports the lower
	// bound, biasing toward not-tripping as 12 §6.3 requires.
	if got := h.quantile(95); got != 250*time.Millisecond {
		t.Fatalf("p95 = %s, want the bucket's lower bound of 250ms", got)
	}
}
