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
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/gemini"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// allProviderRegistry builds every adapter against one mock, which serves all
// three wire formats on the providers' real paths.
func allProviderRegistry(baseURL string) *provider.Registry {
	return provider.NewRegistry(
		anthropic.New(anthropic.WithBaseURL(baseURL)),
		openai.New(openai.WithBaseURL(baseURL)),
		gemini.New(gemini.WithBaseURL(baseURL)),
	)
}

// serveWith stands up a gateway whose single logical model points at exactly one
// concrete candidate — the config change under test.
func serveWith(t *testing.T, baseURL string, cand config.Candidate) *httptest.Server {
	t.Helper()

	cfg := config.Defaults()
	cfg.Providers = map[string]config.Provider{
		"anthropic": {Type: "anthropic", BaseURL: baseURL},
		"openai":    {Type: "openai", BaseURL: baseURL},
		"gemini":    {Type: "gemini", BaseURL: baseURL},
	}
	cfg.Models = map[string]config.Model{
		"chat-default": {Candidates: []config.Candidate{cand}},
	}
	cfg.Server.StreamTimeouts = config.StreamTimeouts{
		TimeToFirstToken: 2 * time.Second,
		InterTokenIdle:   2 * time.Second,
		TotalDuration:    10 * time.Second,
	}

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: allProviderRegistry(baseURL),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash: devKeyHash,
			Principal: auth.Principal{
				Team: "platform", Product: "test", Environment: "development", KeyID: "k",
			},
		}})),
		Log:       slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Telemetry: nil,
		Cache:// telemetry disabled
		nil,
		Semantic:// cache disabled: a hit would mask which provider answered
		nil,
		Limiter:// semantic tier: off
		nil,
		Health:// limiter disabled: LimiterStage is a pass-through
		nil,
		Executor:// degradation ladder: none wired in tests
		nil,
		Ready:// reliability executor: single-attempt path
		func() bool { return true },
	})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

// migrationCandidates are the same logical model backed three different ways.
var migrationCandidates = []config.Candidate{
	{Provider: "anthropic", Model: "claude-sonnet-5"},
	{Provider: "openai", Model: "gpt-5-mini"},
	{Provider: "gemini", Model: "gemini-2.5-flash"},
}

// TestSwitchingProviderBehindALogicalModelIsAConfigChangeOnly is the Scenario E
// gate: "Switching the physical provider behind a logical model is a config
// change with zero caller-code change."
//
// The test's structure IS the assertion. The request bytes are a single const
// declared once and never varied; only the config differs between iterations.
// If serving it against a different provider required any change to what the
// caller sends, this test could not be written this way.
func TestSwitchingProviderBehindALogicalModelIsAConfigChangeOnly(t *testing.T) {
	mock := mockprovider.New()
	mock.ChunkDelay = time.Millisecond
	upstream := mock.Start()
	defer upstream.Close()

	// One request. Byte-identical across every provider below.
	const callerRequest = `{
		"model": "chat-default",
		"messages": [
			{"role": "system", "content": "You are a terse assistant."},
			{"role": "user", "content": "What is the capital of France?"}
		],
		"max_tokens": 256
	}`

	type observed struct {
		provider     string
		model        string
		logicalModel string
		content      string
		finish       canonical.FinishReason
		role         canonical.Role
		object       string
		hasUsage     bool
	}

	results := make([]observed, 0, len(migrationCandidates))

	for _, cand := range migrationCandidates {
		t.Run(cand.Provider, func(t *testing.T) {
			ts := serveWith(t, upstream.URL, cand)

			req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
				ts.URL+"/v1/chat/completions", strings.NewReader(callerRequest))
			if err != nil {
				t.Fatalf("build request: %v", err)
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+devKey)

			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer resp.Body.Close()

			if resp.StatusCode != http.StatusOK {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status = %d against %s: %s", resp.StatusCode, cand.Provider, body)
			}

			var out canonical.Response
			if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
				t.Fatalf("decode: %v", err)
			}

			if out.Gateway.ServedBy == nil {
				t.Fatal("served_by is nil; cannot verify which provider answered")
			}
			// The config change must actually have taken effect, or this test
			// would pass by never switching providers at all.
			if out.Gateway.ServedBy.Provider != cand.Provider {
				t.Fatalf("served_by.provider = %q, want %q — the config change did "+
					"not take effect", out.Gateway.ServedBy.Provider, cand.Provider)
			}
			if len(out.Choices) == 0 {
				t.Fatal("no choices returned")
			}

			var content string
			if out.Choices[0].Message.Content != nil {
				content = *out.Choices[0].Message.Content
			}

			results = append(results, observed{
				provider:     out.Gateway.ServedBy.Provider,
				model:        out.Gateway.ServedBy.Model,
				logicalModel: out.Model,
				content:      content,
				finish:       out.Choices[0].FinishReason,
				role:         out.Choices[0].Message.Role,
				object:       out.Object,
				hasUsage:     out.Usage.TotalTokens > 0,
			})
		})
	}

	if len(results) != len(migrationCandidates) {
		t.Fatalf("only %d/%d providers answered", len(results), len(migrationCandidates))
	}

	// Everything the CALLER codes against must be identical across providers.
	// 05 §6.5 draws the line precisely: the gateway block is for observation,
	// the rest is contract. So served_by is expected to differ and everything
	// else is not.
	ref := results[0]
	for _, got := range results[1:] {
		if got.logicalModel != ref.logicalModel {
			t.Errorf("%s: model = %q, want the logical id %q — a caller must never "+
				"see the concrete model leak into the contract field",
				got.provider, got.logicalModel, ref.logicalModel)
		}
		if got.object != ref.object {
			t.Errorf("%s: object = %q, want %q", got.provider, got.object, ref.object)
		}
		if got.role != ref.role {
			t.Errorf("%s: role = %q, want %q", got.provider, got.role, ref.role)
		}
		if got.finish != ref.finish {
			t.Errorf("%s: finish_reason = %q, want %q — a caller branching on this "+
				"must not have to know who answered", got.provider, got.finish, ref.finish)
		}
		if got.content != ref.content {
			t.Errorf("%s: content differs from %s", got.provider, ref.provider)
		}
		if got.hasUsage != ref.hasUsage {
			t.Errorf("%s: usage reporting differs from %s", got.provider, ref.provider)
		}

		// The one field that MUST differ — otherwise the migration did nothing.
		if got.model == ref.model {
			t.Errorf("%s and %s report the same concrete model %q; the candidates "+
				"are not actually distinct", got.provider, ref.provider, got.model)
		}
	}
}

