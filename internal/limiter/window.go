package limiter

import "time"

// Fixed window — the primitive for calendar budgets (09 §4.2, §6.3).
//
// # Why a window here and a bucket everywhere else
//
// The fixed window's one fatal flaw is the boundary burst: a caller can spend a
// full allowance in the last instant of one window and another full allowance in
// the first instant of the next, achieving 2× the intended rate across the
// boundary. That flaw is disqualifying for a per-second rate limit and
// IRRELEVANT for a monthly spend cap — there is no meaningful sense in which
// bursting across a month boundary defeats a monthly budget, because the budget
// genuinely resets then.
//
// So the window is chosen here precisely because its weakness does not apply,
// and because its semantics are the ones finance actually means: "$X per
// calendar month" is a fixed window, not a continuously refilling bucket. A
// bucket approximating a monthly budget would let spend creep back mid-month at
// a trickle, which is not what anyone signed off on.
//
// # Why the calendar math is not in here
//
// This code never asks what a month is. The limiter computes the current
// period's end instant in Go, where timezones, month lengths, and DST are
// handled by the standard library, and passes that instant down. The window
// detects a roll by comparing the instant it was given against the one it
// recorded. That keeps calendar knowledge out of the shared store's Lua script,
// which has no business owning it.

// WindowState is a fixed window's persisted state.
type WindowState struct {
	// Used is the amount consumed in the current period.
	Used int64

	// ResetNanos identifies the current period by the instant it ends. It is
	// both the period's identity and its reset time, which is what lets a roll be
	// detected with one comparison.
	ResetNanos int64

	// Carry is allowance banked from the previous period when rollover is
	// enabled.
	Carry int64
}

// windowRoll advances a window to the period ending at resetNanos, applying
// rollover policy if the period changed.
//
// Rollover is capped at one allowance, so a period can never hold more than 2×.
// Uncapped banking is exactly the boundary-burst problem re-created at monthly
// scale — a team idle for five months could spend six months of budget in one —
// which is why 09 §6.3 makes no-rollover the default and why enabling it still
// gets a ceiling.
func windowRoll(st WindowState, allowance, rolloverCap, resetNanos int64, rollover bool) WindowState {
	if st.ResetNanos == resetNanos {
		return st
	}
	if st.ResetNanos == 0 {
		// First touch in this period: a fresh window starts unused, so a subject
		// is not charged for periods it existed through but never used.
		return WindowState{Used: 0, ResetNanos: resetNanos, Carry: 0}
	}
	if resetNanos < st.ResetNanos {
		// The incoming period ends BEFORE the recorded one. That means clock skew
		// or a policy timezone change moved the boundary backwards; honoring it
		// would reset a period that has not ended and hand out a second
		// allowance. Keep the recorded period.
		return st
	}
	if !rollover {
		return WindowState{Used: 0, ResetNanos: resetNanos, Carry: 0}
	}
	unused := allowance + st.Carry - st.Used
	if unused < 0 {
		unused = 0
	}
	if rolloverCap <= 0 {
		rolloverCap = allowance
	}
	if unused > rolloverCap {
		unused = rolloverCap
	}
	return WindowState{Used: 0, ResetNanos: resetNanos, Carry: unused}
}

// windowAdmit is the atomic admit for a calendar budget: roll if the period
// changed, then compare-and-increment.
//
// minLevel is the headroom this caller may not consume, the same
// capacity-reservation floor the bucket honors (09 §9.1).
//
// retryAfter is the time until the PERIOD resets, which may be hours or days.
// That figure is what makes the response contract able to distinguish a
// retryable rate limit from a budget wall the client must stop hammering
// (09 §8.2) — see signal.go.
func windowAdmit(st WindowState, allowance, rolloverCap, resetNanos int64, rollover bool, cost, minLevel, nowNanos int64) (WindowState, bool, time.Duration) {
	next := windowRoll(st, allowance, rolloverCap, resetNanos, rollover)
	available := allowance + next.Carry - next.Used
	if available >= cost+minLevel {
		next.Used += cost
		return next, true, 0
	}
	retry := next.ResetNanos - nowNanos
	if retry < 0 {
		retry = 0
	}
	return next, false, time.Duration(retry)
}

// windowApply charges (delta > 0) or refunds (delta < 0) a settled amount.
//
// Used is clamped at zero on refund for the same reason the bucket clamps at
// capacity: a refund must return unused reservation, never mint allowance the
// operator did not grant. Overshoot in the other direction is left uncorrected —
// Used may exceed allowance when the actual came in above the estimate — because
// recording the true overage honestly is the point of settling at all
// (09 §3.1).
func windowApply(st WindowState, allowance, rolloverCap, resetNanos int64, rollover bool, delta int64) WindowState {
	next := windowRoll(st, allowance, rolloverCap, resetNanos, rollover)
	next.Used += delta
	if next.Used < 0 {
		next.Used = 0
	}
	return next
}

// windowRemaining reports the allowance left in the current period.
func windowRemaining(st WindowState, allowance int64) int64 {
	rem := allowance + st.Carry - st.Used
	if rem < 0 {
		return 0
	}
	return rem
}
