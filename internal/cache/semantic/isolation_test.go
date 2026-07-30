package semantic

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// This file tests the guarantee 14-security §5 calls the strongest requirement in the
// document:
//
//	"No tenant's data, budget, or computed result may ever reach another tenant.
//	Cross-tenant leakage is a critical failure, categorically worse than downtime."
//
// and, for this component specifically:
//
//	"a cross-tenant semantic cache would leak on merely SIMILAR prompts, not just
//	identical ones. The tenant partition must therefore be applied to the semantic
//	index itself, so that similarity search never ranges across tenants."
//
// Every test here asserts the same thing from a different angle, on purpose. This is
// the bug 14 §5 calls "the single worst bug this system can have", and one test is not
// enough coverage for it.

// TestNoCrossTenantHitOnIdenticalPrompts is the base case: two tenants, byte-identical
// prompts, and the second must miss.
//
// It is not enough on its own — an implementation that filtered after lookup would pass
// it — which is why the tests below exist. It is here because if it ever fails,
// nothing else matters.
func TestNoCrossTenantHitOnIdenticalPrompts(t *testing.T) {
	emb := NewFakeEmbedder(0)
	idx := NewMemoryIndex()
	c := New(emb, idx, servingPolicy(emb))

	const question = "How do I reset my password?"
	seed(t, c, "acme", question, "Use the reset link on the login page.")

	// Tenant "globex" asks the SAME question. Its answer may depend on its own system
	// prompt, tool set, corpus, or persona — bound outside the visible prompt (07 §4.4)
	// — so a hit would be wrong even before it was a leak.
	res := c.Lookup(context.Background(), lookupFor("globex", question))
	if res.Hit() {
		t.Fatalf("CROSS-TENANT HIT: globex was served acme's cached answer (similarity %.4f)", res.Similarity)
	}
	if res.Reason != "no_neighbour" {
		// The reason matters: "no_neighbour" means the foreign vector was never a
		// candidate. Any other reason would mean it WAS a candidate and something
		// downstream rejected it, which is the post-filter posture 14 §5 forbids.
		t.Fatalf("globex missed for reason %q; want %q — a foreign vector must never enter the candidate set",
			res.Reason, "no_neighbour")
	}
}

// TestNearestNeighbourBelongingToAnotherTenantIsAMiss is the case the design calls out
// explicitly and the one an implementation is most likely to get subtly wrong.
//
// The other tenant's entry is not merely present — it is the CLOSEST vector in the
// whole index, closer than anything the searching tenant owns. The correct result is a
// MISS. Not a hit that was filtered out, not a fallback to the second-best: a miss,
// because the foreign vector was never a candidate to be ranked in the first place.
func TestNearestNeighbourBelongingToAnotherTenantIsAMiss(t *testing.T) {
	emb := NewFakeEmbedder(0)
	idx := NewMemoryIndex()
	c := New(emb, idx, servingPolicy(emb))

	const question = "How do I reset my password?"

	// acme holds the EXACT question globex is about to ask — similarity 1.0, the
	// nearest possible neighbour.
	seed(t, c, "acme", question, "ACME INTERNAL: use the SSO reset console.")
	// globex holds something unrelated, so it has a vector of its own and the search
	// reaches a non-empty bucket. Without this, a passing test could not distinguish
	// "isolated correctly" from "index is empty for this tenant".
	seed(t, c, "globex", "What are your office hours?", "Nine to five, weekdays.")

	res := c.Lookup(context.Background(), lookupFor("globex", question))
	if res.Hit() {
		t.Fatalf("CROSS-TENANT HIT: globex received acme's answer at similarity %.4f", res.Similarity)
	}
	if res.Response != nil || res.Entry != nil {
		t.Fatal("a non-hit must carry no response and no entry")
	}
	// And the isolation counter must be ZERO: nothing violated the contract here. A
	// non-zero count would mean the index handed over a foreign candidate and the
	// re-assertion caught it, which is a different (and much worse) situation than the
	// filter simply working.
	if v := c.Metrics().Snapshot().IsolationViolations; v != 0 {
		t.Fatalf("isolation violations = %d; the partition filter should have prevented the candidate ever forming", v)
	}
}

