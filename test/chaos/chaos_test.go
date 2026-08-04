// Package chaos_test is the adversarial end-to-end exercise of the degradation
// ladder (04-system-design §9).
//
// Every other suite in this repository verifies a rung FROM THE INSIDE: the exact
// cache's tests prove Lookup cannot return an error, the semantic tier's prove
// every failure mode is a miss, the limiter's prove ADR-0013's split posture, the
// reloader's prove last-known-good. None of them can prove the LADDER holds,
// because a ladder is not a set of postures — it is an ordered contract about what
// the whole gateway does at its HTTP surface when a real dependency dies underneath
// it. A ladder verified one rung at a time, in isolation, with the pipeline mocked
// out, is a pile of unit tests wearing a design document's clothes.
//
// So every test in this package kills a dependency for real, underneath a
// fully-wired gateway — two provider adapters, the reliability executor, both cache
// tiers, the limiter, the ladder's health surface — and asserts through
// `POST /v1/chat/completions` and `GET /health/ready`. What is asserted is the
// property 04 §9 promises, not the code path that implements it:
//
//   - Fail-open rungs must not turn a dependency outage into a request failure.
//   - Fail-closed rungs must reject the AFFECTED work and nothing else.
//   - Rungs must compose: two dead dependencies must still land on the documented
//     behaviour of both, because ladders break where their rungs interact and that
//     is exactly the case nobody tests.
//   - Degraded is not down. Only a BLOCKED rung may fail readiness. A gateway that
//     removes itself from the load balancer because its cache is unreachable has
//     converted a cost regression into an outage — the ladder amplifying the fault
//     it exists to absorb (ADR-0017 §4).
//
// Determinism note: no test here sleeps to wait for a condition. The write-behind
// paths are off the response path by design (04 §2.8), so where a test must observe
// one it polls the observable outcome via waitFor rather than encoding a guess
// about write latency.
package chaos_test

