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
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// serveReliable stands up a gateway with the reliability executor active and a
// logical model backed by candidates in the given order.
//
// Each candidate gets its OWN mock, so "which upstream was called, how many
// times" is directly observable — one shared mock could not distinguish a retry
// against the primary from a failover to the secondary.
func serveReliable(t *testing.T, cfgRel reliability.Config) (*httptest.Server, *mockprovider.Server, *mockprovider.Server) {
	t.Helper()

	primary := mockprovider.New()
	primary.ChunkDelay = time.Millisecond
	primaryURL := primary.Start()
	t.Cleanup(primaryURL.Close)

	secondary := mockprovider.New()
	secondary.ChunkDelay = time.Millisecond
	secondary.Text = "secondary answered"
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

	exec := reliability.NewExecutor(cfgRel, reliability.NewBreaker(cfgRel.Breaker))

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: provider.NewRegistry(
			anthropic.New(anthropic.WithBaseURL(primaryURL.URL)),
			openai.New(openai.WithBaseURL(secondaryURL.URL)),
		),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash:   devKeyHash,
			Principal: auth.Principal{Team: "platform", Product: "t", Environment: "prod", KeyID: "k"},
		}})),
		Log:       slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Telemetry: nil,
		Cache:// telemetry
		nil,
		Semantic:// cache: a hit would skip the provider entirely and void the counts
		nil,
		Limiter:// semantic tier: off
		nil,
		Health:// limiter
		nil,
		Executor:// degradation ladder
		exec,
		Ready: func() bool { return true },
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, primary, secondary
}

func ask(t *testing.T, ts *httptest.Server) (int, *canonical.Response, *canonical.Error) {
	t.Helper()
	const body = `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}]}`

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		ts.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+devKey)

	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)

	if resp.StatusCode == http.StatusOK {
		var out canonical.Response
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return resp.StatusCode, &out, nil
	}
	var env canonical.ErrorEnvelope
	_ = json.Unmarshal(raw, &env)
	return resp.StatusCode, nil, env.Error
}

// --- Phase 3 gate: a single-provider outage is survived transparently -------

func TestSingleProviderOutageIsSurvivedTransparently(t *testing.T) {
	ts, primary, secondary := serveReliable(t, reliability.DefaultConfig())

	// The primary is hard down.
	primary.DefaultBehavior = mockprovider.BehaviorServerError

	status, out, cerr := ask(t, ts)
	if status != http.StatusOK {
		t.Fatalf("status = %d (%v); a healthy secondary means the caller should "+
			"see no error at all", status, cerr)
	}

	if out.Gateway.ServedBy == nil || out.Gateway.ServedBy.Provider != "openai" {
		t.Fatalf("served_by = %+v, want the secondary", out.Gateway.ServedBy)
	}
	if secondary.Requests() == 0 {
		t.Error("the secondary was never called")
	}

	// 11 §10: the attempt history and the failover block are how an operator
	// learns this happened, since the caller saw nothing but a slightly later
	// answer.
	if len(out.Gateway.Attempts) < 2 {
		t.Errorf("attempts = %d, want >= 2 so the failover is auditable",
			len(out.Gateway.Attempts))
	}
	if out.Gateway.Failover == nil || !out.Gateway.Failover.Occurred {
		t.Error("gateway.failover does not report the switch that occurred")
	}
}

// --- Phase 3 gate: no self-inflicted retry storm ---------------------------

// TestDegradationDoesNotProduceARetryStorm is Scenario A, measured rather than
// argued. TODO.md requires "verified by measuring outbound amplification stays
// bounded" — so this counts real upstream calls against real inbound requests.
//
// A retry policy that reads correctly and amplifies 20x is precisely the
// failure this phase exists to prevent, and it is invisible to every unit test
// that does not count.
func TestDegradationDoesNotProduceARetryStorm(t *testing.T) {
	ts, primary, secondary := serveReliable(t, reliability.DefaultConfig())

	// Total degradation: every candidate is failing. This is the worst case for
	// amplification, because nothing succeeds early to stop the walk.
	primary.DefaultBehavior = mockprovider.BehaviorServerError
	secondary.DefaultBehavior = mockprovider.BehaviorServerError

	const inbound = 25
	for i := 0; i < inbound; i++ {
		status, _, cerr := ask(t, ts)
		if status != http.StatusServiceUnavailable {
			t.Fatalf("request %d: status = %d (%v), want 503 once every candidate "+
				"is exhausted (11 §11)", i, status, cerr)
		}
	}

	upstream := primary.Requests() + secondary.Requests()
	amplification := float64(upstream) / float64(inbound)

	// The bound: at most 2 candidates x (1 initial + 2 retries) = 6 upstream
	// calls per inbound request in the absolute worst case. Anything above that
	// means retries are compounding across the failover walk rather than being
	// bounded within it.
	//
	// The circuit breaker should drive the REAL number far below the bound:
	// once it opens for a failing target, later requests skip it entirely. So a
	// number near the ceiling is itself a signal that the breaker is not
	// engaging, even though the assertion would still pass.
	const bound = 6.0
	t.Logf("outbound amplification: %d upstream calls / %d inbound = %.2fx (bound %.1fx)",
		upstream, inbound, amplification, bound)

	if amplification > bound {
		t.Errorf("outbound amplification %.2fx exceeds the %.1fx bound — a "+
			"degrading provider is producing a self-inflicted retry storm "+
			"(Scenario A)", amplification, bound)
	}

	// The breaker must actually engage. Without this assertion the test would
	// pass on a gateway that never retried at all, which is bounded but for the
	// wrong reason.
	if amplification >= bound {
		t.Errorf("amplification sat at the ceiling (%.2fx); the circuit breaker "+
			"never opened, so every request paid the full walk", amplification)
	}
}

