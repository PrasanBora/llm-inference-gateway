package ingress_test

import (
	"bytes"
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
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// cachedHarness is newHarness plus a live exact-match cache.
type cachedHarness struct {
	server *httptest.Server
	mock   *mockprovider.Server
	cache  *cache.Cache
}

func newCachedHarness(t *testing.T, store cache.Store) *cachedHarness {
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
		"chat-default": {
			Candidates: []config.Candidate{{Provider: "anthropic", Model: "claude-sonnet-5"}},
		},
	}
	cfg.Server.StreamTimeouts = config.StreamTimeouts{
		TimeToFirstToken: 2 * time.Second,
		InterTokenIdle:   2 * time.Second,
		TotalDuration:    10 * time.Second,
	}

	if store == nil {
		store = cache.NewMemoryStore()
	}
	cch := cache.New(store, cache.DefaultPolicy())

	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: provider.NewRegistry(anthropic.New(anthropic.WithBaseURL(upstream.URL))),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash: devKeyHash,
			Principal: auth.Principal{
				Team: "platform", Product: "test", Environment: "development", KeyID: "local-dev",
			},
		}})),
		Log:       slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Telemetry: nil,
		Cache:// telemetry disabled
		cch,
		Semantic: nil,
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
	return &cachedHarness{server: ts, mock: mock, cache: cch}
}

func (h *cachedHarness) post(t *testing.T, body string) (*canonical.Response, int) {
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

	var out canonical.Response
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("decode: %v (body %s)", err, raw)
		}
	}
	return &out, resp.StatusCode
}

// cacheableBody opts in via the cache directive, and on this provider that is
// the ONLY way to opt in.
//
// Three independent design rules compose into that constraint:
//
//  1. 07 §4.3 refuses to cache a sampled generation without an opt-in, because
//     replaying a stale sample as though it were fresh is a correctness
//     violation dressed as a cost saving.
//  2. 05 §5.1 defaults temperature to 1.0, so a caller who sets nothing IS
//     sampling. Absent temperature is no signal, not a request for determinism.
//  3. The gate accepts three opt-ins — temperature 0, a seed, or an explicit
//     directive. But current Claude models REJECT temperature/top_p and expose
//     no seed, so this adapter declares CapSamplingParams and CapSeed false and
//     the first two opt-ins return 422 capability_unsupported before the cache
//     is ever consulted.
//
// So on Anthropic, `cache: {mode: "allow"}` is the whole surface. A caller who
// wants cache hits must ask for them by name.
const cacheableBody = `{"model":"chat-default","cache":{"mode":"allow"},"messages":[{"role":"user","content":"What is the capital of France?"}]}`

// defaultBody sets no temperature and no cache directive — the shape almost
// every real caller sends.
const defaultBody = `{"model":"chat-default","messages":[{"role":"user","content":"What is the capital of France?"}]}`

// --- Phase 5 gate: a duplicate is served from cache with zero provider tokens

