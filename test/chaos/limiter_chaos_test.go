package chaos_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
)

// Rungs five and six: the limiter's shared counter store (04 §9.4, ADR-0013).
//
// This is the ladder's genuinely hard rung, and the only one where the design
// takes a SPLIT position: the same store outage must fail OPEN for a rate limit
// and CLOSED for a hard spend ceiling. The reason it is split is that the two
// limits protect different things and the two mistakes are severe in opposite
// directions:
//
//   - Fail-closed on a rate limit is a self-inflicted outage. A component whose
//     entire purpose is preventing outages turns a counter-store blip into a
//     blackout for every principal, including the overwhelming majority nowhere
//     near any limit.
//   - Fail-open on a spend ceiling is an unbounded invoice, incurred precisely
//     when nobody can read the meter. A cap that evaporates the moment the store
//     hiccups is not a cap.
//
// Inverting either half is a defect and inverting both is not a compensating
// pair. The unit tests in internal/limiter prove the posture at the Decision
// boundary; what these prove is that the posture SURVIVES the pipeline — that
// LimiterStage propagates a fail-open admission rather than treating the
// degradation as an error, and that a fail-closed rejection reaches the caller as
// a rejection rather than as a 500.

// rateLimit is a limit that protects contention, so ADR-0013 fails it OPEN.
//
// Hard enforcement on an interval window over the requests dimension:
// Limit.IsSpendCeiling is false for it, and that predicate is the pivot of the
// whole decision.
func rateLimit(allowance int64) limiter.Limit {
	return limiter.Limit{
		Subject:     limiter.Subject{Type: limiter.SubjectTeam, ID: limiter.Wildcard},
		Dimension:   limiter.DimRequests,
		Window:      limiter.LimitWindow{Interval: time.Hour},
		Allowance:   allowance,
		Enforcement: limiter.EnforceHard,
	}
}

// spendCeiling is a limit that protects money, so ADR-0013 fails it CLOSED.
//
// A hard limit on a CALENDAR period qualifies whatever unit it is denominated in
// — "tokens and dollars are the same money one price table apart" — which is why
// this can be expressed in tokens without the harness needing a price table. The
// posture is derived from the limit's character, never declared here, so this test
// exercises the real derivation rather than a FailPosture field it set itself.
func spendCeiling(allowance int64) limiter.Limit {
	return limiter.Limit{
		Subject:     limiter.Subject{Type: limiter.SubjectTeam, ID: limiter.Wildcard},
		Dimension:   limiter.DimTokens,
		Window:      limiter.LimitWindow{Period: limiter.PeriodDaily},
		Allowance:   allowance,
		Enforcement: limiter.EnforceHard,
	}
}

// TestLimiterStoreOutageFailsOpenForARateLimit is the availability half of
// ADR-0013.
//
// Two things must both be true, and the second is the one everybody forgets:
// traffic keeps flowing, AND the degradation is on the record. 04 §9.7 gives this
// rung `degradations` + a metric, not because anyone is paged for it, but because
// the design CHOSE to permit bounded over-admission during an outage and is
// therefore obliged to measure it rather than assume it stayed inside tolerance.
// An unenforced limit nobody counted is indistinguishable from a limit that was
// never configured.
func TestLimiterStoreOutageFailsOpenForARateLimit(t *testing.T) {
	store := newFlakeyLimiterStore()
	h := serve(t, withLimiter(limiter.Policy{Limits: []limiter.Limit{rateLimit(50)}}, store))

	mustServe(t, h.post(t, plainBody), "the baseline request must be admitted")

	store.kill()

	resp := mustServe(t, h.post(t, plainBody),
		"a rate limit whose store is unreachable must FAIL OPEN; rejecting here turns a "+
			"counter-store blip into a total outage (04 §9.4, ADR-0013)")

	if !hasDegradation(resp, limiter.DegradeFailOpen) {
		t.Errorf("gateway.degradations = %v, want one of kind %q — a request admitted "+
			"without shared verification must say so, or the over-admission the design "+
			"deliberately permitted is invisible", degradationKinds(resp), limiter.DegradeFailOpen)
	}
	if stats := h.limiter.Guard().Stats(time.Now()); !stats.OutageActive || stats.FailOpenAdmits == 0 {
		t.Errorf("guard stats = %+v, want an active outage and at least one fail-open "+
			"admission (09 §11)", stats)
	}

	// And it CLEARS. One success is enough by design: requiring a streak would keep
	// the fleet in the tighter degraded caps after the store recovered, extending
	// the store's outage with one of the gateway's own making.
	store.revive()
	after := mustServe(t, h.post(t, plainBody), "the request after recovery must succeed")
	if hasDegradation(after, limiter.DegradeFailOpen) {
		t.Errorf("a request served after the store recovered still reports %q; the rung "+
			"latched, and a rung that does not clear is an outage on a slower clock",
			limiter.DegradeFailOpen)
	}
	if stats := h.limiter.Guard().Stats(time.Now()); stats.OutageActive {
		t.Errorf("the guard still reports an active outage after recovery: %+v", stats)
	}
}

