package reliability

import (
	"context"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// TestDecisionTable pins every row of 11 §4.1 in one place.
//
// The table is the highest-leverage thing to freeze in a test, because each row is
// a claim about spending money: the difference between a row that fails over and one
// that does not is whether the gateway pays a second provider to reproduce an answer
// it already has.
func TestDecisionTable(t *testing.T) {
	cases := []struct {
		code     canonical.Code
		retry    bool
		failover bool
	}{
		{canonical.CodeProviderUnavailable, true, true},
		{canonical.CodeTimeout, true, true},
		{canonical.CodeRateLimited, false, true},
		{canonical.CodeBudgetExceeded, false, true},
		{canonical.CodeInvalidRequest, false, false},
		{canonical.CodeCapabilityUnsupported, false, false},
		{canonical.CodeContentFiltered, false, false},
		{canonical.CodeUnauthenticated, false, false},
		{canonical.CodePermissionDenied, false, false},
		{canonical.CodeInternal, false, false},
	}
	for _, tc := range cases {
		t.Run(string(tc.code), func(t *testing.T) {
			a := decide(canonical.Newf(tc.code, "x"))
			if a.RetrySameTarget != tc.retry {
				t.Errorf("retry same target = %v, want %v", a.RetrySameTarget, tc.retry)
			}
			if a.FailOver != tc.failover {
				t.Errorf("fail over = %v, want %v", a.FailOver, tc.failover)
			}
		})
	}
}

// TestRetryabilityComesFromTheTaxonomy asserts the decision table can only narrow
// canonical.Error.Retryable, never widen it. A future taxonomy change that marks a
// class non-retryable must take effect here without editing this package.
func TestRetryabilityComesFromTheTaxonomy(t *testing.T) {
	e := canonical.Newf(canonical.CodeProviderUnavailable, "x")
	if !decide(e).RetrySameTarget {
		t.Fatal("a retryable class must be retryable here")
	}
	e.Retryable = false
	if decide(e).RetrySameTarget {
		t.Fatal("clearing Retryable must disable retry regardless of the table's row")
	}
}

func TestMalformedRequestIsNeverFailedOver(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock).
		fail("a", canonical.Newf(canonical.CodeInvalidRequest, "the provider rejected the request as invalid"))

	b := NewBreaker(BreakerConfig{}, WithClock(clock.Now))
	e := NewExecutor(testConfig(), b, WithExecutorClock(clock.Now))
	plan := e.NewPlan(context.Background(), "test", candidates("a", "b"))

	res, err := e.Do(context.Background(), plan, script.fn())

	mustCode(t, err, canonical.CodeInvalidRequest)
	if got := script.count("a"); got != 1 {
		t.Errorf("candidate a upstream calls = %d, want 1: a 400 must not be retried", got)
	}
	if got := script.count("b"); got != 0 {
		t.Errorf("candidate b upstream calls = %d, want 0: a 400 must not be failed over — "+
			"every candidate returns the same answer and the spend is pure waste", got)
	}
	if len(res.Attempts) != 1 {
		t.Errorf("attempts = %d, want 1", len(res.Attempts))
	}
	if res.Stop != StopNotFailoverable {
		t.Errorf("stop = %q, want %q", res.Stop, StopNotFailoverable)
	}
	// 12 §3.2: a caller's malformed request is not evidence about provider health.
	if got := b.State(Key{Provider: "a", Model: "m"}); got != StateClosed {
		t.Errorf("breaker state = %s, want closed: a 400 must not count against the provider", got)
	}
}

func TestContentFilterIsNotSafetyShopped(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock).
		fail("a", canonical.Newf(canonical.CodeContentFiltered, "refused"))

	e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{}, WithClock(clock.Now)),
		WithExecutorClock(clock.Now))
	_, err := e.Do(context.Background(), e.NewPlan(context.Background(), "test", candidates("a", "b")), script.fn())

	mustCode(t, err, canonical.CodeContentFiltered)
	if script.count("b") != 0 {
		t.Fatal("a refusal is a decision, not a failure: failing it over is safety-shopping")
	}
}