// TestPartitionsAreSeparateBucketsNotAFilteredList asserts the mechanism rather than the
// behaviour.
//
// 14 §5: "a post-lookup filter can be forgotten in one code path; a tenant-scoped key
// structurally cannot return another tenant's entry because the other tenant's entries
// live at different keys." This test reads the index's internal shape to confirm the
// two tenants' vectors really do live in different places — behaviour tests cannot
// distinguish a correct partition from a correct filter, and the distinction is the
// whole guarantee.
func TestPartitionsAreSeparateBucketsNotAFilteredList(t *testing.T) {
	emb := NewFakeEmbedder(0)
	idx := NewMemoryIndex()
	c := New(emb, idx, servingPolicy(emb))

	const question = "How do I reset my password?"
	seed(t, c, "acme", question, "acme answer")
	seed(t, c, "globex", question, "globex answer")

	parts := idx.Partitions()
	if len(parts) != 2 {
		t.Fatalf("identical prompts from two tenants produced %d partitions; want 2 — "+
			"one bucket would mean similarity can range across the boundary", len(parts))
	}
	if idx.Len() != 2 {
		t.Fatalf("index holds %d points; want 2", idx.Len())
	}
}

// TestIsolationViolationDiscardsTheWholeResponse exercises the defence that should be
// dead code forever.
//
// leakyIndex is a deliberately broken index that ignores the partition filter — the bug
// this design exists to survive. When it hands back a foreign candidate, the correct
// behaviour is to discard the ENTIRE response and count the event, not to drop the
// offender and serve whatever else came back. If the index just violated its filter
// contract, nothing in that response is trustworthy.
func TestIsolationViolationDiscardsTheWholeResponse(t *testing.T) {
	emb := NewFakeEmbedder(0)
	mem := NewMemoryIndex()
	c := New(emb, &leakyIndex{inner: mem}, servingPolicy(emb))

	const question = "How do I reset my password?"
	seed(t, c, "acme", question, "ACME INTERNAL: use the SSO reset console.")

	res := c.Lookup(context.Background(), lookupFor("globex", question))
	if res.Hit() {
		t.Fatal("CROSS-TENANT HIT through a broken index: the re-assertion did not fire")
	}
	if res.Reason != "isolation_violation" {
		t.Fatalf("reason = %q; want %q — the violation must be named, not folded into an ordinary miss",
			res.Reason, "isolation_violation")
	}
	if v := c.Metrics().Snapshot().IsolationViolations; v != 1 {
		t.Fatalf("isolation violations = %d; want 1 — a violation that is not counted is a violation nobody learns about", v)
	}
}

// TestSearchRefusesAZeroPartition asserts that an unpartitioned search is refused
// rather than defaulted.
//
// An index that treated a missing partition as "search everything" would turn one
// forgotten argument into a fleet-wide cross-tenant leak. Both implementations must
// refuse.
func TestSearchRefusesAZeroPartition(t *testing.T) {
	vec := []float32{1, 0, 0, 0}

	mem := NewMemoryIndex()
	if _, err := mem.Search(context.Background(), Partition{}, vec, 1, time.Now()); err == nil {
		t.Fatal("MemoryIndex searched with no partition; an unpartitioned search is a search across every tenant")
	}
	if err := mem.Upsert(context.Background(), Partition{}, Record{ID: "x", Vector: vec, ExpiresAtUnix: 1}); err == nil {
		t.Fatal("MemoryIndex indexed a point with no partition")
	}

	q, err := NewQdrantIndex(QdrantConfig{BaseURL: "http://127.0.0.1:1", Collection: "c", Dimensions: 4})
	if err != nil {
		t.Fatalf("NewQdrantIndex: %v", err)
	}
	if _, err := q.Search(context.Background(), Partition{}, vec, 1, time.Now()); err == nil {
		t.Fatal("QdrantIndex searched with no partition")
	}
}

