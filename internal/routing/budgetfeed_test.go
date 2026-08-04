package routing

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
)

// The tests here circle one rule: Exhausted is a VERDICT, and the only thing
// entitled to produce it is the limiter saying a rejecting spend ceiling has
// nothing left. Every other state of the world — an error, an outage, a soft
// threshold, a degrade action, a rate limit — must come out as "not exhausted",
// because Budget.Exhausted's single effect in route.go is to delete a candidate
// and a signal that cannot be read must never do that (08 §5).

var budgetBase = time.Unix(1767225600, 0).UTC() // 2026-01-01T00:00:00Z

type fakeMeter struct {
	guard *limiter.Guard

	mu    sync.Mutex
	sig   limiter.Signal
	err   error
	calls []limiter.Request
}

func newFakeMeter() *fakeMeter {
	return &fakeMeter{guard: limiter.NewGuard(limiter.EscalationPolicy{})}
}

func (m *fakeMeter) Peek(_ context.Context, req limiter.Request) (limiter.Signal, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, req)
	return m.sig, m.err
}

func (m *fakeMeter) Guard() *limiter.Guard { return m.guard }

func (m *fakeMeter) set(sig limiter.Signal, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sig, m.err = sig, err
	m.calls = nil
}

func (m *fakeMeter) reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = nil
}

func (m *fakeMeter) peeks() []limiter.Request {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]limiter.Request(nil), m.calls...)
}

// entry builds one binding meter reading.
func entry(dim limiter.Dimension, enf limiter.Enforcement, act limiter.Action,
	period limiter.Period, limit, remaining int64) *limiter.SignalEntry {
	return &limiter.SignalEntry{
		Limit: limiter.Limit{
			Subject:     limiter.Subject{Type: limiter.SubjectTeam, ID: "platform"},
			Dimension:   dim,
			Window:      limiter.LimitWindow{Period: period, Interval: time.Minute},
			Enforcement: enf,
			OnExceed:    act,
			Allowance:   limit,
		},
		Subject: limiter.Subject{Type: limiter.SubjectTeam, ID: "platform"},
		State:   limiter.MeterState{Key: "lim", Limit: limit, Remaining: remaining},
	}
}

func platform() auth.Principal {
	return auth.Principal{Team: "platform", Product: "chat", Environment: "prod", KeyID: "k1"}
}

func probe(target Target) BudgetProbe {
	return BudgetProbe{Subject: "platform", Principal: platform(), Target: target}
}

func budgetFeed(t *testing.T, m BudgetMeter, probes ...BudgetProbe) *BudgetFeed {
	t.Helper()
	f := NewBudgetFeed(nil, m, BudgetFeedOptions{})
	f.Watch(probes)
	return f
}

// --- absence is never exhaustion --------------------------------------------

func TestAnAbsentReadingNeverReportsExhausted(t *testing.T) {
	cases := []struct {
		name  string
		setup func(*fakeMeter)
	}{
		{
			name:  "the peek errored",
			setup: func(m *fakeMeter) { m.set(limiter.Signal{}, errors.New("store: dial tcp: refused")) },
		},
		{
			name: "the limiter is in a store outage",
			setup: func(m *fakeMeter) {
				// Peek fails the READ open, so it returns an empty Signal and a
				// nil error. Only the guard distinguishes that from "no limits".
				m.set(limiter.Signal{}, nil)
				m.guard.MarkUnavailable(budgetBase)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMeter()
			tc.setup(m)
			f := budgetFeed(t, m, probe(cheapT))

			_ = f.Refresh(context.Background(), budgetBase)

			got := f.View().RemainingBudget("platform", cheapT)
			if got.Exhausted {
				t.Error("an unreadable budget reported Exhausted — a missing signal " +
					"just shrank the candidate set")
			}
			if got.Known {
				t.Errorf("reading = %+v, want Known=false: there was no reading", got)
			}
		})
	}
}

func TestAnAbsentReadingNeverExcludesACandidate(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{}, errors.New("store unavailable"))
	f := budgetFeed(t, m, probe(cheapT), probe(fastT), probe(richT))
	_ = f.Refresh(context.Background(), budgetBase)

	sig := signals(func(s *Signals) { s.Budget = f.View() })
	d := route(t, compiled(t, policies()), sig, Request{
		BudgetSubject: "platform",
		Now:           budgetBase,
	})

	if len(d.Plan) != 3 {
		t.Fatalf("plan has %d entries, want all 3 — an unreadable limiter removed "+
			"candidates it never refused", len(d.Plan))
	}
	if drops := d.Funnel.DropsAt(StageEligible); len(drops) != 0 {
		t.Errorf("eligible drops = %+v, want none", drops)
	}
}

