package cache

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func testPrincipal() auth.Principal {
	return auth.Principal{Team: "acme", Product: "support-bot", Environment: "prod", PolicyRef: "bundle-a"}
}

func otherTenant() auth.Principal {
	return auth.Principal{Team: "globex", Product: "support-bot", Environment: "prod", PolicyRef: "bundle-a"}
}

func testResponse(text string) *canonical.Response {
	return &canonical.Response{
		ID:      "req_original",
		Object:  "chat.completion",
		Created: 1_700_000_000,
		Model:   "chat-default",
		Choices: []canonical.Choice{{
			Index:        0,
			Message:      canonical.ResponseMessage{Role: canonical.RoleAssistant, Content: ptrStr(text)},
			FinishReason: canonical.FinishStop,
		}},
		Usage: canonical.Usage{
			PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18,
			EstimatedCost: &canonical.Cost{Currency: defaultCurrency, Amount: "0.0021", IsEstimate: true},
		},
		// The original request's gateway metadata. It must NOT survive into a
		// replay: it names another request's id, attempts, and latencies.
		Gateway: canonical.GatewayMeta{
			RequestID: "req_original",
			Attempts:  []canonical.Attempt{{Provider: "anthropic", Model: "claude-x", Outcome: "success"}},
			LatencyMS: canonical.LatencyBreakdown{Total: 812, Upstream: 640},
		},
	}
}

func servedBy() *canonical.ServedBy {
	return &canonical.ServedBy{Provider: "anthropic", Model: "claude-x", Region: "us-east-1"}
}

// storeThenLookup runs the full write-then-read cycle a request pair would.
func storeThenLookup(t *testing.T, c *Cache, in LookupRequest, resp *canonical.Response) Result {
	t.Helper()
	first := c.Lookup(context.Background(), in)
	if first.Hit() {
		t.Fatal("the first lookup hit an empty cache")
	}
	if first.Writeback == nil {
		t.Fatalf("the first lookup produced no writeback token (outcome %q)", first.Outcome.Outcome)
	}
	c.Store(context.Background(), first.Writeback, resp, servedBy())
	return c.Lookup(context.Background(), in)
}

func TestCacheRoundTrip(t *testing.T) {
	c := New(NewMemoryStore(), DefaultPolicy())
	in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest(), ModelVersion: "claude-x@2026-01"}

	got := storeThenLookup(t, c, in, testResponse("cached answer"))
	if !got.Hit() {
		t.Fatalf("expected a hit, got %q", got.Outcome.Outcome)
	}
	if got.Outcome.Type == nil || *got.Outcome.Type != typeExact {
		t.Fatalf("outcome type = %v, want %q", got.Outcome.Type, typeExact)
	}
	if got.Outcome.Similarity != nil {
		t.Fatal("the exact tier must never report a similarity score")
	}
	if got.Outcome.AgeSeconds == nil {
		t.Fatal("a hit must report age_seconds (05 §6.4)")
	}
	if got.Response == nil || got.Response.Choices[0].Message.Content == nil ||
		*got.Response.Choices[0].Message.Content != "cached answer" {
		t.Fatalf("wrong content served: %+v", got.Response)
	}

	// Usage token counts survive, so the caller's numbers look normal (10 §8.2).
	if got.Response.Usage.TotalTokens != 18 {
		t.Fatalf("usage = %+v, want the stored counts", got.Response.Usage)
	}

	// The cost is zero — the caller spent nothing upstream (10 §8.2) — while the
	// avoided cost is surfaced separately for the savings measurement (07 §10.1).
	if got.Response.Usage.EstimatedCost == nil || got.Response.Usage.EstimatedCost.Amount != "0" {
		t.Fatalf("caller-visible cost = %+v, want an explicit zero", got.Response.Usage.EstimatedCost)
	}
	if got.AvoidedCost == nil || got.AvoidedCost.Amount != "0.0021" {
		t.Fatalf("avoided cost = %+v, want the original 0.0021", got.AvoidedCost)
	}

	// The original request's identity and metadata must not be replayed.
	if got.Response.ID != "" {
		t.Fatalf("the original request id %q leaked into the hit", got.Response.ID)
	}
	if got.Response.Gateway.RequestID != "" || len(got.Response.Gateway.Attempts) != 0 ||
		got.Response.Gateway.LatencyMS.Total != 0 {
		t.Fatalf("the original gateway metadata leaked into the hit: %+v", got.Response.Gateway)
	}

	// A hit is not re-written: refreshing the TTL on read would let a popular
	// entry outlive its staleness bound indefinitely (07 §8.1).
	if got.Writeback != nil {
		t.Fatal("a hit produced a writeback token; the entry's TTL would renew itself")
	}

	// The savings were recorded.
	if total := c.Metrics().TotalSavings(); total != "0.0021" {
		t.Fatalf("recorded savings = %q, want 0.0021", total)
	}
}

