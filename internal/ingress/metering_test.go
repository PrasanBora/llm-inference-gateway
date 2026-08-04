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
	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// The metering gate (15-cost-tracking).
//
// internal/cost is a large, thoroughly unit-tested package — pricing, ledgers,
// attribution rollups, an async emitter. None of that is worth anything if no
// real request ever produces a record, and for most of this project's life none
// did: the package was complete and structurally unreachable from the pipeline.
//
// So these tests never construct a Ledger. They make HTTP requests and then ask
// the sink what it received. A metering seam that is wired only in a unit test
// passes every test in internal/cost and meters nothing in production.

type meteredHarness struct {
	server    *httptest.Server
	anthropic *mockprovider.Server
	openai    *mockprovider.Server
	sink      *cost.MemorySink
	cache     *cache.Cache
}

func newMeteredHarness(t *testing.T) *meteredHarness {
	t.Helper()

	primary := mockprovider.New()
	primary.ChunkDelay = time.Millisecond
	primaryURL := primary.Start()
	t.Cleanup(primaryURL.Close)

	secondary := mockprovider.New()
	secondary.ChunkDelay = time.Millisecond
	secondaryURL := secondary.Start()
	t.Cleanup(secondaryURL.Close)

	cfg := config.Defaults()
	cfg.Providers = map[string]config.Provider{
		"anthropic": {Type: "anthropic", BaseURL: primaryURL.URL},
		"openai":    {Type: "openai", BaseURL: secondaryURL.URL},
	}
	cfg.Models = map[string]config.Model{
		"chat-default": {Candidates: []config.Candidate{
			{Provider: "anthropic", Model: "claude-sonnet-5"},
			{Provider: "openai", Model: "gpt-5-mini"},
		}},
	}
	cfg.Server.StreamTimeouts = config.StreamTimeouts{
		TimeToFirstToken: 2 * time.Second,
		InterTokenIdle:   2 * time.Second,
		TotalDuration:    10 * time.Second,
	}
	cfg.Cost = cost.Config{
		Org: "acme",
		Pricing: cost.PricingConfig{
			Version:     "test-prices-v1",
			Currency:    "USD",
			PublishedAt: "2026-01-01T00:00:00Z",
			Rates: []cost.RateConfig{
				{
					Provider: "anthropic", Model: "claude-sonnet-5",
					InputPerMTok: "3.00", OutputPerMTok: "15.00",
					// Required: a row without an effective date cannot be
					// ordered against its predecessors, and a rate that cannot
					// be resolved by date cannot price history (15 §4.2).
					EffectiveFrom: "2026-01-01T00:00:00Z",
				},
				{
					Provider: "openai", Model: "gpt-5-mini",
					InputPerMTok: "0.25", OutputPerMTok: "2.00",
					EffectiveFrom: "2026-01-01T00:00:00Z",
				},
			},
		},
	}

	sink := cost.NewMemorySink(cost.PrincipalHierarchy...)
	meter, err := cost.NewMeter(cfg.Cost, sink)
	if err != nil {
		t.Fatalf("build meter: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = meter.Close(ctx)
	})

	cch := cache.New(cache.NewMemoryStore(), cache.DefaultPolicy())
	breaker := reliability.NewBreaker(cfg.Reliability.Breaker)

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: provider.NewRegistry(
			anthropic.New(anthropic.WithBaseURL(primaryURL.URL)),
			openai.New(openai.WithBaseURL(secondaryURL.URL)),
		),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash: devKeyHash,
			Principal: auth.Principal{
				Team: "platform", Product: "search", Environment: "prod", KeyID: "k1",
			},
		}})),
		Log:      slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Cache:    cch,
		Meter:    meter,
		Executor: reliability.NewExecutor(cfg.Reliability, breaker),
		Ready:    func() bool { return true },
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &meteredHarness{server: ts, anthropic: primary, openai: secondary, sink: sink, cache: cch}
}