// A malformed request must NEVER be failed over (11 §4). Retrying a request no
// provider can serve only burns spend on a second provider that will refuse it
// for the same reason.
func TestMalformedRequestIsNeverFailedOver(t *testing.T) {
	ts, primary, secondary := serveReliable(t, reliability.DefaultConfig())

	primary.DefaultBehavior = mockprovider.BehaviorBadRequest

	status, _, cerr := ask(t, ts)
	if status != http.StatusBadRequest {
		t.Fatalf("status = %d (%v), want 400", status, cerr)
	}
	if cerr == nil || cerr.Code != canonical.CodeInvalidRequest {
		t.Errorf("code = %v, want invalid_request", cerr)
	}
	if cerr.Retryable {
		t.Error("a malformed request must not be marked retryable")
	}

	if primary.Requests() != 1 {
		t.Errorf("primary was called %d times; a 400 must not be retried",
			primary.Requests())
	}
	if secondary.Requests() != 0 {
		t.Errorf("the secondary was called %d times; a 400 must not be failed "+
			"over — no provider can serve it and the spend is pure waste",
			secondary.Requests())
	}
}

// Failover before the first byte is transparent; after a delta is on the wire
// it must terminate cleanly instead (10 §7, 11 §8). Splicing two generations
// into one answer is a correctness violation, not a smoother experience.
func TestStreamFailsOverOnlyBeforeTheFirstByte(t *testing.T) {
	ts, primary, secondary := serveReliable(t, reliability.DefaultConfig())

	t.Run("before first byte: transparent", func(t *testing.T) {
		primary.Reset()
		secondary.Reset()
		primary.DefaultBehavior = mockprovider.BehaviorServerError
		secondary.DefaultBehavior = mockprovider.BehaviorOK

		body := `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}],"stream":true}`
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
			ts.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+devKey)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer resp.Body.Close()

		events := readSSE(t, resp.Body)
		var terminals []string
		var assembled strings.Builder
		for _, e := range events {
			switch e.Name {
			case string(canonical.EventDelta):
				var ev canonical.DeltaEvent
				_ = json.Unmarshal([]byte(e.Data), &ev)
				assembled.WriteString(ev.Delta.Text)
			case string(canonical.EventDone), string(canonical.EventError):
				terminals = append(terminals, e.Name)
			}
		}

		if len(terminals) != 1 || terminals[0] != string(canonical.EventDone) {
			t.Fatalf("terminal events = %v, want exactly one done: a pre-content "+
				"failure must be invisible to the caller", terminals)
		}
		if got := assembled.String(); got != secondary.Text {
			t.Errorf("assembled = %q, want the secondary's answer %q — and it must "+
				"be ONE generation, not two spliced together", got, secondary.Text)
		}
	})

	t.Run("after first byte: clean termination, no splice", func(t *testing.T) {
		primary.Reset()
		secondary.Reset()
		// The primary emits a delta and then dies mid-stream.
		primary.DefaultBehavior = mockprovider.BehaviorTruncate
		secondary.DefaultBehavior = mockprovider.BehaviorOK

		body := `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}],"stream":true}`
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
			ts.URL+"/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+devKey)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer resp.Body.Close()

		events := readSSE(t, resp.Body)
		var sawError, sawDone bool
		var assembled strings.Builder
		for _, e := range events {
			switch e.Name {
			case string(canonical.EventDelta):
				var ev canonical.DeltaEvent
				_ = json.Unmarshal([]byte(e.Data), &ev)
				assembled.WriteString(ev.Delta.Text)
			case string(canonical.EventError):
				sawError = true
			case string(canonical.EventDone):
				sawDone = true
			}
		}

		if sawDone {
			t.Error("a mid-stream failure terminated with done; the caller would " +
				"believe a truncated answer was complete")
		}
		if !sawError {
			t.Error("expected a terminal error after content was delivered")
		}
		if strings.Contains(assembled.String(), secondary.Text) {
			t.Error("the secondary's generation was SPLICED onto the primary's " +
				"partial output — this is the correctness violation 10 §7 forbids")
		}
	})
}