// TestQdrantSearchAppliesThePartitionInsideTheRequest asserts that the filter is sent
// to the SERVER, so pruning happens during traversal rather than after results come
// back.
//
// This is the difference 14 §5 draws between a partition and a post-filter, and it is
// invisible to a behavioural test: a client-side filter would produce identical
// results and identical test output while pulling every tenant's vectors into the
// process on every search. The only way to test it is to read the wire.
func TestQdrantSearchAppliesThePartitionInsideTheRequest(t *testing.T) {
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":[],"status":"ok","time":0.0}`))
	}))
	defer srv.Close()

	idx, err := NewQdrantIndex(QdrantConfig{
		BaseURL: srv.URL, Collection: "sem", Dimensions: 4, Client: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewQdrantIndex: %v", err)
	}

	emb := NewFakeEmbedder(4)
	part, err := PartitionOf(cache.Scope{Tenant: "acme"}, userRequest("hello"), cache.DefaultPolicy(), emb, "1")
	if err != nil {
		t.Fatalf("PartitionOf: %v", err)
	}

	if _, err := idx.Search(context.Background(), part, []float32{1, 0, 0, 0}, 1, time.Unix(1000, 0)); err != nil {
		t.Fatalf("Search: %v", err)
	}

	filter, ok := body["filter"].(map[string]any)
	if !ok {
		t.Fatal("search request carried NO filter; Qdrant would match the whole collection — every tenant in it")
	}
	must, ok := filter["must"].([]any)
	if !ok || len(must) != 2 {
		t.Fatalf("filter.must = %#v; want two conditions (partition and expiry)", filter["must"])
	}

	var sawPartition, sawExpiry bool
	for _, cond := range must {
		m, _ := cond.(map[string]any)
		switch m["key"] {
		case payloadPartition:
			match, _ := m["match"].(map[string]any)
			if match["value"] != part.ID() {
				t.Fatalf("partition filter value = %v; want %q", match["value"], part.ID())
			}
			sawPartition = true
		case payloadExpires:
			// The expiry is filtered in-search too, so a retired answer is never a
			// candidate (07 §9.2).
			sawExpiry = true
		}
	}
	if !sawPartition {
		t.Fatal("search request did not filter on the partition")
	}
	if !sawExpiry {
		t.Fatal("search request did not filter out expired points; a retired answer could be a candidate")
	}
	if body["score_threshold"] != nil {
		t.Fatal("the similarity threshold must not be pushed into the index: it is applied in exactly one place " +
			"(threshold.go), and pushing it down hides the near-miss distribution 13 §8.1 reads")
	}
}

// TestPurgeScopeRemovesOnlyOneTenant covers 07 §8.3's scope-granularity purge, which is
// how a compliance deletion reaches the semantic tier.
//
// The negative half is the important half: a purge that swept a neighbouring tenant
// would be a correctness incident dressed as a compliance action.
func TestPurgeScopeRemovesOnlyOneTenant(t *testing.T) {
	emb := NewFakeEmbedder(0)
	idx := NewMemoryIndex()
	c := New(emb, idx, servingPolicy(emb))

	seed(t, c, "acme", "How do I reset my password?", "acme answer")
	seed(t, c, "globex", "What are your office hours?", "globex answer")
	if idx.Len() != 2 {
		t.Fatalf("setup: index holds %d points; want 2", idx.Len())
	}

	scope := cache.ScopeOf(testPrincipal("acme"))
	if err := c.PurgeScope(context.Background(), scope); err != nil {
		t.Fatalf("PurgeScope: %v", err)
	}
	if idx.Len() != 1 {
		t.Fatalf("index holds %d points after purging acme; want 1 (globex's)", idx.Len())
	}

	// globex's entry must still be servable: the purge was scoped, not a sweep.
	res := c.Lookup(context.Background(), lookupFor("globex", "What are your office hours?"))
	if !res.Hit() {
		t.Fatalf("globex's own entry was purged along with acme's (reason %q)", res.Reason)
	}
}

// TestPurgeReturnsItsError asserts the one deliberate exception to fail-open.
//
// 07 §8.3 requires purge to be "prompt and verifiable" — a compliance deletion that
// silently failed is a violation, not a degradation — so unlike everything on the
// request path, purge propagates.
func TestPurgeReturnsItsError(t *testing.T) {
	emb := NewFakeEmbedder(0)
	c := New(emb, failingIndex{}, servingPolicy(emb))
	if err := c.PurgeScope(context.Background(), cache.Scope{Tenant: "acme"}); err == nil {
		t.Fatal("PurgeScope swallowed a failure; an unverifiable purge reported as success is a compliance violation")
	}

	noIndex := New(emb, nil, servingPolicy(emb))
	if err := noIndex.PurgeScope(context.Background(), cache.Scope{Tenant: "acme"}); err == nil {
		t.Fatal("PurgeScope with no index must report that it could not purge, not claim success")
	}
}