import (
	"bufio"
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
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

const (
	apiKey = "glw_chaos_key"

	// keyTeam is the principal's team, and it is what the classification table
	// matches on. The class matters because the semantic tier's SafeClasses is an
	// allowlist an unclassified request can never satisfy — a chaos test that
	// forgot to classify would exercise a tier that was inert for a reason having
	// nothing to do with the fault it injected.
	keyTeam       = "support"
	semanticClass = "faq"

	logicalModel = "chat-default"

	// The primary is OpenAI-shaped and the secondary Anthropic-shaped, in that
	// order, for one reason: the OpenAI adapter declares CapSamplingParams true and
	// the Anthropic one declares it false. The semantic tier requires
	// `temperature: 0` (its floor refuses to serve a sampled generation someone
	// ELSE produced), so with the order reversed every semantic test would be
	// rejected at the capability gate before a fault could be observed.
	primaryProvider = "openai"
	primaryModel    = "gpt-5-mini"

	secondaryProvider = "anthropic"
	secondaryModel    = "claude-sonnet-5"
)

// Request bodies. The distinction between them is a policy distinction, not a
// stylistic one: 07 §4.3 refuses to cache a sampled generation without an opt-in
// and 05 §5.1 defaults temperature to 1.0, so a caller who sets nothing IS
// sampling and gets nothing from either tier.
const (
	// plainBody is the shape almost every real caller sends: no cache directive,
	// no temperature. Both candidates can serve it, so it is the body every
	// failover test uses.
	plainBody = `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}]}`

	// cacheableBody opts into the exact tier by name.
	cacheableBody = `{"model":"chat-default","cache":{"mode":"allow"},"messages":[{"role":"user","content":"What is the capital of France?"}]}`
)

// semanticBody is the exact tier's opt-in PLUS the determinism the semantic floor
// requires, so a request can reach the semantic tier at all.
func semanticBody(prompt string) string {
	body, err := json.Marshal(map[string]any{
		"model":       logicalModel,
		"messages":    []map[string]string{{"role": "user", "content": prompt}},
		"temperature": 0,
		"cache":       map[string]string{"mode": "allow"},
	})
	if err != nil {
		panic(err)
	}
	return string(body)
}

// upstreams is the pair of mock providers a harness routes to.
//
// It is separable from the harness for one reason: the config-store tests must
// write a policy FILE naming these URLs before the gateway that reads that policy
// exists. Starting the mocks first breaks that circularity without any test having
// to stand up a throwaway gateway just to learn a port number.
type upstreams struct {
	primary   *mockprovider.Server
	secondary *mockprovider.Server

	primaryURL   string
	secondaryURL string
}

func newUpstreams(t *testing.T) *upstreams {
	t.Helper()

	primary := mockprovider.New()
	primary.ChunkDelay = time.Millisecond
	primary.Text = "primary answered"
	primaryTS := primary.Start()
	t.Cleanup(primaryTS.Close)

	secondary := mockprovider.New()
	secondary.ChunkDelay = time.Millisecond
	secondary.Text = "secondary answered"
	secondaryTS := secondary.Start()
	t.Cleanup(secondaryTS.Close)

	return &upstreams{
		primary: primary, secondary: secondary,
		primaryURL: primaryTS.URL, secondaryURL: secondaryTS.URL,
	}
}

// calls is the total across both mocks — the number that says whether a degraded
// cache missed THROUGH or merely failed quietly.
func (u *upstreams) calls() int64 { return u.primary.Requests() + u.secondary.Requests() }

// harness is one fully-wired gateway with whatever faults a test injected.
//
// It exposes the mocks and the limiter and nothing else. That is deliberate: this
// suite asserts through the HTTP surface, and a harness that handed back the cache
// or the snapshot would invite tests to reach past the surface and check an
// internal instead of the property. The limiter is the exception because its
// Guard counters ARE an intended external observable (09 §11) and a rejection
// carries no gateway metadata block to read them from.
type harness struct {
	*upstreams

	server  *httptest.Server
	limiter *limiter.Limiter
}

type setup struct {
	upstreams *upstreams

	cacheStore cache.Store
	cacheOpts  []cache.Option
	noCache    bool

	embedder semantic.Embedder
	index    semantic.Index

	limiterPolicy *limiter.Policy
	limiterStore  limiter.Store

	telemetry *obs.Telemetry
	snapshot  *config.Snapshot
	health    *degrade.Health
}

type option func(*setup)

// withUpstreams routes at providers the test started itself.
func withUpstreams(u *upstreams) option {
	return func(b *setup) { b.upstreams = u }
}

// withCacheStore replaces the exact tier's store — the seam every cache-outage
// test injects through.
func withCacheStore(s cache.Store, opts ...cache.Option) option {
	return func(b *setup) { b.cacheStore, b.cacheOpts = s, opts }
}

// withoutCache removes the exact tier entirely. It is NOT the same fault as a
// broken store and the tests keep them apart: a nil tier is the removability
// property of 04 §2.5, a broken store is rung one of the ladder.
func withoutCache() option {
	return func(b *setup) { b.noCache = true }
}

// withSemantic wires the second tier from the given embedder and index, which is
// where the embedder-down and index-down faults enter.
func withSemantic(emb semantic.Embedder, idx semantic.Index) option {
	return func(b *setup) { b.embedder, b.index = emb, idx }
}

// withLimiter wires a real limiter over the given store. A store that returns
// limiter.ErrStoreUnavailable is what drives ADR-0013's split.
func withLimiter(pol limiter.Policy, store limiter.Store) option {
	return func(b *setup) { b.limiterPolicy, b.limiterStore = &pol, store }
}

// withTelemetry attaches a real OTel pipeline. Everything else in this repository
// runs on obs.Disabled(), which cannot fail; only a configured pipeline can have
// its collector taken away.
func withTelemetry(tel *obs.Telemetry) option {
	return func(b *setup) { b.telemetry = tel }
}

// withSnapshot serves policy from a snapshot the test owns — the seam the
// config-store tests use to hand the server a reloader's live snapshot.
func withSnapshot(snap *config.Snapshot) option {
	return func(b *setup) { b.snapshot = snap }
}

// withHealth shares one ladder-health object with whatever else marks rungs on
// it, mirroring cmd/gateway where the reloader and the readiness handler hold the
// same instance.
func withHealth(h *degrade.Health) option {
	return func(b *setup) { b.health = h }
}

// serve stands up the gateway. Everything the ladder can degrade is wired by
// default — both cache tiers' seams, the reliability executor, the health surface
// — because a chaos suite that tested a stripped-down server would be measuring a
// deployment nobody runs.
func serve(t *testing.T, opts ...option) *harness {
	t.Helper()

	b := &setup{cacheStore: cache.NewMemoryStore()}
	for _, o := range opts {
		o(b)
	}
	if b.upstreams == nil {
		b.upstreams = newUpstreams(t)
	}

	cfg := baseConfig(b.upstreams.primaryURL, b.upstreams.secondaryURL)

	var sem *semantic.Cache
	if b.embedder != nil && b.index != nil {
		cfg.Cache.Semantic = semanticConfig()
		sem = semantic.New(b.embedder, b.index, cfg.Cache.Semantic.Policy())
		if ready, err := sem.Ready(); !ready {
			t.Fatalf("semantic tier is not ready before any fault was injected: %v", err)
		}
	}

	if err := cfg.Validate(); err != nil {
		t.Fatalf("the chaos harness config is invalid: %v", err)
	}

	snap := b.snapshot
	if snap == nil {
		snap = config.NewSnapshot(cfg)
	}

	health := b.health
	if health == nil {
		health = degrade.NewHealth(degrade.NewLadder(), nil)
	}

	var exact *cache.Cache
	if !b.noCache {
		// The ladder recorder is wired exactly as cmd/gateway wires it. A chaos
		// harness that built the cache WITHOUT it would be testing a gateway
		// nobody deploys, and would report the ladder's cache rung as broken
		// forever regardless of the code under test.
		opts := append([]cache.Option{
			cache.WithRecorder(degrade.CacheRecorder{R: degrade.NewRecorder(nil, health)}),
		}, b.cacheOpts...)
		exact = cache.New(b.cacheStore, cache.DefaultPolicy(), opts...)
	}

	var lim *limiter.Limiter
	if b.limiterPolicy != nil {
		var err error
		lim, err = limiter.New(*b.limiterPolicy, limiter.Options{Store: b.limiterStore})
		if err != nil {
			t.Fatalf("build limiter: %v", err)
		}
	}

	relCfg := reliability.DefaultConfig()

	srv := ingress.New(ingress.Deps{
		Snapshot: snap,
		Registry: provider.NewRegistry(
			openai.New(openai.WithBaseURL(b.upstreams.primaryURL)),
			anthropic.New(anthropic.WithBaseURL(b.upstreams.secondaryURL)),
		),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash: auth.HashKey(apiKey),
			Principal: auth.Principal{
				Team: keyTeam, Product: "helpdesk", Environment: "prod", KeyID: "chaos",
			},
		}})),
		Log:       slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Telemetry: b.telemetry,
		Cache:     exact,
		Semantic:  sem,
		Limiter:   lim,
		Health:    health,
		Executor:  reliability.NewExecutor(relCfg, reliability.NewBreaker(relCfg.Breaker)),
		Ready:     func() bool { return true },
	})

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	return &harness{upstreams: b.upstreams, server: ts, limiter: lim}
}

