package chaos_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
)

// Rung one of the ladder: the cache, both tiers (04 §9.1).
//
// This is the gentlest rung and therefore the one most worth pinning, because it
// is the one whose regression is silent. A cache that fails a request announces
// itself; a cache that quietly stops missing THROUGH — returning an empty answer,
// or spending the request's whole latency budget waiting on a wedged store — looks
// like the provider got slower or the model got worse, and nobody goes looking at
// the accelerator.

// TestExactCacheStoreOutageMissesThroughRatherThanFailingTheRequest is the hard
// invariant of 04 §2.5, asserted through the real HTTP surface: "the cache is a
// pure accelerator and always fails open ... THE CACHE CAN NEVER FAIL THE REQUEST."
//
// The reason this matters in production is an inversion: the cache exists to buy
// cost reduction, and a cache that can take down traffic has paid for that
// reduction with reliability — trading away more than it bought. Every hour the
// exact store is unreachable should cost money and nothing else.
func TestExactCacheStoreOutageMissesThroughRatherThanFailingTheRequest(t *testing.T) {
	h := serve(t, withCacheStore(brokenCacheStore{}))

	const requests = 4
	for i := 0; i < requests; i++ {
		r := h.post(t, cacheableBody)
		resp := mustServe(t, r, "an unreachable exact cache store must never fail a request (04 §2.5)")

		if cacheOutcome(resp) == "hit" {
			t.Fatalf("request %d reported a HIT from a store that cannot serve one; "+
				"a fail-open cache that fabricates hits is worse than one that fails", i)
		}
		if got := content(t, resp); got != h.primary.Text {
			t.Fatalf("request %d content = %q, want the provider's answer %q — miss-through "+
				"means CALL the provider, not return something plausible", i, got, h.primary.Text)
		}
	}

	// The provider must have been reached every time. Without this the test would
	// pass on a gateway that returned an empty 200 for each request: a silent
	// wrong answer is the one outcome worse than a failed one.
	if got := h.calls(); got != requests {
		t.Errorf("upstream calls = %d, want %d — every request must miss THROUGH to the provider",
			got, requests)
	}
}

// TestAWedgedCacheStoreCannotSpendTheRequestsLatencyBudget covers the failure
// shape that actually happens.
//
// A store almost never goes cleanly down; it goes SLOW, and from the gateway's
// side "unreachable" and "wedged" are the same observation with different
// patience. 04 §2.5 draws the line at a bounded wait — "if it does not return in
// budget, the request proceeds as a miss" — and 04 §8.3 explains why the bound has
// to be tight: the lookup is on the critical path of every request INCLUDING the
// ones that miss, so an unbounded one taxes the whole fleet to salvage a lookup
// that has already lost its economic argument.
//
// Without the bound this test does not merely fail, it hangs to the request
// deadline — which is precisely what a wedged Redis would do to production.
func TestAWedgedCacheStoreCannotSpendTheRequestsLatencyBudget(t *testing.T) {
	const budget = 20 * time.Millisecond

	store := &hangingCacheStore{}
	h := serve(t, withCacheStore(store,
		cache.WithLookupTimeout(budget),
		cache.WithWriteTimeout(budget),
	))

	const requests = 3
	// The ceiling is generous by two orders of magnitude against the 20ms budget,
	// so the assertion cannot flake on a loaded machine — but it is still far
	// below the 5-second request deadline an UNBOUNDED lookup would ride to, which
	// is the failure it exists to catch.
	const ceiling = 1500 * time.Millisecond

	for i := 0; i < requests; i++ {
		r := h.post(t, cacheableBody)
		mustServe(t, r, "a wedged cache store must degrade to a miss, not fail the request")

		if r.elapsed > ceiling {
			t.Fatalf("request %d took %s against a %s cache budget; the lookup is not "+
				"bounded, so a slow store spends the request's latency budget instead of "+
				"degrading to a miss (04 §2.5, §8.3)", i, r.elapsed.Round(time.Millisecond), budget)
		}
	}

	// Prove the fault was actually reached. Without this the test would pass on a
	// gateway that had skipped the cache entirely for some unrelated reason, and
	// the latency assertion above would be measuring nothing.
	if got := store.gets.Load(); got == 0 {
		t.Fatal("the wedged store was never consulted; this test asserted nothing")
	}
	if got := h.calls(); got != requests {
		t.Errorf("upstream calls = %d, want %d", got, requests)
	}
}