// TestFailOpenStillBoundsTheFleet is the assertion that keeps "fail-open" from
// meaning "admit everything".
//
// ADR-0013's fail-open falls back to a CONSERVATIVE PER-INSTANCE LOCAL BUCKET of
// allowance/expected-instances, so that with the shared store gone the fleet's
// aggregate admission is bounded rather than infinite. Exactness is given up; the
// bound is not. This is the difference between a designed degradation and simply
// removing the limiter, and without this test the previous one would pass on a
// gateway that had done the latter — which under a store outage during an abuse
// spike is how the store outage becomes a spend incident.
func TestFailOpenStillBoundsTheFleet(t *testing.T) {
	// One instance's local share of an allowance of 2 is 2. The third request
	// therefore has nothing left to draw on even though nothing can be verified.
	const allowance = 2

	store := newFlakeyLimiterStore()
	h := serve(t, withLimiter(limiter.Policy{
		Limits:   []limiter.Limit{rateLimit(allowance)},
		Degraded: limiter.EscalationPolicy{ExpectedInstances: 1},
	}, store))

	store.kill()

	for i := 0; i < allowance; i++ {
		mustServe(t, h.post(t, plainBody),
			"the degraded local bucket must still admit up to its own share")
	}

	r := h.post(t, plainBody)
	if r.status != http.StatusTooManyRequests {
		t.Fatalf("status = %d after exhausting the degraded local bucket, want 429 — "+
			"fail-open fell back to no limit at all, so a store outage during an abuse "+
			"spike is unbounded spend (ADR-0013)", r.status)
	}
	if r.err == nil || r.err.Code != canonical.CodeRateLimited {
		t.Errorf("error = %v, want rate_limited", r.err)
	}

	if stats := h.limiter.Guard().Stats(time.Now()); stats.FailOpenRejects == 0 {
		t.Errorf("guard stats = %+v, want at least one local-bucket rejection — that "+
			"counter is the evidence fail-open is still bounding the fleet (09 §11)", stats)
	}
}

