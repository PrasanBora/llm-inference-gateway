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
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
	"github.com/PrasanBora/llm-inference-gateway/internal/routing"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// These tests answer one question the routing package's own tests cannot: is the
// router REACHED, and does its decision actually move traffic?
//
// The unit tests prove the router ranks correctly given signals. They would all
// still pass if RoutingStage ignored the router entirely — which is precisely
// the failure mode that left the semantic cache unreachable for most of this
// project's life. So each test here is built so the intelligent decision and the
// configured-order decision point at DIFFERENT providers, and then observes
// which one actually got the request.

type routedHarness struct {
	server    *httptest.Server
	anthropic *mockprovider.Server
	openai    *mockprovider.Server
	breaker   *reliability.Breaker
}

// newRoutedHarness stands up a gateway whose pool lists anthropic FIRST, so
// configured order and any cost-aware order disagree by construction.
func newRoutedHarness(t *testing.T, prices *fakePriceTable, mut ...func(*routing.Policy)) *routedHarness {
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

	pol := routing.Policy{
		Strategy: routing.StrategyCheapest,
		Candidates: []routing.Candidate{
			{Provider: "anthropic", Model: "claude-sonnet-5"},
			{Provider: "openai", Model: "gpt-5-mini"},
		},
	}
	for _, m := range mut {
		m(&pol)
	}
	cfg.Routing = routing.Policies{
		Version:       1,
		LogicalModels: map[string]routing.Policy{"chat-default": pol},
	}

	registry := provider.NewRegistry(
		anthropic.New(anthropic.WithBaseURL(primaryURL.URL)),
		openai.New(openai.WithBaseURL(secondaryURL.URL)),
	)

	compiled, err := routing.Compile(cfg.Routing, routing.CompileOptions{
		Version: cfg.Version, Caps: registry,
	})
	if err != nil {
		t.Fatalf("compile routing policy: %v", err)
	}

	breaker := reliability.NewBreaker(cfg.Reliability.Breaker)
	sig := routing.Signals{
		Capabilities: registry,
		Health:       routing.NewBreakerHealth(breaker),
	}
	if prices != nil {
		sig.Prices = prices
	}

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: registry,
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash:   devKeyHash,
			Principal: auth.Principal{Team: "platform", Product: "t", Environment: "prod", KeyID: "k"},
		}})),
		Log:    slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Router: routing.NewRouter(routing.NewHolder(compiled), sig, nil),
		// The executor is what WALKS the plan. Without it ProviderStage takes
		// the single-attempt path, and a plan with three entries would be
		// indistinguishable from a plan with one.
		Executor: reliability.NewExecutor(cfg.Reliability, breaker),
		Ready:    func() bool { return true },
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &routedHarness{server: ts, anthropic: primary, openai: secondary, breaker: breaker}
}

// fakePriceTable is a static price source. The real one reads cost.Store; this
// exists so a test can state "openai is 10x cheaper" as a fact rather than
// arranging a price document to imply it.
type fakePriceTable map[string]routing.Price

func (f fakePriceTable) Price(t routing.Target) (routing.Price, bool) {
	p, ok := f[t.Provider]
	return p, ok
}

func priceTable(t *testing.T, anthropicIn, openaiIn string) *fakePriceTable {
	t.Helper()
	row := func(perMTok string) routing.Price {
		m, err := cost.ParseMoney(perMTok)
		if err != nil {
			t.Fatalf("parse %q: %v", perMTok, err)
		}
		return routing.Price{
			Rate:    cost.Rate{Unit: cost.UnitToken, InputPerMTok: m, OutputPerMTok: m},
			Version: "test-prices",
			AsOf:    time.Now(),
		}
	}
	tbl := fakePriceTable{"anthropic": row(anthropicIn), "openai": row(openaiIn)}
	return &tbl
}

func (h *routedHarness) ask(t *testing.T) *canonical.Response {
	t.Helper()
	const body = `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}]}`

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+devKey)

	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, raw)
	}
	var out canonical.Response
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return &out
}

// --- Phase 6 gate: the router's decision moves real traffic -----------------

// TestCostAwareRoutingSendsTrafficToTheCheaperProvider is the reachability gate.
//
// The pool lists anthropic first. Configured order therefore says anthropic;
// the price table says openai is 12x cheaper. Only one of those can be observed
// at the mock, and which one it is answers "is the router wired?" without any
// reference to the router's internals.
func TestCostAwareRoutingSendsTrafficToTheCheaperProvider(t *testing.T) {
	h := newRoutedHarness(t, priceTable(t, "3.00", "0.25"))

	out := h.ask(t)

	if h.openai.Requests() != 1 || h.anthropic.Requests() != 0 {
		t.Fatalf("anthropic got %d requests and openai %d; the pool's configured "+
			"order won, so the router is not reached from the pipeline",
			h.anthropic.Requests(), h.openai.Requests())
	}
	if out.Gateway.ServedBy == nil || out.Gateway.ServedBy.Provider != "openai" {
		t.Errorf("served_by = %+v, want the cheaper provider", out.Gateway.ServedBy)
	}
}