// TestCacheOutageIsRecordedAsADegradation asserts the ladder's per-request and
// process-wide observables for rung one.
//
// 04 §9's preamble is unconditional — "Every degradation appends to
// ctx.degradations (Section 3), so the ladder is observable per request" — and
// internal/degrade/ladder.go's own Rung.Silent comment spells out that the cache
// rung is no exception: "Silent means UNALARMED, not unrecorded ... Reading
// 'silent' as 'do not record' would make the cheapest rung the only invisible one,
// which is backwards — it is the rung most likely to be masking a slow degradation
// of hit rate."
//
// The property matters because rung one is the one that degrades QUIETLY. A cache
// outage costs only money, so nothing pages; the only way anyone learns the fleet
// spent a week paying full price is a per-request record and a health surface that
// says so. Without them the outage is indistinguishable from a workload whose hit
// rate simply got worse.
func TestCacheOutageIsRecordedAsADegradation(t *testing.T) {

	h := serve(t, withCacheStore(brokenCacheStore{}))

	r := h.post(t, cacheableBody)
	resp := mustServe(t, r, "the cache rung must not fail a request")

	if !hasDegradation(resp, degrade.KindCacheMissThrough) {
		t.Errorf("gateway.degradations = %v, want one of kind %q — a request served "+
			"through an unreachable cache carries no record that it was",
			degradationKinds(resp), degrade.KindCacheMissThrough)
	}

	status, health := h.ready(t)
	if status != http.StatusOK {
		t.Errorf("readiness = %d while only the cache was down; rung one is fail-open "+
			"and must never remove the instance from the load balancer", status)
	}
	if health.Checks["cache"] == degrade.StatusOK {
		t.Errorf("readiness reports checks[cache] = ok while the store is unreachable; " +
			"an operator cannot rule the cache in or out from this surface")
	}
	if health.Status != degrade.StatusDegraded {
		t.Errorf("readiness status = %q, want %q", health.Status, degrade.StatusDegraded)
	}
}

// TestSemanticEmbedderOutageIsAMissNeverAnError kills the embedding service.
//
// 04 §9.1 lists "embedding timeout" alongside an unreachable store on the same
// rung, and 04 §2.5 is explicit that a request whose embedding does not return in
// budget "proceeds as a miss". internal/cache/semantic proves that at the tier's
// own boundary; what is only observable from here is that the PIPELINE agrees —
// that CacheStage does not propagate the tier's trouble, and that a request whose
// semantic lookup died still reaches a provider and comes back with a real answer.
//
// The production shape this guards is a shared embedding service. It is a
// different piece of infrastructure from the vector index and from the exact
// store, on its own capacity and its own failure schedule, and it sits on the
// request path of every cache-eligible request. It failing must cost hit rate and
// nothing else.
func TestSemanticEmbedderOutageIsAMissNeverAnError(t *testing.T) {
	emb := &failingEmbedder{Embedder: semantic.NewFakeEmbedder(64)}
	h := serve(t, withSemantic(emb, semantic.NewMemoryIndex()))

	const asked = "How do I reset my password?"
	// Whitespace and case only. The exact key does not normalize either while the
	// semantic intent text does, so this pair is an exact MISS and would be a
	// semantic HIT by construction — which is what makes the absence of a hit
	// below attributable to the injected fault rather than to a weak paraphrase.
	const rephrased = "  how do i   reset my password?  "

	first := mustServe(t, h.post(t, semanticBody(asked)),
		"a dead embedder must not fail a request (04 §2.5)")
	if cacheOutcome(first) == "hit" {
		t.Fatal("the first request hit an empty cache")
	}

	second := mustServe(t, h.post(t, semanticBody(rephrased)),
		"a dead embedder must not fail the paraphrase either")
	if cacheOutcome(second) == "hit" {
		t.Errorf("cache outcome = hit with the embedder down; the tier served a "+
			"neighbour it could not have found (tier = %q)", cacheTier(second))
	}

	if got := emb.calls.Load(); got == 0 {
		t.Fatal("the embedder was never called, so the injected fault was never reached " +
			"and this test asserted nothing about it")
	}
	if got := h.calls(); got != 2 {
		t.Errorf("upstream calls = %d, want 2 — with the embedder down every request "+
			"must fall through to a provider", got)
	}
}

