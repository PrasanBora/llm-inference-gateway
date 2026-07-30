package limiter

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// --- test fixtures -----------------------------------------------------------

// testClock makes the reserve/settle protocol testable without sleeping. Time is
// the hard part of this protocol — refill, period rolls, reservation TTLs, outage
// escalation — so it is injected rather than observed.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *testClock {
	return &testClock{t: time.Date(2026, 3, 15, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// flatPricer stands in for internal/cost: a per-token price, in MicroCents.
type flatPricer struct {
	perToken MicroCents
	unpriced bool
}

func (p flatPricer) EstimateCost(_ string, in, out int) (MicroCents, bool) {
	if p.unpriced {
		return 0, false
	}
	return MicroCents(int64(in+out) * int64(p.perToken)), true
}

// outageStore makes the shared store fail on demand, which is the only way to test
// the ADR-0013 postures.
type outageStore struct {
	Store
	mu   sync.Mutex
	down bool
}

func (s *outageStore) setDown(down bool) {
	s.mu.Lock()
	s.down = down
	s.mu.Unlock()
}

func (s *outageStore) failing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.down
}

func (s *outageStore) Admit(ctx context.Context, op AdmitOp) (AdmitResult, error) {
	if s.failing() {
		return AdmitResult{}, ErrStoreUnavailable
	}
	return s.Store.Admit(ctx, op)
}

func (s *outageStore) Accrue(ctx context.Context, op AccrueOp) (AccrueResult, error) {
	if s.failing() {
		return AccrueResult{}, ErrStoreUnavailable
	}
	return s.Store.Accrue(ctx, op)
}

func (s *outageStore) Settle(ctx context.Context, op SettleOp) (SettleResult, error) {
	if s.failing() {
		return SettleResult{}, ErrStoreUnavailable
	}
	return s.Store.Settle(ctx, op)
}

func (s *outageStore) Peek(ctx context.Context, now time.Time, specs []MeterSpec) ([]MeterState, error) {
	if s.failing() {
		return nil, ErrStoreUnavailable
	}
	return s.Store.Peek(ctx, now, specs)
}

func testPrincipal() auth.Principal {
	return auth.Principal{Team: "support", Product: "chatbot", Environment: "prod", KeyID: "key-1"}
}

// newTestLimiter wires a limiter over an in-process store and a frozen clock.
func newTestLimiter(t *testing.T, p Policy, opts ...func(*Options)) (*Limiter, *testClock, *MemoryStore) {
	t.Helper()
	clock := newClock()
	store := NewMemoryStore()
	o := Options{Store: store, Now: clock.Now, Pricer: flatPricer{perToken: 100}}
	for _, fn := range opts {
		fn(&o)
	}
	l, err := New(p, o)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return l, clock, store
}

// tokenRateLimit is the workhorse fixture: a per-key token-rate meter.
func tokenRateLimit(allowance int64, enforcement Enforcement) Limit {
	return Limit{
		Subject:     Subject{Type: SubjectAPIKey, ID: Wildcard},
		Dimension:   DimTokens,
		Window:      LimitWindow{Interval: time.Minute},
		Allowance:   allowance,
		Enforcement: enforcement,
	}
}

func req(id string, input, maxTokens int) Request {
	return Request{
		RequestID:      id,
		Principal:      testPrincipal(),
		EstInputTokens: input,
		MaxTokens:      maxTokens,
		ModelHint:      "chat-default",
	}
}

func tokensRemaining(t *testing.T, l *Limiter, r Request) int64 {
	t.Helper()
	sig, err := l.Peek(context.Background(), r)
	if err != nil {
		t.Fatalf("peek: %v", err)
	}
	if sig.Tokens == nil {
		t.Fatal("no token meter in the signal")
	}
	return sig.Tokens.State.Remaining
}

// --- reserve / settle --------------------------------------------------------

// TestReserveHoldsTheWorstCaseEstimate covers 09 §3.3's bias rule: a HARD limit
// reserves the caller-declared max_tokens, which is often a large over-estimate but
// never an under-estimate.
func TestReserveHoldsTheWorstCaseEstimate(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(1000, EnforceHard)}})
	ctx := context.Background()

	r := req("r1", 100, 400)
	dec := l.Reserve(ctx, r)
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}
	if got := dec.Reservation.Estimate.Tokens; got != 500 {
		t.Errorf("reserved %d tokens, want 500 (100 input + 400 max output)", got)
	}
	if got := tokensRemaining(t, l, r); got != 500 {
		t.Errorf("remaining = %d, want 500", got)
	}
}

