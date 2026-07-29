# ADR-0001: Canonical request/response model as the internal spine

## Status

**Accepted** — Phase 0.

## Context

The gateway sits between applications and a growing set of LLM providers
(OpenAI, Anthropic, Azure OpenAI, Gemini, Bedrock, self-hosted). Every provider
exposes a different request/response shape: different field names, different
message/role conventions, different tool-calling formats, different streaming
event structures, different ways of expressing the same idea (system prompt,
stop sequences, sampling parameters, multimodal content).

Something in the middle has to decide what the gateway's *own* interface looks
like and what internal representation every pipeline stage — rate limiter,
normalization, cache, routing engine, adapters — operates on. That internal
representation is the contract the entire system is built around. Everything
downstream of ingress reads and writes it; every provider adapter translates to
and from it.

The core tension is **fidelity vs. stability**:

- Maximum *fidelity* means exposing every provider's every feature exactly as
  that provider expresses it — callers get full power, but the gateway's
  interface churns every time any provider changes, and portability is lost.
- Maximum *stability* means a fixed, provider-neutral interface that changes
  slowly — callers get portability and a durable contract, but some
  provider-specific capability is harder to reach.

This is the founding architectural choice. Per the README invariant, **the
canonical form is the spine**: callers depend on it, and providers are
translated to and from it. This ADR commits to that invariant and records why.

## Decision

We define a **provider-neutral canonical request/response model** as the
internal spine of the gateway. Ingress accepts requests, the normalization stage
converts them into the canonical form, and every downstream stage operates
exclusively on the canonical form. Provider adapters are the *only* components
that know a specific vendor's wire format; each adapter translates canonical →
vendor on the way out and vendor → canonical on the way back.

The canonical model is versioned and owned by the gateway. It is designed to
express the *union of common LLM semantics* (messages, roles, tool calls,
sampling parameters, multimodal content, streaming deltas, usage/token
accounting) rather than to mirror any single vendor. Provider-specific features
that do not fit the canonical model are reachable through an explicit,
clearly-marked passthrough/extension channel (see
[ADR-0003](0003-capability-based-provider-abstraction.md)), never by leaking a
vendor's field names into the spine.

## Alternatives Considered

### Alternative A: OpenAI-compatible passthrough (mirror one vendor's API)

Adopt the OpenAI Chat Completions schema as the internal model, since it is the
de-facto industry lingua franca, and translate other providers into it.

- **Pros:** Huge existing ecosystem; most client SDKs already speak it; near-zero
  onboarding for the most common case; no new schema for callers to learn.
- **Cons:** The internal spine becomes a *moving target owned by a competitor*.
  Every OpenAI API change forces a gateway change. Other providers' features
  that have no OpenAI equivalent (e.g. Anthropic's system-prompt handling,
  extended thinking, provider-native tool formats) must be bent awkwardly into
  OpenAI-shaped fields or lost. It structurally privileges one vendor, which is
  the opposite of provider-agnostic — the entire premise of the project.
- **Why rejected:** It couples our most stable, most depended-upon contract to an
  external party's roadmap and biases routing/abstraction toward one vendor. We
  keep OpenAI *compatibility at the ingress edge* (an adapter can accept
  OpenAI-shaped requests) without making OpenAI's schema the spine.

### Alternative B: Lowest-common-denominator model

Define the canonical model as only the intersection of features every provider
supports — the safe subset guaranteed to work everywhere.

- **Pros:** Trivially portable; any request routes to any provider without loss;
  simplest possible adapters; no surprising capability gaps at runtime.
- **Cons:** Throws away most of what makes individual providers valuable. Tool
  calling, structured outputs, multimodal input, and provider-specific controls
  would be excluded because not everyone supports them uniformly. The gateway
  would be strictly *less* capable than talking to a provider directly, giving
  sophisticated callers a reason to bypass it.
- **Why rejected:** Portability at the cost of capability is a bad trade for an
  infrastructure component meant to be on the hot path of serious applications.
  We instead model the *union* of common semantics and degrade predictably when
  a target can't honor a feature (see
  [ADR-0003](0003-capability-based-provider-abstraction.md)).

### Alternative C: Per-provider passthrough (no canonical model)

Skip normalization entirely. Callers speak each provider's native dialect and
the gateway proxies it through, adding only cross-cutting concerns (auth,
rate limiting, observability) around an opaque body.

- **Pros:** Perfect fidelity — nothing is lost in translation; zero modeling
  effort; new providers are trivial to add because we never interpret the body.
- **Cons:** No portability whatsoever — switching providers is a client rewrite,
  which defeats routing, failover, and provider-migration-as-config
  ([ADR-0008](0008-routing-as-configuration.md)). Semantic caching, token-aware
  rate limiting, and cost metering all require *understanding* the request; an
  opaque body makes them impossible or provider-specific. The gateway degrades
  into a dumb proxy.
- **Why rejected:** The gateway's core value propositions — routing, failover,
  caching, token/cost awareness — all depend on understanding requests in a
  common form. An opaque passthrough forfeits the reason the gateway exists.

## Consequences

**Positive:**

- The canonical form is a durable, gateway-owned contract. Callers integrate
  once and gain portability across every provider we support.
- Every cross-cutting concern (rate limiting, caching, routing, cost metering,
  observability) is written *once* against the canonical model rather than N
  times per provider.
- Adding a provider is an adapter-sized task: implement canonical ↔ vendor
  translation, nothing more. The rest of the pipeline is untouched.
- Routing and failover become meaningful, because any two providers are
  interchangeable at the canonical level (subject to capability negotiation).

**Negative / accepted costs:**

- We own a schema and its evolution forever. The canonical model is now a
  first-class product surface with versioning, deprecation, and compatibility
  obligations. Getting it wrong is expensive to walk back because everything
  depends on it.
- Translation is lossy at the edges by construction. Any provider feature that
  doesn't map cleanly to canonical semantics must go through the explicit
  extension channel or be unavailable — and translation bugs are a recurring
  class of defect we now own.
- We are perpetually chasing a moving frontier. Every provider innovation is a
  question of "does this belong in the spine, in the extension channel, or
  nowhere?" — a standing modeling burden and a source of judgment calls.
- There is latency and complexity cost to normalize/denormalize on every
  request, paid even for the common single-provider case.

**Assumption being bet on:** that common LLM semantics are convergent enough that
a union model stays coherent over time. If providers diverge radically (so that
the "common" model becomes mostly extension-channel escapes), the spine loses
value and this decision would need revisiting.

## Links

- Related ADRs: [ADR-0003](0003-capability-based-provider-abstraction.md)
  (how capability differences are negotiated on top of the canonical model);
  [ADR-0008](0008-routing-as-configuration.md) (routing depends on canonical
  interchangeability).
- Design docs: [05-api-specification](../05-api-specification.md),
  [06-provider-abstraction](../06-provider-abstraction.md).
- [README](../../README.md) — canonical form invariant.
