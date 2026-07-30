package limiter

import (
	"math"
	"testing"
	"time"
)

func TestBucketStartsFullAndRefillsAtRate(t *testing.T) {
	const capacity, refill = 100, 100
	window := time.Second
	base := int64(1_700_000_000_000_000_000)

	// A never-seen subject must not be throttled by the accident of being new.
	st := bucketRefill(BucketState{}, capacity, refill, window, base)
	if st.Level != capacity {
		t.Fatalf("fresh bucket level = %d, want %d", st.Level, capacity)
	}

	st, ok, _ := bucketAdmit(st, capacity, refill, window, 100, 0, base)
	if !ok || st.Level != 0 {
		t.Fatalf("draining the bucket: ok=%v level=%d", ok, st.Level)
	}

	// Half a window refills half the allowance.
	st = bucketRefill(st, capacity, refill, window, base+int64(500*time.Millisecond))
	if st.Level != 50 {
		t.Errorf("level after half a window = %d, want 50", st.Level)
	}
}

// TestBucketRefillDoesNotLoseRemainder is the regression guard for the subtle
// half of lazy refill: stamping UpdatedAt to `now` after a truncating division
// discards the remainder on every call, so a frequently-polled meter refills
// slower than configured — a limiter quietly enforcing less than it advertises.
func TestBucketRefillDoesNotLoseRemainder(t *testing.T) {
	const capacity, refill = 1000, 1000
	window := time.Second
	base := int64(1_700_000_000_000_000_000)

	st := BucketState{Level: 0, UpdatedNanos: base}
	// 100 polls at 0.9 ms each = 90 ms elapsed. Each poll alone would earn 0.9
	// units and truncate to 0; banking the remainder must yield ~90 units.
	for i := 1; i <= 100; i++ {
		st = bucketRefill(st, capacity, refill, window, base+int64(i)*int64(900*time.Microsecond))
	}
	if st.Level < 89 || st.Level > 90 {
		t.Errorf("level after 90ms of frequent polling = %d, want ~90 (the remainder was lost)", st.Level)
	}
}

func TestBucketRetryAfterIsComputedFromTheRefillRate(t *testing.T) {
	const capacity, refill = 100, 100
	window := time.Second
	base := int64(1_700_000_000_000_000_000)

	st := BucketState{Level: 20, UpdatedNanos: base}
	_, ok, retry := bucketAdmit(st, capacity, refill, window, 70, 0, base)
	if ok {
		t.Fatal("admitted a 70-unit request against a level of 20")
	}
	// 50 units missing at 100 units/second = 500ms.
	if retry != 500*time.Millisecond {
		t.Errorf("retryAfter = %v, want 500ms", retry)
	}
}

func TestBucketHonorsMinLevelHeadroom(t *testing.T) {
	const capacity, refill = 100, 100
	window := time.Second
	base := int64(1_700_000_000_000_000_000)
	st := BucketState{Level: 50, UpdatedNanos: base}

	// A caller holding 40 units of reserved headroom may take 10 but not 20.
	if _, ok, _ := bucketAdmit(st, capacity, refill, window, 10, 40, base); !ok {
		t.Error("rejected a request that fits above the headroom floor")
	}
	if _, ok, _ := bucketAdmit(st, capacity, refill, window, 20, 40, base); ok {
		t.Error("admitted a request that would eat into reserved headroom")
	}
}

func TestBucketRefundClampsAtCapacityButChargeMayGoNegative(t *testing.T) {
	const capacity, refill = 100, 100
	window := time.Second
	base := int64(1_700_000_000_000_000_000)

	// A refund must never mint capacity above B.
	st := bucketApply(BucketState{Level: 90, UpdatedNanos: base}, capacity, refill, window, -50, base)
	if st.Level != capacity {
		t.Errorf("level after an over-refund = %d, want it clamped to %d", st.Level, capacity)
	}

	// A charge past zero is recorded, not discarded: that is the whole point of
	// settling an under-reservation.
	st = bucketApply(BucketState{Level: 10, UpdatedNanos: base}, capacity, refill, window, 60, base)
	if st.Level != -50 {
		t.Errorf("level after an overshoot charge = %d, want -50", st.Level)
	}
}

func TestBucketIgnoresBackwardsClock(t *testing.T) {
	const capacity, refill = 100, 100
	base := int64(1_700_000_000_000_000_000)
	st := BucketState{Level: 30, UpdatedNanos: base}

	// An NTP step backwards must not refund time that did not pass, or the
	// instance with the fastest clock hands out free capacity.
	next := bucketRefill(st, capacity, refill, time.Second, base-int64(time.Minute))
	if next.Level != 30 || next.UpdatedNanos != base {
		t.Errorf("state changed on a backwards clock: %+v", next)
	}
}