// baseConfig is the policy every harness starts from: one logical model over two
// candidates in a fixed order, and a classification table that assigns this
// principal the semantic tier's safe class.
func baseConfig(primaryURL, secondaryURL string) config.Config {
	cfg := config.Defaults()
	cfg.Version = 1
	cfg.Providers = map[string]config.Provider{
		primaryProvider:   {Type: "openai", BaseURL: primaryURL},
		secondaryProvider: {Type: "anthropic", BaseURL: secondaryURL},
	}
	cfg.Models = map[string]config.Model{
		logicalModel: {Candidates: []config.Candidate{
			{Provider: primaryProvider, Model: primaryModel},
			{Provider: secondaryProvider, Model: secondaryModel},
		}},
	}
	// A short absolute deadline, deliberately. Several faults here HANG rather
	// than refuse, and a hang that escapes its inner budget would otherwise sit on
	// the default 60-second request timeout — turning a clean failure into a test
	// run nobody waits for. Five seconds is two orders of magnitude above every
	// legitimate path in this suite and still bounds the pathological one.
	cfg.Server.RequestTimeout = 5 * time.Second
	cfg.Server.StreamTimeouts = config.StreamTimeouts{
		TimeToFirstToken: 2 * time.Second,
		InterTokenIdle:   2 * time.Second,
		TotalDuration:    10 * time.Second,
	}
	cfg.Classification = classify.Policy{Rules: []classify.Rule{{
		Class: semanticClass,
		Match: classify.Match{Teams: []string{keyTeam}},
	}}}
	return cfg
}

