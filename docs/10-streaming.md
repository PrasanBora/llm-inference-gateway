# 10 — Streaming

> **Status:** Design phase. This document designs the streaming path of the LLM Inference Gateway as a first-class concurrency model, not as a variation of request/response. Every claim here is meant to be traceable to a specific streaming failure mode — cancellation leaks, unbounded buffering, mid-stream failover corruption, incremental cost drift — and to the component that must cooperate to prevent it.
>
> **Audience:** Engineers implementing the gateway's data plane and the reviewers deciding whether the streaming contract is correct before code exists. This document assumes you have written or debugged a streaming LLM integration in production and have felt at least one of its failure modes firsthand. It is written to be recognized, not merely understood.

---

## Table of Contents

1. [Purpose: Why Streaming Is a Different Concurrency Model](#1-purpose-why-streaming-is-a-different-concurrency-model)
2. [The Canonical Stream Contract](#2-the-canonical-stream-contract)
3. [End-to-End Pipeline for a Stream](#3-end-to-end-pipeline-for-a-stream)
4. [Backpressure](#4-backpressure)
5. [Cancellation — The Key Correctness Issue](#5-cancellation--the-key-correctness-issue)
6. [Incremental Cost & Usage Accounting](#6-incremental-cost--usage-accounting)
7. [Mid-Stream Failure & the Limits of Failover](#7-mid-stream-failure--the-limits-of-failover)
8. [Streaming + Caching](#8-streaming--caching)
9. [Timeouts for Streams](#9-timeouts-for-streams)
10. [Protocol Considerations](#10-protocol-considerations)
11. [Observability](#11-observability)
12. [Design Tradeoffs & Alternatives](#12-design-tradeoffs--alternatives)

---

## 1. Purpose: Why Streaming Is a Different Concurrency Model

The tempting and wrong mental model is that a streaming response is a non-streaming response delivered in installments — same request, same answer, same accounting, just chunked for a nicer typing animation. If that were true, streaming would be a serialization detail and this document would not exist.

Streaming is a different concurrency model. The distinction is not cosmetic; it changes the shape of five concerns the gateway already owns:

- **Lifetime.** A request/response call has one moment of truth — the response arrives, or it does not. A stream has a *lifetime*: it is open for seconds, during which the client, the gateway, and the provider are all simultaneously live and mutually observing each other. Anything can change mid-flight — the client can leave, the provider can stall, a budget can be exceeded — and the design must have an answer for each while the stream is open, not only at its start and end.
- **Cancellation becomes a first-class event.** In request/response, "the caller went away" is a minor optimization — you were going to finish the one call anyway. In streaming, the caller going away is a *correctness and cost event*: tokens are still being generated and billed for an answer no one will read. This is Scenario D from [01-problem-statement](01-problem-statement.md), and it is the single most important thing this document gets right.
- **Backpressure appears.** Two independent rate processes — the provider producing tokens and the client consuming them — are coupled through the gateway. When they differ, something must give: buffer, block, or drop. Request/response has no analog because there is only one handoff.
- **Failure loses its idempotency.** A failed request/response call has delivered nothing, so retrying it — even to a different provider — is safe and invisible. A stream that fails *after emitting half an answer* has already delivered bytes the caller has seen. You cannot un-send them. This bounds failover in a way that has no request/response equivalent (Section 7).
- **Accounting becomes incremental.** Usage is not a single number returned at the end; it accrues as tokens flow, and the gateway's budget and cost machinery must reconcile an estimate-then-settle model against a stream that reveals its true cost gradually (Section 6).

The gateway therefore treats streaming as a **peer path** to request/response, sharing the same pipeline (Ingress → RateLimiter → Normalization → SemanticCache → Routing → ProviderAdapters → Observability + CostMetering; see [03-high-level-architecture](03-high-level-architecture.md) and [04-system-design](04-system-design.md)) but with a distinct execution model inside Routing and the ProviderAdapters, and distinct hooks in every cross-cutting concern. The rest of this document is that execution model.

What we give up by taking streaming seriously: implementation complexity roughly doubles in the adapter and routing layers, and several optimizations that are trivial for request/response (transparent retry, whole-response caching, buffer-and-transform) become constrained or unavailable. We accept that cost because the alternative — streaming bolted onto a request/response core — reproduces exactly the per-team, hand-rolled bugs the gateway exists to eliminate (README §8.5).

---

## 2. The Canonical Stream Contract

The gateway's central design commitment is the **canonical form** — one internal representation that all providers translate to and from ([06-provider-abstraction](06-provider-abstraction.md)). Streaming has its own canonical form: a single stream event contract that every provider's differing stream shape is normalized into, so a caller writes one streaming client and it works against every provider, present and future.

### 2.1 Transport and framing

The wire transport is **Server-Sent Events (SSE)** over a single HTTP response with `Content-Type: text/event-stream` (see [05-api-specification](05-api-specification.md) for the full HTTP contract; Section 10 here justifies the choice). Each canonical event is one SSE message:

```
event: <event-type>
data: <single-line JSON payload>

```

Every `data:` line is a complete, self-contained JSON object — never a fragment that the client must concatenate across SSE messages. This is deliberate: the client parses each event independently and never buffers partial JSON. The stream is a sequence of *typed events*, not a chunked JSON document.

### 2.2 Event types

The canonical stream exposes exactly six event types. Provider-specific event shapes (OpenAI's `chat.completion.chunk`, Anthropic's `content_block_delta` / `message_delta`, and others) are normalized into these; nothing provider-specific leaks upward.

| `event:` | Purpose | Cardinality | Terminal? |
|---|---|---|---|
| `open` | Stream accepted; carries the request/stream id and the model actually selected by Routing. Emitted once, before any content. | exactly 1 | no |
| `delta` | An incremental unit of assistant content (text, or a typed content-part for multimodal). The body of the answer. | 0..N | no |
| `tool_call.delta` | An incremental fragment of a tool/function call the model is emitting (name once, arguments streamed as a JSON-text delta). | 0..N | no |
| `usage` | Cumulative token accounting as known so far. May be emitted periodically and/or once near the end (Section 6). | 0..N | no |
| `done` | Clean termination. Carries the final `finish_reason` and the authoritative final `usage`. No event follows it. | 0..1 | **yes** |
| `error` | Terminal failure. Carries a canonical error object. No event follows it. | 0..1 | **yes** |

A well-formed stream is: one `open`, then any interleaving of `delta` / `tool_call.delta` / `usage`, then **exactly one** terminal event — `done` **or** `error`, never both, never neither.

### 2.3 Event schemas

```jsonc
// event: open
{
  "id": "strm_01HZ...",          // stable id for this stream; usable in logs, cancel, and support
  "object": "stream.open",
  "model": "gpt-4o-2024-08-06",  // the model Routing actually selected (may differ from requested alias)
  "provider": "openai",          // informational; callers should not branch on this
  "created": 1751688000
}
```

```jsonc
// event: delta   (the common case)
{
  "id": "strm_01HZ...",
  "object": "stream.delta",
  "index": 0,                    // content-part index; 0 for the typical single-message case
  "delta": { "type": "text", "text": "Hel" },
  "seq": 12                      // monotonically increasing per stream; see ordering guarantees
}
```

```jsonc
// event: tool_call.delta
{
  "id": "strm_01HZ...",
  "object": "stream.tool_call.delta",
  "index": 0,                    // which tool call, when the model emits several
  "tool_call": {
    "id": "call_abc",            // present on the first delta for this tool call
    "name": "get_weather",       // present once, on the first delta
    "arguments_delta": "{\"ci"   // incremental fragment of the arguments JSON *text*
  },
  "seq": 41
}
```

```jsonc
// event: usage   (cumulative snapshot)
{
  "id": "strm_01HZ...",
  "object": "stream.usage",
  "usage": {
    "prompt_tokens": 812,
    "completion_tokens": 143,    // cumulative, not per-chunk
    "total_tokens": 955
  },
  "estimated": false,            // true if the gateway is counting locally (provider hasn't reported)
  "seq": 88
}
```

```jsonc
// event: done   (clean terminal)
{
  "id": "strm_01HZ...",
  "object": "stream.done",
  "finish_reason": "stop",       // stop | length | tool_calls | content_filter | cancelled
  "usage": {                     // AUTHORITATIVE final accounting
    "prompt_tokens": 812,
    "completion_tokens": 201,
    "total_tokens": 1013
  },
  "seq": 130
}
```

```jsonc
// event: error   (failure terminal)
{
  "id": "strm_01HZ...",
  "object": "stream.error",
  "error": {
    "type": "provider_unavailable",   // canonical error taxonomy, per 05-api-specification
    "code": "upstream_disconnect",
    "message": "Provider stream terminated before completion.",
    "retryable": false,               // for a mid-stream error, almost always false — see §7
    "delivered_content": true,        // whether any `delta` was already emitted to this caller
    "usage": {                        // best-effort accounting of what was consumed so far
      "prompt_tokens": 812,
      "completion_tokens": 96,
      "total_tokens": 908
    }
  },
  "seq": 74
}
```

### 2.4 Ordering and delivery guarantees

The contract makes narrow, honest guarantees and refuses to make ones SSE cannot back.

- **In-order, at-most-once delivery per stream.** SSE runs over a single ordered TCP connection, so events arrive in emission order and are never duplicated *within a live connection*. The `seq` field is monotonically increasing per stream and lets a client detect a gap if the transport ever tears.
- **No cross-connection replay / no resume.** We deliberately do **not** implement SSE's `Last-Event-ID` reconnection for LLM streams. Resuming a partially-consumed generation is not meaningfully possible — the provider does not offer "continue this exact stream from token N" — so pretending to resume would either duplicate or fabricate content. A dropped connection is a terminal condition for that stream; the client decides whether to start a new request. This is a limitation, stated plainly, not an omission.
- **Exactly one terminal event.** Every stream ends in `done` or `error`. A stream that ends because the client disconnected is, from the gateway's own accounting perspective, terminated with `finish_reason: cancelled` (Section 5) even though the client is by definition no longer listening.
- **Content monotonicity.** `delta` events are additive and never retracted. The gateway never emits a `delta` and later contradicts it. This is the property that makes mid-stream failover unsafe (Section 7): once a `delta` is on the wire, it is a promise.
- **`usage` is advisory until `done`.** Intermediate `usage` events are best-effort progress snapshots. The `usage` inside `done` is authoritative and is what billing settles against (Section 6).

### 2.5 Clean termination vs. error termination

The distinction the caller must be able to trust:

- **`done` means the answer is complete and correct as far as the provider is concerned.** `finish_reason` explains *why* it stopped (`stop` = natural end, `length` = hit max tokens, `tool_calls` = yielding to call a tool, `content_filter` = provider safety stop). All of these are *successful* streams — `length` and `content_filter` are complete, honest outcomes, not errors.
- **`error` means the stream did not complete and the content already delivered (if any) should be treated as untrustworthy/partial.** The `delivered_content` flag tells the caller whether they are looking at a clean failure (nothing was shown yet — safe to retry the whole request) or a dirty one (a partial answer is already on screen — see Section 7).

This split is the contract's load-bearing honesty: a caller can always distinguish "the model finished early for a legitimate reason" from "the pipe broke," which hand-rolled per-team implementations routinely conflate.

---

## 3. End-to-End Pipeline for a Stream

A streaming request traverses the same pipeline as a unary request, but the ProviderAdapter, once the upstream stream opens, becomes a **transform pump**: it reads provider-native events, normalizes each into a canonical event, and forwards it, chunk-by-chunk, with no buffering of the whole response. Every cross-cutting concern hooks in at a specific point.

```
CLIENT                      GATEWAY                                             PROVIDER
  |                            |                                                   |
  |  POST /v1/chat  (stream)   |                                                   |
  | -------------------------> |                                                   |
  |                            | [Ingress]  authenticate -> principal              |
  |                            |            (team, product, environment)           |
  |                            |                                                   |
  |                            | [RateLimiter] RESERVE budget on ESTIMATED tokens  |
  |                            |            (prompt tokens known; completion est.)  |
  |                            |            reject early with 429 if over budget    |
  |                            |                                                   |
  |                            | [Normalization] caller format -> canonical request|
  |                            |                                                   |
  |                            | [SemanticCache] lookup                            |
  |                            |    hit? --> replay cached answer AS a stream (§8) -+
  |                            |    miss --> continue                              |
  |                            |                                                   |
  |                            | [Routing] pick provider/model; open upstream      |
  |                            | ---------- POST (provider-native, stream) ------> |
  |                            |                                                   |
  |  200 text/event-stream     |                                                   |
  | <------------------------- |  (headers flushed as soon as upstream accepts)    |
  |  event: open               | <-- [Adapter] first provider event normalized     |
  | <------------------------- |                                                   |
  |                            |                                                   |
  |                            |            <====== provider token ==============  |  chunk 1
  |  event: delta {"Hel"}      | <-- [Adapter] normalize -> [CostMeter] accrue -->  |
  | <------------------------- |            (increment completion_tokens counter)   |
  |                            |                                                   |
  |                            |            <====== provider token ==============  |  chunk 2
  |  event: delta {"lo"}       | <-- normalize -> accrue -> [Backpressure gate] --> |
  | <------------------------- |            (if client slow, adapter stops reading  |
  |                            |             upstream; see §4)                      |
  |            . . .           |                    . . .                          |
  |                            |                                                   |
  |                            |            <====== provider usage/stop =========  |
  |  event: usage {...}        | <-- normalize                                     |
  | <------------------------- |                                                   |
  |  event: done {finish,usage}| <-- [CostMeter] finalize; [RateLimiter] SETTLE     |
  | <------------------------- |            (reconcile reserved vs actual, §6)      |
  |                            | [SemanticCache] write-back assembled answer (§8)   |
  |                            | [Observability] emit TTFT, inter-token, tokens(13) |
  |                            |                                                   |
```

Hook points, made explicit:

- **Ingress** authenticates and resolves the principal *before* any upstream connection is opened, so an unauthorized stream costs zero provider tokens.
- **RateLimiter** performs a **reserve** against a token estimate up front (Section 6; [09-rate-limiter](09-rate-limiter.md)). A stream that would breach a budget is rejected with a normal `429` *before* the provider is contacted — it never becomes a stream at all.
- **SemanticCache** is checked before Routing; a hit is *replayed as a stream* so the caller cannot tell a cache hit from a live generation (Section 8; [07-cache-design](07-cache-design.md)).
- **The ProviderAdapter is the transform pump.** It never accumulates the whole response. It reads one provider event, emits one (or zero, or several) canonical events, and yields. This is what keeps memory bounded (Section 4) and what makes cancellation propagable (Section 5).
- **CostMetering accrues per chunk** and finalizes at `done` (Section 6; [15-cost-tracking](15-cost-tracking.md)).
- **Observability** records streaming-specific timings at the moments they occur — TTFT at first `delta`, inter-token gaps continuously, terminal disposition at `done`/`error` (Section 11; [13-observability](13-observability.md)).

The critical structural property: **the gateway holds the response as a flowing sequence, never as a materialized whole.** Everything else in this document depends on that.

---

## 4. Backpressure

Backpressure is the problem that has no request/response analog: the provider produces tokens at one rate, the client consumes them at another, and the gateway sits in the middle absorbing the difference. When the client is slower than the provider — a mobile client on a weak network, a browser tab throttled in the background, a downstream service doing synchronous work per chunk — the gateway is where tokens pile up.

### 4.1 The naive failure

The naive implementation reads from the provider as fast as the provider will send and pushes into an unbounded in-memory queue toward the client. Under a slow client this queue grows without bound. With enough concurrent slow streams, the gateway exhausts memory and fails — and because the gateway is shared infrastructure, one product's slow clients can OOM the process serving every product. This is the streaming analog of the shared-quota failure in [01-problem-statement](01-problem-statement.md) Scenario B.

### 4.2 The design: bounded buffer + upstream flow control

The gateway couples the two rates with a **small bounded buffer per stream** and lets TCP flow control do the rest:

```
 provider socket  --read-->  [ bounded buffer, N events ]  --write-->  client socket
        ^                              |                                     |
        |                    when buffer is full,                  when client is slow,
        |                    adapter STOPS reading                 OS TCP window shrinks,
        +------ provider's own TCP window fills and its send blocks <--------+
```

- The adapter reads an upstream event only when there is room in the bounded buffer to place the resulting canonical event(s).
- When the client is slow, the client-side socket's send buffer fills, the write blocks (or the async write future does not resolve), the bounded buffer fills, and the adapter *stops reading from the provider*.
- When the adapter stops reading, the provider's TCP send window closes, and — for HTTP streaming — the provider's own write blocks. Backpressure has propagated all the way to the source.

The buffer is deliberately **small** (bounded by event count and/or bytes, tuned per deployment, on the order of a few KB to tens of KB per stream — enough to decouple scheduling jitter, not enough to hold a whole answer). Its job is to smooth, not to store.

### 4.3 The tradeoff, stated

There is no free option here; the design chooses among three, and the choice is per-policy:

1. **Slow down (default).** Propagate backpressure upstream as above. Memory stays bounded and no content is lost. **What is given up:** the provider is now generating at the client's pace, which can extend the provider-side generation time and, with some providers, keep a server-side generation slot occupied longer. We accept this because it is correct and bounded.
2. **Buffer more.** Allow a larger buffer to absorb bursts so the provider runs at full speed. **What is given up:** memory scales with the number and slowness of concurrent streams — the exact unbounded-memory risk we refuse. Only viable with a hard global cap and a spill-or-shed policy at the cap.
3. **Drop / disconnect.** If a client is *so* slow that it cannot keep up even with backpressure — the client-write has made no progress within an inter-chunk stall budget (Section 9) — the gateway gives up: it terminates the stream with an `error` (and, importantly, *cancels upstream*, Section 5, so it stops paying). This is the release valve that prevents a pathologically slow client from pinning a provider slot forever.

The default is (1) with (3) as the safety backstop. Option (2) is available only behind an explicit, capped policy. Crucially, backpressure and cancellation are the same machinery: a client too slow to receive is, past a threshold, treated like a client that has left — because the cost profile is identical.

---

## 5. Cancellation — The Key Correctness Issue

This is the section the document exists for. Scenario D from [01-problem-statement](01-problem-statement.md): a coding assistant streams a suggestion, the developer keeps typing and invalidates it, the frontend drops the connection — and a hand-rolled backend keeps draining the provider stream to completion, paying for every token of an answer no one will read. Under normal editing behavior a large fraction of streamed tokens are for already-cancelled requests. The waste is invisible because it was never measured.

**The correctness requirement is unambiguous: when the client goes away, the gateway MUST propagate cancellation upstream to the provider, so token generation — and therefore billing — stops.** Everything else in this section serves that sentence.

### 5.1 Detecting that the client is gone

The gateway learns the client is gone through two channels:

- **Transport-level disconnect.** The client closes the TCP connection (tab closed, process exited, network dropped, or the app aborted the `fetch`). The gateway's client-side socket surfaces a closed/reset condition, typically observed when the next write fails or the connection's cancellation signal fires. The request runtime must expose this signal — a "request aborted" future/context — to the streaming handler. (This is one reason the runtime choice in README §10 weights first-class streaming and cancellation.)
- **Explicit cancel.** The caller can proactively cancel via a dedicated control call (e.g. `POST /v1/streams/{id}/cancel`, per [05-api-specification](05-api-specification.md)) for clients that want to cancel without tearing the connection, or by sending an SSE-level abort. Explicit cancel carries the stream `id` from the `open` event.

Both collapse to a single internal event: **cancel(stream_id)**.

### 5.2 The propagation path

Cancellation must travel the full chain, or it accomplishes nothing:

```
  client disconnect / cancel
          |
          v
  [Ingress / request context]  -- fires cancellation signal -->
          |
          v
  [Routing / stream supervisor]  -- marks stream CANCELLED, stops reading buffer -->
          |
          v
  [ProviderAdapter]  -- ABORTS the upstream HTTP request:
          |               * close/reset the provider socket, OR
          |               * send the provider's native cancel (where offered)
          v
  [Provider]  -- stops generating -> stops billing (best case) -->
          |
          v
  [CostMeter] finalize wasted-token count; [RateLimiter] SETTLE on tokens
             actually consumed up to the abort point (§6);
  [Observability] record finish_reason=cancelled + wasted_tokens (§11)
```

The non-negotiable step is the ProviderAdapter aborting the upstream request. Closing the provider-side connection is the universal mechanism: an HTTP streaming response is aborted by closing the connection carrying it, and any correctly-behaving provider stops generation for a completion whose delivery channel has closed. Where a provider additionally offers an explicit cancellation endpoint or in-band stop, the adapter uses it as a faster, cleaner signal — but connection-abort is the floor that always applies.

Internally, the stream terminates with `finish_reason: cancelled`. The client is gone and will not see it, but the gateway's own accounting, logs, and metrics record the stream as cancelled rather than errored — cancellation is an expected outcome, not a fault.

### 5.3 Providers that do not support cancellation — best-effort fallback

Not every provider honors connection-close promptly, and some managed endpoints continue generating (and billing) for a short window after the client channel closes. This is a real limitation and the design does not pretend otherwise. The fallback ladder, best to worst:

1. **Native cancel** (provider offers an explicit stop): send it; fastest and cleanest.
2. **Connection abort** (universal): close/reset the upstream socket. For most providers this halts generation quickly.
3. **Drain-and-discard, capped** (provider keeps generating despite the closed channel): the adapter stops forwarding to the (absent) client immediately, and continues to *read and discard* the upstream only long enough to observe the provider's own stop or a short cap, then hard-closes. We never block a slot indefinitely waiting for a provider that ignores cancellation.

In all three cases the gateway records *how much was still generated after the cancel point* as **wasted tokens**, attributed to the provider and the principal. This makes a provider's poor cancellation behavior a *measured*, comparable quantity — which feeds Routing (a provider that wastes tokens on cancel is more expensive for cancel-heavy workloads like coding assistants) and gives the org the number it never had.

### 5.4 Measuring wasted tokens

- **wasted_tokens(stream)** = completion tokens generated (and billed) *after* the internal cancel timestamp. Zero in the ideal case (provider stopped immediately); positive when a provider lags or ignores cancellation.
- **wasted_token_rate** (fleet) = Σ wasted_tokens / Σ completion_tokens over a window — the direct, quantified answer to Scenario D. This is a top-line streaming health metric (Section 11) and a first-class input to cost reporting ([15-cost-tracking](15-cost-tracking.md)).

The point of the gateway is that this number *exists* and is owned in one place, instead of being an invisible, per-team leak.

---

## 6. Incremental Cost & Usage Accounting

In request/response, usage is a single number in the response body and metering is a single write. In streaming, tokens are counted **as they flow**, and the accounting must reconcile with the rate limiter's reserve/settle model ([09-rate-limiter](09-rate-limiter.md)) and with cost metering ([15-cost-tracking](15-cost-tracking.md)) across the stream's lifetime.

### 6.1 Reserve → accrue → settle

The gateway uses a three-phase model that mirrors the rate limiter's reservation protocol:

```
  RESERVE  (before upstream open)
     prompt_tokens: known exactly (we tokenized the request during Normalization)
     completion_tokens: ESTIMATED (heuristic: max_tokens cap, model, historical avg)
     -> RateLimiter holds a reservation for (prompt + estimated_completion) tokens
     -> if the reservation would exceed the principal's budget, reject 429 now
        (the stream is never opened; zero provider cost)

  ACCRUE   (per chunk, during the stream)
     each delta / provider usage event increments a live completion_tokens counter
     -> the running total is available for mid-stream budget enforcement and for
        intermediate `usage` events
     -> if the running total crosses a hard budget ceiling MID-STREAM, the gateway
        cancels upstream (§5) and terminates with error(budget_exceeded).
        This is the streaming teeth behind token-aware limiting.

  SETTLE   (at done / error / cancel)
     authoritative completion_tokens known (from provider `done`, or locally counted)
     -> RateLimiter releases the reservation and settles the ACTUAL usage:
          if actual < reserved  -> refund the difference to the budget
          if actual > reserved  -> debit the overage (estimate was low)
     -> CostMeter writes the final priced record (tokens x model price at call time)
```

The reserve step is what makes budgets *safe* for streams: without it, a stream commits to unbounded generation before anyone checks the budget. The settle step is what keeps them *accurate*: the up-front estimate is always wrong, and settle corrects it against ground truth. This is the same reserve/settle contract the rate limiter uses for unary calls ([09-rate-limiter](09-rate-limiter.md)); streaming simply spreads the middle phase across the stream's lifetime.

### 6.2 Providers that report usage per-chunk vs. only at the end

Providers differ in when they reveal token counts, and the adapter normalizes both into the canonical `usage`/`done` events:

- **Per-chunk / incremental usage.** Some providers report cumulative usage as the stream progresses. The adapter forwards these as intermediate `usage` events (`estimated: false`) and the ACCRUE counter tracks them directly. Mid-stream budget enforcement is precise.
- **Usage only at the end.** Some providers report token usage *only* in a final message. During the stream the gateway therefore **counts locally**: it tokenizes each emitted `delta` with the model's tokenizer to maintain an *estimated* running count (`usage` events carry `estimated: true`). At `done`, the provider's authoritative final count replaces the estimate, and SETTLE reconciles any drift.
- **Provider reports nothing usable.** Fallback to fully local counting: prompt tokens from Normalization, completion tokens from local tokenization of emitted deltas. Marked `estimated: true` through to `done`. Less precise, but never absent — the gateway always produces *a* number.

The design principle: **usage accounting degrades gracefully but never disappears.** A caller and the cost ledger always get a token count for a stream; the only thing that varies is whether it is provider-authoritative or gateway-estimated, and that provenance is always labeled (`estimated`). This is what lets [15-cost-tracking](15-cost-tracking.md) attribute streamed spend with the same fidelity as unary spend.

---

## 7. Mid-Stream Failure & the Limits of Failover

This is the hard, honest limitation of streaming, and the document states it plainly rather than burying it.

### 7.1 The constraint

For request/response, failover is transparent: if provider A fails before returning, the gateway retries against provider B and the caller never knows ([11-failover](11-failover.md)). Streaming breaks this, and the reason is Section 2.4's content-monotonicity guarantee: **once the gateway has emitted a `delta` to the client, that content is on the caller's screen and cannot be un-sent.**

If provider A streams "The capital of Australia is Sydn—" and then its connection dies, there is no correct way to transparently continue against provider B:

- Provider B does not know what A already emitted and cannot "continue from token 47 of A's generation" — providers offer no such primitive.
- Restarting the request against B produces a *fresh, independent* answer. Splicing it onto A's partial output produces duplicated or self-contradicting text ("...is Sydn—The capital of Australia is Canberra"). The caller sees corruption.
- Even a semantically identical restart is a *different token sequence*, so there is no seam at which to join.

Therefore: **a stream that has already delivered content cannot be transparently failed over.** This is not an implementation gap to be closed later; it is a property of generation being non-resumable and content being non-retractable.

### 7.2 The options, and what the design chooses

The gateway's behavior on mid-stream provider failure depends entirely on **whether any content has been delivered** — tracked by the `delivered_content` flag:

- **Nothing delivered yet (failure before the first `delta`).** The stream is still transparently recoverable, because no promise has been made to the caller. The provider connection opened but died, or errored, before emitting content. Here the gateway **restarts from scratch** against the next provider per the failover policy ([11-failover](11-failover.md)) — the client still sees a single clean stream (its `open` may carry a different `model`, which is informational). This is the streaming case where failover *does* work, and the window for it is precisely "before the first token reaches the client."

- **Content already delivered (failure mid-answer).** The gateway **cannot** silently switch providers. It **fails the stream with a clear terminal `error`** (`type: provider_unavailable`, `delivered_content: true`, `retryable: false`) so the caller knows the partial answer is incomplete and untrustworthy. The caller — who has the application context the gateway lacks — decides whether to retry the whole request, show the partial with a warning, or discard it. The gateway does not guess on the caller's behalf, because every guess it could make (splice, restart-and-replace, silent truncation) risks presenting corrupted content as if it were correct.

```
  provider stream fails
          |
   delivered_content ?
       /        \
     no          yes
      |            |
  RESTART      FAIL with error(delivered_content=true, retryable=false)
  against         |
  next provider   +--> caller decides: retry whole request, warn-and-keep, or discard
  (transparent)        (gateway does NOT auto-failover; doing so would corrupt output)
```

### 7.3 How this bounds failover for streams

The consequence, stated for the failover design ([11-failover](11-failover.md)) to build on: **streaming failover is bounded to the pre-first-token window.** After the first `delta`, the gateway's resilience budget for that stream is spent — it can fail cleanly and honestly, but it cannot rescue the request without risking corruption. This makes the *time to first token* not just a latency metric but a **resilience boundary**: everything before it is recoverable, everything after it is not.

This bound is a genuine reduction in what the gateway can promise for streams versus unary calls, and the right response is to be explicit about it rather than to paper over it with a mechanism that occasionally emits corrupted answers. Honest failure beats silent corruption on a revenue-critical path. Two things soften the bound in practice without violating it: (1) most provider failures that are going to happen tend to happen at connection/first-token time, which *is* inside the recoverable window; and (2) circuit breaking ([12-circuit-breaker](12-circuit-breaker.md)) keeps known-bad providers out of Routing so mid-stream failures from a degraded provider become rarer over time.

---

## 8. Streaming + Caching

Caching and streaming appear to conflict — a cache stores whole answers, a stream is a live flow — but the caller must experience identical behavior whether an answer is generated or cached ([07-cache-design](07-cache-design.md)). The gateway resolves this on both the write and read sides.

### 8.1 Capturing a stream into the cache (write path)

While proxying a live stream, the adapter is already emitting canonical `delta` events one by one. In parallel with forwarding them, the gateway **accumulates the assembled response** (concatenated content, tool calls, final `finish_reason`, and final `usage`) in a per-stream builder. On clean termination (`done`), if the request is cacheable under cache policy, the fully-assembled canonical response is written to the semantic cache exactly as a unary response would be. Key points:

- **Only complete, cleanly-terminated streams are cached.** A stream that ends in `error` or `cancelled` is *never* written back — a partial answer must not become a cached "answer." The write-back is gated on `done`.
- **Assembly runs alongside forwarding, not instead of it.** The client still gets true streaming; the accumulation is a cheap side-effect that costs the memory of one in-flight answer (which the stream was going to fully generate anyway).
- **Cacheability rules are identical to unary.** Freshness-sensitive or non-deterministic requests are excluded by the same policy the cache uses for request/response ([07-cache-design](07-cache-design.md)); streaming does not create a caching exception.

### 8.2 Replaying a cache hit as a stream (read path)

When a streaming request hits the cache, the gateway must return the stored (whole) answer **as a stream**, so the caller's streaming client works unchanged and cannot distinguish a hit from a live generation:

```
  streaming request --> [SemanticCache] HIT (stored whole answer)
        |
        v
  Stream synthesizer:
    emit  event: open   (model = the model that originally produced the cached answer)
    for each content chunk of the stored answer:
        emit event: delta   (re-chunked from the stored text)
    emit  event: usage  (from stored usage; marked cache-served)
    emit  event: done   (finish_reason from stored answer; usage authoritative)
        |
        v
  client sees an ordinary stream (identical event contract) — zero provider tokens spent
```

Design decisions for replay:

- **Chunking is synthesized.** The stored answer has no native chunk boundaries, so the synthesizer re-chunks it (by a reasonable unit — e.g. token or small text span). It may replay near-instantly or, behind an explicit policy, pace the emission to mimic live typing for UX consistency. Pacing is a product choice, not a correctness one.
- **Usage reflects a cache hit.** The `usage`/`done` report the stored token counts but are attributed as **cache-served** in cost metering — zero provider tokens billed, cache-hit recorded ([15-cost-tracking](15-cost-tracking.md), [13-observability](13-observability.md)). The caller's *usage* numbers look normal; the *cost* is zero.
- **Identical contract.** A cache-served stream emits the exact same event types, ordering, and terminal guarantees as a live one (Section 2). This is the whole point: caching is invisible to the streaming caller, exactly as required by [07-cache-design](07-cache-design.md).

---

## 9. Timeouts for Streams

Request/response has essentially one timeout: total time to the response. Streaming has three distinct clocks, because a stream can fail in three distinct ways, and collapsing them into one number mishandles at least two.

| Timeout | What it bounds | Fires when | Typical action |
|---|---|---|---|
| **Time-to-first-token (TTFT)** | Latency from upstream request to the **first `delta`**. | Provider accepts the connection but produces no content within the budget — a stalled or overloaded provider. | Because no content is delivered yet, this is **inside the recoverable window** (Section 7): fail over / restart against another provider transparently. |
| **Inter-token idle** | The **gap between consecutive** content events. | The stream goes silent mid-answer — provider stalled *after* starting. | Content is already delivered, so this is **not** recoverable: terminate with `error` (and cancel upstream, Section 5). |
| **Total duration** | Wall-clock lifetime of the whole stream. | A legitimately long generation, or a slow-drip provider, exceeds the absolute cap. | Terminate with `error` (cancel upstream); protects against streams that never end. |

Why three, and why they differ from request/response timeouts:

- **A single "total" timeout is wrong for streams.** A stream can be perfectly healthy for 60 seconds (a long code generation) yet a 5-second silence mid-answer is a clear failure. One timer cannot express both "you may run long" and "but you may not go quiet." The **inter-token idle** timeout catches the stall a total timeout would miss, and the **total** timeout catches the runaway a per-token timeout would miss.
- **TTFT is special because it is the resilience boundary.** It is the only timeout whose expiry lands in the recoverable window, so it is the only one that can trigger transparent failover. This is why the gateway separates it from inter-token idle even though both are "provider went quiet" — *when* the silence happens determines whether recovery is possible.
- **All three propagate cancellation.** Any stream timeout that fires must abort the upstream request (Section 5). A timeout that gives up on the client while leaving the provider generating would reproduce the Scenario D leak from the other direction.

Defaults are per-workload (a coding assistant tolerates a short TTFT but a long total; a batch summarizer tolerates a long TTFT), configured the same way unary timeouts are tiered ([04-system-design](04-system-design.md)), and every timeout is a *policy*, not a constant.

---

## 10. Protocol Considerations

Streaming needs a transport, and the choice shapes everything above. The decision is recorded in [decisions/](decisions/); the reasoning is summarized here.

**SSE is the default.** Server-Sent Events over HTTP is a one-way (server→client) stream of text events over a single long-lived HTTP response. It fits LLM streaming almost exactly:

- The data flow is inherently one-directional after the request: the client sends one request, the server streams many events back. SSE models this natively; a bidirectional protocol would be modeling a channel we do not use.
- It is plain HTTP. It traverses existing proxies, load balancers, auth, and observability unchanged, and every client language has an HTTP client. This matters for a gateway whose value proposition includes *not* forcing per-language re-implementation ([01-problem-statement](01-problem-statement.md) §6.2).
- It is what the major providers already use for streaming, so the gateway's ingress transport and its upstream transport are the same shape — the adapter is a text/event-stream→text/event-stream transform, which keeps the pump in Section 3 simple.
- Backpressure works through it (Section 4) because it rides one TCP connection with normal flow control.

**What SSE gives up, honestly:**

- **No client→server streaming on the same channel.** SSE is server→client only. Client-initiated cancellation therefore needs a side channel — connection close, or a separate `cancel` HTTP call (Section 5.1). We accept this; it is a minor cost and cancellation-by-disconnect covers the common case.
- **No built-in usable resume.** SSE's `Last-Event-ID` reconnect is meaningless for non-resumable generation (Section 2.4), so we do not rely on it.
- **Header/proxy hazards.** Intermediaries that buffer responses defeat streaming; the gateway must disable response buffering and send appropriate flush semantics ([05-api-specification](05-api-specification.md) covers the exact headers).

**Alternatives considered and rejected as the default:**

- **WebSocket.** Full-duplex, which would make client→server cancellation in-band cleaner. Rejected as the default because it is a heavier, stateful protocol that many HTTP intermediaries and client stacks handle less uniformly, it re-introduces its own framing and reconnection semantics, and the only thing it buys us — a client→server channel — is a problem SSE + a cancel endpoint already solves adequately. It remains a possible opt-in for callers with genuinely bidirectional needs (e.g. live audio), recorded as a future consideration.
- **Raw chunked HTTP / HTTP/2 data frames.** Effectively what SSE rides on, minus the tiny event-framing convention. Using SSE's `event:`/`data:` framing gives us typed events and a de-facto standard client contract for free; hand-rolling chunk framing would reinvent it with less interoperability. HTTP/2 is used *underneath* SSE where available (better multiplexing), but it is a transport detail, not a different application protocol.

The through-line: **SSE is chosen for interoperability and operational simplicity, not because it is the most capable streaming protocol.** For a shared infrastructure layer, "works everywhere, debuggable with curl, uniform across languages" outranks raw capability. The costs (no in-band client→server, no resume) are real and are paid deliberately.

---

## 11. Observability

Streaming failures are invisible unless streaming-specific telemetry is emitted at the moments they occur; aggregate request counts and total-latency histograms hide every problem in this document. The gateway emits the following on the streaming path, per principal (team/product/environment) and per provider/model, feeding [13-observability](13-observability.md).

| Metric | Definition | The failure it exposes |
|---|---|---|
| **TTFT** (time-to-first-token) | Ingress-accept → first `delta` emitted to client. | Provider warm-up / queueing latency; the perceived responsiveness of streaming products. Also the resilience boundary (Section 7). |
| **Inter-token latency** | Distribution of gaps between consecutive content events. | Mid-stream stalls and slow-drip providers; degradation that total-latency hides (cf. Scenario F, silent quality degradation). |
| **Cancellation rate** | Streams ending `finish_reason: cancelled` / all streams. | How cancel-heavy a workload is (high for coding assistants); the size of the Scenario D exposure. |
| **Wasted-token rate** | Σ tokens generated after cancel point / Σ completion tokens (Section 5.4). | The direct, quantified Scenario D leak, and a Routing input for cancel-heavy workloads. |
| **Stream error rate** | Streams ending in `error` / all streams, split by `error.type` and by `delivered_content`. | Mid-stream failures; the `delivered_content` split separates recoverable (pre-first-token) failures from unrecoverable ones (Section 7). |
| **Total stream duration** | Wall-clock lifetime distribution. | Runaway / never-ending streams; total-timeout tuning (Section 9). |
| **Bytes/tokens per stream + concurrency** | Live count of open streams and their buffered footprint. | Backpressure health and the memory exposure of Section 4. |

Two of these — **wasted-token rate** and the **`delivered_content` split on errors** — are metrics a per-team hand-rolled implementation essentially never has, and they are exactly the numbers the org needs to know what streaming is costing it and what its failover is actually protecting. Emitting them is a primary reason streaming belongs in a shared layer.

Each stream also carries the `id` from its `open` event through logs and traces, so a single stream's TTFT, inter-token timeline, terminal disposition, and cost record are correlatable end to end ([13-observability](13-observability.md)).

---

## 12. Design Tradeoffs & Alternatives

The streaming design makes several deliberate choices that trade capability for correctness and honesty. They are collected here and recorded in [decisions/](decisions/).

- **Streaming as a first-class peer path vs. a serialization mode of request/response.** *Chosen: first-class.* We pay roughly doubled complexity in the adapter/routing layers and forgo transparent retry and whole-response transforms for streams. We buy correct cancellation, backpressure, incremental accounting, and honest failover — the concerns that per-team implementations get wrong (README §8.5). Treating streaming as "the response in pieces" is the cheaper design that reproduces the very bugs the gateway exists to eliminate.

- **Bounded buffer + upstream backpressure vs. large buffering.** *Chosen: small bounded buffer, propagate backpressure, shed pathologically slow clients (Section 4).* We give up letting the provider always run at full speed (a slow client can slow the generation), and we buy bounded, predictable memory on shared infrastructure. Unbounded buffering to keep providers at full speed is rejected because one product's slow clients could OOM the process serving all products.

- **Fail honestly on mid-stream failure vs. attempt to rescue.** *Chosen: honest failure once content is delivered (Section 7).* We give up the appearance of seamless resilience for streams past the first token, and we buy the guarantee that the gateway never presents spliced or contradictory content as a coherent answer. This is the document's hardest limitation and it is deliberate: **on a revenue-critical path, a clear error beats silent corruption.** Any "clever" rescue (splice, restart-and-replace) was rejected because its failure mode is undetectably-wrong output.

- **No stream resume vs. SSE `Last-Event-ID` reconnection.** *Chosen: no resume (Section 2.4).* We give up reconnect-and-continue and buy a contract that never fabricates or duplicates content, because provider generations are not resumable and a fake resume would violate content monotonicity.

- **SSE default vs. WebSocket.** *Chosen: SSE (Section 10).* We give up an in-band client→server channel (handled instead by connection-close and a cancel endpoint) and buy interoperability, operational simplicity, uniformity with provider transports, and debuggability. WebSocket remains a possible opt-in for genuinely bidirectional workloads, recorded as a future consideration in [decisions/](decisions/).

- **Estimate-then-settle accounting vs. end-only accounting.** *Chosen: reserve/accrue/settle (Section 6).* We accept the complexity of a running counter and end-of-stream reconciliation, and we buy up-front budget safety (a stream can be rejected before it opens) and mid-stream budget teeth (a runaway stream is cancelled when it crosses a ceiling), which end-only accounting cannot provide because it learns the cost only after it has been incurred.

The consistent principle across these: **where a streaming optimization would risk presenting incorrect content, unbounded resource use, or unmetered cost, the design gives up the optimization.** Streaming is where the gateway's "correctness over cleverness" stance is tested most directly, because streaming is where the failure modes are least visible and most expensive.

---

*Next: [11-failover](11-failover.md) builds on Section 7's constraint to define provider failover and its hard boundary at the first delivered token; [12-circuit-breaker](12-circuit-breaker.md) keeps degraded providers out of Routing so mid-stream failures grow rarer; and [09-rate-limiter](09-rate-limiter.md), [15-cost-tracking](15-cost-tracking.md), and [13-observability](13-observability.md) consume the reserve/settle, wasted-token, and streaming-metric contracts defined here. Decisions are recorded in [decisions/](decisions/). See also the [README](../README.md).*
