# 09 — Rate Limiter & Budgets

> **Status:** Design phase. This document specifies the rate-limiting and budget-enforcement stage of the LLM Inference Gateway. It is a component design that inherits its problem framing from [01-problem-statement](01-problem-statement.md) (specifically Scenario B), its pipeline position from [03-high-level-architecture](03-high-level-architecture.md), and its state model from [04-system-design](04-system-design.md). Where this document proposes a mechanism, it also states what that mechanism gives up. If a claim here is not traceable to a named failure or a named tradeoff, treat it as scope drift.
>
> **Audience:** Engineers implementing the limiter, reviewers judging whether its consistency posture is defensible, and operators who will run it on the hot path. This document assumes you have built or debugged a distributed rate limiter before and know that the interesting part is never the algorithm — it is the shared state underneath it.

---

## Table of Contents

1. [Purpose: Why Request-Count Limiting Is the Wrong Meter](#1-purpose-why-request-count-limiting-is-the-wrong-meter)
2. [What Is Limited: Dimensions and Subjects](#2-what-is-limited-dimensions-and-subjects)
3. [The Estimate-vs-Actual Problem](#3-the-estimate-vs-actual-problem)
4. [Algorithms: Buckets, Windows, and What Each Costs](#4-algorithms-buckets-windows-and-what-each-costs)
5. [Distributed Enforcement and the Consistency Posture](#5-distributed-enforcement-and-the-consistency-posture)
6. [Budgets: Hierarchy, Windows, and Enforcement Actions](#6-budgets-hierarchy-windows-and-enforcement-actions)
7. [Fail-Open vs Fail-Closed](#7-fail-open-vs-fail-closed)
8. [Response Signaling](#8-response-signaling)
9. [Fairness and Isolation](#9-fairness-and-isolation)
10. [Latency Budget](#10-latency-budget)
11. [Metrics and Observability](#11-metrics-and-observability)
12. [Design Tradeoffs and Alternatives](#12-design-tradeoffs-and-alternatives)

---

## 1. Purpose: Why Request-Count Limiting Is the Wrong Meter

The rate limiter exists to make one class of failure structurally impossible: **one consumer exhausting a resource that other consumers depend on.** In the general-purpose API world that resource is server capacity, and requests-per-second is a faithful proxy for it. In the LLM world it is not. The scarce, billed, and exhaustible resource is **tokens against a shared provider quota, and the dollars those tokens cost.** Requests are only a weak and often misleading proxy for both.

Consider the arithmetic. A request-count limiter that admits 100 requests/second treats these two requests as identical:

- A 20-token classification prompt returning a single-token label.
- A 6,000-token document stuffed into context, asking for a 4,000-token summary.

The second request consumes roughly 500× the tokens and 500× the cost of the first, yet a request-count limiter charges them the same. An attacker, or more commonly an ordinary batch job, does not need to exceed a requests-per-second limit to exhaust the account — it only needs to send large requests. A request limiter set generously enough to serve normal interactive traffic is set far too generously to protect the token quota, and a request limiter set tightly enough to protect the token quota needlessly rejects cheap interactive calls. There is no single requests-per-second number that is simultaneously correct for both. **The meter is measuring the wrong quantity.**

This is not a hypothetical. It is Scenario B from [01-problem-statement §5](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record), restated as a requirement:

> A data team's overnight batch enrichment job shares a provider account with a customer-facing support chatbot. At 2 a.m. the batch job saturates the account's rate limit. The chatbot — serving normal traffic, doing nothing wrong — begins returning 429s to real customers. The chatbot's on-call engineer is paged for an outage whose cause lives in another team's job, in a service they cannot see and have no authority over.

Two properties of that incident define this component's mandate. First, the resource contended was the **provider account's token/request quota**, a resource neither team could see because it lived on the vendor's side of the boundary. Second, the damage was **cross-tenant** — the party that caused the overload was not the party that suffered it. A correct limiter must therefore (a) meter the resource that actually exhausts, which is tokens and cost, not requests, and (b) partition that resource so that one subject's consumption cannot deplete another's guaranteed share. The rest of this document is the working-out of those two obligations.

**Why this stage runs early.** The limiter sits immediately after ingress/auth and before normalization, cache lookup, routing, and provider dispatch (see [03-high-level-architecture](03-high-level-architecture.md)). This placement is deliberate: rejection must be cheaper than admission. A request rejected at the limiter has cost one identity resolution and a handful of counter reads — no embedding computation for the semantic cache, no routing decision, no provider round-trip, no tokens billed. If the limiter ran late, a rejected request would have already consumed the expensive work the limiter exists to protect. Rejection is only a defense if it happens before the thing being defended. The estimate available at this point is necessarily provider-agnostic and therefore coarse; it acts as a conservative gate, with the authoritative token reservation taken post-routing against the chosen provider's tokenizer ([ADR-0016](decisions/0016-two-phase-token-estimation.md)).

**The honest caveat this placement forces.** Running early means the limiter must act on an **estimate** of a request's token cost, because the true cost is not known until the provider has responded. That single fact — *decide now on an estimate, reconcile later on the truth* — is the source of nearly every hard problem in this document, and it is the subject of [§3](#3-the-estimate-vs-actual-problem). A request-count limiter never has this problem, because a request is a request whether you count it before or after. A token limiter has it unavoidably, which is the price of metering the resource that actually matters.

---

## 2. What Is Limited: Dimensions and Subjects

Rate limiting has two orthogonal axes. **Dimensions** are the resources being metered — the units on the meter. **Subjects** are the entities the meter is attached to — whose consumption is being counted. A concrete limit is a triple: `(subject, dimension, allowance-per-window)`, for example `(team=payments, tokens, 2_000_000 per minute)`. The full policy is a sparse matrix over these two axes; most cells are unset and inherit from a coarser subject.

### 2.1 Dimensions

| Dimension | Unit | Known when? | Primary failure it prevents |
|---|---|---|---|
| **Request rate** | requests / interval | Pre-call (exact) | Connection floods, abuse, provider RPS caps, retry storms |
| **Token rate** | (input + output) tokens / interval | Input pre-call (exact); output post-call (estimated first) | Quota exhaustion (Scenario B); the resource that actually runs out |
| **Cost rate** | currency / interval | Post-call (derived from tokens × model price) | Runaway spend; the resource finance cares about |
| **Concurrency** | in-flight requests (gauge) | During call | Head-of-line blocking; provider connection-pool exhaustion; unbounded fan-out |
| **Provider-side quota protection** | requests + tokens / interval, per provider account | Mixed | Tripping the *vendor's* limit, which returns 429s that are hard to attribute and hurt every tenant on that account |

A few of these deserve comment.

- **Token rate is two sub-meters, not one.** Input tokens are countable before the call by running the tokenizer on the normalized request (see [04-system-design](04-system-design.md); normalization produces the canonical form the tokenizer runs on). Output tokens are unknowable until generation completes. The limiter must therefore admit against `input_tokens + estimated_output_tokens` and correct later. This is [§3](#3-the-estimate-vs-actual-problem).
- **Cost is a derived dimension, not an independent one.** Cost = Σ(tokens × per-token price for the model that served the request), and the model is not chosen until the routing stage, which runs *after* the limiter. So at limiter time cost can only be estimated from the *candidate* model or a conservative worst-case model. Actual cost is reconciled post-response using the price table shared with [15-cost-tracking](15-cost-tracking.md). We do not maintain cost as a separate counter that can drift from tokens; we derive it, so the two can never disagree.
- **Provider-side quota protection is a limit the gateway sets on itself** to stay safely under the vendor's actual quota. It is distinct from tenant limits: even if every tenant is within budget, their *sum* must not trip the provider's ceiling. This meter is keyed by provider account and is the gateway's own guardrail, informed by observed 429s (see [11-failover](11-failover.md) for what happens when it is nonetheless tripped).

### 2.2 Subjects

Subjects form a containment hierarchy. A single request belongs to exactly one leaf (an API key) and, through it, to every ancestor.

```
global
  └── provider-account          (e.g. openai-prod-account-A)
        └── environment          (prod | staging | dev)
              └── product         (chatbot | batch-enrichment | coding-assistant)
                    └── team      (support | data | platform)
                          └── api-key   (the leaf; one credential)
```

| Subject | What it protects | Typical limit character |
|---|---|---|
| **Global** | The gateway itself and total org spend | High ceiling; the last backstop |
| **Provider account** | The shared vendor quota (Scenario B's contended resource) | Tuned just under the vendor's real limit |
| **Environment** | Prod capacity from dev/staging experiments | Prod generous; dev tight |
| **Product** | One product line's fair share | Per product-line budget |
| **Team** | Ownership and chargeback boundary | Aligned to team budget ([15](15-cost-tracking.md)) |
| **API key** | The individual credential; abuse containment | Tightest; the enforcement leaf |

The hierarchy matters because **a request must satisfy every limit on its path to the root, and it is charged against every one of them.** A chatbot request charges the chatbot key, the support team, the chatbot product, the prod environment, the provider account, and the global counter — simultaneously. This is what makes cross-tenant isolation possible: the batch job in Scenario B can be given a `provider-account`-level *reservation cap* (see [§9](#9-fairness-and-isolation)) that prevents its consumption from ever reaching the fraction of the account quota reserved for interactive traffic, regardless of how many requests it sends. Isolation is a property of the *subject hierarchy plus reservations*, not of the algorithm.

### 2.3 The limit matrix

The policy surface is the cross-product of subjects × dimensions, but it is stored sparsely. A cell is set only where a limit is intentionally imposed; everything else inherits the tightest applicable ancestor limit. Pseudo-schema:

```
limit {
  subject:      { type: "team" | "api-key" | "product" | "environment" | "provider-account" | "global",
                  id: string }
  dimension:    "requests" | "tokens" | "cost" | "concurrency"
  window:       "1s" | "1m" | "1h" | "1d" | "30d"      // interval or budget period
  allowance:    integer                                 // tokens, requests, micro-cents, or concurrent slots
  enforcement:  "hard" | "soft"                         // reject vs warn/degrade — see §6
  on_exceed:    "reject" | "degrade" | "queue"          // action — see §6
  priority:     integer                                 // for reservation/fairness — see §9
}
```

Evaluation for a request resolves all limits whose subject is an ancestor of (or equal to) the request's leaf key, across all dimensions, and the request is admitted only if **all** pass. This is an AND across the whole matrix column for that request's lineage. The most-constraining limit is the one that rejects; it is named in the response ([§8](#8-response-signaling)) so the caller knows *which* ceiling they hit.

---

## 3. The Estimate-vs-Actual Problem

This is the defining problem of token-aware limiting and the reason it is a distributed-systems problem rather than a counting problem. It deserves the most careful treatment in this document.

### 3.1 The core asymmetry

To admit a request, the limiter must decrement a counter by the request's token cost. But at limiter time only **input tokens** are known (the tokenizer can count them from the normalized request). **Output tokens** — often the majority of both token count and cost — are unknown until the provider finishes generating. So the limiter faces an unavoidable choice: decrement by a *guess* now, or decrement by the *truth* later. Deferring to "later" is not an option, because the entire point of running early is to reject *before* the expensive call. The limiter must commit on an estimate.

The mechanism is **reserve → settle → reconcile**, borrowed directly from how a hotel authorizes a card for an estimated amount at check-in and captures the actual amount at check-out:

1. **Reserve (pre-call, synchronous).** Compute `estimate = input_tokens + estimated_output_tokens`. Atomically check-and-decrement the relevant counters by `estimate`. If any counter would go negative (limit exceeded), reject now — cheaply, before any provider work. If all pass, the reservation is held.
2. **Settle (post-call, or per-chunk for streams).** When the response completes, the provider reports `actual_tokens` (input echoed back + output generated). Compute `delta = actual - estimate`.
3. **Reconcile.** Apply `delta` to the same counters. If `actual < estimate` (over-reserved), **refund** the difference — credit the counter back. If `actual > estimate` (under-reserved), **charge** the difference — decrement further, which may push the counter negative (a permitted, temporary overshoot; see below).

The reservation is what makes the limit *predictive* rather than merely *retrospective*. A purely retrospective limiter — count tokens only after the fact — cannot reject the request that will exhaust the quota, because by the time it counts, the tokens are already spent. Reservation moves the enforcement point to before the spend, at the cost of having to guess.

### 3.2 Estimating output tokens

The quality of the estimate determines how much waste the reservation mechanism carries. Sources, in rough order of preference:

- **Caller-declared `max_tokens`.** If the request specifies a maximum output length, that is a hard ceiling — a safe worst-case reserve. It is often a large over-estimate (callers set generous ceilings) but it is *never* an under-estimate, which is valuable for hard limits.
- **Historical distribution per (product, model, prompt-shape).** Track the observed output-length distribution and reserve at a high percentile (e.g. p90). This is far tighter than `max_tokens` for typical traffic and is the default for soft limits. It is fed by the same telemetry that drives [13-observability](13-observability.md).
- **Prompt-conditioned heuristics.** Classification and extraction prompts have short, bounded outputs; open-ended generation does not. A cheap classifier on the request shape can pick a better prior than a global constant.

The estimator is a pluggable function `estimate_output(request) → tokens`; its accuracy is a tunable, measurable quantity, and its error distribution is itself a metric ([§11](#11-metrics-and-observability)).

### 3.3 Over-reservation vs under-reservation

Every estimate is wrong in one of two directions, and they fail differently. This is the central tradeoff of the whole mechanism.

| | **Over-reservation** (estimate > actual) | **Under-reservation** (estimate < actual) |
|---|---|---|
| What happens | Counter held too low during the call; refunded on settle | Counter not decremented enough; corrected (charged) on settle, possibly going negative |
| Cost of being wrong | **Spurious rejections / underutilization** — the quota looks fuller than it is, so requests that would have fit are turned away | **Transient overspend** — more tokens/cost admitted than the limit nominally allows, discovered only at settle |
| Who it hurts | Well-behaved tenants get rejected under headroom that exists but is reserved-away | The shared quota (Scenario B) is briefly overshot; other tenants may be squeezed |
| Bias for **hard** limits (quota/cost ceilings) | **Preferred.** Better to reject a request that would have fit than to admit one that overshoots a hard cost ceiling. Reserve at worst-case (`max_tokens`). | Avoid. A hard limit that under-reserves can breach a cost ceiling before it is detected. |
| Bias for **soft** limits (fairness/smoothing) | Avoid excessive slack; wasted headroom hurts throughput. | **Tolerable.** Brief overshoot is corrected on settle and is cheap for smoothing limits. Reserve at ~p90. |

The design rule that falls out: **choose the reservation percentile by limit type.** Hard limits protecting a real ceiling (provider quota, monthly budget) reserve conservatively — accept over-reservation and its underutilization, because breaching a hard ceiling is the worse outcome. Soft limits that only shape traffic reserve tightly — accept occasional under-reservation and transient overshoot, because a spurious rejection of a legitimate interactive request is the worse outcome. The reservation percentile is not a global constant; it is a per-limit policy knob, and stating that explicitly is the point.

### 3.4 How streaming complicates it

Streaming turns "settle once at the end" into "settle continuously," and it interacts badly with the naive reserve/settle model. Details of the streaming stage are in [10-streaming](10-streaming.md); here is what the limiter must handle:

- **The estimate is held for the whole stream.** A streamed completion may take tens of seconds. The full `estimate` is reserved at admission and stays reserved until the stream ends. If estimates are loose, a fleet of long streams can reserve away a large chunk of quota that is never actually used — over-reservation's cost, magnified by duration.
- **Incremental settlement.** Rather than reconciling only at end-of-stream, the limiter settles **per chunk** (or per N chunks): as output tokens arrive, it converts a slice of the reservation into actual consumption and adjusts. This keeps the counters closer to truth during the stream and lets the limiter *stop* a stream that is overrunning its estimate — mid-stream enforcement, which a batch-only model cannot do.
- **Cancellation must release the reservation.** When a client cancels (Scenario D in [01](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)), the un-generated portion of the reservation must be **refunded promptly**. If cancellation does not propagate to the limiter, cancelled streams leak reserved quota — the limiter's version of the cost leak [10-streaming](10-streaming.md) exists to prevent. The limiter subscribes to the same cancellation signal the streaming stage uses.
- **Under-run and over-run both occur.** A stream that ends early (model emitted a stop token before `max_tokens`) over-reserved → refund the tail. A stream that runs to `max_tokens` when the estimate was p90 under-reserved → charge the delta at settle. Both are the batch cases, spread over time.

The invariant across all of this: **every reservation is eventually settled exactly once**, whether by normal completion, error, timeout, or cancellation. A reservation that is never settled is a permanent leak of quota. This makes settlement a reliability concern, not just an accounting one — see [§3.5](#35-reservation-leaks-and-orphan-recovery).

### 3.5 Reservation leaks and orphan recovery

Because a reservation is a decrement that a later event is responsible for correcting, any lost "later event" leaks quota. Failure modes: the gateway instance handling the request crashes after reserving but before settling; the provider connection dies mid-stream; a settle message is lost. If unhandled, leaked reservations accumulate until a subject's counter is permanently depressed and it is throttled despite consuming nothing.

Mitigation is **reservations with TTL**. Each reservation is recorded with an expiry (comfortably longer than the request timeout). A reservation not settled by its TTL is presumed orphaned and auto-refunded by a reconciliation sweep. This bounds the damage of any lost settle to at most `TTL` of depressed counter, converting a permanent leak into a temporary one. The tradeoff: a reservation genuinely still in flight past its TTL (a legitimately very slow stream) would be refunded early, briefly under-counting. TTL is therefore set from the request-timeout distribution ([04-system-design](04-system-design.md) owns those timeouts), not guessed.

---

## 4. Algorithms: Buckets, Windows, and What Each Costs

There are two distinct enforcement problems here, and they do not want the same algorithm:

- **Request-rate limiting** — smoothing a *flow* of requests, where bursts are the enemy and each event is unit-cost.
- **Token/cost budget enforcement** — bounding a *quantity* consumed over a window, where each event has a large and variable cost and the reserve/settle machinery of [§3](#3-the-estimate-vs-actual-problem) applies.

### 4.1 The candidates

**Fixed window.** Count events (or tokens) in the current clock-aligned window (e.g. per calendar minute); reset to zero at the boundary. Cheap: one counter, one increment. Fatal flaw for rate smoothing: the **boundary burst** — a caller can spend the full allowance in the last instant of one window and the full allowance in the first instant of the next, achieving 2× the intended rate across the boundary. Acceptable for coarse *budget* windows (a daily budget genuinely does reset at midnight; boundary bursting a daily budget is not a real threat), unacceptable for per-second rate limits.

**Sliding window (log or weighted).** Track events over a rolling interval. A true sliding *log* keeps a timestamp per event and counts those within the window — exact, but memory grows with traffic (untenable for token-heavy high-QPS keys). A sliding-window *counter* approximates it by weighting the previous fixed window's count by the fraction of overlap — near-exact, O(1) memory, no boundary burst. Good smoothing; slightly more expensive than fixed window; the standard choice when boundary bursts must be prevented without paying for a log.

**Token bucket.** A bucket holds up to `B` tokens (the burst capacity) and refills at rate `R` (the sustained rate). Each request removes tokens equal to its cost; if the bucket lacks enough, the request is rejected (or waits). Naturally expresses **burst + sustained rate as two independent knobs** — `B` sets how big a burst is tolerated, `R` sets the long-run ceiling. O(1) state (a level and a last-refill timestamp), refill computed lazily on read. Its one subtlety for our use: a request's cost is variable and partly unknown, so "remove tokens equal to its cost" is exactly the reserve/settle operation of [§3](#3-the-estimate-vs-actual-problem) — the bucket is decremented by the estimate and reconciled by the delta.

### 4.2 Recommendation

**For request-rate limits: token bucket.** LLM traffic is inherently bursty (a user session fires several calls, then idles; a page load fans out). A pure sliding window that permits `N` per interval either rejects legitimate bursts or, if set high enough to allow them, permits too high a sustained rate. Token bucket separates these concerns cleanly: size `B` to the largest legitimate burst, set `R` to the sustained ceiling. This directly answers the burst-vs-sustained question — they become two parameters instead of one compromise.

**For token and cost budgets: token bucket, over the same reserve/settle machinery.** The budget *is* a bucket whose unit is tokens (or micro-cents) rather than requests, refilling at the allowed tokens-per-interval. This unifies the two problems under one primitive: request-rate is a bucket counting requests, token-rate is a bucket counting tokens, cost is a bucket counting currency. One atomic operation (decrement-if-available) serves all three, which is a large simplification for the distributed implementation ([§5](#5-distributed-enforcement-and-the-consistency-posture)) — we implement and harden *one* atomic primitive, not three.

**For coarse budget periods (daily/monthly spend caps): fixed window.** A monthly budget genuinely resets on a calendar boundary; the boundary-burst flaw is irrelevant because there is no "next window to borrow from" that matters at month granularity, and the semantics ("$X per calendar month") are what finance actually means. Use fixed window here precisely because its one weakness does not apply.

The result is a small, deliberate mix: token buckets for everything on the smoothing hot path (requests, token-rate, cost-rate), fixed windows for calendar-aligned budget accounting. We give up the memory-exactness of a sliding log everywhere (we never keep per-event logs) and accept token-bucket's burst-shaped admission, which is the shape we actually want.

### 4.3 Pseudo-schema for the bucket

```
bucket(subject, dimension) := {
  capacity:     integer      // B — max burst, in dimension units
  refill_rate:  number       // R — units per second
  level:        number       // current available units
  updated_at:   timestamp    // last refill computation
}

// executed atomically in the shared store (see §5)
admit(subject, dimension, cost) {
  now      = clock()
  level    = min(capacity, level + refill_rate * (now - updated_at))  // lazy refill
  updated  = now
  if level >= cost {
      level -= cost           // reserve
      return ADMIT(reservation_id)   // reservation_id carries the reserved cost + TTL
  } else {
      return REJECT(retry_after = (cost - level) / refill_rate)  // when enough will refill
  }
}

reconcile(reservation_id, delta) {   // delta = actual - estimate; may be ±
  level = min(capacity, level - delta)  // charge (delta>0) or refund (delta<0)
}
```

`retry_after` is computed, not guessed: it is exactly how long until the bucket refills enough to admit the request, and it is surfaced in the response ([§8](#8-response-signaling)).

---

## 5. Distributed Enforcement and the Consistency Posture

This is the section the README's [§8.3](../README.md#8-the-genuinely-hard-parts) calls "a distributed-systems problem wearing a rate-limiter costume," and it is where the design earns or loses its credibility.

### 5.1 Why local counters cannot work

The gateway is a **stateless fleet** of interchangeable instances behind a load balancer ([04-system-design](04-system-design.md)). Any instance may serve any request; consecutive requests from the same API key routinely land on different instances. Therefore no single instance sees a subject's full traffic. If each instance kept its own local bucket, a limit of "2M tokens/min for team X" enforced independently on 20 instances would admit up to 40M tokens/min in the worst case — the limit would be silently multiplied by the fleet size, and Scenario B would recur unchanged. **A limit that spans the fleet must be enforced from state that spans the fleet.** That state lives in the Redis-class shared store ([04-system-design](04-system-design.md), README §11 stack).

### 5.2 The atomic primitive

The bucket operation in [§4.3](#43-pseudo-schema-for-the-bucket) — lazy-refill, compare, decrement — must be **atomic**, or two instances reading the same level concurrently will both decide there is room and both decrement, admitting past the limit (a classic check-then-act race). Two viable implementations in a Redis-class store:

- **Server-side script (Lua / stored function).** The read-refill-compare-decrement sequence runs as a single atomic unit inside the store, one network round-trip. This is the primary mechanism: it makes `admit` and `reconcile` indivisible without client-side locking. All bucket math happens where the data is.
- **Atomic numeric ops with a compare guard.** Where a script is undesirable, an atomic decrement plus a conditional (reject-and-refund if the result went below zero) approximates it, at the cost of a brief negative excursion. Weaker; used only where the script path is unavailable.

The script path is the design's spine. It gives us the exactly-once-per-operation semantics that make reserve/settle sound.

### 5.3 The consistency-vs-latency tradeoff

Here is the real tension. A **strongly consistent central counter** — every admit/reconcile is a synchronous atomic op against one authoritative store — gives exact enforcement but puts a network round-trip to that store on the critical path of every request, and makes the store a throughput bottleneck and a correlated failure domain. A **local-first, asynchronously-synced** design (each instance admits against a local view, syncs periodically) removes the round-trip and the bottleneck but allows **brief overspend**: between syncs, instances collectively admit against stale, too-optimistic local views, and the true total can exceed the limit until the next sync converges. This is the availability/consistency tension named in [01 §11](01-problem-statement.md#11-constraints-and-forces) and [04-system-design](04-system-design.md), made concrete.

There is no free answer; there is a *choice*, and the correct choice differs by limit type:

| Limit type | Overspend tolerance | Chosen posture |
|---|---|---|
| **Hard cost/quota ceilings** (monthly budget, provider-account quota) | ~zero — a breach is real money or a real 429 storm | **Strong consistency.** Synchronous atomic op against the authoritative store. Pay the round-trip; it is worth it to never breach a hard ceiling. |
| **Soft smoothing limits** (per-key RPS, fairness shaping) | small transient overshoot is harmless, corrected on settle | **Local leasing** (below) — round-trip amortized, brief overshoot accepted for speed. |

**The chosen posture, stated plainly:** *strongly consistent, synchronous, script-atomic enforcement for every hard limit that protects a real ceiling; amortized local leasing for soft limits where a brief overshoot is cheaper than a round-trip.* We buy exactness where a breach costs money or takes down a tenant, and we buy speed where it does not. We are explicitly **not** choosing a single global consistency level, because the two limit classes have genuinely different costs of being wrong.

### 5.4 Local token leasing for hot keys

The synchronous path has a scaling weakness: a very hot subject (a high-QPS key, or the global counter that *every* request touches) becomes a contention point in the store. The mitigation, applied to soft limits and to hot counters, is **leasing**: an instance atomically acquires a *lease* — a block of, say, 10,000 tokens — from the central bucket in one round-trip, then serves requests locally against the lease without touching the store until the lease is drained, at which point it acquires another. This amortizes the round-trip over many requests (one store op per lease, not per request) at the cost of granularity: up to `lease_size` can be "checked out" by an instance and briefly unavailable to others, and an instance that crashes with an undrained lease temporarily loses that block (recovered by the same TTL sweep as reservations, [§3.5](#35-reservation-leaks-and-orphan-recovery)). Lease size is the knob that trades store load against enforcement tightness: bigger leases = fewer round-trips but looser global bound. Leasing is applied **only** where a loose bound is acceptable — never to a hard cost ceiling.

### 5.5 Sharded counters for the global backstop

The single global counter is touched by every request and is the ultimate hot key. Where its exactness need not be perfect (it is a coarse backstop, not a per-dollar ceiling), it is **sharded**: split into `k` sub-counters, each request hits one shard (by hash), and the true total is the sum of shards, reconciled periodically. This spreads write load across `k` keys at the cost of the aggregate being slightly stale. A hard *global cost cap* would not be sharded (exactness matters); a global *request-rate backstop* can be. Same principle throughout: shard/lease where looseness is affordable, stay synchronous and single-keyed where it is not.

### 5.6 What we give up

This posture is not free, and honesty requires listing the costs:

- Hard limits pay a store round-trip per request (mitigated by co-locating the store with the fleet and by the fast path in [§10](#10-latency-budget)).
- The shared store is a critical dependency; its unavailability forces the fail-open/fail-closed decision of [§7](#7-fail-open-vs-fail-closed).
- Soft limits can briefly overshoot by up to a lease/shard's worth. We accept this and *measure* it ([§11](#11-metrics-and-observability)) rather than pretend it is zero.

---

## 6. Budgets: Hierarchy, Windows, and Enforcement Actions

Rate limits smooth *flow*; budgets bound *cumulative spend* over a period. They share the counter machinery but differ in window length (minutes/seconds vs days/months) and in the richness of their enforcement actions.

### 6.1 Hierarchical budgets

Budgets nest along the same subject hierarchy as [§2.2](#22-subjects): `global → provider-account → environment → product → team → api-key`. A budget at each level bounds the *sum* of all its descendants. The enforcement rule is **the tightest binding ancestor wins**: a request is admitted only if it fits within *every* budget on its path to the root. A team can carve its budget among its keys, but no key can exceed the team, no team the product, and so on up to the global cap. This is what lets an organization say "$50k/month total, of which support gets $8k, of which the chatbot key gets $5k" and have all three enforced simultaneously and consistently. Budget definitions are the same records as [15-cost-tracking](15-cost-tracking.md) consumes for attribution — one source of truth, two readers.

### 6.2 Hard vs soft limits

- **Hard limit:** on breach, the request is denied (or degraded/queued, [§6.4](#64-enforcement-actions)). It is a true ceiling. Used for cost caps and quota protection where exceeding has real consequences. Reserved conservatively ([§3.3](#33-over-reservation-vs-under-reservation)) and enforced with strong consistency ([§5.3](#53-the-consistency-vs-latency-tradeoff)).
- **Soft limit:** on breach, the request is admitted but an alert fires and telemetry records the overage. It is a *warning threshold*, not a wall. Used to signal "you are at 80% of budget" or to shape traffic without hard rejection. Enforced loosely; a brief overshoot is a non-event.

Most subjects carry a soft threshold below a hard one: soft at 80% (warn, maybe start degrading), hard at 100% (stop). This gives operators and tenants runway to react before the wall.

### 6.3 Budget windows

- **Rate windows:** seconds to minutes. Sliding/bucket semantics ([§4](#4-algorithms-buckets-windows-and-what-each-costs)). Protect against bursts and quota exhaustion.
- **Budget periods:** daily and monthly, calendar-aligned. Fixed-window semantics ([§4.2](#42-recommendation)). A daily budget resets at a configured local midnight; a monthly budget on the billing-period boundary shared with [15-cost-tracking](15-cost-tracking.md). Rollover policy (do unused daily budgets accumulate?) is a policy knob; the default is **no rollover** — a daily budget is a daily ceiling, not an allowance that banks — because banking budgets recreates the boundary-burst problem at monthly scale.

### 6.4 Enforcement actions

When a request would breach a limit, "reject" is not the only option. The `on_exceed` action ([§2.3](#23-the-limit-matrix)) selects among:

- **Reject.** Return the normalized rate-limited/budget-exceeded error ([§8](#8-response-signaling)) with a retry hint. The default for hard limits. Cheapest; the request does no expensive work.
- **Degrade.** Admit the request but signal the routing engine ([08-routing-engine](08-routing-engine.md)) to serve it from a **cheaper model**. A budget approaching its cap can, instead of failing outright, fall back from a frontier model to a smaller/cheaper one — preserving availability while cutting the per-request cost, buying more requests under the same remaining budget. This is the graceful path Scenario B's chatbot would want: keep answering customers, just more cheaply, rather than 429ing them. The limiter does not choose the model; it sets a *cost-tier ceiling* that routing honors.
- **Queue.** For latency-tolerant workloads (batch, content generation), admit-but-delay: hold the request until budget/rate refills enough to serve it, rather than rejecting. This turns a hard rate limit into backpressure for workloads that can absorb it (the batch job in Scenario B is a perfect queue candidate — it does not need its tokens *now*). Interactive workloads set `on_exceed: reject` because a queued interactive request is just a slow rejection. Queueing has its own bound (max queue depth / max wait) beyond which it degrades to reject.

The three actions map cleanly onto workload character: **interactive → reject**, **cost-sensitive-but-quality-flexible → degrade**, **latency-tolerant → queue**. This is the same workload taxonomy that drives [08-routing-engine](08-routing-engine.md), and the two stages coordinate: the limiter decides *whether and how* to admit, routing decides *where* to send what is admitted.

---

## 7. Fail-Open vs Fail-Closed

The limiter depends on the shared store ([§5](#5-distributed-enforcement-and-the-consistency-posture)). When that store is slow, partitioned, or down, the limiter cannot read the counters. It must then choose, per request, between two failure modes:

- **Fail-open** — admit the request without checking. Preserves availability; risks runaway spend and quota exhaustion, because the very controls that prevent Scenario B are the ones that just went dark.
- **Fail-closed** — reject the request. Protects spend and quota absolutely; converts a *limiter* outage into a *total* outage, because every request is rejected while the store is unavailable.

Neither is correct globally. Fail-open on a hard cost ceiling means an unbounded invoice precisely when you cannot see the meter. Fail-closed on an interactive product means the store's blip becomes a customer-facing outage — the limiter, meant to prevent outages, causing one. The resolution is **per-limit-type posture**, consistent with the rest of this design:

| Limit / subject | Posture on store unavailability | Rationale |
|---|---|---|
| **Hard cost / provider-quota ceilings** | **Fail-closed** | The whole reason these exist is to prevent unbounded spend and quota exhaustion. Admitting freely while blind to the counter is exactly the failure they guard against. A hard ceiling you stop enforcing is not a hard ceiling. |
| **Soft smoothing / per-key RPS** | **Fail-open, with a degraded local cap** | These prevent contention, not catastrophe. Better to serve traffic than to reject it over a transient store blip — but not *unlimited* traffic. |
| **Everything, under sustained outage** | Escalate toward fail-closed | A momentary blip is different from a store that has been down for minutes; the longer the blindness, the more the spend risk dominates the availability benefit. |

**"Fail-open" is never truly open.** When the shared store is unavailable, soft-limit fail-open falls back to a **conservative local bucket** on each instance: each instance enforces `global_limit / expected_instance_count` locally. This is deliberately too strict (it ignores that other instances exist and cannot coordinate), but it means that even with the shared store gone, the fleet's *aggregate* admission is bounded rather than infinite. We give up precision (the local caps sum to less than the true limit, so we over-reject somewhat during the outage) to retain a spend bound with no coordination. Fail-open thus means "fall back to an uncoordinated conservative local limit," not "admit everything."

**Chosen default:** fail-closed for hard ceilings, fail-open-to-local-cap for soft limits, with a duration-based escalation that tightens toward fail-closed the longer the store stays unavailable. This posture is configurable per limit (it is a field on the limit record, [§2.3](#23-the-limit-matrix)) because a given organization may value availability or spend-safety differently for a given product — but the default encodes the principle that *you do not stop enforcing a hard cost ceiling just because it became inconvenient to enforce.* The store's own availability is itself a first-order design concern; see [04-system-design](04-system-design.md) for its replication and failover.

---

## 8. Response Signaling

A limiter that rejects without explaining is an outage from the caller's perspective. The gateway's contract ([05-api-specification](05-api-specification.md)) must make limit state legible and rejections actionable. Two surfaces: informational headers on every response, and a normalized error on rejection.

### 8.1 Quota / budget headers (on every response)

Following the shape of standard rate-limit headers, but extended for the token/cost dimensions that make this gateway different:

```
RateLimit-Limit:       <allowance for the binding limit, in its unit>
RateLimit-Remaining:   <remaining in the current window>
RateLimit-Reset:       <seconds until the window refills>
RateLimit-Dimension:   requests | tokens | cost         // which meter these numbers describe
Budget-Remaining:      <remaining budget for the period, in micro-cents>
Budget-Period-Reset:   <seconds until the budget period rolls over>
Budget-Subject:        <the subject whose budget is nearest its cap>
```

These let a well-behaved client self-throttle *before* being rejected — the cooperative path that keeps everyone off the hard wall. The headers always describe the **binding** (nearest-to-exhaustion) limit, since that is the one the caller will hit first.

### 8.2 The normalized rate-limited / budget-exceeded error

On rejection, the gateway returns its canonical error envelope ([05-api-specification](05-api-specification.md)), not a passed-through provider 429. This matters because the rejection may originate at the gateway (a tenant budget) or be a *predictive* rejection to protect the provider account — in neither case did the provider actually 429, and conflating them would mislead the caller. Shape:

```
{
  "error": {
    "type": "rate_limited" | "budget_exceeded",
    "subject": "team:support",          // which subject's limit bound
    "dimension": "tokens",              // which meter
    "limit": 2000000,
    "window": "1m",
    "retry_after_seconds": 12,          // computed, not guessed (see §4.3)
    "retryable": true,
    "message": "Team token budget exhausted; refills in 12s."
  }
}
```

**Retryable semantics.** A `rate_limited` error is **retryable after `retry_after_seconds`** — the resource refills, and the same request will succeed later. A `budget_exceeded` error against a *rate* window is likewise retryable after the window. A `budget_exceeded` against a *period cap* (daily/monthly) is retryable only after the period reset, which may be hours or days away — the client should treat it as effectively terminal for the current period and surface it upward, not hammer it. The distinction is explicit in the payload (`retry_after_seconds` vs a far-future period reset) so that the client's own retry logic — and the gateway's, and any SDK's — backs off correctly rather than turning a budget rejection into a retry storm (the very Scenario A the gateway exists to prevent). HTTP status is `429` for rate/quota and `429` with the `budget_exceeded` type for budget, so standard client retry machinery engages while the typed body carries the nuance.

---

## 9. Fairness and Isolation

Scenario B is fundamentally a *fairness* failure: one tenant consumed a shared resource to the point of starving others. Rate limits alone do not guarantee fairness — a global limit that the batch job fills first still starves the chatbot, because "first come, first served against a shared pool" is exactly the dynamic that let the batch job win. Isolation requires *partitioning* the resource, not just capping its total.

### 9.1 Per-tenant reservations

The primary mechanism is **reservations** (in the capacity-guarantee sense, distinct from the per-request reservations of [§3]): a subject can be granted a *guaranteed minimum share* of a parent's capacity that no sibling can consume. Within the provider-account quota, interactive products get a reserved floor — say 60% — that batch products can never dip into, no matter how many requests they send. The batch job may burst into *unreserved* headroom when it is idle, but the moment the chatbot needs its reserved share, that share is guaranteed available. This makes Scenario B **structurally impossible** rather than merely less likely, which is the standard [01 §10](01-problem-statement.md#10-what-solved-looks-like) sets: "token-aware limits and per-team isolation make Scenario B structurally impossible, not merely less likely."

Concretely, the provider-account bucket is partitioned:

```
provider-account quota (100%)
  ├── reserved: interactive  (60%)   — batch cannot touch
  ├── reserved: batch         (20%)  — interactive cannot touch
  └── shared burst pool       (20%)  — first-come, either may use
```

Reserved shares protect the floor; the shared pool allows opportunistic use of slack so the reservation model does not waste capacity when a tenant is quiet. The split is policy, tuned to the org's priorities.

### 9.2 Noisy-neighbor mitigation

Beyond reservations:

- **Per-subject limits at every level** ([§2.2](#22-subjects)) cap any single key/team/product independently, so one leaf misbehaving is bounded by its own limit long before it reaches a shared ceiling.
- **Concurrency limits** cap in-flight requests per subject, preventing a single tenant from monopolizing provider connections and inducing head-of-line blocking for others even while under its token budget.
- **Priority classes.** When the shared burst pool is contended, higher-priority (interactive) subjects win over lower-priority (batch) ones. The batch job is *shed or queued* ([§6.4](#64-enforcement-actions)) before the chatbot is — the exact inversion of the Scenario B outcome, where the batch job won by accident of timing.
- **Fair-queuing on the shared pool** so that, among equal-priority contenders, no single subject starves the others.

The through-line: **isolation is a property of partitioning plus priority, layered on top of the limits.** Limits bound totals; reservations and priority decide *who gets the scarce remainder when totals are contended*, and that decision is what Scenario B got wrong.

---

## 10. Latency Budget

The limiter is on the hot path of every request, before the cache and router ([03-high-level-architecture](03-high-level-architecture.md)), and the whole gateway lives under the latency-budget discipline of [README §8.6](../README.md#8-the-genuinely-hard-parts) and [01 §11](01-problem-statement.md#11-constraints-and-forces): *add a hop expensive enough and teams route around it, and the platform dies.* The limiter's share of that budget is small and non-negotiable.

The dominant cost is the round-trip(s) to the shared store. Sources of latency and their mitigations:

- **Store round-trip.** Co-locate the Redis-class store with the gateway fleet (same availability zone / low-latency network) so the round-trip is sub-millisecond. This is a deployment requirement, not an optimization: a limiter whose store is a cross-region hop is a limiter teams will resent.
- **One round-trip, not N.** A request may touch many limits (key, team, product, environment, account, global — several dimensions each). Naively that is many store ops. Instead, **batch all of a request's checks into a single scripted call**: one server-side script receives the full set of `(subject, dimension, cost)` tuples, evaluates them all atomically inside the store, and returns a single admit/reject. One round-trip covers the entire limit matrix column for the request. This is the single most important fast-path optimization.
- **Local caching of counter reads.** For soft limits and for read-mostly config (the limit definitions themselves, which change rarely), each instance caches values with a short TTL, so the common "obviously under the limit" case is answered locally. The lease mechanism ([§5.4](#54-local-token-leasing-for-hot-keys)) is the write-side analogue: serve many admits from a locally-held lease without a round-trip each. Both trade a bounded staleness for the elimination of the hop, and both apply only where that staleness is acceptable (never hard ceilings).
- **Asynchronous settlement.** The *reserve* is synchronous (it gates admission), but the *settle/reconcile* ([§3](#3-the-estimate-vs-actual-problem)) happens after the response is already flowing back to the caller. Reconciliation is off the critical path; it must be reliable ([§3.5](#35-reservation-leaks-and-orphan-recovery)) but it need not be fast, so it never adds to user-visible latency.
- **Fast reject.** A rejected request should be rejected as early and cheaply as possible — the limiter runs before normalization, cache, and routing precisely so that rejection costs almost nothing ([§1](#1-purpose-why-request-count-limiting-is-the-wrong-meter)).

The budget the design commits to: **the limiter adds a single co-located store round-trip (or zero, when served from lease/cache) to the admission path, and nothing to the response path.** Everything above is in service of that sentence.

---

## 11. Metrics and Observability

The limiter is a policy engine, and a policy engine that cannot be observed cannot be tuned or trusted. All telemetry here feeds [13-observability](13-observability.md) and shares its high-cardinality, per-subject dimensioning. Key signals:

- **Utilization per subject/dimension.** For every limit, the fraction of allowance consumed over the window. This is the primary operational view: which teams/products/keys are near their ceilings, on which meter. Drives capacity planning and budget conversations.
- **Near-limit alerts.** Fire when a subject crosses its soft threshold (e.g. 80%) so operators and tenants get runway *before* the hard wall ([§6.2](#62-hard-vs-soft-limits)). The alert names the subject and dimension so it is actionable, not merely "something is throttling."
- **Rejection rate, by subject / dimension / limit.** How often each limit rejects, and *which* limit binds. A spike in rejections on `team:support / tokens` is a different story from a spike on the global backstop, and the metric must distinguish them. Sustained high rejection on an interactive product is an incident signal (possible Scenario-B-in-progress or a mis-set limit).
- **Estimate error distribution.** `actual − estimate` per (product, model), the accuracy of [§3.2](#32-estimating-output-tokens). Systematic over-estimation means wasted headroom and spurious rejections; systematic under-estimation means chronic overshoot. This metric is how the estimator is tuned, and it is unique to a token-aware limiter — a request limiter has nothing to measure here.
- **Overshoot / overspend.** For soft limits under leasing/sharding ([§5.4](#54-local-token-leasing-for-hot-keys)–[§5.5](#55-sharded-counters-for-the-global-backstop)), the actual amount admitted beyond the nominal limit. We *chose* to permit brief overshoot; we are obligated to measure it and confirm it stays within the tolerance we assumed — the [NFR-CORR-002](02-product-requirements.md#34-correctness-nfr-corr) overspend bound (target ≤ ~2%).
- **Reservation leak / orphan rate.** How many reservations hit their TTL unsettled ([§3.5](#35-reservation-leaks-and-orphan-recovery)) — a health signal for the settle path and for gateway/provider stability.
- **Fail-open activations.** How often, for how long, and for which limits the store-unavailable fallback ([§7](#7-fail-open-vs-fail-closed)) engaged. Every activation is a window of degraded enforcement and must be visible.
- **Limiter added latency.** The p50/p99 the limiter itself contributes ([§10](#10-latency-budget)), watched against its committed budget — the honesty check on the whole "cheap enough to not route around" promise.

The discipline matches [13-observability](13-observability.md): pay for cardinality deliberately (per-subject is the point; per-request-id is not), and instrument to answer *specific* questions — "who is about to breach?", "which limit is rejecting?", "is our estimator biased?", "did we overshoot?" — rather than emitting undifferentiated counters.

---

## 12. Design Tradeoffs and Alternatives

The full rationale for each choice belongs in the [decisions/](decisions/) ADRs; this section states the tradeoffs the design commits to, so they are visible in one place and can be argued with.

- **Token/cost meter over request-count meter.** *Chosen:* meter tokens and cost. *Gives up:* the simplicity of counting requests (a request is exact and known pre-call; tokens are estimated). *Why:* a request-count limiter does not protect the resource that actually exhausts and costs money ([§1](#1-purpose-why-request-count-limiting-is-the-wrong-meter)). Metering the wrong thing correctly is still wrong.

- **Reserve/settle over admit-and-count.** *Chosen:* reserve on estimate, reconcile on actual. *Gives up:* exactness at admission time; introduces over/under-reservation error and a settle path that must not leak. *Why:* enforcement must happen *before* the spend, and before the spend the true cost is unknowable ([§3](#3-the-estimate-vs-actual-problem)). The alternative — count only after the fact — cannot reject the request that exhausts the quota.

- **Token bucket over sliding window as the primary primitive.** *Chosen:* token bucket for hot-path smoothing (requests, tokens, cost), fixed window for calendar budgets. *Gives up:* the memory-exactness of a sliding log; accepts burst-shaped admission. *Why:* LLM traffic is bursty; the bucket's separate burst/sustained knobs fit it, and unifying all three hot-path meters on one atomic primitive massively simplifies the distributed implementation ([§4](#4-algorithms-buckets-windows-and-what-each-costs)).

- **Per-limit-type consistency posture over a single global one.** *Chosen:* strong consistency for hard ceilings, local leasing/sharding for soft limits. *Gives up:* uniform simplicity; forces the design to reason about two consistency regimes. *Why:* the cost of a brief overshoot differs by orders of magnitude between a monthly cost cap and a per-key RPS smoother, so a single posture is either too slow for the cheap case or too loose for the expensive one ([§5.3](#53-the-consistency-vs-latency-tradeoff)). This mirrors the state-model reasoning in [04-system-design](04-system-design.md).

- **Per-limit-type fail posture over global fail-open or fail-closed.** *Chosen:* fail-closed for hard ceilings, fail-open-to-local-cap for soft limits, escalating with outage duration. *Gives up:* the operational simplicity of one rule. *Why:* fail-open on a cost ceiling is an unbounded invoice; fail-closed on an interactive product is a self-inflicted outage. Neither is acceptable everywhere ([§7](#7-fail-open-vs-fail-closed)).

- **Reservations + priority for isolation over limits alone.** *Chosen:* partition the shared quota with guaranteed reservations and priority classes. *Gives up:* some raw utilization (reserved-but-idle capacity a lower-priority tenant cannot always fill). *Why:* limits bound totals but do not decide who wins contention; only partitioning makes Scenario B structurally impossible, which is the stated bar ([§9](#9-fairness-and-isolation)).

- **Degrade/queue as enforcement actions, not just reject.** *Chosen:* offer degrade (cheaper model via [08-routing-engine](08-routing-engine.md)) and queue (backpressure) alongside reject. *Gives up:* the simplicity of a binary allow/deny; adds coordination with routing. *Why:* rejecting an interactive customer to save budget is often the wrong trade when a cheaper answer would do, and rejecting a latency-tolerant batch job wastes work a short wait would have absorbed ([§6.4](#64-enforcement-actions)).

**Alternatives considered and declined** (expanded in [decisions/](decisions/)):

- **Purely local limiting, synced eventually for everything.** Rejected for hard ceilings: the fleet-multiplication problem ([§5.1](#51-why-local-counters-cannot-work)) means it cannot enforce a real ceiling. Retained only as the soft-limit and fail-open fallback, where its looseness is acceptable.
- **A dedicated external rate-limiting service (separate process/hop).** Rejected as the primary path: it adds a network hop to the hot path that the co-located store avoids, and it re-creates a single bottleneck without the sharding/leasing flexibility. The scripted shared store gives atomicity without the extra hop.
- **Pure post-hoc (retrospective) accounting with no reservation.** Rejected: it cannot reject before the spend, so it cannot prevent Scenario B — it can only report it after the money is gone.
- **A single strongly-consistent central counter for all limits.** Rejected: correct but too slow and too contended for soft, hot-key limits; the round-trip and bottleneck are unjustified where a brief overshoot is harmless.

---

*Next: [10-streaming](10-streaming.md) details the streaming stage whose per-chunk settlement and cancellation this limiter depends on, and [08-routing-engine](08-routing-engine.md) specifies the routing that budget-driven degradation hands off to. Distributed-state choices here are grounded in [04-system-design](04-system-design.md); budget and cost definitions are shared with [15-cost-tracking](15-cost-tracking.md); the rationale for each tradeoff above is recorded in [decisions/](decisions/). Return to the [README](../README.md).*