// TestSoftLimitReservesTypicalNotWorstCase is the other half of the asymmetry:
// a smoothing limit reserves tightly, because a spurious rejection of a legitimate
// interactive request is the worse outcome there.
func TestSoftLimitReservesTypicalNotWorstCase(t *testing.T) {
	soft := tokenRateLimit(100_000, EnforceSoft)
	l, _, _ := newTestLimiter(t, Policy{
		Limits:   []Limit{soft},
		Estimate: EstimatePolicy{TypicalOutputTokens: 50},
	})

	dec := l.Reserve(context.Background(), req("r1", 100, 4000))
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}
	if got := dec.Reservation.Estimate.Tokens; got != 150 {
		t.Errorf("reserved %d tokens, want 150 (100 input + 50 typical output)", got)
	}
}

// TestSettleRefundsTheUnusedReservation is the end-to-end over-reservation path:
// reserve generously, discover the truth, hand back the difference.
func TestSettleRefundsTheUnusedReservation(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(1000, EnforceHard)}})
	ctx := context.Background()
	r := req("r1", 100, 400)

	dec := l.Reserve(ctx, r)
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}

	out, err := l.Settle(ctx, dec.Reservation, Usage{InputTokens: 100, OutputTokens: 50})
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if !out.Settled {
		t.Fatal("settle reported the reservation absent")
	}
	if got := tokensRemaining(t, l, r); got != 850 {
		t.Errorf("remaining = %d, want 850 (1000 − 150 actually consumed)", got)
	}
	if out.TokenEstimateError != -350 {
		t.Errorf("TokenEstimateError = %d, want -350 (150 actual − 500 estimate)", out.TokenEstimateError)
	}
}

// TestSettleIsIdempotentAtTheLimiter checks that the exactly-once invariant is
// enforced without even a round-trip on the second call.
func TestSettleIsIdempotentAtTheLimiter(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(1000, EnforceHard)}})
	ctx := context.Background()
	r := req("r1", 100, 400)

	dec := l.Reserve(ctx, r)
	if _, err := l.Settle(ctx, dec.Reservation, Usage{InputTokens: 100, OutputTokens: 50}); err != nil {
		t.Fatalf("first settle: %v", err)
	}
	out, err := l.Settle(ctx, dec.Reservation, Usage{InputTokens: 100, OutputTokens: 50})
	if err != nil {
		t.Fatalf("second settle: %v", err)
	}
	if out.Settled {
		t.Error("the second settle reported success; exactly-once is broken")
	}
	if got := tokensRemaining(t, l, r); got != 850 {
		t.Errorf("remaining = %d, want 850; a double settle moved the counter", got)
	}
}

// --- streaming: per-chunk accrual and cancellation ---------------------------

// TestCancelledStreamRefundsUngeneratedKeepsGenerated is the Scenario D
// requirement in one assertion (10 §5, §6.1): a cancelled stream must not be
// billed for tokens never generated, but MUST still be charged for what was.
func TestCancelledStreamRefundsUngeneratedKeepsGenerated(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(1000, EnforceHard)}})
	ctx := context.Background()
	r := req("stream-1", 100, 400)
	r.Stream = true

	dec := l.Reserve(ctx, r)
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}
	// 500 tokens are held: 100 input + 400 estimated output.
	if got := tokensRemaining(t, l, r); got != 500 {
		t.Fatalf("remaining after reserve = %d, want 500", got)
	}

	// The stream opens and generates the input echo plus three chunks of 20.
	if _, err := l.Accrue(ctx, dec.Reservation, Usage{InputTokens: 100}); err != nil {
		t.Fatalf("accrue input: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := l.Accrue(ctx, dec.Reservation, Usage{OutputTokens: 20}); err != nil {
			t.Fatalf("accrue chunk %d: %v", i, err)
		}
	}

	// The client disconnects. 160 tokens were generated; 340 were not.
	out, err := l.Cancel(ctx, dec.Reservation)
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !out.Settled {
		t.Fatal("cancel did not settle the reservation")
	}
	if got := tokensRemaining(t, l, r); got != 840 {
		t.Errorf("remaining = %d, want 840: the 160 generated tokens stay charged and the 340 "+
			"un-generated tokens are refunded", got)
	}

	// And the generated tokens really were kept — the meter is not back to full.
	if tokensRemaining(t, l, r) == 1000 {
		t.Error("the whole reservation was refunded; a cancelled stream must still pay for what it generated")
	}
}

