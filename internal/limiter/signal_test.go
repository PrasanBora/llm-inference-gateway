package limiter

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func TestSignalHeadersDescribeEveryMeteredDimension(t *testing.T) {
	entries := []SignalEntry{
		{
			Limit:   Limit{Dimension: DimRequests, Window: LimitWindow{Interval: time.Minute}},
			Subject: Subject{Type: SubjectAPIKey, ID: "key-1"},
			State:   MeterState{Key: "r", Limit: 600, Remaining: 550, ResetIn: 12 * time.Second},
		},
		{
			Limit:   Limit{Dimension: DimTokens, Window: LimitWindow{Interval: time.Minute}},
			Subject: Subject{Type: SubjectTeam, ID: "support"},
			State:   MeterState{Key: "t", Limit: 2_000_000, Remaining: 40_000, ResetIn: 9 * time.Second},
		},
		{
			Limit:   Limit{Dimension: DimCost, Window: LimitWindow{Period: PeriodMonthly}},
			Subject: Subject{Type: SubjectTeam, ID: "support"},
			State:   MeterState{Key: "c", Limit: 800_000_000_000, Remaining: 250_000_000_000, ResetIn: 72 * time.Hour},
		},
	}
	sig := BuildSignal("USD", entries)

	h := http.Header{}
	sig.Apply(h)

	want := map[string]string{
		// 05 §10: the per-dimension contract a client codes against. Tokens are
		// surfaced explicitly because for LLM traffic that is the limit that binds
		// first — a caller can be well under its request quota and still throttled.
		HeaderLimitRequests:     "600",
		HeaderRemainingRequests: "550",
		HeaderLimitTokens:       "2000000",
		HeaderRemainingTokens:   "40000",
		// 09 §8.1: which meter and which subject is nearest its cap, which is the
		// actionable part when neither requests nor tokens is what binds.
		HeaderDimension:       string(DimTokens),
		HeaderLimit:           "2000000",
		HeaderRemaining:       "40000",
		HeaderReset:           "9",
		HeaderBudgetLimit:     "USD 8000",
		HeaderBudgetRemaining: "USD 2500",
		HeaderBudgetReset:     "259200",
		HeaderBudgetSubject:   "team:support",
	}
	for k, v := range want {
		if got := h.Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
}

// TestSignalDescribesTheBindingLimit: the headers always describe the meter nearest
// exhaustion, since that is the one the caller will hit first and therefore the only
// one worth pacing against.
func TestSignalDescribesTheBindingLimit(t *testing.T) {
	roomy := SignalEntry{
		Limit: Limit{Dimension: DimRequests},
		State: MeterState{Key: "roomy", Limit: 1000, Remaining: 900}, // 90% left
	}
	tight := SignalEntry{
		Limit: Limit{Dimension: DimTokens},
		State: MeterState{Key: "tight", Limit: 10, Remaining: 1}, // 10% left
	}

	// Order must not matter: the comparison is proportional, not positional.
	for _, entries := range [][]SignalEntry{{roomy, tight}, {tight, roomy}} {
		sig := BuildSignal("USD", entries)
		if sig.Binding == nil || sig.Binding.State.Key != "tight" {
			t.Errorf("binding = %v, want the proportionally tighter meter", sig.Binding)
		}
	}
}

func TestSignalIgnoresMetersWithNoAllowance(t *testing.T) {
	sig := BuildSignal("USD", []SignalEntry{{
		Limit: Limit{Dimension: DimTokens},
		State: MeterState{Key: "zero", Limit: 0, Remaining: 0},
	}})
	if sig.Binding != nil {
		t.Errorf("a zero-allowance meter became the binding limit: %v", sig.Binding)
	}
}

// TestRejectSelectsTheCodeByWhetherWaitingHelps is the crux of 05 §8.3's rule:
// distinguish only what changes the caller's action.
func TestRejectSelectsTheCodeByWhetherWaitingHelps(t *testing.T) {
	subject := Subject{Type: SubjectTeam, ID: "support"}

	t.Run("rate window", func(t *testing.T) {
		l := Limit{Dimension: DimTokens, Window: LimitWindow{Interval: time.Minute},
			Allowance: 2_000_000, Enforcement: EnforceHard}
		err := Reject(l, subject, MeterState{Limit: 2_000_000}, 12*time.Second)
		if err.Code != canonical.CodeRateLimited {
			t.Errorf("code = %q, want %q", err.Code, canonical.CodeRateLimited)
		}
		if !err.Retryable || err.RetryAfterMS != 12_000 {
			t.Errorf("retryable=%v retry_after_ms=%d, want true/12000", err.Retryable, err.RetryAfterMS)
		}
	})

	t.Run("calendar period", func(t *testing.T) {
		l := Limit{Dimension: DimCost, Window: LimitWindow{Period: PeriodMonthly},
			Allowance: 500_000_000_000, Enforcement: EnforceHard}
		err := Reject(l, subject, MeterState{Limit: 500_000_000_000, ResetIn: 96 * time.Hour}, 0)
		if err.Code != canonical.CodeBudgetExceeded {
			t.Errorf("code = %q, want %q", err.Code, canonical.CodeBudgetExceeded)
		}
		if err.Retryable {
			t.Error("a period budget must not be retryable")
		}
		if err.RetryAfterMS != 0 {
			t.Errorf("retry_after_ms = %d, want 0: there is no backoff that clears a budget wall",
				err.RetryAfterMS)
		}
	})
}

// TestRejectNamesTheBindingLimit: "something is throttling you" is not an actionable
// answer (09 §2.3, §8.2).
func TestRejectNamesTheBindingLimit(t *testing.T) {
	l := Limit{Dimension: DimTokens, Window: LimitWindow{Interval: time.Minute},
		Allowance: 2_000_000, Enforcement: EnforceHard}
	err := Reject(l, Subject{Type: SubjectTeam, ID: "support"}, MeterState{Limit: 2_000_000}, time.Second)

	for _, want := range []string{"team", "support", "tokens", "2000000"} {
		if !contains(err.Message, want) {
			t.Errorf("message %q does not mention %q", err.Message, want)
		}
	}
}

func TestRejectUnverifiableIsRetryable(t *testing.T) {
	err := RejectUnverifiable(monthlySpendCap(1000), Subject{Type: SubjectTeam, ID: "support"}, 2*time.Second)
	if err.Code != canonical.CodeRateLimited {
		t.Errorf("code = %q, want %q: the budget is not known to be exceeded and the condition "+
			"clears when the store recovers", err.Code, canonical.CodeRateLimited)
	}
	if !err.Retryable || err.RetryAfterMS != 2000 {
		t.Errorf("retryable=%v retry_after_ms=%d, want true/2000", err.Retryable, err.RetryAfterMS)
	}
	if !contains(err.Message, "shared store") {
		t.Errorf("message %q does not explain the real cause", err.Message)
	}
}

func TestRejectUnpricedIsNotRetryable(t *testing.T) {
	err := RejectUnpriced(monthlySpendCap(1000), Subject{Type: SubjectTeam, ID: "support"}, "chat-default")
	if err.Code != canonical.CodeInternal {
		t.Errorf("code = %q, want %q", err.Code, canonical.CodeInternal)
	}
	if err.Retryable {
		t.Error("a missing price will still be missing on retry; the operator must fix the price table")
	}
	if !contains(err.Message, "chat-default") {
		t.Errorf("message %q does not name the unpriced model", err.Message)
	}
}

// TestSignalIsPresentOnSuccessfulAdmission is the cooperative path of 09 §8.1: a
// client that can see it is near its ceiling can slow down, while a client that only
// learns its limits by being rejected has to discover them the expensive way.
func TestSignalIsPresentOnSuccessfulAdmission(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{
		Limits: []Limit{
			tokenRateLimit(1000, EnforceHard),
			perKeyRateLimit(100),
		},
		Currency: "USD",
	})

	dec := l.Reserve(context.Background(), req("r1", 100, 400))
	if !dec.Admitted {
		t.Fatalf("rejected: %v", dec.Err)
	}
	if dec.Signal.Tokens == nil || dec.Signal.Requests == nil {
		t.Fatalf("signal missing meters: %+v", dec.Signal)
	}
	if dec.Signal.Tokens.State.Remaining != 500 {
		t.Errorf("remaining tokens in the signal = %d, want 500", dec.Signal.Tokens.State.Remaining)
	}

	h := http.Header{}
	dec.Signal.Apply(h)
	if h.Get(HeaderRemainingTokens) != "500" {
		t.Errorf("%s = %q, want 500", HeaderRemainingTokens, h.Get(HeaderRemainingTokens))
	}
}

// TestSignalIsPresentOnRejection: the caller who was just rejected is exactly the one
// who needs to know how much room is left.
func TestSignalIsPresentOnRejection(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{Limits: []Limit{tokenRateLimit(100, EnforceHard)}})

	dec := l.Reserve(context.Background(), req("r1", 100, 400))
	if dec.Admitted {
		t.Fatal("admitted past the ceiling")
	}
	if dec.Signal.Tokens == nil {
		t.Fatal("no quota signal on a rejection")
	}
	if dec.Signal.Tokens.State.Limit != 100 {
		t.Errorf("signal limit = %d, want 100", dec.Signal.Tokens.State.Limit)
	}
}

func contains(haystack, needle string) bool { return strings.Contains(haystack, needle) }