func TestExactDuplicateIsServedFromCacheWithNoProviderCall(t *testing.T) {
	h := newCachedHarness(t, nil)

	first, status := h.post(t, cacheableBody)
	if status != http.StatusOK {
		t.Fatalf("first request status = %d", status)
	}
	if first.Gateway.Cache.Outcome == "hit" {
		t.Fatal("the first request cannot be a hit")
	}
	if h.mock.Requests() != 1 {
		t.Fatalf("provider calls after first request = %d, want 1", h.mock.Requests())
	}

	// The write is behind the response by design (04 §2.8), so it may not have
	// settled the instant the caller was served.
	waitFor(t, 2*time.Second, func() bool {
		r, _ := h.post(t, cacheableBody)
		return r.Gateway.Cache.Outcome == "hit"
	})

	before := h.mock.Requests()
	second, status := h.post(t, cacheableBody)
	if status != http.StatusOK {
		t.Fatalf("second request status = %d", status)
	}

	if second.Gateway.Cache.Outcome != "hit" {
		t.Fatalf("cache outcome = %q, want hit", second.Gateway.Cache.Outcome)
	}
	if got := h.mock.Requests(); got != before {
		t.Errorf("provider was called %d extra times on a hit; a hit must cost "+
			"ZERO provider tokens", got-before)
	}
	if second.Gateway.Cache.Type == nil || *second.Gateway.Cache.Type != "exact" {
		t.Errorf("cache type = %v, want exact", second.Gateway.Cache.Type)
	}

	// Indistinguishable to the caller: the parts of the contract a caller codes
	// against must match. The gateway block is explicitly observability, not
	// contract (05 §6.5), so it is allowed — required, even — to differ.
	if second.Model != first.Model {
		t.Errorf("model differs: %q vs %q", second.Model, first.Model)
	}
	if len(second.Choices) != len(first.Choices) {
		t.Fatalf("choice count differs: %d vs %d", len(second.Choices), len(first.Choices))
	}
	if *second.Choices[0].Message.Content != *first.Choices[0].Message.Content {
		t.Error("cached content differs from the original")
	}
	if second.Choices[0].FinishReason != first.Choices[0].FinishReason {
		t.Errorf("finish_reason differs: %q vs %q",
			second.Choices[0].FinishReason, first.Choices[0].FinishReason)
	}
	if second.Usage.TotalTokens != first.Usage.TotalTokens {
		t.Errorf("usage differs: %d vs %d", second.Usage.TotalTokens, first.Usage.TotalTokens)
	}

	// 10 §8.2: the hit must still name the model that ORIGINALLY produced the
	// answer. This is the gap that made GatewayMeta.ServedBy unreachable on a
	// hit — Attempts is empty, so it has to come from the entry.
	if second.Gateway.ServedBy == nil {
		t.Fatal("served_by is nil on a cache hit; the originating model must survive")
	}
	if second.Gateway.ServedBy.Model != "claude-sonnet-5" {
		t.Errorf("served_by.model = %q, want the originating model",
			second.Gateway.ServedBy.Model)
	}

	// A hit must not look like a failover. Fabricating a synthetic attempt to
	// carry served_by would trip exactly this.
	if second.Gateway.Failover != nil && second.Gateway.Failover.Occurred {
		t.Error("a cache hit reported a failover that never happened")
	}
}

// A hit must be replayable AS A STREAM (07 §7, 10 §8) — a caller that asked for
// a stream gets one even though the cached artifact is a complete response.
func TestCachedResponseReplaysAsAStream(t *testing.T) {
	h := newCachedHarness(t, nil)

	// Populate via a unary request; the cache key deliberately excludes the
	// `stream` flag, so a unary answer can serve a streaming request. That fold
	// is the point — it roughly doubles reachable hit rate on mixed workloads.
	if _, status := h.post(t, cacheableBody); status != http.StatusOK {
		t.Fatalf("seed request status = %d", status)
	}
	waitFor(t, 2*time.Second, func() bool {
		r, _ := h.post(t, cacheableBody)
		return r.Gateway.Cache.Outcome == "hit"
	})

	before := h.mock.Requests()

	streamBody := `{"model":"chat-default","cache":{"mode":"allow"},"messages":[{"role":"user","content":"What is the capital of France?"}],"stream":true}`
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
		h.server.URL+"/v1/chat/completions", strings.NewReader(streamBody))
	req.Header.Set("Authorization", "Bearer "+devKey)
	resp, err := h.server.Client().Do(req)
	if err != nil {
		t.Fatalf("stream request: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q, want text/event-stream", ct)
	}

	events := readSSE(t, resp.Body)
	if got := h.mock.Requests(); got != before {
		t.Errorf("a replayed stream made %d provider calls; it must make none", got-before)
	}

	// The replay must satisfy the same six-event contract as a live stream.
	var opens, terminals, deltas int
	var assembled bytes.Buffer
	var lastSeq int64 = -1
	for _, e := range events {
		if e.Data == "[DONE]" {
			continue
		}
		switch e.Name {
		case string(canonical.EventOpen):
			opens++
			var ev canonical.OpenEvent
			if err := json.Unmarshal([]byte(e.Data), &ev); err != nil {
				t.Fatalf("decode open: %v", err)
			}
			// 10 §8.2 again, on the streaming path.
			if ev.Model != "claude-sonnet-5" {
				t.Errorf("open.model = %q on a replay, want the originating model", ev.Model)
			}
		case string(canonical.EventDelta):
			deltas++
			var ev canonical.DeltaEvent
			if err := json.Unmarshal([]byte(e.Data), &ev); err != nil {
				t.Fatalf("decode delta: %v", err)
			}
			assembled.WriteString(ev.Delta.Text)
			if ev.Seq <= lastSeq {
				t.Errorf("seq %d not greater than %d", ev.Seq, lastSeq)
			}
			lastSeq = ev.Seq
		case string(canonical.EventDone), string(canonical.EventError):
			terminals++
			if e.Name == string(canonical.EventError) {
				t.Errorf("a replayed stream terminated with error: %s", e.Data)
			}
		}
	}

	if opens != 1 {
		t.Errorf("open events = %d, want exactly 1", opens)
	}
	if terminals != 1 {
		t.Errorf("terminal events = %d, want exactly 1", terminals)
	}
	if deltas == 0 {
		t.Error("a replay produced no deltas; it must stream, not return a single blob")
	}
	if got := assembled.String(); got != h.mock.Text {
		t.Errorf("replayed content = %q, want %q", got, h.mock.Text)
	}
	if events[len(events)-1].Data != "[DONE]" {
		t.Error("replay is missing the [DONE] sentinel")
	}
}