// TestCancelWithNothingGeneratedRefundsInFull is the other end of cancellation: a
// stream aborted before the first token owes nothing.
func TestCancelWithNothingGeneratedRefundsInFull(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(1000, EnforceHard)}})
	ctx := context.Background()
	r := req("stream-2", 100, 400)

	dec := l.Reserve(ctx, r)
	if _, err := l.Cancel(ctx, dec.Reservation); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if got := tokensRemaining(t, l, r); got != 1000 {
		t.Errorf("remaining = %d, want the full 1000 back", got)
	}
}

// TestMidStreamAccrualSignalsHardCeilingBreach covers the streaming teeth of
// 10 §6.1: when a running total crosses a hard ceiling mid-stream, the limiter must
// say so, so the caller can cancel upstream instead of paying to the end.
func TestMidStreamAccrualSignalsHardCeilingBreach(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(300, EnforceHard)}})
	ctx := context.Background()
	r := req("stream-3", 10, 100)

	dec := l.Reserve(ctx, r)
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}

	// The stream badly overruns its 110-token estimate.
	out, err := l.Accrue(ctx, dec.Reservation, Usage{OutputTokens: 500})
	if err != nil {
		t.Fatalf("accrue: %v", err)
	}
	if !out.Live {
		t.Fatal("the reservation went missing mid-stream")
	}
	if len(out.ExceededHard) == 0 {
		t.Error("no hard ceiling reported as exceeded; the caller has no signal to cancel upstream")
	}
}

// TestSoftCeilingBreachMidStreamDoesNotDemandCancellation: a soft threshold warns.
// Cancelling a stream over a warning would make "soft" indistinguishable from
// "hard".
func TestSoftCeilingBreachMidStreamDoesNotDemandCancellation(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(300, EnforceSoft)}})
	ctx := context.Background()

	dec := l.Reserve(context.Background(), req("stream-4", 10, 100))
	out, err := l.Accrue(ctx, dec.Reservation, Usage{OutputTokens: 500})
	if err != nil {
		t.Fatalf("accrue: %v", err)
	}
	if len(out.ExceededHard) != 0 {
		t.Errorf("a soft threshold demanded cancellation: %v", out.ExceededHard)
	}
	if len(out.ExceededSoft) == 0 {
		t.Error("a soft breach was not reported at all; the overage must still be visible")
	}
}

// --- hierarchy --------------------------------------------------------------

