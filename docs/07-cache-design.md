# 07 — Cache Design

> **Status:** Design phase. This document specifies the caching subsystem of the LLM Inference Gateway: what it caches, how it decides a request is a cache hit, and — most of all — the rules that stop it from ever returning a confidently wrong answer. Caching is the highest-leverage cost lever the gateway owns and the single most dangerous one. Every decision here is made under one non-negotiable constraint: **the cache may reduce cost, but it may never trade correctness for a hit.**
>
> **Audience:** Engineers implementing the cache path, reviewers evaluating its safety, and platform owners deciding its default posture. This document assumes you have run production LLM systems and have felt the specific pain of a cache that was clever enough to be wrong. It is written to be argued with; where a choice gives something up, it says so.

---

## Table of Contents

1. [Purpose and Economic Stakes](#1-purpose-and-economic-stakes)
2. [The Correctness Doctrine](#2-the-correctness-doctrine)
3. [Two-Tier Cache Model](#3-two-tier-cache-model)
4. [Cache Key Design (Exact Tier)](#4-cache-key-design-exact-tier)
5. [Semantic Cache Mechanics](#5-semantic-cache-mechanics)
6. [Correctness Safeguards and the Cacheability Gate](#6-correctness-safeguards-and-the-cacheability-gate)
7. [Streaming and Caching](#7-streaming-and-caching)
8. [Invalidation and Freshness](#8-invalidation-and-freshness)
9. [Storage, Scale, and the Latency Budget](#9-storage-scale-and-the-latency-budget)
10. [Metrics and Correctness Measurement](#10-metrics-and-correctness-measurement)
11. [Security and Privacy](#11-security-and-privacy)
12. [Design Tradeoffs and Alternatives](#12-design-tradeoffs-and-alternatives)
13. [Summary](#13-summary)

---

## 1. Purpose and Economic Stakes

The cheapest LLM call is the one you do not make. Every other cost lever the gateway owns — routing to a cheaper model, compressing prompts, negotiating rates — reduces the price of a call. The cache eliminates the call entirely. That is a categorical difference: a cache hit costs a lookup measured in single-digit milliseconds and a fraction of a cent of infrastructure, against a provider call that costs tens to thousands of times more and hundreds to thousands of times the latency. When it applies, nothing else in the system competes with it.

And it applies more than intuition suggests. Production LLM workloads are far more repetitive than their designers expect:

- **Support and FAQ automation.** A large fraction of inbound questions are paraphrases of a small set of underlying questions. "How do I reset my password?", "I can't log in, help", and "forgot password what do I do" are three surface forms of one answer.
- **Classification, extraction, and moderation.** The same document, the same content, or the same short input is frequently re-submitted — retries, replays, multiple consumers of the same event, idempotent pipeline re-runs.
- **Retrieval-augmented generation.** The same top-k context plus the same question recurs whenever users ask popular questions against a slow-changing corpus.
- **Development and CI.** Test suites, evals, and local iteration replay identical prompts thousands of times.

In workloads like these, a meaningful share of spend — sometimes a large fraction — is paid on requests whose answer the gateway has already computed and could have served for near-zero cost. [01-problem-statement §7](01-problem-statement.md#7-the-cost-dimension) names this as one of the three compounding cost failures ("it is unoptimized"), and [15-cost-tracking](15-cost-tracking.md) is where the savings are measured and attributed. This document is where they are *captured* — safely.

The word "safely" is the whole design. A cache that captures 40% of spend but returns a wrong answer on one request in a thousand is not a 40% win with a rounding error attached. It is a correctness regression that happens to save money, and in most of the workloads above — support answers customers act on, classifications that gate decisions, extractions that feed downstream systems — a confidently wrong answer is more expensive than the call it saved. The rest of this document is organized around that asymmetry.

---

## 2. The Correctness Doctrine

Before mechanics, the rule that governs all of them. [01-problem-statement §11](01-problem-statement.md#11-constraints-and-forces) states the tension as *correctness vs. cost savings*, with correctness winning when they conflict. The cache is where that tension is sharpest, so it gets an explicit doctrine:

> **A cache miss costs money. A wrong cache hit costs trust.** A miss makes a provider call the user was willing to pay for anyway — the worst case is that the cache added a few milliseconds and saved nothing. A wrong hit returns a confidently incorrect answer that the caller cannot distinguish from a correct one, that no error surfaces, and that the caller may act on. The failure is silent, and silent failures are the expensive kind ([01 §5, Scenario F](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) is the same shape: degradation with no error).

Three consequences follow, and they are load-bearing for everything below:

1. **The cache is fail-open toward correctness, not toward hits.** When any signal is ambiguous — is this request cacheable? is this semantic match close enough? has this entry gone stale? — the cache resolves the ambiguity by *missing*, i.e. by falling through to a real provider call. A miss is always a safe answer. A hit is only safe when it is provably justified.
2. **Exact and semantic tiers have different burdens of proof.** Exact-match is deterministic and its correctness is a property of the key (§4). Semantic matching is probabilistic and can be *wrong*, so it carries a far higher bar: a high similarity threshold, a cacheability gate, confidence gating, and continuous false-positive monitoring (§5, §6, §10).
3. **Correctness is not a default a caller can override into danger.** Per-request directives (§6.3) can make caching *more* conservative (deny, shorter TTL) freely; making it *less* conservative (allow semantic on a normally-ineligible request) is constrained, because a caller cannot consent on behalf of the end user who receives a wrong answer.

Everything that follows is an application of these three rules.

---

## 3. Two-Tier Cache Model

The gateway caches in two tiers with deliberately different risk profiles. They are separate systems, keyed differently, stored differently (§9), and gated differently (§6). A request is checked against the exact tier first, then — only if eligible — the semantic tier.

| | **Tier 1 — Exact-Match Cache** | **Tier 2 — Semantic Cache** |
|---|---|---|
| **Match basis** | Deterministic hash of the normalized canonical request | Embedding-vector similarity above a threshold |
| **Correctness** | Exact: same key ⇒ genuinely the same request | Probabilistic: similar ≠ equivalent; false positives possible |
| **Failure mode** | Effectively none (a hash collision, cryptographically negligible) | A wrong answer returned as if correct |
| **Catches** | Literal duplicates, retries, replays, idempotent re-runs | Paraphrases, reorderings, semantically equivalent variants |
| **Store** | Redis-class key/value store | Vector index + payload store |
| **Lookup cost** | One keyed GET, sub-millisecond typical | Embed + ANN search, single-digit to low-tens of ms |
| **Default posture** | On by default where request is cacheable | See [decisions/](decisions/) — on-by-default vs opt-in is a real debate (§12) |

### 3.1 Why exact-match is easy and safe

Exact-match caching is safe for a boring reason: it only claims a hit when the normalized request is *byte-for-byte the same request* it has seen before. If the request is identical and the generation is deterministic (§4.3), the cached response is exactly the response the provider would return now. There is no inference, no similarity, no judgment — the cache is asserting an identity, and identity is checkable. The only theoretical failure is a hash collision, which with a strong hash over a well-defined canonical form is negligible enough to ignore.

Exact-match's limitation is equally simple: it catches *only* literal duplicates. "How do I reset my password?" and "how do i reset my password" differ by capitalization and punctuation — normalization (§4.1) can fold those — but "I forgot my password" is a genuinely different string that exact-match will always miss, even though it wants the same answer. Exact-match leaves the large paraphrase-shaped savings on the table. That gap is the entire reason the semantic tier exists.

### 3.2 Why semantic is powerful but risky

The semantic tier closes that gap by matching on *meaning* rather than *bytes*. It embeds the request into a vector, searches for previously-seen requests whose vectors are close, and — if the closest is close enough — serves that request's cached answer. This is where the paraphrase savings live, and in duplicate-heavy workloads it can dwarf the exact tier.

It is also where correctness goes to die if you are careless. "Similar embeddings" is not "equivalent requests." Two prompts can sit close in vector space and demand *different* answers:

- **Negation and polarity.** "Is it safe to take ibuprofen with alcohol?" and "Is it *not* safe to take ibuprofen with alcohol?" embed close, invert the intended answer.
- **Named entities and numbers.** "Refund policy for order 10023" vs. "…order 10024"; "flights to Portland, Oregon" vs. "…Portland, Maine." Near-identical vectors, different correct answers.
- **Scope and specificity.** "Summarize this contract" vs. "Summarize the *indemnification clause* of this contract."
- **Temporal drift.** "What's our current pricing?" asked today vs. asked six months ago — same vector, different truth.

The semantic tier is therefore not "a better exact cache." It is a *different kind of thing* — a probabilistic classifier whose false positives are wrong answers — and it is designed as such: gated (§6), thresholded conservatively (§5.3), monitored for false positives (§10), and never applied to requests where a wrong answer is unacceptable (§6.2).

---

## 4. Cache Key Design (Exact Tier)

The exact tier is only as correct as its key. The key defines what "the same request" means, and every field that can change the correct answer must be in it. Omitting a correctness-affecting field is not a smaller cache — it is a cache that returns wrong answers.

### 4.1 The key is built over the canonical request

The gateway normalizes every request into the canonical form before caching (see [04-system-design](04-system-design.md) for the pipeline and [06-provider-abstraction](06-provider-abstraction.md) for the canonical schema). Keying over the *canonical* form, not the raw provider-specific request, is deliberate: it means an OpenAI-shaped request and an Anthropic-shaped request that mean the same thing can share a cache entry, and it means cosmetic differences that do not affect meaning are folded away before the key is computed.

Normalization that is safe to fold into equality:

- Whitespace and encoding normalization of message content that does not change semantics (trailing whitespace, Unicode NFC).
- Canonical ordering of order-insensitive structures (e.g. a stable sort of tool definitions, if tool *order* provably does not affect provider output — a claim that must be verified per provider, not assumed).
- Stable serialization (canonical JSON) so that logically-identical objects hash identically regardless of field order.

Normalization must be conservative. If it is unclear whether folding two forms together preserves the answer, they are kept distinct. An over-eager normalizer is a semantic cache wearing an exact cache's costume, with none of the semantic tier's safeguards.

### 4.2 What must be in the key

The exact key is a strong hash over the tuple of every field that can affect the response:

```
exact_key = H(
  tenant_scope,          # isolation boundary — see §4.4, 14-security
  model_capability_target,  # resolved model/capability, not just "gpt-ish"
  provider_binding,      # if the caller pinned a provider/region/deployment
  normalized_messages,   # the canonical prompt/messages, post-normalization
  system_prompt,         # part of messages, called out because it silently changes answers
  generation_params,     # see §4.3
  tool_schema,           # tool/function definitions available to the model
  tool_choice,           # forced/auto/none — changes output shape
  response_format,       # json_mode / schema / free-form
  modality_inputs,       # hashes of images/audio/other non-text inputs
  cache_semantics_version   # bump to invalidate everything (see §8)
)
```

The governing principle: **if changing a field can change the correct answer, it is in the key; if it cannot, it is not.** Two errors are possible and they are not symmetric:

- **Under-keying** (omitting a correctness-affecting field) causes *wrong hits* — the dangerous error. Example: leaving `system_prompt` out of the key means a request under a "respond in French" system prompt could be served an English cached answer.
- **Over-keying** (including an irrelevant field, e.g. a client-generated request ID or a trace header) causes *missed hits* — merely a smaller cache, wasted savings, no correctness harm.

Given the asymmetry, the key errs toward inclusion. A field is excluded from the key only when there is a positive argument that it cannot affect the answer. When in doubt, it goes in the key, and the cost is a lower hit rate — which the correctness doctrine (§2) accepts without hesitation.

### 4.3 Generation parameters and the non-determinism problem

Generation parameters change the answer and so belong in the key: `temperature`, `top_p`, `max_tokens`, `stop` sequences, `presence`/`frequency` penalties, `seed`, and anything else that shapes decoding. But `temperature` raises a subtler problem than mere keying.

**At `temperature = 0` (or with a fixed `seed` where the provider honors it), generation is intended to be deterministic.** The same request should produce the same output, so caching it is faithful: the cached answer is the answer the provider would return. This is the sweet spot for the exact tier.

**At `temperature > 0`, generation is intended to be non-deterministic.** The caller asked for sampling — variety, creativity, multiple distinct completions across calls. Here the cache faces a genuine conflict:

- If it caches the first sampled output and serves it for every subsequent identical request, it *defeats the caller's stated intent*. The caller wanted N different creative outputs and got the same one N times. That is not a wrong answer in the factual sense, but it is a wrong *behavior* — the cache silently converted a sampling call into a deterministic one.
- If it refuses to cache anything with `temperature > 0`, it forgoes savings on high-volume sampled workloads.

The design resolves this by treating `temperature > 0` requests as **not exact-cacheable by default**, because caching them violates the caller's intent, and by making the behavior an explicit, opt-in per-request directive (§6.3): a caller who knows their `temperature > 0` request is effectively idempotent for their purposes (e.g. "any reasonable answer is fine, and I'd rather have it cheap and fast") can set `cache: allow` to accept a cached sampled output. Absent that signal, the safe reading of `temperature > 0` is "the caller wants a fresh sample," and the cache misses. Determinism is not assumed; it is either provable from the parameters (`temperature = 0`) or asserted by the caller.

A caution worth stating: even at `temperature = 0`, some providers do not guarantee bit-identical determinism across model minor versions or infrastructure changes. The cache does not depend on the provider being perfectly deterministic for *correctness* — a cached deterministic answer is still a valid answer to that request — but this is why model-version changes invalidate entries (§8): a cached answer must remain a *plausible current answer*, not merely a past one.

### 4.4 Tenant and isolation scope — a correctness AND security field

`tenant_scope` is in the key twice over: once because it affects correctness, once because omitting it is a security breach. This field is not optional and is not derived loosely.

- **Correctness:** two tenants can send byte-identical prompts and require different answers, because the answer depends on the tenant's system prompt, tool set, RAG corpus, fine-tuned model, or configured persona — much of which is bound outside the visible prompt. Serving tenant B a hit computed for tenant A can be simply *wrong*.
- **Security:** far worse than wrong, it is a **cross-tenant data leak.** A cached response can contain tenant A's private data (their document, their customer's PII, their internal context). If the key does not isolate by tenant, tenant B can receive tenant A's content by sending a colliding request. This is a confidentiality breach of exactly the kind [14-security](14-security.md) exists to prevent, and the cache is a prime attack surface for it.

Therefore the cache key is **scoped to the isolation boundary defined in [14-security](14-security.md)** — at minimum the tenant, and where the security model demands it, narrower (per-project, per-principal, or per-data-classification). The scope is part of the key material, so it is impossible to look up an entry outside your scope: a cross-scope key simply does not exist for you. There is no "shared" cache across tenants unless a scope is *explicitly* and deliberately declared shareable (e.g. a tenant-agnostic public knowledge base with no private context), which is an opt-in with its own review, not a default.

---

## 5. Semantic Cache Mechanics

The semantic tier is checked only after an exact miss and only if the request passed the cacheability gate (§6). Its job is to catch meaning-equivalent requests that the exact tier cannot. Its risk is that "meaning-equivalent" is a judgment it can get wrong.

### 5.1 The pipeline

```
request (canonical, passed cacheability gate, exact-miss)
        │
        ▼
 [1] Build the semantic key text
     - normalized user intent (typically the query/last-turn +
       relevant context), NOT the raw full prompt blindly
     - scoped by tenant_scope + model_capability_target (§5.2)
        │
        ▼
 [2] Embed → vector v      (embedding model; see §5.5)
        │
        ▼
 [3] ANN search in the tenant-scoped vector index
     → nearest neighbor n*, similarity s = sim(v, v_n*)
        │
        ▼
 [4] Threshold + gate:  s ≥ τ_high ?
        │                        │
       yes                       no
        │                        │
        ▼                        ▼
 [5] (optional) verify      MISS → provider call
     confidence gate (§6.4)       → capture result, index it (§8)
        │
       pass → HIT (serve n*'s cached response)
       fail → MISS → provider call
```

### 5.2 What gets embedded, and what scopes the search

Two subtleties that are easy to get wrong:

- **Embed the intent, not the entire prompt indiscriminately.** A canonical request may carry a large system prompt, tool schemas, and boilerplate that are identical across many requests and dominate the embedding, drowning out the part that actually varies — the user's question. If the varying signal is a small fraction of the embedded text, everything looks similar and false positives spike. The semantic key text is constructed to represent the *discriminating* content. Fields that must match exactly for correctness (model target, tool set, response format, system prompt identity, tenant) are **not** embedded and softly matched — they are *hard scopes* on the search.
- **Hard scopes are not negotiable by similarity.** The vector index is partitioned (or hard-filtered) by `tenant_scope` and `model_capability_target` at minimum, plus any field where a mismatch is a correctness error rather than a shade of meaning. Similarity operates *within* a scope, never across it. You cannot be "95% similar" into another tenant's data or into a different model's cached answers. This makes §4.4's isolation guarantee hold in the semantic tier too.

### 5.3 The threshold and the precision/recall tradeoff

A single number governs the semantic tier's entire risk posture: the similarity threshold `τ`. A candidate is a hit only if its similarity to the request meets or exceeds `τ`.

- **High `τ` (conservative).** Fewer hits (lower recall), but the hits are more likely to be genuinely equivalent (higher precision). Fewer false positives, fewer wrong answers, less savings.
- **Low `τ` (aggressive).** More hits (higher recall), more savings — and more false positives, i.e. more wrong answers served confidently.

This is the precision/recall tradeoff stated in its most consequential form, because **in this system a false positive is not a mildly-off recommendation; it is a wrong answer the caller cannot detect.** That asymmetry forces the tuning away from the point that maximizes hit rate and toward the point that bounds false positives.

The design's stance:

1. **`τ` is set to bound false-positive rate, not to maximize hits.** The tuning objective is "keep the false-positive rate below an explicit, small budget (the [NFR-CORR-001](02-product-requirements.md#34-correctness-nfr-corr) ceiling, target ≤ 0.1%)," and hit rate is whatever falls out of that. This is the opposite of how one tunes a recommender, and it is correct here because the doctrine (§2) values a miss over a wrong hit.
2. **`τ` is calibrated per embedding model and per workload, empirically.** There is no universal good threshold; it depends on the embedding model's geometry and the workload's distribution. `τ` is chosen from a labeled evaluation set (pairs judged equivalent / non-equivalent by humans or a strong judge model) by measuring precision at each candidate threshold and picking the lowest `τ` that holds precision above target. See §10 for measuring this in production.
3. **`τ` is a governed configuration value, not a magic constant.** It is per-tenant-overridable within bounds, versioned, and changes to it are treated as risk changes (they move the false-positive rate). A tenant may raise `τ` (more conservative) freely; lowering it below the platform floor is gated.

### 5.4 The honest false-positive problem

No threshold eliminates false positives; it only trades them against recall. At any `τ < 1.0` there exist pairs above threshold that are not actually equivalent (the negation, entity, and scope cases in §3.2 are precisely the ones embeddings handle worst — they change meaning while barely moving the vector). The design does not pretend otherwise. Instead it:

- **Bounds** the false-positive rate via a conservative `τ` (§5.3).
- **Reduces** it further with the cacheability gate (§6.2 keeps whole categories of dangerous requests out of the semantic tier entirely) and optional verification (§6.4).
- **Monitors** it continuously in production so the rate is a *measured* number with an alarm, not a hope (§10.3).
- **Contains** its blast radius by never applying it to high-stakes requests (§6.2).

Stating it plainly: the semantic cache *will* occasionally match two requests that are not equivalent. The design's job is not to make that impossible — it cannot — but to make it rare, bounded, measured, and confined to requests where a wrong answer is a tolerable cost rather than a catastrophe. Where a wrong answer is *not* tolerable, the request never reaches the semantic tier.

### 5.5 Choice of embedding model

The embedding model is a correctness-relevant dependency, not an implementation detail (see [decisions/](decisions/) for the record). Considerations:

- **Quality vs. latency vs. cost.** A better embedding model separates equivalent from non-equivalent pairs more cleanly (letting `τ` sit lower for the same precision, capturing more savings), but it adds latency to *every* semantically-checked request and its own inference cost. The embedding call is on the semantic-cache path and is accounted separately from the core added-latency budget ([02](02-product-requirements.md) NFR-LAT-001 excludes it), which is why semantic caching is opt-in and its embedding step must be bounded or bypassable (§9.4); a heavy embedding model can cost more latency than the cache saves.
- **Stability across versions.** Changing the embedding model changes the vector geometry, which invalidates `τ` and, in effect, the entire semantic index — vectors from the old model are not comparable to the new. An embedding-model change is a full semantic-cache rebuild (§8), so the model is chosen for stability, and changes are deliberate migrations, not silent upgrades.
- **Self-hosted vs. provider-hosted.** A self-hosted embedding model keeps request content inside the trust boundary (relevant to §11) and removes a per-embedding provider cost, at the price of operating it. A provider-hosted one is simpler but sends every semantically-checked request's content to an external provider — a privacy consideration, not just a cost one.

---

## 6. Correctness Safeguards and the Cacheability Gate

This section is the enforcement of §2. Everything a request must pass before it can be served from cache — and especially before it can be served from the *semantic* tier — lives here.

### 6.1 The gate sits before both tiers

```
                 incoming canonical request
                            │
                            ▼
              ┌───────────────────────────┐
              │   CACHEABILITY GATE (§6.2) │
              │  is this request eligible  │
              │      to be cached/served?  │
              └───────────────────────────┘
                   │                    │
              not eligible          eligible
                   │                    │
                   ▼                    ▼
            provider call        ┌───────────────┐
            (never cached)       │ EXACT LOOKUP  │
                                 └───────────────┘
                                   hit │   │ miss
                                       ▼   ▼
                                  serve   eligible for SEMANTIC?
                                          (stricter subset, §6.2)
                                             │          │
                                            no         yes
                                             │          │
                                             ▼          ▼
                                       provider    SEMANTIC LOOKUP
                                        call        (§5) + confidence
                                                    gate (§6.4)
                                                    hit → serve
                                                    miss → provider call
                                          (all real responses → capture, §8)
```

The gate runs first because the cheapest and safest way to avoid a wrong hit is to never look one up. Note the gate is applied twice with different strictness: a request may be *exact*-cacheable (deterministic, no side effects) but **not** *semantic*-cacheable (because a paraphrase-level false positive would be unacceptable). Semantic eligibility is a strict subset of exact eligibility.

### 6.2 The correctness floor: what must never be served from cache

Certain requests are ineligible regardless of hit availability. These are the floor the cache will not cross:

- **Requests that require freshness.** Anything whose correct answer depends on *now* — current prices, live inventory, "latest" anything, time-sensitive facts, or requests explicitly carrying real-time context. A cached answer to "what's the current status?" is stale by construction. These are not cacheable, or are cacheable only with a TTL short enough to bound staleness within tolerance (§8).
- **Tool/function calls with side effects.** If the model's output triggers an action — sending an email, charging a card, writing to a database, calling an external API that mutates state — then serving a cached tool call means *re-executing a side effect* or returning a stale decision about whether to execute one. A cached "yes, charge the card" is a financial incident. Requests where the model is acting as an agent over side-effecting tools are **not cacheable**. (Read-only tool use — pure retrieval with no mutation — may be cacheable, but this must be classified explicitly, not assumed.)
- **Non-deterministic-by-intent requests.** `temperature > 0` sampling where the caller genuinely wants variety (§4.3). Serving a cached sample defeats the intent. Not cacheable absent an explicit caller opt-in.
- **High-stakes outputs.** Requests whose wrong answer causes disproportionate harm — medical, legal, financial, safety, security, or compliance-bearing outputs. These may still use the *exact* tier (which cannot be wrong) but are **excluded from the semantic tier** by default, because the semantic tier's residual false-positive rate is unacceptable when the cost of a wrong answer is a lawsuit or a harmed user. The blast-radius containment of §5.4 is implemented here.
- **Requests carrying data-classification or residency constraints** that caching would violate (e.g. content that must not be persisted, or must not leave a region). The cache respects [14-security](14-security.md)'s classification: some content is not storable at all (§11).

Classification into these categories comes from a combination of request metadata (does it declare tools with side effects? does it declare a freshness or classification requirement?), the caller's per-request directives (§6.3), and tenant/policy configuration. **When classification is uncertain, the request is treated as ineligible** — fail-open toward a provider call, per §2.

### 6.3 Per-request cache directives

Callers can shape caching per request through the API (defined in [05-api-specification](05-api-specification.md)). The directive vocabulary, and its asymmetry:

| Directive | Effect | Constraint |
|---|---|---|
| `cache: deny` (a.k.a. no-cache) | Do not serve from cache and do not store this request/response | Always honored — making the cache *more* conservative is always allowed |
| `cache: bypass` | Do not serve from cache, but *do* store the fresh result | Always honored |
| `cache: allow` (exact only) | Permit exact caching even where a default would decline (e.g. an idempotent `temperature > 0` call, §4.3) | Honored for the exact tier; cannot override the correctness floor's hard exclusions (side effects, residency) |
| `cache: allow-semantic` | Permit the semantic tier for this request | Honored **only** if the request is not in a floor-excluded category (§6.2); a caller cannot opt a high-stakes request into semantic matching |
| `cache.ttl: <duration>` | Cap this entry's lifetime | Honored up to the platform maximum; can only *shorten*, per §8 |
| `cache.max_staleness: <duration>` | Refuse hits older than this | Always honored |

The asymmetry is the point (§2, consequence 3): directives that make caching safer are honored unconditionally; directives that make it riskier are honored only within the bounds the platform sets, because the caller cannot consent on behalf of the end user who would receive a wrong answer. A caller who *knows* their request is dangerous can always tighten; a caller who merely *believes* their request is safe cannot loosen past the floor.

### 6.4 Confidence gating and verify-before-serve

For the semantic tier, the threshold `τ` is the first confidence gate. Two optional, stronger gates exist for workloads that want them, at a latency/cost price:

- **Confidence gating (threshold-only).** Serve a semantic hit only if `s ≥ τ_high`, where `τ_high` is deliberately above the calibrated break-even threshold. This is the default: no extra call, just a stricter bar. Cheap, fast, and it accepts a small residual false-positive rate.
- **Verify-before-serve.** Before serving a candidate semantic hit, run a cheap verification that the candidate request and the incoming request are *actually equivalent* — e.g. a lightweight cross-encoder, a rules check on entities/numbers/negation, or a small/cheap LLM asked "do these two requests demand the same answer? yes/no." Only serve if verification passes; otherwise miss. This drives false positives toward zero at the cost of an extra (small) inference on every candidate hit.

The tradeoff is explicit and belongs in [decisions/](decisions/): **threshold-only** is faster and cheaper but accepts a measured false-positive rate; **verify-before-serve** is more correct but adds latency and a verification cost that eats into savings (and, if the verifier is itself an LLM call, partially defeats the "call you don't make" premise — though a small verifier guarding a large cached answer is still a large net win). The design supports both, selectable per tenant/workload, and recommends verify-before-serve for higher-stakes-but-still-semantic-eligible workloads and threshold-only for low-stakes high-volume ones. Neither is applied to floor-excluded requests, which never reach this gate at all.

---

## 7. Streaming and Caching

Streaming ([10-streaming](10-streaming.md)) interacts with caching in two directions: capturing a streamed response *into* the cache, and replaying a cached response *as* a stream.

### 7.1 Capturing a streamed response

When a request that is cacheable results in a provider call that streams, the gateway is already relaying chunks to the client as they arrive. Caching adds a **tee**: the gateway accumulates the chunks into a complete response buffer alongside relaying them, and writes the assembled response to the cache **only after the stream completes successfully.**

Two rules make this safe:

- **Only complete, successful streams are cached.** A stream that errors partway, is cancelled by the client ([10-streaming](10-streaming.md) cancellation), or is truncated by the provider produced a *partial* answer. A partial answer must never become a cache entry — serving half an answer to a future request is a wrong hit. If the stream does not reach a clean terminal state, the accumulated buffer is discarded and nothing is cached. (This composes with [01 §5, Scenario D](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record): cancellation stops the upstream *and* aborts the capture.)
- **The captured artifact is the canonical assembled response**, including the fields needed to replay it faithfully and to meter it — final content, tool-call structure, finish reason, and the token usage counts (so a future cache hit can be attributed correctly in [15-cost-tracking](15-cost-tracking.md) even though no provider call occurred).

### 7.2 Replaying a cache hit as a stream

A client that requested streaming expects a stream, whether or not the answer came from cache. The gateway therefore **re-emits the cached response as a synthetic stream**: it chunks the stored complete response and sends it using the same streaming protocol the client would have seen from a live provider call, terminating with the same clean terminal event.

Design points:

- **The cache hit is transparent to the client.** The client's streaming code path is identical for cached and live responses; it need not know which it got. (Whether the gateway *labels* a response as cache-served in metadata is a [05-api-specification](05-api-specification.md) concern — the point is the *protocol shape* is identical.)
- **Synthetic chunking is a pacing choice, not a fidelity requirement.** Because the full answer is already in hand, the gateway can emit it as fast as the client will accept, or pace it to mimic natural generation if a workload wants the perceived-latency feel. This is deliberately low-stakes: unlike a live stream, there is no upstream backpressure, cancellation-cost, or partial-failure concern — the answer is complete and free to deliver.
- **Cancellation of a replayed stream is cheap.** If the client disconnects mid-replay, the gateway simply stops emitting. There is no upstream to cancel and no tokens being paid for — the opposite of the live-stream cancellation problem.

The net effect: streaming and caching compose cleanly. Live streams are captured only when whole; cache hits are served as streams indistinguishable from live ones, at near-zero cost and latency.

---

## 8. Invalidation and Freshness

A cache entry is a claim that a past answer is still a valid current answer. Invalidation is the discipline of retiring that claim before it becomes false.

### 8.1 TTLs

Every cache entry carries a time-to-live, and the effective TTL is the **minimum** of: the platform default, the tenant/workload configuration, the per-request `cache.ttl` directive (§6.3), and any category-specific cap (freshness-sensitive requests get short TTLs — §6.2). TTL is a staleness bound: it caps how old an answer the cache is willing to serve. Different workloads want very different bounds — a stable FAQ answer can live for days; a "current status" answer that is cacheable at all lives for seconds. TTL is the primary knob for trading savings against staleness, and it only ever *shortens* from the platform maximum (a caller cannot extend an entry's life past the platform's ceiling).

### 8.2 Model-version changes invalidate entries

A cached answer was produced by a specific model version. When the resolved model behind a capability target changes — a provider ships a new model version, the gateway re-points a capability to a different model, or a fine-tune is updated — **prior entries for that target are invalidated**, because the cached answer is no longer "what the current model would say." This is enforced by including a model-version identity in the entry's validity (either as part of the key material in §4.2 or as a validity check on read): an entry produced under model version *X* is not served once the target resolves to version *Y*. This is why §4.3's caveat about provider determinism does not undermine correctness — the cache never claims an answer from an old model is a current answer; it retires it at the version boundary.

### 8.3 Explicit purge

Operators and tenants need a way to invalidate deliberately, for incidents (a bad answer was cached, a prompt-injection poisoned an entry), for compliance (a data-subject deletion request must purge cached content containing that subject's data — §11), and for correctness fixes (a system-prompt change that should invalidate everything under it). The cache supports explicit purge at multiple granularities:

- **Single entry** (a specific known-bad answer).
- **Scope** (a tenant, a project, a capability target).
- **Global** via the `cache_semantics_version` in the key (§4.2): bumping it makes every prior key unreachable at once — the nuclear option for a correctness regression in the caching logic itself.

Purge must be prompt and verifiable — for a compliance deletion, "the entry will expire eventually via TTL" is not an acceptable answer; the entry must be provably gone.

### 8.4 Staleness bounds as a contract

The combination of TTL, model-version invalidation, `cache.max_staleness`, and freshness classification means the gateway can make an explicit **staleness guarantee** per workload: "a cached answer served to you is no older than *D* and was produced by the current model version." That guarantee is what makes caching acceptable for workloads that would otherwise refuse it — the answer to "could this be stale?" is a bounded, configured number, not an unknown. Semantic-tier entries are held to the same bounds; a stale semantic hit is a wrong hit and is retired identically.

---

## 9. Storage, Scale, and the Latency Budget

The cache is two stores with different shapes, and both must be fast enough that a lookup is cheaper than the call it might save — otherwise the cache is negative value.

### 9.1 Exact tier: a Redis-class store

The exact tier is a key/value store: strong-hash key → serialized canonical response plus metadata (model version, token usage, timestamp, TTL). A Redis-class in-memory store is the right fit — O(1) keyed lookups in sub-millisecond time, native TTL expiry, and mature eviction.

- **Eviction:** TTL expiry is primary; an LRU (or LFU) policy handles memory pressure so that hot entries survive and cold ones are reclaimed. LFU is worth considering because cache value is heavily skewed — a small set of popular prompts drives most hits, and LFU protects them better than LRU under scans.
- **Sizing:** driven by working-set size (how many distinct hot requests) times entry size (response payloads can be large for long completions). The store is sized to hold the *hot* set, not all history; cold entries expiring is correct, not a loss.
- **Value payloads can be large.** Long completions cost real memory. A size cap per entry (very large responses may be not-worth-caching) and compression of stored payloads are both levers.

### 9.2 Semantic tier: a vector index plus payload store

The semantic tier needs an approximate-nearest-neighbor (ANN) vector index over embeddings, partitioned by the hard scopes of §5.2 (tenant, model target), plus a payload store holding the cached response for each indexed vector.

- **ANN, not exact search.** Exact nearest-neighbor over a large index is too slow for the hot path; an ANN index (HNSW-class or equivalent) trades a small, bounded recall loss for the latency the budget requires. Note the recall loss here is benign — an ANN miss just falls through to a provider call (a safe miss), it does not cause a wrong hit.
- **Eviction and TTL:** vectors and their payloads expire on the same TTL and version rules as §8; stale vectors are removed so a search cannot surface a retired answer. Memory/size management mirrors §9.1.
- **Index growth:** the semantic index grows with distinct request meanings, not raw volume (duplicates collapse). It is still larger and more expensive per entry than the exact store; per-scope size caps and TTL keep it bounded.

### 9.3 The cache's own cost vs. its savings

The cache is not free: memory for both stores, compute for embeddings, and operational burden. This cost is justified only if it is small relative to the provider spend it avoids — which, in duplicate-heavy workloads, it overwhelmingly is (a few gigabytes of RAM and an embedding call against thousands of avoided provider calls). But the design tracks it honestly: the cache's infrastructure cost is a line item, netted against measured savings in [15-cost-tracking](15-cost-tracking.md), so the cache is held to a *positive net savings* standard. A cache tier that costs more to run than it saves (e.g. a semantic tier on a low-duplication workload where the embedding cost exceeds avoided-call savings) should be turned off for that workload — which is part of why on-by-default vs opt-in is a real debate (§12).

### 9.4 The latency budget

[01-problem-statement §11](01-problem-statement.md#11-constraints-and-forces) names *latency vs. capability* as a permanent tension, and the cache lookup sits on the critical path of **every** request — including the ones that miss. So the lookup's latency is spent even when it saves nothing, which sets a hard rule:

> **The cache lookup must be fast enough that adding it to a miss is negligible.** A cache that adds 50ms to every request to save a call on 30% of them may still be net-positive on cost, but it has taxed 70% of traffic for nothing and eroded the "routing through the gateway is a non-decision" property ([01 §10](01-problem-statement.md#10-what-solved-looks-like)).

Concretely:

- **Exact lookup** is one keyed GET — sub-millisecond typical — and runs on every eligible request. Its cost is negligible; it always runs first.
- **Semantic lookup** costs an embedding computation plus an ANN search — single-digit to low-tens of milliseconds, dominated by the embedding. This is *not* negligible, which is why (a) it runs only after an exact miss on a semantic-eligible request, and (b) the embedding model is chosen with the budget in mind (§5.5). For latency-critical workloads the semantic tier can be disabled so only the sub-millisecond exact tier is on the path.
- **Verify-before-serve** (§6.4) adds a verification latency on candidate hits; it is opt-in precisely because it spends latency to buy correctness, and that trade is a workload decision.

The ordering — cheap-and-safe exact tier first, expensive-and-risky semantic tier second and only when eligible — is a latency decision as much as a correctness one.

---

## 10. Metrics and Correctness Measurement

The cache is only trustworthy if its behavior is measured, and *especially* if its wrongness is measured. All of this feeds [13-observability](13-observability.md) and [15-cost-tracking](15-cost-tracking.md).

### 10.1 Hit-rate and savings metrics

Emitted per request and aggregatable by tenant, product, model target, and workload:

- **Cache outcome** per request: `exact_hit | semantic_hit | miss | ineligible`, so hit rate is decomposable into exact vs. semantic contributions (they have different risk, so they are never merged into one number).
- **Estimated cost saved:** on every hit, record the provider cost that *would* have been incurred (from the cached token usage and the current model price), so savings is a measured, attributable quantity, not an estimate ([15-cost-tracking](15-cost-tracking.md) owns the reporting). This directly answers the "quarter of savings was invisible" failure in [01 §5, Scenario C](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record).
- **Cache infrastructure cost** (§9.3), so net savings can be computed per tier and per workload.
- **Lookup latency** per tier, so the §9.4 budget is monitored, not assumed.

### 10.2 The measurement that matters most: semantic correctness

Hit rate is easy to measure and dangerous to optimize alone — you can drive it up by lowering `τ` while silently increasing wrong answers. The metric that governs the semantic tier's *safety* is its **false-positive rate**, and measuring it in production is genuinely hard because a false positive is, by definition, a hit that *looked* correct. The design uses several complementary strategies:

- **Shadow / holdout sampling.** For a small sampled fraction of semantic hits, *also* make the real provider call (in the background, off the critical path) and compare the cached answer against the fresh one. Divergence beyond a tolerance is a candidate false positive. This is the gold-standard signal — it directly measures "would the real answer have differed?" — and its cost is bounded by the sample rate. It is the single most important instrument the semantic cache has.
- **Offline evaluation sets.** A curated, labeled set of equivalent / non-equivalent request pairs, run whenever `τ` or the embedding model changes, producing precision/recall curves that set `τ` (§5.3) *before* a change ships.
- **Verification-gate telemetry.** Where verify-before-serve (§6.4) is enabled, the rate at which verification *rejects* threshold-passing candidates is a live estimate of how many false positives the threshold alone would have served — a free measurement of the threshold's error, produced as a side effect of guarding against it.
- **Downstream signals.** Elevated user regeneration/retry rates, thumbs-down, or correction rates *correlated with cache hits* are a coarse but real signal that cached answers are landing wrong.

### 10.3 Alarming on wrongness

The measured false-positive rate is not just reported; it has a **budget and an alarm.** If shadow-sampling shows the semantic false-positive rate crossing its threshold, that is an incident: the semantic tier's `τ` is raised (made more conservative) or the tier is disabled for the affected scope until diagnosed. This closes the loop that the doctrine (§2) demands — the cache's correctness is not a design-time hope but a runtime-monitored, alarmed quantity, treated with the same seriousness as an error-rate SLO.

---

## 11. Security and Privacy

A cache is a store of past request and response content, and LLM content is frequently sensitive — PII, proprietary documents, credentials pasted into prompts, private customer data. The cache is therefore a **first-class security surface**, and everything here defers to [14-security](14-security.md) as the authority.

- **Tenant isolation is enforced in the key, not by convention** (§4.4, §5.2). The cache is structurally partitioned by isolation scope so that a lookup cannot cross tenants — in either tier. This is the primary defense against the worst cache-specific failure, a cross-tenant data leak, and it is worth restating that the semantic tier's hard scopes (§5.2) extend the guarantee: you cannot be "similar enough" into another tenant's data.
- **Encryption.** Cached content is encrypted at rest and in transit between the request path and the cache stores, per [14-security](14-security.md). The stores hold real user data and are protected as such.
- **Retention and the right to be forgotten.** Cache entries respect data-retention and residency policy: TTLs bound how long content persists (§8.1), residency-constrained content is not cached outside its region (or not cached at all), and explicit purge (§8.3) can satisfy a deletion request promptly and verifiably — "it will expire eventually" is not a compliant answer to a data-subject deletion.
- **Not everything is storable.** [14-security](14-security.md)'s data classification governs the cache: content classified as non-persistable is served live and never cached, and the cacheability gate (§6.2) treats classification constraints as a hard exclusion. The cache never expands the set of places sensitive data lives beyond what the classification permits.
- **The risk surface, stated plainly.** Introducing a cache creates new ways to be wrong: a poisoned entry (a prompt-injected or manipulated response cached and then served to others — mitigated by scope isolation, which confines a poisoned entry to the scope that produced it, plus purge), a leak via mis-scoped keys (mitigated by scope-in-key), and a longer data lifetime than the request path alone would have (mitigated by TTL, encryption, and purge). Naming these is part of the design; each is met by a specific control above, and the residual risk is weighed against the savings in the same explicit way the correctness risk is.

---

## 12. Design Tradeoffs and Alternatives

The decisions below are recorded and argued in [decisions/](decisions/); this section states the live tradeoffs so the design's posture is legible.

### 12.1 Semantic caching: on-by-default vs. opt-in

- **On-by-default** maximizes captured savings — most workloads never tune anything and benefit automatically. The cost is that a workload that should not use semantic matching (high-stakes, low-duplication, freshness-sensitive) gets it unless someone notices and opts out, which puts the burden of *avoiding* a correctness risk on inaction.
- **Opt-in** makes the correctness-risky tier a deliberate choice — you get semantic matching only where someone decided it is safe. The cost is unrealized savings on the many workloads that would benefit but never turn it on.

The correctness doctrine (§2) leans toward **semantic being opt-in, or on-by-default only within a conservative safe class** (exact tier on-by-default everywhere it is safe; semantic tier requiring an affirmative signal for workloads outside a low-stakes default class). The exact tier, having no wrong-hit failure mode, is a much easier "on by default." This is the most consequential open decision and is deferred to [decisions/](decisions/) with the recommendation that the *risky* tier default toward safety.

### 12.2 Threshold selection

Covered mechanically in §5.3. As a design stance: `τ` is tuned to a **false-positive budget**, not a hit-rate target, and is per-workload calibrated. The alternative — a single global aggressive threshold chosen to maximize hit rate — is rejected because it optimizes the wrong quantity and produces wrong answers as a side effect.

### 12.3 Embedding model choice

Covered in §5.5. The tradeoff is separation quality vs. hot-path latency vs. cost vs. privacy (self-hosted vs. provider-hosted) vs. stability (a change forces a full index rebuild). The stance: prefer a stable, self-hostable model of sufficient quality that `τ` can bound false positives, and treat embedding-model changes as deliberate migrations.

### 12.4 Verify-before-serve vs. threshold-only

Covered in §6.4. Threshold-only is cheaper and faster but accepts a measured false-positive rate; verify-before-serve drives false positives toward zero at a per-candidate-hit latency and cost. The design supports both, selectable per workload, and recommends verification for higher-stakes-but-semantic-eligible traffic. The honest cost of verification: if the verifier is itself an LLM call, it partially erodes the "call you don't make" premise — but a small, cheap verifier guarding a large cached completion is still a large net win, and it is the price of extending semantic caching safely into workloads that would otherwise be excluded.

### 12.5 What was deliberately not built

- **No cross-tenant shared cache by default.** The savings from sharing common answers across tenants are real, but the cross-tenant leak risk (§4.4) is unacceptable as a default. Sharing is available only for explicitly-declared tenant-agnostic scopes with no private context — an opt-in with review, not a default.
- **No caching of side-effecting agent actions**, however duplicated. The savings do not justify the risk of re-executing or stale-deciding a side effect (§6.2).
- **No hit-rate-maximizing tuning.** The system is deliberately tuned to bound wrongness, accepting lower hit rates than an aggressive configuration would show. This is the doctrine (§2) made operational: the cache is designed to leave savings on the table rather than serve wrong answers to capture them.

---

## 13. Summary

The cache is the gateway's highest-leverage cost lever — the cheapest call is the one you do not make — and its most dangerous, because a wrong hit is a silent, confident, unrecoverable error that costs more than the call it saved. The design meets that danger with a single doctrine: **a miss is always safe, a hit must be justified, and when in doubt the cache misses.** Two tiers implement it — an exact-match tier whose correctness is a checkable property of a carefully-scoped key (tenant, model target, generation params, tools, response format, all correctness-affecting fields, with `temperature > 0` treated as non-cacheable by default), and a semantic tier that captures the large paraphrase-shaped savings but is treated as a probabilistic classifier whose false positives are wrong answers: gated by a cacheability floor that excludes freshness-sensitive, side-effecting, and high-stakes requests; thresholded to a false-positive budget rather than a hit-rate target; optionally verified before serving; hard-scoped so similarity can never cross a tenant boundary; and continuously measured in production via shadow sampling so its wrongness is an alarmed runtime quantity, not a design-time hope. Streaming composes cleanly (capture only whole streams, replay hits as synthetic streams), freshness is bounded by TTLs and model-version invalidation with prompt verifiable purge, the stores are sized and ordered so the lookup is cheaper than the call it saves, and the whole thing is a first-class security surface isolated by key and governed by [14-security](14-security.md). The cache will occasionally leave savings on the table. It is designed to. That is the correct trade, because the alternative — a cache clever enough to be wrong — is worse than no cache at all.

---

*Next: [08-routing-engine](08-routing-engine.md) covers how eligible-and-missed requests are routed to a capable provider, and [09-rate-limiter](09-rate-limiter.md) covers the token-aware limiting that governs the calls the cache did not save. Cost savings captured here are measured and attributed in [15-cost-tracking](15-cost-tracking.md); the correctness measurement feeds [13-observability](13-observability.md); tenant isolation and data handling are governed by [14-security](14-security.md). Decisions referenced throughout are recorded in [decisions/](decisions/). See the [README](../README.md) for how this component sits in the pipeline.*
