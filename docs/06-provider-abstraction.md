# 06 — Provider Abstraction

> **Status:** Design phase. This document specifies the canonical model, the capability model, and the provider adapter contract — the machinery that makes providers swappable without flattening away their meaningful differences. It is the design that has to be right for the whole thesis to hold: if the abstraction is wrong, everything downstream inherits the wrongness. Where this document proposes a mechanism, the mechanism must trace back to a specific heterogeneity between real providers; an abstraction justified by nothing observable is over-engineering and should be cut.
>
> **Audience:** Engineers implementing the normalization layer and provider adapters, and reviewers judging whether the canonical contract will survive contact with a fifth and sixth provider. This document assumes you have integrated at least two LLM providers directly and felt the places where they disagree. It is written to be recognized by anyone who has written a `if provider == "anthropic"` branch and known it was a mistake.

---

## Table of Contents

1. [Purpose and the Central Tension](#1-purpose-and-the-central-tension)
2. [The Canonical Model](#2-the-canonical-model)
3. [The Capability Model](#3-the-capability-model)
4. [The Provider Adapter Interface](#4-the-provider-adapter-interface)
5. [Concrete Translation Challenges](#5-concrete-translation-challenges)
6. [Logical Models vs. Physical Models](#6-logical-models-vs-physical-models)
7. [Provider Heterogeneity in Failure](#7-provider-heterogeneity-in-failure)
8. [Adding a New Provider](#8-adding-a-new-provider)
9. [Versioning Provider Adapters](#9-versioning-provider-adapters)
10. [Design Tradeoffs and Alternatives](#10-design-tradeoffs-and-alternatives)
11. [Summary](#11-summary)

---

## 1. Purpose and the Central Tension

The gateway's core promise, stated in [01-problem-statement §10](01-problem-statement.md#10-what-solved-looks-like), is that *switching or adding a provider is a configuration change, not a cross-team code migration.* That promise is only keepable if there exists a single internal representation of a request and a response that every provider can be translated to and from — a **canonical model** — and that applications depend on instead of depending on any vendor's SDK. This document designs that representation and the translation layer around it.

The entire difficulty of this design compresses into one sentence, restated from [01 §11](01-problem-statement.md#11-constraints-and-forces) and README challenge [8.1](../README.md):

> **The canonical contract must be stable enough that providers are swappable, yet expressive enough that meaningful provider capabilities are not flattened away.**

This is a genuine tension, not a difficulty of implementation, because the two goals pull in opposite directions and both failure modes are real:

- **The lowest-common-denominator trap.** The naive way to make a canonical model is to take the *intersection* of what all providers support — only the features every provider has, expressed only in ways every provider agrees on. This is useless. The intersection of OpenAI, Anthropic, Gemini, and Bedrock is roughly "send text, get text back." It has no tool calling (they disagree on schema), no structured output (they disagree on mechanism), no multimodality in the general case, and a token-usage story that is the weakest of all of them. An intersection model throws away exactly the capabilities that are the reason anyone is using these models in 2026. A gateway that only forwards the intersection is a very expensive `curl`.

- **The leaky-abstraction trap.** The opposite naive move is to make the canonical model a *union* — expose every provider's every quirk as a first-class field, so nothing is lost. This defeats the abstraction. If the canonical request has an `anthropic_system_blocks` field and a `gemini_safety_settings` field and an `openai_logit_bias` field, then applications that use them are coupled to a provider again, and swapping providers breaks them silently. The union model is provider lock-in wearing a canonical costume. It also grows without bound: every provider change adds a field, and no field is ever safe to remove because someone might depend on it.

Neither extreme works, so the design cannot be a point on the line between them. It has to be a *different shape*. The resolution — developed across Sections 2 and 3 — is a two-part structure:

1. A **canonical model** that standardizes the *semantics* that are genuinely common across providers (there are more of these than the intersection suggests, because providers often express the same concept in different syntax), expressed in a neutral vocabulary owned by the gateway.
2. A **capability model** that makes provider-specific power *reachable but explicit*: a caller can only get a non-portable capability by naming it, and when they name it, the request becomes non-portable *on purpose and visibly*, rather than by accident. Portability is the default; leaving it is a labeled, deliberate act.

The rest of this document is the elaboration of those two ideas and the adapter contract that connects them to real vendor APIs. Everything hangs off the principle that follows.

**The load-bearing principle: vendor specifics live in exactly one place.** All knowledge of any provider's wire format, quirks, error codes, streaming shape, and token accounting lives inside that provider's **adapter** and nowhere else. Nothing upstream of the adapters — not ingress, not the rate limiter, not the cache, not the router, not the caller — may contain a single line that knows which provider is being used. This is the invariant that makes providers swappable; the canonical model and capability model exist to make it *enforceable*. If provider knowledge leaks upward past the adapter boundary, the abstraction has failed, regardless of how clean the model looks.

---

## 2. The Canonical Model

### 2.1 What it is and how it relates to the public contract

The canonical model is the **internal** representation that flows through the pipeline — the "spine" from [03-high-level-architecture](03-high-level-architecture.md). It is produced by the **Normalization** stage from the caller's request and is consumed by the **ProviderAdapter** stage, which translates it to a vendor wire format. On the way back, the adapter translates the vendor response into a canonical response that flows out through Observability and CostMetering to the caller.

It is important to distinguish three things that are easy to conflate:

| Layer | Owned by | Optimized for | Stability | Doc |
| --- | --- | --- | --- | --- |
| **Public API contract** | Gateway product | Caller ergonomics; what applications write against | Versioned, backward-compatible; changes are a product event | [05-api-specification](05-api-specification.md) |
| **Canonical model** | Gateway internals | Pipeline processing; lossless-enough representation of intent | Internal; can evolve faster than the public contract as long as the mapping holds | This document |
| **Vendor wire format** | Each provider | That provider's own goals | Out of our control; changes whenever the vendor ships | Hidden inside adapters (§4) |

The public contract and the canonical model are *close but not identical*, and the gap is deliberate. The public contract is what we promise callers and must keep stable across versions; the canonical model is an implementation detail we can refactor. Keeping them separate means we can, for example, add an internal canonical field to support a new capability without changing the public contract, or restructure the canonical representation for performance without a breaking API change. In practice the public contract is a stable, curated *projection* of the canonical model. See [05](05-api-specification.md) for the exact public surface; this document specifies the internal one.

### 2.2 What the canonical model standardizes

The canonical model standardizes the following concept groups. For each, the design decision is *what to represent neutrally* and *what to push into capabilities* (§3) rather than baking into the core.

#### 2.2.1 Messages and roles

A conversation is an ordered list of messages, each with a **role** and **content**. The canonical roles are a small closed set:

| Canonical role | Meaning | Notes on provider variance |
| --- | --- | --- |
| `system` | Instructions that condition the whole exchange | Providers disagree profoundly on how this is delivered — top-level field, first message, or a dedicated block. Normalized here; see §5.1. |
| `user` | Input from the human/application | Universal. |
| `assistant` | Prior model output, including tool-call requests | Tool-call requests inside assistant turns vary in shape; see §5.2. |
| `tool` | Result of a tool the model asked to call | Providers differ on whether this is a distinct role, a `function` role, or a content block within a user turn; see §5.2. |

Content is **a list of typed parts**, not a bare string, even for the common text-only case (where it is a single text part). This is a deliberate cost paid up front: representing all content as a list of parts is slightly heavier for the 90% text-only case, but it means multimodal inputs (§2.2.5) are not a special case bolted on later — they are just a content list with a non-text part in it. Choosing the general representation from the start is cheaper than migrating a string-based model to a parts-based one after multimodality ships.

```
CanonicalMessage:
  role:     "system" | "user" | "assistant" | "tool"
  content:  [ ContentPart ]        # ordered
  # tool linkage (present only on assistant tool-call turns and tool-result turns)
  tool_calls:    [ ToolCall ]?     # on assistant turns
  tool_call_id:  string?           # on tool-result turns, links to the ToolCall

ContentPart:
  type: "text" | "image_ref" | "audio_ref" | "file_ref" | "tool_result"
  ...   # type-specific fields
```

#### 2.2.2 Generation parameters

The parameters that shape sampling and stopping. The canonical set is the union of *widely-supported* parameters, each with defined semantics and defined behavior when a target provider does not support it (see §3 — this is where capabilities do their work):

| Canonical param | Meaning | Cross-provider reality |
| --- | --- | --- |
| `max_output_tokens` | Upper bound on generated tokens | Universal in concept; the *name* and whether it counts differently varies. Normalized. |
| `temperature` | Sampling randomness | Widely supported but the **range differs** (e.g. `0–2` vs `0–1`); adapters rescale, see §5. |
| `top_p` | Nucleus sampling | Widely supported. |
| `stop_sequences` | Strings that halt generation | Supported by most; count limits differ; capability-gated. |
| `seed` | Determinism hint | Supported by some, ignored by others; a best-effort capability, never a guarantee. |
| `response_format` | Freeform / JSON object / JSON schema | Mechanism differs wildly (§5); this is capability-gated, not core-guaranteed. |
| `stream` | Incremental delivery | Universal in intent, radically different in wire shape; see §5.3 and [10-streaming](10-streaming.md). |

The rule for admitting a parameter to the canonical core: it must have *the same meaning* across providers even if it has a different name or range. `temperature` qualifies (same meaning, different range — rescale in the adapter). A provider's proprietary sampling knob that has no analog elsewhere does **not** qualify; it is reachable only via the capability escape hatch (§3.4), never as a core field.

#### 2.2.3 Tools

Tool (function) calling is standardized as a declaration plus a call/result protocol:

```
CanonicalTool:
  name:        string
  description: string
  parameters:  JSONSchema        # the canonical tool-argument schema

ToolCall:            # emitted by the model, carried on an assistant message
  id:        string              # gateway-stable call id (see §5.2)
  name:      string
  arguments: JSONValue           # parsed; adapters handle string-vs-object variance

ToolChoice:          # how the caller constrains tool use
  mode: "auto" | "none" | "required" | "specific"
  name: string?                  # when mode == "specific"
```

Tools are the single hardest thing to normalize (§5.2) because providers disagree on schema dialect, on how calls are represented in the message stream, on parallel-call support, and on how results are fed back. The canonical model picks one neutral representation and makes every adapter translate to it. Tool *support at all* is a capability; the *style* of tool support is another (§3).

#### 2.2.4 Finish reasons

Every response carries exactly one canonical **finish reason** describing why generation stopped. Normalizing this is critical because downstream logic — retry, failover, truncation detection ([07-cache-design](07-cache-design.md), [11-failover](11-failover.md)) — branches on it, and it must not branch on provider-specific strings. Canonical set:

| Canonical finish reason | Meaning | Downstream consequence |
| --- | --- | --- |
| `stop` | Model finished naturally or hit a stop sequence | Normal; cacheable. |
| `length` | Hit `max_output_tokens` or model max | Truncated output; caller may want to continue; **not** silently treated as complete. |
| `tool_call` | Model is requesting one or more tools | Caller must run tools and continue the exchange. |
| `content_filter` | Provider safety system blocked/curtailed output | Special-cased; see §5.5. Not a transport error. |
| `error` | Generation aborted by a provider-side error mid-generation | Feeds error taxonomy (§7). |

The mapping from every provider's stop vocabulary to this set lives in §5.4.

#### 2.2.5 Multimodal references

Non-text inputs (images, audio, documents) are represented as **references**, not inline blobs, in the canonical model:

```
ContentPart (image_ref):
  type:   "image_ref"
  source: "url" | "inline_base64" | "gateway_blob"
  ref:    string          # URL, base64, or gateway-internal blob handle
  mime:   string
```

The reference indirection matters because providers accept media by different mechanisms — some take a public URL, some require base64 inline, some want an uploaded file handle scoped to their API. The canonical model holds a neutral reference and lets the **adapter** perform whatever fetch/transcode/upload dance the target provider needs (§5.7). Callers never encode a provider's media convention. Multimodal support is heavily capability-gated: most models accept text, fewer accept images, fewer still audio.

#### 2.2.6 Usage and token accounting

Every canonical response carries a usage record:

```
CanonicalUsage:
  input_tokens:          int
  output_tokens:         int
  cached_input_tokens:   int?      # provider-reported prompt cache hits, if any
  reasoning_tokens:      int?      # for models that bill hidden reasoning separately
  billing_basis:         enum      # see below and §5.6
  token_counting_source: "provider_reported" | "gateway_estimated"
```

Token accounting is where the abstraction is most tempted to lie, and it must not. Providers count tokens with different tokenizers, report different fields, bill some tokens the caller never sees (reasoning/thinking tokens), and price cached input tokens differently from fresh ones. The canonical usage record's job is to be **honest about provenance**: it records whether the numbers came from the provider or were estimated by the gateway, and it carries a `billing_basis` that [15-cost-tracking](15-cost-tracking.md) uses to compute cost correctly. It never fabricates a normalized token count that papers over the fact that two providers counted the same prompt differently. See §5.6.

#### 2.2.7 Errors

Every failure — transport, provider, or gateway — is mapped to a **canonical error taxonomy** so that downstream reliability components react to a stable set of categories rather than to provider-specific status codes and bodies. The taxonomy is specified in §7 because it is inseparable from the failure-heterogeneity problem it exists to solve.

### 2.3 What the canonical model deliberately does *not* standardize

Stating the non-goals keeps the model from drifting toward the union trap:

- **It does not standardize provider-proprietary parameters** with no cross-provider analog. Those are reachable only through the capability escape hatch (§3.4) and are marked non-portable.
- **It does not standardize prompt-caching *configuration***, only prompt-caching *reporting* (`cached_input_tokens`). How a provider's prompt cache is invoked is a capability; that it saved tokens is canonical telemetry.
- **It does not attempt a universal safety/moderation model.** Safety behavior is too provider-specific to normalize into a control surface; the canonical model normalizes the *observable outcome* (a `content_filter` finish reason and a canonical `content_filtered` error category) but not the *policy*.
- **It does not normalize latency or quality.** Those are observed and acted on by routing and circuit-breaking (§7), not fields in the model.

The discipline is: **normalize meaning that is genuinely shared; gate everything else behind an explicit capability; expose raw provider power only through a labeled escape hatch.** That three-way split is the whole design.

---

## 3. The Capability Model

### 3.1 The key idea

The capability model is the mechanism that resolves the central tension. Its premise is simple:

> **The gateway does not pretend all providers are the same. Instead, every provider/model pair *declares what it can do*, the gateway reasons over those declarations, and callers get a stable contract plus predictable behavior when a capability is missing — including the option to demand it and have the request routed to something that has it.**

This flips the problem from "find the abstraction that fits all providers" (impossible without flattening) to "represent the differences explicitly and make decisions with them." The differences stop being obstacles to hide and become *data the gateway reasons over*. That is the move that lets the canonical model be expressive without being leaky: the expressiveness lives in the core model, and the "does this target actually support it" question is answered by capabilities at request time, not by amputating the model.

### 3.2 What a capability is

A **capability** is a named, declared property of a (provider, model) pair, with an optional value. Capabilities come in three shapes:

- **Boolean** — supported or not (e.g. `streaming`, `vision`, `json_mode`).
- **Scalar/bounded** — supported with a limit (e.g. `max_context_tokens: 200000`, `max_tool_count: 128`).
- **Enumerated style** — supported in a specific dialect the gateway must adapt to (e.g. `function_calling_style: openai_tools | anthropic_tools | gemini_functions`).

Capabilities are declared per (provider, model) because **capability is a property of the model, not just the provider.** The same provider serves a vision model and a text-only model, a 200k-context model and an 8k one. Declaring at the provider level would be a lie. This is also why the design rejects a *static hard-coded model list* (see §10): capabilities are looked up from a maintained registry keyed by (provider, model), sourced from provider metadata where available and curated where not.

### 3.3 A representative capability matrix

The following matrix is illustrative across representative providers/models to make the model concrete. Values are design-time examples, not a live table (the live table is the capability registry, §3.6). It exists to show the *shape* of the differences the gateway must reason over.

| Capability | OpenAI (GPT-class) | Anthropic (Claude-class) | Azure OpenAI | Gemini | Bedrock (varies by hosted model) | Self-hosted (vLLM/TGI) |
| --- | --- | --- | --- | --- | --- | --- |
| `streaming` | yes | yes | yes | yes | yes (model-dependent) | yes |
| `tools` / function calling | yes | yes | yes | yes | model-dependent | model-dependent |
| `function_calling_style` | `openai_tools` | `anthropic_tools` | `openai_tools` | `gemini_functions` | wrapped per hosted model | often `openai_tools` (OpenAI-compatible) |
| `parallel_tool_calls` | yes | yes | yes | limited | model-dependent | model-dependent |
| `json_mode` (object) | yes | via tool/prefill | yes | yes | model-dependent | model-dependent |
| `json_schema` (strict) | yes | via tool schema | yes | yes (responseSchema) | model-dependent | varies |
| `vision` (image input) | model-dependent | yes | model-dependent | yes | model-dependent | model-dependent |
| `audio_input` | model-dependent | no (text/vision) | model-dependent | yes | model-dependent | rare |
| `system_prompt_style` | `message_role` | `top_level_param` | `message_role` | `system_instruction` | wrapped per model | usually `message_role` |
| `max_context_tokens` | e.g. 128k | e.g. 200k | mirrors OpenAI | e.g. 1M+ | model-dependent | config-dependent |
| `max_output_tokens` cap | model-dependent | model-dependent | model-dependent | model-dependent | model-dependent | config-dependent |
| `stop_sequences` count | limited | limited | limited | limited | config-dependent | config-dependent |
| `seed` (determinism) | best-effort | no | best-effort | no | model-dependent | often yes |
| `reasoning_tokens` billed | some models | some models | some models | some models | model-dependent | no |
| `prompt_caching` | yes (some) | yes (explicit) | yes (some) | yes (implicit/explicit) | model-dependent | no |
| `logprobs` | yes | no | yes | limited | model-dependent | often yes |

The point of the matrix is not the specific cells — those change monthly and live in the registry — but the **shape of the disagreement**: no two columns are identical, several rows are "model-dependent" even within one provider, and the `*_style` rows show that "supported" is not binary but has a dialect the adapter must translate. Any abstraction that ignores this table is one of the two traps in §1.

### 3.4 How callers interact with capabilities

There are three ways a caller relates to a capability, in increasing order of coupling:

1. **Implicitly (the default, fully portable).** The caller sends a canonical request that uses only widely-supported features. The gateway routes to any capable target. The caller never mentions capabilities. This is the 90% path and it stays provider-agnostic.

2. **By requirement (portable, capability-negotiated).** The caller *declares a requirement* — "I need vision" or "I need strict JSON schema output" or "I need ≥200k context" — as capability constraints attached to the request. The caller still does not name a provider. The router ([08-routing-engine](08-routing-engine.md)) treats these as hard filters over the candidate set. This is how a caller reaches non-trivial capability while staying portable: they describe *what they need*, not *who provides it*.

3. **By escape hatch (explicitly non-portable, labeled).** The caller passes a `provider_extensions` block — raw, provider-specific parameters that the gateway forwards verbatim to a named provider. This is the pressure-release valve that prevents the leaky-union trap: instead of promoting every provider quirk to a canonical field, the gateway offers *one clearly-marked door* to provider-specific power. Using it is a deliberate, visible act: the request is now pinned to a provider, the gateway records it as non-portable in telemetry, and routing/failover to a different provider is disabled for that request (because the extension has no meaning elsewhere). The coupling is real but it is *opt-in, local, and observable* — the opposite of a quirk that leaked into the core model and coupled everyone silently.

```
CanonicalRequest (capability-relevant fields):
  ...
  required_capabilities:  [ CapabilityConstraint ]?   # form 2: portable requirements
  provider_extensions:    { provider: string, raw: JSONValue }?   # form 3: escape hatch

CapabilityConstraint:
  name:  string                    # e.g. "vision", "json_schema", "max_context_tokens"
  op:    "present" | "gte" | "eq"  # comparison for scalar caps
  value: JSONValue?
```

### 3.5 Capability negotiation and unsupported capabilities

When a request needs a capability, three responses are possible. Choosing which is a policy, and the design's contribution is to make the choice *explicit and per-capability* rather than an accident of whichever adapter happened to be called.

| Strategy | What happens | When it is correct | Where decided |
| --- | --- | --- | --- |
| **Route to a capable target** | The router filters candidates to those declaring the capability and picks among them | The capability is a hard requirement and *some* provider has it — the preferred outcome | [08-routing-engine](08-routing-engine.md), using capability declarations as filters |
| **Degrade predictably** | The gateway substitutes a defined fallback behavior (e.g. JSON-schema request → JSON-object mode → prompt-instructed JSON) | The capability has a graceful, well-defined lesser form and the caller opted into degradation | Adapter + policy; degradation rules are declared, never ad hoc |
| **Reject** | The request fails fast with a canonical `capability_unsupported` error naming the missing capability | The capability is a hard requirement no candidate satisfies, and degradation would silently return a worse answer | Normalization/routing, before any provider call |

The governing rule, inherited from the correctness-vs-cost-savings constraint in [01 §11](01-problem-statement.md#11-constraints-and-forces): **a capability gap is never resolved by silently returning a worse result.** Degradation is only permitted when it is a *declared, predictable* lesser form and the caller has accepted it (globally or per-request). Otherwise the gateway routes to something capable, or it rejects with a precise error. The one thing it must never do is accept a `json_schema` request, send it to a model without structured output, and return best-effort JSON as if the guarantee held. That is the leaky trap inverted into a correctness bug.

**Predictable degradation must be defined per capability.** A degradation ladder is part of the design, not left to each adapter's discretion. Example ladders:

- `json_schema` → `json_mode` (object, unenforced schema) → `prompt_instructed_json` (schema described in the system prompt) → reject. The caller's degradation policy says how far down the ladder is acceptable.
- `parallel_tool_calls` → serialized single tool calls (the gateway issues them one at a time across turns) → reject.
- `stop_sequences` beyond a provider's count limit → truncate to the supported count and record a warning → reject if the caller marked stops as strict.

### 3.6 The capability registry

Capabilities are held in a **registry** keyed by (provider, model), maintained by the platform team and, where providers publish machine-readable capability/model metadata, synced from it. The registry is the single source of truth the router and normalization read; adapters *declare* their own capabilities into it (§4) so that the declaration lives next to the translation code that must honor it. Keeping declaration and translation in the same adapter prevents the classic drift where a capability table says "supported" but the code that would translate it was never written.

---

## 4. The Provider Adapter Interface

### 4.1 The contract

An **adapter** is the sole component that knows a given provider. Every adapter implements the same interface, and that interface is the entire seam between the provider-agnostic gateway and the provider-specific world. The interface is small on purpose: a small interface is what makes §8 (adding a provider) low-effort and what makes it possible to reason about whether an adapter is correct.

| Method | Direction | Responsibility | Must not |
| --- | --- | --- | --- |
| `declare_capabilities() -> [Capability]` | — | Report, per model it serves, the capabilities in §3 into the registry | Overstate support; a declared capability is a promise the translate methods keep |
| `translate_request(CanonicalRequest) -> VendorRequest` | out | Map canonical → this provider's wire format: roles, system prompt, params (rescaled), tools (dialect), media (fetch/transcode/upload) | Leak vendor concepts back into the canonical object |
| `translate_response(VendorResponse) -> CanonicalResponse` | in | Map vendor → canonical: content, finish reason, **usage**, tool calls | Fabricate fields the vendor did not provide; guess silently |
| `translate_stream(VendorStream) -> CanonicalStream` | in | Map the vendor's streaming event sequence → the canonical event sequence ([10-streaming](10-streaming.md)) | Buffer the whole stream to fake incrementality; drop cancellation |
| `classify_error(VendorError \| Signal) -> CanonicalError` | in | Map any failure — HTTP status, error body, timeout, malformed stream, silent truncation — into the canonical error taxonomy (§7) | Collapse distinct failures into one bucket; misclassify retryable vs terminal |
| `report_usage(VendorResponse) -> CanonicalUsage` | in | Extract token counts and the **billing basis** for [15-cost-tracking](15-cost-tracking.md); estimate only when the provider omits them, and mark the estimate as such | Present an estimate as provider-reported |

Some implementations fold `report_usage` into `translate_response`; it is listed separately because it is a distinct responsibility with distinct correctness stakes (cost), and because streaming responses report usage on a different schedule than the content (§5.6).

### 4.2 The invariant, restated as an interface property

The interface encodes the §1 principle mechanically: **the canonical types on the left of every signature contain no provider-specific field, and the vendor types on the right never escape the adapter.** If a reviewer finds a provider name or a vendor field name anywhere outside an adapter, that is a defect regardless of behavior, because it is a future migration break waiting to happen. The adapter interface is not just a convenience; it is the enforcement boundary for the swappability promise.

### 4.3 Adapters own reliability translation, not reliability policy

A subtlety worth stating: adapters translate *what a failure means*, but they do not decide *what to do about it*. `classify_error` turns a `429 + Retry-After: 30` into a canonical `rate_limited{retry_after: 30}` — but whether to retry, fail over, or trip the breaker is decided by the shared reliability layer ([11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md)) reading the canonical classification. This split is deliberate: policy is a cross-cutting concern that must be uniform across providers (that is the whole point of the gateway per [01](01-problem-statement.md)), so it cannot live in per-provider adapters. Adapters supply *classified facts*; the reliability layer supplies *uniform policy*. Keeping these apart is what stops each adapter from re-inventing retry logic — the exact duplication [01 §4.1](01-problem-statement.md#41-retries) warns about.

---

## 5. Concrete Translation Challenges

This section walks the real heterogeneities the adapters must absorb. Each is a place where a naive gateway leaks or breaks. The mapping tables are the substance of the design.

### 5.1 System-prompt handling

The single most common early break, because providers structurally disagree on what a system prompt *is*:

| Provider | System-prompt mechanism | Adapter translation from canonical `system` message |
| --- | --- | --- |
| OpenAI / Azure OpenAI | A message with `role: "system"` (or `developer`) at the front of the messages array | Emit the canonical `system` content as the first message with the provider's system role |
| Anthropic | A **top-level `system` parameter**, separate from the messages array; messages may not contain a system role | Lift the canonical `system` message *out* of the message list into the top-level field |
| Gemini | A dedicated `system_instruction` object, separate from `contents` | Map canonical `system` into `system_instruction` |
| Bedrock (varies by hosted model) | Depends on the wrapped model — sometimes a system field, sometimes a prefix convention | Adapter branches per hosted model family |
| Self-hosted (OpenAI-compatible) | Usually system-role message; sometimes a chat template expecting a specific slot | Emit system-role message; respect the deployment's chat template |

Edge cases the adapter must handle: **multiple** system messages (some providers allow one system field only — the adapter concatenates), and a system message that appears *mid-conversation* (illegal for top-level-param providers — the adapter merges it into the top-level system or the adjacent turn per a declared rule). The canonical model permits a single `system` message at the head; normalization enforces that shape so adapters have a predictable input.

### 5.2 Tool / function calling

The deepest heterogeneity. Providers disagree on four independent axes:

**(a) Schema dialect.** Tool parameter schemas are JSON-Schema-ish but not identical (supported keywords, strict-mode semantics, nullable handling). The canonical `parameters` field is a defined JSON Schema subset; each adapter down-converts to its provider's accepted dialect and rejects (at declare-time, via capability limits) schemas that use unsupported keywords.

**(b) How a tool *call* appears in the response.**

| Provider | Tool call representation | Canonical mapping |
| --- | --- | --- |
| OpenAI / Azure | `tool_calls` array on the assistant message; arguments as a **JSON string** | Parse arguments string → `ToolCall.arguments` (JSONValue); preserve id |
| Anthropic | `tool_use` **content block** within the assistant message; arguments as a **JSON object** | Extract tool_use blocks → `ToolCall[]`; arguments already object |
| Gemini | `functionCall` part with `args` object | Map `functionCall` parts → `ToolCall[]` |
| Bedrock | Per wrapped model; often mirrors the underlying provider | Branch per model family |

Note the string-vs-object arguments disagreement and the array-vs-content-block disagreement. The canonical `ToolCall.arguments` is always a parsed JSON value; adapters absorb the representation difference so callers see one shape.

**(c) Call IDs.** Providers differ on whether tool calls carry a stable id and what it looks like. The gateway assigns a **gateway-stable `ToolCall.id`** and maintains the mapping to the provider's id (if any) inside the adapter, so that when the caller returns a `tool` result referencing the canonical id, the adapter can re-attach the provider's expected identifier. This is essential for multi-turn tool loops to survive a provider that uses a different id scheme.

**(d) Feeding results back.** Where the tool *result* goes differs: a distinct `tool` role message (OpenAI), a `tool_result` content block in a user turn (Anthropic), a `functionResponse` part (Gemini). The canonical `tool` message is translated to each of these by the adapter.

**(e) Parallel calls.** Some providers emit multiple tool calls per turn; some do not. `parallel_tool_calls` is a capability; when absent, the degradation ladder (§3.5) serializes.

### 5.3 Streaming event shapes

Streaming intent is universal; wire shape is not. See [10-streaming](10-streaming.md) for the full streaming design; here is the translation surface:

| Provider | Stream transport & event model | Canonical stream events |
| --- | --- | --- |
| OpenAI / Azure | SSE; `chat.completion.chunk` deltas; token usage in a final chunk (opt-in) | `content_delta`, then `usage`, then `done{finish_reason}` |
| Anthropic | SSE with **typed events** (`message_start`, `content_block_start/delta/stop`, `message_delta`, `message_stop`); usage arrives incrementally | Map typed events → canonical `content_delta` / `tool_call_delta` / `usage` / `done` |
| Gemini | Streamed `GenerateContentResponse` chunks | Map candidate deltas → canonical events |
| Bedrock | Event stream (binary framing) per wrapped model | Decode frames, then map per model family |
| Self-hosted | Usually OpenAI-compatible SSE | Map as OpenAI |

The canonical stream is a single event vocabulary — `content_delta`, `tool_call_delta`, `usage`, `error`, `done{finish_reason}` — that every adapter produces regardless of the provider's framing. Two hard requirements the adapter must honor and never fake: **cancellation** (closing the canonical stream must propagate to the provider connection so tokens stop being billed — the leak in [01 Scenario D](01-problem-statement.md#scenario-d--the-streaming-cancellation-leak)) and **mid-stream failure** (a stream that dies after partial content becomes a canonical `error` event with the partial content preserved and a truthful finish state — never silently presented as a complete `stop`).

### 5.4 Finish-reason normalization

Every provider's stop vocabulary collapses to the canonical set from §2.2.4:

| Provider stop value | Canonical finish reason |
| --- | --- |
| OpenAI `stop` / Anthropic `end_turn` / Gemini `STOP` | `stop` |
| OpenAI `length` / Anthropic `max_tokens` / Gemini `MAX_TOKENS` | `length` |
| OpenAI `tool_calls` / Anthropic `tool_use` / Gemini `TOOL_CALL`(functionCall present) | `tool_call` |
| OpenAI `content_filter` / Anthropic `stop_reason: refusal` / Gemini `SAFETY` or `RECITATION` | `content_filter` |
| stop-sequence-triggered (provider-specific flag) | `stop` (with the matched sequence recorded) | 
| provider error mid-generation | `error` |

The stakes: [11-failover](11-failover.md) and truncation detection treat `length` and `content_filter` very differently from `stop`, and if an adapter maps everything to `stop`, downstream logic goes blind to truncation and filtering. Normalizing finish reason correctly is a reliability requirement, not a cosmetic one.

### 5.5 Safety / content-filter responses

Providers surface safety intervention in incompatible ways: an HTTP error before generation, a special finish reason after partial generation, an empty completion with a safety flag, or a scored `safety_ratings` object. The adapter normalizes to two canonical surfaces:

- **Pre-generation block** → canonical error `content_filtered` (error taxonomy §7), distinct from a transport error, so it is **not** retried or failed over (retrying a safety block just burns another provider's quota for the same block).
- **Mid/post-generation curtailment** → canonical finish reason `content_filter` on an otherwise-valid response, with any provider safety metadata preserved in a neutral `safety` annotation for observability but **not** promoted to a control field.

The design choice (§2.3): normalize the *observable outcome* of safety systems, never attempt to normalize their *policy*. A universal safety-control abstraction would be a leaky fiction because the underlying systems are genuinely different and not under our control.

### 5.6 Token counting and cost implications

This is where inaccuracy turns directly into wrong money, so the adapter's honesty obligation is strictest. The heterogeneities:

| Dimension | Cross-provider reality | Adapter obligation |
| --- | --- | --- |
| Tokenizer | Different providers tokenize the same string to different counts | Report the **provider's** count when given; never re-tokenize and pretend it matches |
| Reasoning/thinking tokens | Some models bill hidden reasoning tokens the caller never sees in content | Capture `reasoning_tokens` separately so cost is right and callers understand the gap |
| Cached input tokens | Prompt-cache hits are billed at a different (lower) rate | Capture `cached_input_tokens` so [15-cost-tracking](15-cost-tracking.md) applies the right price |
| Streaming usage timing | Usage may arrive in a final event, incrementally, or require an opt-in flag | Ensure the flag is set at translate time; emit canonical `usage` when it arrives, not before |
| Missing usage | Some providers/paths omit usage entirely | Estimate with a documented tokenizer, and set `token_counting_source = gateway_estimated` so cost is flagged as approximate |
| Billing basis | Per-token, per-character (some Gemini modes historically), or per-request tiers | Record `billing_basis` so cost computation uses the right formula |

The canonical `CanonicalUsage` (§2.2.6) exists precisely so these differences are *represented, not erased*. [15-cost-tracking](15-cost-tracking.md) consumes this record; its correctness depends entirely on adapters filling it honestly. An adapter that normalizes two providers' token counts into a single "canonical token count" for tidiness would corrupt every cost report downstream — so the model deliberately does not offer that field.

### 5.7 Multimodal input handling

The canonical `image_ref` / `audio_ref` / `file_ref` (§2.2.5) is a neutral reference; the adapter performs the provider-specific delivery:

| Provider media convention | Adapter action from a canonical `image_ref` |
| --- | --- |
| Accepts a public URL | Pass the URL through (or, per policy, fetch-and-inline if the URL is not provider-reachable) |
| Requires base64 inline | Fetch the referenced bytes, base64-encode, inline into the request |
| Requires an uploaded file handle | Upload to the provider's files API, cache the returned handle, reference it |
| Enforces a size/format/count limit | Validate against the declared capability; transcode/resize per policy or reject via `capability_unsupported` |

The caller sends one neutral reference; the adapter absorbs fetch, transcode, upload, and size-limit logic. This keeps provider media quirks — a frequent source of `if provider ==` branches — entirely inside the adapter.

---

## 6. Logical Models vs. Physical Models

### 6.1 The decoupling

Callers must not name a physical (provider, model) pair, because the moment they do, provider choice is diffused back into application code and [01 Scenario E](01-problem-statement.md#scenario-e--the-migration-that-took-two-quarters) — the two-quarter migration — is back. So the gateway interposes a level of indirection:

- A **logical model** is a caller-facing, stable name or alias — for example `chat-default`, `chat-fast`, `chat-frontier`, `summarize-cheap` — or, equivalently, a *capability request* ("cheapest model with vision and ≥128k context"). It expresses intent and requirements, not a vendor.
- A **physical model** is a concrete (provider, model, region, deployment) that actually serves the request, selected by the router.

```
LogicalModel:
  alias:                 string           # "chat-default"
  required_capabilities: [ CapabilityConstraint ]
  routing_policy_ref:    string           # cost / latency / residency policy, see 08
  candidates:            [ PhysicalTarget ]   # ordered/weighted pool the router draws from

PhysicalTarget:
  provider: string
  model:    string
  region:   string?
  weight:   int?
```

The caller says `model: "chat-default"`; the router ([08-routing-engine](08-routing-engine.md)) resolves it to a physical target using the logical model's policy, the live capability registry, and current health/cost/latency signals.

### 6.2 What the decoupling buys

- **Migration without caller changes.** Repointing `chat-default` from one physical target to another is a configuration edit, validated with shadow traffic. No application redeploys. This is the mechanism behind the [01 §10](01-problem-statement.md#10-what-solved-looks-like) promise and the direct fix for Scenario E.
- **Routing freedom.** The router can spread `chat-default` across providers for cost or availability, or pin it for residency, all without the caller knowing.
- **Capability-driven selection.** A logical model can be *defined by capabilities* rather than a fixed pool, so as new models appear that satisfy the constraints, they become eligible without touching callers.
- **Blast-radius control.** A misbehaving physical target is drained from a logical model's candidate pool by config; callers are unaffected.

The escape hatch (§3.4) is the deliberate exception: a request using `provider_extensions` pins to a physical provider and forgoes this decoupling. That is the cost of reaching raw provider power, and it is paid visibly by the one request that opts in — not silently by everyone.

---

## 7. Provider Heterogeneity in Failure

This is README challenge [8.9](../README.md) and the hardest part of the abstraction after tools, because **providers do not merely fail with different error codes — they fail in different *categories*, some of which do not look like failures at all.** If adapters classify these wrong, the shared reliability layer ([11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md)) reacts wrong: masking a real outage, or failing over on a non-problem and burning a second provider's quota.

### 7.1 The canonical error taxonomy

Every failure is classified by the adapter's `classify_error` into this taxonomy. The taxonomy is chosen so that each category maps to a *distinct correct reaction*:

| Canonical category | Meaning | Retryable? | Failover? | Trips breaker? |
| --- | --- | --- | --- | --- |
| `invalid_request` | Malformed/invalid input (4xx, bad schema) | No | No | No |
| `authentication` | Bad/expired credential for this provider | No | Maybe (to a provider with valid creds) | Provider-level, not model |
| `rate_limited` | Quota/throughput exceeded; carries `retry_after` | Yes (after delay) | Yes (to a provider with headroom) | Contributes, weighted |
| `capacity` / `overloaded` | Provider-side saturation (503/overloaded) | Yes (backoff) | Yes | Yes |
| `timeout` | No response within the timeout tier | Maybe (idempotency-aware) | Yes | Yes |
| `upstream_5xx` | Provider internal error | Yes (bounded) | Yes | Yes |
| `content_filtered` | Safety system blocked the request/response | No | No (same block elsewhere) | No |
| `context_length` | Input exceeds the model's context window | No | Maybe (to a larger-context model) | No |
| `capability_unsupported` | Target cannot satisfy a required capability | No | Yes (to a capable target) | No |
| `truncated` | Response ended incomplete unexpectedly (see 7.2) | Situational | Situational | Contributes (quality) |
| `degraded_quality` | Provider responding but measurably worse (see 7.2) | No | Situational | Contributes (quality) |
| `stream_broken` | Stream died mid-flight after partial content | No (cannot transparently retry) | Situational | Yes |

### 7.2 The failures that do not look like failures

The categories above the line are conventional. These below it are the reason 8.9 is hard, because a naive adapter never emits them:

- **Silent truncation.** A `200 OK` with a completion that stops early — either a `length` finish the caller did not expect, or content that is semantically incomplete with a `stop` finish. The adapter uses the normalized finish reason (§5.4) plus, where available, output-token-vs-`max_output_tokens` comparison to raise `truncated` rather than passing off a cut-off answer as success. Without this, [01 Scenario F](01-problem-statement.md#scenario-f--the-silent-quality-degradation) — the silent degradation nobody noticed for days — recurs.

- **Elevated latency without errors.** The provider returns correct `200`s but at p99 latencies far above baseline. This is not an error the adapter can see in a single response; it is a *statistical* signal. The adapter timestamps and reports per-call latency into observability ([13-observability](13-observability.md)); the circuit breaker ([12-circuit-breaker](12-circuit-breaker.md)) is what detects the distribution shift and trips on latency, not just on error rate. The design point: **latency degradation is a first-class failure mode, detected in aggregate, not a per-response classification.** The adapter's job is to emit truthful timing; the breaker's job is to notice.

- **Degraded quality without truncation.** A provider silently serving a worse variant or a throttled path. Genuinely undetectable per-request; surfaced only by aggregate quality/canary signals fed to routing. The adapter contributes the raw signal (which physical target served the request, with what latency and usage); the detection is centralized because, per [01 Scenario F](01-problem-statement.md#scenario-f--the-silent-quality-degradation), only the aggregate view can see it.

- **Regional / partial outages.** A provider healthy in one region and down in another. Classified as `capacity`/`upstream_5xx` *scoped to (provider, region)*, so the breaker and router isolate the bad region without condemning the whole provider. This requires the physical-target model (§6) to carry region, so health is tracked at the right granularity.

### 7.3 Why classification, not policy, lives in the adapter

Restating §4.3 because it is the crux of 8.9: the adapter turns a heterogeneous failure into a *canonical category with the metadata the reaction needs* (`retry_after`, region, partial content, finish reason). It does **not** decide the reaction. The reaction — retry with backoff, fail over to the next candidate, trip the breaker, reject — is uniform policy owned by [11-failover](11-failover.md) and [12-circuit-breaker](12-circuit-breaker.md), reading the canonical category. This is the only way the organization gets *one* correct reliability policy instead of the N incompatible ones [01 §3](01-problem-statement.md#3-how-the-problem-emerges-a-timeline) describes: the per-provider knowledge (what does a 429 body look like here, does this provider signal overload as 503 or 529) stays in the adapter, and the cross-cutting decision stays central. Misplace this boundary and you either re-duplicate policy per provider or leak provider codes into the policy layer.

---

## 8. Adding a New Provider

The test of the whole design is whether onboarding provider N+1 is bounded, mechanical work. It is low-effort **by construction**: the small adapter interface (§4) is the entire surface area, and everything else in the pipeline is already provider-agnostic and requires no change.

**The checklist:**

1. **Implement the six adapter methods** (§4) for the new provider. This is the only code written.
2. **Declare capabilities** (§3) for each model the provider serves, into the registry — honestly, since declarations are promises the translate methods must keep.
3. **Author the mapping tables** for this provider across the §5 challenges: system prompt, tool dialect, streaming events, finish reasons, safety surfaces, usage/billing basis, media delivery.
4. **Author `classify_error`** mappings into the §7 taxonomy, including the silent-failure signals (finish-reason and token-based truncation detection, latency emission).
5. **Wire cost basis** into [15-cost-tracking](15-cost-tracking.md): price table per model, billing basis, cached/reasoning-token handling.
6. **Add physical targets** to the relevant logical models (§6) or leave the provider available for explicit selection; set weights to `0` initially for shadow-only.
7. **Validate with the conformance suite** (below), then shadow real traffic, then ramp weight.

**The provider conformance test suite** is the mechanism that keeps onboarding safe. It is a fixed battery of canonical requests exercising every capability and every §5 translation, run against the new adapter, asserting that: portable requests produce equivalent canonical responses to existing providers; declared capabilities actually work; undeclared ones are correctly rejected/degraded; every failure injection maps to the right §7 category; usage is reported with correct provenance. An adapter that passes conformance is *by definition* swappable, because conformance is exactly the set of promises the canonical contract makes. New providers do not get to define new behavior; they get to satisfy the existing contract.

**What makes it low-effort by design:** the pipeline stages (ingress, rate limiter, cache, router, observability, cost metering) never change when a provider is added, because none of them know about providers — they operate on the canonical model. The reliability policy does not change, because it operates on the canonical error taxonomy. The caller-facing contract does not change, because logical models decouple it. Onboarding cost is therefore *bounded to one adapter plus its mapping tables and price list*, which is the payoff the entire abstraction was built to produce and the direct answer to [01 Scenario E](01-problem-statement.md#scenario-e--the-migration-that-took-two-quarters).

---

## 9. Versioning Provider Adapters

Providers change their APIs on their own schedule — new fields, changed defaults, deprecated endpoints, new model families, altered error bodies, revised streaming events. The abstraction's job is to **absorb that change so the canonical contract stays stable.** The mechanisms:

- **Adapters are versioned independently of the canonical contract.** An adapter is `provider@apiVersion`. A provider's breaking API change produces a new adapter version, not a change to the canonical model. Because callers and the pipeline depend only on the canonical contract, a provider's wire-format churn is invisible above the adapter — which is the entire point of putting the seam there.

- **Pin provider API versions explicitly.** Adapters call providers at a pinned API version rather than "latest," so a provider silently changing behavior does not silently change the gateway's. Upgrading the pin is a deliberate, tested step.

- **Capability declarations are versioned with the adapter.** When a provider adds a capability (say, a model gains vision), the new adapter version declares it; the registry updates; the router can start using it — with no caller change and no canonical-model change.

- **Roll adapter versions like any risky change.** A new adapter version ships behind shadow traffic and the conformance suite (§8), then ramps by weight (§6). If it regresses, weight goes to zero; callers never saw it. This reuses the same logical/physical machinery that makes provider migration safe.

- **The canonical contract versions on its own, rare, cadence.** When the *canonical* model must change (a genuinely new cross-provider concept, not a provider quirk), that is a deliberate contract event coordinated with callers per [05-api-specification](05-api-specification.md)'s versioning rules — decoupled from the constant background churn of provider APIs. The two clocks are separate: provider APIs tick often and are absorbed; the canonical contract ticks rarely and is a product decision.

The division of labor: **provider API instability is an adapter-internal concern; canonical-contract stability is a promise to callers. The adapter version boundary is what keeps the first from becoming the second.**

---

## 10. Design Tradeoffs and Alternatives

The decisions here are recorded in [decisions/](decisions/); this section states the live tradeoffs and what each choice gives up.

### 10.1 Neutral canonical model vs. OpenAI-compatible passthrough

The most consequential fork. A tempting shortcut is to adopt **OpenAI's request/response schema as the canonical contract** — because many providers already offer OpenAI-compatible endpoints, this appears to make adapters trivial and onboarding free.

- **What passthrough gives:** minimal adapter work for OpenAI-shaped providers; instant familiarity for callers; a large existing ecosystem.
- **What passthrough gives up:** it re-introduces the leaky trap with a vendor's name on it. The "canonical" model is now one provider's model, so every place OpenAI's schema is awkward for another provider (Anthropic's top-level system, Gemini's `system_instruction` and `contents`, tool-result shapes, safety objects) becomes an impedance mismatch the adapter must fake — and OpenAI's *future* schema changes now ripple into the canonical contract, coupling every caller to one vendor's roadmap. It also biases routing and capability thinking toward OpenAI's feature set, quietly disadvantaging providers whose strengths OpenAI's schema cannot express.
- **The decision:** a **neutral** canonical model owned by the gateway. It costs more adapter work per provider (every adapter translates, none is "free"), and it is less immediately familiar. We accept that cost because the neutral model is the only one that keeps *no provider privileged*, which is the precondition for genuine swappability. A compatibility *façade* (an OpenAI-shaped public endpoint that normalizes into the neutral model) can be offered for ergonomics without making OpenAI's schema the internal spine — the façade is a projection, not the core.

### 10.2 Capability-based negotiation vs. static model lists

- **Static lists give:** simplicity — a hard-coded table of "these models support tools," easy to read, no registry to maintain.
- **Static lists give up:** correctness the moment reality moves. Capability is per-(provider, model) and changes monthly; a static list is wrong shortly after it is written, and its wrongness is silent — it says a model supports something it no longer does, or omits a new capability, and either routing breaks or opportunities are missed. It also cannot express *scalar* capabilities (context size, tool-count limits) or *style* capabilities (function-calling dialect), which are exactly the ones §5 shows matter.
- **The decision:** a **declared, per-model capability registry** (§3.6) that adapters populate and the router reads. It costs a registry to maintain and sync, and it adds a lookup on the request path. We accept both because the alternative is an abstraction that is confidently wrong about what its providers can do — and a gateway that misrepresents capabilities is worse than no gateway, since it fails silently at the exact moment (a capability gap) where correctness matters most (§3.5).

### 10.3 Escape hatch vs. purity

- **Pure (no escape hatch) gives:** total portability — every request is provider-agnostic, no exceptions.
- **Pure gives up:** the ability to ever use a provider's cutting-edge, not-yet-standardized feature, which pushes power users to bypass the gateway entirely — the one outcome [01 §10](01-problem-statement.md#10-what-solved-looks-like) forbids ("cheap enough that no one wants to route around it").
- **The decision:** provide **one labeled escape hatch** (§3.4). We give up the tidiness of universal portability in exchange for keeping power users inside the gateway, where their traffic is still metered, observed, and governed — accepting per-request, opt-in, visible coupling as strictly better than either flattening the feature away or driving the caller out of the gateway. The escape hatch is a pressure valve that protects the abstraction by admitting its limits explicitly rather than pretending they do not exist.

### 10.4 Predictable degradation vs. strict rejection as the default

- **Always-degrade gives:** maximum availability — a request almost always gets *an* answer.
- **Always-degrade gives up:** correctness, silently, which violates the [01 §11](01-problem-statement.md#11-constraints-and-forces) correctness floor.
- **The decision:** **reject by default, degrade only on declared ladders the caller opted into** (§3.5). We give up some availability at the capability edge in exchange for never silently returning a worse-than-requested result. When cost/availability and correctness conflict, correctness wins — and the design encodes that by making degradation opt-in and bounded, not the default.

---

## 11. Summary

> The provider abstraction resolves the central tension — a canonical model that is neither lowest-common-denominator nor leaky — with a three-part structure: a **neutral canonical model** that standardizes only the semantics genuinely shared across providers (messages, roles, generation params, tools, multimodal references, finish reasons, honest usage, and a canonical error taxonomy); a **capability model** in which every (provider, model) declares what it can do, so the gateway routes to a capable target, degrades on a declared ladder, or rejects — but never silently returns a worse result; and a **labeled escape hatch** that makes provider-specific power reachable as an explicit, per-request, non-portable opt-in rather than a quirk leaked into the core. All provider knowledge is confined to **adapters** implementing one small interface — translate request, response, and stream; classify errors into the canonical taxonomy; report usage with truthful provenance; declare capabilities — so nothing upstream ever knows which provider serves a request. **Logical models** decouple caller-facing intent from the physical (provider, model, region) that serves it, making migration a config change validated with shadow traffic. Providers **fail heterogeneously** — including in ways that do not look like failures (silent truncation, latency without errors, regional outages) — and adapters classify these into the shared taxonomy so the central reliability layer reacts uniformly and correctly. Adding a provider is bounded to one conformance-tested adapter plus its mapping tables and price list; the rest of the pipeline never changes. That boundedness is the abstraction paying for itself, and it is the concrete form of the gateway's core promise: providers are swappable, and no vendor's wire format ever leaks upward.

---

*Next: [08-routing-engine](08-routing-engine.md) specifies how the router resolves logical models to physical targets using the capability declarations and health signals defined here; [10-streaming](10-streaming.md) details the canonical stream this document's adapters produce; [11-failover](11-failover.md) and [12-circuit-breaker](12-circuit-breaker.md) consume the error taxonomy of §7; and [15-cost-tracking](15-cost-tracking.md) consumes the usage record of §2.2.6. Decisions referenced here are recorded in [decisions/](decisions/). See also the [README](../README.md).*