// TestHierarchicalBudgetExhaustionAtAnyLevelRejects covers 09 §6.1: a request must
// fit within EVERY budget on its path to the root, and the level that binds is
// named so the caller knows which ceiling they hit.
func TestHierarchicalBudgetExhaustionAtAnyLevelRejects(t *testing.T) {
	tokens := func(sub Subject, allowance int64) Limit {
		return Limit{
			Subject:     sub,
			Dimension:   DimTokens,
			Window:      LimitWindow{Interval: time.Minute},
			Allowance:   allowance,
			Enforcement: EnforceHard,
		}
	}

	tests := []struct {
		name        string
		limits      []Limit
		wantSubject string
	}{
		{
			name: "the leaf key binds",
			limits: []Limit{
				tokens(Subject{Type: SubjectGlobal, ID: "global"}, 1_000_000),
				tokens(Subject{Type: SubjectTeam, ID: "support"}, 10_000),
				tokens(Subject{Type: SubjectAPIKey, ID: "key-1"}, 100),
			},
			wantSubject: "key-1",
		},
		{
			name: "the middle of the hierarchy binds",
			limits: []Limit{
				tokens(Subject{Type: SubjectGlobal, ID: "global"}, 1_000_000),
				tokens(Subject{Type: SubjectTeam, ID: "support"}, 100),
				tokens(Subject{Type: SubjectAPIKey, ID: "key-1"}, 1_000_000),
			},
			wantSubject: "support",
		},
		{
			name: "the global backstop binds",
			limits: []Limit{
				tokens(Subject{Type: SubjectGlobal, ID: "global"}, 100),
				tokens(Subject{Type: SubjectTeam, ID: "support"}, 1_000_000),
				tokens(Subject{Type: SubjectAPIKey, ID: "key-1"}, 1_000_000),
			},
			wantSubject: "global",
		},
		{
			name: "an environment above the team binds",
			limits: []Limit{
				tokens(Subject{Type: SubjectEnvironment, ID: "prod"}, 100),
				tokens(Subject{Type: SubjectAPIKey, ID: "key-1"}, 1_000_000),
			},
			wantSubject: "prod",
		},
		{
			name: "a product above the team binds",
			limits: []Limit{
				tokens(Subject{Type: SubjectProduct, ID: "chatbot"}, 100),
				tokens(Subject{Type: SubjectAPIKey, ID: "key-1"}, 1_000_000),
			},
			wantSubject: "chatbot",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			l, _, _ := newTestLimiter(t, Policy{Limits: tc.limits})
			ctx := context.Background()

			// 150 tokens per request against a 100-token ceiling somewhere on the path.
			dec := l.Reserve(ctx, req("r1", 50, 100))
			if dec.Admitted {
				t.Fatal("admitted a request that exceeds a ceiling on its lineage")
			}
			if dec.Err == nil {
				t.Fatal("rejected with no error")
			}
			if !strings.Contains(dec.Err.Message, tc.wantSubject) {
				t.Errorf("rejection message %q does not name the binding subject %q",
					dec.Err.Message, tc.wantSubject)
			}
		})
	}
}

// TestExplicitLimitOverridesWildcardTemplate: a subject that negotiated its own
// ceiling gets that ceiling, not the org default stacked on top of it.
func TestExplicitLimitOverridesWildcardTemplate(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{
		tokenRateLimit(100, EnforceHard),
		{
			Subject:     Subject{Type: SubjectAPIKey, ID: "key-1"},
			Dimension:   DimTokens,
			Window:      LimitWindow{Interval: time.Minute},
			Allowance:   10_000,
			Enforcement: EnforceHard,
		},
	}})

	r := req("r1", 100, 400)
	dec := l.Reserve(context.Background(), r)
	if !dec.Admitted {
		t.Fatalf("the explicit 10k ceiling was not honored: %v", dec.Err)
	}
	if got := tokensRemaining(t, l, r); got != 9500 {
		t.Errorf("remaining = %d, want 9500; the wildcard default was applied instead of the override", got)
	}
}

// TestWildcardTemplateGivesEachSubjectItsOwnMeter guards against the inverted
// footgun: a wildcard limit must NOT create one counter that every key contends on.
func TestWildcardTemplateGivesEachSubjectItsOwnMeter(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(200, EnforceHard)}})
	ctx := context.Background()

	first := req("a", 50, 100)
	if dec := l.Reserve(ctx, first); !dec.Admitted {
		t.Fatalf("first key rejected: %v", dec.Err)
	}

	second := req("b", 50, 100)
	second.Principal.KeyID = "key-2"
	dec := l.Reserve(ctx, second)
	if !dec.Admitted {
		t.Fatal("a second key was throttled by the first key's consumption; the wildcard " +
			"template collapsed into one shared meter")
	}
}

// --- error taxonomy ---------------------------------------------------------