// A capability mismatch must produce the defined, predictable behavior — a clear
// reject — and never a leaked vendor error (Phase 2 gate).
//
// The instructive part is that the SAME request is valid on two of these
// providers and refused on the third, purely from declared capabilities:
// current Claude models reject temperature outright, so the Anthropic adapter
// declares CapSamplingParams false while OpenAI and Gemini declare it true.
func TestCapabilityMismatchRejectsPredictablyAcrossProviders(t *testing.T) {
	mock := mockprovider.New()
	upstream := mock.Start()
	defer upstream.Close()

	const withTemperature = `{"model":"chat-default","temperature":0.7,` +
		`"messages":[{"role":"user","content":"Hi"}]}`

	expect := map[string]int{
		"anthropic": http.StatusUnprocessableEntity, // declares sampling_params false
		"openai":    http.StatusOK,
		"gemini":    http.StatusOK,
	}

	for _, cand := range migrationCandidates {
		t.Run(cand.Provider, func(t *testing.T) {
			ts := serveWith(t, upstream.URL, cand)

			req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
				ts.URL+"/v1/chat/completions", strings.NewReader(withTemperature))
			req.Header.Set("Authorization", "Bearer "+devKey)
			resp, err := ts.Client().Do(req)
			if err != nil {
				t.Fatalf("request: %v", err)
			}
			defer resp.Body.Close()

			body, _ := io.ReadAll(resp.Body)
			want := expect[cand.Provider]
			if resp.StatusCode != want {
				t.Fatalf("status = %d, want %d; body = %s", resp.StatusCode, want, body)
			}

			if want != http.StatusOK {
				var env canonical.ErrorEnvelope
				if err := json.Unmarshal(body, &env); err != nil {
					t.Fatalf("error body is not the canonical envelope: %v", err)
				}
				if env.Error.Code != canonical.CodeCapabilityUnsupported {
					t.Errorf("code = %q, want capability_unsupported", env.Error.Code)
				}
				// Never a leaked vendor error. The refusal must be the gateway's
				// own typed vocabulary, not the provider's prose.
				for _, vendorish := range []string{"anthropic", "claude", "x-api-key", "input_schema"} {
					if strings.Contains(strings.ToLower(string(body)), vendorish) {
						t.Errorf("the error body leaks vendor detail %q: %s", vendorish, body)
					}
				}
			}
		})
	}
}
