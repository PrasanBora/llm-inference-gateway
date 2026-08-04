package ingress_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

const tenantBKey = "tenant-b-limiter-key"

// serveLimited stands up a gateway with a real limiter over a shared store.
//
// The store is shared across principals on purpose: Scenario B is only a
// meaningful test if both tenants contend for the same counters. Two isolated
// stores would pass trivially and prove nothing.
func serveLimited(t *testing.T, pol limiter.Policy) (*httptest.Server, *mockprovider.Server) {
	t.Helper()

	mock := mockprovider.New()
	mock.ChunkDelay = time.Millisecond
	upstream := mock.Start()
	t.Cleanup(upstream.Close)

	cfg := config.Defaults()
	cfg.Providers = map[string]config.Provider{
		"anthropic": {Type: "anthropic", BaseURL: upstream.URL},
	}
	cfg.Models = map[string]config.Model{
		"chat-default": {Candidates: []config.Candidate{{Provider: "anthropic", Model: "claude-sonnet-5"}}},
	}

	lim, err := limiter.New(pol, limiter.Options{Store: limiter.NewMemoryStore()})
	if err != nil {
		t.Fatalf("build limiter: %v", err)
	}

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: provider.NewRegistry(anthropic.New(anthropic.WithBaseURL(upstream.URL))),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{
			{
				KeyHash:   devKeyHash,
				Principal: auth.Principal{Team: "team-a", Product: "p", Environment: "prod", KeyID: "a"},
			},
			{
				KeyHash:   auth.HashKey(tenantBKey),
				Principal: auth.Principal{Team: "team-b", Product: "p", Environment: "prod", KeyID: "b"},
			},
		})),
		Log:       slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Telemetry: nil,
		Cache:// telemetry disabled
		nil,
		Semantic:// cache disabled: a hit would skip the provider and distort the test
		nil,
		Limiter:// semantic tier: off
		lim,
		Health: nil,
		Executor:// degradation ladder: none wired in tests
		nil,
		Ready:// reliability executor: single-attempt path
		func() bool { return true },
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, mock
}

func askAs(t *testing.T, ts *httptest.Server, bearer string) (int, *canonical.Error, http.Header) {
	t.Helper()
	const body = `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}]}`

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		ts.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+bearer)

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK {
		return resp.StatusCode, nil, resp.Header
	}
	var env canonical.ErrorEnvelope
	_ = json.Unmarshal(raw, &env)
	return resp.StatusCode, env.Error, resp.Header
}

// --- Phase 4 gate: one tenant's spike cannot exhaust another's capacity -----

// TestOneTenantsSpikeCannotExhaustAnothersCapacity is Scenario B, reproduced
// and shown blocked. TODO.md calls the goal making it "structurally impossible".
//
// The limit is per-team, so team-a burning its entire allowance must leave
// team-b's untouched. The test deliberately drains A to rejection FIRST, so
// B's success afterwards cannot be explained by B simply being asked earlier.
func TestOneTenantsSpikeCannotExhaustAnothersCapacity(t *testing.T) {
	const allowance = 3

	ts, _ := serveLimited(t, limiter.Policy{
		Limits: []limiter.Limit{{
			// The "*" id makes this a per-subject TEMPLATE, not one shared
			// counter — each team gets its own bucket from one policy line.
			Subject:     limiter.Subject{Type: limiter.SubjectTeam, ID: "*"},
			Dimension:   limiter.DimRequests,
			Window:      limiter.LimitWindow{Interval: time.Hour},
			Allowance:   allowance,
			Enforcement: limiter.EnforceHard,
		}},
	})

	// Drain team-a past its ceiling.
	var aRejected bool
	for i := 0; i < allowance+2; i++ {
		status, cerr, _ := askAs(t, ts, devKey)
		if status == http.StatusTooManyRequests {
			aRejected = true
			if cerr == nil || cerr.Code != canonical.CodeRateLimited {
				t.Errorf("team-a rejection code = %v, want rate_limited", cerr)
			}
		}
	}
	if !aRejected {
		t.Fatalf("team-a was never rejected after %d requests against an allowance "+
			"of %d; the limit is not being enforced at all", allowance+2, allowance)
	}

	// team-b must be completely unaffected.
	for i := 0; i < allowance; i++ {
		status, cerr, _ := askAs(t, ts, tenantBKey)
		if status != http.StatusOK {
			t.Fatalf("team-b request %d was rejected (%d, %v) after team-a exhausted "+
				"its own allowance — this is Scenario B: one tenant's spike consumed "+
				"another tenant's capacity", i, status, cerr)
		}
	}
}

// rate_limited and budget_exceeded share HTTP 429 but must differ in
// retryability, because the caller's correct action differs: back off and retry
// versus stop and raise the budget (05 §8.3 rule 1).
func TestRateLimitedIsRetryableAndSignalsBackoff(t *testing.T) {
	ts, mock := serveLimited(t, limiter.Policy{
		Limits: []limiter.Limit{{
			Subject:     limiter.Subject{Type: limiter.SubjectTeam, ID: "*"},
			Dimension:   limiter.DimRequests,
			Window:      limiter.LimitWindow{Interval: time.Hour},
			Allowance:   1,
			Enforcement: limiter.EnforceHard,
		}},
	})

	if status, cerr, _ := askAs(t, ts, devKey); status != http.StatusOK {
		t.Fatalf("first request should be admitted, got %d %v", status, cerr)
	}
	before := mock.Requests()

	status, cerr, hdr := askAs(t, ts, devKey)
	if status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", status)
	}
	if cerr == nil {
		t.Fatal("no canonical error body")
	}
	if cerr.Code != canonical.CodeRateLimited {
		t.Errorf("code = %q, want rate_limited", cerr.Code)
	}
	if !cerr.Retryable {
		t.Error("rate_limited must be retryable — the condition clears on its own")
	}
	if cerr.RetryAfterMS <= 0 {
		t.Error("a retryable rejection must carry retry_after_ms, or the caller " +
			"has to guess and guessing is how retry storms start")
	}
	if hdr.Get("Retry-After") == "" {
		t.Error("Retry-After header is missing (05 §10)")
	}

	// The whole point of shedding early: a rejected request must not reach the
	// provider (09 §1).
	if got := mock.Requests(); got != before {
		t.Errorf("a rejected request made %d provider calls; rejection must be "+
			"cheaper than admission", got-before)
	}
}