// TestRateLimitedAndBudgetExceededDifferInRetryability is the contract assertion
// of 05 §8.2: both are 429, and they are separate codes because the caller's
// correct action differs — back off and retry, versus stop and raise the budget.
func TestRateLimitedAndBudgetExceededDifferInRetryability(t *testing.T) {
	ctx := context.Background()

	t.Run("rate window is retryable with a computed hint", func(t *testing.T) {
		l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(100, EnforceHard)}})
		dec := l.Reserve(ctx, req("r1", 100, 400))
		if dec.Admitted {
			t.Fatal("admitted past the ceiling")
		}
		if dec.Err.Code != canonical.CodeRateLimited {
			t.Errorf("code = %q, want %q", dec.Err.Code, canonical.CodeRateLimited)
		}
		if !dec.Err.Retryable {
			t.Error("a rate limit must be retryable: the resource refills")
		}
		if dec.Err.RetryAfterMS <= 0 {
			t.Error("a retryable rejection must carry retry_after_ms, computed from the refill rate")
		}
		if dec.Err.Status != 429 {
			t.Errorf("status = %d, want 429", dec.Err.Status)
		}
	})

	t.Run("calendar budget is not retryable", func(t *testing.T) {
		l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{{
			Subject:     Subject{Type: SubjectTeam, ID: Wildcard},
			Dimension:   DimCost,
			Window:      LimitWindow{Period: PeriodMonthly},
			Allowance:   1000,
			Enforcement: EnforceHard,
		}}})
		dec := l.Reserve(ctx, req("r1", 100, 400))
		if dec.Admitted {
			t.Fatal("admitted past the monthly budget")
		}
		if dec.Err.Code != canonical.CodeBudgetExceeded {
			t.Errorf("code = %q, want %q", dec.Err.Code, canonical.CodeBudgetExceeded)
		}
		if dec.Err.Retryable {
			t.Error("a period budget must NOT be retryable: no backoff a client can implement " +
				"clears it, and retrying it is the retry storm the gateway exists to prevent")
		}
		if dec.Err.RetryAfterMS != 0 {
			t.Errorf("retry_after_ms = %d on a non-retryable budget rejection, want 0",
				dec.Err.RetryAfterMS)
		}
		if dec.Err.Status != 429 {
			t.Errorf("status = %d, want 429 so standard client machinery still engages", dec.Err.Status)
		}
	})
}

// --- enforcement actions ----------------------------------------------------

// TestDegradeActionAdmitsWithACostTierCeiling covers 09 §6.4's graceful path: a
// budget at its cap can serve the request more cheaply instead of 429ing a customer.
func TestDegradeActionAdmitsWithACostTierCeiling(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{{
		Subject:     Subject{Type: SubjectProduct, ID: Wildcard},
		Dimension:   DimTokens,
		Window:      LimitWindow{Interval: time.Minute},
		Allowance:   100,
		Enforcement: EnforceHard,
		OnExceed:    ActionDegrade,
		DegradeTier: "economy",
	}}})

	dec := l.Reserve(context.Background(), req("r1", 100, 400))
	if !dec.Admitted {
		t.Fatalf("degrade rejected the request instead of admitting it cheaply: %v", dec.Err)
	}
	if dec.Degrade == nil {
		t.Fatal("no degrade directive; routing has nothing to honor")
	}
	if dec.Degrade.CostTier != "economy" {
		t.Errorf("cost tier = %q, want economy", dec.Degrade.CostTier)
	}
}

// TestQueueActionReportsTheWait: for a latency-tolerant workload the limit becomes
// backpressure rather than a rejection, so the limiter reports how long a wait
// would take.
func TestQueueActionReportsTheWait(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{{
		Subject:     Subject{Type: SubjectAPIKey, ID: Wildcard},
		Dimension:   DimTokens,
		Window:      LimitWindow{Interval: time.Minute},
		Allowance:   100,
		Enforcement: EnforceHard,
		OnExceed:    ActionQueue,
	}}})

	dec := l.Reserve(context.Background(), req("r1", 100, 400))
	if dec.Admitted {
		t.Fatal("queue is not admission; the caller must wait")
	}
	if dec.QueueFor <= 0 {
		t.Error("no queue duration reported; a latency-tolerant caller cannot absorb the limit")
	}
}

