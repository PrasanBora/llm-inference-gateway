package limiter

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// These are the tests for ADR-0013, and they assert BOTH directions of the split
// because the split is not symmetric and either inversion is a severe defect:
// fail-open on a spend ceiling is an unbounded invoice, fail-closed on a rate limit
// is a self-inflicted blackout. A suite that only checked one direction would pass
// against code that had them backwards.

// perKeyRateLimit is a rate/fairness limit: it protects contention, which is
// recoverable, so it must FAIL OPEN.
func perKeyRateLimit(allowance int64) Limit {
	return Limit{
		Subject:     Subject{Type: SubjectAPIKey, ID: Wildcard},
		Dimension:   DimRequests,
		Window:      LimitWindow{Interval: time.Second},
		Allowance:   allowance,
		Enforcement: EnforceHard,
	}
}

// monthlySpendCap is a hard spend ceiling: it protects money, which is
// irreversible, so it must FAIL CLOSED.
func monthlySpendCap(allowance int64) Limit {
	return Limit{
		Subject:     Subject{Type: SubjectTeam, ID: Wildcard},
		Dimension:   DimCost,
		Window:      LimitWindow{Period: PeriodMonthly},
		Allowance:   allowance,
		Enforcement: EnforceHard,
	}
}

func newOutageLimiter(t *testing.T, p Policy) (*Limiter, *testClock, *outageStore) {
	t.Helper()
	clock := newClock()
	store := &outageStore{Store: NewMemoryStore()}
	l, err := New(p, Options{Store: store, Now: clock.Now, Pricer: flatPricer{perToken: 100}})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return l, clock, store
}

// TestStoreOutageFailsOpenForRateLimits is direction one of ADR-0013.
//
// A rate-limit store outage causing a total outage is a self-inflicted incident
// worse than brief over-admission, so traffic keeps flowing — and the fact that
// enforcement was degraded is recorded rather than silent.
func TestStoreOutageFailsOpenForRateLimits(t *testing.T) {
	l, _, store := newOutageLimiter(t, Policy{
		Limits:   []Limit{perKeyRateLimit(100)},
		Degraded: EscalationPolicy{ExpectedInstances: 1},
	})
	store.setDown(true)

	dec := l.Reserve(context.Background(), req("r1", 100, 400))
	if !dec.Admitted {
		t.Fatalf("a RATE limit failed CLOSED on a store outage, turning a dependency blip into "+
			"a customer-facing outage: %v", dec.Err)
	}
	if !hasDegradation(dec.Degradations, DegradeFailOpen) {
		t.Errorf("no %s degradation recorded; a window of degraded enforcement must be "+
			"observable after the fact (ADR-0013): %v", DegradeFailOpen, dec.Degradations)
	}
	if got := l.Guard().Stats(time.Now()).FailOpenAdmits; got != 1 {
		t.Errorf("FailOpenAdmits = %d, want 1", got)
	}
}

// TestStoreOutageFailsClosedForHardSpendCeiling is direction two of ADR-0013.
//
// A cap that evaporates the moment the store hiccups is not a cap: honoring it only
// when the store is up defeats it exactly when it matters, and money spent cannot
// be un-spent.
func TestStoreOutageFailsClosedForHardSpendCeiling(t *testing.T) {
	l, _, store := newOutageLimiter(t, Policy{
		Limits:   []Limit{monthlySpendCap(1_000_000)},
		Degraded: EscalationPolicy{ExpectedInstances: 1},
	})
	store.setDown(true)

	dec := l.Reserve(context.Background(), req("r1", 100, 400))
	if dec.Admitted {
		t.Fatal("a HARD SPEND CEILING failed OPEN on a store outage: the gateway admitted " +
			"unmetered spend precisely while blind to the meter (ADR-0013)")
	}
	if dec.Err == nil {
		t.Fatal("rejected with no error")
	}
	if !hasDegradation(dec.Degradations, DegradeFailClosed) {
		t.Errorf("no %s degradation recorded; a deliberate availability trade must be visible "+
			"or it looks like an unexplained outage: %v", DegradeFailClosed, dec.Degradations)
	}
	if got := l.Guard().Stats(time.Now()).FailClosedRejects; got != 1 {
		t.Errorf("FailClosedRejects = %d, want 1", got)
	}
	// The condition clears when the store recovers, so the client should back off
	// and retry rather than escalate to a human over a transient blip.
	if !dec.Err.Retryable || dec.Err.RetryAfterMS <= 0 {
		t.Errorf("fail-closed rejection is retryable=%v retry_after_ms=%d; the store outage "+
			"clears on its own, so the caller must be told to retry",
			dec.Err.Retryable, dec.Err.RetryAfterMS)
	}
}

