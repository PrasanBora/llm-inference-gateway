# ADR-0007: Semantic cache is opt-in and correctness-gated

## Status

**Accepted** — Phase 0.

## Context

The gateway offers a **semantic cache**: rather than only returning a cached
response for a byte-identical request (exact-match cache), it can return a cached
response for a request that is *semantically similar* to a prior one, judged by
embedding similarity in a vector index. The upside is real — for workloads with
many paraphrased-but-equivalent prompts (FAQs, support, retrieval-augmented
queries), semantic caching can cut cost and latency dramatically by avoiding
provider calls.

The danger is equally real and is qualitatively different from an exact cache. A
semantic cache can return a response to a request that is *similar but not
equivalent*, producing a **wrong answer** — a false positive. "What is the
capital of Australia?" and "What is the capital of Austria?" are embedding-near
and answer-different. A too-eager semantic cache silently serves incorrect
results, and because it's silent, the caller has no signal that anything is
wrong. For an infrastructure component on the hot path of other people's
applications, silently-wrong is the worst possible failure — worse than slow,
worse than unavailable.

The core tension is **hit-rate vs. correctness**. Loosening the similarity
threshold raises hit-rate (more savings) and raises the false-positive rate
(more wrong answers). These move together, and there is no threshold that
maximizes both.

## Decision

Semantic caching is **opt-in** and **conservatively gated**, with **correctness
ranked above hit-rate** as the design objective.

- **Opt-in.** Semantic caching is off by default. A caller (or operator policy)
  must explicitly enable it for a request, route, or tenant. The default request
  path never risks a semantic false positive.
- **High similarity threshold.** When enabled, a cached response is served only
  when similarity exceeds a conservatively high threshold, deliberately biased
  toward misses over false hits. The threshold is configurable but defaults to
  the conservative end.
- **Correctness safeguards.** Beyond raw similarity, semantic hits are gated by
  safeguards such as: scoping cache namespaces by the parameters that change
  meaning (model, system prompt, tools, relevant sampling parameters — a hit in
  one context is not a hit in another); excluding requests whose nature makes
  stale/near answers unsafe; and treating anything below the threshold as a plain
  miss that proceeds to the provider.
- **Deterministic exact-match caching remains separate and safe.** The exact
  cache ([ADR-0005](0005-redis-class-store-for-shared-state.md)) keys on the
  canonical request and carries no false-positive risk; it is a distinct
  mechanism and is not gated by this decision.

## Alternatives Considered

### Alternative A: On-by-default, aggressive semantic caching

Enable semantic caching everywhere with a permissive threshold tuned to maximize
hit-rate and savings.

- **Pros:** Maximum cost and latency reduction out of the box; the headline
  "cuts your LLM bill" number looks best; no caller action required.
- **Cons:** Maximizes false positives. Applications get silently-wrong answers
  they didn't opt into and can't easily detect. It makes the gateway
  *untrustworthy* — the one thing infrastructure cannot be. A single wrong answer
  in a high-stakes flow costs far more than the caching saved.
- **Why rejected:** It optimizes the wrong objective. Savings are worthless if
  callers can't trust the results, and worse, the failure is invisible.
  Correctness must be the default; savings are opt-in on top of it.

### Alternative B: Exact-match caching only (no semantic cache at all)

Cache only byte-identical (canonicalized) requests; never use embedding
similarity.

- **Pros:** Zero false-positive risk — an exact-match hit is provably the same
  request. Simple, cheap, no vector index, no threshold to tune.
- **Cons:** Misses the large savings available from paraphrase-heavy workloads,
  where semantically-equivalent requests rarely repeat byte-for-byte. Leaves real
  cost/latency reduction on the table for exactly the workloads that most want
  it.
- **Why rejected:** The savings from semantic caching are genuine and, for some
  workloads, large. Rather than forgo them entirely, we make them *available but
  gated* — opt-in, high threshold, safeguarded — so callers who understand and
  accept the tradeoff can take it, while the default stays safe. We keep exact-
  match caching as the always-safe baseline.

## Consequences

**Positive:**

- The default path is trustworthy: with semantic caching off by default, no
  caller is ever silently served a near-but-wrong answer without opting in.
- Callers who understand their workload (paraphrase-heavy, tolerant of the
  residual risk) can opt in and capture large cost/latency savings.
- Framing correctness as the ranking objective gives us a principled way to set
  the threshold and evaluate the cache: we tune for an acceptable false-positive
  rate first, and take whatever hit-rate that allows — not the reverse.
- Namespace scoping keeps semantic hits from crossing contexts (model, system
  prompt, tools) where "similar" would be misleading.

**Negative / accepted costs:**

- **Lower headline hit-rate.** By choosing a conservative threshold and opt-in
  default, we deliberately leave savings on the table relative to an aggressive
  configuration. The advertised cost reduction will be smaller than a competitor
  willing to be reckless. We accept that.
- **Non-zero residual false-positive risk when enabled.** A high threshold
  reduces but does not eliminate false positives. Callers who opt in accept a
  small, non-zero chance of a near-but-wrong hit; we must document this honestly
  and give them threshold control and the ability to disable per request.
- **Threshold tuning is a real, workload-specific burden.** The right threshold
  differs by domain (factual QA vs. open-ended generation). There is no single
  correct value, so we ship a conservative default and expect operators to tune,
  which requires evaluation tooling we must provide.
- **Operational cost of the vector index.** Embedding requests and querying a
  vector index add latency and infrastructure that only pays off at sufficient
  hit-rate; for low-hit workloads the semantic cache can be net-negative, which
  is another reason it is opt-in.

**Assumption being bet on:** that for the workloads that enable it, a
conservative threshold plus safeguards keeps the false-positive rate low enough
to be acceptable while still delivering meaningful savings. If real traffic shows
false positives even at high thresholds, we tighten safeguards or narrow the
eligible request classes — we do not relax correctness to chase hit-rate.

## Links

- Related ADRs: [ADR-0005](0005-redis-class-store-for-shared-state.md) (the
  distinct, always-safe exact-match cache);
  [ADR-0001](0001-canonical-request-model.md) (the canonical request is what both
  caches key/scope on).
- Design docs: [07-cache-design](../07-cache-design.md).
- [README](../../README.md) — semantic cache stage.