func TestAReadingThatFailsIsClearedRatherThanLeftFrozen(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 1_000_000, 0)}, nil)
	f := budgetFeed(t, m, probe(cheapT))

	_ = f.Refresh(context.Background(), budgetBase)
	if got := f.View().RemainingBudget("platform", cheapT); !got.Exhausted {
		t.Fatalf("reading = %+v, want the exhausted ceiling", got)
	}

	// The store then goes dark. The last verdict must NOT survive as a live one:
	// a frozen "exhausted" would keep a candidate off every plan for as long as
	// the outage lasts, with nothing refreshing it.
	m.set(limiter.Signal{}, errors.New("store unavailable"))
	_ = f.Refresh(context.Background(), budgetBase.Add(time.Minute))

	got := f.View().RemainingBudget("platform", cheapT)
	if got.Known || got.Exhausted {
		t.Errorf("reading = %+v, want the stale verdict cleared", got)
	}
}

// --- what counts as a verdict ------------------------------------------------

func TestExhaustedComesOnlyFromARejectingSpendCeiling(t *testing.T) {
	cases := []struct {
		name string
		sig  limiter.Signal
		want bool
	}{
		{
			name: "hard monthly cost ceiling, empty, rejects",
			sig: limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
				limiter.ActionReject, limiter.PeriodMonthly, 500_000, 0)},
			want: true,
		},
		{
			name: "an unset on_exceed is reject, matching the limiter's default",
			sig: limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
				"", limiter.PeriodMonthly, 500_000, 0)},
			want: true,
		},
		{
			name: "a hard COST rate window is money too, whatever its period",
			sig: limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
				limiter.ActionReject, limiter.PeriodNone, 500_000, -20)},
			want: true,
		},
		{
			name: "a hard calendar TOKEN cap is a spend cap one price table away",
			sig: limiter.Signal{Tokens: entry(limiter.DimTokens, limiter.EnforceHard,
				limiter.ActionReject, limiter.PeriodDaily, 1_000_000, 0)},
			want: true,
		},
		{
			name: "degrade caps the cost tier and expects routing to keep serving",
			sig: limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
				limiter.ActionDegrade, limiter.PeriodMonthly, 500_000, 0)},
			want: false,
		},
		{
			name: "queue is backpressure, not exclusion",
			sig: limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
				limiter.ActionQueue, limiter.PeriodMonthly, 500_000, 0)},
			want: false,
		},
		{
			name: "a soft threshold warns and admits",
			sig: limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceSoft,
				limiter.ActionReject, limiter.PeriodMonthly, 500_000, 0)},
			want: false,
		},
		{
			name: "an empty request-rate meter is contention, not spend",
			sig: limiter.Signal{Binding: entry(limiter.DimRequests, limiter.EnforceHard,
				limiter.ActionReject, limiter.PeriodNone, 100, 0)},
			want: false,
		},
		{
			name: "a ceiling with room left",
			sig: limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
				limiter.ActionReject, limiter.PeriodMonthly, 500_000, 250_000)},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := newFakeMeter()
			m.set(tc.sig, nil)
			f := budgetFeed(t, m, probe(cheapT))
			_ = f.Refresh(context.Background(), budgetBase)

			got := f.View().RemainingBudget("platform", cheapT)
			if !got.Known {
				t.Fatalf("reading = %+v, want a measured one", got)
			}
			if got.Exhausted != tc.want {
				t.Errorf("Exhausted = %v, want %v", got.Exhausted, tc.want)
			}
		})
	}
}