// TestFailClosedCeilingOutranksFailOpenRateLimit: when both classes apply, the
// ceiling wins. "Most of your limits are fine" must not become "so we spent the
// money" — and the result must not depend on which limit the resolver happens to
// visit first.
func TestFailClosedCeilingOutranksFailOpenRateLimit(t *testing.T) {
	orders := map[string][]Limit{
		"ceiling first": {monthlySpendCap(1_000_000), perKeyRateLimit(100)},
		"ceiling last":  {perKeyRateLimit(100), monthlySpendCap(1_000_000)},
	}
	for name, limits := range orders {
		t.Run(name, func(t *testing.T) {
			l, _, store := newOutageLimiter(t, Policy{
				Limits:   limits,
				Degraded: EscalationPolicy{ExpectedInstances: 1},
			})
			store.setDown(true)

			dec := l.Reserve(context.Background(), req("r1", 100, 400))
			if dec.Admitted {
				t.Fatal("admitted despite an unverifiable hard spend ceiling on the lineage")
			}
			if !hasDegradation(dec.Degradations, DegradeFailClosed) {
				t.Errorf("degradations = %v, want a fail-closed record", dec.Degradations)
			}
		})
	}
}

// TestFailOpenIsNotUnlimited is the assertion that keeps "fail-open" honest
// (09 §7): it means "fall back to an uncoordinated conservative local limit", not
// "admit everything". With the shared store gone the fleet's aggregate admission
// must still be bounded.
func TestFailOpenIsNotUnlimited(t *testing.T) {
	// 100 requests/second shared, 50 instances expected → 2 per instance.
	l, _, store := newOutageLimiter(t, Policy{
		Limits:   []Limit{perKeyRateLimit(100)},
		Degraded: EscalationPolicy{ExpectedInstances: 50},
	})
	store.setDown(true)
	ctx := context.Background()

	admitted := 0
	var lastErr *canonical.Error
	var localReject bool
	for i := 0; i < 10; i++ {
		dec := l.Reserve(ctx, req(fmt.Sprintf("r%d", i), 10, 10))
		if dec.Admitted {
			admitted++
			continue
		}
		lastErr = dec.Err
		if hasDegradation(dec.Degradations, DegradeLocalReject) {
			localReject = true
		}
	}

	if admitted != 2 {
		t.Errorf("admitted %d of 10 requests under the degraded local bucket, want 2 "+
			"(100 allowance / 50 expected instances)", admitted)
	}
	if !localReject {
		t.Errorf("no %s degradation recorded; the local bucket's rejections are the evidence "+
			"that fail-open still bounds the fleet", DegradeLocalReject)
	}
	if lastErr == nil || lastErr.Code != canonical.CodeRateLimited {
		t.Errorf("local rejection code = %v, want %q", lastErr, canonical.CodeRateLimited)
	}
}

