package semantic

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// This file asserts the invariant 04-system-design §2.5 states as a hard rule:
//
//	"the cache is a PURE ACCELERATOR AND ALWAYS FAILS OPEN — an unreachable cache
//	store, AN EMBEDDING TIMEOUT, or a vector-index error is treated as a MISS, never as
//	an error. This is a hard invariant: THE CACHE CAN NEVER FAIL THE REQUEST. ... The
//	embedding call for the semantic tier is bounded by a tight deadline; if it does not
//	return in budget, the request proceeds as a miss."
//
// The signature already carries most of the guarantee — Lookup returns no error, so
// there is nothing for an integration to propagate — but a signature cannot prove the
// implementation does not panic, hang, or return a half-built hit. These tests drive
// every failure mode through and assert the same three properties each time: no panic,
// not a hit, and no response.

// TestEveryFailureModeIsAMiss walks the failure modes 04 §2.5 names, plus the ones this
// package can produce on its own.
func TestEveryFailureModeIsAMiss(t *testing.T) {
	good := NewFakeEmbedder(0)

	cases := []struct {
		name     string
		embedder Embedder
		index    Index
		policy   func(Policy) Policy
		want     string
	}{
		{
			name:     "unreachable embedding service",
			embedder: &failingEmbedder{},
			index:    NewMemoryIndex(),
			want:     "embed_failed",
		},
		{
			// 04 §2.5's named case, verbatim: "if it does not return in budget, the
			// request proceeds as a miss."
			name:     "embedding timeout",
			embedder: blockingEmbedder{delay: time.Second},
			index:    NewMemoryIndex(),
			policy:   func(p Policy) Policy { p.EmbedTimeout = 5 * time.Millisecond; return p },
			want:     "embed_failed",
		},
		{
			name:     "malformed vector",
			embedder: malformedEmbedder{},
			index:    NewMemoryIndex(),
			want:     "embed_failed",
		},
		{
			name:     "unreachable vector index",
			embedder: good,
			index:    failingIndex{},
			want:     "search_failed",
		},
		{
			name:     "no embedder configured",
			embedder: nil,
			index:    NewMemoryIndex(),
			want:     ReasonNoEmbedder,
		},
		{
			name:     "no index configured",
			embedder: good,
			index:    nil,
			want:     ReasonNoIndex,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pol := servingPolicy(tc.embedder)
			if tc.policy != nil {
				pol = tc.policy(pol)
			}
			c := New(tc.embedder, tc.index, pol)

			// The embedder-specific timeout lives on the Embedder, so the policy knob
			// is honored by wiring a fresh one where the test needs it.
			if tc.name == "embedding timeout" {
				c.embedder = timeoutBoundEmbedder{inner: tc.embedder, budget: 5 * time.Millisecond}
			}

			res := c.Lookup(context.Background(), lookupFor("acme", "How do I reset my password?"))

			if res.Hit() {
				t.Fatal("a failure produced a HIT; the cache may never serve an answer it could not verify")
			}
			if res.Response != nil || res.Entry != nil {
				t.Fatal("a non-hit carried a response")
			}
			if res.Reason != tc.want {
				t.Fatalf("reason = %q, want %q", res.Reason, tc.want)
			}
		})
	}
}

// timeoutBoundEmbedder applies a budget the way HTTPEmbedder does, so the timeout case
// exercises the deadline rather than the stub's own patience.
type timeoutBoundEmbedder struct {
	inner  Embedder
	budget time.Duration
}

func (t timeoutBoundEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	ctx, cancel := context.WithTimeout(ctx, t.budget)
	defer cancel()
	return t.inner.Embed(ctx, text)
}
func (t timeoutBoundEmbedder) Identity() string { return t.inner.Identity() }
func (t timeoutBoundEmbedder) Dimensions() int  { return t.inner.Dimensions() }