func (h *meteredHarness) post(t *testing.T, body string) (*canonical.Response, int) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+devKey)

	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	var out canonical.Response
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode: %v (body %s)", err, raw)
		}
	}
	return &out, resp.StatusCode
}

// awaitRecords waits for the async emitter to deliver n records.
//
// Emission is off the request path by design (15 §10.1), so the response
// arrives BEFORE the record does. Polling the sink is the honest wait: a sleep
// would encode a guess about flush latency and an immediate assertion would be
// testing a race.
func (h *meteredHarness) awaitRecords(t *testing.T, n int) []cost.Record {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if recs := h.sink.Records(); len(recs) >= n {
			return recs
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("only %d metering record(s) arrived, want %d — the meter is not "+
		"reached from the request path", len(h.sink.Records()), n)
	return nil
}

const meteredBody = `{"model":"chat-default","messages":[{"role":"user","content":"What is the capital of France?"}]}`

// --- the gate ---------------------------------------------------------------

// TestEveryRequestProducesAnAttributableCostRecord is Phase 4's headline gate
// and Scenario C's answer: "which team spent what?"
func TestEveryRequestProducesAnAttributableCostRecord(t *testing.T) {
	h := newMeteredHarness(t)

	out, status := h.post(t, meteredBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}

	recs := h.awaitRecords(t, 1)
	rec := recs[0]

	// Attribution. Without these the record is a number nobody can act on —
	// 15 §1 is emphatic that attribution requires the caller's identity at the
	// moment of the request, because no later analysis recovers a dimension
	// that was never recorded.
	if rec.Principal.Team != "platform" || rec.Principal.Product != "search" ||
		rec.Principal.Environment != "prod" || rec.Principal.Org != "acme" {
		t.Errorf("principal = %+v, want the full attribution lineage", rec.Principal)
	}
	if rec.RequestID != out.Gateway.RequestID {
		t.Errorf("record request_id = %q, response = %q; the record cannot be "+
			"joined to the request that produced it", rec.RequestID, out.Gateway.RequestID)
	}

	// The physical target, distinct from the logical one the caller asked for.
	if rec.LogicalModel != "chat-default" {
		t.Errorf("logical model = %q, want chat-default", rec.LogicalModel)
	}
	if rec.PhysicalProvider != "anthropic" || rec.PhysicalModel != "claude-sonnet-5" {
		t.Errorf("physical target = %s/%s, want the concrete model that served it",
			rec.PhysicalProvider, rec.PhysicalModel)
	}

	// Real money, from the configured table, at a pinned version.
	if rec.ActualCost <= 0 {
		t.Errorf("actual cost = %v, want a priced figure", rec.ActualCost)
	}
	if rec.Currency != "USD" {
		t.Errorf("currency = %q, want USD", rec.Currency)
	}
	if rec.PricingVersion != "test-prices-v1" {
		t.Errorf("pricing version = %q; without it the figure cannot be reproduced",
			rec.PricingVersion)
	}

	// Provenance. An estimate must never be presented as provider-reported
	// (06 §4.1) — that is the error that would make the estimation-error metric
	// report its own bug as a provider discrepancy.
	if rec.UsageSource != cost.SourceProviderReported {
		t.Errorf("usage source = %q, want provider_reported for a completed unary call",
			rec.UsageSource)
	}
	if rec.InputTokens <= 0 || rec.OutputTokens <= 0 {
		t.Errorf("tokens = %d in / %d out, want the provider's reported counts",
			rec.InputTokens, rec.OutputTokens)
	}
	if !rec.IsTerminal || rec.AttemptOutcome != cost.OutcomeSuccess {
		t.Errorf("outcome = %q terminal=%v, want a terminal success",
			rec.AttemptOutcome, rec.IsTerminal)
	}
}

// TestSpendIsQueryablePerTeamAndProduct is the other half of Scenario C: the
// records must roll up, not merely exist.
func TestSpendIsQueryablePerTeamAndProduct(t *testing.T) {
	h := newMeteredHarness(t)

	const n = 3
	for i := 0; i < n; i++ {
		// Distinct prompts so the cache does not collapse them into one call.
		if _, status := h.post(t, `{"model":"chat-default","messages":[{"role":"user","content":"q`+
			string(rune('a'+i))+`"}]}`); status != http.StatusOK {
			t.Fatalf("request %d: status = %d", i, status)
		}
	}
	h.awaitRecords(t, n)

	team := h.sink.Spend(cost.Subject{Dimension: cost.DimTeam, ID: "platform"})
	if team.ActualCost <= 0 {
		t.Fatalf("team spend = %v, want the sum of %d requests", team.ActualCost, n)
	}
	if team.Records != n {
		t.Errorf("team record count = %d, want %d", team.Records, n)
	}
	if team.OutputTokens <= 0 {
		t.Errorf("team output tokens = %d, want the sum of what was generated", team.OutputTokens)
	}

	// A different team must not see this team's spend. Attribution that leaks
	// across tenants is worse than no attribution.
	other := h.sink.Spend(cost.Subject{Dimension: cost.DimTeam, ID: "some-other-team"})
	if other.ActualCost != 0 || other.Records != 0 {
		t.Errorf("unrelated team shows %+v, want zero", other)
	}
}

// TestAFailedAttemptIsStillMetered is the property that makes outage spend
// visible.
//
// 15 §2.1: "a timeout that fires after the provider streamed 400 tokens costs
// 400 tokens for an answer nobody saw." A meter that recorded only the winning
// attempt would report what the CALLER received rather than what the FLEET
// spent, and the gap between those two numbers is precisely the failover cost
// this project exists to surface.
func TestAFailedAttemptIsStillMetered(t *testing.T) {
	h := newMeteredHarness(t)
	h.anthropic.DefaultBehavior = mockprovider.BehaviorServerError

	out, status := h.post(t, meteredBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d; the healthy secondary should have served this", status)
	}
	if out.Gateway.ServedBy == nil || out.Gateway.ServedBy.Provider != "openai" {
		t.Fatalf("served_by = %+v, want the secondary", out.Gateway.ServedBy)
	}

	recs := h.awaitRecords(t, 2)

	// Counts are asserted as properties rather than as exact numbers, because
	// how many times the primary is RETRIED before failover is the retry
	// policy's business (11 §4) and not this test's. Pinning it here would make
	// a backoff tuning change look like a metering regression.
	var failed, succeeded int
	for _, r := range recs {
		switch r.AttemptOutcome {
		case cost.OutcomeSuccess:
			succeeded++
			if r.PhysicalProvider != "openai" {
				t.Errorf("the successful record names %q, want openai", r.PhysicalProvider)
			}
			if !r.IsTerminal {
				t.Error("the answering attempt is not marked terminal")
			}
		default:
			failed++
			if r.PhysicalProvider != "anthropic" {
				t.Errorf("the failed record names %q, want anthropic", r.PhysicalProvider)
			}
			if r.IsTerminal {
				t.Error("a failed-over attempt is marked terminal; it did not end the request")
			}
		}
	}
	if failed < 1 {
		t.Error("the failed attempt against the down provider was not metered, so " +
			"this outage looks free")
	}
	if succeeded != 1 {
		t.Errorf("terminal successes = %d, want exactly 1", succeeded)
	}

	// Every attempt of one request must be joinable, or per-request cost is not
	// a computable quantity.
	for _, r := range recs {
		if r.RequestID != recs[0].RequestID {
			t.Errorf("records span %d request ids; the attempts of one request "+
				"cannot be summed", 2)
			break
		}
	}
}

// TestAnErroredRequestIsStillMetered covers the case with no successful attempt
// at all. It is the period when spend visibility matters most and the easiest
// one to lose, because the error path is written to get an error to the caller
// and rarely thought of as a metering path.
func TestAnErroredRequestIsStillMetered(t *testing.T) {
	h := newMeteredHarness(t)
	h.anthropic.DefaultBehavior = mockprovider.BehaviorServerError
	h.openai.DefaultBehavior = mockprovider.BehaviorServerError

	if _, status := h.post(t, meteredBody); status != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 once every candidate is exhausted", status)
	}

	recs := h.awaitRecords(t, 2)
	for _, r := range recs {
		if r.AttemptOutcome == cost.OutcomeSuccess {
			t.Errorf("record for %s reports success on a fully failed request", r.PhysicalProvider)
		}
	}
}