func TestSingleProviderOutageIsSurvivedTransparently(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock).
		fail("a", canonical.Newf(canonical.CodeProviderUnavailable, "down"))

	e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{}, WithClock(clock.Now)),
		WithExecutorClock(clock.Now))
	res, err := e.Do(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), script.fn())
	if err != nil {
		t.Fatalf("expected transparent survival, got %v", err)
	}
	if res.Response == nil || res.Served == nil || res.Served.Provider != "b" {
		t.Fatalf("served = %+v, want candidate b", res.Served)
	}
	// One retry against a, then failover: the retry budget is per candidate and the
	// attempt budget is per request.
	if got := script.count("a"); got != 2 {
		t.Errorf("candidate a calls = %d, want 2 (initial + one bounded retry)", got)
	}
	if got := script.count("b"); got != 1 {
		t.Errorf("candidate b calls = %d, want 1", got)
	}
	if len(res.Attempts) != 3 {
		t.Fatalf("attempts recorded = %d, want 3", len(res.Attempts))
	}
	if res.Attempts[2].Outcome != "success" {
		t.Errorf("last attempt outcome = %q, want success", res.Attempts[2].Outcome)
	}
}

func TestTotalAttemptBudgetCapsTheWalk(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock).
		fail("a", canonical.Newf(canonical.CodeProviderUnavailable, "down")).
		fail("b", canonical.Newf(canonical.CodeProviderUnavailable, "down")).
		fail("c", canonical.Newf(canonical.CodeProviderUnavailable, "down")).
		fail("d", canonical.Newf(canonical.CodeProviderUnavailable, "down"))

	e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{
		// Disable tripping so this test measures the attempt budget alone.
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1 << 20,
	}, WithClock(clock.Now)), WithExecutorClock(clock.Now))

	res, err := e.Do(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b", "c", "d")), script.fn())

	mustCode(t, err, canonical.CodeProviderUnavailable)
	if got := script.total(); got != 3 {
		t.Fatalf("upstream calls = %d, want exactly the total attempt budget of 3 "+
			"regardless of the four candidates on the list", got)
	}
	if res.Stop != StopAttemptBudget {
		t.Errorf("stop = %q, want %q", res.Stop, StopAttemptBudget)
	}
}

// TestDeadlineBoundsTheWholeWalk is the ADR-0012 property: failover must never
// turn a short timeout into a long one by trying candidates serially.
func TestDeadlineBoundsTheWholeWalk(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock).
		fail("a", canonical.Newf(canonical.CodeProviderUnavailable, "down")).
		fail("b", canonical.Newf(canonical.CodeProviderUnavailable, "down")).
		fail("c", canonical.Newf(canonical.CodeProviderUnavailable, "down")).
		// Each attempt burns a large share of the budget, as a slow provider would.
		slow("a", 400*time.Millisecond).
		slow("b", 400*time.Millisecond).
		slow("c", 400*time.Millisecond)

	cfg := testConfig()
	tier := cfg.Tiers["test"]
	tier.Retry.MaxAttempts = 1
	tier.Budget.MaxAttempts = 10
	tier.Budget.MinViable = 250 * time.Millisecond
	tier.Budget.RequestTimeout = time.Second
	cfg.Tiers["test"] = tier

	e := NewExecutor(cfg, NewBreaker(BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1 << 20,
	}, WithClock(clock.Now)), WithExecutorClock(clock.Now))

	start := clock.Now()
	res, err := e.Do(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b", "c")), script.fn())

	mustCode(t, err, canonical.CodeTimeout)
	if elapsed := clock.Now().Sub(start); elapsed > time.Second {
		t.Fatalf("walk consumed %s of a 1s deadline: the deadline must bound the whole "+
			"request across every candidate", elapsed)
	}
	// The third candidate is never started: 200ms remained against a MinViable of
	// 250ms. ADR-0012's rejected Alternative B would have started it anyway, spent
	// the input tokens, and cancelled it mid-flight for a result nobody could use.
	if got := script.total(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2: an attempt that cannot finish must not start", got)
	}
	if res.Stop != StopNoViableBudget {
		t.Errorf("stop = %q, want %q", res.Stop, StopNoViableBudget)
	}
}