func TestMulDivIsExactAndSaturates(t *testing.T) {
	// A MicroCents allowance times a nanosecond window overflows int64; the
	// 128-bit intermediate must still produce the right answer.
	got := mulDiv(1_000_000_000_000, int64(time.Hour), int64(time.Second))
	want := int64(3_600_000_000_000_000)
	if got != want {
		t.Errorf("mulDiv = %d, want %d", got, want)
	}
	if got := mulDiv(math.MaxInt64, math.MaxInt64, 1); got != math.MaxInt64 {
		t.Errorf("mulDiv saturation = %d, want MaxInt64", got)
	}
	if got := mulDiv(5, 0, 3); got != 0 {
		t.Errorf("mulDiv with a zero factor = %d, want 0", got)
	}
}

func TestWindowResetsOnPeriodRollWithoutRollover(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	first := base.Add(time.Hour).UnixNano()
	second := base.Add(25 * time.Hour).UnixNano()

	st, ok, _ := windowAdmit(WindowState{}, 1000, 0, first, false, 800, 0, base.UnixNano())
	if !ok || st.Used != 800 {
		t.Fatalf("first admit: ok=%v used=%d", ok, st.Used)
	}
	if _, ok, retry := windowAdmit(st, 1000, 0, first, false, 800, 0, base.UnixNano()); ok {
		t.Error("admitted 1600 units against a 1000-unit period")
	} else if retry != time.Hour {
		t.Errorf("retryAfter = %v, want the period boundary at 1h", retry)
	}

	// The next period starts clean: a daily budget is a daily ceiling, not an
	// allowance that banks (09 §6.3).
	st2, ok, _ := windowAdmit(st, 1000, 0, second, false, 800, 0, base.Add(25*time.Hour).UnixNano())
	if !ok {
		t.Fatal("the new period did not reset")
	}
	if st2.Carry != 0 {
		t.Errorf("carry = %d with rollover disabled, want 0", st2.Carry)
	}
}

func TestWindowRolloverIsCappedAtOneAllowance(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	p1 := base.Add(time.Hour).UnixNano()
	p2 := base.Add(25 * time.Hour).UnixNano()
	p3 := base.Add(49 * time.Hour).UnixNano()

	// Period 1: nothing spent, so a full allowance is available to carry.
	st := windowRoll(WindowState{Used: 0, ResetNanos: p1}, 1000, 0, p2, true)
	if st.Carry != 1000 {
		t.Fatalf("carry into period 2 = %d, want 1000", st.Carry)
	}
	if got := windowRemaining(st, 1000); got != 2000 {
		t.Errorf("remaining in period 2 = %d, want 2000 (allowance + carry)", got)
	}

	// Period 2 also unspent: the carry must not compound into 3000, or five idle
	// months would fund a six-month spike — the boundary-burst problem recreated
	// at monthly scale.
	st = windowRoll(st, 1000, 0, p3, true)
	if st.Carry != 1000 {
		t.Errorf("carry into period 3 = %d, want it capped at 1000", st.Carry)
	}
}

func TestWindowIgnoresABoundaryThatMovesBackwards(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	later := base.Add(24 * time.Hour).UnixNano()
	earlier := base.Add(time.Hour).UnixNano()

	st := WindowState{Used: 900, ResetNanos: later}
	// A timezone change or clock skew that moves the boundary earlier must not
	// reset a period that has not ended and hand out a second allowance.
	next := windowRoll(st, 1000, 0, earlier, false)
	if next.Used != 900 || next.ResetNanos != later {
		t.Errorf("period reset on a backwards boundary: %+v", next)
	}
}

func TestWindowRefundClampsAtZeroUsed(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	reset := base.Add(time.Hour).UnixNano()
	st := windowApply(WindowState{Used: 100, ResetNanos: reset}, 1000, 0, reset, false, -400)
	if st.Used != 0 {
		t.Errorf("used = %d after an over-refund, want 0", st.Used)
	}
}

func TestMicroCentsRendersWithoutFloats(t *testing.T) {
	tests := []struct {
		in   MicroCents
		want string
	}{
		{0, "0"},
		{100_000_000, "1"},
		{150_000_000, "1.5"},
		{1, "0.00000001"},
		{-250_000_000, "-2.5"},
		{500_000_000_000, "5000"},
	}
	for _, tc := range tests {
		if got := tc.in.String(); got != tc.want {
			t.Errorf("MicroCents(%d).String() = %q, want %q", int64(tc.in), got, tc.want)
		}
	}
}
