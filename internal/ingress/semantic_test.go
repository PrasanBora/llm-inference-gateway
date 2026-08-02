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
	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/classify"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// These tests exercise the SEAM, not the tier. Whether the semantic cache
// classifies correctly is settled in internal/cache/semantic, over ~50 tests
// with an adversarial embedder. What is only observable from here is whether the
// pipeline can reach it at all — and for most of this project's life the answer
// was no, because nothing assigned a workload class and semantic.Policy
// .SafeClasses is an allowlist that an empty class can never satisfy.
//
// A unit-tested tier that no request can reach is the failure these tests exist
// to make loud.

const semanticClass = "faq"

type semanticHarness struct {
	server   *httptest.Server
	mock     *mockprovider.Server
	semantic *semantic.Cache
}

// newSemanticHarness builds the gateway the way cmd/gateway does: from a
// config.Config, through semantic.Config's own constructors. Handing the server
// a hand-built semantic.Cache would test the pipeline while leaving the
// config→runtime path — the half that was actually broken — unexercised.
func newSemanticHarness(t *testing.T, rules []classify.Rule) *semanticHarness {
	t.Helper()

	mock := mockprovider.New()
	mock.ChunkDelay = time.Millisecond
	upstream := mock.Start()
	t.Cleanup(upstream.Close)

	cfg := config.Defaults()
	cfg.Providers = map[string]config.Provider{
		"openai": {Type: "openai", BaseURL: upstream.URL},
	}
	cfg.Models = map[string]config.Model{
		"chat-default": {
			Candidates: []config.Candidate{{Provider: "openai", Model: "gpt-5-mini"}},
		},
	}
	cfg.Classification = classify.Policy{Rules: rules}
	cfg.Cache.Enabled = true
	cfg.Cache.Semantic = semantic.Config{
		Enabled:     true,
		SafeClasses: []string{semanticClass},

		// τ and its budget travel together, with a calibration ref, because the
		// tier refuses to serve on a threshold nobody can defend (FR-CACHE-010).
		SimilarityThreshold: semantic.DefaultMinSimilarity,
		FalsePositiveBudget: semantic.DefaultFalsePositiveBudget,
		CalibrationRef:      "ingress-integration-test",
		MeasuredNegatives:   70,

		Embedder: semantic.EmbedderConfig{Kind: "fake"},
		Index:    semantic.IndexConfig{Kind: "memory"},
	}

	// The config must be valid on its own terms. This is not ceremony: the
	// safe-class cross-check added to Config.Validate would fail here if the
	// rules below stopped assigning the class the tier allowlists, which is
	// exactly the drift these tests guard.
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}

	embedder, err := cfg.Cache.Semantic.NewEmbedder(nil)
	if err != nil {
		t.Fatalf("embedder: %v", err)
	}
	index, err := cfg.Cache.Semantic.NewIndex(nil)
	if err != nil {
		t.Fatalf("index: %v", err)
	}
	sem := semantic.New(embedder, index, cfg.Cache.Semantic.Policy())
	if ready, err := sem.Ready(); !ready {
		t.Fatalf("semantic tier not ready: %v", err)
	}

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: provider.NewRegistry(openai.New(openai.WithBaseURL(upstream.URL))),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash: devKeyHash,
			Principal: auth.Principal{
				Team: "support", Product: "helpdesk", Environment: "prod", KeyID: "local-dev",
			},
		}})),
		Log:       slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Telemetry: nil,
		Cache:// telemetry disabled
		cache.New(cache.NewMemoryStore(), cache.DefaultPolicy()),
		Semantic: sem,
		Limiter:  nil,
		Health:// limiter disabled: LimiterStage is a pass-through
		nil,
		Executor:// degradation ladder: none wired in tests
		nil,
		Ready:// reliability executor: single-attempt path
		func() bool { return true },
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return &semanticHarness{server: ts, mock: mock, semantic: sem}
}

// faqRules classify this harness's principal into the semantic-eligible class.
func faqRules() []classify.Rule {
	return []classify.Rule{{
		Class: semanticClass,
		Match: classify.Match{Teams: []string{"support"}, Environments: []string{"prod"}},
	}}
}