// --- Phase 5 gate: no cross-tenant hit is possible -------------------------

func TestNoCrossTenantCacheHit(t *testing.T) {
	// One shared store, two principals. If tenant scope were applied as a
	// filter rather than folded into the key, this is where it would leak.
	store := cache.NewMemoryStore()

	mock := mockprovider.New()
	upstream := mock.Start()
	defer upstream.Close()

	cfg := config.Defaults()
	cfg.Providers = map[string]config.Provider{"anthropic": {Type: "anthropic", BaseURL: upstream.URL}}
	cfg.Models = map[string]config.Model{"chat-default": {
		Candidates: []config.Candidate{{Provider: "anthropic", Model: "claude-sonnet-5"}},
	}}

	const keyB = "tenant-b-key"
	srv := ingress.New(ingress.Deps{
		Snapshot: config.NewSnapshot(cfg),
		Registry: provider.NewRegistry(anthropic.New(anthropic.WithBaseURL(upstream.URL))),
		Auth: auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{
			{
				KeyHash:   devKeyHash,
				Principal: auth.Principal{Team: "team-a", Product: "p", Environment: "prod", KeyID: "a"},
			},
			{
				KeyHash:   auth.HashKey(keyB),
				Principal: auth.Principal{Team: "team-b", Product: "p", Environment: "prod", KeyID: "b"},
			},
		})),
		Log:       slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		Telemetry: nil,
		Cache:     cache.New(store, cache.DefaultPolicy()),
		Semantic:  nil,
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
	defer ts.Close()

	ask := func(bearer string) *canonical.Response {
		req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost,
			ts.URL+"/v1/chat/completions", strings.NewReader(cacheableBody))
		req.Header.Set("Authorization", "Bearer "+bearer)
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}
		defer resp.Body.Close()
		var out canonical.Response
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return &out
	}

	// Warm tenant A until its own entry is readable.
	ask(devKey)
	waitFor(t, 2*time.Second, func() bool { return ask(devKey).Gateway.Cache.Outcome == "hit" })

	// The BYTE-IDENTICAL request from tenant B must miss.
	if got := ask(keyB).Gateway.Cache.Outcome; got == "hit" {
		t.Fatal("CROSS-TENANT CACHE HIT: tenant B read tenant A's entry for a " +
			"byte-identical request. Tenant scope must be part of the key, not a " +
			"filter applied after lookup (07 §11, 14 §5)")
	}

	// And B's own second request hits its own entry, proving the miss above was
	// isolation rather than the cache simply being broken.
	waitFor(t, 2*time.Second, func() bool { return ask(keyB).Gateway.Cache.Outcome == "hit" })
	if got := ask(keyB).Gateway.Cache.Outcome; got != "hit" {
		t.Errorf("tenant B never hit its own entry (%q) — the isolation test above "+
			"may be passing for the wrong reason", got)
	}
}

