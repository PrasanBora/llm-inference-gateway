# 04 — System Design

> **Status:** Design phase. This document is the detailed internal design of the LLM Inference Gateway. It refines [03-high-level-architecture](03-high-level-architecture.md) from a picture of boxes into a specification of how each box works, what state it holds, how it fails, and how requests thread through it. Where 03 answers *what the parts are*, this document answers *how they behave under concurrency, failure, and load*. It stops short of source code by deliberate policy: the artifacts here are module contracts, data-structure sketches, sequence diagrams, and config skeletons — the things that must be agreed before code, and that outlive any particular implementation language.
>
> **Audience:** The engineers who will implement the gateway, and reviewers who need to pressure-test the design before that implementation begins. This document assumes you have read 03 and are comfortable with distributed-systems vocabulary — backpressure, cancellation, consistency models, hot partitions. It is written to be argued with; every non-obvious choice names what it gives up and points at the decision record where the argument lives.

---

## Table of Contents

1. [Purpose and Relationship to 03](#1-purpose-and-relationship-to-03)
2. [Internal Module Decomposition](#2-internal-module-decomposition)
3. [The Request Context Object](#3-the-request-context-object)
4. [Concurrency and Execution Model](#4-concurrency-and-execution-model)
5. [State Management](#5-state-management)
6. [Configuration and Policy Propagation](#6-configuration-and-policy-propagation)
7. [Scaling Model](#7-scaling-model)
8. [Latency Budget Accounting](#8-latency-budget-accounting)
9. [The Degradation Ladder](#9-the-degradation-ladder)
10. [Extensibility Seams](#10-extensibility-seams)
11. [Key Design Tradeoffs](#11-key-design-tradeoffs)
12. [Summary](#12-summary)

---

## 1. Purpose and Relationship to 03

[03-high-level-architecture](03-high-level-architecture.md) established the two-plane shape of the system — a **data plane** that sits on the request path and a **control plane** that governs it — and named the pipeline stages that a request passes through. It is the map. This document is the terrain.

The high-level architecture makes three claims that this document is responsible for making *true*:

1. **The canonical form is the spine.** Every stage after normalization operates on one internal representation, and every stage before the provider adapter refuses to know which vendor will ultimately serve the request. This document specifies the contracts that enforce that ignorance.
2. **The request path is stateless.** No stage retains per-request state between requests; all durable or shared state lives in dedicated external services. This document specifies exactly which state is externalized, to which service, under which consistency model, and what happens when that service is unreachable.
3. **Each stage fails independently and observably.** A degradation in the cache does not take down routing; a config-store outage does not stop traffic. This document specifies the failure behavior of each stage and assembles those behaviors into a single ordered [degradation ladder](#9-the-degradation-ladder).

The method of this document is refinement, not repetition. Where 03 said "the routing engine selects a provider," this document says what the routing engine takes as input, what interface it exposes to the stage before it, what it emits, how long it is allowed to take (Section 8), and what it does when the policy that drives it is stale (Sections 6 and 9). If you find a claim here that contradicts 03, that is a defect in this document; if you find a claim in 03 that this document does not make operational somewhere, that is a gap in this document. Both should be filed.

A note on altitude: this document stays above the language and framework line. It says "the stage exposes a `handle(ctx) -> ctx` contract and must not block the event loop"; it does not say which language's async primitive implements that. The component-level design documents ([06-provider-abstraction](06-provider-abstraction.md) through [15-cost-tracking](15-cost-tracking.md)) go one level deeper into each stage. This document is the connective tissue between the architecture and those component designs — the place where the *interactions* between stages are pinned down.

---

## 2. Internal Module Decomposition

### 2.1 The pipeline as a chain of independent stages

The data plane is a **linear pipeline of stages** operating on a shared, mutable [request context object](#3-the-request-context-object) (hereafter `ctx`). Each stage is a unit that takes `ctx`, does one job, records its outcome and timing onto `ctx`, and hands `ctx` to the next stage. Cross-cutting facilities (observability, cost metering, config/policy, secrets) are not stages in the chain; they are **ambient services** that stages call into.

```
                             ┌─────────────────────── control plane (off request path) ──────────────────────┐
                             │  Config / Policy store   Secret manager   Telemetry sink   Cost ledger         │
                             └───────▲──────────▲───────────▲──────────────────▲────────────────▲─────────────┘
                                     │          │           │                  │                │
   client                           │ policy    │ secrets   │ spans/logs       │ token+cost     │ (ambient, called by any stage)
     │                              │ (cached)  │ (cached)  │                  │
     ▼                              │           │           │                  │
 ┌───────────┐  ┌──────────────┐  ┌─┴──────────┐  ┌────────┴─────┐  ┌──────────┴──┐  ┌───────────┐  ┌────────────────┐
 │  Ingress  │─▶│ Rate limiter │─▶│ Normalize  │─▶│ Semantic     │─▶│  Routing    │─▶│ Provider  │─▶│  Response       │
 │ HTTP/SSE  │  │ & budgets    │  │ → canonical│  │ cache        │  │  engine     │  │ adapter   │  │  egress /       │
 │  + auth   │  │ token-aware  │  │  form      │  │ lookup       │  │  (plan)     │  │ (attempt  │  │  stream pump    │
 └───────────┘  └──────────────┘  └────────────┘  └──────────────┘  └─────────────┘  │  loop)    │  └────────────────┘
      │                │                │               │                  │          └───────────┘         │
      │                │                │               │                  │               │                │
   parse/authn     admit/deny       vendor-free      hit → short-       ordered        vendor xlate,      SSE frames /
   principal       reserve budget   canonical req    circuit to        provider       retries, TO,       JSON body,
   resolved        (token estimate) built            egress            candidate      circuit-breaker,   final metering
                                                                       list           failover
```

Two structural rules govern the chain:

- **A stage may only read the parts of `ctx` its predecessors have populated, and may only write the parts the contract assigns to it.** This is the discipline that keeps stages swappable. The cache stage never touches `principal`; the router never re-parses HTTP. Violations are the beginning of the tangle the gateway exists to prevent.
- **Every stage is wrapped in the same envelope**: it opens a timing span, enforces its slice of the [deadline](#4-concurrency-and-execution-model), records its outcome (`ok | degraded | error`) onto `ctx.attempts`/`ctx.spans`, and translates any internal fault into a typed pipeline error rather than an unhandled exception. Because the envelope is uniform, *observability and failure isolation are properties of the pipeline framework, not of each stage's author remembering to add them.* This is the single most important structural decision in the data plane: correctness of the cross-cutting concerns is enforced by the harness, not by discipline.

The stages below are specified in the order a request meets them. Each entry gives **inputs**, **outputs**, **responsibilities**, the **contract it exposes to neighbors**, and its **failure behavior**. The failure behaviors are collected and ordered in Section 9.

### 2.2 Ingress (HTTP / SSE + authentication)

- **Inputs:** raw transport — an HTTP request, possibly requesting an SSE stream.
- **Outputs:** a `ctx` seeded with `request_id`, the raw request body, transport metadata, and a resolved `principal` (tenant, key id, scopes) — or a terminal `401/403` that never enters the pipeline.
- **Responsibilities:** terminate the connection; parse and bound the request (size limits, content-type); authenticate the caller by resolving the presented credential to a `principal`; attach the correlation id; decide streaming vs. unary from the request. Ingress does **not** understand model semantics — it does not know what "tokens" are. It is the boundary that turns bytes into an authenticated `ctx`.
- **Contract exposed downstream:** `ctx.principal` is present and trustworthy, or the request was rejected. Everything after ingress may assume authentication succeeded and never re-checks the credential. `ctx.stream = true|false` is fixed here and honored end to end.
- **Failure behavior:** authentication lookup is served from a **short-TTL in-process cache of validated keys** backed by the control plane; if the auth backend is unreachable, ingress **fails closed** for unknown credentials but honors cached-valid credentials until their TTL expires. Malformed or oversized requests are rejected at the door with a typed `4xx` and never consume downstream budget. Ingress is the only stage permitted to reject before a `ctx` fully exists.

### 2.3 Rate limiter and budgets (token-aware)

- **Inputs:** `ctx.principal`, the raw/parsed request enough to form a **token estimate** for the call (see note below on ordering).
- **Outputs:** an **admission decision** — admit, or reject with `429` and a `Retry-After` — plus a **budget reservation** recorded on `ctx.accounting` when admitted.
- **Responsibilities:** enforce request-rate and **token-rate** limits and spend **budgets** per principal/tenant/route. Because the meaningful unit is tokens, not requests, the limiter forms a *pre-flight estimate* of input tokens (cheap: length-based or a fast tokenizer) and reserves against it; the reservation is **reconciled** to the true count after the provider responds (Section 5.1). This is what "token-aware" costs: a reserve-then-reconcile protocol rather than a single decrement.
- **Contract exposed downstream:** if control reaches normalization, the request holds a budget reservation and is permitted to proceed. The reservation id is on `ctx` so later stages can reconcile or release it.
- **Ordering note:** the limiter runs *before* full normalization so that abusive or over-budget traffic is shed as early and as cheaply as possible — the gateway must not pay normalization/embedding/routing cost for a request it will reject. It therefore works from a coarse estimate, accepting some estimate error in exchange for shedding load at the cheapest possible point. That coarse estimate is a **conservative gate only** — it may decline to reject but never admits what the authoritative post-routing check would refuse, and the reservation against a hard ceiling is taken later with the target provider's own tokenizer ([ADR-0016](decisions/0016-two-phase-token-estimation.md)). The precise interaction (estimate model, reconciliation, sliding windows) is [09-rate-limiter](09-rate-limiter.md).
- **Failure behavior:** the limiter depends on a **shared counter store** (Section 5.1). If that store is slow or unreachable, the limiter faces the **fail-open vs. fail-closed** decision analyzed in Section 9.4. The design's default is **fail-open for rate, fail-closed for hard budget ceilings**, and the reasoning — you would rather briefly over-serve than black out all traffic, but you must never blow a spend cap — is given there. The limiter always emits its decision and the reason onto `ctx` so the choice is observable after the fact.

### 2.4 Normalization (to canonical form)

- **Inputs:** the raw provider-shaped request body (the gateway speaks multiple *inbound* dialects, e.g. an OpenAI-style chat body) and `ctx.principal`.
- **Outputs:** `ctx.canonical` — the single internal representation of the request: messages, model *intent* (capability/quality/cost hints rather than a hard vendor model id), tool declarations, generation parameters, modality, and stream flag — plus a `ctx.cache_key_material` derived from it.
- **Responsibilities:** translate the inbound dialect into the vendor-neutral canonical form that every later stage consumes; validate it; compute the normalized material used for caching and routing. **This stage is the spine's origin.** Everything before it is transport and admission; everything after it is pure canonical processing. If the canonical form is wrong or lossy here, every downstream stage is wrong.
- **Contract exposed downstream:** `ctx.canonical` is complete, validated, and vendor-free. No later stage parses the raw body again; the raw body is retained only for debugging and is not authoritative after this point. The canonical schema is owned by [06-provider-abstraction](06-provider-abstraction.md); this document treats it as a fixed contract.
- **Failure behavior:** normalization is **pure and in-process** — it has no network dependency and therefore cannot be "degraded" by an external outage, only by a malformed request, which it rejects with a typed `4xx`. Its failure mode is a *validation* failure, not an *availability* failure, which is why it is placed on the fast in-memory path (Section 8).

### 2.5 Semantic cache

- **Inputs:** `ctx.canonical`, `ctx.cache_key_material`, and the caller's cache policy (may-cache, must-not-cache, freshness class) from `ctx.principal`/policy.
- **Outputs:** on hit, `ctx.cache = HIT` and `ctx.response` populated — the pipeline short-circuits to egress. On miss, `ctx.cache = MISS` and control continues to routing. Records the similarity score and the tier that produced the outcome.
- **Responsibilities:** avoid the call entirely when a semantically equivalent prior response exists. Two-tier: an **exact/normalized-hash tier** (fast, in-process or a hot key-value lookup) and a **semantic tier** (embed the request, query a vector index for nearest neighbors above a similarity threshold, verify). The correctness floor — a false-positive hit returns a confidently wrong answer — means the semantic tier must be conservative and *never* serves requests marked must-not-cache or requiring freshness. Full design in [07-cache-design](07-cache-design.md).
- **Contract exposed downstream:** a cache MISS leaves `ctx` unchanged except for the recorded outcome, so routing sees exactly what it would have seen with no cache present. A cache HIT is indistinguishable to the client from a fresh response except for a `cache` telemetry attribute and lower latency. Caching is **transparent and removable** — the pipeline is correct with the cache stage deleted.
- **Failure behavior:** the cache is a **pure accelerator and always fails open** — an unreachable cache store, an embedding timeout, or a vector-index error is treated as a MISS, never as an error. This is a hard invariant: *the cache can never fail the request.* A cache subsystem that could take down traffic would violate the reason it exists (cost reduction) by trading it for reliability loss. The embedding call for the semantic tier is bounded by a tight deadline (Section 8); if it does not return in budget, the request proceeds as a miss.

### 2.6 Routing engine

- **Inputs:** `ctx.canonical` (especially model intent and required capabilities), the active **routing policy** (from the config/policy cache), live **provider health** signals (from circuit-breaker state, Section 5.2), and cost/latency data.
- **Outputs:** `ctx.route` — an **ordered list of provider candidates** (a *plan*, not a single pick), each candidate being a concrete `(provider, vendor_model, endpoint/region)` triple, annotated with why it was chosen and its position in the failover order.
- **Responsibilities:** turn "I want a model with capability X at quality/cost tier Y" into a concrete, ordered set of places to try, honoring policy (allow/deny lists, pinning, cost ceilings, data-residency) and avoiding providers currently known-unhealthy. The router **decides**; it does not **call**. Producing an ordered *plan* rather than a single target is what makes failover (Section 2.7) a data-plane concern rather than a router re-entry. Full design in [08-routing-engine](08-routing-engine.md).
- **Contract exposed downstream:** `ctx.route` is a non-empty ordered candidate list, each candidate independently sufficient for the provider adapter to execute without consulting policy again. If no candidate satisfies the constraints, the router emits a typed `no_viable_route` error rather than an arbitrary pick — *silently downgrading past a policy constraint is a correctness violation.*
- **Failure behavior:** the router is **in-process and deterministic given its inputs**; it does not make network calls on the request path (health and policy are read from local caches). If policy is stale it uses **last-known-good** (Section 6); if health signals are missing it treats providers as healthy (optimistic) and lets the circuit breaker catch failures at call time. Its own failure mode is `no_viable_route`, which is a *policy* outcome, not an availability outcome.

### 2.7 Provider adapters (vendor translation + reliability loop)

This is the only stage that touches the network to a provider, and it is the most internally complex. It is best understood as an **attempt loop over the router's candidate plan**, wrapping a thin per-vendor translation core.

- **Inputs:** `ctx.canonical`, `ctx.route` (the ordered candidate list), the relevant provider **secret** (fetched from the secret cache, never from `ctx`), and per-route reliability policy (timeouts, retry budget).
- **Outputs:** `ctx.response` (unary body or an attached stream handle), the **true token counts** for reconciliation, and a fully populated `ctx.attempts` history — one entry per attempt across candidates.
- **Responsibilities**, decomposed into two nested concerns:
  - **Translation core (per vendor):** map `ctx.canonical` → the vendor's wire request; map the vendor's wire response (or SSE frames) → canonical response. This is the *only* code that knows a vendor exists. It is stateless and pure over a single call. New providers are added here and nowhere else (Section 10).
  - **Reliability wrapper (vendor-agnostic):** for each candidate in order — apply the **timeout/deadline**, execute the call, and on a *retryable* failure apply **bounded retry with jittered backoff**; consult and update the **circuit breaker** for that candidate ([12-circuit-breaker](12-circuit-breaker.md)); on exhaustion or an open circuit, **fail over** to the next candidate ([11-failover](11-failover.md)). Retries and failover are coordinated so a retry storm cannot form and so a non-idempotent streamed call is not blindly replayed.
- **Contract exposed downstream:** on success, `ctx.response` is in canonical form — egress does not know which vendor served it. On total failure, a typed `upstream_exhausted` error carrying the full attempt history. The reliability wrapper's guarantee to egress is: *either a canonical response, or a typed error with a complete, observable account of everything that was tried and why.*
- **Failure behavior:** this stage is *designed* to absorb provider failure — that is its purpose. Per-candidate: timeout → classify → maybe retry (bounded) → circuit accounting → failover. Cross-candidate: exhaust the plan, then surface `upstream_exhausted`. The critical correctness rules are (a) **only retry idempotent, non-partially-emitted work** — once a stream has emitted tokens to the client, it cannot be transparently retried (Section 4.4, [10-streaming](10-streaming.md)); and (b) **respect the request deadline across the whole loop**, so failover never turns a 2-second timeout into a 20-second one by trying ten candidates serially past the deadline.

### 2.8 Response egress / stream pump

- **Inputs:** `ctx.response` (unary or stream handle), `ctx.accounting`.
- **Outputs:** bytes to the client — a JSON body, or a pumped SSE stream — and, as a side effect, the **final metering and reconciliation** events.
- **Responsibilities:** serialize the canonical response into the dialect the client requested; for streams, **pump** provider frames to the client with backpressure and cancellation (Section 4.4); on completion, emit the true token counts to reconcile the budget reservation (Section 2.3) and to the cost ledger (Section 5.6); populate the cache asynchronously if the response is cacheable (a *write-behind*, never on the client's critical path).
- **Contract exposed to the client:** the client receives the dialect it asked for; it never sees canonical form or vendor form directly.
- **Failure behavior:** a client that disconnects mid-stream triggers **cancellation propagation** upstream to stop paying for tokens (Section 4.3). Metering emission is **best-effort and asynchronous** — if the telemetry sink is down, the request still succeeds and the meter event is buffered/dropped per policy (Section 9.3); *metering never fails a served request.* Cache write-behind failures are logged and ignored.

### 2.9 The ambient (cross-cutting) services

These are not in the chain; every stage may call them. They are specified as state in Section 5 and propagation in Section 6, so here only their *contract to the stages*:

| Ambient service | Contract to stages | If unavailable |
|---|---|---|
| **Observability** (spans, logs, metrics) | Stages open/close spans and emit metrics through a non-blocking sink. | Buffer then drop; **never blocks or fails a request** (Section 9.3). |
| **Cost metering / ledger** | Egress emits token+price events; asynchronous. | Buffer then drop/reconstruct-from-logs; best-effort. |
| **Config / policy store** | Stages *read from a local cached snapshot*, never call the store on the path. | Serve **last-known-good** (Section 6). |
| **Secret manager** | Adapter fetches provider keys from a short-TTL local cache. | Serve cached secret until TTL; then fail the affected provider closed. |

The uniform rule across all four: **no ambient service is ever a synchronous dependency on the request's critical path.** They are read from local caches (config, secrets) or written to asynchronously (telemetry, metering). This is what makes "each stage fails independently" achievable — the request path's only hard synchronous external dependencies are the shared counter store (limiter), the cache store (fail-open), and the provider itself.

---

## 3. The Request Context Object

The `ctx` object is the in-flight state of a single request as it moves through the pipeline. It is created at ingress, mutated by each stage under the read/write discipline of Section 2.1, and discarded at egress. **It is the only per-request state in the data plane, it lives entirely in memory for the life of one request, and it is never shared between requests or persisted.** Its existence is what allows the request path to be stateless *between* requests while still carrying rich state *within* one.

Presented as a pseudo-schema (types are illustrative; the authoritative schema for `canonical` lives in [06-provider-abstraction](06-provider-abstraction.md)):

| Field | Type (sketch) | Written by | Read by | Purpose |
|---|---|---|---|---|
| `request_id` | uuid | Ingress | all + telemetry | Correlation id; the join key across every log, span, meter event. |
| `received_at` | timestamp | Ingress | egress, telemetry | Wall-clock start; basis of end-to-end latency. |
| `deadline` | monotonic instant | Ingress | all stages | Absolute time by which the request must complete; threaded through every stage (Section 4.5). |
| `stream` | bool | Ingress | cache, adapter, egress | Unary vs. SSE; fixed at ingress, honored end to end. |
| `principal` | `{tenant, key_id, scopes, policy_ref}` | Ingress (auth) | limiter, cache, router | Who is calling; drives limits, budgets, routing policy, cache policy. |
| `raw_request` | bytes / parsed dialect | Ingress | normalization | Inbound provider-dialect body; non-authoritative after normalization. |
| `canonical` | `CanonicalRequest` | Normalization | cache, router, adapter | The spine: vendor-free request. Everything after normalization consumes this. |
| `cache_key_material` | `{hash, embedding?}` | Normalization / cache | cache | Exact-hash and (lazily) embedding used for lookup. |
| `cache` | `MISS \| HIT{score, tier, source_id}` | Cache | egress, telemetry | Outcome of the cache stage; HIT short-circuits to egress. |
| `route` | `[Candidate{provider, model, region, reason}]` | Router | adapter | Ordered failover plan; non-empty or router errored. |
| `attempts` | `[Attempt{candidate, start, end, outcome, http_status, error_class, retry_n}]` | Adapter | egress, telemetry | Full history of every provider attempt — the audit trail for failover and post-hoc debugging. |
| `response` | `CanonicalResponse \| StreamHandle` | Adapter | egress | The result, in canonical form (or a live stream handle). |
| `accounting` | `{reservation_id, est_input_tokens, true_input_tokens?, output_tokens?, price_snapshot, cost?}` | Limiter (reserve) → adapter/egress (reconcile) | limiter, egress, ledger | Token/cost accounting; reserve-then-reconcile (Sections 2.3, 5.1). |
| `spans` | `[Span{stage, start, end, status}]` | every stage (via envelope) | telemetry | Per-stage timing and status; the latency-budget ledger (Section 8) at runtime. |
| `policy_snapshot_version` | monotonic int | Ingress/router | telemetry | Which config version served this request (Section 6); makes "was this decided under stale policy?" answerable. |
| `degradations` | `[{stage, kind, reason}]` | any stage | egress, telemetry | Record of every fail-open / last-known-good / best-effort event taken while serving this request (Section 9). |

Design properties worth stating explicitly:

- **`ctx` is append-mostly.** Stages add their outputs; they rarely mutate a predecessor's fields (the reservation reconciliation in `accounting` is the notable exception, and it is additive — filling in true counts, not rewriting estimates). This makes the object easy to reason about and cheap to snapshot for a trace.
- **`degradations` is a first-class field, not an afterthought.** Every time a stage takes a fallback path (cache-as-miss on error, last-known-good policy, fail-open limit, dropped meter event), it appends to `degradations`. This turns the [degradation ladder](#9-the-degradation-ladder) from a design-doc concept into a per-request observable: you can query "how many requests were served under a fail-open limiter last hour?" directly.
- **`ctx` never holds a secret.** Provider keys are fetched by the adapter from the secret cache at call time and held only in the local call scope. Putting a secret on `ctx` would risk it into logs and traces; the schema forbids it.
- **The presence of `deadline` and `policy_snapshot_version` on `ctx`** is what lets Sections 4 and 6 be *enforced* rather than *hoped for* — the deadline is data the pipeline framework checks between stages, and the version is stamped on every telemetry record.

---

## 4. Concurrency and Execution Model

### 4.1 The workload shape dictates the model

A single gateway instance's job is overwhelmingly **I/O-bound waiting**, not CPU-bound compute. For a typical request, the instance spends single-digit milliseconds of its own CPU (parse, normalize, hash, route) and then **hundreds to thousands of milliseconds waiting on a provider** to generate tokens. Streaming requests extend this: the instance may hold a connection open for tens of seconds, doing almost nothing but shuttling frames. The concurrency question is therefore not "how do we parallelize compute" but "how do we hold tens of thousands of mostly-idle in-flight requests per instance without a thread parked on each."

### 4.2 Thread-per-request vs. async event loop

| Dimension | Thread-per-request (blocking) | Async event loop (non-blocking) |
|---|---|---|
| Cost per idle in-flight request | One OS thread (~MB stack + scheduler pressure) | One task/continuation (~KB) |
| Concurrent streams per instance | Hundreds to low thousands before thread exhaustion | Tens of thousands, bounded by memory and fds |
| Backpressure | Implicit via thread pool saturation (blunt) | Explicit, first-class (Section 4.3) |
| Cancellation | Hard — interrupting a blocked thread is coarse | Natural — cancel a task, unwind awaits |
| Mental model / debuggability | Simple stacks; easy to read | Harder stacks; needs structured concurrency |
| CPU parallelism for the rare compute burst | Free (many threads) | Needs an explicit offload pool |

For a workload that is "hold many connections, each mostly waiting," the async model is the correct default: it makes the dominant cost (an idle in-flight request) cheap, and it makes the two hardest streaming problems — backpressure and cancellation — *first-class primitives* rather than things bolted on. Thread-per-request pays a thread to do nothing on every in-flight stream and makes cancellation coarse, which is exactly wrong for a token-metered streaming proxy where "cancel promptly to stop paying" is a product requirement.

**Recommended direction:** a **non-blocking, async event-loop execution model** with a **small bounded worker pool for genuinely CPU-bound offloads** (tokenizer runs for estimation, embedding computation if done in-process, response serialization for large bodies). The event loop owns the I/O and the waiting; the offload pool absorbs the rare CPU spike so it cannot stall the loop. What this gives up is stack simplicity and the freedom to write naive blocking code anywhere — every stage must be non-blocking or explicitly offloaded, which is a real discipline cost and a real source of bugs (one accidental blocking call stalls every request on that loop). That tradeoff, and the alternative of a hybrid virtual-thread model, is recorded in **[ADR-0011](decisions/0011-async-execution-model.md)** and is the reason the stage contract in Section 2.1 is phrased as "must not block the event loop."

### 4.3 Backpressure

Backpressure exists in two places and must be handled in both:

- **Client slower than provider (egress backpressure).** During a stream, the provider may emit tokens faster than a slow client can consume them. The stream pump (Section 2.8) must **not** buffer unboundedly — that is an OOM waiting to happen across thousands of streams. Instead it propagates backpressure to the source: when the client's write buffer is full, the pump stops reading from the provider, which (for HTTP/2 or a bounded read) slows or pauses provider generation. The async model makes this natural — a full sink simply stops the await from completing. What this gives up: a very slow client can hold a provider connection (and its cost) open longer; the mitigation is the request deadline (Section 4.5), which caps that duration.
- **Load shedding at ingress (admission backpressure).** When an instance approaches its concurrency ceiling (in-flight count, memory, or event-loop lag crossing a threshold), it must **shed at the door** — reject new requests with `503`/`429` and `Retry-After` — rather than accept work it cannot serve within deadline. Admitting past capacity converts a throughput problem into a latency-and-timeout problem for *every* in-flight request. The limiter stage (Section 2.3) enforces per-principal fairness; this instance-level shedding is a separate, blunter safety valve that protects the instance itself.

### 4.4 Cancellation propagation

Cancellation is a first-class flow, not an error. Its sources: the **client disconnects** (closed socket / SSE abort), or the **request deadline elapses** (Section 4.5). Either must propagate *upstream through the pipeline to the provider call* and cause it to be aborted, because an un-cancelled provider call keeps generating billable tokens for a response no one will read. This is the concrete mechanism behind the product requirement "the user navigated away — stop paying."

```
client closes socket ──▶ egress detects EOF on write
        │
        ▼
  cancel(ctx)  ──▶ stream pump stops reading
        │
        ▼
  provider call task cancelled ──▶ upstream HTTP/SSE connection aborted
        │
        ▼
  attempt recorded as `cancelled`, budget reservation released,
  partial token count metered (you pay for what was generated, no more)
```

Rules: cancellation is **cooperative and prompt** — every await point in the provider path is a cancellation point; a cancelled stream is recorded as `cancelled` (not `error`) in `ctx.attempts`; and a cancelled call is **never retried or failed over** — cancellation is a terminal intent from the client, not a provider fault. Partial output already streamed is metered as generated; you charge for tokens produced, and cancellation's value is that it stops production immediately. Streaming-specific cancellation and partial-failure handling is detailed in [10-streaming](10-streaming.md).

### 4.5 Timeouts and deadlines threaded through the pipeline

The gateway uses an **absolute deadline**, not per-hop relative timeouts, as its primary time-bound. At ingress, `ctx.deadline = received_at + budget(route_class)`. This single instant is threaded through every stage and every provider attempt. The advantages over independent per-stage timeouts:

- **Failover cannot exceed the promise.** The adapter's attempt loop checks `now < ctx.deadline` before each candidate. Trying candidate #4 is only permitted if there is deadline left; otherwise the loop stops and surfaces `upstream_exhausted`. This is what prevents "3 retries × 4 candidates × 5s each = 60s" from a request the caller was told would take at most 5s. Per-hop timeouts, in contrast, *compose* and blow the end-to-end promise.
- **Every downstream call inherits a shrinking budget.** The provider call is given `min(per_call_timeout, ctx.deadline - now)`, so the last legal attempt gets exactly the time remaining and not a millisecond of over-promise.
- **The deadline is the backstop for backpressure and slow clients** (Section 4.3): a stream that outlives its deadline is cancelled.

The tradeoff: absolute deadlines require a consistent monotonic clock reference within an instance (trivial — one process) and make "how much time is left" a value every stage must respect, which is more discipline than "set a timeout and forget it." It is the right trade for a system whose core promise is bounded, predictable latency. Per-stage relative timeouts still exist as *inner* bounds (e.g. the cache embedding call's tight sub-budget in Section 8), but they are always clamped to never exceed the remaining deadline.

---

## 5. State Management

The governing principle, restated from 03 and made precise here: **the request path is stateless between requests; all state that must survive a request, be shared across instances, or be consistent across the fleet lives in a dedicated external service.** A gateway instance can be killed mid-flight and replaced, and the only loss is the in-flight `ctx` objects it held (those requests fail and are retried by clients) — no durable or shared state is lost, because none lived in the instance.

What is stateful is enumerated below, each with **what it holds**, its **consistency model**, and **why** that model is the right one. The consistency choices are the heart of this section: they are where the availability-vs-consistency tension named in 01 §11 gets resolved per state type.

### 5.1 Shared counters — rate limits and budgets

- **Holds:** per-principal/tenant/route rolling token and request counters, and per-budget spend reservations and reconciled actuals.
- **Where:** a fast shared store (e.g. an in-memory data store with atomic ops / Lua-style server-side scripts), sharded by principal.
- **Consistency:** **strong per key, eventual across keys.** A single principal's counter must be atomically read-modify-written so two instances cannot both admit a request that together breaches the limit — the decrement/reserve is a single atomic server-side operation. Across *different* principals there is no cross-key transaction; each key is independent.
- **Why:** the resource being protected (a shared token quota, a spend cap) is exactly the thing you cannot afford to double-count under concurrency, so within one principal you pay for strong atomicity. But you never need a global transaction across principals, so you shard for scale and keep atomicity local to a key. The **reserve-then-reconcile** protocol (estimate at admission, true-up at egress) is what makes token-awareness possible without knowing the output length in advance; it briefly over-reserves and corrects, which is the safe direction (over-reserve slightly rather than over-admit). Hot-key concern for a single very hot principal is addressed in Section 7.3. Full design: [09-rate-limiter](09-rate-limiter.md).

### 5.2 Circuit-breaker / provider-health state

- **Holds:** per-provider (per-candidate) rolling error rates, open/half-open/closed state, and cooldown timers.
- **Where:** primarily **per-instance in memory**, optionally **gossiped/aggregated** through a shared store for fleet-wide awareness.
- **Consistency:** **eventual, and deliberately so.** Each instance forms its own view from its own observed failures; a shared aggregate (if used) converges over seconds.
- **Why:** circuit-breaking is a *statistical, local* decision — "am I seeing enough failures to stop trying this provider?" A stale-by-seconds view is perfectly acceptable and even desirable: forcing strong consistency on breaker state would put a synchronous shared read on the hot path (Section 8 forbids it) to protect against a failure mode (a few instances tripping slightly out of sync) that is benign. The cost of eventual consistency here is that different instances may briefly disagree about a provider's health; that disagreement is self-correcting and cheap. Full design: [12-circuit-breaker](12-circuit-breaker.md).

### 5.3 Cache store (exact tier)

- **Holds:** normalized-request-hash → canonical response, with TTLs and freshness metadata.
- **Where:** a shared key-value store (hot, in-memory-class).
- **Consistency:** **eventual; correctness does not depend on it.** A stale or missing entry is a cache miss, which is always safe. Writes are write-behind from egress.
- **Why:** the cache is a pure accelerator (Section 2.5). Strong consistency would buy nothing — the fallback for *any* inconsistency (missing, stale, unreachable) is "make the call," which is always correct, only slower/costlier. Spending latency to make an accelerator strongly consistent is a category error. See [07-cache-design](07-cache-design.md).

### 5.4 Vector index (semantic tier)

- **Holds:** embeddings of prior requests → response ids, for nearest-neighbor lookup.
- **Where:** a vector index/service.
- **Consistency:** **eventual, and lossy-tolerant.** A newly cacheable response may not be queryable for a short indexing lag; that only means a near-term semantic hit is missed — again, a safe miss.
- **Why:** identical to 5.3 — it accelerates, never gates. The additional wrinkle is the *correctness floor*: a false-positive nearest neighbor returns a wrong answer, so the risk here is not consistency but the **similarity threshold and verification**, which is a design parameter in [07-cache-design](07-cache-design.md), not a consistency property.

### 5.5 Config / policy store

- **Holds:** routing policies, rate/budget limits, cache policies, provider registry, model price tables — the control-plane truth.
- **Where:** a versioned config store (the control plane's system of record), *read into a local in-process snapshot on every instance*.
- **Consistency:** **strong at the store, eventual at the edge, with explicit last-known-good.** The store is the authoritative versioned truth; each instance holds a cached snapshot refreshed on a watch/poll, so at any instant instances may be a few seconds behind the store or behind each other. `ctx.policy_snapshot_version` records which version served each request.
- **Why:** policy is read on *every request* by the limiter, cache, and router — it *cannot* be a synchronous per-request fetch (that would put a network hop on the hot path, Section 8). So it must be edge-cached, which makes it eventually consistent by construction. The critical property is not freshness but **availability under store outage**: an instance must keep serving on its last snapshot if the store is unreachable (Section 6). Bounded staleness (seconds) on a policy change is an acceptable price; a config-store outage stopping all traffic is not. See Section 6 for the full propagation protocol.

### 5.6 Secrets

- **Holds:** provider API keys and other spend-authority credentials.
- **Where:** a dedicated secret manager; fetched into a **short-TTL encrypted in-process cache** at the adapter.
- **Consistency:** **strong at the manager, short-TTL cache at the edge, fail-closed on the affected provider after TTL.**
- **Why:** secrets are high-value and rotate; a stale key means failed provider calls, so the edge cache TTL is short (rotation propagates within that TTL). Unlike config, a missing secret cannot fail open — you cannot invent a credential — so after the cache TTL expires with the manager unreachable, calls to *that provider* fail closed while other providers (whose secrets are still cached) keep working. This scopes a secret-manager outage to a slowly-widening blast radius rather than an instant total one. Secrets never touch `ctx` (Section 3). See [14-security](14-security.md).

### 5.7 Telemetry and cost ledger

- **Holds:** spans, logs, metrics; and the durable token+cost event stream for attribution.
- **Where:** async sinks — a telemetry backend and a cost ledger/warehouse.
- **Consistency:** **eventual and best-effort; never on the critical path.**
- **Why:** observability and metering describe the request; they do not decide it. Making them synchronous would let a telemetry outage fail live traffic — an unacceptable coupling. They are written through non-blocking buffered emitters; under sink outage they buffer then drop per policy (Section 9.3), and cost can be partially reconstructed from request logs. The one honest cost of this choice: a telemetry outage produces a gap in the cost/usage record. That is preferable to that outage producing a gap in *service*. See [13-observability](13-observability.md), [15-cost-tracking](15-cost-tracking.md).

### 5.8 State summary

| State | Store | Consistency | On dependency outage | Doc |
|---|---|---|---|---|
| Rate/budget counters | Shared atomic store, sharded | Strong per key, eventual across keys | Fail-open (rate) / fail-closed (hard cap) | 09 |
| Circuit-breaker health | Per-instance + optional gossip | Eventual (by design) | Local view continues | 12 |
| Cache (exact) | Hot KV store | Eventual | Treat as miss (fail-open) | 07 |
| Vector index (semantic) | Vector service | Eventual, lossy-tolerant | Treat as miss (fail-open) | 07 |
| Config / policy | Versioned store → edge snapshot | Strong at store, eventual at edge | Last-known-good snapshot | 06/08 |
| Secrets | Secret manager → short-TTL cache | Strong at manager, TTL at edge | Cached until TTL, then fail-closed per-provider | 14 |
| Telemetry / cost ledger | Async sinks | Eventual, best-effort | Buffer then drop | 13/15 |

The pattern across the table: **strong consistency exactly where double-counting or over-spend is unacceptable (per-principal counters, the source-of-truth stores), eventual everywhere the fallback is safe (accelerators, health, edge caches), and never a synchronous critical-path dependency for anything describing the request rather than deciding it.**

---

## 6. Configuration and Policy Propagation

Config and policy are the control plane's product and the data plane's input. The propagation design has one non-negotiable requirement: **a config-store outage must not stop or corrupt live traffic.** Everything below follows from that.

### 6.1 The propagation path

```
   author edits policy ─▶ validate ─▶ commit as new immutable version N  (control plane, off path)
                                             │
                                             ▼
                              ┌──────────────────────────────┐
                              │  Config store (system of      │
                              │  record; versioned, strong)   │
                              └───────────────┬───────────────┘
                                   watch / poll (seconds)
                    ┌───────────────┬─────────┴────────┬───────────────┐
                    ▼               ▼                  ▼               ▼
              instance A        instance B         instance C      instance D
           local snapshot vN  snapshot vN       snapshot vN-1    snapshot vN
           (in-process, read on every request; last-known-good retained)
```

- **Versions are immutable and monotonic.** A policy change produces a *new* version, never a mutation of the current one. `ctx.policy_snapshot_version` stamps every request with the version that served it, so any decision (a route, a limit rejection) is forensically attributable to a specific policy revision.
- **Instances hold a local in-process snapshot** and read *only* from it on the request path — the limiter, cache, and router never call the config store synchronously. The snapshot is refreshed by a background **watch (preferred) or bounded poll**, so propagation is eventual with a bound of seconds.
- **Validation happens at commit, in the control plane.** A malformed or self-contradictory policy (e.g. a route referencing a decommissioned provider) is rejected before it becomes a version, so instances never load a poison snapshot. Defense in depth: an instance that somehow receives a snapshot it cannot parse **rejects the update and keeps its prior good snapshot**, logging loudly.

### 6.2 Hot reload

Snapshot refresh is **atomic pointer swap**, not in-place mutation: the background refresher builds the new snapshot fully, validates it, then swaps a single reference that new requests read. In-flight requests continue on the snapshot they started with (they captured the version at ingress/routing), so a reload never changes policy *underneath* a request mid-pipeline. This gives consistent per-request policy and lock-free reads on the hot path.

### 6.3 Stale / last-known-good handling

The behavior when the config store is unavailable is the whole point:

| Situation | Behavior |
|---|---|
| Store reachable, new version present | Refresh snapshot, atomic swap, new requests use vN. |
| Store unreachable, instance has a snapshot | **Continue serving on last-known-good indefinitely.** Emit a "config staleness" metric and mark it in telemetry; do **not** fail requests. |
| Store unreachable, instance is *newly started* with no snapshot | **Fail readiness (do not accept traffic).** A fresh instance has no safe policy to serve under; it must not come up serving a default that could violate limits or route to a denied provider. It waits, unready, until it can fetch a snapshot. |
| New version is invalid | Rejected at commit; if it somehow reaches an instance, the instance keeps its prior snapshot. |

The asymmetry between a *running* instance (serves stale happily) and a *starting* instance (refuses to serve without a snapshot) is deliberate: a running instance already proved it had valid policy and staleness is safer than an outage; a cold instance has no such proof and a wrong default could over-spend or breach a residency policy. Last-known-good is thus a property of *continuity*, not a fallback default baked into the binary. This staleness behavior is one rung of the [degradation ladder](#9-the-degradation-ladder) (Section 9.2).

---

## 7. Scaling Model

### 7.1 Horizontal scale-out on a stateless path

Because the request path holds no shared state between requests (Section 5), gateway instances are **interchangeable and independently scalable**. Scaling is: add instances behind a load balancer; they need no coordination with each other, no sticky sessions, and no shared in-process state. An instance is fungible — the LB can route any request to any instance, and instances can be added, drained, or killed on demand. This is the direct payoff of the statelessness invariant: **scaling the data plane is a horizontal, coordination-free operation**, and it is the reason 03 insisted the path be stateless.

Instances are, however, **connection-heavy, not CPU-heavy** (Section 4.1). The scaling signal is therefore *in-flight request/stream count, memory, and event-loop lag* — not primarily CPU. Autoscaling on CPU alone would under-provision a fleet drowning in idle-but-open streams. The right signals are concurrency and loop-latency; CPU is secondary.

### 7.2 Where the shared state limits scale-out

Statelessness of the *path* does not make the *system* infinitely scalable, because the shared stores (Section 5) are the real scaling frontier. Adding gateway instances adds load to:

- the shared counter store (every admitted request does an atomic op),
- the cache/vector stores (every request does a lookup),
- the config store (bounded — watches, not per-request),
- the telemetry/ledger sinks (async, but volume scales with traffic).

So the data plane scales trivially; the **shared stores are where capacity planning actually happens.** This is the honest limit of "just add instances."

### 7.3 Hot partitions for shared counters

The sharpest scaling hazard is a **hot key in the counter store**: a single very high-volume principal whose rate/budget counter becomes a serialization point, because per-key atomicity (Section 5.1) means every request for that principal contends on one key on one shard. Mitigations, in order of preference:

- **Local token-bucket pre-admission with periodic shared reconciliation.** Each instance is lent a slice of the principal's budget locally, admits against the local slice without touching the shared store per request, and reconciles the shared counter periodically. This trades exactness (brief, bounded over-admission across the fleet) for removing the per-request hot-key round trip. It is the standard resolution and is the default for high-volume principals; the bound on over-admission is a tunable in [09-rate-limiter](09-rate-limiter.md).
- **Key sharding / fan-out** for a single principal's counter across sub-keys, summed on read — helps write contention at the cost of read complexity.

The tradeoff is stated plainly: perfectly exact global rate limiting requires a per-request synchronous shared decrement, which cannot scale for a hot principal; the design accepts *bounded* inexactness (a few percent transient over-admission) to keep the hot path off the shared store. This is the availability-vs-consistency tension of 01 §11 landing on the "slightly-eventual, highly-available" side for the *hot* case, while keeping strong per-key atomicity for the normal case.

### 7.4 Cache sizing

The cache's value is a hit-rate function, and hit rate is a function of working-set coverage. Sizing questions: what fraction of the request distribution is semantically repetitive (drives achievable hit rate), what TTL keeps entries fresh without evicting still-valuable ones, and what memory the hot exact-tier can afford. The vector index scales with the number of distinct cached prompts and carries its own memory/latency curve. Under-sizing silently erodes hit rate (and thus the cost savings that justify the cache) without any failure; it is a *silent* scaling concern, which is why cache hit rate is a first-class monitored metric ([07-cache-design](07-cache-design.md), [13-observability](13-observability.md)).

### 7.5 Where bottlenecks appear, in likely order

1. **The providers themselves** — upstream rate limits and latency are the dominant real-world constraint; the gateway's failover and limiting exist precisely because this is the first wall.
2. **The shared counter store under a hot principal** (Section 7.3).
3. **The vector index** for the semantic cache tier under high distinct-prompt volume.
4. **Per-instance connection/memory ceilings** for very high concurrent-stream counts (Section 4.3) — solved by adding instances.
5. **Telemetry/ledger sink throughput** at very high request rates — solved by async buffering and sampling, and it degrades to dropped observability, never to dropped service.

The gateway's own CPU is deliberately *not* on this list near the top; the design keeps per-request compute small (Section 8) so the instance stays I/O-bound and the bottlenecks are the shared services, which scale independently.

---

## 8. Latency Budget Accounting

### 8.1 The overhead promise

The gateway's core constraint (01 §11) is that its own overhead must be small enough that routing through it is a non-decision. The provider call dominates end-to-end time (hundreds to thousands of ms). The gateway's job is to add a **small, bounded, mostly-in-memory overhead** around that call. The budget below is a design target for **gateway-added overhead on a cache-miss unary request**, exclusive of provider time.

### 8.2 Per-stage budget (target, cache-miss path)

| Stage | Budget (target) | Nature | Notes |
|---|---|---|---|
| Ingress parse + authn | ~0.5–1 ms | In-memory (auth cache hit) | Auth from local validated-key cache; a cache miss adds a control-plane round trip and is the exception, not the norm. |
| Rate limiter admission | ~0.5–2 ms | **One shared-store round trip** (or 0 on local-slice path, §7.3) | The limiter's atomic op is the *one* shared-state hop the fast path may pay; local-slice admission removes even that for hot principals. |
| Normalization | ~0.2–0.5 ms | Pure in-memory | No network. |
| Semantic cache lookup (miss) | ~1–5 ms | Exact tier ~sub-ms; embedding+vector query is the cost | Bounded by a tight inner deadline; on a miss the exact tier is checked first and cheaply, the semantic tier's embedding call is the expensive part and is skipped/aborted if it would blow budget. |
| Routing decision | ~0.2–0.5 ms | Pure in-memory | Reads local policy + local health; no network. |
| Provider adapter — translate | ~0.2–0.5 ms | Pure in-memory | Canonical→vendor mapping. |
| **Provider call** | **(dominant, not gateway overhead)** | Network + generation | The thing everything else is small relative to. |
| Adapter — response translate | ~0.2–1 ms | In-memory (larger for big bodies → offload) | Serialization of large bodies uses the offload pool (§4.2). |
| Egress + async meter emit | ~0.2–0.5 ms | In-memory; meter is async | Metering does not block egress. |
| **Total gateway overhead (target)** | **~2–6 ms typical (≤3 ms p50, ≤15 ms p99 per NFR-LAT-001), cache-miss, excl. semantic embedding** | | Single-digit ms around a call that takes 100×–1000× that. Semantic-embedding compute is accounted separately (§5.4, [02](02-product-requirements.md) NFR-LAT-001). |

On a **cache hit**, the path short-circuits after the cache stage: the provider call and everything after it are skipped, so total latency collapses to roughly ingress + limiter + normalize + cache-hit lookup — low single-digit milliseconds versus the full provider round trip. That collapse *is* the cache's product.

### 8.3 Where the gateway can and cannot afford a network hop

This is the single most important latency rule and it is what shapes Section 5:

- **Affordable on the fast path:** exactly **one** shared-state round trip — the limiter's atomic admission — and it is elided for hot principals via local slices (§7.3). The provider call is the only other network hop and it is the point of the request.
- **Not affordable on the fast path, therefore edge-cached or async:** config/policy (edge snapshot, §6), secrets (short-TTL cache, §5.6), telemetry/metering (async, §5.7), circuit-breaker health (local, §5.2). Each of these *would* be a network hop if fetched synchronously per request, and each is deliberately moved off the path — this is the reason those consistency models are what they are. The cache lookup is a hop too, but it is fail-open and bounded, so a slow cache degrades to a miss rather than to added latency.

The principle: **the fast path may pay for the provider call and at most one shared-state op; every other external dependency must be pre-fetched, cached, or made asynchronous.** A design change that adds a synchronous per-request hop is a latency regression that must be justified against this budget.

### 8.4 Fast-path optimizations

- **Auth, policy, and secrets are read from in-process caches** — the common request touches zero of those services synchronously.
- **Exact cache tier before semantic tier** — a hash lookup answers the cheap common case before paying for an embedding.
- **Local-slice rate admission** for hot principals removes the limiter's shared hop (§7.3).
- **Lock-free snapshot reads** for config (atomic pointer, §6.2) — no contention on the hottest read.
- **Async everything that describes rather than decides** — metering, logging, cache write-behind all happen off the critical path.

---

## 9. The Degradation Ladder

Each stage fails independently (Section 2); this section assembles those independent behaviors into a single ordered contract: **what the gateway does as each dependency degrades, from most-graceful to most-severe.** The organizing principle is that **degradations that only cost money or observability are taken silently and automatically; degradations that could cost correctness or safety are taken deliberately and are surfaced.** Every degradation appends to `ctx.degradations` (Section 3), so the ladder is observable per request.

### 9.1 Cache miss-through (fail-open, silent)

- **Trigger:** cache store slow/unreachable, embedding timeout, vector-index error.
- **Behavior:** treat as a **miss**; make the provider call. The request succeeds, slightly slower and costlier.
- **Rationale:** the cache is a pure accelerator (Section 2.5); its fallback is always safe. This is the gentlest rung and requires no judgment — it is automatic.

### 9.2 Config last-known-good (continuity, surfaced as a metric)

- **Trigger:** config/policy store unreachable.
- **Behavior:** running instances **serve on their last-known-good snapshot** indefinitely; a cold instance stays unready (Section 6.3). Staleness is emitted as a metric.
- **Rationale:** bounded staleness is safe; an outage is not. The blast radius is "policy changes stop propagating," not "traffic stops."

### 9.3 Metering / observability best-effort (async, buffer-then-drop)

- **Trigger:** telemetry backend or cost ledger sink unreachable/slow.
- **Behavior:** emitters buffer; if the buffer fills, **drop** (per sampling/priority policy) — the request is served regardless. Cost can be partially reconstructed from request logs later.
- **Rationale:** telemetry describes, it does not decide (Section 5.7). The cost is a gap in the record, never a gap in service. Surfaced as a "telemetry dropped" counter so the gap itself is visible.

### 9.4 Rate limiter degraded — the fail-open vs. fail-closed decision (deliberate)

This is the ladder's genuinely hard rung, and the design takes an explicit, split position.

- **Trigger:** the shared counter store is slow or unreachable, so the limiter cannot reliably read/update counters.
- **The choice:**
  - **Fail-open** (admit despite inability to check): preserves availability — traffic keeps flowing — at the risk of **transient over-admission and over-spend**, because limits briefly go unenforced.
  - **Fail-closed** (reject when you cannot check): preserves the limit guarantee at the cost of **turning a counter-store blip into a full traffic outage** for every principal.
- **The design's split default:**
  - **Rate limits: fail-open, with a conservative local cap.** Rather than either extreme, an instance that loses the shared store falls back to a **local per-instance token bucket** — a coarse limit that still throttles the worst abuse without the shared store. You give up global exactness (the fleet may collectively over-admit) to keep the service up. This is the right trade because a rate-limit store outage causing a total outage is a self-inflicted incident worse than brief over-admission.
  - **Hard budget ceilings (spend caps): fail-closed.** A hard cap exists precisely to prevent runaway spend; honoring it *only when the store is up* would defeat it exactly when it matters. If the store cannot confirm a principal is under a hard cap, requests against that cap are **rejected**. You give up availability for those principals to preserve the one guarantee whose violation is unrecoverable (money spent cannot be un-spent).
- **Why the split:** the two limits protect different things. A rate limit protects *shared upstream capacity and fairness* — briefly relaxing it is recoverable and preferable to an outage. A hard budget protects *money* — over-spending is irreversible, so it is the one place where the design chooses consistency over availability. The decision and its alternatives are recorded in **[ADR-0013](decisions/0013-split-limiter-failure-mode.md)**; see [09-rate-limiter](09-rate-limiter.md).

### 9.5 Secret manager degraded (fail-closed per-provider, delayed blast radius)

- **Trigger:** secret manager unreachable.
- **Behavior:** cached secrets serve until their short TTL; after expiry, calls to the *affected* provider **fail closed** while providers with still-cached secrets keep working — and routing/failover naturally steers away from the failing provider (Section 2.6).
- **Rationale:** you cannot invent a credential (Section 5.6), so this rung *is* fail-closed — but scoped per-provider and delayed by the cache TTL, so a secret-manager blip is survived entirely and a longer outage widens the blast radius slowly rather than instantly.

### 9.6 Provider degraded (the designed-for case)

- **Trigger:** a provider returns errors, times out, or trips its circuit.
- **Behavior:** retry (bounded) → circuit-break → **fail over** to the next candidate in `ctx.route`, all within the deadline (Sections 2.7, 4.5). Only when the whole candidate plan is exhausted does the request fail with `upstream_exhausted`.
- **Rationale:** absorbing provider failure is the gateway's *primary purpose*, so this is less a "degradation" than the core value proposition. See [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md).

### 9.7 The ladder, at a glance

| Degraded dependency | Rung behavior | Open/Closed | Cost of the choice | Surfaced? |
|---|---|---|---|---|
| Cache store | Miss-through | Fail-open | Slightly higher latency + spend | Metric |
| Config store | Last-known-good | Fail-open (running) / closed (cold start) | Policy changes stop propagating | Staleness metric |
| Telemetry / ledger | Buffer then drop | Fail-open | Gap in observability/cost record | Drop counter |
| Rate limit counter | Local coarse bucket | **Fail-open** | Bounded fleet-wide over-admission | `degradations` + metric |
| Hard budget cap | Reject | **Fail-closed** | Availability for that principal | `degradations` + metric |
| Secret manager | Cached until TTL, then per-provider reject | Fail-closed (scoped/delayed) | That provider unavailable after TTL | Metric + failover |
| Provider | Retry → break → failover | (designed) | Latency of extra attempts | `attempts` history |

The shape of the ladder is the design's risk posture in one table: **fail-open for accelerators and fairness (availability wins), fail-closed only for money and credentials (correctness/safety wins), and always observable.**

---

## 10. Extensibility Seams

The gateway must absorb new providers, routing strategies, and policies *without changes to the pipeline core*. The seams below are where extension happens; the core (the stage chain, the `ctx` contract, the deadline/cancellation machinery) is closed to modification and open only through these interfaces.

### 10.1 New providers — the adapter seam

Adding a provider means implementing **one interface** and **registering it**; it touches no other stage. The seam is the translation core of Section 2.7:

```
ProviderAdapter (interface the core depends on):
  capabilities()                         -> declared features (streaming, tools, modalities, context window, regions)
  to_vendor(canonical, secret)           -> vendor wire request        # the only vendor-aware mapping in
  from_vendor(vendor_response)           -> canonical response          # the whole system
  from_vendor_stream(vendor_frames)      -> canonical frame stream
  classify_error(vendor_error)           -> {retryable | fatal | rate_limited | auth}   # feeds retry/circuit/failover
```

Everything the reliability wrapper needs — retries, timeouts, circuit-breaking, failover — is vendor-agnostic and lives in the core, driven by the adapter's `classify_error` and `capabilities`. So a new provider supplies *only translation and error classification*; it inherits reliability, observability, metering, caching, and routing for free. The provider is then added to the **provider registry** (a config/policy artifact, §5.5), which makes the router able to select it. **No pipeline stage other than the registry entry and the new adapter is touched** — this is the concrete meaning of "adding a provider is a configuration change, not a cross-team migration" (01 §10). Full contract: [06-provider-abstraction](06-provider-abstraction.md).

### 10.2 New routing strategies — the strategy seam

The routing engine (§2.6) evaluates the request against a **pluggable strategy** that maps `(canonical, policy, health, cost/latency data) -> ordered candidate plan`. Strategies (cost-optimized, latency-optimized, quality-tiered, residency-constrained, canary/shadow-split, weighted) are selected by policy per principal/route. Adding a strategy means implementing the strategy interface and referencing it from policy; the router core (which enforces the "non-empty ordered plan or `no_viable_route`" contract) does not change. This keeps routing *policy* in the control plane and routing *mechanism* in the data plane, cleanly separated. See [08-routing-engine](08-routing-engine.md).

### 10.3 New policies — the policy seam and the middleware seam

Two related seams:

- **Declarative policy** (limits, budgets, cache rules, allow/deny, residency) is *data*, not code — authored in the config store (§6), validated at commit, and consumed by the existing stages. New policy of an existing *kind* requires zero code: it is a config edit.
- **New cross-cutting behavior** (a new kind of pre-flight check, a redaction/PII pass, a new admission rule) plugs in as a **pipeline middleware** honoring the uniform stage contract of §2.1 (`handle(ctx) -> ctx`, non-blocking, deadline-aware, records its own span and any `degradations`). Because every stage already speaks this contract, a new stage can be inserted at a defined point in the chain without the neighbors knowing — they still just receive a `ctx` with their inputs populated. This is the seam that keeps the gateway from ossifying: the chain is extensible by insertion, not by rewrite.

### 10.4 What the seams protect

The common thread: **the core depends on interfaces, not implementations, and the vendor-, strategy-, and policy-specific knowledge lives behind those interfaces.** The canonical form is the contract that makes this possible — because every stage speaks canonical, a new provider/strategy/policy only has to speak canonical at its seam and inherits everything else. If an extension ever requires editing a core stage, that is a signal a seam is missing and should be designed, not that the core should be forked.

---

## 11. Key Design Tradeoffs

Each tradeoff below states the choice, what it **gives up**, and the alternative rejected. Full arguments live in `decisions/`.

### 11.1 Async event loop over thread-per-request

- **Choice:** non-blocking async execution with a small CPU-offload pool (Section 4.2).
- **Gives up:** simple blocking stacks and the freedom to write naive blocking code — one accidental blocking call stalls every request on a loop; debugging async stacks is harder; structured concurrency discipline is mandatory.
- **Rejected:** thread-per-request (cannot economically hold tens of thousands of idle streams; coarse cancellation) and a full virtual-thread model (viable, revisited if the language/runtime makes it strictly better). **[ADR-0011](decisions/0011-async-execution-model.md).**

### 11.2 Absolute deadlines over per-hop timeouts

- **Choice:** one absolute deadline threaded through every stage and attempt (Section 4.5).
- **Gives up:** the simplicity of "set a timeout per call and forget it"; every stage must respect remaining time.
- **Rejected:** independent per-hop timeouts, which compose and blow the end-to-end promise under retry×failover. **[ADR-0012](decisions/0012-absolute-deadline-propagation.md).**

### 11.3 Reserve-then-reconcile token limiting over exact accounting

- **Choice:** estimate input tokens pre-flight, reserve, reconcile true counts at egress (Sections 2.3, 5.1).
- **Gives up:** exactness at admission time — the estimate can be wrong, so admission is approximate and corrected after the fact.
- **Rejected:** waiting for exact token counts before admitting (impossible — output length is unknown pre-call) and request-count-only limiting (blind to the real cost unit, tokens). **[ADR-0006](decisions/0006-token-aware-rate-limiting.md).**

### 11.4 Split limiter failure mode: fail-open rate, fail-closed budget

- **Choice:** on counter-store outage, rate limits fall back to a local coarse bucket (fail-open); hard spend caps reject (fail-closed) (Section 9.4).
- **Gives up:** global rate exactness during the outage (fleet may over-admit) and availability for capped principals during the outage.
- **Rejected:** uniform fail-open (a spend cap that evaporates under load is not a cap) and uniform fail-closed (a counter-store blip becoming a total outage). **[ADR-0013](decisions/0013-split-limiter-failure-mode.md).**

### 11.5 Edge-cached, last-known-good config over per-request config reads

- **Choice:** in-process policy snapshots refreshed by watch, atomic-swapped, served last-known-good under store outage (Section 6).
- **Gives up:** immediate global consistency of policy changes (bounded-seconds staleness; instances may briefly disagree).
- **Rejected:** synchronous per-request config fetch (a network hop on the hottest path, violating the latency budget) and baked-in defaults (a cold instance serving a wrong default could over-spend or breach residency — hence cold-start-unready instead). **[ADR-0014](decisions/0014-config-propagation.md).**

### 11.6 Cache and telemetry always fail-open; never on the critical path

- **Choice:** cache degrades to a miss; telemetry/metering are async best-effort (Sections 2.5, 5.7, 9).
- **Gives up:** guaranteed cache benefit under cache-store trouble, and a complete usage/cost record under telemetry outage.
- **Rejected:** treating a cache or telemetry error as a request error — which would trade the very things they provide (cost savings, visibility) for a reliability loss, inverting their purpose.

### 11.7 Router produces an ordered plan, not a single pick

- **Choice:** routing emits an ordered candidate list; the adapter's attempt loop consumes it (Sections 2.6, 2.7).
- **Gives up:** the simplicity of one target; the router must reason about ordering and the adapter must own the loop.
- **Rejected:** single-target routing with router re-entry on failure — which couples failover back into routing, adds a decision hop mid-failure, and blurs the clean "router decides, adapter calls" separation. **[ADR-0008](decisions/0008-routing-as-configuration.md).**

### 11.8 Local-slice admission for hot principals over per-request shared decrement

- **Choice:** high-volume principals admit against a locally-lent budget slice, reconciling the shared counter periodically (Section 7.3).
- **Gives up:** exactness — the fleet may transiently over-admit a hot principal by a bounded margin.
- **Rejected:** a synchronous shared decrement per request for every principal — correct but a hot-key serialization point that cannot scale for a busy tenant. **[ADR-0013](decisions/0013-split-limiter-failure-mode.md)** (shares the limiter-consistency argument).

---

## 12. Summary

This document turned the boxes of [03-high-level-architecture](03-high-level-architecture.md) into a working specification. The data plane is a linear chain of stages — ingress, token-aware limiting, normalization to canonical form, semantic cache, routing, provider adapters with a reliability loop, and egress — each operating on a shared in-memory `ctx`, each wrapped in a uniform envelope that makes timing, deadline enforcement, and failure isolation properties of the framework rather than of any author's diligence. The request path holds no state between requests; every piece of durable or shared state is externalized to a dedicated service whose consistency model is chosen deliberately — strong exactly where double-spend is unacceptable, eventual everywhere the fallback is safe, and never a synchronous critical-path dependency for anything that merely describes rather than decides a request.

The execution model is async and deadline-driven because the workload is "hold many mostly-idle streams," and because backpressure and cancellation — the mechanisms that stop the gateway paying for tokens no one will read — must be first-class. Scaling is coordination-free for the stateless path, with the honest limit being the shared stores and hot-key counters, resolved by local-slice admission that trades bounded exactness for a hot path free of the shared store. The latency budget holds the gateway to single-digit-millisecond overhead by permitting exactly one shared-state hop on the fast path and pushing every other dependency to an edge cache or an async sink. And the degradation ladder makes the system's risk posture explicit and observable: fail-open for accelerators and fairness so availability wins, fail-closed only for money and credentials where a violation is irreversible, with every fallback recorded on the request itself. Extensibility is confined to three seams — provider adapter, routing strategy, pipeline middleware — so that new vendors, strategies, and policies plug in without the core being touched, which is the whole promise of the canonical spine made structural.

Everything here is a claim to be validated in implementation and pressure-tested in the component designs that follow. Where this document and a component design disagree, the disagreement is the useful artifact.

---

*Next: [05-api-specification](05-api-specification.md) pins down the external contract this design serves, and [06-provider-abstraction](06-provider-abstraction.md) specifies the canonical form that this document has treated as a fixed spine. The routing, cache, limiter, streaming, failover, and circuit-breaker component designs ([08](08-routing-engine.md)–[12](12-circuit-breaker.md)) go one level deeper into the stages decomposed here. Decisions referenced throughout are recorded in [decisions/](decisions/). See also the [README](../README.md).*