// TestCacheNoCrossTenantHit is the hard isolation test at the Cache level
// (07 §4.4, §11, 14 §5). Tenant A writes; tenant B sends the byte-identical
// request and must miss.
func TestCacheNoCrossTenantHit(t *testing.T) {
	store := NewMemoryStore()
	c := New(store, DefaultPolicy())

	a := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}
	if got := storeThenLookup(t, c, a, testResponse("acme private answer")); !got.Hit() {
		t.Fatal("tenant A could not read its own entry")
	}

	// Byte-identical request, different credential.
	b := LookupRequest{Principal: otherTenant(), Request: simpleRequest()}
	got := c.Lookup(context.Background(), b)
	if got.Hit() {
		t.Fatal("CROSS-TENANT HIT: tenant B was served tenant A's cached answer")
	}
	if got.Response != nil || got.Entry != nil {
		t.Fatal("tenant B received entry data on a miss")
	}

	// Every narrowing of the scope isolates too.
	base := testPrincipal()
	for _, p := range []auth.Principal{
		{Team: base.Team, Product: base.Product, Environment: "staging", PolicyRef: base.PolicyRef},
		{Team: base.Team, Product: "other-bot", Environment: base.Environment, PolicyRef: base.PolicyRef},
		{Team: base.Team, Product: base.Product, Environment: base.Environment, PolicyRef: "bundle-b"},
		{},
	} {
		if c.Lookup(context.Background(), LookupRequest{Principal: p, Request: simpleRequest()}).Hit() {
			t.Fatalf("scope %+v read outside its boundary", ScopeOf(p))
		}
	}

	// And the entry itself is still there for its owner — the misses above were
	// isolation, not eviction.
	if !c.Lookup(context.Background(), a).Hit() {
		t.Fatal("tenant A lost its entry")
	}
	if store.Len() != 1 {
		t.Fatalf("expected exactly one stored entry, got %d", store.Len())
	}
}

