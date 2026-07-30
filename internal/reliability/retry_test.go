package reliability

import (
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func testRetryConfig() RetryConfig {
	return RetryConfig{
		MaxAttempts: 4, BaseBackoff: 100 * time.Millisecond,
		MaxBackoff: time.Second, BackoffMultiplier: 2,
	}
}

func TestBackoffGrowsExponentiallyAndIsCapped(t *testing.T) {
	c := testRetryConfig()
	// Equal jitter puts the delay in [term/2, term], so the observable bound per
	// retry is the term itself.
	bounds := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond,
		400 * time.Millisecond, 800 * time.Millisecond, time.Second, time.Second}
	for retry, term := range bounds {
		for i := 0; i < 200; i++ {
			d := c.Delay(retry, 0)
			if d < term/2 || d > term {
				t.Fatalf("retry %d delay = %s, want within [%s, %s]", retry, d, term/2, term)
			}
		}
	}
}

// TestJitterDeCorrelatesRetries is the property 11 §7.2 is actually about.
//
// Backoff alone only time-shifts the herd: if every instance computes the same
// deterministic schedule from the same failure instant, they all retry in the same
// instant and the struggling provider sees the identical spike one interval later.
func TestJitterDeCorrelatesRetries(t *testing.T) {
	c := testRetryConfig()
	seen := make(map[time.Duration]int)
	const samples = 500
	for i := 0; i < samples; i++ {
		seen[c.Delay(2, 0)]++
	}
	if len(seen) < samples/10 {
		t.Fatalf("only %d distinct delays across %d samples: a fleet on this schedule "+
			"would retry in synchronized waves", len(seen), samples)
	}
	// And no single value may dominate, which a "jitter" that only perturbed the
	// last few microseconds would still allow.
	for d, n := range seen {
		if n > samples/4 {
			t.Fatalf("delay %s occurred %d of %d times: the spread is too narrow to "+
				"break a wave", d, n, samples)
		}
	}
}

// TestProviderRetryAfterIsAFloor pins 11 §4.2: the provider is the only party that
// knows when its own limit resets, so its number outranks our guess — and jitter
// still rides on top, because a fleet honoring one hint to the millisecond is a herd
// the provider itself scheduled.
func TestProviderRetryAfterIsAFloor(t *testing.T) {
	c := testRetryConfig()
	const hint = 3 * time.Second
	for i := 0; i < 200; i++ {
		d := c.Delay(0, hint)
		if d < hint {
			t.Fatalf("delay = %s, want at least the provider's %s", d, hint)
		}
		if d > hint+c.BaseBackoff {
			t.Fatalf("delay = %s, want the hint plus a bounded jittered spread", d)
		}
	}
	spread := map[time.Duration]bool{}
	for i := 0; i < 200; i++ {
		spread[c.Delay(0, hint)] = true
	}
	if len(spread) < 5 {
		t.Fatal("honoring a hint must not collapse the fleet onto one instant")
	}
}

func TestRetryNeverPausesToZero(t *testing.T) {
	c := testRetryConfig()
	for i := 0; i < 500; i++ {
		if d := c.Delay(0, 0); d <= 0 {
			t.Fatalf("delay = %s: a retry that pauses for nothing is the hammering of a "+
				"struggling target that 11 §2 warns about", d)
		}
	}
}

func TestRetryPermittedConsumesTheContractBit(t *testing.T) {
	if retryPermitted(nil) {
		t.Error("a nil error is not retryable")
	}
	if !retryPermitted(canonical.Newf(canonical.CodeTimeout, "x")) {
		t.Error("timeout is retryable by contract")
	}
	if retryPermitted(canonical.Newf(canonical.CodeInvalidRequest, "x")) {
		t.Error("invalid_request is not retryable by contract")
	}
}

func TestRetryDefaultsAreBounded(t *testing.T) {
	// A zero config must never mean "retry forever with no pause". A default that
	// fails open on this is a retry storm shipped as a default.
	c := RetryConfig{}.withDefaults()
	if c.MaxAttempts <= 0 || c.MaxAttempts > 5 {
		t.Fatalf("default MaxAttempts = %d, want a small bound", c.MaxAttempts)
	}
	if c.BaseBackoff <= 0 || c.BackoffMultiplier < 1 {
		t.Fatalf("default backoff = %+v, want a real pause that grows", c)
	}
}