// TestCorruptAndStaleEntriesAreMisses covers the payload-side failures.
//
// A corrupt entry deserialized partially and served would be the worst available
// outcome — a confidently wrong answer assembled from bytes nobody could parse.
func TestCorruptAndStaleEntriesAreMisses(t *testing.T) {
	emb := NewFakeEmbedder(0)
	const question = "How do I reset my password?"

	t.Run("corrupt payload", func(t *testing.T) {
		idx := NewMemoryIndex()
		c := New(emb, idx, servingPolicy(emb))
		seed(t, c, "acme", question, "the answer")
		corruptPayloads(t, idx, []byte("{not json"))

		res := c.Lookup(context.Background(), lookupFor("acme", question))
		if res.Hit() || res.Reason != "corrupt_entry" {
			t.Fatalf("hit=%v reason=%q; want a miss with corrupt_entry", res.Hit(), res.Reason)
		}
	})

	t.Run("schema mismatch", func(t *testing.T) {
		idx := NewMemoryIndex()
		c := New(emb, idx, servingPolicy(emb))
		seed(t, c, "acme", question, "the answer")
		// A payload written by a binary with a different Entry shape. Deserializing it
		// into the current struct and serving what parsed is the silent failure the
		// version guard exists to prevent.
		corruptPayloads(t, idx, []byte(`{"v":99,"response":{}}`))

		res := c.Lookup(context.Background(), lookupFor("acme", question))
		if res.Hit() || res.Reason != "schema_mismatch" {
			t.Fatalf("hit=%v reason=%q; want a miss with schema_mismatch", res.Hit(), res.Reason)
		}
	})

	t.Run("model version invalidation", func(t *testing.T) {
		// 07 §8.2: an entry produced under model version X is not served once the
		// target resolves to version Y. 07 §8.4 holds the semantic tier to the same
		// bound: "a stale semantic hit is a wrong hit and is retired identically."
		idx := NewMemoryIndex()
		c := New(emb, idx, servingPolicy(emb))

		in := lookupFor("acme", question)
		in.ModelVersion = "v1"
		res := c.Lookup(context.Background(), in)
		c.Store(context.Background(), res.Writeback, answer("the answer"), nil)

		in.ModelVersion = "v2"
		got := c.Lookup(context.Background(), in)
		if got.Hit() || got.Reason != "model_version" {
			t.Fatalf("hit=%v reason=%q; a rollout must retire prior answers", got.Hit(), got.Reason)
		}
	})

	t.Run("max staleness", func(t *testing.T) {
		now := time.Now()
		idx := NewMemoryIndex()

		c := New(emb, idx, servingPolicy(emb), WithClock(func() time.Time { return now }))

		// The vector's TTL is inherited from the exact tier's policy, and it must
		// comfortably outlive the clock advance below. Otherwise the point is
		// evicted by TTL first and the lookup misses with no_neighbour — still a
		// miss, but for the wrong reason, so the staleness path this subtest
		// exists to exercise would never run. (The very next subtest asserts that
		// TTL eviction DOES produce no_neighbour, which is exactly why the two
		// outcomes have to stay distinguishable.)
		longLived := lookupFor("acme", question)
		longLived.ExactPolicy.DefaultTTL = 24 * time.Hour
		longLived.ExactPolicy.MaxTTL = 24 * time.Hour

		seeded := c.Lookup(context.Background(), longLived)
		if seeded.Writeback == nil {
			t.Fatalf("seed produced no writeback (reason %q)", seeded.Reason)
		}
		c.Store(context.Background(), seeded.Writeback, answer("the answer"), nil)

		// Age the clock past the caller's tolerance. cache.max_staleness is always
		// honored: it makes the cache more conservative (07 §6.3).
		now = now.Add(2 * time.Hour)
		in := lookupFor("acme", question)
		in.MaxStaleness = time.Hour
		got := c.Lookup(context.Background(), in)
		if got.Hit() || got.Reason != "max_staleness" {
			t.Fatalf("hit=%v reason=%q; want a miss on max_staleness", got.Hit(), got.Reason)
		}
	})

	t.Run("clock skew", func(t *testing.T) {
		// A future-dated entry means clock skew between writers. Treating it as fresh
		// would let a skewed writer defeat max-staleness entirely.
		now := time.Now()
		idx := NewMemoryIndex()
		writer := New(emb, idx, servingPolicy(emb), WithClock(func() time.Time { return now.Add(time.Hour) }))
		seed(t, writer, "acme", question, "the answer")

		reader := New(emb, idx, servingPolicy(emb), WithClock(func() time.Time { return now }))
		got := reader.Lookup(context.Background(), lookupFor("acme", question))
		if got.Hit() || got.Reason != "clock_skew" {
			t.Fatalf("hit=%v reason=%q; want a miss on clock_skew", got.Hit(), got.Reason)
		}
	})

	t.Run("expired vector never becomes a candidate", func(t *testing.T) {
		// 07 §9.2: "stale vectors are removed so a search cannot surface a retired
		// answer." The expiry is applied during candidate formation, so the result is
		// no_neighbour rather than a candidate that was rejected later.
		now := time.Now()
		idx := NewMemoryIndex()
		c := New(emb, idx, servingPolicy(emb), WithClock(func() time.Time { return now }))
		seed(t, c, "acme", question, "the answer")

		now = now.Add(cache.DefaultTTL + time.Minute)
		got := c.Lookup(context.Background(), lookupFor("acme", question))
		if got.Hit() {
			t.Fatal("an expired vector was served")
		}
		if got.Reason != "no_neighbour" {
			t.Fatalf("reason = %q; want no_neighbour — an expired point must not enter the candidate set", got.Reason)
		}
	})
}