// TestCacheAlwaysFailsOpen is the hard invariant of 04 §2.5: the cache can NEVER
// fail a request. Every hostile store below must yield a miss and no error.
func TestCacheAlwaysFailsOpen(t *testing.T) {
	in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}

	t.Run("unreachable redis", func(t *testing.T) {
		// A real go-redis client against a dead port, exercising the production
		// error path with no live Redis.
		c := New(unreachableRedis(), DefaultPolicy(), WithLookupTimeout(200*time.Millisecond))
		got := c.Lookup(context.Background(), in)
		if got.Outcome.Outcome != outcomeMiss {
			t.Fatalf("outcome = %q, want a miss", got.Outcome.Outcome)
		}
		// A miss must still hand back a writeback token: the request proceeds to
		// a provider call, and its result is still worth capturing.
		if got.Writeback == nil {
			t.Fatal("a store-error miss dropped the writeback token")
		}
		if n := c.Metrics().Snapshot().StoreErrors[OpGet]; n != 1 {
			t.Fatalf("store errors = %d, want 1 — fail-open must still be visible", n)
		}

		// The write path fails open too.
		c.Store(context.Background(), got.Writeback, testResponse("x"), servedBy())
		if n := c.Metrics().Snapshot().StoreErrors[OpSet]; n != 1 {
			t.Fatalf("set errors = %d, want 1", n)
		}
	})

	t.Run("erroring store", func(t *testing.T) {
		fs := &failingStore{err: errors.New("connection reset by peer")}
		c := New(fs, DefaultPolicy())
		if got := c.Lookup(context.Background(), in); got.Outcome.Outcome != outcomeMiss {
			t.Fatalf("outcome = %q, want a miss", got.Outcome.Outcome)
		}
	})

	t.Run("hanging store is bounded by the lookup budget", func(t *testing.T) {
		// 04 §2.5: "if it does not return in budget, the request proceeds as a
		// miss." A slow store must cost the request the budget and no more.
		hs := newHangingStore()
		c := New(hs, DefaultPolicy(), WithLookupTimeout(30*time.Millisecond))

		start := time.Now()
		got := c.Lookup(context.Background(), in)
		elapsed := time.Since(start)

		if got.Outcome.Outcome != outcomeMiss {
			t.Fatalf("outcome = %q, want a miss", got.Outcome.Outcome)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("lookup took %v; the budget did not bound it", elapsed)
		}
		select {
		case <-hs.started:
		default:
			t.Fatal("the store was never called")
		}
	})

	t.Run("corrupt entry", func(t *testing.T) {
		c := New(&corruptStore{payload: []byte("this is not json at all")}, DefaultPolicy())
		if got := c.Lookup(context.Background(), in); got.Outcome.Outcome != outcomeMiss {
			t.Fatalf("outcome = %q, want a miss", got.Outcome.Outcome)
		}
		if c.Metrics().Snapshot().CorruptEntries != 1 {
			t.Fatal("a corrupt entry was not counted")
		}
	})

	t.Run("entry from a future schema version", func(t *testing.T) {
		// A rollout reading a shape it does not understand must miss, never
		// deserialize partially and serve what parsed.
		c := New(&corruptStore{payload: []byte(`{"v":999,"response":{"choices":[]}}`)}, DefaultPolicy())
		if got := c.Lookup(context.Background(), in); got.Outcome.Outcome != outcomeMiss {
			t.Fatalf("outcome = %q, want a miss", got.Outcome.Outcome)
		}
	})

	t.Run("no store configured", func(t *testing.T) {
		c := New(nil, DefaultPolicy())
		if got := c.Lookup(context.Background(), in); got.Outcome.Outcome != outcomeMiss {
			t.Fatalf("outcome = %q, want a miss", got.Outcome.Outcome)
		}
		// And storing is a no-op rather than a panic.
		c.Store(context.Background(), &Writeback{Key: Key{Full: "k"}, TTL: time.Minute}, testResponse("x"), nil)
	})

	t.Run("already-cancelled request context", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		c := New(NewMemoryStore(), DefaultPolicy())
		if got := c.Lookup(ctx, in); got.Hit() {
			t.Fatal("a cancelled context produced a hit")
		}
	})
}

// TestCacheIneligibleReportsBypass asserts an ineligible request reports `bypass`
// to the caller (05 §6.4) and never touches the store.
func TestCacheIneligibleReportsBypass(t *testing.T) {
	fs := &failingStore{err: errors.New("must not be called")}
	c := New(fs, DefaultPolicy())

	req := simpleRequest()
	req.Cache = &canonical.CacheControl{Mode: string(ModeDeny)}

	got := c.Lookup(context.Background(), LookupRequest{Principal: testPrincipal(), Request: req})
	if got.Outcome.Outcome != outcomeBypass {
		t.Fatalf("outcome = %q, want %q", got.Outcome.Outcome, outcomeBypass)
	}
	if got.Writeback != nil {
		t.Fatal("deny produced a writeback token; the response would be stored")
	}
	if fs.calls != 0 {
		t.Fatalf("the store was consulted %d times for an ineligible request", fs.calls)
	}

	snap := c.Metrics().Snapshot()
	if snap.Lookups[LookupLabels{Outcome: MetricIneligible, Logical: "chat-default", Reason: ReasonDirectiveDeny}] != 1 {
		t.Fatalf("ineligible lookup not recorded with its reason: %+v", snap.Lookups)
	}
}