// TestSustainedOutageEscalatesToFailClosed covers the third row of 09 §7's table: a
// momentary blip is different from a store that has been dark for minutes, and the
// longer the blindness lasts the more the spend risk dominates the availability
// benefit.
func TestSustainedOutageEscalatesToFailClosed(t *testing.T) {
	l, clock, store := newOutageLimiter(t, Policy{
		Limits: []Limit{perKeyRateLimit(1000)},
		Degraded: EscalationPolicy{
			ExpectedInstances: 1,
			TightenAfter:      10 * time.Second,
			FailClosedAfter:   time.Minute,
		},
	})
	store.setDown(true)
	ctx := context.Background()

	// A blip: the rate limit fails open.
	if dec := l.Reserve(ctx, req("r1", 10, 10)); !dec.Admitted {
		t.Fatalf("a brief outage should fail open: %v", dec.Err)
	}

	// A sustained outage: the same limit now rejects.
	clock.Advance(2 * time.Minute)
	dec := l.Reserve(ctx, req("r2", 10, 10))
	if dec.Admitted {
		t.Fatal("still admitting after two minutes of blindness; the escalation ladder never fired")
	}
	if !hasDegradation(dec.Degradations, DegradeFailClosed) {
		t.Errorf("degradations = %v, want a fail-closed record after escalation", dec.Degradations)
	}
}

// TestStoreRecoveryClearsDegradedMode: one success leaves degraded mode. Requiring
// a streak would keep the fleet in tighter local caps after the store recovered —
// converting a store outage into a longer, limiter-caused one.
func TestStoreRecoveryClearsDegradedMode(t *testing.T) {
	l, clock, store := newOutageLimiter(t, Policy{
		Limits:   []Limit{perKeyRateLimit(100)},
		Degraded: EscalationPolicy{ExpectedInstances: 50},
	})
	ctx := context.Background()

	store.setDown(true)
	l.Reserve(ctx, req("r1", 10, 10))
	if !l.Guard().Stats(clock.Now()).OutageActive {
		t.Fatal("the outage clock did not start")
	}

	store.setDown(false)
	dec := l.Reserve(ctx, req("r2", 10, 10))
	if !dec.Admitted {
		t.Fatalf("rejected after recovery: %v", dec.Err)
	}
	if l.Guard().Stats(clock.Now()).OutageActive {
		t.Error("still in degraded mode after a successful store operation")
	}
	if len(dec.Degradations) != 0 {
		t.Errorf("degradations recorded on a healthy request: %v", dec.Degradations)
	}
}

// TestSettleDuringOutageIsDeferredToTheSweep: a lost settle must not fail the
// request (the tokens were already generated) and must not leak forever. It is
// left for the TTL sweep, which bounds the depression to one TTL (09 §3.5).
func TestSettleDuringOutageIsDeferredToTheSweep(t *testing.T) {
	l, _, store := newOutageLimiter(t, Policy{
		Limits:   []Limit{tokenRateLimit(1000, EnforceHard)},
		Degraded: EscalationPolicy{ExpectedInstances: 1},
	})
	ctx := context.Background()

	dec := l.Reserve(ctx, req("r1", 100, 400))
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}

	store.setDown(true)
	out, err := l.Settle(ctx, dec.Reservation, Usage{InputTokens: 100, OutputTokens: 10})
	if err != nil {
		t.Fatalf("settle returned an error instead of deferring: %v", err)
	}
	if !out.Deferred {
		t.Error("settlement was not marked deferred; a lost settle must be left for the sweep")
	}
	if !hasDegradation(out.Degradations, DegradeSettleLost) {
		t.Errorf("no %s degradation recorded: %v", DegradeSettleLost, out.Degradations)
	}
}

