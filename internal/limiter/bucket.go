package limiter

import (
	"math"
	"math/bits"
	"time"
)

// Token bucket — the primitive for every hot-path meter (09 §4.2).
//
// # Why a bucket and not a window
//
// LLM traffic is inherently bursty: a user session fires several calls then
// idles, a page load fans out. A sliding window that permits N per interval
// either rejects those legitimate bursts or, set high enough to allow them,
// permits too high a sustained rate — there is no single N that is right for
// both. A bucket separates the two concerns into two independent knobs: capacity
// B sizes the largest tolerated burst, refill rate R sets the long-run ceiling.
// The burst-vs-sustained question stops being a compromise and becomes two
// parameters.
//
// A fixed window is rejected here for the opposite reason it is chosen for
// calendar budgets (window.go): its boundary burst lets a caller spend a full
// allowance in the last instant of one window and another in the first instant of
// the next, achieving 2× the intended rate. Harmless at month granularity, fatal
// at per-second granularity.
//
// # Why one primitive for three dimensions
//
// Request rate is a bucket counting requests, token rate is a bucket counting
// tokens, cost rate is a bucket counting MicroCents. Unifying them means the
// distributed implementation hardens ONE atomic operation instead of three
// (09 §4.2, §5.2) — which is the difference between one Lua script to get right
// and three to keep in agreement.
//
// # Why integer math
//
// The refill computation is exact integer arithmetic with a 128-bit
// intermediate, not floating point. Buckets meter money (MicroCents), and a
// float64 refill silently loses fractions of a cent on every request; over
// millions of requests that error is a budget the gateway cannot reconcile
// against the invoice (NFR-CORR-004). Time scaling has the same hazard in the
// other direction: a MicroCents allowance times a nanosecond window overflows
// int64 easily, so the product is computed in 128 bits and saturated rather than
// wrapped.

// BucketState is a token bucket's persisted state (09 §4.3).
//
// It is deliberately two scalars: refill is computed lazily on read from the
// elapsed time, so there is no timer, no background job, and no per-event log.
// That is what makes the bucket O(1) in both memory and store operations for a
// meter of any traffic volume.
type BucketState struct {
	// Level is the currently available units.
	Level int64

	// UpdatedNanos is the instant Level was last brought up to date.
	UpdatedNanos int64
}

// bucketRefill advances a bucket to now, capped at capacity.
//
// UpdatedNanos advances only by the time the GRANTED units actually cost, not
// all the way to now. That detail matters: truncating the division and then
// stamping UpdatedNanos = now would discard the remainder on every call, so a
// meter polled frequently would refill measurably slower than its configured
// rate — a limiter that quietly enforces less than it advertises.
func bucketRefill(st BucketState, capacity, refill int64, window time.Duration, nowNanos int64) BucketState {
	if st.UpdatedNanos == 0 {
		// First touch: a fresh bucket starts full, so a brand-new subject is not
		// throttled by the accident of never having been seen before.
		return BucketState{Level: capacity, UpdatedNanos: nowNanos}
	}
	if nowNanos <= st.UpdatedNanos {
		// Clock went backwards (NTP step, or a fleet instance skewed behind the
		// one that last wrote). Hold the level rather than refunding time that
		// did not pass; the alternative silently grants free capacity to whichever
		// instance has the fastest clock.
		return st
	}
	if st.Level >= capacity {
		return BucketState{Level: capacity, UpdatedNanos: nowNanos}
	}
	if refill <= 0 || window <= 0 {
		// A bucket that never refills is a pure ceiling. Validate() forbids
		// configuring one, but the guard keeps a malformed record from dividing
		// by zero inside the store.
		return BucketState{Level: st.Level, UpdatedNanos: nowNanos}
	}

	elapsed := nowNanos - st.UpdatedNanos
	added := mulDiv(refill, elapsed, int64(window))
	if added <= 0 {
		return st
	}
	level := st.Level + added
	if level >= capacity {
		return BucketState{Level: capacity, UpdatedNanos: nowNanos}
	}
	// Advance the clock by exactly the time those units cost, banking the
	// remainder for the next call.
	consumed := mulDiv(added, int64(window), refill)
	return BucketState{Level: level, UpdatedNanos: st.UpdatedNanos + consumed}
}

// bucketAdmit is the atomic admit of 09 §4.3: lazy-refill, compare, decrement.
//
// minLevel is the headroom the caller may not consume — the floor a per-tenant
// capacity reservation holds for a higher-priority class in the shared burst
// pool (09 §9.1, §9.2). A plain limit passes zero.
//
// retryAfter is COMPUTED, not guessed: it is exactly how long until the bucket
// refills enough to admit this request, which is what makes the value in the
// response contract honest rather than a constant that invites a retry storm
// (09 §4.3, §8.2).
func bucketAdmit(st BucketState, capacity, refill int64, window time.Duration, cost, minLevel, nowNanos int64) (BucketState, bool, time.Duration) {
	next := bucketRefill(st, capacity, refill, window, nowNanos)
	need := cost + minLevel
	if next.Level >= need {
		next.Level -= cost
		return next, true, 0
	}
	if refill <= 0 || window <= 0 {
		return next, false, 0
	}
	missing := need - next.Level
	return next, false, time.Duration(mulDiv(missing, int64(window), refill))
}

// bucketApply charges (delta > 0) or refunds (delta < 0) a settled amount,
// clamped at capacity (09 §4.3).
//
// The clamp on refunds is not cosmetic: refunding an over-reservation must never
// mint capacity above B, or a stream of over-estimates would inflate the ceiling
// past the number the operator configured.
//
// A charge is deliberately NOT clamped at zero. When the actual exceeds the
// estimate the counter is allowed to go negative — a permitted, temporary
// overshoot that the next refill works off (09 §3.1). Clamping it would discard
// the overage and let chronic under-estimation escape the accounting entirely,
// which is the one thing the settle step exists to prevent.
func bucketApply(st BucketState, capacity, refill int64, window time.Duration, delta, nowNanos int64) BucketState {
	next := bucketRefill(st, capacity, refill, window, nowNanos)
	next.Level -= delta
	if next.Level > capacity {
		next.Level = capacity
	}
	return next
}

// mulDiv computes a*b/c exactly using a 128-bit intermediate, saturating at
// MaxInt64 rather than wrapping.
//
// Every argument here is non-negative by construction (durations and unit
// counts), so unsigned 128-bit math is sound and the saturation branch means an
// absurd elapsed time yields "the bucket is full" instead of a wrapped negative
// level — the failure mode being a limit that is briefly too generous rather
// than one that rejects everything.
func mulDiv(a, b, c int64) int64 {
	if a <= 0 || b <= 0 || c <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi == 0 {
		return int64(lo / uint64(c))
	}
	if hi >= uint64(c) {
		// The quotient does not fit in 64 bits.
		return math.MaxInt64
	}
	q, _ := bits.Div64(hi, lo, uint64(c))
	if q > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(q)
}
