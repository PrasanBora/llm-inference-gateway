# API Guide

For application teams calling the gateway.

This is a consumer-facing quickstart, verified against the code in
[`internal/canonical/`](../internal/canonical/) and
[`internal/ingress/`](../internal/ingress/) rather than against the contract
document. [05-api-specification.md](05-api-specification.md) is the normative
design of the contract and is the right place to understand *why* it is shaped
this way; where it and the running code disagree, this guide follows the code and
says so.

## Contents

1. [The shape of the thing](#1-the-shape-of-the-thing)
2. [Authentication](#2-authentication)
3. [A non-streaming request](#3-a-non-streaming-request)
4. [A streaming request](#4-a-streaming-request)
5. [The `gateway` metadata block](#5-the-gateway-metadata-block)
6. [Errors, and which ones to retry](#6-errors-and-which-ones-to-retry)
7. [Cache directives](#7-cache-directives)
8. [Routing hints](#8-routing-hints)
9. [Discovering models](#9-discovering-models)
10. [Things the spec describes that the code does not do yet](#10-things-the-spec-describes-that-the-code-does-not-do-yet)

---

## 1. The shape of the thing

You send one shape of request and get one shape of response, whichever vendor
actually serves it. You never name a vendor, never hold a provider credential,
and never learn which model answered unless you go looking in the metadata.

Two endpoints matter to you:

```
POST /v1/chat/completions     completions, unary and streaming
GET  /v1/models               which logical models exist and what they support
```

Two more exist and are unauthenticated, for infrastructure:

```
GET  /health                  liveness — always 200 if the process is up
GET  /health/ready            readiness
```

There is nothing else. In particular there is **no `/v1/embeddings`** and **no
`GET /v1/models/{id}`**, despite what 05 §4.2 and §4.3 describe; both return a
plain-text 404. Health is at `/health`, not `/v1/health`.

The model you ask for is a **logical model** — an alias like `chat-default` that
your platform team declares. The concrete vendor model behind it is a
configuration decision that can change without you doing anything, which is the
entire point.

### One thing to know before you write the client

**The request decoder rejects unknown fields.** `internal/ingress/server.go`
calls `DisallowUnknownFields()`, so a typo like `"temprature"` or a field from a
newer gateway revision returns `400 invalid_request` rather than being ignored.
This catches real typos, but it also means you cannot send a field the deployment
you are talking to does not know about. Send exactly the fields below.

---

## 2. Authentication

One header:

```
Authorization: Bearer <your-api-key>
```

The `Bearer ` prefix is matched case-insensitively; the key is trimmed. That is
the whole scheme — there is no signature, no client-side secret rotation, and no
provider credential on your side. The gateway holds provider keys centrally
(ADR-0009); you hold one gateway key.

Your key resolves to a **principal**: a `(team, product, environment)` triple
plus a key id, a set of scopes, and a policy reference. Everything the gateway
attributes — cost, rate limits, budgets, routing bundles, workload
classification — hangs off that principal, and it is derived from the credential
and **never from your request body**. You cannot claim a different team by
setting a field.

Every authentication failure — missing header, wrong scheme, unknown key, revoked
key, expired key — returns the identical error:

```json
{"error":{"code":"unauthenticated","message":"missing or invalid API key","http_status":401,"retryable":false,"request_id":"req_..."}}
```

They are deliberately indistinguishable so that probing yields no information
about which keys exist.

If your principal lacks a scope a routing policy requires, you get
`permission_denied` (403) instead — that is authorization, not authentication,
and the distinction is real.

---

## 3. A non-streaming request

```bash
curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer glw_local_dev_key' \
  -H 'Content-Type: application/json' \
  -d '{
    "model": "chat-default",
    "messages": [
      {"role": "system", "content": "You are a terse assistant."},
      {"role": "user", "content": "What is the weather in Paris?"}
    ],
    "max_tokens": 256
  }'
```

### Request fields

| Field | Type | Notes |
|---|---|---|
| `model` | string | **Required.** A logical model id. |
| `messages` | array | **Required, non-empty.** Roles: `system`, `user`, `assistant`, `tool`. A `tool` message must carry `tool_call_id`. |
| `max_tokens` | int | Must be positive. Clamped down to the target's output ceiling. |
| `temperature` | float | Must be in `[0, 2]`. Requires the `sampling_params` capability — see the note below. |
| `top_p` | float | Must be in `[0, 1]`. Same capability. |
| `stop` | **array of strings** | Must be an array. A bare string is rejected. |
| `frequency_penalty`, `presence_penalty` | float | See §10 — these are silently dropped on some providers. |
| `seed` | int64 | Requires the `seed` capability. |
| `response_format` | object | `{"type": "text"\|"json_object"\|"json_schema", "schema": {...}}`. `json_object` requires `json_mode`; `json_schema` requires `json_schema`. |
| `tools` | array | `{"type":"function","function":{"name","description","parameters"}}`, `parameters` being JSON Schema. Requires `tools`. |
| `tool_choice` | string or object | `"auto"`, `"none"`, `"required"`, or `{"type":"function","function":{"name":"..."}}`. |
| `stream` | bool | A **response-mode flag**, not a different endpoint. |
| `routing` | object | See §8. |
| `cache` | object | See §7. |
| `metadata` | object | String→string. Refines attribution within your principal. |
| `user` | string | Opaque caller-supplied identifier. |
| `provider_options` | object | Namespaced escape hatch: `{"anthropic": {...}}`. Applied only if the request lands on that provider, ignored otherwise. Using it is a documented decision to couple to a provider. |

Message `content` is either a plain string or an array of typed parts:

```json
{"role":"user","content":[
  {"type":"text","text":"What is in this image?"},
  {"type":"image","source":{"kind":"base64","media_type":"image/png","data":"iVBOR..."}}
]}
```

Part types are `text`, `image`, `audio`, `file`. A `source` is either
`{"kind":"url","url":...}` or `{"kind":"base64","media_type":...,"data":...}`.

### Capabilities are checked, not silently dropped

If you send a parameter the selected model does not support, you get
`capability_unsupported` (422) naming the missing capability — you do **not** get
an answer generated without it. This matters more than it sounds: several current
frontier models reject `temperature` outright rather than ignoring it, so
"forward it and hope" would turn a working request into a vendor 400, and
"drop it quietly" would change the answer you get without telling you.

The capabilities a request implies are derived from its shape:
`stream` → `streaming`, `tools` → `tools`, `seed` → `seed`,
`temperature`/`top_p` → `sampling_params`,
`response_format` → `json_mode` or `json_schema`,
an image part → `vision`, an audio part → `audio_input`.

### Response

```json
{
  "id": "req_9f2c...",
  "object": "chat.completion",
  "created": 1730000000,
  "model": "chat-default",
  "choices": [{
    "index": 0,
    "message": {"role": "assistant", "content": "It is 14C and clear.", "tool_calls": null},
    "finish_reason": "stop"
  }],
  "usage": {"prompt_tokens": 86, "completion_tokens": 19, "total_tokens": 105, "cached_tokens": 0},
  "gateway": { ... }
}
```

`model` echoes the **logical** id you asked for, not the concrete backing model.
`id` is the gateway's request id, and it is also returned in the `X-Request-Id`
response header on every response including errors — cite it in support tickets.

`message.content` is `null` when the model chose to call a tool instead of
speaking. Check `finish_reason` before assuming there is text.

`finish_reason` is a **closed** set of five values, and you can branch on it
exhaustively regardless of who answered:

| Value | Meaning |
|---|---|
| `stop` | Natural completion. |
| `length` | Truncated by the output limit. Your answer is incomplete. |
| `tool_calls` | The model is requesting a tool. `message.tool_calls` is populated. |
| `content_filter` | A safety stop. This is a **complete and honest outcome**, not an error. |
| `error` | Declared in the contract but never produced by the current code — a failure arrives as an error response or a terminal `error` event instead. |

Tool call arguments are always a JSON **string**, whatever the underlying vendor
sent:

```json
{"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":"{\"location\":\"Paris\"}"}}
```

To answer a tool call, echo the assistant turn back and append a `tool` message
correlated by `tool_call_id`:

```json
{"messages": [
  ...,
  {"role":"assistant","tool_calls":[{"id":"call_abc","type":"function","function":{"name":"get_weather","arguments":"{\"location\":\"Paris\"}"}}]},
  {"role":"tool","tool_call_id":"call_abc","content":"14C, clear"}
]}
```

`usage.cached_tokens` reports provider-side prompt caching where the vendor
reports it. `usage.estimated_cost` is declared in the contract but is only
populated on a cache hit today — see §10.

---

## 4. A streaming request

Set `"stream": true`. Same endpoint, same body.

```bash
curl -N localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer glw_local_dev_key' \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"Hello"}],"stream":true}'
```

Response headers: `Content-Type: text/event-stream`, `Cache-Control: no-cache`,
`Connection: keep-alive`, `X-Accel-Buffering: no` (the last defeats proxy
buffering, which would otherwise hold tokens and destroy the time-to-first-token
property streaming exists for).

### Framing

Each event is a standard SSE frame: an `event:` line naming the type, a `data:`
line carrying **one complete, self-contained JSON object**, and a blank line.

```
event: delta
data: {"id":"req_9f2c","object":"stream.delta","index":0,"delta":{"type":"text","text":"It"},"seq":2}

```

The `data:` payload is never a fragment you must concatenate across frames. The
stream is a sequence of typed events, not a chunked JSON document.

### The six event types

| `event:` | `object` | Payload |
|---|---|---|
| `open` | `stream.open` | `{"id","object","model","provider","created"}` — emitted exactly once, before any content. `model` and `provider` name what routing actually selected. **Carries no `seq`.** |
| `delta` | `stream.delta` | `{"id","object","index","delta":{"type":"text","text":"..."},"seq"}` — one incremental unit of assistant content. |
| `tool_call.delta` | `stream.tool_call.delta` | `{"id","object","index","tool_call":{"id","name","arguments_delta"},"seq"}` — `id` and `name` arrive **once, on the first fragment** for that index; later fragments carry only `arguments_delta`. |
| `usage` | `stream.usage` | `{"id","object","usage":{...},"estimated","seq"}` — a cumulative accounting snapshot. Advisory. `estimated: true` means the gateway is counting locally because the provider has not reported yet. |
| `done` | `stream.done` | `{"id","object","finish_reason","usage","gateway","seq"}` — clean terminal. Its `usage` is **authoritative**. |
| `error` | `stream.error` | `{"id","object","error":{...},"seq"}` — failure terminal. |

Note the `delta` payload shape carefully: the incremental text is at
`delta.type` / `delta.text`, **not** `delta.content`, and tool calls are a
separate event type rather than a `tool_calls` key inside `delta`. 05 §7.1
describes an older four-event shape with `delta.content`; the code implements the
six-event model from [10-streaming §2](10-streaming.md) and that is what is on
the wire.

### Ordering guarantees

A well-formed stream is:

> exactly one `open`, then any interleaving of `delta` / `tool_call.delta` /
> `usage`, then **exactly one** terminal event — `done` or `error`, never both,
> never neither.

Enforced properties you can rely on:

- **`open` is first.** Always, and only once. If an adapter emits its own `open`,
  the gateway suppresses the duplicate.
- **Exactly one terminal.** The writer latches after the first terminal event and
  refuses a second.
- **`seq` is monotonic** across every event *except* `open`, which has none. It
  starts at 1 on the first sequenced event. Use it to detect a gap if the
  transport tears.
- **Deltas are additive and never retracted.** Once text is on the wire it is a
  promise. This is exactly why mid-stream failover is unsafe.
- **Tool-call arguments concatenate to valid JSON** by the time the terminal
  event arrives. The *number* of fragments is not guaranteed and differs by
  provider — one splits mid-key, another sends the whole object at once. Do not
  parse a partial `arguments_delta`.

### The `[DONE]` sentinel

After the terminal event — after `done` **and** after `error` — the gateway
writes:

```
data: [DONE]

```

with no `event:` line. Clients that key off the sentinel and clients that key off
`done`/`error` both terminate cleanly. If you disconnect, or the connection dies,
you may see neither: the socket is gone and there is nothing to write to.

### Terminating on `error`

```json
{"id":"req_9f2c","object":"stream.error",
 "error":{"type":"provider_unavailable","code":"","message":"the provider is unavailable",
          "retryable":false,"delivered_content":true,"usage":{...}},
 "seq":41}
```

Two fields carry the weight:

- **`type`** is the canonical error code (§6). The separate `code` field is
  declared in the struct but is never populated — read `type`.
- **`delivered_content`** tells you whether a partial answer is already on
  screen. `false` means a clean failure and a whole-request retry is safe;
  `true` means a partial answer was delivered, and `retryable` will be `false`
  regardless of the underlying code — a transparent retry would splice two
  different generations into one incoherent answer.

`error.usage` reports what was consumed before the failure. Those tokens were
generated and are billed.

### Cancellation

Closing the connection cancels the upstream generation. The gateway's stream pump
closes the provider stream unconditionally on every exit path, which tears down
the upstream HTTP connection and stops the provider generating — so you stop
paying for tokens nobody will read. The cancellation is asserted at the upstream
boundary in the conformance suite, not merely at the gateway's own exit.

Already-generated tokens are still charged. Cancelling stops further spend; it
does not make what was produced free.

### Timeouts

Three separate deadlines bound a stream, and they detect different failures:
time-to-first-token (the provider never starts), inter-token idle (it stalls
mid-generation), and total duration (it runs unboundedly long). Any of them
expiring produces a terminal `error` event with `type: "timeout"`. Defaults are
30s / 30s / 10m; your platform team can change them.

---

## 5. The `gateway` metadata block

Every unary response, and the `done` event of every stream, carries a `gateway`
object.

```json
"gateway": {
  "request_id": "req_9f2c...",
  "served_by": {"provider": "anthropic", "model": "claude-sonnet-5", "region": "us"},
  "cache": {"outcome": "miss", "type": null},
  "attempts": [
    {"provider":"anthropic","model":"claude-sonnet-5","outcome":"success","latency_ms":812}
  ],
  "routing": {"target": "chat-default", "decision": "static"},
  "latency_ms": {"total": 831, "upstream": 812, "cache_lookup": 3},
  "degradations": []
}
```

**This block is for observation, not for logic.** Log it, chart it, alert on it,
cite `request_id` in a ticket. Do **not** branch application behavior on
`served_by.provider` — that re-couples you to a vendor through the back door, and
nothing in the contract's stability guarantees covers such a dependency.

| Field | What it tells you |
|---|---|
| `request_id` | The join key across every log, span, and metric for this request. Also in the `X-Request-Id` header. |
| `served_by` | The concrete provider, model, and region that produced the answer. Absent if nothing upstream ran. On a cache hit it names the model that **originally** produced the cached answer. |
| `cache.outcome` | `hit`, `miss`, or `bypass`. |
| `cache.type` | `"exact"`, `"semantic"`, or `null`. |
| `cache.similarity` | Present on a semantic hit. |
| `cache.age_seconds` | Present on a hit. |
| `attempts[]` | Every upstream try: `provider`, `model`, `region`, `outcome`, `error_class`, `latency_ms`, `retry`. More than one entry means failover happened. `outcome` can also be `"skipped"` for a candidate the circuit breaker gated out before it was contacted. |
| `failover` | Present when the plan switched targets: `{occurred, reason, from, to}`. |
| `routing.target` | The logical model you asked for. |
| `latency_ms.total` / `.upstream` | Gateway overhead is `total − upstream`. Making that subtractable is the point of reporting both. |
| `latency_ms.cache_lookup` | Duration of the whole cache stage, including the semantic embedding round trip when that tier is on. |
| `degradations[]` | Every fail-open / last-known-good / best-effort path taken while serving this request, as `{stage, kind, reason}`. Empty is the normal case. |

`degradations` is the most operationally useful field here and is worth logging
unconditionally. Kinds you may see: `cache_miss_through`,
`semantic_miss_through`, `config_last_known_good`, `telemetry_dropped`,
`metering_dropped`, `limiter_fail_open`, `limiter_fail_closed`,
`secrets_fail_closed`, `provider_failover`, plus routing-stage kinds
`unknown_candidate`, `degraded_route`, `stale_signal`, and the egress kind
`stream_cancelled`.

`routing.decision` is currently the constant string `"static"` on every response
regardless of which strategy actually ran. `routing.seed_honored` and
`latency_ms.queueing` are declared in the contract and never populated. See §10.

---

## 6. Errors, and which ones to retry

Every error, on the endpoints that produce one, has the same envelope:

```json
{"error": {
  "code": "provider_unavailable",
  "message": "the provider is unavailable",
  "http_status": 503,
  "retryable": true,
  "retry_after_ms": 1000,
  "request_id": "req_9f2c...",
  "provider_context": {"attempts": [{"provider":"anthropic","error_class":"5xx","upstream_status":503}]}
}}
```

**Read `retryable`. Do not re-derive retryability from the HTTP status.** That
boolean is part of the contract precisely so you do not have to encode provider
quirks in your client; the gateway, which has the provider knowledge, makes the
call once. Client-side retry logic that guesses is how a provider blip becomes a
retry storm.

The taxonomy is a **closed** set of ten codes:

| Code | HTTP | Retryable | What it means and what to do |
|---|---|---|---|
| `unauthenticated` | 401 | no | Missing, malformed, unknown, revoked, or expired key. Fix the credential. |
| `permission_denied` | 403 | no | Your principal lacks a required scope. Ask your platform team. |
| `invalid_request` | 400 | no | Malformed body, unknown field, failed validation, or a request the provider rejected as invalid. Retrying unchanged fails again. |
| `capability_unsupported` | 422 | no | No eligible target supports something your request requires. The message names the missing capability. Change the request or the model. |
| `rate_limited` | 429 | **yes** | Back off and retry. Honor `retry_after_ms` (also surfaced as the `Retry-After` header in whole seconds, floored at 1). |
| `budget_exceeded` | 429 | **no** | A spend ceiling was reached. Retrying will not help — stop and get the budget raised. Same status as `rate_limited`, different code, because the correct action is opposite. |
| `provider_unavailable` | 503 | **yes** | Upstream failure, connection refusal, or an open circuit — the gateway has already retried and failed over as far as policy allows. |
| `timeout` | 504 | **yes** | The request ran out of its deadline. |
| `content_filtered` | 422 | no | Blocked by a safety system. |
| `internal` | 500 | no | A gateway-side fault. Cite `request_id`. |

Two codes are worth internalizing because getting them backwards is expensive:

- **`rate_limited` vs `budget_exceeded`** — both 429. The first says wait; the
  second says stop.
- **`internal` on a provider 401** — if the *gateway's* provider credential is
  bad, you get `internal`, not `401`. Surfacing the gateway's credential problem
  as your authentication failure would send you chasing a key that is not the
  problem.

`message` and `provider_context` are non-contractual debugging detail. The
underlying upstream error text is deliberately **not** in `message` — a provider
error body can echo prompt content or a credential — so it stays server-side.

`request_id` is always present.

### Two error shapes that are not this envelope

Requests to an unregistered path or with the wrong method are answered by Go's
router before the gateway's error handling runs, and come back as **plain text**
404 / 405. `X-Request-Id` is still set. Treat any non-JSON error body as
"you called something that does not exist."

---

## 7. Cache directives

```json
{"cache": {"mode": "allow", "ttl_seconds": 300, "max_similarity_distance": 0.005}}
```

| `mode` | Read | Write | Use it when |
|---|---|---|---|
| *(omitted)* | ✓ | ✓ | The default. |
| `allow` | ✓ | ✓ | You are explicitly asserting that any reasonable answer is fine — this is what makes a `temperature > 0` request cacheable. |
| `deny` | ✗ | ✗ | You need a genuinely fresh generation and nothing stored. Always honored. |
| `readonly` | ✓ | ✗ | You are happy to be served an existing answer but this exchange must not persist. |
| `refresh` | ✗ | ✓ | You want a fresh generation *and* want it to seed the cache. |

An **unrecognized** mode resolves as `deny`, not as the permissive default — a
typo like `"nocache"` must not turn into caching.

`ttl_seconds` may only **shorten** an entry's lifetime; a value above the
deployment ceiling is silently clamped down. `max_similarity_distance` may only
**tighten** the semantic threshold, never loosen it.

Some things a directive cannot buy, because they are correctness floors your
platform sets and you cannot waive on your end user's behalf: content classified
non-persistable is never stored, a request classified as requiring freshness is
never served from cache, and a request declaring tools that are not on the
operator's read-only list is never cached — unless `tool_choice` is `"none"`, in
which case the model cannot call a tool and there is no side effect to replay.

By default a request with `temperature > 0` and no `seed` is **not** cacheable:
you asked for sampling, and serving one sample forever would defeat that. Supply
a `seed` (which is part of the cache key, so different seeds never share an
entry) or set `cache.mode: "allow"`.

Whether the semantic tier is even consulted for your traffic is an operator
decision, keyed to a workload class assigned from your principal. You cannot
opt yourself in.

---

## 8. Routing hints

```json
{"routing": {"exclude": ["openai"], "prefer": ["anthropic/claude-sonnet-5"], "max_latency_ms": 2000, "optimize": "cost"}}
```

The governing rule is one sentence:

> A hint may express a **stronger preference**, never a **weaker guarantee**.

You can narrow the eligible set and reorder within it. You cannot widen it — not
past a policy constraint, not past a residency rule, not onto a target your
principal is not permitted.

| Hint | Effect |
|---|---|
| `exclude` | Pure narrowing, always honored. Entries match a bare provider name (`"openai"`), a `provider/model` pair, or the full `provider:model@region` key. |
| `prefer` | Pure reordering, applied **after** filtering. Preferred candidates lead; the gateway's order survives inside each group. An entry naming something not eligible is ignored, not an error — a preference for a target that is down is still a preference. |
| `max_latency_ms` | Honored only if it is **tighter** than policy's bound. A looser value is refused. |
| `optimize` | `cost`, `latency`, `quality`, or `availability`. Reranks within the eligible set. Refused when the policy strategy is `weighted`, `canary`, or `pinned` — those allocate traffic *by policy*, and letting one caller opt out of a canary would make the ramp's error rate a lie. An unknown axis is ignored. |

Two caveats worth knowing:

- Hints are honored **only when your deployment has a routing policy
  configured**. On a deployment with no `routing:` block, the gateway uses a
  capability-only walk over the configured candidate list and your hints —
  including `exclude` — are silently ignored. Ask your platform team which mode
  you are on before relying on `exclude` for anything compliance-shaped.
- The gateway records what became of every hint (applied / ignored / refused) but
  **does not return those notes to you**. A refused `optimize` looks identical to
  an honored one from your side.

---

## 9. Discovering models

```bash
curl -s localhost:8080/v1/models -H 'Authorization: Bearer glw_local_dev_key'
```

```json
{"object":"list","data":[
  {"id":"chat-default","object":"model",
   "capabilities":["streaming","tools","parallel_tool_calls","json_schema","vision","prompt_caching"],
   "max_context":1000000,"max_output_tokens":128000,
   "status":"active","description":"General-purpose chat; balanced cost and quality."}
]}
```

`capabilities` is an **array of capability strings**, in a fixed order. The
current vocabulary is `streaming`, `tools`, `parallel_tool_calls`, `json_mode`,
`json_schema`, `vision`, `audio_input`, `seed`, `prompt_caching`, `logprobs`,
`sampling_params`. (05 §4.3 shows an object of booleans and uses the names
`tool_calling` / `structured_output` / `system_prompt`; the code uses the list
above. Code wins.)

A logical model advertises the **intersection** of its candidates' capabilities
and the **minimum** of their context and output limits. Advertising the union
would be a promise the failover path cannot keep — a request relying on a
union-only capability would break the moment it landed on the candidate lacking
it.

`status` is `active` unless an operator marked otherwise; `sunset_date` appears
when one is set. These are in-band deprecation signals — watch them.

Capabilities are an **open** enumeration: new ones may be added, so treat an
unrecognized capability string as "something exists that I do not use". By
contrast `finish_reason` and the error `code` set are **closed**: adding a value
there would be a breaking change, which is why both sets are small.

---

## 10. Things the spec describes that the code does not do yet

Listed so you do not build against them. Each is a real gap, not a subtlety.

- **No rate-limit or budget response headers.** 05 §10 specifies
  `RateLimit-Limit-Requests`, `RateLimit-Remaining-Tokens`, `Budget-Limit`,
  `Budget-Remaining`, `Budget-Reset`, and others on every response. The gateway
  computes all of them and then never writes them to the response. You cannot
  self-pace against your quota today; you will find out at the 429.
- **`Idempotency-Key` is not read.** 05 §2.4 guarantees that two requests with
  the same key return the same response and cause at most one billable upstream
  call. No header is read and there is no replay path. Do not rely on it for
  exactly-once semantics.
- **`X-Request-Id` is not echoed.** Supplying one has no effect; the gateway
  always generates its own and returns that.
- **`Gateway-Version` does not exist.** There is no dated-revision mechanism.
- **`usage.estimated_cost` is absent on every real generation.** It is populated
  only on a cache hit, where it is an explicit zero representing avoided cost. If
  you need per-request cost, you cannot get it from the response.
- **`frequency_penalty` and `presence_penalty` are silently dropped** on the
  Anthropic and Gemini adapters. They are not mapped to any capability, so you
  get neither the parameter's effect nor a `capability_unsupported` error. This
  one is worth avoiding entirely until it is fixed.
- **The capability selector (`"model": {"select": {...}}`) is parsed but not
  honored.** `requires`, `optimize`, and `min_context` are decoded and never read
  by routing. On a deployment with no routing policy the request is rejected with
  `capability_unsupported`; on one with a policy it routes under the global
  default, ignoring all three fields — including `min_context`, which means a
  128k-context request can land on a smaller model. Use a logical model id.
- **`routing.decision` is always `"static"`**, and `routing.seed_honored` and
  `latency_ms.queueing` are never populated.
- **`stop` must be an array.** 05 §5.1 allows a bare string; the decoder does
  not.
- **`finish_reason: "error"` is never produced.** Failures arrive as an error
  response or a terminal `error` event.
- **Unknown request fields are rejected**, which sits awkwardly with 05 §9.2's
  claim that adding an optional request field is non-breaking. Pin your client to
  the fields this guide lists.

For the operator-side view of these — and for what happens during a provider,
cache, or config outage — see [operator-guide.md](operator-guide.md).