// corruptPayloads replaces every stored payload in the index, simulating a binary that
// wrote a shape this one cannot read.
func corruptPayloads(t *testing.T, idx *MemoryIndex, payload []byte) {
	t.Helper()
	idx.mu.Lock()
	defer idx.mu.Unlock()
	for _, bucket := range idx.points {
		for id, p := range bucket {
			p.rec.Entry = payload
			bucket[id] = p
		}
	}
}

// TestDegenerateInputsDoNotPanic drives the shapes a defensive reader worries about.
//
// A panic on the request path would be the one failure mode worse than a wrong answer:
// it takes down the request the cache exists to accelerate, and 04 §2.5's whole promise
// is that this package cannot do that.
func TestDegenerateInputsDoNotPanic(t *testing.T) {
	emb := NewFakeEmbedder(0)
	c := New(emb, NewMemoryIndex(), servingPolicy(emb))

	cases := []struct {
		name string
		in   LookupRequest
	}{
		{"nil request", LookupRequest{Exact: exactMiss(), ExactPolicy: cache.DefaultPolicy(), Class: testClass}},
		{"no messages", LookupRequest{
			Request:     &canonical.Request{Model: canonical.Target{Logical: "chat-default"}},
			Exact:       exactMiss(),
			ExactPolicy: cache.DefaultPolicy(),
			Class:       testClass,
		}},
		{"zero value", LookupRequest{}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := c.Lookup(context.Background(), tc.in)
			if res.Hit() {
				t.Fatal("a degenerate request produced a hit")
			}
		})
	}

	// The write path takes the same treatment.
	c.Store(context.Background(), nil, nil, nil)
	c.Store(context.Background(), &Writeback{}, answer("x"), nil)
	<-c.WriteBehind(context.Background(), nil, nil, nil)
}

// TestZeroPolicyServesNothing is ADR-0007's opt-in default, asserted three ways.
//
// "Semantic caching is off by default. A caller (or operator policy) must explicitly
// enable it... The default request path never risks a semantic false positive." Each
// of the three affirmative statements is independently load-bearing, so each is tested
// on its own — a deployment that made two of the three must still not serve.
func TestZeroPolicyServesNothing(t *testing.T) {
	emb := NewFakeEmbedder(0)

	t.Run("zero policy", func(t *testing.T) {
		c := New(emb, NewMemoryIndex(), Policy{})
		if ok, _ := c.Ready(); ok {
			t.Fatal("the zero Policy is ready to serve; the semantic tier must be off by default")
		}
		res := c.Lookup(context.Background(), lookupFor("acme", "hello"))
		if res.Hit() || res.Reason != ReasonSemanticDisabled {
			t.Fatalf("hit=%v reason=%q", res.Hit(), res.Reason)
		}
	})

	t.Run("enabled but no safe class declared", func(t *testing.T) {
		p := servingPolicy(emb)
		p.SafeClasses = nil
		c := New(emb, NewMemoryIndex(), p)
		res := c.Lookup(context.Background(), lookupFor("acme", "hello"))
		if res.Hit() || res.Reason != ReasonNotSafeClass {
			t.Fatalf("hit=%v reason=%q; an undeclared class must not be eligible", res.Hit(), res.Reason)
		}
	})

	t.Run("enabled but threshold uncalibrated", func(t *testing.T) {
		// FR-CACHE-010: "A semantic cache that cannot be measured MUST NOT be enabled
		// in production."
		p := servingPolicy(emb)
		p.Threshold.CalibrationRef = ""
		c := New(emb, NewMemoryIndex(), p)
		res := c.Lookup(context.Background(), lookupFor("acme", "hello"))
		if res.Hit() || res.Reason != ReasonUncalibratedThreshold {
			t.Fatalf("hit=%v reason=%q; an unmeasured threshold must not serve", res.Hit(), res.Reason)
		}
	})

	t.Run("request whose class is not on the allowlist", func(t *testing.T) {
		c := New(emb, NewMemoryIndex(), servingPolicy(emb))
		in := lookupFor("acme", "hello")
		in.Class = "legal-review"
		res := c.Lookup(context.Background(), in)
		if res.Hit() || res.Reason != ReasonNotSafeClass {
			t.Fatalf("hit=%v reason=%q", res.Hit(), res.Reason)
		}
	})
}