// TestScopeIDIsDerivedIdenticallyByBothCallers guards the one way a purge can silently
// do nothing.
//
// PartitionOf stamps the scope id onto every point; PurgeScope computes one to match
// against. If those two recipes ever diverged, the purge would match zero points and
// report success — an unverifiable deletion of exactly the kind 07 §8.3 rejects.
func TestScopeIDIsDerivedIdenticallyByBothCallers(t *testing.T) {
	emb := NewFakeEmbedder(0)
	scope := cache.Scope{Tenant: "acme", Product: "support", Environment: "prod", Policy: "default"}

	part, err := PartitionOf(scope, userRequest("hi"), cache.DefaultPolicy(), emb, "1")
	if err != nil {
		t.Fatalf("PartitionOf: %v", err)
	}
	if got, want := part.ScopeID(), ScopeIDOf(scope, "1"); got != want {
		t.Fatalf("partition scope id %q != purge scope id %q; a purge would match nothing and report success", got, want)
	}

	// Different scopes must not collide, or one tenant's purge would sweep another's.
	other := ScopeIDOf(cache.Scope{Tenant: "globex", Product: "support", Environment: "prod", Policy: "default"}, "1")
	if other == part.ScopeID() {
		t.Fatal("two tenants produced the same scope id")
	}
}

// TestPartitionSeparatesEveryHardScope walks 07 §5.2's requirement that the index be
// partitioned by "any field where a mismatch is a correctness error rather than a shade
// of meaning".
//
// Each case below is a field that changes the correct answer while leaving the embedded
// intent text byte-identical. If any of them shared a partition, the tier would serve a
// wrong answer at similarity 1.0 — the worst possible false positive, because no
// threshold and no verifier could ever catch it.
func TestPartitionSeparatesEveryHardScope(t *testing.T) {
	emb := NewFakeEmbedder(0)
	pol := cache.DefaultPolicy()

	base := func() *canonical.Request { return userRequest("How do I reset my password?") }
	basePart, err := PartitionOf(cache.Scope{Tenant: "acme"}, base(), pol, emb, "1")
	if err != nil {
		t.Fatalf("PartitionOf: %v", err)
	}

	maxTok := 64
	topP := 0.5
	seed64 := int64(64)

	cases := []struct {
		name   string
		mutate func(*canonical.Request)
		why    string
	}{
		{"model target", func(r *canonical.Request) { r.Model.Logical = "chat-premium" },
			"a cached answer from a different model is a different answer"},
		{"system prompt", func(r *canonical.Request) {
			r.Messages = append([]canonical.Message{{Role: canonical.RoleSystem, Content: canonical.TextContent("Respond in French.")}}, r.Messages...)
		}, "07 §4.2: the system prompt silently changes answers; a French request must not get an English cached one"},
		{"max_tokens", func(r *canonical.Request) { r.MaxTokens = &maxTok },
			"a truncated completion served to a request that allowed room for a full one is a wrong answer that looks right"},
		{"top_p", func(r *canonical.Request) { r.TopP = &topP }, "decoding parameters shape the output"},
		{"seed", func(r *canonical.Request) { r.Seed = &seed64 }, "seed 1 and seed 2 must not share an entry"},
		{"stop", func(r *canonical.Request) { r.Stop = []string{"\n\n"} }, "stop sequences truncate the answer"},
		{"response_format", func(r *canonical.Request) {
			r.ResponseFormat = &canonical.ResponseFormat{Type: "json_object"}
		}, "a text answer must never be served to a json request"},
		{"routing hints", func(r *canonical.Request) { r.Routing = &canonical.RoutingHints{Prefer: []string{"anthropic"}} },
			"routing hints steer which model answers"},
		{"tool set", func(r *canonical.Request) {
			r.Tools = []canonical.Tool{{Type: "function", Function: canonical.ToolFunction{Name: "lookup"}}}
		}, "the tool inventory shapes the answer even when no tool is called"},
		{"provider options", func(r *canonical.Request) {
			r.ProviderOptions = map[string]json.RawMessage{"openai": json.RawMessage(`{"logit_bias":{"1":10}}`)}
		}, "provider options can change generation outright"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := base()
			tc.mutate(req)
			part, err := PartitionOf(cache.Scope{Tenant: "acme"}, req, pol, emb, "1")
			if err != nil {
				t.Fatalf("PartitionOf: %v", err)
			}
			if part.ID() == basePart.ID() {
				t.Fatalf("%s did not change the partition: %s", tc.name, tc.why)
			}
		})
	}

	// And the embedder's identity, which is what makes 07 §5.5's "an embedding-model
	// change is a full semantic-cache rebuild" a mechanism rather than a note.
	t.Run("embedding model", func(t *testing.T) {
		other := stubEmbedder{id: "other-model", dims: emb.Dimensions()}
		part, err := PartitionOf(cache.Scope{Tenant: "acme"}, base(), pol, other, "1")
		if err != nil {
			t.Fatalf("PartitionOf: %v", err)
		}
		if part.ID() == basePart.ID() {
			t.Fatal("a different embedding model shared a partition; old vectors would be compared under a new geometry")
		}
	})

	// And the semantics version, the tier's own invalidation lever (07 §8.3).
	t.Run("semantics version", func(t *testing.T) {
		part, err := PartitionOf(cache.Scope{Tenant: "acme"}, base(), pol, emb, "2")
		if err != nil {
			t.Fatalf("PartitionOf: %v", err)
		}
		if part.ID() == basePart.ID() {
			t.Fatal("bumping the semantics version left prior vectors reachable")
		}
	})
}