func (h *semanticHarness) ask(t *testing.T, prompt string) *canonical.Response {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"model":    "chat-default",
		"messages": []map[string]string{{"role": "user", "content": prompt}},
		// temperature 0 is what makes this request cacheable AT ALL, and it is
		// the semantic tier — not the exact one — that forces the choice.
		//
		// 07 §4.3 refuses to cache a sampled generation without an opt-in, and
		// the exact tier accepts a caller's `cache: allow` as that opt-in. The
		// semantic floor deliberately does NOT (floor.go): a caller may consent
		// to being served their own earlier answer, but not to being served
		// someone else's merely-similar one. So the directive below is enough
		// for the exact tier and the temperature is what the semantic tier
		// requires — without it the tier refuses with `semantic_sampled` and
		// this file would be testing nothing.
		//
		// That in turn is why this harness uses the openai adapter: the
		// anthropic one declares CapSamplingParams false, because current Claude
		// models reject temperature outright.
		"temperature": 0,
		"cache":       map[string]string{"mode": "allow"},
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(string(body)))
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

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body = %s", resp.StatusCode, raw)
	}
	var out canonical.Response
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("decode: %v (body %s)", err, raw)
	}
	return &out
}

// awaitIndexed waits for the write-behind that populates the semantic index.
//
// The write is deliberately off the response path (04 §5.3), so the answer
// reaches the caller BEFORE the index has it. Polling the observable outcome —
// does a near-identical question hit? — is the honest wait: a sleep would encode
// a guess about write latency, and asserting immediately would test a race.
func (h *semanticHarness) awaitIndexed(t *testing.T, upstreamCalls int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if h.semantic.Metrics().Snapshot().Indexed > 0 {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("the semantic index was never written after %d upstream call(s); "+
		"the write-behind at egress is not wired", upstreamCalls)
}

// --- the gate: a semantically-equivalent question is served without an upstream call

// TestSemanticTierServesAParaphraseWithoutCallingUpstream is the reachability
// gate. Everything else in this file is a way for it to fail informatively.
//
// The second prompt differs from the first only in whitespace and case. That is
// deliberately the WEAKEST paraphrase that still separates the tiers, and it is
// chosen for a reason rather than for convenience: the exact key does not
// normalize whitespace (cache/key.go) while the semantic intent text does
// (semantic/intent.go), so this pair is an exact MISS and a semantic HIT by
// construction. A stronger paraphrase would also be testing how good the fake
// embedder is, which is not what this file is for and which the shipped τ of
// 0.99 would refuse anyway.
func TestSemanticTierServesAParaphraseWithoutCallingUpstream(t *testing.T) {
	h := newSemanticHarness(t, faqRules())

	const asked = "How do I reset my password?"
	const rephrased = "  how do i   reset my password?  "

	first := h.ask(t, asked)
	if first.Gateway.Cache.Outcome == "hit" {
		t.Fatal("the first request hit an empty cache")
	}
	if got := h.mock.Requests(); got != 1 {
		t.Fatalf("upstream calls after the first request = %d, want 1", got)
	}
	h.awaitIndexed(t, 1)

	second := h.ask(t, rephrased)

	if got := h.mock.Requests(); got != 1 {
		t.Errorf("upstream calls = %d, want 1 — the paraphrase was answered by the "+
			"provider, so the semantic tier is not reachable from the pipeline", got)
	}
	if second.Gateway.Cache.Outcome != "hit" {
		t.Fatalf("cache outcome = %q, want hit", second.Gateway.Cache.Outcome)
	}
	if second.Gateway.Cache.Type == nil || *second.Gateway.Cache.Type != "semantic" {
		t.Errorf("cache type = %v, want \"semantic\" — an exact hit here would mean "+
			"the two prompts collided on the exact key and this test proves nothing",
			second.Gateway.Cache.Type)
	}
	if second.Gateway.Cache.Similarity == nil {
		t.Error("no similarity reported; 07 §10.1 needs it to audit near-threshold hits")
	}

	// The answer must be the one the provider gave, not a fresh generation.
	if firstText, secondText := content(t, first), content(t, second); firstText != secondText {
		t.Errorf("cached answer = %q, want the original %q", secondText, firstText)
	}

	// A hit still names the model that ORIGINALLY produced the answer (10 §8.2),
	// which is why ServedByOverride exists — there is no attempt to derive it from.
	if second.Gateway.ServedBy == nil {
		t.Error("served_by is nil on a semantic hit; the caller cannot tell what answered")
	}
	if len(second.Gateway.Attempts) != 0 {
		t.Errorf("attempts = %d on a cache hit, want 0 — a synthetic attempt would "+
			"report a provider call that never happened", len(second.Gateway.Attempts))
	}
}

// TestUnclassifiedRequestNeverReachesTheSemanticTier is the same wiring proved
// from the other side.
//
// Same config, same tier, same prompts — only the classification table is empty.
// If the class were being defaulted, inferred, or read from the body anywhere in
// the pipeline, this test is where it would show up as an unexpected hit.
func TestUnclassifiedRequestNeverReachesTheSemanticTier(t *testing.T) {
	h := newSemanticHarness(t, []classify.Rule{{
		// A rule that matches a DIFFERENT team, so the table is non-empty and
		// valid but assigns this principal nothing.
		Class: semanticClass,
		Match: classify.Match{Teams: []string{"some-other-team"}},
	}})

	h.ask(t, "How do I reset my password?")
	second := h.ask(t, "  how do i   reset my password?  ")

	if got := h.mock.Requests(); got != 2 {
		t.Errorf("upstream calls = %d, want 2 — an unclassified request was served "+
			"a probabilistic answer, which 07 §6.2 forbids", got)
	}
	if second.Gateway.Cache.Outcome == "hit" {
		t.Errorf("cache outcome = hit for an unclassified request")
	}
}

// TestHighStakesRequestsAreRefusedTheSemanticTierOnly is 07 §5.4's blast-radius
// containment, observed end to end.
//
// A high-stakes request may still use the EXACT tier — an exact hit cannot be
// wrong — so the assertion is asymmetric on purpose: the identical question is
// served from cache, and only the paraphrase goes upstream.
func TestHighStakesRequestsAreRefusedTheSemanticTierOnly(t *testing.T) {
	h := newSemanticHarness(t, []classify.Rule{{
		Class:      semanticClass,
		HighStakes: true,
		Match:      classify.Match{Teams: []string{"support"}},
	}})

	const asked = "How do I reset my password?"

	h.ask(t, asked)
	if got := h.mock.Requests(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}

	// Exact tier: still allowed.
	repeat := h.ask(t, asked)
	if repeat.Gateway.Cache.Outcome != "hit" {
		t.Errorf("cache outcome = %q for an identical high-stakes question; the "+
			"exact tier must remain available, because an exact hit cannot be wrong",
			repeat.Gateway.Cache.Outcome)
	}
	if got := h.mock.Requests(); got != 1 {
		t.Errorf("upstream calls = %d after an identical repeat, want 1", got)
	}

	// Semantic tier: refused.
	para := h.ask(t, "  how do i   reset my password?  ")
	if para.Gateway.Cache.Outcome == "hit" && para.Gateway.Cache.Type != nil &&
		*para.Gateway.Cache.Type == "semantic" {
		t.Error("a high-stakes request was served a semantic hit")
	}
	if got := h.mock.Requests(); got != 2 {
		t.Errorf("upstream calls = %d, want 2 — the paraphrase must go upstream", got)
	}
}

// TestNonPersistableRequestsAreNeverIndexed covers the write side of the same
// policy. A classification that forbids storing content (14 §7) must stop the
// index from being populated at all — refusing to SERVE a hit while still
// writing the content down would satisfy the wrong half of the requirement.
func TestNonPersistableRequestsAreNeverIndexed(t *testing.T) {
	h := newSemanticHarness(t, []classify.Rule{{
		Class:          semanticClass,
		NonPersistable: true,
		Match:          classify.Match{Teams: []string{"support"}},
	}})

	h.ask(t, "How do I reset my password?")

	// Give the write-behind a chance to happen so this asserts absence rather
	// than earliness.
	time.Sleep(50 * time.Millisecond)

	if got := h.semantic.Metrics().Snapshot().Indexed; got != 0 {
		t.Errorf("semantic index writes = %d, want 0 — non-persistable content was indexed", got)
	}
	if got := h.mock.Requests(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
}

func content(t *testing.T, r *canonical.Response) string {
	t.Helper()
	if len(r.Choices) == 0 || r.Choices[0].Message.Content == nil {
		t.Fatalf("response has no content: %+v", r)
	}
	return *r.Choices[0].Message.Content
}

// --- the streaming write path ----------------------------------------------

// TestAStreamedAnswerPopulatesTheSemanticIndex covers the half of the write path
// that has no unary equivalent.
//
// A streamed answer does not exist as a response object until the last delta
// arrives, so it is captured on the way past rather than handed to a writer. The
// exact tier has done that for a while (cache.StreamCapture); the semantic tier
// rides the SAME capture through an OnAssembled observer, because two captures
// would accumulate one stream twice.
//
// The observer is deliberately not chained off the exact tier's write decision.
// This test would still pass if it were — both tiers accept this request — so
// the case that actually distinguishes them is asserted separately, in
// TestAHighStakesStreamIsCachedExactlyButNotSemantically is the divergence the
// two write tokens exist for, on the streaming path.
//
// The tiers gate independently and they DISAGREE here: high-stakes content may
// be stored and replayed exactly, because an exact hit cannot be wrong, but must
// never become a semantic neighbour, because a semantic hit can (07 §5.4).
//
// The direction matters. The semantic floor is a strict subset of the exact gate
// (floor.go runs cache.Policy.Gate and narrows it), so the reachable divergence
// is always "exact yes, semantic no" — never the reverse. That is why chaining
// the semantic write off the exact capture's own write-behind would be wrong in
// a way this test can see: the exact tier stores, so a chained semantic write
// would store too.
func TestAHighStakesStreamIsCachedExactlyButNotSemantically(t *testing.T) {
	h := newSemanticHarness(t, []classify.Rule{{
		Class:      semanticClass,
		HighStakes: true,
		Match:      classify.Match{Teams: []string{"support"}},
	}})

	const asked = "How do I reset my password?"

	h.askStream(t, asked)
	if got := h.mock.Requests(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}

	// The exact tier captured the stream and stored it: an identical repeat is
	// served without an upstream call.
	waitFor(t, 2*time.Second, func() bool {
		r := h.ask(t, asked)
		return r.Gateway.Cache.Outcome == "hit"
	})
	if got := h.mock.Requests(); got != 1 {
		t.Errorf("upstream calls = %d, want 1 — the exact tier must still capture "+
			"a high-stakes stream; an exact hit cannot be wrong", got)
	}

	// The semantic tier declined the same stream, from its own token.
	if got := h.semantic.Metrics().Snapshot().Indexed; got != 0 {
		t.Errorf("semantic index writes = %d, want 0 — high-stakes content became a "+
			"semantic neighbour, so the semantic write is riding the exact tier's "+
			"verdict instead of its own", got)
	}
}

func (h *semanticHarness) askStream(t *testing.T, prompt string) {
	t.Helper()
	h.askStreamMode(t, prompt, "allow")
}

func (h *semanticHarness) askStreamMode(t *testing.T, prompt, mode string) {
	t.Helper()

	body, err := json.Marshal(map[string]any{
		"model":       "chat-default",
		"messages":    []map[string]string{{"role": "user", "content": prompt}},
		"temperature": 0,
		"cache":       map[string]string{"mode": mode},
		"stream":      true,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(string(body)))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+devKey)

	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("status = %d, body = %s", resp.StatusCode, raw)
	}

	// The stream must be drained to completion. The capture writes back only on
	// a terminal `done`, so a test that abandoned the body early would be
	// asserting the cancellation path by accident.
	events := readSSE(t, resp.Body)
	var sawDone bool
	for _, e := range events {
		if e.Name == string(canonical.EventDone) {
			sawDone = true
		}
	}
	if !sawDone {
		t.Fatalf("stream ended without a done event; %d events", len(events))
	}
}