// A concurrency limit is shape-based rather than token-based, and is the one
// dimension a pre-routing gate can enforce exactly (09 §2).
func TestConcurrencyLimitIsEnforced(t *testing.T) {
	ts, _ := serveLimited(t, limiter.Policy{
		Limits: []limiter.Limit{{
			Subject:     limiter.Subject{Type: limiter.SubjectTeam, ID: "*"},
			Dimension:   limiter.DimConcurrency,
			Allowance:   1,
			Enforcement: limiter.EnforceHard,
		}},
	})

	// Sequential requests must all pass: each settles before the next starts, so
	// concurrency never exceeds one. If this fails, the reservation is leaking
	// rather than being released — which would progressively shed a tenant's own
	// healthy traffic.
	for i := 0; i < 4; i++ {
		if status, cerr, _ := askAs(t, ts, devKey); status != http.StatusOK {
			t.Fatalf("sequential request %d rejected (%d, %v): a concurrency "+
				"reservation is not being settled on the success path", i, status, cerr)
		}
	}
}

// A failed upstream request must still release its reservation. Otherwise a
// provider outage would progressively shed a tenant's own healthy traffic as
// unsettled reservations accumulate — the gateway amplifying the outage it
// exists to absorb.
func TestFailedRequestReleasesItsReservation(t *testing.T) {
	ts, mock := serveLimited(t, limiter.Policy{
		Limits: []limiter.Limit{{
			Subject:     limiter.Subject{Type: limiter.SubjectTeam, ID: "*"},
			Dimension:   limiter.DimConcurrency,
			Allowance:   1,
			Enforcement: limiter.EnforceHard,
		}},
	})

	// Three upstream failures in a row.
	mock.DefaultBehavior = mockprovider.BehaviorServerError
	for i := 0; i < 3; i++ {
		status, _, _ := askAs(t, ts, devKey)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("request %d status = %d, want 503", i, status)
		}
	}

	// The provider recovers. If the failures leaked their concurrency slots,
	// this succeeds-in-principle request is rejected instead.
	mock.DefaultBehavior = mockprovider.BehaviorOK
	if status, cerr, _ := askAs(t, ts, devKey); status != http.StatusOK {
		t.Errorf("after three upstream failures a healthy request was rejected "+
			"(%d, %v) — failed requests leaked their reservations", status, cerr)
	}
}

// --- 05 §10: quota headers on EVERY response ---------------------------------

// quotaPolicy is a ceiling generous enough that requests succeed, so the
// headers can be checked on a 200 rather than only on a rejection.
func quotaPolicy() limiter.Policy {
	return limiter.Policy{
		Limits: []limiter.Limit{{
			Subject:     limiter.Subject{Type: limiter.SubjectTeam, ID: "*"},
			Dimension:   limiter.DimRequests,
			Window:      limiter.LimitWindow{Interval: time.Hour},
			Allowance:   1000,
			Enforcement: limiter.EnforceHard,
		}},
	}
}

// TestQuotaHeadersAppearOnSuccessesNotJustRejections is the property that makes
// self-pacing possible at all.
//
// 05 §10 says "every response", and the SUCCESSES are the ones that matter: a
// caller can only slow down BEFORE hitting the wall. Headers that arrived only
// on a 429 would deliver the numbers at the exact moment they stopped being
// actionable.
//
// The mechanism — limiter.Signal.Apply and twelve header constants — existed
// and was fully unit-tested for a long time with no caller anywhere in the
// request path.
func TestQuotaHeadersAppearOnSuccessesNotJustRejections(t *testing.T) {
	ts, _ := serveLimited(t, quotaPolicy())

	status, cerr, hdr := askAs(t, ts, devKey)
	if status != http.StatusOK {
		t.Fatalf("status = %d (%v), want 200", status, cerr)
	}

	for _, name := range []string{limiter.HeaderLimit, limiter.HeaderRemaining} {
		if hdr.Get(name) == "" {
			t.Errorf("%s is absent from a 200; a caller cannot pace against a number "+
				"they receive only once they have already been rejected", name)
		}
	}
	if hdr.Get(limiter.HeaderDimension) == "" {
		t.Error("the binding dimension is unnamed, so a caller cannot tell whether " +
			"they are near a request, token, or cost ceiling")
	}
}

// TestQuotaHeadersSurviveTheSSEFlush covers the path where they are easiest to
// lose: the SSE writer emits its own headers and flushes immediately, so
// anything set after that flush never reaches the client.
func TestQuotaHeadersSurviveTheSSEFlush(t *testing.T) {
	ts, _ := serveLimited(t, quotaPolicy())

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		ts.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"chat-default","messages":[{"role":"user","content":"Hi"}],"stream":true}`))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+devKey)

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()

	if resp.Header.Get(limiter.HeaderLimit) == "" {
		t.Error("no quota header on a stream; they were set after the SSE writer " +
			"had already flushed its own")
	}
	_, _ = io.Copy(io.Discard, resp.Body)
}