type stubEmbedder struct {
	id   string
	dims int
}

func (s stubEmbedder) Embed(context.Context, string) ([]float32, error) {
	return make([]float32, s.dims), nil
}
func (s stubEmbedder) Identity() string { return s.id }
func (s stubEmbedder) Dimensions() int  { return s.dims }

// TestPartitionHonorsTheExactTierKeyPromotions asserts the composition point that stops
// the two tiers from disagreeing about what a distinct request is.
//
// A deployment that promotes `user` into the exact key and not into the semantic
// partition would have tightened one tier while leaving the other wide — a semantic hit
// could cross the very boundary the exact key was configured to respect.
func TestPartitionHonorsTheExactTierKeyPromotions(t *testing.T) {
	emb := NewFakeEmbedder(0)

	reqA := userRequest("hello")
	reqA.User = "user-1"
	reqB := userRequest("hello")
	reqB.User = "user-2"

	off := cache.DefaultPolicy()
	a, _ := PartitionOf(cache.Scope{Tenant: "acme"}, reqA, off, emb, "1")
	b, _ := PartitionOf(cache.Scope{Tenant: "acme"}, reqB, off, emb, "1")
	if a.ID() != b.ID() {
		t.Fatal("with KeyIncludeUser off, `user` must not partition — that would eliminate the FAQ savings the tier exists for")
	}

	on := cache.DefaultPolicy()
	on.KeyIncludeUser = true
	a2, _ := PartitionOf(cache.Scope{Tenant: "acme"}, reqA, on, emb, "1")
	b2, _ := PartitionOf(cache.Scope{Tenant: "acme"}, reqB, on, emb, "1")
	if a2.ID() == b2.ID() {
		t.Fatal("with KeyIncludeUser on, the semantic partition ignored it; the semantic tier would cross a boundary the exact tier respects")
	}

	meta := cache.DefaultPolicy()
	meta.KeyedMetadataFields = []string{"sub_tenant"}
	m1 := userRequest("hello")
	m1.Metadata = map[string]string{"sub_tenant": "one"}
	m2 := userRequest("hello")
	m2.Metadata = map[string]string{"sub_tenant": "two"}
	p1, _ := PartitionOf(cache.Scope{Tenant: "acme"}, m1, meta, emb, "1")
	p2, _ := PartitionOf(cache.Scope{Tenant: "acme"}, m2, meta, emb, "1")
	if p1.ID() == p2.ID() {
		t.Fatal("a promoted metadata field did not partition the semantic index")
	}
}