// TestACacheHitMetersTheCostItAvoided turns "the cache saves money" from an
// assertion into a measurement (FR-COST-005, 15 §6.1).
func TestACacheHitMetersTheCostItAvoided(t *testing.T) {
	h := newMeteredHarness(t)

	// temperature 0 opts into caching; 07 §4.3 refuses to cache a sampled
	// generation without one.
	const body = `{"model":"chat-default","cache":{"mode":"allow"},"temperature":0,` +
		`"messages":[{"role":"user","content":"What is the capital of France?"}]}`

	if _, status := h.post(t, body); status != http.StatusOK {
		t.Fatal("seed request failed")
	}
	waitFor(t, 2*time.Second, func() bool {
		r, _ := h.post(t, body)
		return r.Gateway.Cache.Outcome == "hit"
	})

	var hit *cost.Record
	for _, r := range h.sink.Records() {
		if r.CacheOutcome.IsHit() {
			rec := r
			hit = &rec
			break
		}
	}
	if hit == nil {
		waitFor(t, 2*time.Second, func() bool {
			for _, r := range h.sink.Records() {
				if r.CacheOutcome.IsHit() {
					rec := r
					hit = &rec
					return true
				}
			}
			return false
		})
	}
	if hit == nil {
		t.Fatal("no cache-hit record was metered; cache savings are unmeasurable")
	}

	if hit.AvoidedCost <= 0 {
		t.Errorf("avoided cost = %v, want the priced counterfactual — without it "+
			"\"near-zero cost\" is not a saving, just a number", hit.AvoidedCost)
	}
	if hit.ActualCost >= hit.AvoidedCost {
		t.Errorf("a cache hit cost %v and avoided %v; a hit must cost less than the "+
			"call it replaced", hit.ActualCost, hit.AvoidedCost)
	}
	if hit.PhysicalProvider == "" {
		t.Error("the hit record names no target, so there was no rate to price against")
	}
}

// TestTheResponseReportsTheMeteredCost closes the loop for the caller. A record
// only FinOps can see answers the org's question; the caller's own cost belongs
// on their own response (05 §6.4).
func TestTheResponseReportsTheMeteredCost(t *testing.T) {
	h := newMeteredHarness(t)

	out, status := h.post(t, meteredBody)
	if status != http.StatusOK {
		t.Fatalf("status = %d", status)
	}

	if out.Usage.EstimatedCost == nil {
		t.Fatal("the response carries no cost; the caller cannot see what they spent")
	}
	if out.Usage.EstimatedCost.Currency != "USD" {
		t.Errorf("currency = %q, want USD", out.Usage.EstimatedCost.Currency)
	}
	if out.Usage.EstimatedCost.Amount == "" || out.Usage.EstimatedCost.Amount == "0" {
		t.Errorf("amount = %q, want a real figure", out.Usage.EstimatedCost.Amount)
	}
	// A completed unary call was priced from provider-reported usage, so this
	// figure is metered rather than estimated. Labelling a metered figure as an
	// estimate would be the mirror of 06 §4.1's error and just as misleading.
	if out.Usage.EstimatedCost.IsEstimate {
		t.Error("a provider-reported, fully-priced call is reported as an estimate")
	}
}