func TestMeasuredWithRoomIsDistinguishableFromNoReading(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 500_000, 320_000)}, nil)
	f := budgetFeed(t, m, probe(cheapT))
	_ = f.Refresh(context.Background(), budgetBase)

	got := f.View().RemainingBudget("platform", cheapT)
	if !got.Known || got.Exhausted {
		t.Fatalf("reading = %+v, want a measured reading with room", got)
	}
	if got.Remaining != 320_000 {
		t.Errorf("Remaining = %d, want the limiter's own figure 320000", got.Remaining)
	}
	if !got.AsOf.Equal(budgetBase) {
		t.Errorf("AsOf = %v, want the sweep's instant %v", got.AsOf, budgetBase)
	}

	// A subject with no spend ceiling at all is MEASURED to have none, which is
	// a different fact from an unreadable store and must not be reported as one.
	m.set(limiter.Signal{}, nil)
	_ = f.Refresh(context.Background(), budgetBase.Add(time.Minute))
	none := f.View().RemainingBudget("platform", cheapT)
	if !none.Known || none.Exhausted {
		t.Errorf("reading = %+v, want Known with no ceiling", none)
	}
}

func TestAnExhaustedReadingRemovesTheCandidateItNames(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 500_000, 0)}, nil)

	// Only the cheap target is probed against an exhausted account; the other two
	// have no reading at all, which must leave them eligible.
	f := budgetFeed(t, m, probe(cheapT))
	_ = f.Refresh(context.Background(), budgetBase)

	sig := signals(func(s *Signals) { s.Budget = f.View() })
	d := route(t, compiled(t, policies()), sig, Request{
		BudgetSubject: "platform",
		Now:           budgetBase,
	})

	if indexOf(d, cheapTarget) >= 0 {
		t.Error("an over-budget target is on the plan")
	}
	if len(d.Plan) != 2 {
		t.Errorf("plan = %v, want the two unmeasured targets", d.Targets())
	}
	if drops := d.Funnel.DropsAt(StageEligible); len(drops) != 1 ||
		drops[0].Reason != DropBudgetExhausted {
		t.Errorf("drops = %+v, want one budget_exhausted", drops)
	}
}

// --- freshness --------------------------------------------------------------

func TestBudgetAsOfDrivesTheRoutersStalenessReport(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 500_000, 400_000)}, nil)
	f := budgetFeed(t, m, probe(cheapT), probe(fastT), probe(richT))
	_ = f.Refresh(context.Background(), budgetBase)

	sig := signals(func(s *Signals) {
		s.Budget = f.View()
		s.Freshness = Freshness{Budget: 30 * time.Second}
	})
	c := compiled(t, policies())

	fresh := route(t, c, sig, Request{BudgetSubject: "platform", Now: budgetBase.Add(10 * time.Second)})
	for _, st := range fresh.Stale {
		if st.Signal == "budget" {
			t.Fatalf("a 10s-old reading is stale against a 30s bound: %+v", st)
		}
	}

	stale := route(t, c, sig, Request{BudgetSubject: "platform", Now: budgetBase.Add(2 * time.Minute)})
	var found *Staleness
	for i := range stale.Stale {
		if stale.Stale[i].Signal == "budget" {
			found = &stale.Stale[i]
			break
		}
	}
	if found == nil {
		t.Fatal("a 2m-old budget reading against a 30s bound is not reported stale — " +
			"the AsOf stamp is not reaching the router")
	}
	if found.Age != 2*time.Minute || found.Bound != 30*time.Second {
		t.Errorf("staleness = %+v, want age 2m against bound 30s", *found)
	}
}

// --- the probe set ----------------------------------------------------------

func TestProbesSharingALineageShareOneRoundTrip(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 500_000, 100_000)}, nil)

	// Three targets, one principal, one account: the limiter meters spend per
	// SUBJECT, so these three resolve the same meters.
	f := budgetFeed(t, m, probe(cheapT), probe(fastT), probe(richT))
	_ = f.Refresh(context.Background(), budgetBase)

	if n := len(m.peeks()); n != 1 {
		t.Errorf("%d peeks for three targets on one lineage, want 1 — the sweep is "+
			"paying per candidate for identical readings", n)
	}
	for _, tg := range []Target{cheapT, fastT, richT} {
		if got := f.View().RemainingBudget("platform", tg); !got.Known {
			t.Errorf("%s has no reading despite the shared peek", tg)
		}
	}

	// A different provider account IS a different lineage rung (09 §2.2) and
	// must not be folded into the same reading.
	m.reset()
	split := probe(richT)
	split.ProviderAccount = "openai-secondary"
	f.Watch([]BudgetProbe{probe(cheapT), split})
	_ = f.Refresh(context.Background(), budgetBase)
	if n := len(m.peeks()); n != 2 {
		t.Errorf("%d peeks across two provider accounts, want 2", n)
	}
}

