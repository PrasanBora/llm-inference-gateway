# 08 — Routing Engine

> **Status:** Design phase. This document specifies the routing engine: the pipeline stage that turns a caller's *logical* request into a *concrete* `(provider, model)` choice, according to policy rather than hard-coded vendor selection. It defines what the router consumes, what it produces, how policy is expressed as hot-reloadable configuration, and where its responsibility ends and failover's begins. If a routing behavior is not derivable from a signal named here and a policy expressible in the config model here, it does not belong in the router.
>
> **Audience:** Engineers implementing the routing stage and the platform/infra teams who will *operate* it by writing routing policy. Assumes familiarity with [03-high-level-architecture](03-high-level-architecture.md) (where routing sits in the pipeline), [06-provider-abstraction](06-provider-abstraction.md) (what a "capability" is and what a logical model alias means), and the failure primitives in [11-failover](11-failover.md) and [12-circuit-breaker](12-circuit-breaker.md). It is written to be operated, not just read.

---

## Table of Contents

1. [Purpose and Scope](#1-purpose-and-scope)
2. [Where Routing Sits: Inputs and Outputs](#2-where-routing-sits-inputs-and-outputs)
3. [Candidate Set Derivation: The Funnel](#3-candidate-set-derivation-the-funnel)
4. [Routing Strategies](#4-routing-strategies)
5. [The Policy Model and Configuration](#5-the-policy-model-and-configuration)
6. [Signals the Router Consumes](#6-signals-the-router-consumes)
7. [Interaction with Failover](#7-interaction-with-failover)
8. [Cost-Aware Routing](#8-cost-aware-routing)
9. [Migration and Experimentation](#9-migration-and-experimentation)
10. [Determinism, Stickiness, and Fairness](#10-determinism-stickiness-and-fairness)
11. [Observability of Routing](#11-observability-of-routing)
12. [Design Tradeoffs and Alternatives](#12-design-tradeoffs-and-alternatives)
13. [Summary](#13-summary)

---

## 1. Purpose and Scope

The routing engine answers exactly one question: **given a request that describes *what* the caller needs, which concrete `(provider, model)` should serve it, and in what order should alternatives be tried?**

That is the whole job. It is deliberately small, and the smallness is load-bearing. The router does not talk to providers — that is the job of the provider adapters ([06-provider-abstraction](06-provider-abstraction.md)). It does not retry, wait, or fall back — that is the job of failover ([11-failover](11-failover.md)). It does not decide whether a request is *allowed* to proceed — rate limiting ([09-rate-limiter](09-rate-limiter.md)) and auth already ran upstream. The router **decides WHERE; it does not execute anything.** Its output is a plan, not an action.

Why is this the mechanism that matters? Because three of the gateway's headline outcomes are, underneath, routing decisions:

- **Cost optimization** ([README](../README.md), [15-cost-tracking](15-cost-tracking.md)) is the router choosing the cheapest target that can actually do the job. Caching removes calls; routing makes the calls that remain cheaper.
- **Provider-migration-as-config** — the resolution of [Scenario E in 01-problem-statement](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record), where a workload's provider was hard-coded across eleven services — is the router shifting weight from one candidate to another via a config edit, with no application change.
- **Availability** is the router producing an *ordered* list of capable candidates so that when the primary is unhealthy, a fallback is already selected and ranked, ready for failover to walk.

The common thread: **provider choice must be a property of policy, not of application code.** The moment an application names a vendor, the gateway's value collapses — you are back to the diffused, hard-wired integration that [01](01-problem-statement.md) exists to eliminate. The router is the component that holds vendor choice as *externalized, hot-reloadable configuration* so the application can stay honestly provider-agnostic.

**Non-goals of this document.** It does not specify the failover execution loop (that is [11](11-failover.md)), the circuit-breaker state machine (that is [12](12-circuit-breaker.md)), the rate-limiter accounting (that is [09](09-rate-limiter.md)), or the pricing model itself (that is [15](15-cost-tracking.md)). It *consumes* all of those; it *owns* only selection.

---

## 2. Where Routing Sits: Inputs and Outputs

Routing is the fifth stage of the request pipeline:

```
Ingress → RateLimiter → Normalization → SemanticCache → [ Routing ] → ProviderAdapters → (Observability + CostMetering)
                                              │              │
                                         cache MISS ─────────┘
                                    (a cache HIT never reaches routing)
```

By the time a request reaches the router, three things are already true, and the router relies on all of them:

1. **The request is authenticated and within its limits.** Ingress and the rate limiter ([09](09-rate-limiter.md)) have run. The router does not re-check identity; it *reads* the resolved caller identity (team, product, environment) to select the right policy.
2. **The request is in canonical form.** Normalization ([06](06-provider-abstraction.md)) has translated the caller's payload into the gateway's provider-neutral canonical representation. The router operates entirely on canonical fields — it never sees or emits vendor-specific shapes.
3. **It is a cache miss.** A semantic-cache hit ([07-cache-design](07-cache-design.md)) short-circuits the pipeline before routing; the router only ever runs for requests that will actually hit a provider. This matters for the latency budget — routing cost is paid only on the calls that survive the cache.

**Input to the router** (the routing context):

| Field | Source | Used for |
|---|---|---|
| Target: logical model alias **or** capability requirements | Caller request, via canonical form ([06](06-provider-abstraction.md)) | Seeds the candidate set |
| Caller identity: team / product / environment | Auth (Ingress) | Selecting which policy applies (precedence, §5.4) |
| Per-request routing hints / overrides | Caller request (optional) | Highest-precedence policy input (§5.4) |
| Estimated token footprint | Normalization | Cost estimation (§8), token-budget check (§3) |
| Residency / data-class tags | Caller identity + request metadata | Residency filter (§3) |
| Conversation / session key (optional) | Caller request | Stickiness (§10) |

**Output of the router** (the routing decision):

```yaml
routing_decision:
  ordered_candidates:                 # THE product of routing: a ranked plan
    - { provider: anthropic, model: claude-x-sonnet, reason: cheapest-capable }
    - { provider: openai,    model: gpt-x-mini,      reason: fallback-rank-2 }
    - { provider: azure_openai, model: gpt-x-mini,   reason: fallback-rank-3 }
  strategy: cheapest-capable
  policy_id: interactive-coding-assistant
  policy_version: "2026-07-05T09:14:03Z"   # config version that produced this (hot-reload epoch)
  sticky: false
  decision_reason: "3 CAPABLE, 3 ELIGIBLE; ranked by unit cost ascending"
```

The output is an **ordered list, not a single choice.** This is the single most important design point in the document, and §7 depends on it: the router's job is to produce a ranked plan of *all* eligible candidates. Which one actually gets called — and whether the list gets walked past position 1 — is decided at execution time by failover ([11](11-failover.md)). The router picks *order and primary*; failover picks *how far down the list to go*.

The decision, including its `reason` fields, is attached to the request and flows downstream to observability ([13](13-observability.md)) and into response metadata ([05](05-api-specification.md)) so every routing choice is auditable (§11).

---

## 3. Candidate Set Derivation: The Funnel

Routing is fundamentally a **filter-then-rank** operation. Strategies (§4) do the ranking; this section does the filtering. Filtering happens first and is strategy-independent: no strategy is allowed to rank a candidate that filtering has excluded. The filter is a funnel with three narrowing stages.

```
                         ┌─────────────────────────────────────────────┐
   Caller target ───────▶│  ALL registered (provider, model) pairs      │
 (alias OR capability    │  from the provider registry (06)             │
    requirements)        └───────────────────┬─────────────────────────┘
                                              │
                        (1) CAPABILITY FILTER │  can this pair even do the task?
                                              ▼
                         ┌─────────────────────────────────────────────┐
                         │  CAPABLE set                                 │
                         │  pairs whose capabilities ⊇ requirements     │
                         └───────────────────┬─────────────────────────┘
                                              │
                        (2) ELIGIBILITY FILTER│  is this pair usable RIGHT NOW,
                                              │  for THIS caller?
                                              ▼
                         ┌─────────────────────────────────────────────┐
                         │  ELIGIBLE set                                │
                         │  CAPABLE ∧ healthy ∧ in-budget ∧ residency-ok│
                         └───────────────────┬─────────────────────────┘
                                              │
                        (3) RANK (strategy §4)│  order the survivors
                                              ▼
                         ┌─────────────────────────────────────────────┐
                         │  ORDERED candidate list  →  output (§2)      │
                         └─────────────────────────────────────────────┘
```

### 3.1 Seed: the caller's target

The funnel starts from one of two kinds of target, both defined in [06-provider-abstraction](06-provider-abstraction.md):

- **A logical model alias** — e.g. `gateway/reasoning-large`. The alias is not a vendor model; it is a policy handle. Its candidate set and strategy are defined entirely in routing config (§5). This is the common, preferred path: the caller names an *intent*, the config names the *implementation*.
- **Capability requirements** — e.g. "≥128k context, tool-calling, JSON mode, vision." The caller describes what the request needs and lets the gateway find any model that satisfies it. Used when the caller genuinely does not care which model, only that it is sufficient.

Both collapse to the same downstream shape: a set of required capabilities plus (for an alias) an explicit candidate pool. An alias is the more constrained, more predictable form and is what most workloads should use; raw capability targeting trades predictability for flexibility.

### 3.2 Stage 1 — Capability filter → CAPABLE

Keep only `(provider, model)` pairs whose declared capabilities are a **superset** of the request's requirements. Capabilities are read from the provider registry ([06](06-provider-abstraction.md)): context window, modalities, tool/function calling, structured-output/JSON mode, streaming support, max output tokens, and any capability flags the canonical form exposes.

This stage is a hard correctness gate, not a preference. A model that cannot do tool-calling is not a "worse" candidate for a tool-calling request — it is not a candidate at all. **This is the correctness floor referenced in [01 §11](01-problem-statement.md#11-constraints-and-forces): cost and latency preferences may only reorder CAPABLE candidates; they may never smuggle an incapable one into the set.** §8 restates this as the cost-routing caveat.

If the CAPABLE set is empty, routing fails fast with a typed, actionable error (`no_capable_candidate`) naming the unsatisfied capability — never a silent downgrade to a model that will produce a wrong-shaped or truncated answer.

### 3.3 Stage 2 — Eligibility filter → ELIGIBLE

From the CAPABLE set, remove any pair that is not usable *right now, for this caller*. Three independent predicates, each sourced from a sibling component:

- **Healthy** — the circuit breaker ([12-circuit-breaker](12-circuit-breaker.md)) for this `(provider, model)` is not OPEN. An OPEN circuit means the target is known-bad and must not be selected as primary. (A HALF-OPEN circuit is eligible but deprioritized — see §6.) The router *reads* circuit state; it never mutates it.
- **In budget / within limits** — the target is not exhausted for this caller per the rate limiter and budget accounting ([09-rate-limiter](09-rate-limiter.md), [15-cost-tracking](15-cost-tracking.md)). A provider whose per-team token budget for the window is spent is ineligible even though it is capable and healthy. The router reads *remaining* budget; it does not decrement it (metering does that downstream, on the actual call).
- **Residency-allowed** — the target's deployment region satisfies the request's data-residency constraint. An EU-tagged request may not be routed to a US-only deployment. Residency is a hard filter with the same status as capability: it is a compliance gate, never a preference to be traded against cost. See §5 for how residency constraints are expressed.

Order the predicates cheapest-first (in-memory circuit-state check before any budget lookup) so the common exclusion is also the cheapest — this feeds the latency budget in §6.

**Empty ELIGIBLE set** is different from empty CAPABLE. It means capable targets exist but are all currently down, over budget, or residency-excluded. The router fails with a *distinct* typed error (`no_eligible_candidate`) carrying the exclusion reason per candidate, because the operator remedy is different: for `no_capable`, add a capable model to the alias; for `no_eligible`, investigate the outage, raise the budget, or add a residency-compliant deployment. Conflating the two hides the actual problem. Both are surfaced to observability ([13](13-observability.md)) with the per-candidate exclusion breakdown.

### 3.4 Stage 3 — Rank

The surviving ELIGIBLE set is ordered by the strategy (§4). The ranked list *is* the routing decision. If exactly one candidate survives, ranking is trivial but the list is still emitted with length 1 (and failover has nothing to fall back to — a fact worth alerting on, since it means the workload has no redundancy).

---

## 4. Routing Strategies

A strategy is the **ranking function** applied to the ELIGIBLE set. Strategies never change *membership* — filtering already did that — they only change *order*. This separation is deliberate: it guarantees that no strategy, however aggressive its optimization, can ever select an incapable, unhealthy, over-budget, or residency-violating target.

### 4.1 The strategies

**`cheapest-capable` (cost-optimized).** Rank ascending by estimated unit cost for this request (price table × estimated token footprint — see §8). The default for cost-sensitive, latency-tolerant workloads. *Gives up:* latency predictability — the cheapest model is often not the fastest, and cheapest-capable will happily pick a slower provider to save fractions of a cent.

**`lowest-latency`.** Rank ascending by observed latency percentile (typically p95) for the `(provider, model)`, from live health signals (§6). The default for interactive, human-in-the-loop workloads. *Gives up:* cost control — will route to a premium provider if it is faster, and cost can drift upward silently as latency profiles shift.

**`availability-weighted`.** Rank by a blended health score (recent success rate, circuit proximity to tripping, error-rate trend) so traffic tilts toward the currently-healthiest capable target. *Gives up:* determinism and, partly, cost — the ranking moves as health moves, which is the point, but it means two identical requests seconds apart can rank differently. Best where uptime dominates and both cost and latency are secondary.

**`capability-first`.** Rank by *quality/capability tier* (a configured preference order over models, e.g. prefer the strongest reasoning model), then break ties by cost or latency. Use when getting the best answer matters more than its price or speed. *Gives up:* cost predictability — deliberately biases toward the more expensive, more capable end of the CAPABLE set. (Note: this ranks *within* CAPABLE by a configured preference; it is not the same as the Stage-1 capability *filter*.)

**`data-residency-constrained`.** Not really a ranker on its own — residency is enforced as a Stage-2 *filter* (§3.3). As a "strategy" it denotes a policy whose defining property is a hard residency constraint, with a secondary ranker (usually cheapest- or lowest-latency) applied to the residency-compliant survivors. Listed separately because operators think of "the EU policy" as a first-class thing. *Gives up:* candidate breadth — deliberately, by excluding non-compliant regions even when they are cheaper or faster.

**`weighted` / `canary` (traffic splitting).** Assign explicit fractional weights to candidates and route each request probabilistically. The mechanism for **migration and experimentation** (§9): send 5% to a new provider, 95% to the incumbent; or split evenly across two equivalents. Also the substrate for *shadow* traffic (mirror a fraction to a candidate whose response is discarded, for validation without user exposure). *Gives up:* per-request optimality — a weighted split intentionally sends some requests to a target that is not the single best choice, in exchange for controlled exposure.

**`pinned` / `override`.** Force a specific `(provider, model)`, bypassing ranking entirely. For incident response ("pin everything to Provider B, Provider A is degrading"), debugging, contractual commitments, or per-request caller overrides. Still passes through the Stage-1/2 *filters* — a pin to an incapable or residency-violating target is rejected, because a pin is a preference, not a license to violate a correctness gate. *Gives up:* all automatic adaptation — a pin is a manual assertion that overrides the router's judgment, and it is the operator's responsibility to unpin.

### 4.2 Strategy selection: the decision table

Strategy is a property of the **workload**, and the two archetypes below optimize for *opposite* targets — which is exactly why one global default cannot serve both, and why strategy is per-policy configuration (§5) rather than a gateway-wide setting.

| Workload | Dominant constraint | Latency tolerance | Cost sensitivity | Recommended strategy | Fallback strategy |
|---|---|---|---|---|---|
| **Interactive coding assistant** | User is waiting keystroke-to-suggestion | Very low (sub-second matters) | Low–medium | `lowest-latency` | `availability-weighted` |
| **Batch content generation** | Throughput and total spend | Very high (minutes are fine) | Very high | `cheapest-capable` | `availability-weighted` |
| **Customer-facing chatbot** | Uptime; never show an error | Low–medium | Medium | `availability-weighted` | `lowest-latency` |
| **High-stakes reasoning / analysis** | Answer quality | Medium–high | Low | `capability-first` | `lowest-latency` |
| **EU / regulated workload** | Compliance (residency) | Varies | Varies | `data-residency-constrained` (+ cheapest secondary) | pinned to compliant deployment |
| **Provider migration in progress** | Controlled cutover / validation | Varies | Varies | `weighted` / `canary` | incumbent-pinned |
| **Incident / contractual pin** | Operator assertion | n/a | n/a | `pinned` | (none — manual) |

The two opposite corners deserve emphasis. The **interactive coding assistant** and **batch content generation** sit at opposite ends: the assistant will pay more to shave latency; the batch job will wait longer to shave cost. Routed through the same alias with the same strategy, one of them is mis-served. They must be *distinct logical models with distinct policies* — which the config model (§5) makes cheap to express.

---

## 5. The Policy Model and Configuration

Routing policy is **configuration, not code** — this is a direct application of the gateway's config-over-code principle. Policy is hot-reloadable: an operator changes a weight or reorders candidates and the change takes effect on subsequent requests without a deploy, without touching the request path's binary, and without any application change. This is the property that makes provider-migration-as-config (§9, [Scenario E](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)) real rather than aspirational.

### 5.1 Shape of a policy

A routing policy binds a **logical model** to an ordered/weighted set of concrete candidates, a strategy, constraints, and fallbacks.

```yaml
# routing-policy.yaml  —  hot-reloadable; validated on load, versioned per epoch
version: 3
logical_models:

  # --- Interactive: optimize latency, tolerate cost ---
  gateway/coding-assistant:
    strategy: lowest-latency
    constraints:
      required_capabilities: [tool_calling, streaming]
      min_context_tokens: 128000
      residency: any
    candidates:                       # the CANDIDATE POOL; filtering + ranking pick from it
      - { provider: anthropic,    model: claude-x-sonnet }
      - { provider: openai,       model: gpt-x }
      - { provider: azure_openai, model: gpt-x, region: eastus }
    fallback:
      max_candidates: 3               # cap how deep failover (11) may walk
      on_exhaustion: error            # error | serve-degraded-alias

  # --- Batch: optimize cost, tolerate latency ---
  gateway/bulk-summarize:
    strategy: cheapest-capable
    constraints:
      required_capabilities: [json_mode]
      min_context_tokens: 32000
    candidates:
      - { provider: gemini,    model: gemini-x-flash }
      - { provider: anthropic, model: claude-x-haiku }
      - { provider: bedrock,   model: llama-x, region: us-west-2 }
    fallback:
      max_candidates: 2
      on_exhaustion: error

  # --- Regulated: hard residency, cheapest compliant ---
  gateway/eu-support:
    strategy: cheapest-capable
    constraints:
      required_capabilities: [streaming]
      residency: eu-only              # HARD filter (Stage 2); never traded away
    candidates:
      - { provider: azure_openai, model: gpt-x, region: swedencentral }
      - { provider: anthropic,    model: claude-x-sonnet, region: eu-central-1 }
    fallback:
      max_candidates: 2
      on_exhaustion: error

  # --- Migration in progress: 90/10 canary toward a new provider ---
  gateway/reasoning-large:
    strategy: weighted
    candidates:
      - { provider: openai,    model: gpt-x-reasoning, weight: 90 }
      - { provider: anthropic, model: claude-x-opus,   weight: 10 }   # new; ramping
    shadow:                           # mirror 5% to a candidate, discard its response (§9)
      - { provider: bedrock, model: claude-x-opus, region: us-east-1, sample_rate: 0.05 }
    fallback:
      max_candidates: 2
      on_exhaustion: error
```

### 5.2 What the config controls vs. what the router computes

The config supplies **policy** (which candidates, what strategy, what constraints, how deep to fall back). The router supplies **live judgment** (which candidates are healthy, what they cost right now, what their current latency is). The config never hard-codes an order for a dynamic strategy — under `cheapest-capable`, the config lists the *pool*; the *order* is computed per request from live price and health signals (§6). Under `weighted`, the config sets the split explicitly because that is a policy decision, not a computed one.

### 5.3 Validation and hot-reload safety

Because policy is load-bearing and hot-reloaded, config is **validated before it goes live**, and an invalid config is *rejected wholesale* — the router keeps serving the last-known-good version rather than partially applying a broken edit. Validation checks: every referenced `(provider, model, region)` exists in the provider registry ([06](06-provider-abstraction.md)); declared `required_capabilities` are satisfiable by at least one candidate (a policy that can never produce a CAPABLE set is a config bug caught at load, not a runtime surprise); weights are non-negative and not all-zero; `max_candidates` ≤ candidate-pool size. Each accepted config carries a version/epoch stamp that is emitted in the routing decision (§2) so any past decision can be traced to the exact policy that produced it.

### 5.4 Precedence

More than one policy input can apply to a request. Precedence, highest to lowest:

| Rank | Source | Example | Constraint |
|---|---|---|---|
| 1 | **Per-request hint / override** | Caller sets `x-route-strategy: lowest-latency` or pins a model | May *narrow* or reorder, but **cannot** relax a hard filter (capability, residency, budget). A request cannot override its way onto an incapable or residency-violating target. |
| 2 | **Team / product policy** | The `gateway/eu-support` policy bound to the Support team | Overrides global defaults for that caller. |
| 3 | **Global default** | The gateway's fallback strategy for an alias with no team override | The floor; always defined so there is never an undefined routing outcome. |

The asymmetry in rank 1 is the important rule: **precedence lets a caller express a stronger *preference*, never a weaker *guarantee*.** Overrides move things around inside the ELIGIBLE set; they never reach back and disable a Stage-1/2 filter. This keeps per-request flexibility from becoming a correctness or compliance hole.

---

## 6. Signals the Router Consumes

The router is a pure function of policy plus signals. Its quality is bounded by signal freshness, and its *cost* is bounded by how expensive those signals are to read on the request path. The governing constraint: **the routing decision must be cheap.** It runs on every cache-missing request, inline, before the provider call — so it must fit inside the gateway's per-request latency budget ([03-high-level-architecture](03-high-level-architecture.md), [01 §11](01-problem-statement.md#11-constraints-and-forces)). A router that makes a network round-trip to decide where to make a network round-trip has defeated itself.

| Signal | Source | Freshness needed | How it is read on the path (latency discipline) |
|---|---|---|---|
| **Capabilities** | Provider registry ([06](06-provider-abstraction.md)) | Slow-changing (deploys) | In-memory snapshot; effectively free. Refreshed on registry change, not per request. |
| **Health / circuit state** | Circuit breaker ([12](12-circuit-breaker.md)) | Real-time (seconds) | In-memory read of local circuit state; O(1). No round-trip. |
| **Latency percentiles** | Health/telemetry aggregation ([13](13-observability.md)) | Near-real-time (seconds–minutes) | Periodically pushed into an in-process table; router reads the snapshot, never queries a metrics store inline. |
| **Price tables** | Cost model ([15](15-cost-tracking.md)) | Slow-changing (pricing updates) | In-memory table, hot-reloaded like config; per-request lookup is a map read. |
| **Remaining budget / limits** | Rate limiter / budget accounting ([09](09-rate-limiter.md)) | Real-time (must not overspend) | The one signal that may touch shared state; read as a fast cached view with a conservative bound, *never* a synchronous strong-consistency round-trip on the hot path. See [09](09-rate-limiter.md) for the consistency tradeoff. |
| **Residency tags** | Provider registry + caller identity | Slow-changing | In-memory; free. |
| **Token footprint estimate** | Normalization | Per-request (already computed) | Reused from the normalization stage; not recomputed. |

Two disciplines fall out of this table:

- **Everything the router reads is a local, in-process snapshot**, refreshed *out of band* by the components that own the ground truth. The router never blocks on a remote query to make a decision. The staleness this introduces is bounded and acceptable: a circuit that tripped 500ms ago and is not yet reflected simply means one request may be routed to a target that then fails and is caught by failover ([11](11-failover.md)) — a self-correcting miss, not a correctness violation.
- **Budget is the sensitive signal.** Latency percentiles being seconds stale is harmless; budget being stale risks overspend. The resolution is not "read budget strongly-consistently on the hot path" (too slow) but the availability-vs-consistency tradeoff resolved in [09-rate-limiter](09-rate-limiter.md): a conservative, fast, eventually-consistent view that may briefly under-admit rather than overspend.

---

## 7. Interaction with Failover

Routing and failover are two halves of one behavior, split along a clean seam. Getting the division of responsibility exact is what prevents the classic bug: **double-counting retries**, where the router and failover each think they own the fallback loop and a request gets tried far more times than either intended.

**The division of responsibility:**

| Concern | Owner | What it does |
|---|---|---|
| *Which* candidates, and in *what order* | **Router (08, this doc)** | Produces the ordered ELIGIBLE list; picks the primary (position 1). |
| *Whether* to advance past the primary, and *how far* | **Failover ([11](11-failover.md))** | Walks the list on failure, within the `fallback.max_candidates` bound the policy set. |
| *How* to retry a single candidate (backoff, jitter, attempt cap) | **Failover ([11](11-failover.md)) + circuit breaker ([12](12-circuit-breaker.md))** | Retry-within-a-candidate and the circuit that stops it. |

Concretely: the router hands failover a decision like the one in §2 — an ordered list of three candidates plus `fallback.max_candidates: 3`. The router's involvement then **ends**. Failover attempts candidate 1; if it fails in a retryable way, failover consults its own retry policy for candidate 1 (this is *retry*, still position 1), and only when candidate 1 is exhausted does it advance to candidate 2 (this is *failover*, position 2). The router does not re-run between attempts.

Two rules keep this clean:

1. **The router produces the list once, up front.** It does not get consulted again mid-request. If health changes during the request, that is failover's problem, handled by the fact that an unhealthy candidate will simply fail and be skipped. Re-running the router per attempt would be both a latency cost and a source of non-determinism.
2. **Retries and failovers are counted in one place — failover.** The `max_candidates` bound (breadth, how many distinct candidates) and the per-candidate attempt cap (depth, retries against one candidate) are *both* owned and enforced by failover, so the total attempt budget `≈ Σ (attempts per candidate)` is bounded and knowable. The router contributes the breadth *limit* via config but does not itself execute or count anything. This is the structural defense against the [Scenario A](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) retry storm: there is exactly one component doing the counting.

A useful mental model: **the router draws the map and marks the route; failover drives it and decides when to turn around.** Neither does the other's job.

---

## 8. Cost-Aware Routing

Cost-aware routing is the `cheapest-capable` strategy (§4) made precise. It is the router's contribution to the cost-optimization outcome ([15-cost-tracking](15-cost-tracking.md)), and it is the strategy most likely to be wrong if implemented naively.

**The mechanism.** For each ELIGIBLE candidate, estimate the request's cost as:

```
estimated_cost(candidate) ≈ input_tokens_est  × price_in(candidate)
                          + output_tokens_est × price_out(candidate)
```

- `input_tokens_est` comes from normalization (the canonical request is already tokenizable) and is quite accurate.
- `output_tokens_est` is a genuine estimate — from the request's `max_tokens`, historical output distributions for the workload, or a configured default. It is the softest input, and cost ranking should be *robust to its error*: prefer ranking by input-dominated cost where output is small, and treat output-cost ties within a tolerance band as equivalent rather than chasing sub-cent differences that the estimate cannot actually resolve.
- `price_in` / `price_out` come from the hot-reloadable price table ([15](15-cost-tracking.md)), so a provider price change is a config edit that immediately reshapes routing — no code change.

Rank ascending; the cheapest capable target is position 1.

**The correctness caveat — the single most important sentence in this section.** **Cost ranking operates only on the CAPABLE ∧ ELIGIBLE set; it can never pull an incapable model into consideration to save money.** A cheaper model that cannot do tool-calling, lacks the context window, or cannot produce the required structured output is not a cheaper *option* — it is not an option. The Stage-1 filter (§3.2) runs *before* cost ranking precisely so that "cheapest" is always "cheapest *among those that can actually do the task*." Routing a task to an incapable model to save money is not a saving; it is paying for a wrong answer, which is the most expensive possible outcome. This is the concrete form of the correctness-vs-cost tension named in [01 §11](01-problem-statement.md#11-constraints-and-forces): **when they conflict, correctness wins, and the funnel's ordering (filter then rank) is how the design enforces that rather than merely hoping for it.**

**A note on the estimation overhead.** Computing per-candidate cost on the hot path is cheap by construction — it is a handful of multiplications against in-memory tables (§6), not a query. But it is not free, and §12 records it as a tradeoff: the router pays a small, bounded estimation cost on every `cheapest-capable` request in exchange for the savings. For workloads where the candidates' prices are far apart, the estimate barely needs precision; where they are close, the savings from getting it exactly right are by definition small. Either way, over-investing in estimation precision is a poor trade.

---

## 9. Migration and Experimentation

This is where routing delivers **provider-migration-as-config** — the resolution of [Scenario E](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record), where moving a workload to a better/cheaper provider was a two-quarter, eleven-service, six-team migration. With the router owning provider choice, that migration becomes a sequence of config edits (§5), each a hot-reload, each reversible.

**Weighted cutover.** To migrate `gateway/reasoning-large` from the incumbent to a new provider, ramp the weights over time:

```
Day 0:   incumbent 100 / new  0     # baseline
Day 1:   incumbent  95 / new  5     # canary — watch error rate, latency, cost, quality
Day 3:   incumbent  80 / new 20
Day 7:   incumbent  50 / new 50
Day 10:  incumbent  10 / new 90
Day 12:  incumbent   0 / new 100    # cutover complete
```

Each step is a single edit to the `weight` fields (§5.1). If any signal degrades at any step, the remedy is to *lower the weight back* — an instant, hot-reloaded rollback with no deploy and no code change. The migration is de-risked because exposure is controlled and reversal is cheap.

**Shadow traffic.** Before sending *any* real user traffic to a new provider, validate it in shadow: mirror a sampled fraction of requests to the candidate, serve the user from the incumbent, and **discard the shadow response** after comparing it (latency, error behavior, output shape/quality) against the real one. Shadowing has a real cost — you pay for the shadow tokens ([15](15-cost-tracking.md)) — and that cost is the price of validating a provider under production traffic without exposing a single user to it. The `shadow` block in §5.1 expresses this; `sample_rate` bounds the spend.

The sequence — **shadow to validate, then weighted-ramp to migrate, then pin if you must freeze** — is the general recipe for adopting or replacing a provider safely, and every step is configuration. This is the mechanism that makes the [01](01-problem-statement.md) promise "switching a provider is a routing edit, not a migration project" literally true.

---

## 10. Determinism, Stickiness, and Fairness

By default the router is **stateless and per-request**: each request is routed independently from current signals. This is the right default — it is what lets the router adapt instantly to health and price changes, and it needs no shared session state. But some workloads need a request to route to the *same* target its predecessors did.

**When to make routing sticky.** The clearest case is a multi-turn conversation where provider-side state or behavioral consistency matters — e.g. mid-conversation you generally do not want to bounce between two providers whose tool-calling dialects or response styles differ subtly, even though the canonical form ([06](06-provider-abstraction.md)) normalizes the wire shape. Stickiness trades away per-request optimality (a sticky request may not go to the currently-cheapest or currently-fastest target) for cross-request consistency. Make it sticky only when that consistency has a concrete value; default to stateless otherwise.

**How stickiness works: hash-based, not stored.** Stickiness is implemented by **hashing a stability key** (e.g. conversation ID) and mapping the hash onto the candidate list, rather than by storing a session→target table. This keeps the router stateless while making its output stable for a given key: the same conversation deterministically lands on the same candidate as long as that candidate remains ELIGIBLE. If the chosen target becomes ineligible (circuit opens, budget exhausted), stickiness *yields to correctness* — the request is rehashed onto the remaining ELIGIBLE set rather than routed to a dead target. Stickiness is a preference, subordinate to the Stage-2 filter, exactly like every other preference in this design.

**Avoiding herd effects.** Two failure modes to design against:

- **Thundering herd on recovery.** When a circuit for a popular target closes (HALF-OPEN → CLOSED, [12](12-circuit-breaker.md)), a stateless router can slam *all* pending traffic back onto it simultaneously and immediately re-trip it. The mitigation lives partly in the breaker's gradual half-open admission and partly in the router's ranking: treat a just-recovered target as *eligible but deprioritized* (or ramp its effective weight) rather than instantly restoring it to position 1.
- **Correlated tie-breaking.** If every instance breaks a cost/latency tie the same deterministic way, they all pile onto the same "cheapest" target and create a hotspot. Break ties with a small hash-based jitter (keyed per request) so tied candidates receive traffic *proportionally* across the fleet instead of all-to-one. Consistent hashing over the candidate list gives both this fairness and the stickiness above from the same primitive.

The through-line: **prefer stateless and deterministic-by-hash over stateful and stored.** It keeps the request path stateless (a core architectural principle, [03](03-high-level-architecture.md)), gives reproducible decisions for a given key and signal snapshot, and avoids the herd effects that naive "always pick the current best" routing creates.

---

## 11. Observability of Routing

A routing decision that cannot be explained after the fact is an operational liability: when someone asks "why did this request go to Provider B and cost 3× what I expected?", the answer must be a lookup, not an investigation. Every routing decision is therefore emitted twice — once to the caller, once to telemetry.

**In response metadata ([05-api-specification](05-api-specification.md)).** The response carries the chosen `(provider, model)`, the `strategy` and `policy_id`/`policy_version` that produced it, and a compact `decision_reason`. The caller can see *why* their request was routed as it was without access to gateway internals — essential for a self-service platform where teams own their policies but not the gateway.

**In telemetry ([13-observability](13-observability.md)).** Every decision emits a structured event with the full picture:

```yaml
routing_event:
  request_id: 01J...
  caller: { team: support, product: chatbot, env: prod }
  logical_model: gateway/eu-support
  policy_version: "2026-07-05T09:14:03Z"
  strategy: cheapest-capable
  candidate_funnel:
    registered: 6
    capable: 4                         # 2 excluded: capability mismatch
    eligible: 2                        # 2 excluded: [circuit_open: openai/gpt-x,
                                       #              residency: bedrock/us-east-1]
  ordered_candidates: [azure_openai/gpt-x@swedencentral, anthropic/claude-x-sonnet@eu-central-1]
  chosen: azure_openai/gpt-x@swedencentral
  chosen_reason: cheapest-capable
  estimated_cost_usd: 0.0123
  decision_latency_us: 41
  sticky: false
```

The `candidate_funnel` block — how many survived each stage and *why the excluded ones were excluded* — is what makes routing auditable. It turns the empty-set failures of §3 (`no_capable_candidate`, `no_eligible_candidate`) into diagnosable events with a per-candidate exclusion reason, and it lets the platform answer fleet-level questions: which capabilities are causing the most exclusions, which providers are chronically circuit-open, how much traffic each strategy is steering, and whether a canary weight is actually being honored. `decision_latency_us` keeps the §6 latency-budget promise honest by measuring it. Routing decisions are, in effect, a first-class telemetry stream alongside cost and health.

---

## 12. Design Tradeoffs and Alternatives

The choices below are the ones most likely to be revisited; each is recorded, with its rejected alternative, in [decisions/](decisions/).

**Static config-driven routing vs. ML/predictive routing.** This design routes from *declared policy plus live signals* — deterministic, inspectable, and hot-reloadable. The alternative is a learned router that predicts the best target per request from features (prompt embedding, historical outcomes, real-time load). We are deliberately choosing static config for the initial design because it is **auditable and operable**: an operator can read a policy file and know exactly what will happen, and can explain any past decision (§11). A learned router trades that explicability for potential optimization gains, adds a training/serving dependency on the hot path, and makes "why did it route here?" a model-interpretability problem. Predictive routing is a plausible *future* layer that ranks *within* the ELIGIBLE set — but it must never replace the filter (the correctness gates in §3 are not something to learn probabilistically) and it must remain explainable. Tracked in [16-roadmap](16-roadmap.md).

**Per-request cost estimation overhead.** `cheapest-capable` (§8) computes an estimate per candidate on the hot path. The alternative is precomputed static cost tiers ("cheap/mid/premium") that avoid per-request math. We accept the small estimation cost because static tiers miss request-specific effects (a long-context request's cost is dominated by input tokens, which tiers ignore) and because the computation is a few in-memory multiplications, not a query (§6). The tradeoff is explicit: a bounded per-request CPU cost in exchange for genuinely cost-aware routing. Where candidates' prices are close, we cap the precision chased, since the achievable saving is by definition small.

**Quality-aware routing (future).** Today the router treats every CAPABLE model as *equally correct* and ranks the survivors by cost/latency/health. It has no notion that Model A gives *better answers* than Model B for a given task — only that both are capable. True quality-aware routing (route by expected answer quality, not just capability satisfaction) requires an evaluation signal the gateway does not yet have and raises hard questions (quality is task-specific, expensive to measure, and drifts as models change). `capability-first` (§4) is a coarse, configured stand-in — an operator asserting a preference order — not measured quality. Real quality-aware routing is a roadmap item ([16-roadmap](16-roadmap.md)), and when it arrives it enters as a *ranker within ELIGIBLE*, never as a relaxation of the filter.

**Router re-evaluation mid-request (rejected).** We considered re-running the router between failover attempts so the fallback reflects the freshest health. Rejected: it reintroduces per-attempt latency, makes the total attempt budget hard to bound (feeding exactly the retry-storm risk §7 is built to prevent), and produces non-deterministic, hard-to-audit decisions. The router runs once; failover walks the list it produced (§7).

---

## 13. Summary

The routing engine converts a caller's logical intent into a concrete, ordered plan of `(provider, model)` candidates, by policy rather than by hard-coded vendor choice. It **filters then ranks**: a three-stage funnel narrows all registered models to the CAPABLE set (a hard correctness gate), then to the ELIGIBLE set (healthy per [12](12-circuit-breaker.md), in-budget per [09](09-rate-limiter.md), residency-allowed), and a per-workload strategy ranks the survivors. Strategies — `cheapest-capable`, `lowest-latency`, `availability-weighted`, `capability-first`, `data-residency-constrained`, `weighted`/`canary`, and `pinned` — never change *membership*, only *order*, which structurally guarantees no optimization can ever select an incapable or non-compliant target. Policy is hot-reloadable configuration with a clear precedence (per-request hint > team policy > global default), where a stronger *preference* is always allowed but a weaker *guarantee* never is. The router reads only cheap in-process signal snapshots so its decision fits the latency budget, produces an *ordered list* that failover ([11](11-failover.md)) walks — with retries and failovers counted in exactly one place to avoid the [Scenario A](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) storm — and emits every decision, funnel and all, to response metadata ([05](05-api-specification.md)) and telemetry ([13](13-observability.md)) so it is auditable. Through weighted and shadow traffic it turns provider migration into a sequence of reversible config edits, making the [Scenario E](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) "migration-as-config" promise literal. What it gives up, deliberately, is per-request cleverness it cannot explain: it is static, inspectable, and operable by design, leaving predictive and quality-aware routing as roadmap layers that may one day rank *within* the eligible set but must never dissolve the filter that keeps routing correct.

---

*Next: [09-rate-limiter](09-rate-limiter.md) specifies the token-aware limits and budgets the router reads as an eligibility signal; [11-failover](11-failover.md) specifies how the ordered candidate list this engine produces is actually walked on failure; and [12-circuit-breaker](12-circuit-breaker.md) specifies the health state that gates eligibility. Design decisions referenced here are recorded in [decisions/](decisions/).*