// TestNearLimitWarningFiresBeforeTheWall covers 09 §6.2's soft threshold under a
// hard ceiling: operators and tenants get runway before the wall.
func TestNearLimitWarningFiresBeforeTheWall(t *testing.T) {
	limit := tokenRateLimit(1000, EnforceHard)
	limit.SoftAtBP = 8_000 // warn at 80%
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{limit}})
	ctx := context.Background()

	// 500 of 1000 reserved: under the threshold.
	dec := l.Reserve(ctx, req("r1", 100, 400))
	if len(dec.NearLimit) != 0 {
		t.Errorf("warned at 50%% utilization: %v", dec.NearLimit)
	}
	// Another 500 takes it to 100%, past the 80% warning.
	dec = l.Reserve(ctx, req("r2", 100, 400))
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}
	if len(dec.NearLimit) == 0 {
		t.Error("no near-limit warning at 100% of a meter with an 80% soft threshold")
	}
}

// --- concurrency dimension --------------------------------------------------

func TestConcurrencyLimitHoldsSlotsUntilSettle(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{{
		Subject:     Subject{Type: SubjectAPIKey, ID: Wildcard},
		Dimension:   DimConcurrency,
		Allowance:   2,
		Enforcement: EnforceHard,
	}}})
	ctx := context.Background()

	first := l.Reserve(ctx, req("c1", 10, 10))
	second := l.Reserve(ctx, req("c2", 10, 10))
	if !first.Admitted || !second.Admitted {
		t.Fatal("the first two concurrent requests were rejected")
	}
	third := l.Reserve(ctx, req("c3", 10, 10))
	if third.Admitted {
		t.Fatal("admitted a third in-flight request against a 2-slot concurrency limit")
	}

	if _, err := l.Settle(ctx, first.Reservation, Usage{OutputTokens: 5}); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if again := l.Reserve(ctx, req("c4", 10, 10)); !again.Admitted {
		t.Error("the finished request's slot was not released")
	}
}

// --- cost dimension ---------------------------------------------------------

func TestCostBudgetIsMeteredInMicroCents(t *testing.T) {
	// 200 tokens at 100 MicroCents each = 20,000 MicroCents reserved.
	l, _, _ := newTestLimiter(t, Policy{
		Limits: []Limit{{
			Subject:     Subject{Type: SubjectTeam, ID: Wildcard},
			Dimension:   DimCost,
			Window:      LimitWindow{Period: PeriodDaily},
			Allowance:   50_000,
			Enforcement: EnforceHard,
		}},
		Currency: "USD",
	})
	ctx := context.Background()

	dec := l.Reserve(ctx, req("r1", 100, 100))
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}
	if got := dec.Reservation.Estimate.Cost; got != 20_000 {
		t.Errorf("reserved %d MicroCents, want 20000", int64(got))
	}

	// Settle at the authoritative cost from internal/cost, not the estimate.
	actual := MicroCents(3_000)
	out, err := l.Settle(ctx, dec.Reservation, Usage{InputTokens: 100, OutputTokens: 20, Cost: &actual})
	if err != nil {
		t.Fatalf("settle: %v", err)
	}
	if !out.Settled {
		t.Fatal("settle reported the reservation absent")
	}

	sig, err := l.Peek(ctx, req("r2", 0, 0))
	if err != nil {
		t.Fatalf("peek: %v", err)
	}
	if sig.Budget == nil {
		t.Fatal("no budget meter in the signal")
	}
	if sig.Budget.State.Remaining != 47_000 {
		t.Errorf("remaining budget = %d MicroCents, want 47000", sig.Budget.State.Remaining)
	}
}

// TestUnpricedHardCostCeilingFailsClosed: a ceiling that cannot evaluate itself is
// not being enforced, so it rejects rather than admitting against an unmetered
// budget.
func TestUnpricedHardCostCeilingFailsClosed(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{{
		Subject:     Subject{Type: SubjectTeam, ID: Wildcard},
		Dimension:   DimCost,
		Window:      LimitWindow{Period: PeriodMonthly},
		Allowance:   1_000_000,
		Enforcement: EnforceHard,
	}}}, func(o *Options) { o.Pricer = flatPricer{unpriced: true} })

	dec := l.Reserve(context.Background(), req("r1", 100, 100))
	if dec.Admitted {
		t.Fatal("admitted against a hard cost ceiling that could not be priced")
	}
	if !hasDegradation(dec.Degradations, DegradeUnpriced) {
		t.Errorf("no %s degradation recorded: %v", DegradeUnpriced, dec.Degradations)
	}
}