func TestAnUntrackedProbeIsClearedFromTheView(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 500_000, 0)}, nil)
	f := budgetFeed(t, m, probe(cheapT), probe(fastT))
	_ = f.Refresh(context.Background(), budgetBase)

	for _, tg := range []Target{cheapT, fastT} {
		if got := f.View().RemainingBudget("platform", tg); !got.Known {
			t.Fatalf("%s has no reading", tg)
		}
	}

	f.Watch([]BudgetProbe{probe(cheapT)})
	_ = f.Refresh(context.Background(), budgetBase.Add(time.Minute))

	if got := f.View().RemainingBudget("platform", fastT); got.Known || got.Exhausted {
		t.Errorf("an untracked probe left %+v behind — nothing refreshes it now, so "+
			"the verdict would never change again", got)
	}
	if got := f.View().RemainingBudget("platform", cheapT); !got.Known {
		t.Error("the still-tracked probe was cleared too")
	}
}

func TestTrackAndForgetCoverRuntimeDiscoveredSubjects(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 500_000, 250_000)}, nil)
	f := NewBudgetFeed(nil, m, BudgetFeedOptions{})

	// Nothing tracked: a sweep is a no-op rather than an error.
	if err := f.Refresh(context.Background(), budgetBase); err != nil {
		t.Fatalf("Refresh with no probes: %v", err)
	}

	f.Track(probe(cheapT))
	// A probe naming nothing is refused rather than filed under an empty key.
	f.Track(BudgetProbe{Subject: "platform"})
	f.Track(BudgetProbe{Principal: platform(), Target: cheapT})

	_ = f.Refresh(context.Background(), budgetBase)
	if got := f.View().RemainingBudget("platform", cheapT); !got.Known {
		t.Fatal("a tracked probe produced no reading")
	}
	if n := len(m.peeks()); n != 1 {
		t.Errorf("%d peeks, want 1 — an empty probe was tracked", n)
	}

	f.Forget("platform")
	_ = f.Refresh(context.Background(), budgetBase.Add(time.Minute))
	if got := f.View().RemainingBudget("platform", cheapT); got.Known {
		t.Errorf("a forgotten subject still reads %+v", got)
	}
}

func TestAFeedWithNoMeterClearsRatherThanFreezes(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 500_000, 0)}, nil)
	f := budgetFeed(t, m, probe(cheapT))
	_ = f.Refresh(context.Background(), budgetBase)
	if got := f.View().RemainingBudget("platform", cheapT); !got.Exhausted {
		t.Fatalf("reading = %+v, want the exhausted ceiling", got)
	}

	// A feed wired to nothing is the nil-source case one layer down. It must not
	// panic, and it must not leave a verdict standing that nothing can refresh.
	orphan := NewBudgetFeed(f.View(), nil, BudgetFeedOptions{})
	orphan.Track(probe(cheapT))
	if err := orphan.Refresh(context.Background(), budgetBase.Add(time.Minute)); err != nil {
		t.Fatalf("Refresh with no meter: %v", err)
	}
	if got := f.View().RemainingBudget("platform", cheapT); got.Known || got.Exhausted {
		t.Errorf("reading = %+v, want unknown", got)
	}
}

func TestRefreshReportsWhatItCouldNotRead(t *testing.T) {
	m := newFakeMeter()
	sentinel := errors.New("store: connection reset")
	m.set(limiter.Signal{}, sentinel)
	f := budgetFeed(t, m, probe(cheapT))

	err := f.Refresh(context.Background(), budgetBase)
	if err == nil {
		t.Fatal("Refresh swallowed an unreadable probe")
	}
	if !errors.Is(err, sentinel) {
		t.Errorf("error %v does not wrap the store's own: an operator cannot tell "+
			"a dead store from a bad probe", err)
	}
}

func TestBudgetRunRefreshesUntilCancelled(t *testing.T) {
	m := newFakeMeter()
	m.set(limiter.Signal{Budget: entry(limiter.DimCost, limiter.EnforceHard,
		limiter.ActionReject, limiter.PeriodMonthly, 500_000, 250_000)}, nil)
	f := budgetFeed(t, m, probe(cheapT))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.Run(ctx, time.Millisecond)
	}()

	deadline := time.After(5 * time.Second)
	for {
		if f.View().RemainingBudget("platform", cheapT).Known {
			break
		}
		select {
		case <-deadline:
			t.Fatal("Run never refreshed")
		default:
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return on cancellation — the loop leaks (ADR-0015)")
	}
}