// TestShippedDefaultThresholdDoesNotServe asserts that the package's own default is
// inert until someone measures it.
//
// DefaultThreshold ships without a CalibrationRef precisely so a deployment cannot
// enable the tier by copying a config block. The only route to a servable threshold is
// through eval/.
func TestShippedDefaultThresholdDoesNotServe(t *testing.T) {
	emb := NewFakeEmbedder(0)
	if err := DefaultThreshold().Validate(emb); err == nil {
		t.Fatal("the shipped default threshold validates; a deployment could enable the tier without ever measuring it")
	}
}

// TestHTTPEmbedderFailuresAreErrorsNotPanics covers the transport-level failures. Each
// must be an ordinary error the Cache turns into a miss.
func TestHTTPEmbedderFailuresAreErrorsNotPanics(t *testing.T) {
	t.Run("non-200", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			// The body echoes the submitted content, which is exactly what must NOT
			// reach the error string (14 §5).
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"failed to embed: How do I reset my password?"}`))
		}))
		defer srv.Close()

		e := mustEmbedder(t, srv, 4)
		_, err := e.Embed(context.Background(), "How do I reset my password?")
		if err == nil {
			t.Fatal("a 500 was not an error")
		}
		if contains(err.Error(), "reset my password") {
			t.Fatalf("the error echoed request content into a string that reaches logs: %v", err)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-time.After(time.Second):
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		e, err := NewHTTPEmbedder(HTTPEmbedderConfig{
			Endpoint: srv.URL, Model: "m", Dimensions: 4,
			Timeout: 10 * time.Millisecond, Client: srv.Client(),
		})
		if err != nil {
			t.Fatalf("NewHTTPEmbedder: %v", err)
		}
		start := time.Now()
		if _, err := e.Embed(context.Background(), "hello"); err == nil {
			t.Fatal("a hung embedding service did not time out")
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("the deadline did not bind: waited %v on a 10ms budget", elapsed)
		}
	})

	t.Run("wrong dimensions", func(t *testing.T) {
		// A width change means the model moved under a stable name — 07 §5.5's full
		// rebuild condition. Accepting it would compare incomparable vectors.
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"data":[{"embedding":[1,0,0],"index":0}]}`))
		}))
		defer srv.Close()

		e := mustEmbedder(t, srv, 4)
		if _, err := e.Embed(context.Background(), "hello"); err == nil {
			t.Fatal("a 3-dimensional vector was accepted for a 4-dimensional index")
		}
	})

	t.Run("NaN and zero-norm vectors", func(t *testing.T) {
		// Both are refused rather than repaired. Dividing by a zero norm yields NaN
		// components, and NaN comparisons are FALSE — so a repaired vector would make
		// every threshold check meaningless in a way no happy-path test would reveal.
		for _, body := range []string{
			`{"data":[{"embedding":[0,0,0,0],"index":0}]}`,
			`{"data":[]}`,
		} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(body))
			}))
			e := mustEmbedder(t, srv, 4)
			if _, err := e.Embed(context.Background(), "hello"); err == nil {
				t.Fatalf("accepted a malformed response: %s", body)
			}
			srv.Close()
		}

		if _, err := normalize([]float64{math.NaN(), 1, 0, 0}, 4); err == nil {
			t.Fatal("normalize accepted a NaN component")
		}
		if _, err := normalize([]float64{math.Inf(1), 1, 0, 0}, 4); err == nil {
			t.Fatal("normalize accepted an infinite component")
		}
	})
}

func mustEmbedder(t *testing.T, srv *httptest.Server, dims int) *HTTPEmbedder {
	t.Helper()
	e, err := NewHTTPEmbedder(HTTPEmbedderConfig{
		Endpoint: srv.URL, Model: "m", Dimensions: dims, Client: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewHTTPEmbedder: %v", err)
	}
	return e
}

func contains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