// The cache is a pure accelerator: an unreachable store is a MISS, never an
// error (04 §2.5). This is a hard invariant — a cache that can fail a request
// trades away the reliability it exists to buy cost reduction with.
func TestBrokenCacheStoreDegradesToMissAndNeverFailsARequest(t *testing.T) {
	h := newCachedHarness(t, brokenStore{})

	for i := 0; i < 3; i++ {
		resp, status := h.post(t, cacheableBody)
		if status != http.StatusOK {
			t.Fatalf("request %d returned %d; a broken cache must not fail a request",
				i, status)
		}
		if resp.Gateway.Cache.Outcome == "hit" {
			t.Errorf("request %d reported a hit from a store that cannot serve one", i)
		}
	}

	// Every request must have reached the provider — a fail-open cache means
	// miss-through, not a silent empty answer.
	if h.mock.Requests() != 3 {
		t.Errorf("provider calls = %d, want 3 (every request must miss through)",
			h.mock.Requests())
	}
}

// brokenStore fails every operation, standing in for an unreachable Redis.
type brokenStore struct{}

func (brokenStore) Get(context.Context, string) ([]byte, error)              { return nil, errStoreDown }
func (brokenStore) Set(context.Context, string, []byte, time.Duration) error { return errStoreDown }
func (brokenStore) Delete(context.Context, ...string) error                  { return errStoreDown }
func (brokenStore) DeletePrefix(context.Context, string) error               { return errStoreDown }

type storeDownError struct{}

func (storeDownError) Error() string { return "store unreachable" }

var errStoreDown = storeDownError{}

// The default request shape must NOT be cached, and that is a feature.
//
// 05 §5.1 defaults temperature to 1.0, so a caller who sets nothing is asking
// for a sampled generation. Serving a previous sample back would be a
// correctness violation dressed as a cost saving — exactly the trade
// 07 §4.3 refuses and README §13 forbids ("correctness outranks cleverness").
//
// The consequence is worth stating plainly: with contract defaults the exact
// cache does nothing. Hit rate is opt-in, per request.
func TestDefaultRequestIsNotCachedWithoutAnOptIn(t *testing.T) {
	h := newCachedHarness(t, nil)

	for i := 0; i < 3; i++ {
		resp, status := h.post(t, defaultBody)
		if status != http.StatusOK {
			t.Fatalf("request %d status = %d", i, status)
		}
		if resp.Gateway.Cache.Outcome == "hit" {
			t.Fatalf("request %d was served from cache despite no determinism "+
				"opt-in; a sampled generation must not be replayed (07 §4.3)", i)
		}
	}

	if h.mock.Requests() != 3 {
		t.Errorf("provider calls = %d, want 3 — every un-opted-in request must "+
			"reach the provider", h.mock.Requests())
	}
}

// The other two determinism opt-ins are UNREACHABLE on this provider, and the
// gateway must say so clearly rather than silently ignoring them.
//
// temperature and seed are both rejected as capability_unsupported by the
// Anthropic adapter (it declares CapSamplingParams and CapSeed false, because
// current models reject those parameters outright rather than ignoring them).
// The failure therefore surfaces at the capability gate, before the cache — an
// explicit 422 rather than a silently-dropped parameter that would change the
// answer without telling the caller.
func TestOtherDeterminismOptInsAreRejectedNotSilentlyIgnored(t *testing.T) {
	h := newCachedHarness(t, nil)

	for name, body := range map[string]string{
		"temperature": `{"model":"chat-default","temperature":0,"messages":[{"role":"user","content":"Hi"}]}`,
		"seed":        `{"model":"chat-default","seed":42,"messages":[{"role":"user","content":"Hi"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, status := h.post(t, body)
			if status != http.StatusUnprocessableEntity {
				t.Errorf("status = %d, want 422: %s is unsupported on this provider "+
					"and must be refused explicitly, never dropped", status, name)
			}
		})
	}
}