// TestCacheDirectiveModesEndToEnd drives the four modes through the real store, so
// the read/write split is asserted on behavior and not only on the gate's verdict.
func TestCacheDirectiveModesEndToEnd(t *testing.T) {
	seed := func(t *testing.T) (*Cache, *MemoryStore) {
		t.Helper()
		store := NewMemoryStore()
		c := New(store, DefaultPolicy())
		in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}
		if got := storeThenLookup(t, c, in, testResponse("seeded")); !got.Hit() {
			t.Fatal("seeding failed")
		}
		return c, store
	}

	t.Run("deny forces a fresh generation and stores nothing", func(t *testing.T) {
		c, store := seed(t)
		before := store.Len()

		req := simpleRequest()
		req.Cache = &canonical.CacheControl{Mode: string(ModeDeny)}
		got := c.Lookup(context.Background(), LookupRequest{Principal: testPrincipal(), Request: req})
		if got.Hit() {
			t.Fatal("deny was served from cache")
		}
		c.Store(context.Background(), got.Writeback, testResponse("fresh"), servedBy())
		if store.Len() != before {
			t.Fatal("deny wrote an entry")
		}
	})

	t.Run("readonly serves the entry but writes nothing new", func(t *testing.T) {
		c, store := seed(t)

		req := simpleRequest()
		req.Cache = &canonical.CacheControl{Mode: string(ModeReadOnly)}
		got := c.Lookup(context.Background(), LookupRequest{Principal: testPrincipal(), Request: req})
		if !got.Hit() {
			t.Fatal("readonly did not read")
		}
		if got.Writeback != nil {
			t.Fatal("readonly produced a writeback token")
		}

		// A readonly MISS also stores nothing.
		other := simpleRequest()
		other.Messages[0].Content = canonical.TextContent("something else")
		other.Cache = &canonical.CacheControl{Mode: string(ModeReadOnly)}
		miss := c.Lookup(context.Background(), LookupRequest{Principal: testPrincipal(), Request: other})
		if miss.Hit() || miss.Writeback != nil {
			t.Fatalf("readonly miss = %+v, want a miss with no writeback", miss)
		}
		before := store.Len()
		c.Store(context.Background(), miss.Writeback, testResponse("fresh"), servedBy())
		if store.Len() != before {
			t.Fatal("a readonly miss wrote an entry")
		}
	})

	t.Run("refresh bypasses the read and repairs the entry", func(t *testing.T) {
		c, _ := seed(t)

		req := simpleRequest()
		req.Cache = &canonical.CacheControl{Mode: string(ModeRefresh)}
		got := c.Lookup(context.Background(), LookupRequest{Principal: testPrincipal(), Request: req})
		if got.Hit() {
			t.Fatal("refresh was served from cache")
		}
		if got.Writeback == nil {
			t.Fatal("refresh produced no writeback token; the fresh result would be discarded")
		}

		c.Store(context.Background(), got.Writeback, testResponse("repaired"), servedBy())

		// A subsequent ordinary read sees the repaired answer, which is the point
		// of refresh: it fixes a suspect entry in one call.
		after := c.Lookup(context.Background(), LookupRequest{Principal: testPrincipal(), Request: simpleRequest()})
		if !after.Hit() {
			t.Fatal("the refreshed entry is not readable")
		}
		if *after.Response.Choices[0].Message.Content != "repaired" {
			t.Fatalf("read back %q, want the repaired answer", *after.Response.Choices[0].Message.Content)
		}
	})

	t.Run("allow reads and writes", func(t *testing.T) {
		c, _ := seed(t)
		req := simpleRequest()
		req.Cache = &canonical.CacheControl{Mode: string(ModeAllow)}
		got := c.Lookup(context.Background(), LookupRequest{Principal: testPrincipal(), Request: req})
		if !got.Hit() {
			t.Fatal("allow did not read")
		}
	})
}

// TestCacheTemperatureNotCachedWithoutOptIn is the 07 §4.3 rule end to end: a
// sampled request must not be served from cache and must not populate it.
func TestCacheTemperatureNotCachedWithoutOptIn(t *testing.T) {
	store := NewMemoryStore()
	c := New(store, DefaultPolicy())

	sampled := simpleRequest()
	sampled.Temperature = ptrFloat(0.7)

	in := LookupRequest{Principal: testPrincipal(), Request: sampled}
	got := c.Lookup(context.Background(), in)
	if got.Outcome.Outcome != outcomeBypass {
		t.Fatalf("outcome = %q, want %q", got.Outcome.Outcome, outcomeBypass)
	}
	if got.Writeback != nil {
		t.Fatal("a sampled request produced a writeback token")
	}
	c.Store(context.Background(), got.Writeback, testResponse("sample one"), servedBy())
	if store.Len() != 0 {
		t.Fatal("a sampled generation was written to the cache")
	}

	// With the explicit opt-in it round-trips.
	optedIn := simpleRequest()
	optedIn.Temperature = ptrFloat(0.7)
	optedIn.Cache = &canonical.CacheControl{Mode: string(ModeAllow)}
	optIn := LookupRequest{Principal: testPrincipal(), Request: optedIn}
	if hit := storeThenLookup(t, c, optIn, testResponse("sample one")); !hit.Hit() {
		t.Fatal("cache: allow did not opt the sampled request in")
	}

	// And the opt-in does not leak across to the non-opted request: the directive
	// is not in the key, but the gate refuses the non-opted request before any
	// lookup happens.
	if c.Lookup(context.Background(), in).Hit() {
		t.Fatal("a non-opted sampled request was served the opted-in entry")
	}
}

