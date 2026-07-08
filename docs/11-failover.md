# 11 — Failover

> **Status:** Design phase. This document specifies the failover semantics of the reliability layer that wraps the provider adapters. It defines *when* the gateway moves a request from one target to another, *when it refuses to*, and *how* it does so without the calling application learning that anything went wrong. The governing constraint is not "have failover" but "have failover that is correct" — bounded, classification-driven, side-effect-aware, and incapable of amplifying the very outage it is reacting to.
>
> **Audience:** Engineers implementing the reliability layer, and reviewers checking that this design discharges README goal **G3** (survive any single provider's failure without the caller being aware) and the challenge in [README §8.4](../README.md#8-the-hard-parts). This document assumes you have read [08-routing-engine](08-routing-engine.md) and [12-circuit-breaker](12-circuit-breaker.md), because failover is meaningless without the candidate list the former produces and the health signal the latter maintains. Where those documents own a concern, this one defers rather than re-specifies.

---

## Table of Contents

1. [Purpose and Scope](#1-purpose-and-scope)
2. [Retry vs. Failover: Two Different Moves](#2-retry-vs-failover-two-different-moves)
3. [Division of Responsibility: Routing, Reliability, Circuit Breaker](#3-division-of-responsibility-routing-reliability-circuit-breaker)
4. [When to Fail Over vs. Not: The Classification Problem](#4-when-to-fail-over-vs-not-the-classification-problem)
5. [Idempotency and Side Effects](#5-idempotency-and-side-effects)
6. [Bounded Failover: The Attempt and Deadline Model](#6-bounded-failover-the-attempt-and-deadline-model)
7. [Retry Storm Prevention](#7-retry-storm-prevention)
8. [Streaming Failover Limits](#8-streaming-failover-limits)
9. [Within-Provider vs. Across-Provider Failover](#9-within-provider-vs-across-provider-failover)
10. [Health and Signal Sources](#10-health-and-signal-sources)
11. [Cost and Correctness Implications](#11-cost-and-correctness-implications)
12. [Observability of Failover](#12-observability-of-failover)
13. [Graceful Ultimate Failure](#13-graceful-ultimate-failure)
14. [Design Tradeoffs and Alternatives](#14-design-tradeoffs-and-alternatives)
15. [Summary](#15-summary)

---

## 1. Purpose and Scope

The routing engine ([08-routing-engine](08-routing-engine.md)) answers the question *which targets could serve this request, and in what preference order?* Its output is an **ordered candidate list** of provider/model targets, each already proven capable (it supports the requested features) and eligible (it is permitted by policy, budget, and residency). Routing stops there. It does not make network calls.

This document specifies the layer that *executes* against that list: the reliability layer wrapping the provider adapters ([06-provider-abstraction](06-provider-abstraction.md)). Its job is to turn an ordered list of candidates and a single canonical request into either one canonical response or one clean, normalized failure — while surviving the failure or degradation of individual candidates along the way.

Failover is the act of abandoning the current candidate and advancing to the next one in the list. The defining requirement, from **G3**, is that this happens **below the seam**: the calling application sent one request and expects one response, and if the gateway had to try three providers to produce that response, that is the gateway's business, not the caller's. The caller learns failover occurred only by *inspecting response metadata it chose to look at* (§12) — never by having to handle it.

**What this document owns:**

- The distinction between retrying a target and failing over to the next (§2).
- The classification rules that decide whether a given failure is even eligible for failover (§4).
- The correctness guarantees around side effects, double-charging, and double-emitting (§5).
- The attempt/deadline budget that bounds the whole operation (§6).
- The coordination with backoff and circuit breaking that prevents retry storms (§7).
- The hard limit streaming places on transparent failover (§8).

**What this document does not own** (and defers):

- *Which* candidates exist and their order — [08-routing-engine](08-routing-engine.md).
- *Whether a provider is currently healthy* — [12-circuit-breaker](12-circuit-breaker.md).
- *The error taxonomy itself* — [05-api-specification](05-api-specification.md) and [06-provider-abstraction](06-provider-abstraction.md). This document *consumes* the normalized taxonomy; it does not define it.
- *Budget reservation mechanics* — [09-rate-limiter](09-rate-limiter.md). This document specifies the reconciliation contract, not the ledger.

---

## 2. Retry vs. Failover: Two Different Moves

These two words are used interchangeably in casual conversation and must not be here, because they have different costs, different correctness properties, and different triggers.

- **Retry** re-attempts the request against the **same target** (same provider, same model, often the same region). It is the correct response to a *transient, target-local* fault: a single dropped connection, one 503 from an otherwise-healthy provider, a momentary timeout. The bet is that the target is fine and this attempt was unlucky.
- **Failover** abandons the current target and advances to the **next candidate** in the routing list. It is the correct response to a fault that is *unlikely to resolve by trying the same target again*: a provider-wide outage, a region down, a persistent circuit-open state, or exhaustion of the retries permitted for the current target.

They compose into a single traversal of the candidate list:

```
canonical request + ordered candidates [C0, C1, C2]
        │
        ▼
   ┌─────────────────────────────────────────────┐
   │  for each candidate Ci (while budget remains)│
   │                                              │
   │   attempt Ci ──► success ──────────────► RETURN response
   │      │                                       │
   │      │ transient, retryable, budget left     │
   │      └──► backoff+jitter ──► RETRY Ci  ───┐  │
   │      │                                    │  │
   │      │◄───────────────────────────────────┘  │
   │      │                                       │
   │      │ non-retryable ──────────────────► RETURN normalized error (no failover)
   │      │                                       │
   │      │ target exhausted / provider-down ─► FAILOVER to C(i+1)
   │      │                                       │
   │   (candidates exhausted) ───────────────► RETURN 503 all-candidates-exhausted
   └─────────────────────────────────────────────┘
```

The crucial asymmetry: **a retry is cheap to reason about but risks hammering a struggling target; a failover is safe for the current target but spends a scarcer resource — the next candidate, which may be more expensive, slower, or the last line of defense.** Neither is free. The policy that decides *retry here vs. fail over vs. give up* is the substance of this document, and it is keyed almost entirely on error classification (§4).

---

## 3. Division of Responsibility: Routing, Reliability, Circuit Breaker

Failover sits at the intersection of three components. If their responsibilities blur, the most common bug is **double-counting attempts** — the circuit breaker records a failure, the retry loop records the same failure, and the attempt budget is consumed twice for one network round-trip, or a provider is tripped open by attempts that were actually the reliability layer's own retries. The boundary must be explicit.

| Component | Owns | Produces / Exposes | Does NOT do |
|---|---|---|---|
| **Routing (08)** | Candidate selection and ordering | Ordered list `[C0, C1, …]` of capable + eligible targets | Make network calls; retry; know live health beyond what it reads to *filter* candidates |
| **Reliability layer (this doc)** | Executing the list: retry, timeout, failover, deadline | One canonical response or one normalized error; attempt metadata | Choose *which* providers are eligible; define the taxonomy; hold the health state |
| **Circuit breaker (12)** | Per-target health state (closed / open / half-open) | A gate: "is this target allowed to be attempted right now?" and it *observes outcomes* to update state | Decide the candidate order; perform the retry itself |

The contract that prevents double-counting:

1. **One network attempt = one outcome report to the circuit breaker.** The reliability layer reports the *result of each individual attempt* (success / failure + classification) to the breaker exactly once. Retries are multiple attempts and therefore multiple reports — which is correct, because three failed retries against a target *are* three pieces of evidence that the target is unhealthy.
2. **The attempt budget (§6) is the reliability layer's counter, not the breaker's.** The breaker counts outcomes over a rolling window to decide health; the reliability layer counts attempts *within one request* to decide when to stop. They count different things over different scopes and must not be conflated.
3. **The breaker gates, it does not route.** Before attempting `Ci`, the reliability layer asks the breaker "is `Ci` closed?" If open, the reliability layer treats `Ci` as unavailable *without making a network call* and fails over immediately to `C(i+1)`. This is a failover that costs zero tokens and zero latency against the down provider — the highest-value kind. The breaker never re-orders the list; it only removes candidates from consideration.
4. **Routing already consulted health to build the list, but the list can go stale mid-request.** Routing filters on health at selection time; the breaker is checked again at attempt time because a provider can trip open in the milliseconds between selection and execution. The two checks are not redundant — they are at different points on the timeline.

```
        ┌──────────┐   ordered list    ┌──────────────────┐
        │ Routing  │ ────────────────► │  Reliability     │
        │  (08)    │   [C0,C1,C2]      │  layer (11)      │
        └──────────┘                   └───────┬──────────┘
             ▲                                 │ "is Ci allowed?"          each attempt's
             │ reads health to filter          ▼                          outcome, once
             │                          ┌──────────────────┐  ◄──────────────────────┐
             └──────────────────────────│ Circuit breaker  │                         │
                                        │      (12)        │ ────────────────────────┘
                                        └──────────────────┘   gate: closed/open/half-open
```

---

## 4. When to Fail Over vs. Not: The Classification Problem

This is the crux, and it is the concern README §8.9 calls out directly: **failover is only correct if the gateway can distinguish "the provider is down" from "this prompt is malformed."** Failing over on the wrong signal is not a harmless retry — it is actively harmful:

- Failing over a **malformed request** (400) tries the identical bad request against a fresh provider, which returns the identical 400 after you have paid the round-trip latency and possibly the input tokens. You wasted money and time to reproduce the same error the caller was always going to get.
- Failing over a **content-filter rejection** may return a *different* answer from a more permissive provider — which is a policy and safety hole, not a feature. A refusal is a decision, not a failure.
- *Not* failing over a genuine **provider outage** produces exactly the user-facing outage G3 exists to prevent.

So the reliability layer must never inspect raw provider error strings to make this decision. It acts on the **normalized error taxonomy** produced by the provider adapters ([06-provider-abstraction](06-provider-abstraction.md)) and defined in [05-api-specification](05-api-specification.md). Normalization is what makes a rule like "a 429 means back off" expressible once, instead of once per provider's idiosyncratic error shape. **Classification is upstream of failover; the quality of failover is capped by the quality of classification.**

### 4.1 The decision table

Keyed on normalized error class. "Same target?" = is a retry against the current candidate appropriate. "Fail over?" = is advancing to the next candidate appropriate.

| Normalized class | Examples | Retry same target? | Fail over to next? | Rationale |
|---|---|---|---|---|
| **Transient-server** | 500, 502, 503, upstream connection reset | Yes, bounded + backoff | Yes, after target's retries exhausted | Likely to self-heal; the canonical retry/failover case |
| **Timeout** | per-attempt deadline exceeded, no response | Yes, bounded (see §5 caution) | Yes | Could be transient load; but retry only if request is safe to duplicate |
| **Provider-unavailable** | circuit open, DNS failure, TLS failure, connection refused | **No** (target is known-bad) | **Yes, immediately** | No point retrying a target that cannot be reached; advance now |
| **Rate-limited** | 429, quota exceeded, TPM/RPM limit | No (same target still limited) | **Maybe** — fail over to a *different provider* if one is eligible; else honor `Retry-After` and back off | See §4.2 — this is the nuanced case |
| **Budget-exceeded** (gateway-side) | rate limiter denies: team/tenant budget spent | No | **Maybe** — only to a *cheaper* eligible candidate; else fail fast | Failing over to a pricier provider makes the budget problem worse |
| **Invalid-request** | 400, malformed params, context-length exceeded, unsupported feature | **No** | **No** | Deterministic; every candidate returns the same error. Return it immediately |
| **Content-filtered** | safety refusal, moderation block | **No** | **No** | A policy decision, not a failure. Failing over is safety-shopping |
| **Authentication** | 401, 403, invalid/expired key | **No** | **No** for the same *reason*; a *different provider's* key may work, but auth failure is a gateway config defect, not a per-request condition — surface it, alert, do not silently mask | Retrying can lock the account; masking hides a real operational bug |
| **Not-found / model-retired** | 404 model no longer served | No | **Yes** — the model is gone; the next candidate is the correct move | Permanent for this target, transient for the request |

### 4.2 The rate-limit and budget nuance

A 429 is the one class where "retry," "fail over," and "back off" all have a legitimate claim, and the right answer depends on *whose* limit was hit:

- **The provider's limit** (their 429): the current target is saturated but a *different* provider is not. If the candidate list has another eligible target, failing over is the right move and is fast. If it does not, the only correct action is to honor the provider's `Retry-After` (normalized into the taxonomy) and back off — retrying the same saturated target sooner just deepens the saturation.
- **The gateway's own budget limit** (the rate limiter, [09-rate-limiter](09-rate-limiter.md), denies before the call): failing over to a *more expensive* provider is precisely wrong — it converts a budget-protection event into a budget *overrun*. Failover here is permitted only to an eligible candidate that is *cheaper or equal*, which the routing list ordering may or may not offer. If no such candidate exists, the request fails fast with a budget error. This is the one place failover must consult cost, and it is why the candidate list carries price metadata (§11).

The general principle: **failover is a reaction to a target being unable to serve the request, not to the request being unservable.** If the request itself is the problem (invalid, filtered, over-budget for every candidate), no amount of failover helps, and attempting it burns money to rediscover a foregone conclusion.

---

## 5. Idempotency and Side Effects

The reassuring fact: an LLM chat/completion call is, to the provider, essentially **side-effect-free**. There is no row inserted, no charge captured, no email sent. Re-issuing the same completion request produces (at most) another sampled generation — it does not corrupt provider-side state. This is what makes retry and failover *possible at all* for this workload; it is a materially easier problem than failover over a payments API, and the design should be honest that it is trading on that.

But "side-effect-free to the provider" is not "side-effect-free to the gateway." The gateway holds state that a naive retry corrupts:

1. **Budget double-spend.** The rate limiter *estimates and reserves* budget before a call and *reconciles* against actual token usage after ([09-rate-limiter](09-rate-limiter.md)). If attempt A reserves budget, fails, and attempt B (a retry or failover) reserves again, the request has now held two reservations for one logical request. Without reconciliation, a request that fails over across three candidates triple-counts against the tenant's budget and can spuriously trip a budget limit mid-failover — the failover mechanism defeating itself.
2. **Double-emit to the caller.** In streaming (§8), or in any path that has begun writing a response, a retry that emits a second copy of overlapping content corrupts the output. Correctness requires that at most one attempt is ever allowed to reach the caller's response body.
3. **Double-count in cost metering.** Every attempt that reached the provider may have consumed input tokens even if it failed late. Cost metering ([15-cost-tracking](15-cost-tracking.md)) must attribute *all* attempts' real token spend (§11) while the *billable-to-caller* semantics count one logical request.

### 5.1 Idempotency keys

The request carries (or the gateway synthesizes) an **idempotency key** as specified in [05-api-specification](05-api-specification.md). Its roles in failover:

- It ties all attempts of one logical request together so that budget reservations, cost records, and cache writes are **reconciled against one key**, not one-per-attempt. Reservation is `reserve(key, estimate)`; on any terminal outcome the layer issues exactly one `reconcile(key, actual)` that releases the over-reserved remainder. A failover releases the failed attempt's reservation before the next attempt reserves, so at most one live reservation exists per key at a time.
- It makes a *client-initiated* retry (the caller re-sends after a network blip on *their* side) safe: the gateway can recognize the key and avoid re-executing a request that already succeeded, returning the recorded outcome instead. This closes the outer loop of the idempotency story — the caller's retries and the gateway's failovers share one key space.

### 5.2 The timeout-retry hazard

The one genuine side-effect risk within a provider call is the **ambiguous timeout**: the per-attempt deadline fires, but the provider was actually still generating and would have completed. Retrying now means two generations are in flight for one request. To the provider this is merely wasteful (double token cost); it does not corrupt state. But it is real money, and it is why:

- Timeout-triggered retries are **counted and bounded** like any other attempt (§6), never unbounded.
- A timeout that fired *late* (after substantial elapsed time) is weaker evidence that a retry will be faster than a timeout that fired because the connection never established. The policy may prefer to **fail over to a different target** rather than retry the same one on a late timeout — a fresh target is more likely to beat the deadline than the one that just missed it.

---

## 6. Bounded Failover: The Attempt and Deadline Model

Unbounded fallback is the failure mode that turns a reliability feature into a liability. If the gateway will try candidate after candidate, each with its own retries, until something works or the list ends, then a broad degradation makes *every* request walk the *entire* list — multiplying latency by the list length and cost by the number of attempts, precisely when the system is least healthy. The gateway must fail over **within a budget**, and the budget is three independent limits that all apply simultaneously.

```
                    ┌────────────────────  overall request deadline (wall clock)  ───────────────────┐
                    │                                                                                │
   ┌── attempt C0 ──┤   ┌── retry C0 ──┐        ┌── attempt C1 ──┐                                    │
   │  per-attempt   │   │ per-attempt  │        │  per-attempt   │                                    │
   │  timeout       │   │ timeout      │ backoff│  timeout       │  ... until whichever comes first:  │
   └────────────────┘   └──────────────┘  +jitter└───────────────┘   • success                       │
                    │                                                 • attempt budget exhausted      │
                    │                                                 • deadline exceeded             │
                    └────────────────────────────────────────────────────────────────────────────────┘
```

### 6.1 The three limits

1. **Per-attempt timeout.** Each individual network attempt has its own timeout, drawn from the workload's timeout tier (interactive vs. batch — see [01-problem-statement §4.2](01-problem-statement.md)). This bounds how long a single hung target can stall the request before the layer gives up on *that attempt*.
2. **Total attempt budget.** A hard cap on the *total number of provider attempts* for the whole request, summed across retries and failovers. E.g. "at most 4 attempts total" means the layer might do 2 retries on `C0` then 2 attempts across `C1`/`C2`, but it will never make a fifth network call regardless of how many candidates remain. This is the single most important number for cost containment: it caps the cost multiplier of one request at a small constant.
3. **Overall request deadline.** A wall-clock deadline for producing *some* answer to the caller, derived from the workload tier and any caller-supplied deadline. Every attempt is issued only if there is enough remaining deadline for it to plausibly complete; the layer does not start an attempt it knows cannot finish in time. This bounds tail latency even when the attempt budget is not yet exhausted.

**All three bind at once, and the tightest wins.** A request can end because it succeeded, because it ran out of attempts, or because it ran out of time — whichever comes first. The deadline in particular protects against the pathology where each attempt is individually within its per-attempt timeout but the *sum* of attempts + backoff blows past any latency the caller can tolerate.

### 6.2 Why unbounded is dangerous — stated plainly

- **Latency blowup.** A 5-candidate list with 2 retries each and a 10s per-attempt timeout is a *150-second* worst case. No interactive caller survives that; they would have been better served by a fast, clean failure at 10 seconds.
- **Cost multiplication.** Every attempt that reached a provider may bill input tokens. Unbounded failover multiplies the cost of the *hardest* requests (the ones failing everywhere) without bound — exactly the requests least likely to ever succeed.
- **Load amplification.** Walking the whole list on every request during a broad event turns one struggling provider's problem into load against *all* providers. Boundedness is not just about protecting the caller; it protects the provider fleet (§7).

The defaults are workload-tiered and configuration-driven, not hard-coded: an interactive coding assistant wants a small attempt budget and a tight deadline (fail fast, the user is waiting); a batch content pipeline can tolerate a larger budget and a long deadline (cost of failure is a delayed row, not a stalled user). See the routing engine's workload policy in [08-routing-engine](08-routing-engine.md).

---

## 7. Retry Storm Prevention

This is Scenario A from [01-problem-statement §5](01-problem-statement.md), and preventing it is a primary justification for centralizing this logic at all. The mechanism of a retry storm:

> A provider has a 90-second elevated-error blip that would self-heal. Every client, independently, retries every failure several times with no backoff and no coordination. Provider-bound traffic instantly multiplies at the exact moment the provider is least able to absorb it. The blip becomes a multi-minute outage, most of it self-inflicted.

The gateway prevents this with three coordinated mechanisms — and the word *coordinated* is the whole point. In per-team glue code these mechanisms either do not exist or exist in incompatible, uncoordinated forms that sum to a denial-of-service. Centralization makes them one policy.

### 7.1 Bounded retries (§6)

The attempt budget caps the multiplier per request at a small constant. No request can, by itself, generate an unbounded burst. This is necessary but not sufficient — a constant multiplier across a spike in requests is still amplification.

### 7.2 Exponential backoff with jitter

Retries are spaced by exponentially increasing delays, and — critically — **randomized jitter** is added to each delay. Backoff alone is not enough: if every client backs off by the same deterministic schedule, they retry *in synchronized waves*, and the provider sees the same thundering herd, merely time-shifted. Jitter de-correlates the retries so that load spreads smoothly instead of arriving in spikes.

```
No backoff:        │██████│██████│██████│      synchronized herd, every interval
Backoff, no jitter:│█│  █  │    █    │         herd, spaced but still synchronized
Backoff + jitter:  │ █ █  █ █   █  █ █          de-correlated, smooth
                   └──────────── time ──────────►
```

### 7.3 Circuit-breaker gating

This is the mechanism naive glue code lacks entirely, and it is what makes retries *stop* during a real outage. The circuit breaker ([12-circuit-breaker](12-circuit-breaker.md)) tracks each target's recent failure rate. Once a target crosses the threshold, the breaker **opens**, and the reliability layer stops attempting that target *without making a network call* — it fails over immediately (§3, contract 3). During the 90-second blip, the breaker opens early and converts what would have been a storm of retries against the struggling provider into *zero* new provider-bound retry traffic, giving the provider room to recover. Half-open probing then lets a trickle of traffic test recovery before fully reopening the gate.

### 7.4 Why centralization is the actual fix

The three mechanisms above can, in principle, be implemented in a per-team library. But the storm is an *aggregate* phenomenon — it is the *sum* of every team's behavior — and only a component that sees the aggregate can govern it:

- The circuit breaker's failure-rate signal is meaningful only when it aggregates across all callers of a provider. A per-process breaker in ten services has ten separate, noisy, low-sample views and trips late and inconsistently. A shared breaker sees the whole picture and trips decisively.
- The attempt budget and backoff policy are *one number set once* at the gateway, not ten teams' ten different intuitions. Scenario A happened because three teams each chose "5 retries, no backoff" independently. The gateway makes that choice impossible to make wrong per-team, because teams do not make it.

This is the leverage argument from [01-problem-statement §8](01-problem-statement.md) applied to reliability: **the gateway does not just have a good retry policy; it makes it structurally impossible for uncoordinated retry policies to sum into an outage, because there is only one policy.**

---

## 8. Streaming Failover Limits

This is the hard, honest constraint, and the design states it plainly rather than pretending transparency is always achievable. It is the direct consequence of the streaming model in [10-streaming](10-streaming.md): a streamed response delivers tokens to the client *incrementally, irreversibly*. Once a byte has left the gateway toward the client, it cannot be recalled.

The governing rule is **first-byte**:

```
   request ──► attempt C0 ──────────────────────────────────────────────►
                    │
        ┌───────────┴────────────┐
        │ BEFORE first byte      │  transparent failover is SAFE.
        │ delivered to client    │  No tokens emitted yet → abandon C0,
        │                        │  try C1, client never knew.
        └────────────────────────┘
        ┌────────────────────────┐
        │ AFTER first byte        │  transparent failover is IMPOSSIBLE.
        │ delivered to client     │  Tokens already delivered. A second
        │                         │  attempt would duplicate or diverge.
        └────────────────────────┘  → FAIL the stream with a clear,
                                       normalized error.
```

### 8.1 Before first byte: full failover

Up to the moment the first token is flushed to the client, a streaming request is failover-equivalent to a non-streaming one. If `C0`'s stream errors during its opening (connection dies, provider 503s before emitting, per-attempt timeout with no tokens yet), the reliability layer abandons `C0` and tries `C1` under the normal rules of §4–§6. The client sees nothing but a slightly later first token. This is the common case for the failures failover most needs to survive — provider-down and connection-level faults manifest early, before generation begins.

### 8.2 After first byte: fail the stream

Once tokens have been delivered, transparent failover is off the table, and the design does not attempt to fake it:

- **You cannot silently retry.** A second attempt generates a *fresh* completion. Splicing it onto the already-delivered prefix yields incoherent output (the new generation does not continue the old one); starting it over duplicates the prefix the client already has. Both are worse than a clean failure.
- **So the stream fails, clearly.** The reliability layer terminates the stream with a **normalized, in-band error event** (defined in [10-streaming](10-streaming.md) and [05-api-specification](05-api-specification.md)) that tells the client "this stream failed after partial delivery." The client — which is the only party that knows whether a partial answer is usable or must be discarded — decides what to do. The gateway does not pretend the partial answer is complete, and it does not silently swap in a different answer.

This is a real limitation of transparent failover, and it is honest to name it as one: **G3's "the caller never knows" holds fully for non-streaming and for pre-first-byte streaming, and holds only partially once a stream has begun emitting.** The mitigation is not a cleverer failover; it is that the *first byte* is where most failover-worthy faults surface, so the window in which failover is impossible is also the window in which it is least often needed. Buffering the first N tokens to widen the transparent window is a possible refinement (§14) that trades latency for a slightly larger failover window — a tradeoff, not a free win.

---

## 9. Within-Provider vs. Across-Provider Failover

Not all failovers are the same distance. Advancing to the next candidate can mean staying within the same provider or leaving it entirely, and the circuit-breaker state (§10) is what informs which is appropriate.

- **Retry / within-provider (same provider, possibly different region or endpoint).** Correct for a *transient, localized* fault — a single dropped connection, one 503, a momentary timeout — where the evidence points to bad luck on this attempt, not a systemic problem. The breaker for this target is still **closed**; the failure count has not crossed the threshold. Staying here is cheapest (same pricing, same capability profile, no re-normalization surprises) and is the default first move.
- **Region failover for a single provider.** Many providers expose multiple regions/endpoints. A region-specific outage (README §8.9) is a real and common failure shape: one region degrades while others are healthy. If the routing list includes multiple regional endpoints of the same provider as distinct candidates, the reliability layer can fail over *within the provider, across regions* before leaving the provider at all — preserving pricing and capability while escaping a localized outage. This is the intermediate move between retry and full cross-provider failover.
- **Across-provider failover (different provider entirely).** Correct for a *provider-level* problem — the breaker for the current provider is **open** or its whole regional set is failing. This is the move G3 is fundamentally about: surviving the loss of an entire provider. It is also the most consequential, because the next provider may differ in price, latency, and — the thing that must never be violated — **capability** (§11). Routing guarantees every candidate is capable; the reliability layer must not undermine that by improvising a target outside the list.

The circuit breaker chooses the *shape*: a closed breaker with a stray error → retry within provider; an open breaker → skip the provider's remaining candidates and jump to the next provider. The reliability layer does not re-derive this; it reads breaker state per candidate and lets the routing order plus breaker gating produce the right sequence.

```
   fault on C0 (provider P, region R1)
        │
        ├─ breaker(P) closed, transient class ──► retry C0            (within-provider)
        │
        ├─ breaker(P/R1) open, breaker(P/R2) closed ──► try C1=P/R2   (region failover)
        │
        └─ breaker(P) open (all regions) ──► skip to C_k = provider Q (across-provider)
```

---

## 10. Health and Signal Sources

Failover decisions are only as good as the signals feeding them, and stale signals cause both failure modes: acting on old "healthy" data means failing *into* a down provider; acting on old "unhealthy" data means avoiding a provider that has already recovered. Three signal sources feed the decision, each with a different freshness requirement.

| Signal | Source | Used for | Freshness needed |
|---|---|---|---|
| **Circuit-breaker state** (closed/open/half-open) | [12-circuit-breaker](12-circuit-breaker.md), aggregated across the fleet | Gating: skip a target without a network call | Near-real-time — this is the primary fast signal; it must reflect the last few seconds |
| **Recent error rate** per target | Breaker's rolling window / observability ([13-observability](13-observability.md)) | Feeding the breaker; secondary hints for ordering | Seconds-scale rolling window |
| **Recent latency** (p50/p95/p99) per target | Observability ([13-observability](13-observability.md)) | Detecting *silent degradation* — elevated latency without errors (Scenario F) — that never trips an error-based breaker | Seconds-to-minutes; slower-moving but must catch trends |

Two points the design commits to:

1. **The circuit breaker is the authoritative fast signal; the reliability layer does not maintain its own parallel health view.** Duplicating health state here would reintroduce exactly the double-counting §3 forbids. The reliability layer *reads* breaker state and *reports* attempt outcomes to it; it does not decide health.
2. **Latency-without-errors is a distinct failure class that pure error-rate breakers miss.** A provider quietly getting slower or truncating responses (README §8.9, Scenario F) produces no errors, so an error-only breaker stays closed and failover never triggers. The design feeds a *latency* signal into the health picture so that a target that is technically "up" but has blown past its latency tier can be treated as failover-worthy. This is why latency is a first-class signal here and not just a dashboard metric.

Freshness is bounded by the same tension as all shared state ([01-problem-statement §11](01-problem-statement.md)): perfectly consistent global health is slow; eventually-consistent health can briefly mis-gate. The design accepts brief inconsistency (a request or two failing into a just-tripped provider before the breaker state propagates) as the price of a fast, low-overhead path, and relies on the attempt budget to bound the damage of any single mis-gate.

---

## 11. Cost and Correctness Implications

Every failover attempt is a potential bill. This section states the two invariants that keep failover from being a cost or correctness hole.

### 11.1 Cost: every attempt may spend, so bound and attribute it

- **Attempts cost tokens even when they fail.** A provider that accepts the request, consumes input tokens, then fails late has still billed you. Failover therefore has a real, compounding cost, which is the deeper reason for the bounded attempt budget (§6) — it caps not just latency but the cost multiplier of a single request.
- **Every attempt's real spend is metered.** Cost tracking ([15-cost-tracking](15-cost-tracking.md)) records the actual tokens consumed by *each* attempt, attributed to the tenant, so a request that failed over across three providers has its full true cost captured — not just the successful attempt's. Hiding failover cost would recreate the un-attributable-spend problem the gateway exists to kill.
- **Budget reconciliation, not double-reservation.** As in §5, the rate limiter reserves against the idempotency key and reconciles once, so failover spends the budget it actually consumed, not a multiple of it.

### 11.2 Correctness: never fail over to an incapable target

This is the invariant that makes failover *safe*: **a failed-over response must still satisfy the original request's capability requirements.** If the request needs tool-calling, a 128k context window, JSON-mode, or vision, then every failover target must also provide those. Falling back to a cheaper-but-incapable model to "at least return something" returns a *wrong* something — a truncated context, an ignored tool spec, a model that cannot see the image.

The design guarantees this by construction, not by checking at failover time: **the routing engine already filtered the candidate list to capable + eligible targets** ([08-routing-engine](08-routing-engine.md), [06-provider-abstraction](06-provider-abstraction.md)). The reliability layer's contribution to correctness is *discipline*: it only ever fails over to a candidate **on the list**. It never improvises a target, never "degrades gracefully" to a model routing excluded, and never reorders around a capability constraint. If the list is exhausted, the answer is a clean failure (§13) — not an incapable success, which for infrastructure is the worse outcome (README design principle: *correctness outranks cleverness*). The one place cost enters the failover decision is the budget-exceeded case (§4.2), and even there the constraint is "cheaper *and still on the capable list*," never "cheaper at the expense of capability."

---

## 12. Observability of Failover

Failover is invisible to the caller by design (G3), which makes it *dangerous to operate* unless it is highly visible to the operator. On-call cannot reason about "we're failing over a lot to the expensive backup" if failover leaves no trace. The design surfaces failover on two channels.

### 12.1 Response metadata (opt-in, for the caller who looks)

Per [05-api-specification](05-api-specification.md), the canonical response carries structured metadata the caller *may* inspect but never *must* handle. For a request that failed over, this records: which provider/model ultimately served it, how many attempts were made, and — enough for debugging without leaking provider internals — the normalized class of each failed attempt. A caller that ignores this metadata is unaffected (G3 holds); a caller debugging latency or cost can see that its "slow request" actually failed over twice.

### 12.2 Telemetry (always, for the operator)

Per [13-observability](13-observability.md), every attempt emits high-cardinality telemetry so on-call can answer the questions that matter during an incident:

- **Which providers were tried, in what order, for this request.**
- **Why each attempt failed** — the normalized class (§4), not a raw provider string.
- **The final outcome** — success on candidate N, or exhaustion.
- **Attempt count and elapsed time against the deadline** — to see when requests are burning the budget.

Aggregated, this telemetry answers the operational questions failover exists to make answerable: *Is failover volume rising (a provider is degrading)? Are we leaning on the expensive backup (a cost alert)? Is a particular error class spiking (a classification or provider problem)?* Failover that could not be observed would be failover you could not trust, because you would not know when it was silently papering over a worsening outage until the backup also failed.

---

## 13. Graceful Ultimate Failure

When the attempt budget is spent, the deadline is hit, or every candidate is exhausted, the request has genuinely failed, and the design's obligation shifts to failing *well*.

The rule: **return one clean, normalized error — never a leaked provider error.** A caller must not receive OpenAI's error JSON on one request and Anthropic's on another for the same logical failure; that would leak the vendor upward and defeat the canonical contract that is the spine of the whole system ([README §3](../README.md)). The ultimate failure is expressed in the canonical error taxonomy ([05-api-specification](05-api-specification.md)), for example a normalized `503 all_candidates_exhausted` (or the most informative normalized class among the attempts — e.g. if every candidate rate-limited, surface a normalized rate-limit/`retry-after`, which is more actionable than a generic 503).

The clean failure also carries, in metadata (§12.1), the trail of what was tried — so the caller (or on-call reading the caller's logs) gets an actionable summary rather than a bare 503. Two properties this preserves:

- **Determinism of contract.** The same logical failure yields the same normalized error regardless of which providers happened to be in the list. Callers can write error handling once.
- **No provider leakage.** The vendor whose outage caused the failure is named only in operator telemetry and opt-in metadata, never forced into the caller's error path.

A clean, informative failure is a first-class outcome, not an afterthought. The gateway's job was never to guarantee success — no infrastructure can — but to guarantee that failure, when it comes, is bounded, normalized, attributable, and legible.

---

## 14. Design Tradeoffs and Alternatives

Recorded here in summary; the detailed decision records live in [decisions/](decisions/).

### 14.1 Sequential failover vs. hedged (parallel) requests

The design specifies **sequential** failover: try `C0`, and only on its failure try `C1`. The alternative is **hedging** — fire `C0` and `C1` in parallel (or fire `C1` if `C0` has not responded within a latency threshold) and take the first to answer.

- **Hedging buys latency**: the slow tail of `C0` is hidden behind `C1`'s response. For a latency-critical interactive workload, this can meaningfully cut p99.
- **Hedging costs money**: you pay for *two* generations to use one. At scale that is a large, deliberate cost increase, and it *adds* load to the provider fleet — the opposite of what you want during the degradations failover exists for.
- **Decision:** sequential is the default because *correctness and cost outrank latency* for the general case, and hedging's load amplification is dangerous during exactly the provider-stress events failover targets. Hedging is available as an **opt-in, per-workload policy** for latency-critical tiers that explicitly accept the cost — never a global default. It is a scalpel, not the standard tool.

### 14.2 Aggressive vs. conservative failover

- **Aggressive** (fail over early, on the first sign of trouble, small retry budget on the current target): minimizes time stuck on a degrading target, maximizes availability — at the cost of leaning on backup providers sooner (more expensive-backup spend) and being more prone to failing over on what was actually a recoverable transient blip.
- **Conservative** (retry the current target more before advancing): keeps traffic on the preferred (usually cheaper/primary) target longer and avoids premature failover, at the cost of higher latency on genuinely-down targets and a slower reaction to real outages.
- **Decision:** the posture is **workload-tiered configuration, not a global constant** — the same tension as timeouts and attempt budgets (§6). Interactive tiers lean aggressive (the user is waiting; fail fast and fail over); batch tiers lean conservative (cost matters more than latency; exhaust the cheap target first). This is deliberately a policy input to the reliability layer, resolved by [08-routing-engine](08-routing-engine.md)'s workload policy, not a hard-coded behavior.

### 14.3 Buffering the first tokens to widen the streaming failover window

Discussed in §8: briefly buffering the first N streamed tokens before flushing to the client widens the window in which transparent failover is still possible, at the cost of adding latency to the first byte. **Decision:** not a default — it taxes the exact metric (time-to-first-token) that streaming callers care most about, to enlarge a window that faults rarely fall into (most failover-worthy faults surface pre-first-byte anyway). Available as an opt-in for workloads that value failover transparency over first-token latency.

The through-line of all three: **failover is a set of tradeoffs between availability, latency, and cost, and the design refuses to pick one global point on that surface.** It exposes the tradeoff as policy, defaults to the conservative-correct choice, and makes the aggressive/latency-optimized choices explicit opt-ins that name the cost they accept.

---

## 15. Summary

Failover is the reliability layer's execution of the routing engine's ordered candidate list, performed below the seam so the caller never has to know it happened (G3). Its correctness rests on a small set of commitments this document makes concrete:

- **Retry** (same target, transient fault) and **failover** (next candidate, target-level fault) are distinct moves with distinct costs, composed into one bounded traversal of the candidate list.
- The decision to fail over is **keyed on the normalized error taxonomy**, not raw provider errors: transient and provider-unavailable classes fail over; invalid-request, content-filtered, and auth classes do **not**, because failing them over only pays to reproduce the same result; rate-limit and budget classes are the nuanced middle, resolved by *whose* limit was hit and at what cost.
- LLM calls are side-effect-free to the *provider*, but the gateway must still prevent budget double-spend, double-emit, and double-metering via **idempotency keys** and reserve/reconcile against the rate limiter.
- Failover is **bounded** by three simultaneous limits — per-attempt timeout, total attempt budget, overall deadline — because unbounded fallback multiplies latency and cost precisely when the system is least healthy.
- **Retry storms** (Scenario A) are prevented by bounded retries + backoff-with-jitter + circuit-breaker gating, and are prevented *structurally* by centralization, because only one coordinated policy exists instead of every team's incompatible one.
- **Streaming** caps transparency honestly: full failover before the first byte, a clean failed stream after it.
- Failover never crosses the **capability floor** (never fall back to an incapable model) and, when all candidates are exhausted, returns **one clean normalized error**, never a leaked provider error.
- All of it is **observable** — attempts, classes, and outcomes in telemetry and opt-in metadata — because failover invisible to the caller must be highly visible to the operator.

The design's posture throughout: correctness outranks cleverness, the conservative choice is the default, and every aggressive or latency-optimized alternative (hedging, aggressive failover, first-token buffering) is an explicit, cost-naming, per-workload opt-in rather than a global default.

---

*Next: [12-circuit-breaker](12-circuit-breaker.md) specifies the per-provider health state machine that gates the attempts this document executes, and [10-streaming](10-streaming.md) details the streaming path whose first-byte boundary defines the hard limit of transparent failover. Decisions referenced here — sequential vs. hedged, aggressive vs. conservative posture — are recorded in [decisions/](decisions/).*