// TestSemanticIndexOutageIsAMissNeverAnError kills the vector index instead.
//
// The index is a SEPARATE dependency from the embedder even though 04 §9.1 puts
// them on one rung — that is exactly why internal/degrade splits DepVectorIndex
// from DepCache and why this test is not a duplicate of the one above. The two
// fail independently in production (one is a model server, the other a vector
// database), they fail at different points of the tier's pipeline (step 2 versus
// step 3 of 07 §5.1), and an operator needs to know which one did.
func TestSemanticIndexOutageIsAMissNeverAnError(t *testing.T) {
	idx := &failingIndex{}
	h := serve(t, withSemantic(semantic.NewFakeEmbedder(64), idx))

	const asked = "How do I reset my password?"
	const rephrased = "  how do i   reset my password?  "

	mustServe(t, h.post(t, semanticBody(asked)),
		"an unreachable vector index must not fail a request (04 §9.1)")
	second := mustServe(t, h.post(t, semanticBody(rephrased)),
		"an unreachable vector index must not fail the paraphrase either")

	if cacheOutcome(second) == "hit" {
		t.Errorf("cache outcome = hit with the index down (tier = %q)", cacheTier(second))
	}
	if got := idx.searches.Load(); got == 0 {
		t.Fatal("the index was never searched, so the injected fault was never reached")
	}

	// The write side must fail open too, and it must fail open QUIETLY. A
	// write-behind that could not reach the index has lost a future hit; 04 §2.8
	// says such failures are "logged and ignored", never surfaced to the caller
	// who was already served.
	waitFor(t, 2*time.Second, func() bool { return idx.upserts.Load() > 0 })
	if got := idx.upserts.Load(); got == 0 {
		t.Error("the semantic write-behind never attempted an upsert; the read path " +
			"failing open must not also disable the write path")
	}
	if got := h.calls(); got != 2 {
		t.Errorf("upstream calls = %d, want 2", got)
	}
}

// TestTheExactTierKeepsServingWhileTheSemanticTierIsDown asserts the two tiers
// fail INDEPENDENTLY.
//
// They share a stage, a config block, and a rung, which is exactly the setup in
// which one tier's failure quietly disables the other — an error propagated one
// level too far, a shared `if` that returns early, a nil check that covers both.
// The consequence in production is out of all proportion to the bug: the vector
// index is the newer, more failure-prone dependency, and losing the exact tier
// with it means every repeat question goes upstream at full price during precisely
// the incident where spend is already elevated.
//
// The asymmetry is the assertion. 07 §5.1 runs the exact tier FIRST, so a request
// the exact tier can answer must never consult — or be harmed by — the broken one.
func TestTheExactTierKeepsServingWhileTheSemanticTierIsDown(t *testing.T) {
	idx := &failingIndex{}
	h := serve(t, withSemantic(semantic.NewFakeEmbedder(64), idx))

	const asked = "How do I reset my password?"
	body := semanticBody(asked)

	mustServe(t, h.post(t, body), "the seeding request must succeed")
	if got := h.calls(); got != 1 {
		t.Fatalf("upstream calls after the first request = %d, want 1", got)
	}

	// The exact write-behind is off the response path (04 §2.8), so poll the
	// observable rather than guessing how long it takes.
	if !waitFor(t, 2*time.Second, func() bool {
		return cacheOutcome(mustServe(t, h.post(t, body), "repeat")) == "hit"
	}) {
		t.Fatal("the exact tier never served a hit for a byte-identical repeat while the " +
			"semantic index was down — a semantic-tier outage has disabled the exact tier, " +
			"and the two must fail independently (04 §2.5, 07 §5.1)")
	}

	before := h.calls()
	repeat := mustServe(t, h.post(t, body), "repeat under a dead semantic tier")

	if cacheTier(repeat) != "exact" {
		t.Errorf("cache type = %q, want exact — the hit must come from the tier whose "+
			"dependency is healthy", cacheTier(repeat))
	}
	if got := h.calls(); got != before {
		t.Errorf("an exact hit made %d provider calls; a hit must cost ZERO provider tokens "+
			"even while the other tier is broken", got-before)
	}
}