// TestCacheModelVersionInvalidation covers 07 §8.2: an entry produced under model
// version X is not served once the target resolves to version Y.
func TestCacheModelVersionInvalidation(t *testing.T) {
	c := New(NewMemoryStore(), DefaultPolicy())
	req := simpleRequest()

	v1 := LookupRequest{Principal: testPrincipal(), Request: req, ModelVersion: "claude-x@2026-01"}
	if got := storeThenLookup(t, c, v1, testResponse("answer from v1")); !got.Hit() {
		t.Fatal("the entry is not readable under its own version")
	}

	v2 := LookupRequest{Principal: testPrincipal(), Request: req, ModelVersion: "claude-x@2026-07"}
	got := c.Lookup(context.Background(), v2)
	if got.Hit() {
		t.Fatal("an entry from an older model version was served as a current answer")
	}
	if c.Metrics().Snapshot().VersionInvalidated != 1 {
		t.Fatal("the version invalidation was not counted")
	}
	// The retired entry is still replaced rather than orphaned: the miss carries a
	// writeback token, so the fresh answer takes its place at the same key.
	if got.Writeback == nil {
		t.Fatal("a version-invalidated miss dropped the writeback token")
	}

	// With no version signal the check is skipped rather than guessed.
	none := LookupRequest{Principal: testPrincipal(), Request: req}
	if !c.Lookup(context.Background(), none).Hit() {
		t.Fatal("an absent version signal was treated as a mismatch")
	}
}

// TestCacheStalenessBounds covers TTL expiry and the per-request max-staleness
// refusal (07 §6.3, §8.1).
func TestCacheStalenessBounds(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	clock := func() time.Time { return now }

	store := NewMemoryStore()
	store.SetClock(clock)
	policy := DefaultPolicy()
	policy.DefaultTTL = time.Hour
	c := New(store, policy, WithClock(clock))

	in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}
	if got := storeThenLookup(t, c, in, testResponse("aging answer")); !got.Hit() {
		t.Fatal("fresh entry not readable")
	}

	now = now.Add(10 * time.Minute)
	got := c.Lookup(context.Background(), in)
	if !got.Hit() {
		t.Fatal("entry expired inside its TTL")
	}
	if got.Outcome.AgeSeconds == nil || *got.Outcome.AgeSeconds != 600 {
		t.Fatalf("age_seconds = %v, want 600", got.Outcome.AgeSeconds)
	}

	// max_staleness refuses an entry older than the caller tolerates. Always
	// honored: it makes the cache more conservative (07 §6.3).
	strict := in
	strict.MaxStaleness = 5 * time.Minute
	if c.Lookup(context.Background(), strict).Hit() {
		t.Fatal("an entry older than max_staleness was served")
	}
	lenient := in
	lenient.MaxStaleness = 30 * time.Minute
	if !c.Lookup(context.Background(), lenient).Hit() {
		t.Fatal("an entry inside max_staleness was refused")
	}

	// Past the TTL the store itself stops returning it.
	now = now.Add(time.Hour)
	if c.Lookup(context.Background(), in).Hit() {
		t.Fatal("an entry past its TTL was served")
	}
}

// TestCacheRejectsFutureDatedEntry covers writer clock skew: a future-dated entry
// treated as fresh would defeat max-staleness entirely.
func TestCacheRejectsFutureDatedEntry(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	store := NewMemoryStore()

	// Write with a clock an hour ahead, read with the real one.
	writer := New(store, DefaultPolicy(), WithClock(func() time.Time { return now.Add(time.Hour) }))
	reader := New(store, DefaultPolicy(), WithClock(func() time.Time { return now }))

	in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}
	first := writer.Lookup(context.Background(), in)
	writer.Store(context.Background(), first.Writeback, testResponse("skewed"), servedBy())

	if reader.Lookup(context.Background(), in).Hit() {
		t.Fatal("a future-dated entry was served; max_staleness would be unenforceable")
	}
}