// TestAccrualDuringOutageDoesNotKillTheStream: a lost accrual is an under-count the
// final settle corrects, not a reason to abort a stream whose tokens are already
// paid for.
func TestAccrualDuringOutageDoesNotKillTheStream(t *testing.T) {
	l, _, store := newOutageLimiter(t, Policy{
		Limits:   []Limit{tokenRateLimit(1000, EnforceHard)},
		Degraded: EscalationPolicy{ExpectedInstances: 1},
	})
	ctx := context.Background()

	dec := l.Reserve(ctx, req("r1", 100, 400))
	store.setDown(true)

	out, err := l.Accrue(ctx, dec.Reservation, Usage{OutputTokens: 20})
	if err != nil {
		t.Fatalf("accrue: %v", err)
	}
	if !out.Live {
		t.Error("the stream was declared dead over a store blip")
	}
	if len(out.ExceededHard) != 0 {
		t.Errorf("a store outage was reported as a ceiling breach: %v", out.ExceededHard)
	}
}

// TestPostureIsDerivedFromTheLimitsCharacter is the unit test of the pivot. Each row
// is a claim about which failure the limit is protecting against.
func TestPostureIsDerivedFromTheLimitsCharacter(t *testing.T) {
	guard := NewGuard(EscalationPolicy{ExpectedInstances: 1})

	tests := []struct {
		name string
		l    Limit
		want FailPosture
		why  string
	}{
		{
			name: "hard monthly cost cap",
			l:    Limit{Dimension: DimCost, Window: LimitWindow{Period: PeriodMonthly}, Enforcement: EnforceHard},
			want: FailClosed,
			why:  "money spent cannot be un-spent",
		},
		{
			name: "hard cost rate limit",
			l:    Limit{Dimension: DimCost, Window: LimitWindow{Interval: time.Minute}, Enforcement: EnforceHard},
			want: FailClosed,
			why:  "a cost ceiling is money whatever its window",
		},
		{
			name: "hard daily TOKEN budget",
			l:    Limit{Dimension: DimTokens, Window: LimitWindow{Period: PeriodDaily}, Enforcement: EnforceHard},
			want: FailClosed,
			why:  "a calendar ceiling is a spend cap denominated in tokens",
		},
		{
			name: "hard provider-quota guard",
			l:    Limit{Dimension: DimProviderQuota, Window: LimitWindow{Interval: time.Minute}, Enforcement: EnforceHard},
			want: FailClosed,
			why:  "breaching the vendor quota 429s every tenant on the account",
		},
		{
			name: "hard per-key request rate",
			l:    Limit{Dimension: DimRequests, Window: LimitWindow{Interval: time.Second}, Enforcement: EnforceHard},
			want: FailOpen,
			why:  "contention is recoverable; a blackout is not",
		},
		{
			name: "hard token RATE smoother",
			l:    Limit{Dimension: DimTokens, Window: LimitWindow{Interval: time.Minute}, Enforcement: EnforceHard},
			want: FailOpen,
			why:  "a per-minute smoother shapes traffic, it does not cap spend",
		},
		{
			name: "concurrency limit",
			l:    Limit{Dimension: DimConcurrency, Enforcement: EnforceHard},
			want: FailOpen,
			why:  "head-of-line blocking is recoverable",
		},
		{
			name: "soft monthly cost threshold",
			l:    Limit{Dimension: DimCost, Window: LimitWindow{Period: PeriodMonthly}, Enforcement: EnforceSoft},
			want: FailOpen,
			why:  "a warning threshold is not a ceiling",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := guard.Posture(tc.l, 0); got != tc.want {
				t.Errorf("Posture = %q, want %q — %s", got, tc.want, tc.why)
			}
		})
	}
}