// semanticConfig is a coherent semantic block: enabled, class-allowlisted, and
// carrying the calibration reference without which the tier refuses to serve
// (FR-CACHE-010). The embedder and index kinds here only shape the POLICY — the
// live objects are the ones the test injected, which is how a broken embedder
// still validates against a threshold calibrated for the fake one.
func semanticConfig() semantic.Config {
	return semantic.Config{
		Enabled:             true,
		SafeClasses:         []string{semanticClass},
		SimilarityThreshold: semantic.DefaultMinSimilarity,
		FalsePositiveBudget: semantic.DefaultFalsePositiveBudget,
		CalibrationRef:      "chaos-suite",
		MeasuredNegatives:   70,
		Embedder:            semantic.EmbedderConfig{Kind: "fake", Dimensions: 64},
		Index:               semantic.IndexConfig{Kind: "memory"},
	}
}

// --- driving the HTTP surface ----------------------------------------------

// result is one request's observable outcome. Both halves are carried because the
// ladder's whole point is that a degraded gateway keeps returning the first: a
// test that only looked at the status code could not tell miss-through from a
// silent empty answer.
type result struct {
	status   int
	response *canonical.Response
	err      *canonical.Error
	header   http.Header
	elapsed  time.Duration

	// raw is the body verbatim. It is kept because the "no vendor error may
	// leak" assertion is a claim about the BYTES the caller received, and a
	// decoded struct has already thrown away anything that did not fit the
	// canonical schema.
	raw string
}

func (h *harness) post(t *testing.T, body string) result {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	start := time.Now()
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	elapsed := time.Since(start)

	out := result{status: resp.StatusCode, header: resp.Header, elapsed: elapsed, raw: string(raw)}

	// Decoding is driven by the CONTENT TYPE, not by the status. A 200 is not
	// necessarily a JSON completion: a streaming request that fails after the
	// headers are on the wire answers 200 text/event-stream and puts the failure in
	// band, and a helper that assumed otherwise would abort the very test written
	// to examine that case.
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return out
	}
	if resp.StatusCode == http.StatusOK {
		var decoded canonical.Response
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("decode 200 body: %v (%s)", err, raw)
		}
		out.response = &decoded
		return out
	}
	var env canonical.ErrorEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatalf("decode error body: %v (%s)", err, raw)
	}
	out.err = env.Error
	return out
}

// ready probes readiness. It returns the status alongside the body because the
// two are the whole "degraded is not down" assertion: the body may say degraded
// while the status must still say 200.
func (h *harness) ready(t *testing.T) (int, canonical.HealthResponse) {
	t.Helper()

	resp, err := h.server.Client().Get(h.server.URL + "/health/ready")
	if err != nil {
		t.Fatalf("readiness probe: %v", err)
	}
	defer resp.Body.Close()

	var out canonical.HealthResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode readiness body: %v", err)
	}
	return resp.StatusCode, out
}

