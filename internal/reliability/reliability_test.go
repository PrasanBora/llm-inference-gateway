package reliability

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// testClock is a manually advanced time source.
//
// The breaker's whole contract is timing — cooldowns, windows, ramps — and a test
// that asserted it by sleeping would be both slow and flaky. Injecting the clock is
// the only way to assert "after exactly the reset timeout" rather than "after
// roughly that, probably".
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)}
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

func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

// scriptedCall builds a CompleteFunc whose outcome per provider is fixed, and which
// counts the calls it received. Counting is the point: every reliability assertion
// in this package is ultimately about how many upstream calls one inbound request
// produced.
type scriptedCall struct {
	mu      sync.Mutex
	calls   map[string]int
	outcome map[string]error
	latency map[string]time.Duration
	clock   *testClock
}

func newScriptedCall(clock *testClock) *scriptedCall {
	return &scriptedCall{
		calls:   map[string]int{},
		outcome: map[string]error{},
		latency: map[string]time.Duration{},
		clock:   clock,
	}
}

func (s *scriptedCall) fail(providerName string, err error) *scriptedCall {
	s.outcome[providerName] = err
	return s
}

func (s *scriptedCall) slow(providerName string, d time.Duration) *scriptedCall {
	s.latency[providerName] = d
	return s
}

func (s *scriptedCall) count(providerName string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[providerName]
}

func (s *scriptedCall) total() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, v := range s.calls {
		n += v
	}
	return n
}

func (s *scriptedCall) fn() CompleteFunc {
	return func(ctx context.Context, t provider.Target) (*canonical.Response, error) {
		s.mu.Lock()
		s.calls[t.Provider]++
		lat := s.latency[t.Provider]
		err := s.outcome[t.Provider]
		s.mu.Unlock()

		if lat > 0 && s.clock != nil {
			// Honor the attempt deadline the way a real adapter does: the context
			// cancels the outbound call, so an attempt cannot run past the budget
			// the executor gave it. A fake that ignored it would let the test
			// "prove" a deadline property the production path does not have.
			if deadline, ok := ctx.Deadline(); ok && s.clock.Now().Add(lat).After(deadline) {
				s.clock.Set(deadline)
				return nil, canonical.Newf(canonical.CodeTimeout, "the provider timed out")
			}
			s.clock.Advance(lat)
		}
		if err != nil {
			return nil, err
		}
		return &canonical.Response{Model: t.Provider + "/" + t.Model}, nil
	}
}

// testConfig is a fast, deterministic posture: near-zero backoff so a test never
// waits, and explicit limits so every assertion is against a number the test states
// rather than a default it inherited.
func testConfig() Config {
	cfg := DefaultConfig()
	cfg.DefaultTier = "test"
	cfg.Tiers = map[string]Tier{
		"test": {
			Retry: RetryConfig{
				MaxAttempts: 2, BaseBackoff: time.Millisecond,
				MaxBackoff: 2 * time.Millisecond, BackoffMultiplier: 2,
			},
			Budget: BudgetConfig{
				MaxAttempts: 3, PerAttempt: 2 * time.Second,
				MinViable: time.Millisecond, RequestTimeout: 30 * time.Second,
				LateTimeoutPercent: 80,
			},
			FirstTokenTimeout: 50 * time.Millisecond,
		},
	}
	return cfg
}

func candidates(names ...string) []Candidate {
	out := make([]Candidate, 0, len(names))
	for _, n := range names {
		out = append(out, Candidate{Provider: n, Model: "m"})
	}
	return out
}

func mustCode(t *testing.T, err error, want canonical.Code) *canonical.Error {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error with code %s, got nil", want)
	}
	ce := canonical.AsError(err)
	if ce.Code != want {
		t.Fatalf("error code = %s, want %s (%v)", ce.Code, want, err)
	}
	return ce
}