func TestExplicitPostureOverridesTheDefault(t *testing.T) {
	guard := NewGuard(EscalationPolicy{ExpectedInstances: 1, FailClosedAfter: time.Minute})

	// An operator may choose availability over spend-safety for a given product.
	open := Limit{Dimension: DimCost, Window: LimitWindow{Period: PeriodMonthly},
		Enforcement: EnforceHard, FailPosture: FailOpen}
	if got := guard.Posture(open, 0); got != FailOpen {
		t.Errorf("Posture = %q, want the explicit %q", got, FailOpen)
	}
	// But "prefer availability" is a statement about blips, not about a store that
	// has been dark for minutes while spend continues unmetered.
	if got := guard.Posture(open, 2*time.Minute); got != FailClosed {
		t.Errorf("Posture after a sustained outage = %q, want %q", got, FailClosed)
	}

	// Escalation never runs the other way.
	closed := Limit{Dimension: DimRequests, Window: LimitWindow{Interval: time.Second},
		Enforcement: EnforceHard, FailPosture: FailClosed}
	if got := guard.Posture(closed, 0); got != FailClosed {
		t.Errorf("Posture = %q, want the explicit %q", got, FailClosed)
	}
}

// TestLocalCapTightensWithOutageDuration checks the middle rung of the ladder.
func TestLocalCapTightensWithOutageDuration(t *testing.T) {
	guard := NewGuard(EscalationPolicy{ExpectedInstances: 2, TightenAfter: time.Minute, TightenFactor: 2})
	limit := perKeyRateLimit(100)
	now := time.Unix(1_700_000_000, 0)

	// 100/2 instances = 50 per instance.
	if capacity, _, _ := guard.localShape(limit, 0); capacity != 50 {
		t.Errorf("local capacity during a blip = %d, want 50", capacity)
	}
	// Tightened: 100/(2*2) = 25.
	if capacity, _, _ := guard.localShape(limit, 2*time.Minute); capacity != 25 {
		t.Errorf("local capacity after TightenAfter = %d, want 25", capacity)
	}

	// Tightening must clamp an already-full local bucket rather than reissuing one.
	if ok, _ := guard.AdmitLocal(limit, "k", 40, now, 0); !ok {
		t.Fatal("40 units rejected against a 50-unit local cap")
	}
	if ok, _ := guard.AdmitLocal(limit, "k", 20, now, 2*time.Minute); ok {
		t.Error("tightening handed out a fresh full bucket instead of clamping the level")
	}
}

// TestIsStoreOutageClassification keeps bugs out of the degradation ladder. A
// posture taken over a programming fault hides the fault behind a plausible metric.
func TestIsStoreOutageClassification(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"cancelled request", context.Canceled, false},
		{"wrapped cancellation", fmt.Errorf("admit: %w", context.Canceled), false},
		{"duplicate reservation id", fmt.Errorf("x: %w", ErrDuplicateReservation), false},
		{"store unavailable", ErrStoreUnavailable, true},
		{"deadline exceeded", context.DeadlineExceeded, true},
		{"unknown error", errors.New("connection reset by peer"), true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsStoreOutage(tc.err); got != tc.want {
				t.Errorf("IsStoreOutage(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestNonOutageStoreErrorIsNotADegradation: a bug must surface as an internal error,
// not as a posture decision.
func TestNonOutageStoreErrorIsNotADegradation(t *testing.T) {
	clock := newClock()
	store := &faultyStore{Store: NewMemoryStore()}
	l, err := New(Policy{Limits: []Limit{perKeyRateLimit(100)}}, Options{Store: store, Now: clock.Now})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	dec := l.Reserve(context.Background(), req("r1", 10, 10))
	if dec.Admitted {
		t.Fatal("admitted on a programming fault")
	}
	if dec.Err.Code != canonical.CodeInternal {
		t.Errorf("code = %q, want %q", dec.Err.Code, canonical.CodeInternal)
	}
	if len(dec.Degradations) != 0 {
		t.Errorf("a bug was recorded as a degradation: %v", dec.Degradations)
	}
	if l.Guard().Stats(clock.Now()).OutageActive {
		t.Error("a bug started the outage clock")
	}
}

// faultyStore returns an error that is explicitly NOT an outage.
type faultyStore struct{ Store }

func (s *faultyStore) Admit(context.Context, AdmitOp) (AdmitResult, error) {
	return AdmitResult{}, fmt.Errorf("%w: bad meter spec", ErrDuplicateReservation)
}