func TestAllCandidatesOpenFailsFastWithRetryGuidance(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock)

	b := NewBreaker(BreakerConfig{ResetTimeout: 30 * time.Second}, WithClock(clock.Now))
	b.Force(Key{Provider: "a", Model: "m"}, StateOpen, time.Minute)
	b.Force(Key{Provider: "b", Model: "m"}, StateOpen, time.Minute)

	e := NewExecutor(testConfig(), b, WithExecutorClock(clock.Now))
	res, err := e.Do(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), script.fn())

	ce := mustCode(t, err, canonical.CodeProviderUnavailable)
	if script.total() != 0 {
		t.Fatal("12 §9: when every candidate is open the gateway sends no request at all")
	}
	if res.Skipped != 2 {
		t.Errorf("skipped = %d, want 2", res.Skipped)
	}
	if res.Stop != StopAllOpen {
		t.Errorf("stop = %q, want %q", res.Stop, StopAllOpen)
	}
	if ce.RetryAfterMS <= 0 {
		t.Error("the all-open error must carry retry guidance so the caller backs off " +
			"rather than becoming the retry storm the gateway prevents upstream")
	}
}

// TestUnanimousRateLimitSurfacesTheActionableClass pins 11 §13's preference for the
// most informative normalized class over a generic 503.
func TestUnanimousRateLimitSurfacesTheActionableClass(t *testing.T) {
	clock := newTestClock()
	limited := canonical.Newf(canonical.CodeRateLimited, "throttled").WithRetryAfter(20)
	script := newScriptedCall(clock).fail("a", limited).fail("b", limited)

	e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1 << 20,
	}, WithClock(clock.Now)), WithExecutorClock(clock.Now))

	_, err := e.Do(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), script.fn())

	ce := mustCode(t, err, canonical.CodeRateLimited)
	if ce.RetryAfterMS != 20 {
		t.Errorf("retry after = %dms, want the provider's own 20ms", ce.RetryAfterMS)
	}
	// 11 §4.2: with no other provider left, the one legal move is to honor the
	// provider's own Retry-After — so the last candidate is retried, and only it.
	if got := script.count("a"); got != 1 {
		t.Errorf("saturated first candidate calls = %d, want 1", got)
	}
	if got := script.count("b"); got != 2 {
		t.Errorf("last candidate calls = %d, want 2 (one honoring Retry-After)", got)
	}
	if ce.ProviderContext == nil || len(ce.ProviderContext.Attempts) == 0 {
		t.Error("11 §13: the clean failure must carry the trail of what was tried")
	}
}

// TestRateLimitDoesNotRetryTheSaturatedTargetWhenAnotherExists is the 11 §4.2 rule:
// retrying a saturated target sooner just deepens the saturation.
func TestRateLimitDoesNotRetryTheSaturatedTargetWhenAnotherExists(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock).
		fail("a", canonical.Newf(canonical.CodeRateLimited, "throttled").WithRetryAfter(5))

	e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{}, WithClock(clock.Now)),
		WithExecutorClock(clock.Now))
	if _, err := e.Do(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), script.fn()); err != nil {
		t.Fatalf("expected failover to the unsaturated candidate, got %v", err)
	}
	if got := script.count("a"); got != 1 {
		t.Errorf("saturated target calls = %d, want 1", got)
	}
	if got := script.count("b"); got != 1 {
		t.Errorf("fresh target calls = %d, want 1", got)
	}
}