// --- assertions the whole suite shares --------------------------------------

// mustServe fails loudly with the canonical error when a request that the ladder
// promises to survive did not.
func mustServe(t *testing.T, r result, why string) *canonical.Response {
	t.Helper()
	if r.status != http.StatusOK {
		t.Fatalf("status = %d (%s); %s", r.status, errText(r), why)
	}
	if r.response == nil {
		t.Fatalf("200 with no response body; %s", why)
	}
	if len(r.response.Choices) == 0 {
		t.Fatalf("200 with no choices — a fail-open rung produced an EMPTY answer "+
			"rather than a real one, which is a silent wrong answer, not a degradation; %s", why)
	}
	return r.response
}

func errText(r result) string {
	if r.err == nil {
		return "no canonical error body"
	}
	return string(r.err.Code) + ": " + r.err.Message
}

// hasDegradation reports whether the per-request ladder record carries a kind.
//
// 04 §9's preamble makes this the ladder's per-request observable: "Every
// degradation appends to ctx.degradations, so the ladder is observable per
// request." The response surfaces it as gateway.degradations (05 §6.4).
func hasDegradation(r *canonical.Response, kind string) bool {
	for _, d := range r.Gateway.Degradations {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

func degradationKinds(r *canonical.Response) []string {
	out := make([]string, 0, len(r.Gateway.Degradations))
	for _, d := range r.Gateway.Degradations {
		out = append(out, d.Kind)
	}
	return out
}

func cacheOutcome(r *canonical.Response) string { return r.Gateway.Cache.Outcome }

func cacheTier(r *canonical.Response) string {
	if r.Gateway.Cache.Type == nil {
		return ""
	}
	return *r.Gateway.Cache.Type
}

func servedByProvider(r *canonical.Response) string {
	if r.Gateway.ServedBy == nil {
		return ""
	}
	return r.Gateway.ServedBy.Provider
}

func content(t *testing.T, r *canonical.Response) string {
	t.Helper()
	if len(r.Choices) == 0 || r.Choices[0].Message.Content == nil {
		t.Fatalf("response carries no content: %+v", r)
	}
	return *r.Choices[0].Message.Content
}

// waitFor polls a condition instead of sleeping for a guessed duration. Several
// ladder behaviours are only observable after a write-behind that is deliberately
// off the response path (04 §2.8); asserting immediately would test a race and
// sleeping would encode a guess about write latency.
func waitFor(t *testing.T, limit time.Duration, cond func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(time.Millisecond)
	}
	return cond()
}

// --- SSE ---------------------------------------------------------------------

type sseEvent struct {
	Name string
	Data string
}

func (h *harness) postStream(t *testing.T, body string) []sseEvent {
	t.Helper()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)

	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("stream status = %d, body = %s", resp.StatusCode, raw)
	}
	return readSSE(t, resp.Body)
}

func readSSE(t *testing.T, r io.Reader) []sseEvent {
	t.Helper()
	var events []sseEvent
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)

	var name string
	for scanner.Scan() {
		line := scanner.Text()
		switch {
		case strings.HasPrefix(line, "event: "):
			name = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			events = append(events, sseEvent{Name: name, Data: strings.TrimPrefix(line, "data: ")})
			name = ""
		}
	}
	return events
}

// assembleStream reconstructs the answer and reports the terminal event, which is
// how a streaming test tells "the ladder held" from "the caller got a truncated
// answer labelled done".
func assembleStream(t *testing.T, events []sseEvent) (text string, terminals []string) {
	t.Helper()
	var b strings.Builder
	for _, e := range events {
		switch e.Name {
		case string(canonical.EventDelta):
			var ev canonical.DeltaEvent
			if err := json.Unmarshal([]byte(e.Data), &ev); err != nil {
				t.Fatalf("decode delta: %v", err)
			}
			b.WriteString(ev.Delta.Text)
		case string(canonical.EventDone), string(canonical.EventError):
			terminals = append(terminals, e.Name)
		}
	}
	return b.String(), terminals
}