// TestCacheEntrySizeCap covers 07 §9.1: a very large response may be
// not-worth-caching.
func TestCacheEntrySizeCap(t *testing.T) {
	store := NewMemoryStore()
	policy := DefaultPolicy()
	policy.MaxEntryBytes = 256
	c := New(store, policy)

	in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}
	first := c.Lookup(context.Background(), in)
	c.Store(context.Background(), first.Writeback, testResponse(strings.Repeat("x", 4096)), servedBy())

	if store.Len() != 0 {
		t.Fatal("an oversized entry was stored")
	}
	if c.Metrics().Snapshot().EntriesTooLarge != 1 {
		t.Fatal("the oversized entry was not counted")
	}
	// And the request path is unaffected: the next lookup simply misses.
	if c.Lookup(context.Background(), in).Hit() {
		t.Fatal("an oversized entry became readable")
	}
}

func TestCacheWriteBehindDetachesFromTheRequestContext(t *testing.T) {
	store := NewMemoryStore()
	c := New(store, DefaultPolicy())

	in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}
	first := c.Lookup(context.Background(), in)

	// Cancel the request context, exactly as egress does the instant the response
	// is written. A write-behind that inherited it would never run.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	<-c.WriteBehind(ctx, first.Writeback, testResponse("written behind"), servedBy())

	if store.Len() != 1 {
		t.Fatal("the write-behind was cancelled with the request")
	}
	if !c.Lookup(context.Background(), in).Hit() {
		t.Fatal("the write-behind entry is not readable")
	}
}

func TestCacheWriteBehindWithNoTokenIsANoOp(t *testing.T) {
	c := New(NewMemoryStore(), DefaultPolicy())
	// Closing promptly with no work is what lets the request path ignore the
	// channel unconditionally.
	select {
	case <-c.WriteBehind(context.Background(), nil, testResponse("x"), nil):
	case <-time.After(time.Second):
		t.Fatal("WriteBehind with a nil token never settled")
	}
}

// TestCacheRefusesToStoreWithoutATTL asserts an entry never lands without a
// staleness bound (07 §8.1).
func TestCacheRefusesToStoreWithoutATTL(t *testing.T) {
	store := NewMemoryStore()
	c := New(store, DefaultPolicy())
	c.Store(context.Background(), &Writeback{Key: Key{Full: "k"}, TTL: 0}, testResponse("x"), nil)
	if store.Len() != 0 {
		t.Fatal("an entry with no TTL was stored")
	}
}

// TestCachePurge covers all three granularities of 07 §8.3. Unlike the request
// path, purge reports its errors — "the entry will expire eventually" is not an
// acceptable answer to a compliance deletion.
func TestCachePurge(t *testing.T) {
	t.Run("single entry", func(t *testing.T) {
		c := New(NewMemoryStore(), DefaultPolicy())
		in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}
		hit := storeThenLookup(t, c, in, testResponse("bad answer"))
		if !hit.Hit() {
			t.Fatal("seeding failed")
		}

		key, err := DeriveKey(ScopeOf(testPrincipal()), simpleRequest(), c.Policy().keyOptions())
		if err != nil {
			t.Fatalf("DeriveKey: %v", err)
		}
		if err := c.PurgeKey(context.Background(), key); err != nil {
			t.Fatalf("PurgeKey: %v", err)
		}
		if c.Lookup(context.Background(), in).Hit() {
			t.Fatal("the purged entry is still served")
		}
	})

	t.Run("scope", func(t *testing.T) {
		store := NewMemoryStore()
		c := New(store, DefaultPolicy())

		// Two tenants, two entries.
		for _, p := range []auth.Principal{testPrincipal(), otherTenant()} {
			in := LookupRequest{Principal: p, Request: simpleRequest()}
			first := c.Lookup(context.Background(), in)
			c.Store(context.Background(), first.Writeback, testResponse("answer"), servedBy())
		}
		if store.Len() != 2 {
			t.Fatalf("expected 2 entries, got %d", store.Len())
		}

		if err := c.PurgeScope(context.Background(), ScopeOf(testPrincipal())); err != nil {
			t.Fatalf("PurgeScope: %v", err)
		}
		if c.Lookup(context.Background(), LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}).Hit() {
			t.Fatal("the purged scope is still served")
		}
		// The purge must not cross the boundary in the other direction either.
		if !c.Lookup(context.Background(), LookupRequest{Principal: otherTenant(), Request: simpleRequest()}).Hit() {
			t.Fatal("purging one scope removed another scope's entry")
		}
	})

	t.Run("semantics version", func(t *testing.T) {
		store := NewMemoryStore()
		c := New(store, DefaultPolicy())
		in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}
		first := c.Lookup(context.Background(), in)
		c.Store(context.Background(), first.Writeback, testResponse("answer"), servedBy())

		// The cheap global invalidation is a version bump: every prior key becomes
		// unreachable with no store work at all.
		bumped := DefaultPolicy()
		bumped.SemanticsVersion = "2"
		if New(store, bumped).Lookup(context.Background(), in).Hit() {
			t.Fatal("a semantics-version bump left prior entries reachable")
		}
		// The sweep then makes them provably gone, which compliance requires.
		if err := c.PurgeSemanticsVersion(context.Background(), DefaultSemanticsVersion); err != nil {
			t.Fatalf("PurgeSemanticsVersion: %v", err)
		}
		if store.Len() != 0 {
			t.Fatalf("%d entries survived the version purge", store.Len())
		}
	})

	t.Run("purge reports failures rather than swallowing them", func(t *testing.T) {
		fs := &failingStore{err: errors.New("store down")}
		c := New(fs, DefaultPolicy())
		if err := c.PurgeKey(context.Background(), Key{Full: "k"}); err == nil {
			t.Fatal("a failed single-entry purge reported success")
		}
		if err := c.PurgeScope(context.Background(), ScopeOf(testPrincipal())); err == nil {
			t.Fatal("a failed scope purge reported success")
		}
		if err := c.PurgeSemanticsVersion(context.Background(), "1"); err == nil {
			t.Fatal("a failed version purge reported success")
		}
		// Degenerate inputs are refused rather than interpreted as "purge all".
		if err := c.PurgeSemanticsVersion(context.Background(), ""); err == nil {
			t.Fatal("an empty version purge was accepted")
		}
		nostore := New(nil, DefaultPolicy())
		if err := nostore.PurgeKey(context.Background(), Key{Full: "k"}); err == nil {
			t.Fatal("purging with no store reported success")
		}
	})
}