// TestUnpricedSoftCostLimitIsSkipped: the same blindness on a WARNING threshold
// must not black out traffic.
func TestUnpricedSoftCostLimitIsSkipped(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{{
		Subject:     Subject{Type: SubjectTeam, ID: Wildcard},
		Dimension:   DimCost,
		Window:      LimitWindow{Interval: time.Minute},
		Allowance:   1_000_000,
		Enforcement: EnforceSoft,
	}}}, func(o *Options) { o.Pricer = flatPricer{unpriced: true} })

	dec := l.Reserve(context.Background(), req("r1", 100, 100))
	if !dec.Admitted {
		t.Fatalf("an unpriced SOFT limit rejected the request: %v", dec.Err)
	}
	if !hasDegradation(dec.Degradations, DegradeUnpriced) {
		t.Error("the skipped limit was not recorded as a degradation")
	}
}

// --- calendar budgets -------------------------------------------------------

func TestDailyBudgetResetsAtTheCalendarBoundary(t *testing.T) {
	l, clock, _ := newTestLimiter(t, Policy{Limits: []Limit{{
		Subject:     Subject{Type: SubjectTeam, ID: Wildcard},
		Dimension:   DimTokens,
		Window:      LimitWindow{Period: PeriodDaily},
		Allowance:   500,
		Enforcement: EnforceHard,
	}}})
	ctx := context.Background()

	if dec := l.Reserve(ctx, req("r1", 100, 300)); !dec.Admitted {
		t.Fatalf("first request rejected: %v", dec.Err)
	}
	if dec := l.Reserve(ctx, req("r2", 100, 300)); dec.Admitted {
		t.Fatal("admitted 800 tokens against a 500-token daily budget")
	}

	// Cross midnight UTC.
	clock.Advance(13 * time.Hour)
	if dec := l.Reserve(ctx, req("r3", 100, 300)); !dec.Admitted {
		t.Fatalf("the daily budget did not reset at the calendar boundary: %v", dec.Err)
	}
}

// --- orphan recovery --------------------------------------------------------

func TestSweepReclaimsAnUnsettledReservation(t *testing.T) {
	l, clock, _ := newTestLimiter(t, Policy{
		Limits: []Limit{{
			Subject:     Subject{Type: SubjectTeam, ID: Wildcard},
			Dimension:   DimTokens,
			Window:      LimitWindow{Period: PeriodDaily},
			Allowance:   1000,
			Enforcement: EnforceHard,
		}},
		Reservation: ReservationPolicy{TTL: time.Minute},
	})
	ctx := context.Background()
	r := req("orphan", 100, 400)

	if dec := l.Reserve(ctx, r); !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}
	// The instance crashes: no settle ever arrives.
	if got := tokensRemaining(t, l, r); got != 500 {
		t.Fatalf("remaining after reserve = %d, want 500", got)
	}

	clock.Advance(2 * time.Minute)
	n, err := l.Sweep(ctx)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n != 1 {
		t.Fatalf("swept %d reservations, want 1", n)
	}
	if got := tokensRemaining(t, l, r); got != 1000 {
		t.Errorf("remaining = %d after the sweep, want 1000; a lost settle became a permanent "+
			"quota leak instead of a bounded one", got)
	}
}

// --- policy validation ------------------------------------------------------

