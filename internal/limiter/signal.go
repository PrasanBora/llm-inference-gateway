package limiter

import (
	"net/http"
	"strconv"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Response signalling (09 §8, 05 §10).
//
// A limiter that rejects without explaining is, from the caller's side, an
// outage. Two surfaces make enforcement legible: informational headers on every
// response, so a well-behaved client can pace itself and never reach the wall,
// and a normalized error on rejection that says WHICH ceiling bound and whether
// waiting will help.
//
// The rejection is the gateway's own error envelope, never a passed-through
// provider 429 — in most cases no provider was contacted at all, and a predictive
// rejection taken to protect the shared account is a different fact from "the
// vendor throttled you" (09 §8.2).

// Header names.
//
// Two design documents specify overlapping sets and they do not agree: 05 §10
// (the API CONTRACT, and therefore authoritative) splits the rate-limit headers
// per dimension — RateLimit-Limit-Requests, RateLimit-Limit-Tokens — while 09 §8.1
// specifies a single RateLimit-Limit/Remaining pair plus a RateLimit-Dimension
// naming which meter it describes, and adds Budget-Subject.
//
// Both are emitted. The per-dimension set is the contract a client codes
// against; the generic pair plus RateLimit-Dimension and Budget-Subject carry
// information 05 lacks — namely WHICH meter and WHICH subject is nearest its cap,
// which is the actionable part when a request is bound by neither requests nor
// tokens but by a team's monthly spend.
const (
	HeaderLimitRequests     = "RateLimit-Limit-Requests"
	HeaderRemainingRequests = "RateLimit-Remaining-Requests"
	HeaderLimitTokens       = "RateLimit-Limit-Tokens"
	HeaderRemainingTokens   = "RateLimit-Remaining-Tokens"
	HeaderReset             = "RateLimit-Reset"

	HeaderLimit     = "RateLimit-Limit"
	HeaderRemaining = "RateLimit-Remaining"
	HeaderDimension = "RateLimit-Dimension"

	HeaderBudgetLimit     = "Budget-Limit"
	HeaderBudgetRemaining = "Budget-Remaining"
	HeaderBudgetReset     = "Budget-Reset"
	HeaderBudgetSubject   = "Budget-Subject"
)

// SignalEntry pairs a meter's live state with the limit and subject it came from.
//
// The store returns levels keyed only by meter name; the dimension and subject
// live in policy. Zipping them back together here is what lets the headers say
// "you are bound by team:support's monthly cost budget" instead of emitting an
// opaque counter.
type SignalEntry struct {
	Limit   Limit
	Subject Subject
	State   MeterState
}

// Signal is the quota and budget state described to the caller.
type Signal struct {
	// Currency labels the budget figures.
	Currency string

	// Requests and Tokens are the binding meters on those dimensions, when the
	// request touched any.
	Requests *SignalEntry
	Tokens   *SignalEntry

	// Budget is the binding COST meter — the one finance cares about.
	Budget *SignalEntry

	// Binding is the meter nearest exhaustion across every dimension. The headers
	// always describe the binding limit, because that is the one the caller will
	// hit first and therefore the only one worth pacing against (09 §8.1).
	Binding *SignalEntry
}

// BuildSignal selects the binding meters from a request's evaluated limits.
//
// "Nearest exhaustion" is compared as a fraction of allowance, cross-multiplied
// rather than divided: these are integer counters and one of them is money, so
// introducing a float64 ratio to rank them would be the one place a rounding
// error could pick the wrong header to emit.
func BuildSignal(currency string, entries []SignalEntry) Signal {
	sig := Signal{Currency: currency}
	for i := range entries {
		e := entries[i]
		if e.State.Limit <= 0 {
			continue
		}
		switch e.Limit.Dimension {
		case DimRequests:
			sig.Requests = pickTighter(sig.Requests, &entries[i])
		case DimTokens, DimProviderQuota:
			sig.Tokens = pickTighter(sig.Tokens, &entries[i])
		case DimCost:
			sig.Budget = pickTighter(sig.Budget, &entries[i])
		}
		sig.Binding = pickTighter(sig.Binding, &entries[i])
	}
	return sig
}

// pickTighter returns whichever entry has proportionally less headroom left.
func pickTighter(cur, next *SignalEntry) *SignalEntry {
	if cur == nil {
		return next
	}
	if next == nil {
		return cur
	}
	// next tighter than cur  <=>  next.rem/next.lim < cur.rem/cur.lim
	if next.State.Remaining*cur.State.Limit < cur.State.Remaining*next.State.Limit {
		return next
	}
	return cur
}

// Apply writes the quota headers onto a response.
//
// These are emitted on SUCCESSFUL responses too, not only rejections. That is the
// whole cooperative path: a client that can see it is at 80% of its token budget
// can slow down, and a client that only learns its limits by being rejected has no
// choice but to discover them the expensive way.
func (s Signal) Apply(h http.Header) {
	if s.Requests != nil {
		h.Set(HeaderLimitRequests, strconv.FormatInt(s.Requests.State.Limit, 10))
		h.Set(HeaderRemainingRequests, strconv.FormatInt(s.Requests.State.Remaining, 10))
	}
	if s.Tokens != nil {
		h.Set(HeaderLimitTokens, strconv.FormatInt(s.Tokens.State.Limit, 10))
		h.Set(HeaderRemainingTokens, strconv.FormatInt(s.Tokens.State.Remaining, 10))
	}
	if s.Budget != nil {
		cur := s.Currency
		if cur == "" {
			cur = "USD"
		}
		h.Set(HeaderBudgetLimit, cur+" "+MicroCents(s.Budget.State.Limit).String())
		h.Set(HeaderBudgetRemaining, cur+" "+MicroCents(s.Budget.State.Remaining).String())
		h.Set(HeaderBudgetReset, strconv.Itoa(secondsUntil(s.Budget.State.ResetIn)))
		h.Set(HeaderBudgetSubject, s.Budget.Subject.String())
	}
	if s.Binding != nil {
		h.Set(HeaderLimit, strconv.FormatInt(s.Binding.State.Limit, 10))
		h.Set(HeaderRemaining, strconv.FormatInt(s.Binding.State.Remaining, 10))
		h.Set(HeaderDimension, string(s.Binding.Limit.Dimension))
		h.Set(HeaderReset, strconv.Itoa(secondsUntil(s.Binding.State.ResetIn)))
	}
}

// secondsUntil rounds a duration up to whole seconds, because a header saying
// "reset in 0" for a limit that has not reset would invite an immediate retry.
func secondsUntil(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}

// Reject builds the canonical rejection for a binding limit (05 §8.2, 09 §8.2).
//
// # Why two codes for one HTTP status
//
// Both rate_limited and budget_exceeded are 429, and they are nonetheless
// separate codes because the caller's CORRECT ACTION differs, which is 05 §8.3's
// rule for when to distinguish at all:
//
//   - rate_limited is RETRYABLE. The resource refills; the same request succeeds
//     after retry_after_ms, which is computed from the meter's own refill rate and
//     not guessed.
//   - budget_exceeded is NOT retryable. A period cap does not clear with any
//     backoff a client could implement — it clears when a human raises the budget
//     or the billing period rolls, possibly days away. A client that retried this
//     would be generating exactly the retry storm the gateway exists to prevent
//     (Scenario A), so the contract tells it not to.
//
// # How the split is drawn
//
// A CALENDAR-period breach is budget_exceeded; everything else is rate_limited.
// 09 §8.2 also contemplates a "budget_exceeded against a rate window" that would
// be retryable, but 05 §8.2 fixes budget_exceeded as non-retryable and the API
// contract wins: a rate-window breach of a cost meter refills on a timescale a
// client should retry against, so it is reported as rate_limited with the
// computed hint. Emitting a non-retryable code for a condition that clears in
// twelve seconds would make the retryable flag — the one thing callers are told to
// obey — untrue.
func Reject(l Limit, subject Subject, st MeterState, retryAfter time.Duration) *canonical.Error {
	unit := unitFor(l.Dimension)

	if l.Window.IsCalendar() {
		// The reset may be hours or days out. It is stated in the message rather
		// than as retry_after_ms precisely so no client mistakes it for a backoff.
		return canonical.Newf(canonical.CodeBudgetExceeded,
			"%s %s budget exhausted for %s (%d %s per %s); resets in %ds — the budget must be raised, retrying will not help",
			subject.Type, l.Dimension, subject.ID, l.Allowance, unit, l.Window.Period,
			secondsUntil(st.ResetIn))
	}

	msg := canonical.Newf(canonical.CodeRateLimited,
		"%s %s limit exhausted for %s (%d %s per %s); refills in %dms",
		subject.Type, l.Dimension, subject.ID, l.Allowance, unit, l.Window.Interval,
		retryAfter.Milliseconds())
	return msg.WithRetryAfter(retryAfterMS(retryAfter))
}

// RejectUnverifiable builds the rejection taken when a hard ceiling could not be
// checked because the shared store was unavailable (ADR-0013 fail-closed).
//
// # Why this is rate_limited and not budget_exceeded
//
// The code is what callers branch on, and 05 §8.3's rule is to distinguish only
// what changes the caller's action. Here the budget is NOT known to be exceeded —
// the meter could not be read — and the condition clears as soon as the store
// recovers, typically in seconds. The correct client action is therefore "back off
// briefly and retry", which is rate_limited's contract.
//
// Returning budget_exceeded would tell the client to stop and escalate to a human
// over a transient dependency blip: the wrong action, and the more expensive
// mistake of the two. The real cause is not lost — it is in the message, in the
// request's degradations (04 §9), and in Guard's fail-closed counter, which are
// where an operator looks, rather than in a code a client would misread.
func RejectUnverifiable(l Limit, subject Subject, retryAfter time.Duration) *canonical.Error {
	if retryAfter <= 0 {
		retryAfter = time.Second
	}
	return canonical.Newf(canonical.CodeRateLimited,
		"cannot verify the %s %s ceiling for %s while the limiter's shared store is unavailable; "+
			"the request is rejected to protect the ceiling rather than admitted unmetered",
		subject.Type, l.Dimension, subject.ID).
		WithRetryAfter(retryAfterMS(retryAfter))
}

// RejectUnpriced builds the rejection taken when a hard cost ceiling cannot price
// the request at all.
//
// It fails closed for the same reason a store outage does: a ceiling that cannot
// evaluate itself is not being enforced, and quietly skipping it would turn a
// missing price-table entry into an unmetered spend path. Unlike a store outage
// this does NOT clear on its own — a model with no price will still have no price
// on retry — so it is reported as a non-retryable gateway-side fault rather than a
// backoff, which sends the operator to the price table instead of sending the
// client into a retry loop.
func RejectUnpriced(l Limit, subject Subject, model string) *canonical.Error {
	target := model
	if target == "" {
		target = "the requested model"
	}
	return canonical.Newf(canonical.CodeInternal,
		"cannot enforce the %s cost ceiling for %s: no price is available for %s, "+
			"so the request is rejected rather than admitted against an unmetered budget",
		subject.Type, subject.ID, target)
}

// retryAfterMS renders a retry hint, never zero when there is a wait: a hint of
// zero reads as "retry immediately", which is the opposite of the instruction.
func retryAfterMS(d time.Duration) int {
	ms := int(d.Milliseconds())
	if ms <= 0 {
		return 1
	}
	return ms
}

func unitFor(d Dimension) string {
	switch d {
	case DimCost:
		return "micro-cents"
	case DimConcurrency:
		return "concurrent requests"
	case DimRequests:
		return "requests"
	default:
		return "tokens"
	}
}