func TestBudgetExceededOnlyFailsOverToACheaperCandidate(t *testing.T) {
	clock := newTestClock()
	over := canonical.Newf(canonical.CodeBudgetExceeded, "budget spent")

	t.Run("pricier candidate ahead", func(t *testing.T) {
		script := newScriptedCall(clock).fail("a", over)
		e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{}, WithClock(clock.Now)),
			WithExecutorClock(clock.Now))
		plan := e.NewPlan(context.Background(), "test", []Candidate{
			{Provider: "a", Model: "m", CostRank: 1},
			{Provider: "b", Model: "m", CostRank: 5},
		})
		_, err := e.Do(context.Background(), plan, script.fn())
		mustCode(t, err, canonical.CodeBudgetExceeded)
		if script.count("b") != 0 {
			t.Fatal("failing a budget error over to a pricier provider converts budget " +
				"protection into a budget overrun")
		}
	})

	t.Run("cheaper candidate ahead", func(t *testing.T) {
		script := newScriptedCall(clock).fail("a", over)
		e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{}, WithClock(clock.Now)),
			WithExecutorClock(clock.Now))
		plan := e.NewPlan(context.Background(), "test", []Candidate{
			{Provider: "a", Model: "m", CostRank: 5},
			{Provider: "b", Model: "m", CostRank: 2},
		})
		if _, err := e.Do(context.Background(), plan, script.fn()); err != nil {
			t.Fatalf("a cheaper eligible candidate is a legal failover target: %v", err)
		}
	})

	t.Run("unknown price is not cheaper", func(t *testing.T) {
		script := newScriptedCall(clock).fail("a", over)
		e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{}, WithClock(clock.Now)),
			WithExecutorClock(clock.Now))
		plan := e.NewPlan(context.Background(), "test", []Candidate{
			{Provider: "a", Model: "m", CostRank: 5},
			{Provider: "b", Model: "m"},
		})
		if _, err := e.Do(context.Background(), plan, script.fn()); err == nil {
			t.Fatal("an unpriced candidate is unknown, not cheaper")
		}
	})
}

// TestLateTimeoutPrefersAFreshTarget pins the 11 §5.2 refinement.
func TestLateTimeoutPrefersAFreshTarget(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock).
		fail("a", canonical.Newf(canonical.CodeTimeout, "timed out")).
		slow("a", 1900*time.Millisecond) // 95% of the 2s per-attempt budget

	e := NewExecutor(testConfig(), NewBreaker(BreakerConfig{}, WithClock(clock.Now)),
		WithExecutorClock(clock.Now))
	if _, err := e.Do(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), script.fn()); err != nil {
		t.Fatalf("expected failover after a late timeout, got %v", err)
	}
	if got := script.count("a"); got != 1 {
		t.Errorf("calls to the timed-out target = %d, want 1: a timeout that fired at the "+
			"end of its budget is weak evidence that a second try will beat the clock", got)
	}
}

// TestAttemptsAreReportedToTheBreakerExactlyOnce guards 11 §3 contract 1. Double
// reporting is how a provider gets tripped open by this layer's own bookkeeping.
func TestAttemptsAreReportedToTheBreakerExactlyOnce(t *testing.T) {
	clock := newTestClock()
	script := newScriptedCall(clock).fail("a", canonical.Newf(canonical.CodeProviderUnavailable, "down"))

	var reports int
	b := NewBreaker(BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1 << 20,
	}, WithClock(clock.Now))
	e := NewExecutor(testConfig(), b, WithExecutorClock(clock.Now), WithHooks(Hooks{
		OnAttempt: func(ev AttemptEvent) {
			if ev.Outcome != "skipped" {
				reports++
			}
		},
	}))
	_, _ = e.Do(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a")), script.fn())

	if reports != script.total() {
		t.Fatalf("attempt events = %d, upstream calls = %d: one network attempt is one report",
			reports, script.total())
	}
}

func TestCancelledRequestIsNotProviderEvidence(t *testing.T) {
	clock := newTestClock()
	ctx, cancel := context.WithCancel(context.Background())

	b := NewBreaker(BreakerConfig{ConsecutiveThreshold: 1}, WithClock(clock.Now))
	e := NewExecutor(testConfig(), b, WithExecutorClock(clock.Now))

	call := func(callCtx context.Context, _ provider.Target) (*canonical.Response, error) {
		cancel()
		return nil, canonical.Wrap(canonical.CodeInternal, callCtx.Err(), "request was cancelled")
	}
	_, err := e.Do(ctx, e.NewPlan(ctx, "test", candidates("a")), call)
	if err == nil {
		t.Fatal("expected an error for a cancelled request")
	}
	if got := b.State(Key{Provider: "a", Model: "m"}); got != StateClosed {
		t.Fatalf("breaker state = %s, want closed: a client disconnect says nothing about "+
			"the provider, and during an incident disconnects are exactly what you get", got)
	}
}
