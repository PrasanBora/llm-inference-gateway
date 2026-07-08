# 05 — API Specification

> **Status:** Design phase. This document defines the gateway's public, provider-agnostic API contract — the canonical surface that calling applications depend on. It is the most externally-visible artifact of the whole system: routing, caching, failover, and cost metering are internal concerns that can be re-architected freely, but this contract is a promise. Once a caller integrates against it, changing it breaks them. Everything here is therefore written with the assumption that it is expensive to change and must be designed to last.
>
> **Audience:** Engineers integrating applications against the gateway (the consumers of this contract), and the team implementing the gateway (the producers of it). This document assumes familiarity with HTTP APIs, Server-Sent Events, and the operational realities of calling LLM providers directly — it is written to be recognized by anyone who has hand-rolled an OpenAI or Anthropic integration and felt the seams.

---

## Table of Contents

1. [Purpose and Design Principles](#1-purpose-and-design-principles)
2. [Transport and Conventions](#2-transport-and-conventions)
3. [Authentication](#3-authentication)
4. [Core Endpoints](#4-core-endpoints)
5. [Canonical Request Schema](#5-canonical-request-schema)
6. [Canonical Response Schema](#6-canonical-response-schema)
7. [Streaming Contract](#7-streaming-contract)
8. [Error Model](#8-error-model)
9. [Versioning and Deprecation Policy](#9-versioning-and-deprecation-policy)
10. [Rate-Limit and Budget Signaling](#10-rate-limit-and-budget-signaling)
11. [Design Tradeoffs and Alternatives](#11-design-tradeoffs-and-alternatives)

---

## 1. Purpose and Design Principles

The gateway's value proposition, stated in [01-problem-statement](01-problem-statement.md), rests on a single load-bearing idea: applications depend on **one stable, provider-neutral contract**, and providers are translated to and from it. This document specifies that contract. If the contract is wrong, everything downstream — the abstraction, the swappability, the migration-as-config-change property — collapses, because the contract *is* the thing callers hold onto while providers change beneath them.

The contract is the spine of the system. [06-provider-abstraction](06-provider-abstraction.md) describes the translation layer that maps this canonical form to and from each vendor's native API; this document describes the canonical form itself. The two must be read together, but they answer different questions. This document answers: *what does a caller send and receive?* That document answers: *how is that faithfully mapped onto OpenAI, Anthropic, Azure OpenAI, Gemini, Bedrock, and self-hosted models?*

### 1.1 Design principles

Five principles govern every decision in this specification. They are listed in priority order; when they conflict, the earlier one wins, and the specification says so explicitly rather than leaving the resolution to chance.

**1. Stability over expressiveness.** The contract is a promise measured in years, not releases. Every field is a commitment to keep supporting that field. This makes us conservative: we would rather ship a smaller contract we can keep than a richer one we must break. A field that might need to change its meaning is a field that should not ship yet.

**2. Provider-neutrality.** No field name, enum value, or structural choice may be borrowed from a single vendor's SDK such that it privileges that vendor. If a caller can tell from the shape of the contract which provider is "native," we have failed. This is not aesthetic — it is the whole point. A contract that mirrors OpenAI's schema (§11) makes OpenAI the reference implementation and every other provider a second-class citizen forever, which quietly re-introduces the lock-in the gateway exists to remove.

**3. Capability-based degradation.** Providers differ in what they can do. Not every model supports tool calling, multimodal input, or streaming. The contract does not pretend otherwise. Instead, capabilities are *discoverable* (§4.3) and requests declare *what they need*; when a request needs a capability the routing target cannot satisfy, the gateway fails loudly with a typed error (§8) rather than silently dropping the tool definitions and returning a plausible-but-wrong answer. Silent capability loss is the single most dangerous failure mode an abstraction layer can have, and the contract is designed to make it impossible.

**4. Versioning-first.** The contract is versioned from day one, before there is anything to version (§9). Retrofitting versioning onto an unversioned API is a migration; building it in is a line of documentation. We pay the small cost now to avoid the large one later.

**5. Surface the mechanism, depend on the contract.** The gateway does a great deal on the caller's behalf — routing, caching, failover — and the response *exposes* what it did (§6.4) so that the caller can debug, attribute cost, and reason about latency. But the caller never *depends* on that exposed detail for correctness. The contract's semantics are stable; the metadata block is observability, not API. This distinction is subtle and is explained where it matters (§6.5).

### 1.2 The central tension: abstraction versus fidelity

This is the hardest problem in the entire specification, and it deserves to be named before any schema is shown. It is the same tension called out in [01-problem-statement §11](01-problem-statement.md) and it has no clean resolution — only a deliberate balance.

Pull one way and you get **too much abstraction**. The contract flattens every provider to a lowest common denominator: prompt in, text out. This is stable and neutral and useless, because the meaningful capabilities that make modern models valuable — tool/function calling, multimodal inputs, structured outputs, streaming with incremental token accounting — are exactly the things that differ across providers and exactly the things a flattening abstraction discards. A gateway that cannot express tool calling is not a gateway to modern LLMs; it is a gateway to 2022.

Pull the other way and you get **too much fidelity**. The contract exposes every provider quirk: OpenAI's `logit_bias`, Anthropic's `system` as a top-level field distinct from messages, Gemini's `safetySettings`, Bedrock's per-model inference-parameter shapes. Now the contract is expressive but it leaks the vendor. A caller who uses a provider-specific field is coupled to that provider, and swapping providers breaks them — which is the lock-in the gateway was built to eliminate, now re-created inside the gateway's own API.

The contract resolves this tension with three mechanisms, each of which recurs throughout this document:

- **Model the capability, not the vendor's spelling of it.** Tool calling exists in the canonical contract as a first-class, provider-neutral construct (§5, `tools`). It is not OpenAI's `functions`, nor Anthropic's `tools`, nor Gemini's `functionDeclarations` — it is the gateway's own shape, into which all of those are translated by [06-provider-abstraction](06-provider-abstraction.md). The capability is preserved; the vendor's spelling is not.
- **Declare capability requirements; degrade explicitly.** A request that includes `tools` implicitly requires the tool-calling capability. If routing (§4.1, [08-routing-engine](08-routing-engine.md)) would land it on a model that lacks tool calling, the gateway does not silently drop the tools — it either routes to a capable model or returns `capability_unsupported` (§8). Degradation is always a caller-visible event.
- **Provide a typed, bounded escape hatch — never an open one.** For the genuinely provider-specific knob that has no neutral equivalent and that a caller knowingly wants, the contract offers `provider_options` (§5), a namespaced, explicitly-non-portable bag. Using it is a documented decision to couple to a provider for that request. It is walled off from the rest of the contract so that its use is auditable and obvious, not smeared across every field. The default posture is neutrality; coupling is opt-in and labeled.

The rest of this document is, in a sense, the repeated application of these three mechanisms to each part of the API.

---

## 2. Transport and Conventions

### 2.1 Protocols

The gateway speaks two transports, chosen to match the two shapes of an LLM interaction:

- **HTTP/1.1 and HTTP/2 with JSON** for unary request/response. A caller sends one JSON request and receives one JSON response. This covers non-streaming completions, embeddings, discovery, and health.
- **Server-Sent Events (SSE)** over HTTP for streaming completions. When a caller sets `stream: true` (§5), the response is a `text/event-stream` of ordered events (§7) rather than a single JSON body.

We deliberately do **not** offer WebSockets or gRPC as the primary public transport. Both were considered and rejected for the public contract (the reasoning is recorded in [decisions/](decisions/)): WebSockets add bidirectional-connection state and a reconnection model that the request path — which is stateless by design ([04-system-design](04-system-design.md)) — does not want, and gRPC raises the integration bar for the polyglot, often-browser-adjacent callers this gateway serves. SSE is a deliberate, boring choice: it rides on plain HTTP, degrades through proxies and load balancers, needs no special client, and maps cleanly onto the token-by-token nature of LLM streaming. What we give up is bidirectional streaming and binary framing efficiency; for this workload, neither is worth the cost. See [10-streaming](10-streaming.md) for the full rationale.

### 2.2 Base path and versioning scheme

All endpoints live under a version-prefixed base path:

```
https://gateway.example.com/v1/...
```

The **major version is in the path** (`/v1`, `/v2`). This is the version that changes only on a breaking change and that a caller pins by choosing the URL. Path-based major versioning is chosen over header-only versioning because it is impossible to forget — the version is right there in every request, log line, and dashboard — and because it lets two major versions run side by side during a migration window (§9).

A **minor version may be requested via header** for additive, backward-compatible opt-ins:

```
Gateway-Version: 2026-06-01
```

The header selects a dated *contract revision* within the major version. Within a major version, all revisions are backward compatible (§9), so the header is optional; omitting it pins the caller to the revision that was current when they onboarded, which the gateway records per principal. This gives callers a way to opt into new additive behavior on their own schedule without a URL change, and gives the gateway a way to change *defaults* safely (a new default only applies to callers who move their pinned revision forward). The pattern is deliberately modeled on dated API versions in the industry because it has proven durable, not because any one vendor invented it.

### 2.3 Content types

| Direction | Content-Type |
|---|---|
| Request body (all endpoints) | `application/json; charset=utf-8` |
| Non-streaming response | `application/json; charset=utf-8` |
| Streaming response | `text/event-stream; charset=utf-8` |
| Error response (any endpoint) | `application/json; charset=utf-8` |

Requests must send `Accept: application/json` for unary calls, or `Accept: text/event-stream` for streaming; when `stream: true` is set in the body, the gateway responds with SSE regardless of `Accept`, and a mismatched `Accept` is a warning, not an error, so that misconfigured clients still function. Character encoding is always UTF-8; this matters for multimodal and multilingual payloads and is stated so no adapter assumes otherwise.

### 2.4 Idempotency

Any state-mutating or billable request — in practice, every call to `/chat/completions` and `/embeddings` — accepts an idempotency key:

```
Idempotency-Key: 6f9619ff-8b86-d011-b42d-00cf4fc964ff
```

The key is a caller-generated unique string (a UUID is recommended). The gateway guarantees that two requests carrying the same key, from the same principal, within the idempotency retention window (default 24 hours), return the **same response** and cause **at most one** billable upstream call.

Idempotency is not a nicety here; it is what makes failover safe. The gateway's own reliability machinery ([11-failover](11-failover.md)) retries across providers when one fails. But the *caller* also retries — networks drop, clients time out, load balancers recycle connections. Without an idempotency key, a caller's retry of a request that actually succeeded upstream (but whose response was lost in transit) produces a *second* expensive generation and a second charge. The idempotency key lets the gateway recognize the retry and return the cached original result instead of re-generating. It converts "did my request go through?" from an unanswerable question with a financial downside into a safe, repeatable operation.

The interaction with failover is worth stating precisely: idempotency is keyed on the *caller's* intent, not the upstream attempt. If the gateway itself fails over from Provider A to Provider B internally, that is invisible to idempotency — the caller sees one request, one key, one result. If the *caller* re-sends the same key, they get that same single result back without any new upstream work. The gateway records, against the key, the fully-formed canonical response (including the gateway-metadata block from the original attempt, §6.4), so a replay is byte-identical to the original. Streaming requests may carry an idempotency key as well; on replay of a completed stream the gateway returns the buffered final result as a non-streaming response, because a stream cannot be faithfully re-timed — this limitation is documented in §7.6.

### 2.5 Common request headers

| Header | Required | Purpose |
|---|---|---|
| `Authorization: Bearer <api-key>` | Yes | Authenticates the principal (§3). |
| `Gateway-Version: <date>` | No | Selects a contract revision within the major version (§2.2). |
| `Idempotency-Key: <string>` | Recommended | Safe-retry / failover de-duplication (§2.4). |
| `Content-Type: application/json` | Yes | Request encoding (§2.3). |
| `Accept: application/json` \| `text/event-stream` | Recommended | Response mode negotiation (§2.3). |
| `X-Request-Id: <string>` | No | Caller-supplied correlation id, echoed back and threaded through telemetry ([13-observability](13-observability.md)). If omitted, the gateway generates one. |

---

## 3. Authentication

Every request authenticates with an API key presented as a bearer token:

```
Authorization: Bearer glw_live_9c8b7a6d5e4f3a2b1c0d...
```

At the level of the *contract*, the only thing that matters is this: an API key resolves to a **principal**. The mechanism by which keys are minted, stored, rotated, and revoked is a security concern and is specified in [14-security](14-security.md); this document specifies only what the principal *is* and what it *carries*, because those facts shape the rest of the API (rate limiting, cost attribution, routing policy) and cannot be deferred.

A principal is the identity the gateway acts on behalf of. It is a triple:

| Dimension | Meaning | Example |
|---|---|---|
| **Team** | The owning organization unit — the unit of budget ownership and, usually, of on-call. | `payments-platform` |
| **Product** | The feature or application within the team that is calling. | `checkout-copilot` |
| **Environment** | The deployment stage, which gates policy (e.g. prod may not use experimental providers). | `production` |

This `team / product / environment` decomposition is not incidental — it is the join key for nearly everything the gateway does. Cost is attributed against it ([15-cost-tracking](15-cost-tracking.md)). Rate limits and budgets are scoped to it ([09-rate-limiter](09-rate-limiter.md)). Routing policy can be conditioned on it ([08-routing-engine](08-routing-engine.md)). Because the principal is derived from the key, the caller never sends these dimensions in the request body — they cannot be spoofed by the payload, and a compromised key's blast radius is exactly one principal. A request MAY *refine* attribution with additional `metadata` tags (§5), but it can never *claim* a different principal than its key grants.

The contract guarantees:

- A missing or malformed `Authorization` header returns `unauthenticated` (§8), HTTP 401.
- A well-formed but invalid, revoked, or expired key returns `unauthenticated`, HTTP 401 — deliberately not distinguished from "missing," so that key-probing yields no information ([14-security](14-security.md)).
- A valid key whose principal lacks permission for the requested action (e.g. a non-prod key requesting a prod-only model) returns `permission_denied` (§8), HTTP 403.

---

## 4. Core Endpoints

Four endpoints constitute the public contract. Two are on the request path (`/chat/completions`, `/embeddings`); two are for operating against it (`/models`, `/health`). Each is specified below with purpose, method and path, and its request and response shapes. The full field-level schemas for the completions request and response — the two most complex — are pulled out into §5 and §6 to keep this section readable.

### 4.1 Chat / Completions

**Purpose.** The primary endpoint. Takes a canonical conversation (a list of messages, optionally with tools and multimodal content) and returns a completion. This is where routing, caching, failover, and cost metering all happen; the endpoint is intentionally the narrow waist through which the entire pipeline ([04-system-design](04-system-design.md)) runs.

**Method and path.**

```
POST /v1/chat/completions
```

**Request.** The canonical request schema, specified in full in §5. In brief, the caller supplies a `model` target selector (a *logical* model or a capability-based selector, never a hard vendor SDK call), the `messages`, generation parameters, optional `tools`, optional multimodal content, and optional routing, cache, and attribution directives.

**Response.** The canonical response schema, specified in full in §6. In brief: the generated `choices`, a normalized `finish_reason`, a `usage` block with token counts and estimated cost, and a `gateway` metadata block revealing which provider actually served the request, the cache outcome, and failover detail.

**Streaming.** If the request sets `stream: true`, the response is an SSE stream (§7) instead of a JSON body. Everything else about the request is identical; streaming is a response-mode flag, not a different endpoint. This keeps the caller's mental model singular — one endpoint, two delivery shapes.

The routing target in `model` is resolved by [08-routing-engine](08-routing-engine.md) against the caller's policy; a request that names a capability-based selector (e.g. "cheapest model that supports tool calling and a 128k context") is resolved to a concrete provider/model at request time, and the choice is reported back in the `gateway` block (§6.4) so the caller can see what they got.

### 4.2 Embeddings

**Purpose.** Turns text (or a batch of texts) into vector embeddings, through the same provider-neutral contract, routing, caching, and cost-metering machinery as completions. Embeddings are a distinct endpoint rather than a mode of completions because their request and response shapes genuinely differ — there are no messages, tools, or streaming — and forcing them into the completions schema would be the fidelity-sacrificing flattening §1.2 warns against.

**Method and path.**

```
POST /v1/embeddings
```

**Request schema.**

| Field | Type | Required | Description |
|---|---|---|---|
| `model` | string | Yes | Logical model or capability selector for an embedding model. |
| `input` | string \| string[] | Yes | One text, or a batch. A batch is embedded in one upstream call where the provider supports it. |
| `dimensions` | integer | No | Requested output dimensionality, for models that support truncation/Matryoshka embeddings. If unsupported by the target, returns `capability_unsupported` rather than silently ignoring. |
| `encoding_format` | `"float"` \| `"base64"` | No | Wire format for the returned vectors. Defaults to `float`. |
| `cache` | object | No | Cache directives, same shape as §5. |
| `metadata` | object | No | Attribution tags (§5). |

**Example request.**

```json
{
  "model": "text-embedding-default",
  "input": [
    "The gateway is provider-agnostic.",
    "Providers are translated to the canonical form."
  ],
  "encoding_format": "float",
  "metadata": { "feature": "semantic-search-index" }
}
```

**Response schema.**

| Field | Type | Description |
|---|---|---|
| `object` | string | Always `"list"`. |
| `data` | array | One entry per input, each `{ "index": int, "embedding": number[] \| string }`. Order matches `input`. |
| `model` | string | The logical model that was requested. |
| `usage` | object | `{ "prompt_tokens": int, "total_tokens": int, "estimated_cost": {...} }` (§6.3). |
| `gateway` | object | Gateway metadata block (§6.4) — which provider served it, cache outcome, latency, request id. |

**Example response.**

```json
{
  "object": "list",
  "data": [
    { "index": 0, "embedding": [0.0123, -0.0456, 0.0789, "..."] },
    { "index": 1, "embedding": [0.0210, -0.0310, 0.0410, "..."] }
  ],
  "model": "text-embedding-default",
  "usage": {
    "prompt_tokens": 18,
    "total_tokens": 18,
    "estimated_cost": { "currency": "USD", "amount": "0.00000036", "is_estimate": true }
  },
  "gateway": {
    "request_id": "req_01HZY3K9M2N4P6Q8R0S2T4V6",
    "served_by": { "provider": "openai", "model": "text-embedding-3-small" },
    "cache": { "outcome": "miss" },
    "attempts": [ { "provider": "openai", "outcome": "success", "latency_ms": 41 } ],
    "latency_ms": { "total": 44, "upstream": 41 }
  }
}
```

### 4.3 Models / Capabilities Discovery

**Purpose.** Lets a caller discover which logical models are available *to their principal* and — critically — what each one can do. This endpoint is how capability-based degradation (§1.1, principle 3) is made possible: a caller can ask the gateway what supports tool calling, what accepts images, what context window is available, before sending a request that assumes it. It turns capability from a runtime surprise into a design-time fact.

**Method and path.**

```
GET  /v1/models
GET  /v1/models/{model_id}
```

**Response schema (list).** An object `{ "object": "list", "data": [ Model, ... ] }` where each `Model` is:

| Field | Type | Description |
|---|---|---|
| `id` | string | The logical model id to pass as `model` in a request. |
| `object` | string | Always `"model"`. |
| `capabilities` | object | The capability descriptor (below). This is the load-bearing field. |
| `context_window` | integer | Maximum input tokens the logical model accepts. |
| `max_output_tokens` | integer | Maximum tokens it will generate. |
| `modalities` | object | `{ "input": ["text","image", ...], "output": ["text"] }`. |
| `status` | `"available"` \| `"degraded"` \| `"deprecated"` | Operational and lifecycle state. `deprecated` carries a `sunset_date`. |
| `pricing` | object | Indicative per-token pricing used for `estimated_cost` (§6.3), with a `currency` and an `as_of` date. Indicative, not billing-authoritative. |

The `capabilities` descriptor is a set of boolean and enumerated capability flags — for example `tool_calling`, `parallel_tool_calls`, `streaming`, `json_mode`, `structured_output`, `vision`, `system_prompt`. The exact set is versioned with the contract; the guarantee is that a caller can programmatically determine, per logical model, whether a capability their request needs is present. Because the descriptor is provider-neutral, a caller reasons about *capabilities*, never about which vendor happens to back the model today — and the backing can change without the caller's discovery logic changing.

**Example (single model).**

```json
{
  "id": "chat-default",
  "object": "model",
  "capabilities": {
    "streaming": true,
    "tool_calling": true,
    "parallel_tool_calls": true,
    "json_mode": true,
    "structured_output": true,
    "vision": true,
    "system_prompt": true
  },
  "context_window": 200000,
  "max_output_tokens": 8192,
  "modalities": { "input": ["text", "image"], "output": ["text"] },
  "status": "available",
  "pricing": {
    "currency": "USD",
    "as_of": "2026-07-01",
    "input_per_1k_tokens": "0.0030",
    "output_per_1k_tokens": "0.0150"
  }
}
```

Note what this decouples: `chat-default` is a logical model. It may be backed by Anthropic today and Bedrock tomorrow; the caller's discovery output and request code do not change. The concrete backing is a routing/config decision ([08-routing-engine](08-routing-engine.md)), surfaced only in the response `gateway` block after the fact.

### 4.4 Health

**Purpose.** A liveness and readiness signal for load balancers, orchestrators, and status pages. Deliberately unauthenticated at the liveness level (so infrastructure can probe it without a key) and lightweight (so probing is free). It reports the *gateway's* health, and optionally a coarse view of provider reachability — but it is not a per-provider dashboard; deep provider health lives in [13-observability](13-observability.md).

**Method and path.**

```
GET  /v1/health          # liveness: is the gateway process up?
GET  /v1/health/ready     # readiness: can it serve traffic (deps reachable)?
```

**Response schema.**

| Field | Type | Description |
|---|---|---|
| `status` | `"ok"` \| `"degraded"` \| `"unavailable"` | Overall serving status. |
| `version` | string | Gateway build/contract revision, for correlating incidents. |
| `checks` | object | Optional per-dependency coarse status (e.g. `cache_store`, `rate_limit_store`, `provider_reachability`), each `"ok"` \| `"degraded"` \| `"down"`. |

`GET /v1/health` returns HTTP 200 when the process is alive. `GET /v1/health/ready` returns 200 only when critical dependencies are reachable and 503 otherwise, so an orchestrator will not route traffic to an instance that cannot serve it. A `degraded` readiness (e.g. cache store down but providers reachable) still returns 200 because the gateway can serve — just without caching — and taking the instance out of rotation would be worse than serving degraded. This distinction between "cannot serve" and "serving degraded" is deliberate and is the whole reason liveness and readiness are separate endpoints.

**Example.**

```json
{
  "status": "degraded",
  "version": "2026-06-01+build.4821",
  "checks": {
    "rate_limit_store": "ok",
    "cache_store": "degraded",
    "provider_reachability": "ok"
  }
}
```

---

## 5. Canonical Request Schema

This is the request body for `POST /v1/chat/completions` — the center of the contract. Every field below is provider-neutral by construction; the mapping onto each vendor is [06-provider-abstraction](06-provider-abstraction.md)'s job. Fields are grouped by concern.

### 5.1 Field table

**Target selection**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `model` | string \| object | Yes | — | The routing target. Either a **logical model id** (a string like `chat-default`, resolved to a provider/model by routing) or a **capability-based selector** object (below). Never a raw vendor model name coupled to a vendor SDK call — that would defeat provider-neutrality. |
| `model.select` | object | No | — | Capability-based selection, e.g. `{ "requires": ["tool_calling"], "optimize": "cost", "min_context": 128000 }`. Resolves at request time to the cheapest/fastest concrete model satisfying `requires`. See [08-routing-engine](08-routing-engine.md). |

**Conversation**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `messages` | array | Yes | — | The ordered conversation. Each message is `{ "role": ..., "content": ... }` (§5.2). |

**Generation parameters**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `max_tokens` | integer | No | model default | Upper bound on generated tokens. Clamped to the target's `max_output_tokens`. |
| `temperature` | number `[0,2]` | No | `1.0` | Sampling temperature. Normalized across providers even where native ranges differ. |
| `top_p` | number `[0,1]` | No | `1.0` | Nucleus sampling. |
| `stop` | string \| string[] | No | — | Up to 4 stop sequences. |
| `frequency_penalty` | number `[-2,2]` | No | `0` | Where supported; on a target lacking it, returns `capability_unsupported` rather than dropping it silently. |
| `presence_penalty` | number `[-2,2]` | No | `0` | As above. |
| `seed` | integer | No | — | Best-effort determinism where the provider supports it; reported in `gateway` metadata whether it was honored. |
| `response_format` | object | No | — | `{ "type": "text" }`, `{ "type": "json_object" }`, or `{ "type": "json_schema", "schema": {...} }`. JSON/structured modes require the `json_mode`/`structured_output` capability. |

**Tools / function calling**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `tools` | array | No | — | Provider-neutral tool definitions (§5.3). Presence of this field requires the `tool_calling` capability. |
| `tool_choice` | `"auto"` \| `"none"` \| `"required"` \| object | No | `"auto"` | Controls whether/which tool the model must call. `object` names a specific tool. |

**Multimodal input**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| (within `messages[].content`) | array of parts | No | — | Content parts may be `text`, `image`, `audio`, or `file`, given **as references or inline data** (§5.4). Presence of a non-text part requires the corresponding modality capability. |

**Response mode**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `stream` | boolean | No | `false` | If `true`, the response is an SSE stream (§7) rather than a JSON body. |

**Routing hints and overrides**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `routing` | object | No | — | Caller hints that *bias but do not bypass* policy: `{ "prefer": ["anthropic"], "exclude": ["provider-x"], "max_latency_ms": 3000, "optimize": "latency" }`. Hard overrides (pinning a provider) are permitted only where policy allows and are audited. See [08-routing-engine](08-routing-engine.md). |

**Cache directives**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `cache` | object | No | policy default | `{ "mode": "allow" \| "deny" \| "readonly" \| "refresh", "ttl_seconds": int, "max_similarity_distance": number }`. `deny` forces a fresh generation (for requests that must not be served from a semantically-similar prior answer); `refresh` bypasses read but writes the fresh result. See [07-cache-design](07-cache-design.md). |

**Attribution and safety**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `metadata` | object (string→string) | No | — | Free-form tags for cost attribution and analytics (e.g. `{ "feature": "reply-suggestions", "tenant": "acme" }`). Refines, never replaces, the principal (§3). Bounded in count and size. |
| `user` | string | No | — | An opaque stable end-user identifier for abuse tracing and provider-side safety, forwarded where the provider supports it. Should not be PII. |

**Escape hatch**

| Field | Type | Required | Default | Description |
|---|---|---|---|---|
| `provider_options` | object | No | — | Namespaced, explicitly non-portable per-provider knobs, e.g. `{ "openai": { "logit_bias": {...} } }`. Applied only if the request lands on the named provider; ignored otherwise. Using it is a documented decision to couple to a provider (§1.2). |

### 5.2 Message shape

Each element of `messages` is:

```json
{ "role": "system | user | assistant | tool", "content": "<string or content-part array>", "tool_call_id": "<present only on role=tool>" }
```

The four roles are the neutral superset across providers. `system` is modeled as a message role even for providers (Anthropic) that carry the system prompt as a separate top-level field — the adapter lifts it out; the caller sees one uniform shape. `tool` messages carry the result of a tool the model asked to call, correlated by `tool_call_id`. This uniformity is exactly the abstraction §1.2 argues for: the caller writes one conversation shape, and the differences in how each provider represents system prompts and tool results are absorbed by [06-provider-abstraction](06-provider-abstraction.md).

### 5.3 Tool definition shape

```json
{
  "type": "function",
  "function": {
    "name": "get_weather",
    "description": "Get current weather for a location.",
    "parameters": { "type": "object", "properties": { "location": { "type": "string" } }, "required": ["location"] }
  }
}
```

Tool parameters are described with JSON Schema, which is the de facto neutral ground all major providers accept in some form. The gateway validates the schema shape and translates it to each provider's native tool representation. This is the canonical spelling of tool calling discussed in §1.2 — not any one vendor's field name.

### 5.4 Multimodal content parts

Non-text content is carried as an array of typed parts inside a message's `content`:

```json
{
  "role": "user",
  "content": [
    { "type": "text", "text": "What is in this image?" },
    { "type": "image", "source": { "kind": "url", "url": "https://example.com/x.png" } },
    { "type": "image", "source": { "kind": "base64", "media_type": "image/png", "data": "iVBORw0KG..." } }
  ]
}
```

Media is passed **as references or inline data**, never assumed to be uploaded out-of-band. The `source.kind` distinguishes a `url` (the gateway or provider fetches it) from `base64` inline bytes. A request carrying an `image` part requires the target model's `vision` modality; if routing cannot satisfy it, the gateway returns `capability_unsupported` (§8) — it never strips the image and answers the text alone, because a silently-degraded multimodal answer is worse than an honest failure.

### 5.5 Full request example

```json
{
  "model": "chat-default",
  "messages": [
    { "role": "system", "content": "You are a terse assistant." },
    { "role": "user", "content": "What is the weather in Paris? Use the tool." }
  ],
  "max_tokens": 512,
  "temperature": 0.2,
  "stop": ["\n\n"],
  "tools": [
    {
      "type": "function",
      "function": {
        "name": "get_weather",
        "description": "Get current weather for a location.",
        "parameters": {
          "type": "object",
          "properties": { "location": { "type": "string" }, "unit": { "type": "string", "enum": ["c", "f"] } },
          "required": ["location"]
        }
      }
    }
  ],
  "tool_choice": "auto",
  "stream": false,
  "routing": { "optimize": "latency", "max_latency_ms": 4000, "exclude": ["provider-x"] },
  "cache": { "mode": "allow", "ttl_seconds": 3600, "max_similarity_distance": 0.05 },
  "metadata": { "feature": "trip-planner", "tenant": "acme" },
  "user": "u_8891",
  "response_format": { "type": "text" }
}
```

Every field here is provider-neutral. Nothing in this request names a vendor except the optional, explicitly-non-portable `routing.exclude` hint. The same body, unchanged, can be served by Anthropic, OpenAI, Gemini, Bedrock, or a self-hosted model — which is the entire point of the contract.

---

## 6. Canonical Response Schema

The non-streaming response to `POST /v1/chat/completions`. It has two parts that must be understood separately: the **contract-stable payload** (choices, finish reason, usage) that callers depend on for correctness, and the **gateway metadata block** that exposes mechanism for observability without becoming something callers depend on (§6.5).

### 6.1 Top-level fields

| Field | Type | Description |
|---|---|---|
| `id` | string | Gateway-issued response id (the `request_id`). Primary correlation key for tracing ([13-observability](13-observability.md)). |
| `object` | string | Always `"chat.completion"`. |
| `created` | integer | Unix seconds when the gateway produced the response. |
| `model` | string | The **logical** model requested. Deliberately the logical id, not the concrete backing model — the caller asked for `chat-default` and that is what echoes back. The concrete model appears in `gateway.served_by`. |
| `choices` | array | The generated completions (§6.2). |
| `usage` | object | Token counts and estimated cost (§6.3). |
| `gateway` | object | Gateway metadata block (§6.4). |

### 6.2 Choice shape and normalized finish reason

Each `choices` element:

| Field | Type | Description |
|---|---|---|
| `index` | integer | Position in the choices array. |
| `message` | object | The assistant message: `{ "role": "assistant", "content": <string or null>, "tool_calls": [...] }`. `content` is null when the model chose to call a tool instead of speaking. |
| `finish_reason` | enum | **Normalized** stop reason (below). |

`finish_reason` is one of a fixed, provider-neutral set — the normalization of the many different stop-reason vocabularies providers use:

| Value | Meaning |
|---|---|
| `stop` | Natural completion or a `stop` sequence hit. |
| `length` | Truncated by `max_tokens` or the model's output limit. |
| `tool_calls` | The model is requesting one or more tool calls. |
| `content_filter` | The provider's safety system blocked or truncated output. |
| `error` | Generation failed after content began (streaming; §7.5). |

This normalization is quietly essential. OpenAI says `stop`/`length`/`tool_calls`/`content_filter`; Anthropic says `end_turn`/`max_tokens`/`tool_use`/`stop_sequence`; others differ again. A caller that branches on `finish_reason` — for example, to detect truncation and continue — must not have to know which provider answered. The gateway maps every provider's vocabulary into this one set, and *this* is what §1.2 means by preserving capability while hiding the vendor's spelling.

A tool call inside `message.tool_calls`:

```json
{ "id": "call_a1", "type": "function", "function": { "name": "get_weather", "arguments": "{\"location\":\"Paris\",\"unit\":\"c\"}" } }
```

`arguments` is a JSON string (the model's proposed call), correlated back on the next turn by a `tool` message carrying the matching `tool_call_id` (§5.2).

### 6.3 Usage block

| Field | Type | Description |
|---|---|---|
| `prompt_tokens` | integer | Input tokens billed. |
| `completion_tokens` | integer | Generated tokens billed. |
| `total_tokens` | integer | Sum. |
| `cached_tokens` | integer | Tokens served from provider-side prompt caching, where the provider reports it (0 otherwise). |
| `estimated_cost` | object | `{ "currency": "USD", "amount": "0.0021", "is_estimate": true }`. Computed from the concrete model's pricing at request time ([15-cost-tracking](15-cost-tracking.md)). Marked `is_estimate` because pricing snapshots and provider rounding mean the gateway's figure is authoritative-enough for attribution but is not the vendor invoice. |

Cost is surfaced *in the response*, not only in backend telemetry, because a caller often needs it at request time — to enforce a per-tenant budget, to decide whether to make a follow-up call, to show usage to their own end users. Putting it in the contract makes cost a first-class property of every call rather than a monthly archaeology exercise ([01-problem-statement §7](01-problem-statement.md)).

### 6.4 Gateway metadata block

This block exposes *what the gateway did*. It is the answer to "which provider actually served this, was it a cache hit, did it fail over, and how long did it take?"

| Field | Type | Description |
|---|---|---|
| `request_id` | string | Trace correlation id (mirrors top-level `id`). |
| `served_by` | object | `{ "provider": "anthropic", "model": "claude-...", "region": "us-east-1" }` — the concrete backing that produced the result. |
| `cache` | object | `{ "outcome": "hit" \| "miss" \| "bypass", "type": "exact" \| "semantic" \| null, "similarity": 0.98, "age_seconds": 120 }`. `type` and `similarity` present on a hit. See [07-cache-design](07-cache-design.md). |
| `attempts` | array | Ordered upstream attempts, each `{ "provider": ..., "model": ..., "outcome": "success" \| "failed", "error_class": ..., "latency_ms": ... }`. Length > 1 means failover occurred ([11-failover](11-failover.md)). |
| `failover` | object | `{ "occurred": true, "reason": "provider_timeout", "from": "openai", "to": "anthropic" }` when `attempts` shows a switch. |
| `routing` | object | `{ "target": "chat-default", "decision": "cost-optimized", "seed_honored": true }` — how the logical target resolved to `served_by`. |
| `latency_ms` | object | `{ "total": 812, "upstream": 640, "cache_lookup": 6, "queueing": 3 }` — the gateway's own overhead is `total − upstream`, made visible on purpose (the latency budget from [01-problem-statement §11](01-problem-statement.md) is only enforceable if it is measured). |

### 6.5 Why surface mechanism the caller must not depend on

There is an apparent contradiction in §6.4: the whole premise of the contract is that callers depend only on the stable, provider-neutral shape and *not* on which provider served them — yet the response tells them exactly which provider served them. Resolving this precisely matters, because getting it wrong reintroduces the coupling the gateway exists to remove.

The resolution is the distinction between **depending on** a value and **observing** it. The `gateway` block is observability data, not control-flow API. A caller may log it, chart it, alert on it, and cite `request_id` in a support ticket. A caller must **not** branch application logic on `served_by.provider` — that would re-couple them to a provider through the back door, and nothing in the contract's stability guarantees (§9) covers such a dependency. The value of surfacing it anyway is large and one-directional: when a request is slow, the caller sees whether it failed over; when a cost looks wrong, they see which model priced it; when an answer looks stale, they see it was a semantic cache hit at 0.98 similarity. Without this block, the gateway is a black box on the revenue-critical path — exactly the failure mode [01-problem-statement §6](01-problem-statement.md) names against opaque vendor products. So the contract surfaces the mechanism for *debuggability* while the *semantics* the caller codes against stay provider-neutral. The block is documented as "for observation, not for logic," and that sentence is the whole resolution.

### 6.6 Full response example

```json
{
  "id": "req_01HZY3K9M2N4P6Q8R0S2T4V6",
  "object": "chat.completion",
  "created": 1751731200,
  "model": "chat-default",
  "choices": [
    {
      "index": 0,
      "message": {
        "role": "assistant",
        "content": null,
        "tool_calls": [
          { "id": "call_a1", "type": "function", "function": { "name": "get_weather", "arguments": "{\"location\":\"Paris\",\"unit\":\"c\"}" } }
        ]
      },
      "finish_reason": "tool_calls"
    }
  ],
  "usage": {
    "prompt_tokens": 86,
    "completion_tokens": 24,
    "total_tokens": 110,
    "cached_tokens": 0,
    "estimated_cost": { "currency": "USD", "amount": "0.00061", "is_estimate": true }
  },
  "gateway": {
    "request_id": "req_01HZY3K9M2N4P6Q8R0S2T4V6",
    "served_by": { "provider": "anthropic", "model": "claude-sonnet-4", "region": "us-east-1" },
    "cache": { "outcome": "miss", "type": null },
    "attempts": [
      { "provider": "openai", "model": "gpt-4.1", "outcome": "failed", "error_class": "provider_unavailable", "latency_ms": 402 },
      { "provider": "anthropic", "model": "claude-sonnet-4", "outcome": "success", "latency_ms": 638 }
    ],
    "failover": { "occurred": true, "reason": "provider_unavailable", "from": "openai", "to": "anthropic" },
    "routing": { "target": "chat-default", "decision": "latency-optimized", "seed_honored": false },
    "latency_ms": { "total": 1074, "upstream": 1040, "cache_lookup": 5, "queueing": 2 }
  }
}
```

This response tells a complete operational story: OpenAI was tried first and was unavailable, the gateway failed over to Anthropic, which succeeded; the answer is a tool call; it cost an estimated $0.00061; the gateway added 34 ms of its own overhead. The caller, meanwhile, coded against nothing but `choices`, `finish_reason`, and `usage` — all provider-neutral.

---

## 7. Streaming Contract

When a request sets `stream: true`, the response is a `text/event-stream` (§2.1) of ordered SSE events rather than a single JSON body. Streaming is where a naive contract does the most damage ([01-problem-statement §4.3](01-problem-statement.md)), so the event model is specified precisely. The transport-level backpressure and cancellation mechanics live in [10-streaming](10-streaming.md); this section specifies the *contract* — the events, their order, and their guarantees.

### 7.1 Event types

Each SSE message carries an `event:` name and a `data:` JSON payload.

| Event | Payload | Purpose |
|---|---|---|
| `delta` | `{ "index": 0, "delta": { "content": "...", "tool_calls": [...] } }` | An incremental chunk of the assistant message — text tokens and/or partial tool-call arguments. |
| `usage` | `{ "prompt_tokens": ..., "completion_tokens": ..., "total_tokens": ..., "estimated_cost": {...} }` | Token and cost accounting, delivered as it accrues and finalized before `done` (§7.3). |
| `done` | `{ "finish_reason": "stop", "gateway": {...} }` | Terminal success event. Carries the normalized `finish_reason` and the full `gateway` metadata block (§6.4). |
| `error` | The error object (§8) | Terminal failure event. Mutually exclusive with `done`. |

The stream is also terminated by the SSE sentinel `data: [DONE]` after the terminal event, so clients that key off the sentinel and clients that key off the `done`/`error` event both terminate cleanly.

### 7.2 Ordering guarantees

The contract guarantees:

1. Zero or more `delta` events, in generation order, arrive first. Concatenating their `content` in arrival order reconstructs the full message; the caller never has to reorder.
2. Tool-call arguments may be split across multiple `delta` events; they are emitted in order and concatenate to valid JSON by the time the terminal event arrives.
3. Exactly **one** terminal event closes the stream: either `done` (success) or `error` (failure). Never both, never neither.
4. `usage` events may be interleaved but the **final** `usage` (authoritative totals) is emitted immediately before `done`.

These guarantees mean a caller can implement a stream consumer as a simple fold over `delta` events plus a single terminal branch, without defensive reordering or de-duplication logic — which is precisely the per-service complexity the gateway exists to absorb.

### 7.3 Incremental usage and cost

Token counts and cost cannot be known up front for a generation, so they are delivered incrementally. The gateway emits `usage` events as generation proceeds (carrying running `completion_tokens` and a running `estimated_cost`) and a final authoritative `usage` just before `done`. This lets a caller enforce a live budget ceiling mid-stream — e.g. cancel (§7.4) once a per-request cost threshold is crossed — rather than discovering the overrun only after paying for it. Incremental cost accounting is one of the concrete wins the gateway centralizes ([01-problem-statement §4.3](01-problem-statement.md), [15-cost-tracking](15-cost-tracking.md)); a hand-rolled per-service stream almost never does it.

### 7.4 Cancellation semantics

A caller cancels a stream by closing the HTTP connection (the standard SSE cancellation). On disconnect, the gateway:

- Stops reading from the upstream provider and, where the provider supports upstream cancellation, cancels the upstream generation so token billing stops as soon as possible.
- Finalizes cost accounting for tokens actually produced up to the cancellation point and records it against the principal ([15-cost-tracking](15-cost-tracking.md)) — cancellation does not make already-generated tokens free.
- Emits no further events (the connection is gone).

The contract's promise is that cancellation is *cheap and prompt*: closing the connection is sufficient, no separate cancel call is required, and the caller stops paying for tokens as fast as the upstream allows. This directly addresses the "user navigated away, stop paying" case in [01-problem-statement §4.3](01-problem-statement.md).

### 7.5 Mid-stream error behavior

The hardest streaming case is a failure *after* content has already been emitted. Once a `delta` has been sent, the gateway cannot transparently fail over to another provider — doing so would either duplicate already-emitted content or splice two different generations into one incoherent answer. The contract therefore draws a bright line:

- **Before the first `delta`**, an upstream failure is handled by the gateway's normal failover ([11-failover](11-failover.md)); the caller sees nothing but a slightly later first token. Failover is invisible pre-content.
- **After the first `delta`**, an upstream failure terminates the stream with an `error` event carrying `finish_reason: error` context, and the gateway does **not** silently switch providers. The caller receives the partial content it already got, plus an explicit terminal `error`, and decides whether to retry the whole request (safely, using its idempotency key, §2.4).

This is a deliberate honesty tradeoff: the gateway will not hide a mid-stream failure behind a seamless-looking answer, because a spliced or duplicated answer is a correctness violation, and correctness outranks smoothness (§1.1). The caller is told exactly what happened and given a safe way to retry.

### 7.6 Streaming and idempotency

A streamed response can carry an idempotency key. On the original request the gateway buffers the assembled final result. If the same key is replayed, the gateway returns the buffered result as a **non-streaming** JSON response (§6), because a stream's timing cannot be faithfully reproduced and a caller replaying a key wants the *result*, not a re-enacted token cadence. This limitation is stated explicitly so no caller expects a byte-and-timing-identical stream replay.

**Example stream (abbreviated).**

```
event: delta
data: {"index":0,"delta":{"content":"The weather in Paris"}}

event: delta
data: {"index":0,"delta":{"content":" is 14C and clear."}}

event: usage
data: {"prompt_tokens":86,"completion_tokens":19,"total_tokens":105,"estimated_cost":{"currency":"USD","amount":"0.00058","is_estimate":true}}

event: done
data: {"finish_reason":"stop","gateway":{"request_id":"req_01HZY...","served_by":{"provider":"anthropic","model":"claude-sonnet-4"},"cache":{"outcome":"miss"},"latency_ms":{"total":940,"upstream":905}}}

data: [DONE]
```

---

## 8. Error Model

Providers fail in wildly different vocabularies — different status codes, different bodies, different names for the same condition. The gateway's job is to present **one** normalized error taxonomy so that a caller writes error-handling once and it works no matter which provider failed underneath. This is the error-side mirror of `finish_reason` normalization (§6.2), and it is just as load-bearing.

### 8.1 Error shape

Every error, on every endpoint, has the same JSON shape:

```json
{
  "error": {
    "code": "provider_unavailable",
    "message": "All eligible providers failed for this request.",
    "http_status": 503,
    "retryable": true,
    "retry_after_ms": 1500,
    "request_id": "req_01HZY3K9M2N4P6Q8R0S2T4V6",
    "provider_context": {
      "attempts": [
        { "provider": "openai", "error_class": "5xx", "upstream_status": 503 },
        { "provider": "anthropic", "error_class": "timeout" }
      ]
    }
  }
}
```

| Field | Type | Description |
|---|---|---|
| `code` | string | Stable, provider-neutral error code from the taxonomy (§8.2). The field callers branch on. |
| `message` | string | Human-readable detail. **Not** contractually stable — for humans and logs, never for logic. |
| `http_status` | integer | The HTTP status also set on the response. |
| `retryable` | boolean | Whether a retry of the same request could plausibly succeed. |
| `retry_after_ms` | integer | Present when `retryable`; suggested backoff before retry. |
| `request_id` | string | Trace correlation ([13-observability](13-observability.md)). |
| `provider_context` | object | Optional, non-contractual detail about what failed upstream, for debugging — the error-model counterpart to §6.4's mechanism-surfacing. |

### 8.2 The taxonomy

| `code` | HTTP | Retryable | Meaning |
|---|---|---|---|
| `unauthenticated` | 401 | No | Missing, malformed, invalid, revoked, or expired key (§3). Not distinguished, by design. |
| `permission_denied` | 403 | No | Valid key, but the principal lacks rights for the action or target (e.g. prod-only model from a non-prod key). |
| `invalid_request` | 400 | No | Malformed body, bad field, schema violation. Retrying unchanged will fail again. |
| `capability_unsupported` | 422 | No | The request needs a capability (tool calling, vision, JSON mode) no eligible target provides (§1.1, §5.4). Explicit, never silent. |
| `rate_limited` | 429 | Yes | The principal's request/token rate limit is exceeded ([09-rate-limiter](09-rate-limiter.md)). `retry_after_ms` set. |
| `budget_exceeded` | 429 | No | The principal's spend budget is exhausted ([09-rate-limiter](09-rate-limiter.md), [15-cost-tracking](15-cost-tracking.md)). Distinct from `rate_limited` because retrying does not help — the budget must be raised. |
| `provider_unavailable` | 503 | Yes | All eligible providers failed (5xx, connection refused, circuit open) after failover ([11-failover](11-failover.md)). |
| `timeout` | 504 | Yes | The request exceeded its deadline across attempts. |
| `content_filtered` | 422 | No | The request or response was blocked by a safety system. `provider_context` may carry the category. |
| `internal` | 500 | Maybe | An unexpected gateway-side error. `retryable` reflects whether it is believed transient. |

### 8.3 Normalizing heterogeneous provider errors

The taxonomy is small on purpose. Providers emit dozens of distinct error conditions; collapsing them into ten neutral codes is what makes caller error-handling portable. The mapping — every provider error class → one canonical `code` — is owned by [06-provider-abstraction](06-provider-abstraction.md), because that is where provider knowledge lives, but the *result* is this fixed contract vocabulary. Two design rules govern the normalization:

1. **Distinguish only what changes the caller's action.** `rate_limited` and `budget_exceeded` both map to HTTP 429 but are separate codes because the caller's correct response differs: back off and retry versus stop and raise the budget. Conversely, a provider 500, a connection refusal, and an open circuit all become `provider_unavailable`, because the caller's correct action — treat as a retryable upstream outage — is identical.
2. **Never invent detail that is not portable into `code`.** Provider-specific nuance goes in the non-contractual `message` and `provider_context`, never into a new top-level code, so the taxonomy stays stable across provider changes. When a new provider introduces a novel failure mode, it maps to the closest existing code (or `internal` if truly novel) rather than expanding the contract.

The `retryable` flag is part of the contract precisely so callers do not re-derive retryability from status codes and provider quirks — the gateway, which has the provider knowledge, makes that call once. A `400 invalid_request` is never retryable; a `503 provider_unavailable` is; the caller reads the boolean and obeys it, and the retry-storm failure mode from [01-problem-statement §4.1](01-problem-statement.md) is designed out of the client.

---

## 9. Versioning and Deprecation Policy

The contract is a promise, and this section states exactly what the promise is and how it is allowed to change. Without a written policy, "backward compatible" is an argument to be had per-release; with one, it is a rule to be checked.

### 9.1 What is versioned, and how

Two levers, introduced in §2.2:

- **Major version in the path** (`/v1`, `/v2`). Changes only on a **breaking** change. Two major versions may run concurrently during a migration window.
- **Dated contract revision via `Gateway-Version` header**. Selects an additive, backward-compatible revision within a major version. Each principal has a pinned revision recorded at onboarding; omitting the header uses the pinned one, so new default behavior never reaches a caller who did not opt in.

### 9.2 Backward-compatibility rules (within a major version)

The following are **non-breaking** and may ship in a new dated revision without a major bump:

- Adding a new optional request field.
- Adding a new field to a response object (callers must ignore unknown fields — this is a stated client obligation).
- Adding a new value to an *open* enumeration that is documented as extensible (e.g. a new capability flag in `/models`).
- Adding a new endpoint.
- Loosening a validation constraint.

The following are **breaking** and require a new major version:

- Removing or renaming any request or response field.
- Changing a field's type or the meaning of a value.
- Adding a value to a *closed* enumeration that callers exhaustively switch on (`finish_reason`, error `code`) — these are explicitly closed sets, and growing them is breaking, which is why the taxonomy in §8.2 is deliberately small and stable.
- Making an optional field required, or tightening validation such that previously-valid requests fail.
- Changing a default that alters response semantics for a caller on a pinned revision.

The single client obligation that makes additive evolution possible is stated plainly: **callers must ignore unknown fields and tolerate new optional data.** A caller that hard-fails on an unexpected response field has opted out of the compatibility guarantee.

### 9.3 Deprecation timeline

When a major version or a logical model is to be retired:

1. **Announcement (T0).** The deprecation is published, with a `sunset_date`, and surfaced in-band: deprecated logical models carry `status: "deprecated"` and a `sunset_date` in `/models` (§4.3), and deprecated-version responses carry a `Deprecation: true` and `Sunset: <date>` header (per the relevant HTTP deprecation conventions).
2. **Support window (T0 → sunset).** Minimum **12 months** for a major API version; the deprecated version keeps working unchanged. For a logical model whose *backing* changes, there is no caller-visible deprecation at all — that is the whole point of the logical layer (§4.3) and needs no window.
3. **Sunset (T ≥ sunset_date).** The deprecated version returns `invalid_request` with a message pointing at the successor. It is never silently rerouted to the new version, because a silent reroute could change semantics under a caller who never migrated.

The asymmetry is deliberate: swapping the *provider* behind a logical model is a zero-notice config change (the contract did not move), while changing the *contract* is a 12-month, loudly-signaled event. That asymmetry is the version-level expression of the gateway's core value — provider churn is absorbed, contract churn is rare and announced.

---

## 10. Rate-Limit and Budget Signaling

The gateway enforces token-aware rate limits and spend budgets per principal ([09-rate-limiter](09-rate-limiter.md)). The contract's job is to make that enforcement *legible* so a well-behaved caller can pace itself rather than discovering a limit only by being rejected. Every response to a request-path endpoint carries quota headers:

| Header | Meaning |
|---|---|
| `RateLimit-Limit-Requests` | Request-per-window ceiling for the principal. |
| `RateLimit-Remaining-Requests` | Requests remaining in the current window. |
| `RateLimit-Limit-Tokens` | Token-per-window ceiling (the limit that actually matters for LLMs). |
| `RateLimit-Remaining-Tokens` | Tokens remaining in the current window. |
| `RateLimit-Reset` | Seconds until the window resets. |
| `Budget-Limit` | The principal's spend budget for the current budget period (e.g. `"USD 5000.00"`). |
| `Budget-Remaining` | Remaining spend in the period. |
| `Budget-Reset` | Seconds until the budget period rolls over. |

Both request-count and **token** limits are surfaced, because for LLM traffic the token limit is the one that binds first — a caller can be well under its request quota and still be throttled on tokens ([01-problem-statement §4.7](01-problem-statement.md)). Surfacing tokens explicitly lets a caller reason in the currency the gateway actually meters.

When a limit is hit, the response is `rate_limited` or `budget_exceeded` (§8.2) with `retry_after_ms` (for the retryable rate-limit case) and these same headers, so a caller always knows both *that* it was limited and *when* it can proceed. The two are separated deliberately: `rate_limited` clears with time and is retryable; `budget_exceeded` does not clear with time and is not retryable — it needs a human to raise the budget. Encoding that difference in the contract (distinct codes, distinct `retryable` values) is what lets a caller build correct backoff instead of hammering a budget wall. On a streamed request, budget signaling is also delivered incrementally via `usage` events (§7.3) so a caller can stop mid-generation before crossing a ceiling.

---

## 11. Design Tradeoffs and Alternatives

Every choice in this specification traded something away. This section states the significant ones honestly; the full decision records live in [decisions/](decisions/).

### 11.1 A neutral schema versus mirroring OpenAI's API verbatim

This is the single most consequential decision in the document, and it deserves an honest hearing of the option we *rejected*.

The tempting alternative is to make the gateway **OpenAI-API-compatible**: adopt OpenAI's request/response schema verbatim, so that any existing OpenAI SDK or code points at the gateway by changing only the base URL. This is a real, popular pattern — much of the ecosystem has standardized on the OpenAI wire format as a de facto lingua franca, and the pull toward it is strong.

Its advantages are genuine and worth naming:

- **Zero-friction adoption.** Callers already using OpenAI SDKs integrate by changing a URL. No new client, no relearning.
- **Ecosystem leverage.** Every tool, framework, and library that speaks the OpenAI format works immediately.
- **Familiarity.** The schema is already in engineers' heads.

And yet we reject it as the *canonical* contract, for reasons that go to the heart of the gateway's purpose:

- **It privileges one vendor forever.** If the canonical form *is* OpenAI's form, then OpenAI is the reference implementation and every other provider — Anthropic, Gemini, Bedrock, self-hosted — is a translation *away from native* into a competitor's shape. The abstraction is no longer neutral; it is OpenAI-shaped, and its seams show worst exactly where other providers are strongest. This quietly re-establishes the vendor-centricity the gateway exists to dissolve ([01-problem-statement](01-problem-statement.md)).
- **It inherits another company's design decisions and their churn.** Mirroring OpenAI's schema means every time OpenAI changes their API, our "neutral" contract is under pressure to follow — we would be tracking a vendor's roadmap instead of owning our own. The stability promise of §9 becomes contingent on a third party.
- **It flattens or awkwardly encodes non-OpenAI capabilities.** Capabilities that other providers express more naturally (certain multimodal shapes, safety controls, tool-calling variants) must be bent into OpenAI's spelling, which is the fidelity loss §1.2 warns against — just tilted toward one vendor instead of toward the lowest common denominator.

So the decision is a deliberate trade: **we give up frictionless drop-in adoption to keep genuine provider-neutrality and contract ownership.** We judge that worth it because the gateway's entire reason to exist is to not be coupled to a provider, and adopting a provider's schema as canonical is coupling to a provider.

We soften the cost of that trade without surrendering the principle: the neutral contract is close enough to the industry-standard shape that migration is mechanical, and an **optional OpenAI-compatible *facade*** can be offered as a thin translation layer *in front of* the canonical contract for teams that want the drop-in path — explicitly labeled as a compatibility shim, not the spine. That keeps the canonical form neutral (the thing everything else is built on) while still offering a low-friction on-ramp to those who want it. The facade is a convenience; the canonical contract is the promise. That separation is the resolution, and it is recorded in [decisions/](decisions/).

### 11.2 SSE versus WebSockets/gRPC for streaming

Covered in §2.1: we chose SSE for its ubiquity and proxy-friendliness, giving up bidirectional streaming and binary efficiency the workload does not need. Recorded in [decisions/](decisions/) and elaborated in [10-streaming](10-streaming.md).

### 11.3 Logical models versus exposing raw provider model names

We expose *logical* models (`chat-default`) and capability selectors rather than raw provider model names as the primary target. This gives up the caller's ability to pin an exact vendor model by default — a real loss for the rare caller who wants precisely `gpt-4.1` and nothing else — in exchange for the swap-the-backing-without-a-code-change property that is central to the gateway's value (§4.3, §9.3). The escape hatches (`routing.prefer`, a policy-gated hard pin, `provider_options`) let that rare caller opt back into specificity, explicitly and auditably, rather than making specificity the default and neutrality the exception.

### 11.4 Rich gateway metadata versus a minimal response

Surfacing the full `gateway` block (§6.4) and `provider_context` in errors (§8.1) adds response size and exposes internal mechanism. We accept that cost because opacity on the revenue-critical path is precisely the vendor-black-box failure the gateway exists to avoid ([01-problem-statement §6](01-problem-statement.md)). The guardrail (§6.5) — observe it, do not build logic on it — is what keeps the exposure from becoming a new coupling.

---

*Next: [06-provider-abstraction](06-provider-abstraction.md) specifies the translation layer that maps this canonical contract to and from each provider's native API — the machinery that makes the neutrality promised here real. See [08-routing-engine](08-routing-engine.md) for how a logical `model` target resolves to a concrete provider, [07-cache-design](07-cache-design.md) for the cache directives and outcomes referenced throughout, and [decisions/](decisions/) for the recorded rationale behind the tradeoffs in §11. Return to the [README](../README.md) for the full document map.*