// TestReversingThePriceTableReversesTheRoute is the control.
//
// The previous test would also pass if something unrelated always preferred
// openai — a stable bug is indistinguishable from a correct decision when only
// one input is ever tried. Flipping the prices and requiring the answer to flip
// is what rules that out.
func TestReversingThePriceTableReversesTheRoute(t *testing.T) {
	h := newRoutedHarness(t, priceTable(t, "0.25", "3.00"))

	h.ask(t)

	if h.anthropic.Requests() != 1 || h.openai.Requests() != 0 {
		t.Errorf("anthropic got %d and openai %d; the route did not follow the "+
			"price table when it was reversed", h.anthropic.Requests(), h.openai.Requests())
	}
}

// TestAnOpenCircuitOverridesTheCheapestChoiceEndToEnd is 08 §3's central claim,
// observed at the mock rather than in the funnel: a preference (cost) may never
// overrule a constraint (health).
func TestAnOpenCircuitOverridesTheCheapestChoiceEndToEnd(t *testing.T) {
	h := newRoutedHarness(t, priceTable(t, "3.00", "0.25"))

	// Open the cheap provider's circuit through the breaker's own operator
	// control. Using the REAL breaker rather than injecting a health verdict is
	// the point of this test: it proves the router reads the same breaker the
	// reliability layer writes, which is what stops the two layers from holding
	// different opinions about who is down.
	//
	// Force rather than a loop of induced failures because the assertion is
	// about routing's reaction to an open circuit, not about the threshold that
	// opens one — 12 §4 owns that, and its own tests prove it.
	key := reliability.Key{Provider: "openai", Model: "gpt-5-mini"}
	h.breaker.Force(key, reliability.StateOpen, time.Minute)
	if got := h.breaker.State(key); got != reliability.StateOpen {
		t.Fatalf("breaker state = %v, want open — the fixture did not trip it", got)
	}

	before := h.anthropic.Requests()
	out := h.ask(t)

	if h.anthropic.Requests() != before+1 {
		t.Errorf("anthropic got %d new requests, want 1 — the router planned for a "+
			"target with an OPEN circuit because it was cheapest",
			h.anthropic.Requests()-before)
	}
	if out.Gateway.ServedBy == nil || out.Gateway.ServedBy.Provider != "anthropic" {
		t.Errorf("served_by = %+v, want the healthy provider", out.Gateway.ServedBy)
	}
}

// TestAPinnedTargetIsHonoredEndToEnd covers the operator's manual override,
// which is the control that most needs to work during an incident and is
// therefore worth asserting outside the unit tests.
func TestAPinnedTargetIsHonoredEndToEnd(t *testing.T) {
	h := newRoutedHarness(t, priceTable(t, "3.00", "0.25"), func(p *routing.Policy) {
		// Pin the EXPENSIVE provider, so honoring the pin is observable.
		p.Pin = &routing.Candidate{Provider: "anthropic", Model: "claude-sonnet-5"}
	})

	h.ask(t)

	if h.anthropic.Requests() != 1 {
		t.Errorf("anthropic got %d requests, want 1 — the pin was ignored in favor "+
			"of the cheaper target", h.anthropic.Requests())
	}
}

// TestTheRouterStillPlansAFullFailoverOrder guards the property that makes the
// router safe to put in front of the reliability layer: it produces a PLAN, not
// a pick. A router that returned only its winner would silently remove failover.
func TestTheRouterStillPlansAFullFailoverOrder(t *testing.T) {
	h := newRoutedHarness(t, priceTable(t, "3.00", "0.25"))

	// The cheap winner is hard down but its circuit is closed, so routing plans
	// for it and the reliability layer discovers the failure. Falling through to
	// anthropic is only possible if the plan had more than one entry.
	h.openai.DefaultBehavior = mockprovider.BehaviorServerError

	out := h.ask(t)

	if out.Gateway.ServedBy == nil || out.Gateway.ServedBy.Provider != "anthropic" {
		t.Fatalf("served_by = %+v; the request was not failed over, so the router "+
			"handed down a single target rather than an ordered plan",
			out.Gateway.ServedBy)
	}
	if len(out.Gateway.Attempts) < 2 {
		t.Errorf("attempts = %d, want >= 2 so the failover is auditable",
			len(out.Gateway.Attempts))
	}
}