// TestLimiterStoreOutageFailsClosedForASpendCeiling is the correctness half of
// ADR-0013, and it is the one the ladder is willing to trade availability for.
//
// The trade is deliberate and narrow: availability for THAT principal, against the
// one guarantee whose violation is irreversible. Money spent cannot be un-spent,
// and a ceiling honored only while the store is up is a ceiling that fails exactly
// when it matters — during the incident, under the load, with nobody watching the
// meter.
//
// Note what is NOT asserted: the rejection carries no gateway metadata block,
// because 05 §8's error envelope deliberately has none. The per-request record
// therefore is not caller-visible on a rejection, and the observable an operator
// gets is the guard's own counter — which is why 09 §11 requires it to exist.
func TestLimiterStoreOutageFailsClosedForASpendCeiling(t *testing.T) {
	store := newFlakeyLimiterStore()
	h := serve(t, withLimiter(limiter.Policy{
		Limits: []limiter.Limit{spendCeiling(1_000_000)},
	}, store))

	mustServe(t, h.post(t, plainBody), "the baseline request must be admitted")
	before := h.calls()

	store.kill()

	r := h.post(t, plainBody)
	if r.status == http.StatusOK {
		t.Fatalf("a request against an UNVERIFIABLE hard spend ceiling was admitted; " +
			"a cap that evaporates when the store hiccups is not a cap (04 §9.4, ADR-0013)")
	}
	if r.status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (%s)", r.status, errText(r))
	}

	// rate_limited rather than budget_exceeded, and the distinction is the caller's
	// correct action: the budget is not KNOWN to be exceeded — the meter could not
	// be read — and the condition clears when the store recovers. Telling the
	// client to stop and escalate to a human would be wrong about a condition that
	// resolves in seconds.
	if r.err == nil || r.err.Code != canonical.CodeRateLimited {
		t.Errorf("code = %v, want rate_limited: the ceiling is unverifiable, not breached", r.err)
	}
	if !r.err.Retryable || r.err.RetryAfterMS <= 0 {
		t.Errorf("retryable=%v retry_after_ms=%d; an unverifiable ceiling clears on its "+
			"own and the caller must be told to back off rather than guess",
			r.err.Retryable, r.err.RetryAfterMS)
	}

	// Rejection has to be CHEAPER than admission, or the fail-closed posture would
	// still be paying the provider for the traffic it refused.
	if got := h.calls(); got != before {
		t.Errorf("a fail-closed rejection made %d provider calls; the whole point of "+
			"rejecting is that the spend does not happen", got-before)
	}
	if stats := h.limiter.Guard().Stats(time.Now()); stats.FailClosedRejects == 0 {
		t.Errorf("guard stats = %+v, want at least one fail-closed rejection — this is "+
			"the number an operator weighs against the spend it saved (09 §11)", stats)
	}

	store.revive()
	mustServe(t, h.post(t, plainBody),
		"the ceiling becomes verifiable again when the store returns, and traffic must resume")
}

// TestOneUnverifiableCeilingOutranksEveryFailOpenLimit is the SPLIT itself,
// asserted in the only configuration where it can go wrong.
//
// Both postures are live on one request: a rate limit that would admit and a spend
// ceiling that would reject, against the same dead store. The design resolves it
// asymmetrically and the asymmetry is the whole content of ADR-0013 — a single
// fail-closed ceiling rejects the request outright, whatever the fail-open limits
// would have allowed.
//
// The failure this catches is the plausible implementation: evaluate the limits in
// order and take the first posture that resolves. That reads as reasonable, passes
// both single-posture tests above, and quietly turns every spend cap into a
// suggestion the moment a principal also has an ordinary rate limit — which every
// principal does. "Most of your limits are fine" must never become "so we spent
// the money".
func TestOneUnverifiableCeilingOutranksEveryFailOpenLimit(t *testing.T) {
	store := newFlakeyLimiterStore()
	h := serve(t, withLimiter(limiter.Policy{
		// Generous rate allowance on purpose: with the store up, nothing here binds,
		// so any rejection below is attributable to the outage rather than to a
		// limit the requests actually exceeded.
		Limits:   []limiter.Limit{rateLimit(1_000), spendCeiling(1_000_000)},
		Degraded: limiter.EscalationPolicy{ExpectedInstances: 1},
	}, store))

	mustServe(t, h.post(t, plainBody), "with the store up, neither limit binds")

	store.kill()

	r := h.post(t, plainBody)
	if r.status == http.StatusOK {
		t.Fatalf("a request was admitted under a dead store while an unverifiable SPEND "+
			"CEILING applied to it; the fail-open rate limit outranked the fail-closed "+
			"ceiling, which inverts ADR-0013's split (degradations were %v)",
			func() []string {
				if r.response == nil {
					return nil
				}
				return degradationKinds(r.response)
			}())
	}
	if r.status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (%s)", r.status, errText(r))
	}

	stats := h.limiter.Guard().Stats(time.Now())
	if stats.FailClosedRejects == 0 {
		t.Errorf("guard stats = %+v: the rejection did not come from the fail-closed "+
			"ceiling, so this test proved something other than the split", stats)
	}

	// The fail-open pass must not have run at all. It comes SECOND by design —
	// "pass one runs to completion before any fail-open admission is considered" —
	// and a fail-open admission recorded alongside a fail-closed rejection would
	// mean the two passes interleaved, which is how a ceiling gets checked after
	// the request it was supposed to stop has already been let through.
	if stats.FailOpenAdmits > 0 {
		t.Errorf("guard stats = %+v: a fail-open admission was recorded on a request the "+
			"ceiling rejected; the two passes must be ordered, not interleaved", stats)
	}
}