func TestPolicyValidateCatchesMisconfiguration(t *testing.T) {
	tests := []struct {
		name string
		p    Policy
		want string
	}{
		{
			name: "unknown dimension",
			p:    Policy{Limits: []Limit{{Subject: Subject{Type: SubjectTeam, ID: "x"}, Dimension: "vibes", Allowance: 1, Enforcement: EnforceHard, Window: LimitWindow{Interval: time.Second}}}},
			want: "unknown dimension",
		},
		{
			name: "missing subject id",
			p:    Policy{Limits: []Limit{{Subject: Subject{Type: SubjectTeam}, Dimension: DimTokens, Allowance: 1, Enforcement: EnforceHard, Window: LimitWindow{Interval: time.Second}}}},
			want: "must set subject.id",
		},
		{
			name: "no window on a rate limit",
			p:    Policy{Limits: []Limit{{Subject: Subject{Type: SubjectTeam, ID: "x"}, Dimension: DimTokens, Allowance: 1, Enforcement: EnforceHard}}},
			want: "window.interval or window.period",
		},
		{
			name: "window on a concurrency gauge",
			p:    Policy{Limits: []Limit{{Subject: Subject{Type: SubjectTeam, ID: "x"}, Dimension: DimConcurrency, Allowance: 1, Enforcement: EnforceHard, Window: LimitWindow{Interval: time.Second}}}},
			want: "must not set a window",
		},
		{
			name: "degrade with no tier",
			p:    Policy{Limits: []Limit{{Subject: Subject{Type: SubjectTeam, ID: "x"}, Dimension: DimTokens, Allowance: 1, Enforcement: EnforceHard, OnExceed: ActionDegrade, Window: LimitWindow{Interval: time.Second}}}},
			want: "no degrade_tier",
		},
		{
			name: "over-committed capacity shares",
			p: Policy{Partitions: []CapacityPartition{{
				Subject:   Subject{Type: SubjectProviderAccount, ID: "acct"},
				Dimension: DimTokens,
				Window:    LimitWindow{Interval: time.Minute},
				Total:     100,
				Shares: []CapacityShare{
					{Class: "interactive", ReservedBP: 7000},
					{Class: "batch", ReservedBP: 5000},
				},
			}}},
			want: "over-committing the capacity",
		},
		{
			name: "duplicate share class",
			p: Policy{Partitions: []CapacityPartition{{
				Subject:   Subject{Type: SubjectProviderAccount, ID: "acct"},
				Dimension: DimTokens,
				Window:    LimitWindow{Interval: time.Minute},
				Total:     100,
				Shares: []CapacityShare{
					{Class: "batch", ReservedBP: 1000},
					{Class: "batch", ReservedBP: 1000},
				},
			}}},
			want: "duplicates class",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.p.Validate()
			if err == nil {
				t.Fatalf("Validate accepted a policy that should be rejected (%s)", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want it to mention %q", err, tc.want)
			}
		})
	}
}

func TestNoApplicableLimitsAdmitsWithoutAStoreRoundTrip(t *testing.T) {
	store := NewMemoryStore()
	clock := newClock()
	l, err := New(Policy{Limits: []Limit{{
		// A limit on a different environment: nothing on this request's lineage.
		Subject:     Subject{Type: SubjectEnvironment, ID: "staging"},
		Dimension:   DimTokens,
		Window:      LimitWindow{Interval: time.Minute},
		Allowance:   1,
		Enforcement: EnforceHard,
	}}}, Options{Store: store, Now: clock.Now})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	dec := l.Reserve(context.Background(), req("r1", 100, 400))
	if !dec.Admitted {
		t.Fatalf("an unlimited principal was rejected: %v", dec.Err)
	}
	if len(store.res) != 0 {
		t.Error("a reservation was created for a principal with no applicable limits; " +
			"an unlimited caller must not pay a store round-trip to discover it")
	}
}

func TestEstimateInputTokensFromBodySize(t *testing.T) {
	p := Policy{Estimate: EstimatePolicy{BytesPerToken: 4}}
	if got := p.EstimateInputTokens(0); got != 0 {
		t.Errorf("EstimateInputTokens(0) = %d, want 0", got)
	}
	if got := p.EstimateInputTokens(401); got != 101 {
		t.Errorf("EstimateInputTokens(401) = %d, want 101 (rounded up)", got)
	}
}

func hasDegradation(ds []canonical.Degradation, kind string) bool {
	for _, d := range ds {
		if d.Kind == kind {
			return true
		}
	}
	return false
}
