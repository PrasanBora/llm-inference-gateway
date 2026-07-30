package reliability

import (
	"math/rand/v2"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// RetryConfig bounds re-attempts against ONE candidate (11 §2, §6.1, §7.1).
//
// # Why this number is not the cost cap
//
// 11 §6.1 defines two different limits and collapsing them is the classic
// amplification bug. MaxAttempts here says how many times the layer is willing
// to bet that a single target was merely unlucky. BudgetConfig.MaxAttempts
// (deadline.go) says how many network calls the WHOLE request may ever make,
// summed across retries AND failovers — that is the cost cap. Raising this one
// without raising the request budget cannot amplify anything; it only
// concentrates the same fixed spend on fewer candidates.
type RetryConfig struct {
	// MaxAttempts is the total attempts against one candidate, counting the
	// first. 1 means "never retry", which is a legitimate setting rather than a
	// disabled feature: it is the aggressive posture of 11 §14.2, where the
	// layer prefers a fresh target over another try at a target that just
	// failed.
	MaxAttempts int `yaml:"max_attempts"`

	// BaseBackoff is the first delay's exponential term.
	BaseBackoff time.Duration `yaml:"base_backoff"`

	// MaxBackoff caps the exponential term. It does NOT cap the delay: a
	// provider-supplied Retry-After may legitimately exceed it, and the thing
	// that actually stops the layer from waiting too long is the absolute
	// deadline (deadline.go), which is the only bound the caller was promised.
	MaxBackoff time.Duration `yaml:"max_backoff"`

	// BackoffMultiplier is the per-retry growth factor. It is an integer because
	// the schedule has to be arithmetic an on-call engineer can do in their head
	// at 3am — "1ms, 2ms, 4ms" is legible and a factor of 1.7 is not — and
	// because nothing about exponential backoff needs sub-integer precision.
	BackoffMultiplier int `yaml:"backoff_multiplier"`
}

func (c RetryConfig) withDefaults() RetryConfig {
	if c.MaxAttempts <= 0 {
		c.MaxAttempts = 2
	}
	if c.BaseBackoff <= 0 {
		c.BaseBackoff = 100 * time.Millisecond
	}
	if c.MaxBackoff < c.BaseBackoff {
		c.MaxBackoff = 4 * time.Second
	}
	if c.BackoffMultiplier < 1 {
		c.BackoffMultiplier = 2
	}
	return c
}

// Delay returns how long to wait before retry number `retry` (0-based: 0 is the
// pause before the second attempt against a candidate).
//
// # Why jitter is not optional (11 §7.2)
//
// Backoff alone does not prevent a retry storm; it only time-shifts it. If every
// instance in the fleet computes the same deterministic schedule from the same
// failure instant, they all retry in the same instant, and the struggling
// provider sees the identical thundering herd one backoff period later. The
// randomized component is what de-correlates the fleet so load arrives as a
// smooth curve instead of a spike.
//
// The strategy is EQUAL jitter — the delay is uniform over [term/2, term] —
// rather than full jitter over [0, term]. Full jitter de-correlates marginally
// better but can return a delay of nearly zero, which is exactly the "hammering
// a struggling target" move 11 §2 warns about; equal jitter guarantees a real
// pause while still spreading the fleet across a window as wide as the delay
// itself, which is all that is needed to break the wave.
//
// hint is the provider's own Retry-After, normalized into the taxonomy by the
// adapter. When present it is added as a hard floor rather than compared
// against: the provider is the only party that knows when its own limit resets,
// so its number outranks our guess (11 §4.2). Jitter is still layered on top,
// because a fleet that all honor the same hint to the millisecond retries in one
// synchronized wave — the herd, merely rescheduled by the provider.
func (c RetryConfig) Delay(retry int, hint time.Duration) time.Duration {
	c = c.withDefaults()

	term := c.BaseBackoff
	for i := 0; i < retry; i++ {
		if term >= c.MaxBackoff {
			break
		}
		term *= time.Duration(c.BackoffMultiplier)
	}
	if term > c.MaxBackoff {
		term = c.MaxBackoff
	}

	delay := term/2 + jitterUpTo(term/2)
	if hint > 0 {
		delay += hint
	}
	return delay
}

// jitterUpTo returns a uniform random duration in [0, span].
//
// The generator is deliberately the non-cryptographic one: this value
// de-correlates a fleet's retry timing, it does not protect a secret, and a CSPRNG
// here would buy nothing while charging entropy-pool contention on the hot path.
func jitterUpTo(span time.Duration) time.Duration {
	if span <= 0 {
		return 0
	}
	//nolint:gosec // G404: jitter is load de-correlation, not a security primitive.
	return time.Duration(rand.Int64N(int64(span) + 1))
}

// retryPermitted reports whether the canonical taxonomy allows re-attempting
// this failure at all.
//
// It consumes canonical.Error.Retryable rather than re-deriving retryability
// from status codes. 05 §8.2 makes retryability part of the error contract for
// exactly this reason: the gateway holds the provider knowledge and makes the
// call once, so no downstream component re-litigates "is a 529 retryable?" and
// gets a different answer than the adapter did. A call site that looked at
// status codes here would be the beginning of the per-team divergence
// 01 §4.1 describes.
//
// This is a NECESSARY condition, not a sufficient one. 11 §4.1 refines it per
// class — a 429 is retryable in the taxonomy's sense (the caller may retry
// later) yet retrying the SAME saturated target immediately is wrong — and that
// refinement lives in the decision table (failover.go).
func retryPermitted(e *canonical.Error) bool {
	return e != nil && e.Retryable
}

// retryAfterHint extracts the normalized Retry-After, if the adapter set one.
func retryAfterHint(e *canonical.Error) time.Duration {
	if e == nil || e.RetryAfterMS <= 0 {
		return 0
	}
	return time.Duration(e.RetryAfterMS) * time.Millisecond
}
