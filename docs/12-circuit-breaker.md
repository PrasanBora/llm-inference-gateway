# 12 — Circuit Breaker

> **Status:** Design phase. This document specifies the per-provider circuit breaker: the component in the reliability layer that decides, for each provider dependency, whether it is healthy enough to send traffic to. It is written to be implemented directly. Where a threshold or default appears, it is a starting value with a stated rationale, not a law — but the *mechanism* around it is a decision, and the mechanism is what this document commits to.
>
> **Audience:** Engineers implementing the reliability layer around the provider adapters, and reviewers of the routing ([08-routing-engine](08-routing-engine.md)) and failover ([11-failover](11-failover.md)) engines that consume circuit state. This document assumes you have run a service behind a flaky upstream and have watched a retry loop turn a blip into an outage. It assumes familiarity with the classic circuit-breaker pattern; its job is to make the *specific* decisions the pattern leaves open — what counts as a failure, at what granularity, and how state is shared across a stateless fleet.

---

## Table of Contents

1. [Purpose](#1-purpose)
2. [The Classic State Machine](#2-the-classic-state-machine)
3. [What Counts as a Failure](#3-what-counts-as-a-failure)
4. [Granularity: What a Breaker Guards](#4-granularity-what-a-breaker-guards)
5. [Distributed Circuit State](#5-distributed-circuit-state)
6. [Thresholds and Tuning](#6-thresholds-and-tuning)
7. [Interaction with Routing and Failover](#7-interaction-with-routing-and-failover)
8. [Half-Open Probing Strategy](#8-half-open-probing-strategy)
9. [Fallback When a Provider Is Open](#9-fallback-when-a-provider-is-open)
10. [Observability](#10-observability)
11. [Design Tradeoffs and Alternatives](#11-design-tradeoffs-and-alternatives)
12. [Summary](#12-summary)

---

## 1. Purpose

The circuit breaker exists to answer one question, continuously, for every provider dependency: **is this provider healthy enough that sending it the next request is a good idea?** When the answer becomes "no," the breaker stops traffic to that provider *before* the request is attempted, and it does so on behalf of the entire fleet rather than per request.

It serves two parties at once, and the design must hold both in view:

- **It protects the system.** A failing provider that is still being hammered returns errors slowly — connections hang, timeouts fire late, threads and connection-pool slots pile up waiting on a dependency that will not answer. Left alone, a single sick upstream saturates the gateway's own resources and the failure spreads inward. The breaker fails fast: once a provider is known-bad, requests to it are rejected immediately (in microseconds, locally) instead of after a 30-second timeout. This is the classic bulkhead argument — the breaker converts slow, resource-consuming failure into fast, cheap failure, which is a prerequisite for failover ([11-failover](11-failover.md)) to be worth anything.
- **It protects the provider.** A provider in a partial-degradation window is trying to recover. The worst thing a client can do is retry aggressively into it — every retry is additional load applied at the exact moment the provider is least able to absorb it. This is **Scenario A from [01-problem-statement](01-problem-statement.md)**: three uncoordinated retry loops quintupling provider-bound traffic and turning a 90-second blip into an 11-minute outage. The breaker is the mechanism that stops that. When it trips, retries against that provider stop, load drops to near zero, and the provider is given room to recover. The breaker and the retry policy are two halves of one contract: **retries handle transient, isolated failures; the breaker handles sustained, correlated failure and shuts the retries off before they become a storm.**

### 1.1 Why a breaker is distinct from retries and rate limits

These three components are frequently conflated. They are not the same, and the gateway needs all three because each governs a different axis of failure.

| Mechanism | Question it answers | Scope | Trigger | Direction of protection |
|---|---|---|---|---|
| **Retry** ([11-failover](11-failover.md)) | "Did *this one request* fail transiently? Try again." | A single request | One failure | Recovers an individual request |
| **Rate limiter** ([09-rate-limiter](09-rate-limiter.md)) | "Is the *caller* allowed to spend more of a finite quota right now?" | A tenant/quota, proactive | Budget exhaustion | Protects the shared quota from the caller |
| **Circuit breaker** | "Is the *provider* healthy enough to send *any* request?" | A provider dependency, fleet-wide | Sustained failure pattern | Protects the system and the provider from each other |

The key distinctions:

- A **retry** is optimistic and per-request; it assumes the failure was a fluke. A **breaker** is a memory across requests; it notices when "flukes" stop being flukes. Retries without a breaker are exactly the retry storm — each request independently decides to try again, and nobody is counting the aggregate.
- A **rate limiter** looks *inward* at the caller and is driven by known, configured quotas ("this tenant gets N tokens/min"). A **breaker** looks *outward* at the provider and is driven by *observed* health, which is not known in advance and must be inferred from live traffic. A 429 from a provider is a rate-limit signal *from the provider*; it may feed the breaker, but the breaker's job is broader than quota.
- Retries and breakers are coupled by design: the breaker gates the retries. A retry policy must consult the breaker before re-attempting, and a breaker's failure count is fed by the outcomes the retry policy observes. They are separate components with a defined interface, not one blob.

The breaker is therefore the reliability layer's *stateful health model* of each provider. Everything downstream — routing eligibility, failover ordering, alerting — reads from that model.

---

## 2. The Classic State Machine

The breaker is a three-state machine per guarded target (see [§4](#4-granularity-what-a-breaker-guards) for what "target" means). The three states are **Closed**, **Open**, and **Half-Open**. The names are historical (from the electrical metaphor: a *closed* circuit conducts, an *open* circuit does not), and they are counterintuitive on first read — **Closed means healthy/traffic-flowing, Open means tripped/traffic-blocked.**

```
                          failure rate over volume ≥ trip threshold
                       ┌──────────────────────────────────────────────┐
                       │                                               │
                       │                                               ▼
              ┌────────┴────────┐                            ┌──────────────────┐
              │                 │                            │                  │
   ┌─────────▶│     CLOSED      │                            │       OPEN       │
   │          │                 │                            │                  │
   │          │ traffic flows;  │                            │ traffic blocked; │
   │          │ count outcomes  │                            │ fail fast        │
   │          └─────────────────┘                            └────────┬─────────┘
   │                   ▲                                               │
   │                   │                                               │ cooldown /
   │                   │ success_threshold consecutive                 │ reset_timeout
   │                   │ trial successes                               │ elapses
   │                   │                                               ▼
   │          ┌────────┴──────────────────────────────────────────────────────┐
   │          │                          HALF-OPEN                             │
   │          │  admit up to `trial_max_concurrent` probe requests;            │
   │          │  hold the rest closed-off. Measuring recovery.                 │
   │          └───────────────────────────────┬───────────────────────────────┘
   │                                           │
   └───────────────────────────────────────── │  any trial request fails
              (all trials succeed →            │  → re-open immediately,
               close)                          │     restart cooldown
                                               └────────────────────────────────▶ back to OPEN
```

### 2.1 Transition rules, precisely

**Closed → Open (trip).** While Closed, the breaker records the outcome (success/failure — see [§3](#3-what-counts-as-a-failure)) of every request that reaches the provider. It trips to Open when, **within the current rolling window**, the failure signal crosses the trip threshold *and* the window has seen at least `volume_threshold` requests. The volume gate is not optional: tripping on a high failure *ratio* computed over 1 or 2 requests is how a breaker flaps on noise (see [§6](#6-thresholds-and-tuning)). On tripping, the breaker records `opened_at = now`, the trip reason, and emits a state-transition event ([§10](#10-observability)).

**Open → (stay Open).** While Open, every request that would target this provider is rejected *without contacting the provider* — this is the fail-fast property. The rejection is not surfaced to the caller as an error yet; it is surfaced to the *router* as "this candidate is ineligible," so the router can pick another ([§7](#7-interaction-with-routing-and-failover)). The provider receives zero probe traffic during the cooldown. This is deliberate: the cooldown is the provider's recovery window, and probing during it defeats the purpose.

**Open → Half-Open (attempt recovery).** When `now - opened_at ≥ reset_timeout` (the cooldown), the breaker transitions to Half-Open. This transition is *lazy* — it happens on the next evaluation after the timeout elapses, not via a background timer that must fire on schedule — so a target with no traffic simply stays notionally-Open until someone asks about it. Optionally the reset timeout is subject to backoff on repeated re-opens (see [§6.4](#64-avoiding-flapping)).

**Half-Open → Closed (recover).** In Half-Open, the breaker admits a limited number of *trial* requests (`trial_max_concurrent`) and holds all other traffic off. It closes — declaring the provider healthy — after `success_threshold` consecutive trial successes. On closing, it resets all counters and the window, records the total time-in-open, and emits a transition event. See [§8](#8-half-open-probing-strategy) for the ramp that follows.

**Half-Open → Open (re-trip).** If *any* trial request fails, the breaker immediately returns to Open and restarts the cooldown (with backoff, if configured). Half-Open is intentionally pessimistic: a single failure re-opens it. The provider has just told us it is not ready; believing it after one failure would re-admit the retry storm. Trials in flight when the re-trip happens are allowed to complete but their outcomes no longer matter for the decision.

### 2.2 Parameter definitions

| Parameter | Meaning | Domain / units |
|---|---|---|
| `trip_threshold` | The failure level that trips Closed → Open. Expressed as a **failure rate** (e.g. 0.5 = 50% of windowed requests failed) or **consecutive failures** (see [§6.1](#61-error-rate-window-vs-consecutive-failures)). | ratio in (0,1], or integer count |
| `volume_threshold` | Minimum number of requests that must exist in the window before a rate-based trip is allowed. Guards against tripping on tiny samples. | integer, requests |
| `window` | The measurement window over which the failure rate is computed. Rolling (sliding time or count-based ring). | seconds, or request count |
| `reset_timeout` | Cooldown: how long the breaker stays Open before allowing a Half-Open trial. The provider's recovery window. | seconds |
| `success_threshold` | Consecutive trial successes required in Half-Open to close. | integer |
| `trial_max_concurrent` | Max number of probe requests admitted simultaneously in Half-Open. | integer |
| `latency_trip_threshold` | Windowed p-quantile latency above which the provider is treated as failing even without errors ([§3.3](#33-the-hard-cases-slow-and-degraded-not-erroring)). | milliseconds, on a named quantile |
| `reset_backoff_factor` | Multiplier applied to `reset_timeout` on each successive re-open without a clean close, capped at `reset_timeout_max`. | float ≥ 1.0 |

Defaults for these appear in [§6.5](#65-defaults-table). All are hot-reloadable per target class via policy config (see [§6.6](#66-configuration-and-hot-reload)).

---

## 3. What Counts as a Failure

A circuit breaker is only as good as its definition of "failure." Count the wrong things and you trip on the caller's mistakes; count too few and you never trip on a genuinely sick provider. The breaker consumes the **normalized error taxonomy** from [06-provider-abstraction](06-provider-abstraction.md) — it must never inspect raw provider-specific status codes, because the whole point of the abstraction layer is that "provider unavailable" means the same thing regardless of which vendor produced it.

The governing principle: **a failure counts against a provider's health only if it is evidence about the provider's health.** An error that is the caller's fault tells us nothing about whether the provider is up, and counting it would let a single malformed-request client trip the breaker for everyone.

### 3.1 What counts (provider-health signals)

| Normalized error class | Counts? | Rationale |
|---|---|---|
| `PROVIDER_UNAVAILABLE` (5xx, 502/503) | **Yes** | Direct evidence the provider is down or overloaded. |
| `TIMEOUT` (no response within budget) | **Yes** | The provider failed to answer in time — a health signal even if no error body arrives. |
| `CONNECTION_ERROR` (refused, reset, DNS) | **Yes** | Cannot reach the provider at all. |
| `PROVIDER_INTERNAL_ERROR` (500 with body) | **Yes** | The provider itself reports it failed. |
| `RATE_LIMITED` (429 from provider) | **Qualified** | See [§3.2](#32-the-429-question). Counts under conditions, not unconditionally. |

### 3.2 What does not count (caller-fault signals)

| Normalized error class | Counts? | Rationale |
|---|---|---|
| `INVALID_REQUEST` (400, malformed) | **No** | The request was bad. The provider is healthy; it correctly rejected garbage. Counting this lets one buggy client trip the breaker. |
| `AUTHENTICATION_ERROR` (401/403) | **No** (as a health signal) | A bad or revoked key is a *configuration* failure, not a provider-health failure. It should alert loudly and may disable the credential, but it must not be laundered through the breaker's health model — every request would "fail" and trip the breaker, masking the real cause. |
| `CONTENT_FILTERED` / policy refusal | **No** | The provider did its job. This is a valid, successful response in health terms even though the caller may treat it as an error. |
| `CONTEXT_LENGTH_EXCEEDED` (422) | **No** | Caller sent too many tokens. Provider is healthy. |
| `NOT_FOUND` (model/endpoint) | **No** (health) / **Yes** (config alarm) | A missing model is a routing/config bug, not degradation. Route away and alarm; do not trip on it. |

**The 429 question.** A 429 is genuinely ambiguous: it can mean "*you* (this account) exceeded *your* quota" — a caller/quota problem the rate limiter ([09-rate-limiter](09-rate-limiter.md)) owns — or it can mean "*the provider* is shedding load because *it* is overwhelmed" — a health problem. The gateway distinguishes them where the taxonomy lets it: a 429 attributable to our own configured quota (we know we are at our limit) is a rate-limit event and does **not** trip the breaker. A 429 that arrives while we are demonstrably *under* our known quota is treated as a provider-capacity signal and **does** count, at a reduced weight. When the two cannot be distinguished, the default is to count it at reduced weight — because a provider shedding load is exactly the condition the breaker should react to, and under-counting it re-admits the storm.

### 3.3 The hard cases: slow, and degraded-but-not-erroring

This is the crux, and it maps directly to **Scenario F in [01-problem-statement](01-problem-statement.md)** and the challenge cases in §8.9 of the requirements: a provider that returns **elevated latency with no errors**, **silently truncated responses**, or **degraded output quality**. An error-rate-only breaker is *blind* to all three — every request "succeeds" (HTTP 200, well-formed body) while the provider is, in operational terms, failing. The retry storm's quieter cousin is the *latency* storm: a provider that answers every request in 45 seconds instead of 2 will exhaust the gateway's connection pool just as surely as one returning 503s, and no error ever fires.

The breaker therefore supports two additional tripping modes beyond error rate. They are opt-in per target class because they carry real false-positive risk.

**Latency-based tripping.** The breaker tracks a windowed latency quantile (default: p95) per target. When that quantile exceeds `latency_trip_threshold` over the volume gate, the target is treated as *failing* and the breaker trips exactly as it would on errors. This is defensible and recommended for latency-sensitive workloads: a provider whose p95 has blown past the workload's timeout is, from the system's perspective, down — it is consuming resources and returning nothing useful in time. The threshold is per-workload-class, because "too slow" for an interactive assistant (2s) is fine for a batch job (60s). Latency tripping must use a *quantile*, never a mean — a mean is dragged around by outliers and hides the tail that actually matters. To avoid tripping on a single slow request, the latency signal is subject to the same `volume_threshold` and window as the error signal.

**Quality-based tripping — with sharp caveats.** Silent truncation and quality degradation are real and damaging, but they are the *wrong job for the circuit breaker* to own directly, and the design says so explicitly. The breaker's contract is a fast, cheap, high-confidence health signal computed on the request path. Quality assessment is none of those things: judging whether a completion is "degraded" generally requires either a reference, an eval model, or aggregate statistical drift detection — work that is expensive, slow, and probabilistic. Putting an LLM-judge or embedding-drift check in the synchronous trip path would violate the latency budget and introduce a new, unreliable trip signal that can itself misfire.

The design splits the responsibility:

- **Cheap, structural degradation signals *do* feed the breaker.** A response the adapter can *deterministically* recognize as broken — a `finish_reason` of `length`/truncated when the caller did not cap tokens, an empty or malformed body under a 200, a streamed response that dies mid-stream — is normalized (in [06-provider-abstraction](06-provider-abstraction.md)) to a failure class and counts. These are cheap and unambiguous.
- **Statistical quality drift is detected *out of band* by observability ([13-observability](13-observability.md)), not on the request path.** A rising rate of truncations, a drift in output-length distribution, or an eval-score regression is computed over aggregate telemetry and, when it crosses a threshold, is fed back to the breaker as an **externally-forced trip** (an operator or an automated detector marks the target degraded — see [§6.6](#66-configuration-and-hot-reload) on forced states). This keeps slow, probabilistic quality judgment off the hot path while still letting it open the breaker.

So the answer to "should a slow-but-not-erroring provider trip the breaker?" is: **yes for latency (on-path, quantile-gated) and yes for cheap structural degradation (on-path, deterministic); for statistical quality degradation, yes but via an out-of-band detector that forces the trip, never a synchronous quality check on the request.** What we give up is instantaneous reaction to subtle quality regressions — those are caught in minutes by observability, not milliseconds by the breaker. That is an acceptable trade, because the alternative (an unreliable, expensive quality judge on every request) fails the breaker's core contract of being fast, cheap, and trustworthy.

---

## 4. Granularity: What a Breaker Guards

"Per-provider circuit breaker" is imprecise. A provider is not a single failure domain — it is a matrix of models, regions, endpoints, and accounts, and these fail independently. The granularity choice determines whether the breaker's reaction is surgical or a sledgehammer.

The candidate keys, from coarse to fine:

| Granularity | Key | Blast radius when it trips | Problem |
|---|---|---|---|
| **Per provider** | `openai` | All of that provider's models | Too coarse: one degraded model (`gpt-4o` vision) trips traffic for a healthy one (`gpt-4o-mini` text). Over-reacts. |
| **Per provider + model** | `openai:gpt-4o` | One model on one provider | **Recommended primary key.** Matches the real failure domain — providers degrade per-model far more often than wholesale. |
| **Per provider + model + region/endpoint** | `openai:gpt-4o@eastus` | One model in one region | Correct when the gateway pins regions; a regional outage should not trip the model globally. Adds cardinality. |
| **Per account/credential** | `openai:gpt-4o:acct-A` | One model, one credential | Needed when the same model is reached through multiple accounts with independent quotas/keys — a throttled *account* is not a down *model*. |

### 4.1 The decision

The breaker is keyed at **provider + model**, and the key is extended with **region/endpoint** and **account** dimensions *when the routing configuration makes those independently addressable*. Concretely, the breaker key is the same tuple the routing engine uses to name a candidate ([08-routing-engine](08-routing-engine.md)) — because the breaker's output must line up exactly with the units routing selects among. If routing can pick `anthropic:claude-sonnet@us-east via acct-B`, then that full tuple is the breaker key; if routing only ever names `anthropic:claude-sonnet`, that is the key. **The breaker's granularity is defined by, and must equal, the granularity of a routing candidate.** A mismatch means either the breaker trips a unit routing cannot avoid (useless) or routing selects a unit the breaker cannot assess (unguarded).

Why provider+model is the right *floor*: the dominant real-world failure is one model degrading — a new model version regresses, a specific model's capacity is exhausted, a multimodal endpoint breaks while text is fine. Tripping the whole provider in those cases needlessly sheds healthy capacity and can cascade a partial degradation into a full one by dumping all traffic onto failover. Provider+model isolates the fault to its actual domain.

### 4.2 The tradeoff

Finer granularity is more precise but has costs:

- **Cardinality.** N providers × M models × R regions × A accounts breakers, each with its own window and counters. This is the shared-state cost multiplied ([§5](#5-distributed-circuit-state)). It is bounded (these are configured, not unbounded user input) but real.
- **Slower learning per key.** A finer key sees less traffic, so its window fills slower and its trip decision is based on a smaller sample — pushing back on the `volume_threshold` gate. A rarely-used model+region may never accumulate enough volume to trip confidently.
- **Correlated failures span keys.** A whole-provider outage will trip every one of that provider's model breakers independently, each having to learn the outage on its own traffic. A coarse per-provider breaker would learn it once. The mitigation is a **breaker hierarchy** (optional, [§11](#11-design-tradeoffs-and-alternatives)): a provider-level breaker that trips when a quorum of its child model-breakers are open, short-circuiting the rest — precision by default, coarse reaction when the evidence is provider-wide.

The posture: **provider+model as the default key, hierarchical roll-up available for correlated outages, region/account added to the key only where routing addresses them independently.** We give up the simplicity of one-breaker-per-provider in exchange for surgical reactions that don't shed healthy capacity — the right trade for a system whose whole value proposition is squeezing reliability out of a provider fleet.

---

## 5. Distributed Circuit State

This is the hardest problem in the document, and the one most naive circuit-breaker implementations get wrong for this environment. The gateway is a **stateless fleet**: the request path runs across N interchangeable instances behind a load balancer, and any request can land on any instance ([04-system-design](04-system-design.md)). A textbook circuit breaker holds its counters in process memory. In a fleet, that means **N independent breakers per target, each learning the provider is down separately, on its own slice of traffic.** That is not a detail — it is a correctness problem with direct cost.

### 5.1 Why per-instance-only is insufficient

Consider a provider that goes hard-down, and a 50-instance fleet with `volume_threshold = 20` per breaker. Each instance must independently observe ~20 failed requests before its local breaker trips. That is **50 × 20 = 1000 requests fired into a known-dead provider** before the fleet as a whole stops — every instance re-learning, from scratch, a fact one instance already knew. Worse, this is precisely the retry storm the breaker exists to prevent: the fleet keeps hammering the recovering provider because most instances haven't tripped yet. And in Half-Open, 50 instances each independently decide to send trial probes, so the "limited" trial traffic is actually 50 × `trial_max_concurrent` — a thundering herd onto a provider that just came back. Per-instance-only breakers reintroduce the exact failure at the fleet layer that they prevent at the instance layer.

### 5.2 The three options

| Option | How it works | Pro | Con |
|---|---|---|---|
| **Per-instance local** | Each instance keeps its own in-memory breaker. No coordination. | Zero added latency; zero external dependency; fails independently (no shared point of failure). | N instances each waste `volume_threshold` requests learning; thundering-herd probes in Half-Open; inconsistent view (some instances route to a provider others have shut off). |
| **Shared/coordinated** | Breaker counters and state live in a Redis-class store; every instance reads/writes shared state. | One consistent, fleet-wide view; trips once for everyone; global probe budget. | Adds a network round-trip (or a read) to the health check on the request path; introduces a dependency whose own failure must be handled; write contention on hot keys. |
| **Hybrid** | Instances make the *decision* locally from a local breaker, but publish outcomes to and read a shared *health signal* that seeds/overrides the local state. | Fast local decisions (no per-request round-trip on the happy path); shared knowledge so the fleet converges quickly; degrades gracefully if the shared store is unavailable. | Most complex; eventual consistency means brief windows of disagreement; requires careful reconciliation between local and shared state. |

### 5.3 Recommended posture: hybrid, local decision + shared health signal

The gateway adopts the **hybrid** model, for reasons that follow directly from the gateway's own non-functional constraints (latency budget on the request path; no hard runtime dependency that can take the whole gateway down — see [04-system-design](04-system-design.md)).

The mechanism:

1. **Every instance keeps a local in-memory breaker per target.** The request-path decision — "is this target open?" — is answered from local memory, in microseconds, with no network call. This preserves the latency budget and means the breaker keeps working even if the shared store is down.
2. **Outcomes are aggregated into a shared store asynchronously.** Instances report failure/success/latency deltas to a shared health record per target (batched, out of the request's critical path). The shared store maintains the *fleet-wide* rolling counters.
3. **The shared store publishes a health signal that seeds and can override local state.** Instances subscribe to (or periodically poll) the shared health record. When the *fleet aggregate* crosses the trip threshold, the shared signal flips the target to Open, and instances adopt that within one propagation interval — so one instance's observation, combined with the fleet's, trips *everyone* without each instance re-learning independently. Conversely, the shared store owns the Half-Open **probe token**: only the instance(s) that acquire a lease/token from the shared store may send trial requests, so Half-Open admits a fleet-wide bounded number of probes rather than N × `trial_max_concurrent`.
4. **Local can trip ahead of shared; shared can trip ahead of local.** A single instance seeing a burst of failures may trip its own local breaker immediately (protecting itself) before the shared aggregate reacts — fast local self-defense. And the shared aggregate, seeing the sum across the fleet, can trip an instance that has itself seen only a few failures — fast fleet-wide convergence. The two reinforce; neither is authoritative alone.

**What this gives up:** strict consistency. There is a propagation window (target: sub-second to a few seconds) during which instances may disagree about a target's state, and during that window a few requests may be sent to a provider the fleet is about to shut off, or a just-recovered provider may be under-probed. We accept bounded, brief inconsistency in exchange for (a) no per-request dependency on an external store, (b) graceful degradation to per-instance behavior if the shared store fails, and (c) a fleet that converges in seconds instead of never. This is the same **availability-vs-consistency-in-shared-state** tension named in [01-problem-statement](01-problem-statement.md) §11 and resolved for token budgets in [09-rate-limiter](09-rate-limiter.md); the breaker sits at the same point on that spectrum for the same reasons. The alternative — a synchronous shared read on every request — buys consistency the breaker does not need at a latency and dependency cost the gateway cannot afford.

**Failure of the shared store must not fail the breaker.** If the coordination store is unreachable, instances fall back cleanly to per-instance-local behavior (§5.1's degraded mode). That is worse than hybrid but strictly better than an outage, and it means the breaker — a reliability component — does not itself become a new single point of failure. See [04-system-design](04-system-design.md) for where breaker state sits in the overall state model and the store's own availability posture.

---

## 6. Thresholds and Tuning

The state machine is fixed; the numbers that drive it are policy. Tuning is where a breaker becomes either useful or a nuisance — too sensitive and it flaps and sheds healthy capacity, too dull and it never protects anything.

### 6.1 Error-rate window vs consecutive-failures

Two ways to define the trip condition, with different behavior:

- **Consecutive failures.** Trip after K failures *in a row*. Simple, and immune to being diluted by success traffic. But it is fragile under mixed outcomes: a provider failing 50% of requests (a serious degradation) may never produce K-in-a-row because successes keep resetting the count. Good for low-traffic targets and hard-down detection; blind to partial degradation.
- **Error rate over a rolling window.** Trip when `failures / total ≥ trip_threshold` over the window, gated by `volume_threshold`. Correctly catches partial degradation (the 50% case) and is the industry-standard default. Its weakness is that it needs the volume gate to be meaningful and a well-chosen window length — too short and it is noisy, too long and it reacts slowly.

**The gateway uses error-rate-over-window as the primary trip condition**, with consecutive-failures available as a secondary, faster trip for the unambiguous hard-down case (e.g. connection-refused N times in a row trips immediately regardless of rate — no point waiting for the window to fill when the provider is plainly unreachable). Latency tripping ([§3.3](#33-the-hard-cases-slow-and-degraded-not-erroring)) uses the windowed-quantile form.

### 6.2 The volume threshold

**Never trip on a rate computed over too few requests.** A target that received 2 requests, both of which failed, has a 100% failure rate and tells you almost nothing — it could be two unlucky requests. `volume_threshold` requires a minimum sample (default 20 requests in the window) before a rate-based trip is permitted. Below the threshold, the breaker stays Closed regardless of rate. This single gate prevents the most common false-trip. The tradeoff: a very-low-traffic target may never reach the volume gate and so never trips on rate — which is why hard-down consecutive-failure tripping (§6.1) exists as a floor, and why sustained low-traffic targets lean more on active probing ([§8](#8-half-open-probing-strategy)).

### 6.3 Sensible defaults

Defaults are a starting posture, not a claim of optimality — they are chosen to be safe (won't flap) and are expected to be tuned per target class from observed behavior. The philosophy behind the defaults: **bias toward not-flapping over fast-tripping**, because a false trip sheds healthy capacity and adds failover load, whereas a slightly-late trip costs a bounded number of extra failed requests that failover absorbs anyway.

### 6.4 Avoiding flapping

Flapping — rapidly oscillating Open ↔ Closed — is the breaker's characteristic pathology and is worse than being slightly too slow, because each cycle dumps traffic onto failover and then yanks it back, destabilizing the whole reliability layer. Four mechanisms prevent it:

- **Hysteresis.** The condition to *close* is stricter than staying closed: it requires `success_threshold` *consecutive* clean trials, not merely dropping below the trip rate. Opening and closing use different, non-adjacent thresholds so the breaker cannot sit on a knife-edge.
- **Volume gate.** ([§6.2](#62-the-volume-threshold)) No trip on thin samples.
- **Cooldown backoff.** Each time a target re-opens without achieving a clean close, `reset_timeout` is multiplied by `reset_backoff_factor` (default ×2, capped at `reset_timeout_max`). A provider that keeps failing its trials is probed exponentially less often — the breaker stops poking a persistently-sick provider every 30 seconds. On a clean close, the backoff resets.
- **Ramp on re-admission.** ([§8](#8-half-open-probing-strategy)) Closing does not immediately restore full traffic; it ramps, so a marginal provider that closes and immediately degrades again is caught during the ramp rather than after a full-traffic flood.

### 6.5 Defaults table

| Parameter | Interactive class | Batch class | Hard-down floor | Rationale |
|---|---|---|---|---|
| `trip_threshold` (rate) | 0.50 | 0.50 | — | Half of windowed requests failing is unambiguous degradation. |
| `trip_threshold` (consecutive) | — | — | 5 | 5 straight connection failures = provider unreachable; trip without waiting for the window. |
| `volume_threshold` | 20 req | 20 req | n/a | Minimum sample for a trustworthy rate. |
| `window` | 30 s rolling | 60 s rolling | — | Long enough to be stable, short enough to react within an SLO. |
| `reset_timeout` (initial) | 10 s | 30 s | 10 s | Give the provider a real recovery window; interactive reacts faster to reclaim capacity. |
| `reset_timeout_max` | 5 min | 10 min | — | Cap on backoff so a recovered provider is eventually re-probed. |
| `reset_backoff_factor` | 2.0 | 2.0 | 2.0 | Exponential back-off of probes for a persistently-failing target. |
| `success_threshold` | 3 | 2 | — | Consecutive clean trials to close; more for latency-sensitive traffic. |
| `trial_max_concurrent` (fleet-wide) | 3 | 2 | — | Bounded probe load onto a recovering provider (enforced via shared token, [§5.3](#53-recommended-posture-hybrid-local-decision--shared-health-signal)). |
| `latency_trip_threshold` (p95) | 3× workload timeout | 3× workload timeout | — | Off by default; on for latency-sensitive classes. A provider 3× over budget is effectively down. |

These are per *target class*, not per individual target — a target inherits its class's defaults and may override specific parameters. Classes map to workload types (interactive, batch, streaming) so timeout and latency economics line up with the workload, as established in [01-problem-statement](01-problem-statement.md) §4.2.

### 6.6 Configuration and hot-reload

Breaker parameters are **policy, not code**, and are **hot-reloadable** without a gateway restart or redeploy — a breaker that required a deploy to retune would be useless during the incident when retuning is needed. Config lives with the rest of the gateway's routing/reliability policy (see `decisions/` and the routing policy in [08-routing-engine](08-routing-engine.md)) and is validated on load; an invalid config is rejected and the previous good config is retained rather than applied. Two operational overrides exist alongside the automatic machine:

- **Forced-open (manual trip / drain).** An operator (or an out-of-band detector — [§3.3](#33-the-hard-cases-slow-and-degraded-not-erroring)) can force a target Open regardless of its measured health, to drain a provider for maintenance or in response to a quality regression the on-path signals cannot see. A forced-open target does not auto-recover; it is released manually.
- **Forced-closed (pin).** A target can be pinned Closed to suppress the breaker for a specific target — a deliberate, dangerous override used only when the breaker is misfiring and the on-call has decided to accept the risk. It is logged loudly and alerts on use.

Both overrides are surfaced in observability ([§10](#10-observability)) so that "why is traffic going / not going here?" always has a visible answer.

---

## 7. Interaction with Routing and Failover

The breaker does not itself route, retry, or fail over. It produces a **health verdict per target** and publishes it; routing and failover consume it. Keeping this split crisp is what prevents the reliability layer from becoming a tangle where every component second-guesses the others.

**The responsibility split:**

| Component | Owns | Does *not* do |
|---|---|---|
| **Circuit breaker (12)** | The per-target health verdict (Closed/Open/Half-Open) and the state machine that produces it. | Choosing among candidates; ordering failover; issuing retries. |
| **Routing engine (08)** | Selecting a candidate from the **eligible** set. | Deciding provider health (it *reads* the breaker). |
| **Failover (11)** | Sequencing attempts across candidates when one fails; issuing the retry. | Deciding provider health; it *skips* open targets and *reports outcomes back* to the breaker. |

**Open removes a candidate from the ELIGIBLE set.** Routing ([08-routing-engine](08-routing-engine.md)) builds its candidate set by filtering the configured targets through several predicates — capability match, quota availability, and **circuit health**. A target whose breaker is Open is filtered *out* before routing scores the remainder. The breaker is thus an *eligibility filter*, upstream of routing's preference scoring. Routing never "chooses" an open provider and then discovers it is down; the open provider was never a candidate. This is the clean version of failover — failover you never have to execute because the router already avoided the dead target.

**Failover skips open targets and closes the outcome loop.** When a request does fail at the chosen target and failover ([11-failover](11-failover.md)) walks to the next candidate, it consults the breaker to skip any target that has since gone Open, and — critically — it **reports the outcome of every attempt back to the breaker**, which is how the breaker's counters get fed in the first place. The breaker is the memory; failover is the actor that both reads it and writes to it. A retry issued by failover against a Closed target contributes its success/failure to that target's window; if enough such failures accumulate, the breaker trips and the target leaves the eligible set, so *subsequent* requests never even attempt it. That is the loop by which per-request failover (optimistic, individual) escalates into a breaker trip (pessimistic, fleet-wide) — the same coupling described in [§1.1](#11-why-a-breaker-is-distinct-from-retries-and-rate-limits).

**Half-open trials interact with live traffic carefully.** In Half-Open, trial requests are *real user requests*, not synthetic ([§8](#8-half-open-probing-strategy) explains why). The router, seeing a target in Half-Open, treats it as *conditionally eligible*: it is eligible only for the bounded number of requests that can claim a probe token, and only if the request is a safe candidate to probe with (idempotent/retryable, so that if the probe fails, failover can still rescue the user). All other requests in that window treat the Half-Open target as ineligible and route elsewhere. This means a recovering provider is tested with a trickle of live traffic that is protected by failover, and the user whose request was used as a probe is not harmed if the probe fails — failover catches them.

---

## 8. Half-Open Probing Strategy

Half-Open is the recovery-detection state, and its central question is: *how do we find out the provider is healthy again without re-breaking it?*

### 8.1 Active probes vs passive (real-request) trials

- **Active probing** sends a synthetic health-check request (a cheap, canned prompt) to the provider on a timer while Open, and closes the breaker when the probe succeeds. Pros: it never risks a real user's request on an unproven provider, and it works even for zero-traffic targets. Cons: a synthetic prompt is not representative — a provider may serve a trivial "ping" prompt fine while failing real, large, tool-calling requests; it costs money on every probe (tokens are not free, unlike a TCP health check); and it adds a code path that must itself be maintained and can itself misfire.
- **Passive trials** use the *next real requests* as probes when the breaker transitions to Half-Open, gating them as described in [§7](#7-interaction-with-routing-and-failover). Pros: representative (it's real traffic), no extra cost beyond requests that were going to happen anyway, and it directly measures what we care about. Cons: it requires real traffic to exist (a zero-traffic target never gets probed), and it exposes a small number of real requests to a not-yet-proven provider — mitigated by choosing only retryable requests as probes and by failover catching any that fail.

**The gateway uses passive real-request trials as the primary mechanism**, because representativeness and zero marginal cost matter more than the small risk (which failover absorbs). **Active probing is a fallback for low/zero-traffic targets** that would otherwise never accumulate enough live traffic to test recovery — for those, a periodic synthetic probe is the only way the breaker ever leaves Open. The active probe is deliberately shaped to resemble real traffic (non-trivial prompt) so it is not fooled by a provider that only serves pings.

### 8.2 The cost of probing

Every probe — active or passive-that-fails — is a request sent to a provider we suspect is unhealthy. Passive trials cost nothing extra (they were real requests) but a *failed* trial costs the user a slower path (failover rescues them, but with added latency). Active probes cost real tokens on a timer, forever, for a target that may be down for hours. This is why `reset_timeout` backoff ([§6.4](#64-avoiding-flapping)) matters: a persistently-down target is probed exponentially less often, so probing cost stays bounded rather than growing linearly with outage duration. The fleet-wide probe token ([§5.3](#53-recommended-posture-hybrid-local-decision--shared-health-signal)) bounds concurrent probe cost across all instances.

### 8.3 Gradual re-admission (the ramp)

Closing the breaker must **not** instantly restore 100% of traffic to a just-recovered provider. A provider that just came back from an overload is fragile — slamming it with the full, pent-up traffic that failover has been diverting elsewhere can immediately re-overload it, re-tripping the breaker and starting a flap. So closing enters a **ramp**: traffic to the target is admitted at a rising fraction (e.g. 10% → 25% → 50% → 100% over a configured ramp window), with the breaker fully armed throughout. If the target degrades during the ramp, it re-opens before it ever saw full load. Only after the ramp completes cleanly is the target treated as fully healthy. This converts a binary open/closed edge into a controlled re-entry and is the single most effective anti-flap and anti-re-overload measure. The ramp schedule is a per-class policy parameter alongside the [§6.5](#65-defaults-table) defaults.

---

## 9. Fallback When a Provider Is Open

When the router finds its first-choice target's breaker Open, the behavior is simply the normal routing/failover flow — the open target was filtered from the eligible set ([§7](#7-interaction-with-routing-and-failover)), so the router picks the **next eligible candidate** by its normal scoring (cost, latency, capability preference — [08-routing-engine](08-routing-engine.md)). From the request's point of view, an open breaker is invisible: it just gets routed to a healthy provider. This is the graceful case and the common one, and it is the entire payoff of the breaker existing — a provider outage becomes a routing decision, not a user-facing error.

**When ALL candidates for a request are open** — every provider+model capable of serving the request has an open breaker — there is nowhere healthy to route. The gateway must fail, but it must fail *well*:

- It returns a **single, normalized error** ([06-provider-abstraction](06-provider-abstraction.md)) — a `SERVICE_UNAVAILABLE` / `ALL_PROVIDERS_UNAVAILABLE` class — not a raw provider error and not a timeout. The caller gets an immediate, honest "no healthy provider is available for this request right now," which is far better than a 30-second hang followed by a leaked vendor 503.
- It **fails fast**. Because every candidate is already known-open, the gateway does not attempt any of them — no request is sent, no timeout is waited on. The error returns in microseconds. This is the fail-fast property ([§1](#1-purpose)) doing its most important work: under total provider outage, the gateway sheds load instantly rather than melting down trying.
- The response carries **retry guidance** where possible (a `Retry-After` derived from the soonest `reset_timeout` expiry across the open candidates), so a well-behaved caller backs off rather than hammering the gateway — the gateway declining to become the retry storm it prevents upstream.
- This path is owned jointly with **failover ([11-failover](11-failover.md))**: failover exhausts the candidate list and, on finding it empty, emits the normalized all-unavailable error. The breaker's contribution is having made the "all open" determination cheap and fleet-consistent so that this decision is fast and correct. See [11-failover](11-failover.md) for the exact error contract and the exhaustion semantics.

The design deliberately does **not** try heroics here — no "let's try an open provider anyway because we're desperate." Trying a provider the breaker has declared down, at the moment when *every* provider is down and the system is most stressed, is exactly how the retry storm restarts. When everything is open, the correct behavior is to shed load cleanly and tell the truth.

---

## 10. Observability

The breaker is a decision that silently reshapes traffic, so its behavior must be fully observable — an invisible breaker is an un-debuggable one, and the on-call question "why is traffic not going to provider X?" must always have a one-glance answer. Observability integration is specified in [13-observability](13-observability.md); the breaker's obligations are:

- **Emit every state transition as an event.** Each Closed→Open, Open→Half-Open, Half-Open→Closed, Half-Open→Open transition emits a structured event carrying the target key, the from/to states, the **trip reason** (error-rate / consecutive-failures / latency / forced / structural-degradation), the window statistics that drove it (failure count, total, rate, p95 latency), and a timestamp. Transitions are the highest-signal events the breaker produces — they are the record of the fleet's reliability posture changing.
- **Expose current state for every target as a live gauge.** A **breaker-state dashboard** shows, at a glance, the current state of every target (a grid of provider+model tiles, colored by state), so an operator can see the fleet's provider health in one view. This is the "shared baseline" whose absence caused **Scenario F** in [01-problem-statement](01-problem-statement.md) — the whole point is that provider degradation is visible in aggregate here, where no single application team could see it.
- **Track time-in-open and trip frequency per target.** How long each target has been Open (a target Open for hours is a different problem than one flapping every minute), and how often it has tripped over a period. Time-in-open feeds both alerting and capacity planning (a provider that is Open 5% of the time is one you cannot depend on).
- **Record trip reasons and counters** so post-incident analysis can answer *why* a breaker tripped — was it errors, latency, or a forced trip — without reconstructing it from raw request logs.
- **Alert on opens.** An open breaker on a primary target is an operational event: it means the fleet is running on failover capacity and has lost redundancy. Alerts fire on: any primary-target open; a target Open longer than a threshold (stuck-open, possibly a provider that will not recover); flapping (N transitions in a window); and **all-candidates-open for any request class** (the [§9](#9-fallback-when-a-provider-is-open) total-outage condition), which is a page-immediately event. Alert thresholds are policy, tuned to avoid alert fatigue while never missing a redundancy loss.

Because breaker state is high-cardinality (per provider+model+region+account) and changes on the fleet's timescale, it is emitted through the same high-cardinality telemetry pipeline as the rest of the gateway ([13-observability](13-observability.md)) rather than a bespoke channel.

---

## 11. Design Tradeoffs and Alternatives

The significant decisions in this document, each with its live alternative, are recorded in `decisions/` and summarized here so the tradeoffs are visible in one place.

- **Local vs shared circuit state (decided: hybrid — [§5](#5-distributed-circuit-state)).** Pure local is fast and dependency-free but wastes N× learning and herds probes; pure shared is consistent but puts an external dependency and a round-trip on the request path. The hybrid — local decisions, shared health signal, shared probe token, graceful degradation to local — buys fleet-convergence and bounded probing without a hard request-path dependency, at the cost of a bounded eventual-consistency window. **Given up:** strict consistency; there is a brief window where instances disagree. This is the same availability-vs-consistency trade the rate limiter makes ([09-rate-limiter](09-rate-limiter.md)) and it is made the same way for the same reasons.

- **Error-rate vs latency-based tripping (decided: both, error-rate primary — [§3.3](#33-the-hard-cases-slow-and-degraded-not-erroring), [§6.1](#61-error-rate-window-vs-consecutive-failures)).** Error-rate-only is simple and low-false-positive but blind to the slow-but-not-erroring provider that is operationally down. Adding latency tripping catches that class but risks false trips on a provider that is merely slow-not-dead. We include latency tripping, gated by quantile + volume and off-by-default except for latency-sensitive classes. **Given up:** some simplicity and a slightly higher false-positive surface, in exchange for catching a failure mode (Scenario F) that error-rate alone misses entirely.

- **Static-threshold vs adaptive / outlier-detection breakers (decided: static thresholds now, adaptive as a considered future — recorded in `decisions/`).** A static-threshold breaker (this document) uses configured, hot-reloadable numbers. An **adaptive** breaker learns a per-target baseline and trips on deviation from *that target's own normal* rather than a fixed threshold — closer to how load balancers do **outlier detection** (eject a host whose error/latency deviates from the pool). Adaptive is more precise (a target's own baseline is a better reference than a global constant) and needs less per-target hand-tuning, but it is harder to reason about, harder to explain during an incident ("why did it trip?" has a statistical rather than a threshold answer), and can be gamed by a slow baseline drift that never crosses a relative threshold. We ship **static thresholds first** — explainable, predictable, tunable — and hold adaptive/outlier-detection as an evolution once we have enough production baseline data to trust a learned model. **Given up:** precision and reduced tuning burden now, in exchange for an explainable breaker that on-call can reason about under pressure — the right trade for a load-bearing reliability component in its first production life.

- **Per-provider vs per-provider-model granularity (decided: provider+model, hierarchical roll-up available — [§4](#4-granularity-what-a-breaker-guards)).** Coarser is cheaper and learns correlated outages once; finer is surgical and does not shed healthy capacity for a single degraded model. We take provider+model as the floor and add a provider-level roll-up for correlated outages. **Given up:** the simplicity and lower cardinality of one-breaker-per-provider.

Each decision follows the same shape: the gateway's job is to squeeze reliability out of an unreliable provider fleet, and every trade above is resolved in favor of *not shedding healthy capacity* and *not becoming a new failure mode itself*, accepting bounded imprecision and bounded inconsistency as the price.

---

## 12. Summary

The circuit breaker is the reliability layer's stateful health model of every provider dependency. It runs the classic Closed/Open/Half-Open machine per **provider+model** target, trips on the **normalized** provider-health signals from [06-provider-abstraction](06-provider-abstraction.md) — 5xx, timeouts, unreachable, cheap structural degradation, and (opt-in, quantile-gated) elevated latency — while deliberately *not* counting the caller's own faults (400s, auth, content-filtered) and pushing slow statistical quality-degradation detection out of band into [13-observability](13-observability.md). It holds state as a **hybrid** of fast local decisions and a shared fleet-wide health signal, so the fleet converges in seconds and probes are globally bounded without putting a hard dependency on the request path. It publishes a per-target health verdict that **routing ([08-routing-engine](08-routing-engine.md))** uses as an eligibility filter and **failover ([11-failover](11-failover.md))** uses to skip dead targets and to close the outcome loop — and when every candidate is open, it makes the "shed load cleanly, return a normalized error" decision cheap and correct. It is, in one line, **the mechanism that turns a provider outage from Scenario A's self-inflicted retry-storm meltdown into an invisible routing decision** — and, when there is nowhere left to route, into an honest, immediate, single error instead of a cascade.

---

*Next: [13-observability](13-observability.md) specifies the telemetry pipeline that renders breaker state, trip reasons, and provider degradation visible in aggregate — including the out-of-band quality-drift detection that forces breaker trips this document defers to it. See also [11-failover](11-failover.md) for the failover sequencing and all-providers-unavailable error contract that consume this breaker's verdict, and [08-routing-engine](08-routing-engine.md) for how the eligibility filter fits into candidate selection. Decisions referenced here are recorded in [decisions/](decisions/). Return to the [README](../README.md).*