// TestCacheLatencyIsRecordedForEveryOutcome covers 07 §9.4: the lookup's cost is
// spent even when it saves nothing, so it is measured on misses too.
func TestCacheLatencyIsRecordedForEveryOutcome(t *testing.T) {
	c := New(NewMemoryStore(), DefaultPolicy())
	in := LookupRequest{Principal: testPrincipal(), Request: simpleRequest()}

	c.Lookup(context.Background(), in)
	first := c.Lookup(context.Background(), in)
	c.Store(context.Background(), first.Writeback, testResponse("x"), servedBy())
	c.Lookup(context.Background(), in)

	snap := c.Metrics().Snapshot()
	if snap.Latency[MetricMiss].Count != 2 {
		t.Fatalf("miss latency count = %d, want 2", snap.Latency[MetricMiss].Count)
	}
	if snap.Latency[MetricExactHit].Count != 1 {
		t.Fatalf("hit latency count = %d, want 1", snap.Latency[MetricExactHit].Count)
	}

	rate, hits, total := c.Metrics().HitRate()
	if hits != 1 || total != 3 {
		t.Fatalf("HitRate counts = %d/%d, want 1/3", hits, total)
	}
	if rate <= 0.33 || rate >= 0.34 {
		t.Fatalf("hit rate = %v, want ~0.333", rate)
	}
}

// TestCacheConcurrentLookupsAndWrites drives the Cache from many goroutines so the
// race detector covers the metrics sink and the store together.
func TestCacheConcurrentLookupsAndWrites(t *testing.T) {
	c := New(NewMemoryStore(), DefaultPolicy())
	const workers = 12
	done := make(chan struct{})

	for i := 0; i < workers; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			req := simpleRequest()
			req.Messages[0].Content = canonical.TextContent("question " + string(rune('a'+i%3)))
			in := LookupRequest{Principal: testPrincipal(), Request: req, ModelVersion: "v1"}
			for j := 0; j < 100; j++ {
				got := c.Lookup(context.Background(), in)
				if got.Writeback != nil {
					<-c.WriteBehind(context.Background(), got.Writeback, testResponse("answer"), servedBy())
				}
			}
		}(i)
	}
	for i := 0; i < workers; i++ {
		<-done
	}
	if _, _, total := c.Metrics().HitRate(); total != workers*100 {
		t.Fatalf("recorded %d lookups, want %d", total, workers*100)
	}
}
