# 03 — High-Level Architecture

> **Status:** Design phase. This is the architectural map. It fixes the shape of the system — the components, their boundaries, how a request moves through them, and how the whole thing behaves when parts of it fail — at a level of detail sufficient to reason about tradeoffs but deliberately short of implementation. It is the layer between the *why* ([01-problem-statement](01-problem-statement.md)) and the *what/how in detail* ([04-system-design](04-system-design.md)). If a component design document proposes a structure that contradicts the boundaries drawn here, one of the two documents is wrong and the disagreement must be resolved before code is written.
>
> **Audience:** Engineers who will implement the gateway and the reviewers who will approve its design. This document assumes you have read [02-product-requirements](02-product-requirements.md), or are willing to, and that you have operated stateful infrastructure on a critical path. It is written to be argued with: every principle names the tradeoff it accepts, so that a reader who disagrees knows exactly which cost they are proposing to pay instead.

---

## Table of Contents

1. [Purpose and Scope](#1-purpose-and-scope)
2. [Architectural Principles](#2-architectural-principles)
3. [Component Map](#3-component-map)
4. [Control Plane vs. Data Plane](#4-control-plane-vs-data-plane)
5. [Request Lifecycle](#5-request-lifecycle)
6. [Deployment Topology](#6-deployment-topology)
7. [Failure Domains and Blast Radius](#7-failure-domains-and-blast-radius)
8. [Data Flow and Trust Boundaries](#8-data-flow-and-trust-boundaries)
9. [Key Architectural Tradeoffs](#9-key-architectural-tradeoffs)
10. [What This Document Fixes, and What It Defers](#10-what-this-document-fixes-and-what-it-defers)

---

## 1. Purpose and Scope

[02-product-requirements](02-product-requirements.md) states *what the system must do* — the functional capabilities (provider abstraction, routing, failover, caching, limiting, metering, observability, streaming) and the non-functional envelope (added latency budget, availability target, throughput, correctness floors). It does not commit to a structure. This document commits to a structure.

Its job is to answer, at the level of a map rather than a blueprint:

- **What are the parts** of the system, and where does each one's responsibility begin and end (Section 3)?
- **What rules** does the arrangement of parts obey, and what does each rule cost (Section 2)?
- **How does a request move** through the parts, in both the non-streaming and streaming cases, and where in that movement is each requirement satisfied (Section 5)?
- **How is it deployed**, and where does state live given that the request path must not hold it (Section 6)?
- **How does it degrade** when a part fails, and what is the blast radius of each failure (Section 7)?
- **Which tradeoffs** were decided here, which alternatives were rejected, and where is each decision recorded (Section 9)?

**Scope boundary.** This document draws the boundaries between components and the contracts across them. It does not specify the internals of any component — that is the mandate of the numbered component documents ([06-provider-abstraction](06-provider-abstraction.md) through [15-cost-tracking](15-cost-tracking.md)). Where a decision belongs to a component, this document names the seam and points to the document that owns it. The discipline is the same one that kept [01-problem-statement](01-problem-statement.md) solution-free: an architecture document that reaches into component internals quietly forecloses design decisions that have not yet been made.

Everything downstream inherits from one structural commitment, stated once here and defended throughout: **the request path is a stateless pipeline over a canonical representation, and all durable state lives in dedicated services beside the path, never inside it.** The rest of this document is the elaboration and the consequences of that sentence.

---

## 2. Architectural Principles

These are the load-bearing rules. Each is stated as a principle, followed by the tradeoff it accepts — because a principle with no cost is not a design decision, it is a slogan. When two principles conflict in a specific component, the component document must say which one wins there; the defaults below hold everywhere else.

### 2.1 The request path is stateless

Every gateway instance that serves traffic holds no durable, request-affecting state of its own. It is a pure function of (the incoming request, the state it reads from external services) → (the outgoing response, the state changes it writes to external services). Any two instances are interchangeable; any instance can die mid-flight and be replaced without data loss beyond the in-flight requests it was serving.

**What this buys.** Horizontal scaling is trivial — add instances behind the load balancer and capacity rises linearly, with no rebalancing, no sticky sessions, no leader election on the hot path. Deploys are rolling and boring. An instance crash loses only its in-flight requests, not accumulated state. This is the single property that makes the gateway operable at scale, and operability is a first-order constraint per [01 §11](01-problem-statement.md#11-constraints-and-forces).

**What it costs.** State that genuinely must be shared — token budgets across the fleet, semantic cache entries, circuit-breaker status, configuration — now lives *out of process*, behind a network hop. Every such read is latency added to the request path (Principle 2.6) and a dependency that can fail (Section 7). We are trading in-process speed and self-sufficiency for elasticity and fault-isolation, and we pay that trade on every request that must consult shared state. The mitigation — aggressive local caching of slow-changing state with bounded staleness — is itself a deliberate weakening of consistency, discussed per-component.

### 2.2 The canonical form is the spine

At ingress, every request is translated from its inbound wire format into one internal **canonical representation** of an inference request; at egress, the canonical response is translated back. Between those two translations, no component knows or cares which provider will ultimately serve the request or which vendor dialect it arrived in. Routing, caching, limiting, metering, and policy all operate exclusively on the canonical form. Vendor-specific knowledge is confined to two thin edges: the inbound adapter (wire → canonical) and the provider adapters (canonical → vendor and back).

**What this buys.** It collapses the N×M integration explosion into N + M, exactly as [01 §9](01-problem-statement.md#9-framing-the-problem-as-a-layer) argues a layer must. Every middle component is written once against one schema. Adding a provider is one new outbound adapter; accepting a new inbound dialect is one new inbound adapter; neither touches the core. Provider migration becomes a routing edit, not a code migration.

**What it costs.** The canonical form is a lossy contract, and the loss is the price. A capability that is native to one provider but absent from the schema is invisible to the middle of the pipeline until the schema learns it. The schema therefore becomes a bottleneck on provider-capability adoption and a permanent design tension between abstraction and fidelity ([01 §11](01-problem-statement.md#11-constraints-and-forces), [06-provider-abstraction](06-provider-abstraction.md)). We accept a schema-evolution tax in exchange for swappability. The canonical form's design is deferred to [06](06-provider-abstraction.md); this document only asserts that it exists and that it is the spine.

### 2.3 Control plane and data plane are separate

Two planes, two lifecycles, two failure profiles. The **data plane** serves requests — it is the stateless pipeline of Section 3, optimized for low latency and high availability, and it runs at request rate. The **control plane** manages configuration, policy, secrets, and the operational surface — it changes at human rate (a deploy, a policy edit, a key rotation), and its output is *consumed* by the data plane, never invoked synchronously by it on the hot path. Config propagates from control plane to data plane by the data plane *reading* it, with the data plane always able to run on the last version it successfully read.

**What this buys.** The two things that must not share a failure mode are cleanly separated. A control-plane outage (the config store is unreachable) does not stop the data plane, because the data plane is serving from the last-known-good config it already holds (Section 7). Policy changes ship without a data-plane deploy. The blast radius of a control-plane mistake is bounded by validation and rollout, not by an immediate impact on live traffic.

**What it costs.** Propagation is not instantaneous. A policy change is live only after every data-plane instance has re-read it, which means a bounded window during which instances disagree about the current policy. For most policy (routing weights, budgets, model catalogs) this eventual consistency is correct and cheap. For a small class of changes that must be immediate and uniform (revoking a leaked key, hard-stopping a runaway budget) the window is a hazard, and those changes need a faster, deliberately-designed propagation path — an exception the design must call out rather than pretend away. See Section 4.

### 2.4 Configuration over code

Behavior that a platform team needs to change without shipping a release — routing rules, provider selection and weights, retry and timeout tiers, budget ceilings, cache policy, rate-limit tiers, per-tenant overrides — is expressed as **declarative configuration**, versioned and validated, not as branches in application code. Code implements the *mechanisms*; configuration selects and parameterizes the *policy*.

**What this buys.** It resolves the central-control-vs-autonomy tension from [01 §11](01-problem-statement.md#11-constraints-and-forces) without making the platform team a ticket queue. A team changes a route or raises a budget by editing config through a reviewed, audited path; the change is live on the next propagation cycle without a gateway deploy. It also makes every policy change a reviewable, revertible artifact with an author and a timestamp — which is what turns "our reliability policy" from tribal knowledge into a governed object.

**What it costs.** Configuration is a language, and languages have expressiveness limits and their own bugs. A policy the config schema cannot express becomes a code change after all, and an over-flexible config schema becomes an un-reviewable DSL that is harder to reason about than code. There is also a validation burden: config is now a way to break production, so it needs schema validation, dry-run, and staged rollout — machinery the code path would have gotten from code review and CI for free. We accept building and operating that machinery in exchange for change velocity and a governed policy surface.

### 2.5 Fail-safe and graceful degradation

The gateway is load-bearing: once every AI feature depends on it, its failure modes are the organization's failure modes. Therefore every dependency the request path consults is treated as *optional to a defined degree*, and the failure of any one of them degrades the service rather than stopping it — **unless** degrading would violate a correctness or safety floor, in which case the design fails closed on purpose. Each dependency has a pre-decided answer to "what do we do when this is down," and that answer is part of the architecture, not an incident-time improvisation (Section 7).

**What this buys.** No single external dependency is a hard single point of failure for the whole service. Cache down means slower and pricier, not down. Config store down means stale-but-serving, not down. This is what makes the availability target achievable given that the path depends on several stateful services, each less available than the target.

**What it costs.** Degradation is not free and it is not always safe. Serving on stale config can mean briefly honoring a policy that was meant to change. Failing *open* on a downed rate limiter (Section 7) trades budget-overrun risk for availability; failing *closed* trades the reverse. There is no universally correct choice — each degradation is a specific bet about which failure is more tolerable for that concern, and the cost of this principle is that we must make each of those bets explicitly, defend it, and accept that we will sometimes have bet wrong. This document's contribution is to force the bets into the open (Section 7), not to pretend degradation is costless.

### 2.6 Low added latency is a first-order constraint

The gateway sits on the critical path of a user request. Every millisecond it adds is a millisecond the application did not spend before adopting it, and if that overhead grows large enough that teams have a latency reason to route around the gateway, the platform has failed — a bypassed gateway governs nothing ([01 §10](01-problem-statement.md#10-what-solved-looks-like)). Added latency is therefore not a quality attribute to be optimized later; it is a budget that constrains every design decision from the start. The overhead the gateway adds — everything except the time the provider itself spends generating tokens — must stay within the envelope set by [02-product-requirements](02-product-requirements.md).

**What this buys.** It keeps the gateway a non-decision. Teams route through it because doing so is free enough not to think about, which is the only way a governance layer achieves universal adoption without a mandate that breeds workarounds.

**What it costs.** This constraint vetoes otherwise-attractive designs. It is why shared-state reads are cached locally despite the consistency cost (2.1), why the pipeline stages are ordered to fail fast and cheap before doing expensive work (Section 5), why the semantic cache's embedding step must be bounded or bypassable, and why synchronous fan-out to slow dependencies on the hot path is disallowed (metering is emitted asynchronously, Section 5). Many capabilities that would be simpler if we could spend 50ms on them must instead be built to spend far less. We are permanently trading implementation simplicity for path speed, and that trade is non-negotiable because it protects adoption, which protects every other goal.

### 2.7 How the principles resolve when they conflict

The principles above are not always mutually satisfiable, and the honest thing is to state the priority order used when they collide:

1. **Correctness and safety floors** win over everything. A cheaper or faster answer that is wrong is not an answer. (This is why 2.5 permits failing closed.)
2. **Availability of the path** wins over freshness and over cost. A degraded-but-serving gateway beats a consistent-but-down one, subject to (1).
3. **Low latency (2.6)** wins over consistency and over feature richness. Shared state is cached locally and read stale before it is read slow.
4. **Everything else** — feature completeness, elegance, implementation simplicity — yields to the three above.

Every component document inherits this order and may override it only locally, only explicitly, and only with a recorded decision in [decisions/](decisions/).

---

## 3. Component Map

### 3.1 The whole system at a glance

```
                            ┌─────────────────────────────────────────────┐
   APPLICATIONS             │   Team A svc   Team B svc   Team C batch  …  │
   (many teams, polyglot)   └───────┬───────────┬─────────────┬───────────┘
                                    │           │             │
                              HTTPS / SSE  (canonical-shaped or vendor-dialect requests)
                                    │           │             │
             ═══════════════════════▼═══════════▼═════════════▼═══════════════  TRUST BOUNDARY
                                                │
   ┌────────────────────────────────────────────────────────────────────────────────────┐
   │                             LOAD BALANCER (L7, TLS term)                              │
   └────────────────────────────────────────────────┬───────────────────────────────────┘
                                                     │
   ┌═════════════════════════════════ DATA PLANE (stateless, N replicas) ═════════════════┐
   │                                                 │                                     │
   │   ┌──────────┐  ┌───────────────┐  ┌──────────┐ │ ┌────────────┐  ┌────────────────┐  │
   │   │ 1 INGRESS│─▶│ 2 AUTH /      │─▶│3 RATE    │─▶│ │4 NORMALIZER│─▶│ 5 SEMANTIC     │  │
   │   │ HTTP/SSE │  │   IDENTITY    │  │ LIMIT +  │   ││ → canonical│  │   CACHE lookup │  │
   │   └──────────┘  └───────────────┘  │ BUDGETS  │   │└────────────┘  └───────┬────────┘  │
   │                                    └──────────┘   │                        │           │
   │                                                   │              hit ◀──────┤──▶ miss   │
   │                                                   │               │        │           │
   │                                                   │               │  ┌─────▼────────┐  │
   │                                                   │               │  │ 6 ROUTING    │  │
   │                                                   │               │  │   ENGINE     │  │
   │                                                   │               │  └─────┬────────┘  │
   │                                                   │               │        │           │
   │                                                   │               │  ┌─────▼────────┐  │
   │                                                   │               │  │ 7 PROVIDER   │  │
   │                                                   │               │  │   ADAPTERS   │  │
   │                                                   │               │  │  + 8 RELIAB. │  │
   │                                                   │               │  │  (retry/     │  │
   │                                                   │               │  │  timeout/CB/ │  │
   │                                                   │               │  │  failover)   │  │
   │                                                   │               │  └─────┬────────┘  │
   │                                                   │               │        │           │
   │              ┌────────────────────────────────────────────────────────────┘           │
   │              │  canonical response  (from cache hit ─or─ from provider)                │
   │              ▼                                                                          │
   │   ┌──────────────────┐        egress: canonical → wire dialect, stream or unary        │
   │   │  RESPONSE EGRESS  │───────────────────────────────────────────────────────────────┼──▶ app
   │   └──────────────────┘                                                                 │
   │                                                                                        │
   │   ══ cross-cutting, consulted by every stage ══                                        │
   │   ┌────────────────┐   ┌──────────────────┐                                            │
   │   │ 9 OBSERVABILITY│   │ 10 COST METERING │   (both emit ASYNC, off the hot path)      │
   │   └───────┬────────┘   └────────┬─────────┘                                            │
   └═══════════╪═════════════════════╪══════════════════════════════════════════════════════┘
               │                     │
   ┌═══════════╪═════════════════════╪═══ EXTERNAL STATEFUL SERVICES (beside the path) ═════┐
   │           ▼                     ▼                                                       │
   │   ┌──────────────┐   ┌────────────────┐  ┌───────────────┐  ┌──────────────┐           │
   │   │ TELEMETRY    │   │ METERING /     │  │ CACHE STORE   │  │ VECTOR INDEX │           │
   │   │ BACKEND      │   │ USAGE LEDGER   │  │ (Redis-class) │  │ (embeddings) │           │
   │   │ (traces/     │   │                │  └───────────────┘  └──────────────┘           │
   │   │  metrics/    │   └────────────────┘                                                │
   │   │  logs)       │                                                                     │
   │   └──────────────┘   ┌──────────────────────── CONTROL PLANE ────────────────────────┐ │
   │                      │  ┌────────────────┐  ┌───────────────┐  ┌──────────────────┐   │ │
   │                      │  │11 CONFIG /     │  │12 SECRET MGMT │  │ ADMIN / POLICY   │   │ │
   │                      │  │  POLICY STORE  │  │ (provider     │  │ API + CI/validate│   │ │
   │                      │  │ (versioned)    │  │  keys, vault) │  │                  │   │ │
   │                      │  └───────┬────────┘  └───────┬───────┘  └──────────────────┘   │ │
   │                      └──────────╪──────────────────╪──────────────────────────────────┘ │
   └═════════════════════════════════╪══════════════════╪═════════════════════════════════════┘
                                      │ read (cached,    │ read (cached, short-lived)
                                      │  last-known-good)│
             the data plane READS control-plane state; it never blocks the hot path on it
                                      ▲                  ▲
                                      └──────────────────┴──── consumed by every data-plane replica

                            ┌─────────────────────────────────────────────┐
   PROVIDERS                │ OpenAI  Anthropic  Azure OpenAI  Gemini      │
   (upstream, per-adapter)  │ Bedrock  self-hosted  …                      │
             ═══════════════▲═══════════════════════════════════════════════  TRUST BOUNDARY
                            │  provider-native dialects, over the network
                       (reached only by stage 7, the provider adapters)
```

The diagram encodes the invariants: a single **left-to-right pipeline** in the data plane; **cache hit short-circuits** everything from routing onward; the two **cross-cutting services (Observability, Cost metering) are consulted by every stage but emit asynchronously** so they never sit in the latency path; and **all durable state is outside the pipeline box**, read by the data plane rather than held in it. The two trust boundaries (application→gateway and gateway→provider) are detailed in Section 8.

### 3.2 Component responsibilities and boundaries

Each component is described by its *responsibility* (what it is accountable for), its *boundary* (what it explicitly does not do, i.e. where the next component's responsibility begins), and the *document* that owns its internals.

#### 1 — Ingress (HTTP / SSE)

- **Responsibility.** Terminate the application-facing protocol: accept HTTP requests and Server-Sent-Events streaming connections, enforce request-size and connection limits, parse the inbound envelope, and manage the connection lifecycle including client disconnect detection (which, for streaming, is the signal that drives upstream cancellation per [10-streaming](10-streaming.md)).
- **Boundary.** Ingress does not interpret request *semantics* beyond what protocol handling requires, and it does not translate into canonical form — that is the Normalizer's job (stage 4). It knows about bytes, connections, and framing; it does not know about models, providers, or policy. Auth is a distinct stage after it.
- **Owns internals in.** [05-api-specification](05-api-specification.md), [10-streaming](10-streaming.md).

#### 2 — Auth / Identity

- **Responsibility.** Establish *who is calling* — resolve the caller's credential (API key, token) to a stable principal: tenant, team, product, environment. This identity is the primary key for everything downstream: rate-limit bucket, budget, cache namespace, cost attribution, and policy selection. Reject unauthenticated or unauthorized requests before any expensive work happens.
- **Boundary.** Auth establishes identity and coarse authorization (is this principal allowed to use the gateway at all). It does not enforce *quantitative* limits — how much this principal may spend or how fast — which is the Rate limiter/budget stage. It authenticates the caller to the gateway; it does not hold provider credentials, which belong to Secret management (11) and are used only by provider adapters (7).
- **Owns internals in.** [14-security](14-security.md).

#### 3 — Rate limiter and budgets (token-aware)

- **Responsibility.** Enforce, against shared fleet-wide state, the quantitative limits attached to the caller's identity: request-rate limits, token-rate limits, and budget ceilings (spend caps per team/product/environment/window). Because the scarce resource is tokens, not requests ([01 §4.7](01-problem-statement.md#4-the-duplicated-concerns-in-detail)), this stage reasons in *estimated* tokens before the call and reconciles against *actual* tokens after, coordinating with Cost metering (10). It admits, throttles, or rejects the request, and it is where one team's traffic is prevented from exhausting another's capacity (Scenario B of [01](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)).
- **Boundary.** It decides *whether the request may proceed*; it does not decide *where it goes* (Routing, 6) or *what it costs after the fact* (Metering, 10 — though it consumes metering's output to know remaining budget). Its limits are policy, sourced from the Config store (11), not hard-coded. Its enforcement state (counters, budget balances) lives in the shared Redis-class store, not in the instance.
- **Owns internals in.** [09-rate-limiter](09-rate-limiter.md), with budget/cost coupling in [15-cost-tracking](15-cost-tracking.md).

#### 4 — Normalizer

- **Responsibility.** Translate the admitted, authenticated request from its inbound wire dialect into the **canonical form** (Principle 2.2), and — symmetrically at egress — translate the canonical response back into the wire dialect the client expects. Everything downstream of this stage operates only on canonical objects.
- **Boundary.** The Normalizer is one of exactly two places that hold vendor/dialect knowledge; the other is the provider adapters (7). It knows inbound dialects (e.g. an app speaking OpenAI's request shape) and the canonical schema; it does *not* know which provider will serve the request, nor how to speak to any provider — that asymmetry is deliberate, so that the inbound dialect a client uses is fully decoupled from the outbound provider chosen.
- **Owns internals in.** [06-provider-abstraction](06-provider-abstraction.md), [05-api-specification](05-api-specification.md).

#### 5 — Semantic cache

- **Responsibility.** Before any provider is engaged, determine whether an acceptable response to this canonical request already exists — by exact-match key and by *semantic* similarity (embedding the request and querying the vector index for a near-duplicate above a similarity threshold). On a hit, return the cached canonical response and short-circuit the rest of the pipeline. On a miss, allow the request to proceed and (subject to cache policy) store the eventual response for future hits. This is the stage that eliminates spend before it is billed ([01 §7](01-problem-statement.md#7-the-cost-dimension)).
- **Boundary.** The cache decides *reuse*, not *generation* or *routing*. It must respect a correctness floor: requests marked non-cacheable (freshness-required, non-deterministic, or per policy) skip it entirely, and the similarity threshold is a correctness-vs-savings dial that never crosses into returning a confidently-wrong answer ([01 §11](01-problem-statement.md#11-constraints-and-forces)). Its state — cache entries and embeddings — lives in the external cache store and vector index, not in the instance. When the cache dependency is down, the pipeline proceeds as a miss (fail-safe, Section 7).
- **Owns internals in.** [07-cache-design](07-cache-design.md).

#### 6 — Routing engine

- **Responsibility.** On a cache miss, decide *which provider (and model, and in what ordered preference) should serve this canonical request*, according to policy: capability match (does the target support the requested features), cost, latency, health/circuit state, residency and compliance constraints, and configured weights or overrides. It produces an ordered candidate list — a primary plus fallbacks — that the reliability layer (8) will walk on failure.
- **Boundary.** The router *chooses*; it does not *speak to* providers (that is the adapters, 7) and it does not *execute the retry/failover walk* (that is the reliability layer, 8) — though it defines the candidate order that the walk follows, and it consumes circuit-breaker health (from 8/12) as an input to that ordering. Its policy comes from Config (11). It operates purely on canonical metadata and health signals; it never inspects provider-native payloads.
- **Owns internals in.** [08-routing-engine](08-routing-engine.md).

#### 7 — Provider adapters

- **Responsibility.** Translate a canonical request into a specific provider's native dialect, execute the call, and translate the provider's native response (unary or streamed) back into canonical form. One adapter per provider (OpenAI, Anthropic, Azure OpenAI, Gemini, Bedrock, self-hosted). This is the *second* and only other locus of vendor knowledge (with the Normalizer, 4). Adapters fetch the provider credential from Secret management (11) at call time; the key never lives in application code or in the instance's durable state.
- **Boundary.** An adapter is a faithful translator for *one* provider and a single call attempt; it does not decide *whether* to call (router, 6) or *what to do when the call fails* (reliability, 8). The separation is deliberate: adapters stay simple and independently testable per provider, while cross-provider policy (retry, failover) lives in one place above them rather than being re-implemented in each adapter.
- **Owns internals in.** [06-provider-abstraction](06-provider-abstraction.md).

#### 8 — Reliability layer (retries / timeouts / circuit breaker / failover)

- **Responsibility.** Wrap the adapter calls with the correct-once implementations of the hard concerns from [01 §4](01-problem-statement.md#4-the-duplicated-concerns-in-detail): per-workload **timeouts**; bounded **retries** with backoff and jitter, aware of which errors are retryable and coordinated so retries never become a storm; a **circuit breaker** per provider that stops sending to a known-unhealthy upstream and feeds its state back to the router; and **failover** that walks the router's candidate list, moving to the next provider when the primary is failing. For streaming, it owns the harder failure semantics — a stream that dies mid-emission cannot be transparently retried without duplicating or losing content ([10-streaming](10-streaming.md)).
- **Boundary.** This layer owns *what to do on failure and how long to wait*; it does not own *which candidates exist and in what order* (router, 6) or *how to speak to a given provider* (adapters, 7). Circuit state is shared fleet-wide (so all instances agree a provider is down) and therefore lives in external shared state, coordinated with the availability-vs-consistency tension of [09](09-rate-limiter.md) and detailed in [12-circuit-breaker](12-circuit-breaker.md).
- **Owns internals in.** [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md), streaming failure in [10-streaming](10-streaming.md).

#### 9 — Observability (cross-cutting)

- **Responsibility.** Emit high-cardinality telemetry on every request — per tenant, team, product, model, provider, cache outcome, latency percentile, error class, retry/failover count — to a telemetry backend, so that organizational questions ("why did cost spike," "who degraded p99," "is a provider quietly getting worse") are answered from data rather than archaeology ([01 §5](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)). It provides the trace context that stitches a request's journey across all stages.
- **Boundary.** Observability is *consulted by every stage but on no stage's critical path*: it emits **asynchronously** (buffered, non-blocking) so a slow or down telemetry backend cannot add latency to or fail a request (Principle 2.6, Section 7). It records what happened; it does not make policy decisions (that is the router, limiter, and cache).
- **Owns internals in.** [13-observability](13-observability.md).

#### 10 — Cost metering (cross-cutting)

- **Responsibility.** Turn each request's token counts (estimated before, actual after) and the model's price-at-time-of-call into an attributed usage record — per team/product/environment — written to the usage ledger, and feed running consumption back to the budget stage (3) so budgets reflect near-real-time spend. This is the component that makes Scenario C's unanswerable invoice answerable ([01 §7](01-problem-statement.md#7-the-cost-dimension)).
- **Boundary.** Metering *measures and attributes* spend; it does not *enforce* limits (that is stage 3, which consumes metering's output) and it is not a billing system (a non-goal; the gateway meters, it does not invoice). Like observability, it writes asynchronously off the hot path; the pre-call *estimate* it provides to the limiter is synchronous and cheap, but the durable ledger write is not on the latency path.
- **Owns internals in.** [15-cost-tracking](15-cost-tracking.md).

#### 11 — Config / policy store (control plane)

- **Responsibility.** Hold the versioned, validated source of truth for all policy the data plane obeys: model catalogs and capabilities, routing rules and weights, retry/timeout tiers, budgets and rate-limit tiers, cache policy, per-tenant overrides. The data plane *reads* this (with local caching and last-known-good fallback) rather than being deployed with it baked in (Principle 2.4).
- **Boundary.** It is authoritative for policy but is *not on the request path* — the data plane never blocks a request on a live read to it (it serves from its cached copy). It stores policy; it does not execute it. Its write path is the Admin/Policy API with validation and staged rollout.
- **Owns internals in.** [04-system-design](04-system-design.md); individual policies are shaped by their component documents.

#### 12 — Secret management (control plane)

- **Responsibility.** Custody of high-value secrets, chiefly **provider API keys** that carry spend authority. Provider adapters (7) fetch credentials from here at call time (with short-lived local caching); keys are centrally rotatable and centrally revocable, eliminating the key-sprawl failure of [01 §4.4](01-problem-statement.md#4-the-duplicated-concerns-in-detail).
- **Boundary.** It holds and vends secrets; it does not make calls and is not the caller-facing auth system (2). Centralizing custody here is precisely what makes a leaked key confidently revocable in one place. Detailed in [14-security](14-security.md).
- **Owns internals in.** [14-security](14-security.md).

The recurring shape across all twelve: **each component owns exactly one concern, names the seam where the next concern begins, and holds no durable state itself** — state is always pushed out to a service beside the path. That is Sections 2.1–2.3 made concrete.

---

## 4. Control Plane vs. Data Plane

### 4.1 What each plane owns

| Dimension | Data plane | Control plane |
|---|---|---|
| **Purpose** | Serve inference requests | Manage policy, secrets, and operational surface |
| **Components** | Ingress, Auth, Limiter, Normalizer, Cache, Router, Adapters, Reliability (stages 1–8), plus async Observability/Metering emit | Config/Policy store, Secret management, Admin/Policy API, validation & rollout (11–12) |
| **Rate of change** | Request rate (thousands/sec) | Human rate (a policy edit, a rotation, a deploy) |
| **Optimized for** | Low latency, high availability, horizontal scale | Correctness, auditability, safe rollout |
| **State** | None durable (stateless per 2.1) | Authoritative, versioned |
| **If it's down** | The organization's AI features are down — this is the catastrophic case, so it is the most redundant and most defended | The data plane keeps serving on last-known-good; degraded management, not degraded serving (Section 7) |

The split is the direct application of Principle 2.3, and its whole point is that **the two planes do not share a failure mode**. The data plane's availability must not be hostage to the control plane's, because they have different and incompatible reliability economics: the data plane must be always-up and fast; the control plane must be correct and auditable, and correctness/auditability machinery (validation, staged rollout, approval) is exactly the kind of thing you do *not* want in the synchronous path of a user request.

### 4.2 How configuration propagates

Propagation is **pull-based with last-known-good**, and the sequence is deliberately one-directional:

```
  author ──edit──▶ Admin/Policy API ──▶ validate (schema + dry-run)
                                            │
                                            ▼
                                   Config store: new version N+1 committed
                                            │
                        (no push to data plane; data plane pulls)
                                            │
   ┌────────────────────────────────────────┴───────────────────────────────┐
   │  each data-plane replica, on its own refresh interval, reads version    │
   │  N+1, validates it locally, and atomically swaps its in-memory copy.    │
   │  If the read FAILS, the replica keeps serving version N (last-known-    │
   │  good) — a control-plane outage never blanks a replica's policy.        │
   └─────────────────────────────────────────────────────────────────────────┘
```

Three consequences follow, and each is a deliberate tradeoff already named in Principle 2.3:

- **Eventual consistency across the fleet.** For a bounded window after a commit, replicas may be split between version N and N+1. For routing weights, budgets, and catalogs this is harmless — both versions are valid policy, and the window closes within one refresh interval.
- **Last-known-good as the failure mode.** A replica that cannot reach the config store does not fail; it runs on the last version it read. This is why a config-store outage (Section 7) degrades management but not serving.
- **A fast path for urgent, uniform changes.** A small class of changes cannot tolerate the propagation window: revoking a compromised provider key, or hard-stopping a runaway budget. These need a deliberately-designed low-latency propagation (short TTLs, or an out-of-band invalidation signal) that the general pull loop does not provide. Calling this exception out — rather than pretending the pull loop is uniformly adequate — is part of the architecture. The mechanism is specified in [04-system-design](04-system-design.md) and [14-security](14-security.md); this document only establishes that the exception exists and why.

The reason the split *matters* rather than merely being tidy: it is what lets the load-bearing data plane inherit the availability of its own redundancy instead of inheriting the (necessarily lower) availability of a validated, human-operated config system. Without the split, every policy edit would be a data-plane deploy and every config-store hiccup would be a serving outage — reintroducing exactly the coupling that makes the current per-service world fragile.

---

## 5. Request Lifecycle

This section walks a request through the pipeline twice — non-streaming and streaming — and annotates *where* each requirement is satisfied and *what latency budget* each stage is allowed. The budget figures below are illustrative allocations of a small total overhead envelope (the concrete envelope is set by [02-product-requirements](02-product-requirements.md)); the load-bearing point is the *ordering* and *relative* cost, not the absolute milliseconds. The ordering principle is **fail fast and cheap before doing anything expensive**: reject unauthorized and over-budget requests before normalization; try the cache before engaging a provider; and never block the response on asynchronous concerns (metering, telemetry).

### 5.1 Non-streaming (unary) request

```
 app                          GATEWAY DATA PLANE                         external / provider
  │
  │  POST /v1/… (unary)
  ├───────────────────────▶┌──────────┐
  │                        │1 INGRESS │  parse envelope, size/conn limits            ~sub-ms
  │                        └────┬─────┘
  │                             ▼
  │                        ┌──────────┐  resolve principal (tenant/team/env)
  │                        │2 AUTH    │  ── reject 401/403 here, cheaply ───────────  ~sub-ms
  │                        └────┬─────┘        (reads Secret mgmt for key verify,
  │                             ▼               locally cached)
  │                        ┌──────────┐  token-aware limit + budget check
  │                        │3 LIMIT/  │  ── reject 429 here, before any real work ──  ~1 ms
  │                        │  BUDGET  │     (reads shared counter store; pre-call
  │                        └────┬─────┘      token ESTIMATE from metering)
  │                             ▼
  │                        ┌──────────┐  wire dialect → CANONICAL form
  │                        │4 NORMALIZE│                                              ~sub-ms
  │                        └────┬─────┘
  │                             ▼
  │                        ┌──────────┐  exact + semantic lookup
  │                        │5 CACHE   │──vector query──▶ [vector idx][cache]  ~2–5 ms (embed: separate, opt-in)
  │                        └────┬─────┘                                                (miss;
  │                        HIT │  MISS                                                 hit ends
  │            ┌───────────────┘   └────────────┐                                      ~here)
  │            │ (canonical resp                ▼
  │            │  from cache)              ┌──────────┐  choose provider/model,
  │            │                           │6 ROUTING │  ordered candidates            ~sub-ms
  │            │                           └────┬─────┘   (reads cached config +
  │            │                                ▼          circuit health)
  │            │                           ┌──────────┐
  │            │                           │7 ADAPTER │  canonical → vendor dialect
  │            │                           │  +       │  fetch key (Secret mgmt)
  │            │                           │8 RELIAB. │  timeout+retry+CB+failover
  │            │                           └────┬─────┘─── call ──▶ PROVIDER  ◀── the
  │            │                                │       ◀── response ──          provider's
  │            │                                │  (on failure: next candidate)  own time
  │            │                                ▼        (NOT gateway overhead)
  │            │                           vendor resp → CANONICAL
  │            └───────────────┬────────────────┘
  │                            ▼
  │                       ┌──────────┐
  │                       │ EGRESS   │ canonical → client wire dialect                ~sub-ms
  │                       └────┬─────┘
  │◀───────────────────────────┘  200 OK
  │
  │        ══ AFTER the response is sent, off the hot path: ══
  │        9  OBSERVABILITY  ──async──▶ telemetry backend  (trace, metrics)
  │        10 COST METERING  ──async──▶ usage ledger; reconcile ACTUAL tokens
  │                                     vs estimate; update budget balance
```

Reading of the budget: the entire gateway overhead is the sum of everything *except* the provider's own generation time — that provider box is the dominant wall-clock cost and is explicitly not counted against the gateway (Principle 2.6). Within the overhead, the expensive stage is the semantic cache (an embedding computation plus a vector query); everything before it is sub-millisecond and exists partly to *avoid reaching* the expensive stages when the request should be rejected. A **cache hit is the cheapest possible success** — it returns before routing, before any provider is touched, and before a single output token is billed, which is the entire economic point of putting the cache ahead of the router. **Failover** happens inside stages 7–8: if the primary provider times out or trips its breaker, the reliability layer advances to the next candidate the router produced, and the application never learns it happened. **Metering and observability are strictly after the response** — the user is not kept waiting on a ledger write, and a telemetry outage cannot fail the request.

### 5.2 Streaming (SSE) request

Streaming changes the shape fundamentally: the response is produced incrementally, so cost accounting must happen *as tokens flow*, cancellation must propagate *upstream* the moment the client disconnects, and mid-stream failure cannot be transparently retried ([01 §4.3](01-problem-statement.md#4-the-duplicated-concerns-in-detail), [10-streaming](10-streaming.md)).

```
 app                          GATEWAY DATA PLANE                         provider
  │  POST /v1/… (stream=true)
  ├──────────────────────▶ 1 INGRESS ▶ 2 AUTH ▶ 3 LIMIT/BUDGET ▶ 4 NORMALIZE
  │                        (identical prelude to §5.1; reject early & cheap)
  │                                        │
  │                                        ▼
  │                                   5 CACHE  ── streaming responses are cached by
  │                                        │      policy; many are non-cacheable, so
  │                                        │      a stream is often a definitional MISS
  │                                        ▼
  │                                   6 ROUTING ▶ 7 ADAPTER + 8 RELIABILITY
  │                                        │
  │                                        ├── open upstream stream ──▶ PROVIDER
  │                                        │                          ◀── chunk 1 ──
  │  ◀── SSE chunk 1 (canonical→wire) ─────┤   translate each chunk vendor→canonical
  │                                        │   →wire, forward immediately, apply
  │  ◀── SSE chunk 2 ──────────────────────┤   backpressure if client reads slower
  │                                        │                          ◀── chunk 2 ──
  │  ◀── SSE chunk 3 … ────────────────────┤   METERING accrues tokens INCREMENTALLY
  │                                        │   as chunks pass (not once at the end)
  │        ╳ client disconnects            │
  │  ─ ─ ─ ─X─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─ ─▶│  INGRESS detects drop ─▶ RELIABILITY
  │        (user navigated away)           │  CANCELS upstream stream ──▶ PROVIDER
  │                                        │  (stop paying for unread tokens —
  │                                        │   fixes Scenario D leak)
  │                                        ▼
  │                                   on clean end OR cancel:
  │        9  OBSERVABILITY ──async──▶ telemetry (incl. cancelled/partial flag)
  │        10 COST METERING ──async──▶ finalize accrued tokens to ledger, budget
```

The three streaming-specific facts the architecture must get right, each deferred in detail to [10-streaming](10-streaming.md):

- **Cost accrues incrementally.** Metering counts tokens as chunks flow, not in a single post-call reconciliation, because a stream may be cancelled or may die partway and there may be no "end" at which to count. The budget balance is updated from what actually flowed.
- **Cancellation propagates upstream.** The instant Ingress detects the client is gone, the reliability layer cancels the upstream provider stream. Without this, the gateway keeps consuming — and paying for — tokens no one will read (Scenario D of [01](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)). This is a correctness-of-spend requirement, not an optimization.
- **Mid-stream failure is not transparently retryable.** Once bytes have been sent to the client, failing over to a second provider would either duplicate or contradict the content already delivered. The reliability layer's failover freedom exists *before the first chunk is emitted*; after that, its options narrow to a clean error, and the design says so explicitly rather than papering over it.

Note the shared prelude: stages 1–4 are identical for streaming and non-streaming, so early rejection (auth, budget) is equally cheap in both. The divergence is entirely from stage 5 onward, and it is a divergence in *concurrency model*, not merely in output format.

---

## 6. Deployment Topology

### 6.1 Single-region shape

```
                       ┌──────────────────────────────────────────┐
     clients ─TLS──▶   │        LOAD BALANCER (L7, health-checked) │
                       └───────────────┬──────────────────────────┘
                                       │  round-robin / least-conn
        ┌──────────────┬───────────────┼───────────────┬──────────────┐
        ▼              ▼               ▼               ▼              ▼
   ┌─────────┐   ┌─────────┐     ┌─────────┐     ┌─────────┐   ┌─────────┐
   │gateway 1│   │gateway 2│ ... │gateway k│ ... │gateway n│   │ (auto-  │
   │stateless│   │stateless│     │stateless│     │stateless│   │  scaled)│
   └────┬────┘   └────┬────┘     └────┬────┘     └────┬────┘   └────┬────┘
        └─────────────┴───────┬───────┴───────────────┴─────────────┘
                              │  every replica reads the same external services
        ┌─────────────┬───────┴────┬──────────────┬───────────────┬───────────┐
        ▼             ▼            ▼              ▼               ▼           ▼
  ┌──────────┐  ┌───────────┐ ┌─────────┐  ┌────────────┐  ┌──────────┐ ┌─────────┐
  │ CACHE    │  │ VECTOR    │ │ COUNTER/│  │ CONFIG /   │  │ SECRET   │ │TELEMETRY│
  │ (Redis-  │  │ INDEX     │ │ BUDGET  │  │ POLICY     │  │ MGMT     │ │ BACKEND │
  │  class)  │  │(embeddings│ │ store   │  │ store      │  │ (vault)  │ │         │
  └──────────┘  └───────────┘ └─────────┘  └────────────┘  └──────────┘ └─────────┘
       └── these are the stateful services; the gateway replicas are not ──┘
```

The topology is the direct physical expression of Principle 2.1: the boxes that scale (gateway replicas) hold no state, and the boxes that hold state (cache, vector index, counters, config, secrets, telemetry) do not scale with request traffic in the same way — they scale with data and are provisioned and operated as durable services with their own availability engineering. An operator adds gateway replicas to add throughput, with no rebalancing, because a new replica is functionally identical to every existing one the moment it can reach the external services.

Load is distributed by an L7 load balancer with health checks; a failing replica is pulled from rotation and its in-flight requests (only) are lost, which for a stateless replica is the entire blast radius of its death.

### 6.2 The stateful services, and why each is external

| Service | Class | Why it's external, not in-process | Owner doc |
|---|---|---|---|
| Cache store | Redis-class KV | Shared across the fleet; a per-instance cache would fragment hit-rate and defeat the point | [07-cache-design](07-cache-design.md) |
| Vector index | ANN / embedding store | Semantic lookup needs one shared index of embeddings; per-instance indexes cannot find each other's hits | [07-cache-design](07-cache-design.md) |
| Counter / budget store | Redis-class, atomic ops | Token limits and budgets are *fleet-wide* invariants; enforcement requires shared, atomically-updated state | [09-rate-limiter](09-rate-limiter.md) |
| Config / policy store | Versioned store | Single source of policy truth, read by all replicas (with LKG caching) | [04-system-design](04-system-design.md) |
| Secret management | Vault-class | Central custody, rotation, and revocation of spend-authority keys | [14-security](14-security.md) |
| Telemetry backend | Traces/metrics/logs | High-cardinality, high-volume; must be affordable and queryable org-wide, and writable async | [13-observability](13-observability.md) |

The circuit-breaker state deserves a note: it is *shared* (all replicas must agree a provider is down, or half the fleet keeps hammering a dead upstream), so it lives with the counter-class shared state rather than in-process, at the cost of a read on the routing decision — a cost paid to get fleet-wide agreement, per the availability-vs-consistency tension of [12-circuit-breaker](12-circuit-breaker.md).

### 6.3 Multi-region, at a high level

The stateless-path property makes the *compute* tier trivially multi-region: run an independent set of gateway replicas behind a regional load balancer in each region, fronted by geo-aware routing. The hard part is entirely the *stateful* services, and the architecture only sketches the shape here (detail is deferred to [04-system-design](04-system-design.md) and the relevant component docs):

- **Cache and vector index** are latency-sensitive and tolerant of regionality — a per-region cache with a lower cross-region hit-rate is an acceptable degradation, so these are typically *regional* with optional async replication. A cache miss is never wrong, only slower/costlier, which makes regional caches safe.
- **Budgets and rate limits** are the genuinely hard case, because a global budget enforced across regions is a distributed-consistency problem: strict global consistency is slow and cross-region-chatty, while independent per-region budgets can collectively overspend a global cap. The architecture's stance is to make this an explicit choice per limit — global caps that tolerate a small overspend window can be enforced with periodic reconciliation, while hard caps that must never be exceeded pay a consistency cost — and the mechanism lives in [09-rate-limiter](09-rate-limiter.md).
- **Config and secrets** replicate to every region (they change at human rate, so replication lag is a non-issue), each region's replicas reading their local copy with the same LKG fallback.
- **Provider calls** may themselves be region-aware for residency and latency; the router treats region/residency as a routing constraint, which is why residency was listed as a first-class routing input in Section 3.2.

The design principle across all of this: **regionalize what tolerates it (cache, compute), and make an explicit, per-limit consistency choice for what does not (budgets)** — never a blanket "strong everywhere" (too slow, violates 2.6) or "eventual everywhere" (silently overspends hard caps).

---

## 7. Failure Domains and Blast Radius

The governing rule is Principle 2.5: every dependency has a pre-decided failure response, chosen so that the failure degrades rather than stops the service — except where a correctness or safety floor forces a deliberate fail-closed. This table is the architecture's answer, per dependency, *before* the incident. Each answer is a bet, and the third column names the cost of the bet so the bet can be argued with.

| When this fails | The request path does this | The bet (and its cost) |
|---|---|---|
| **Semantic cache / vector index down** | Treat every lookup as a **miss**; proceed to routing and the provider. | Fail-safe. Cost: higher latency and higher spend (no cache savings) for the outage's duration — but never a wrong answer and never an outage. A miss is always safe; this is the easiest bet in the system. |
| **Config / policy store down** | Serve on **last-known-good** config already held in-memory; block only new policy changes, not traffic. | Fail-safe (2.3, 2.5). Cost: the fleet is frozen at the last-read policy version until the store returns; an intended policy change is delayed. Serving continues unaffected. |
| **Rate limiter / counter store down** | **A deliberate, configured choice** between fail-open (admit without enforcing) and fail-closed (reject). Default leans fail-open for interactive traffic, fail-closed for budget-hard tenants. | The genuinely hard bet. Fail-open risks budget overrun and provider-quota exhaustion during the outage; fail-closed risks rejecting legitimate traffic and turning a limiter outage into a user-facing outage. There is no free choice — the design makes it *per tenant/limit* and records it, rather than hard-coding one globally. See [09-rate-limiter](09-rate-limiter.md). |
| **Secret management down** | Serve on **short-lived cached credentials**; fail requests only once the cache expires and cannot be refreshed. | Fail-safe within the cache TTL, fail-closed after. Cost: a long secret-store outage eventually stops provider calls (you cannot call a provider without its key), but the TTL window absorbs brief outages. The TTL is a security-vs-availability dial ([14-security](14-security.md)). |
| **One provider down / degraded** | **Circuit breaker** trips; **failover** to the next router candidate; the application never learns. | The core reliability guarantee (Scenario A/F of [01](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)). Cost: fallback provider may be pricier or slightly different; requires ≥2 capable candidates configured, or there is nothing to fail to. See [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md). |
| **All configured providers for a workload down** | Fail the request with a clear, canonical error and full telemetry. | Deliberate fail-closed — there is no correct answer to invent. Cost: user-facing errors, but honest ones, scoped to the affected workload only. |
| **Telemetry backend down** | Buffer and drop-oldest; **never block or fail a request** on telemetry. | Fail-safe, non-negotiable per 2.6. Cost: some telemetry is lost during the outage (an observability gap), but not one request is slowed or failed. Observability is important; it is never worth a user-facing failure. |
| **Cost metering ledger down** | Buffer usage records; continue serving; reconcile the budget when the ledger returns. | Fail-safe. Cost: budget balances briefly lag reality, so a budget could be marginally overshot during the outage — an accepted, bounded risk versus stopping traffic on a metering hiccup. See [15-cost-tracking](15-cost-tracking.md). |
| **A single gateway replica crashes** | LB health check ejects it; only its in-flight requests are lost; capacity drops by 1/n. | The stateless dividend (2.1). Cost: in-flight requests on that replica fail and are the client's to retry; there is no state to recover. |
| **Load balancer / whole region down** | Multi-region: geo-route to a healthy region (§6.3). Single-region: this is the hard SPOF the topology must redundify. | Cost: multi-region carries the budget-consistency complexity of §6.3; single-region accepts a regional SPOF as a known limitation to be closed by the roadmap ([16-roadmap](16-roadmap.md)). |
| **Control plane entirely down** | Data plane serves fully on last-known-good config + cached secrets; no management operations possible. | The plane split (2.3) paying off: management is degraded, serving is not. Cost: urgent changes (key revocation) are blocked precisely when you might need them — the reason §4.2's fast-path exception exists. |

Two structural observations the table is built to make visible:

- **The blast radius of every stateful dependency is bounded to *its own concern*, not the whole request.** Cache failure costs money and latency but not correctness; config failure costs freshness but not serving; telemetry failure costs visibility but nothing on the path. This is the compartmentalization that Principle 2.5 exists to produce, and it is only possible because those dependencies sit *beside* the stateless path (2.1) rather than inside it.
- **Exactly one bet is genuinely hard — the rate limiter's fail-open/fail-closed choice** — because it is the one place where availability and correctness point in opposite directions with no dominant answer. The architecture's response is not to pick a global default and hide it, but to make the choice explicit, per-tenant, and recorded. That honesty is the point of this section.

---

## 8. Data Flow and Trust Boundaries

This is the high-level view; the detailed threat model, authN/authZ mechanics, key custody, and residency controls are owned by [14-security](14-security.md). Here we fix only the boundaries the architecture must respect.

```
   ┌─────────────┐   boundary A    ┌──────────────────────────┐   boundary B   ┌───────────┐
   │ APPLICATION │ ══════════════▶ │   GATEWAY (data plane)    │ ═════════════▶ │ PROVIDERS │
   │  (tenant)   │  authenticate,  │  trusted core; holds no   │  gateway auths │           │
   │             │  TLS, caller    │  provider key in app land; │  to provider   │           │
   │             │  identity       │  vends via Secret mgmt     │  with vaulted  │           │
   └─────────────┘                 └────────────┬─────────────┘   key            └───────────┘
                                                │
                                     boundary C │  (internal, plane-to-plane)
                                                ▼
                                   ┌────────────────────────────┐
                                   │ CONTROL PLANE + STATE       │
                                   │ config, secrets, ledger,    │
                                   │ cache, telemetry            │
                                   └────────────────────────────┘
```

- **Boundary A — application ↔ gateway.** Applications authenticate to the gateway with a gateway-issued credential resolving to a principal (Auth, stage 2). Applications never hold provider keys — that is the whole custody argument of [01 §4.4](01-problem-statement.md#4-the-duplicated-concerns-in-detail). Transport is TLS. The gateway trusts an authenticated principal only to the scope Auth resolves (tenant/team/env), and everything downstream keys off that principal.
- **Boundary B — gateway ↔ providers.** The gateway is the *only* party that authenticates to providers, using keys held in Secret management and fetched by adapters at call time (stages 7, 12). This is the boundary that makes keys centrally rotatable and revocable, and it is why a key never appears in application code, logs, or a replica's durable state.
- **Boundary C — data plane ↔ control plane / state.** Internal but still a boundary: the data plane *reads* config and secrets (never the reverse — the request path does not write policy), and writes usage/telemetry to the ledger and backend. The plane split (Section 4) is also a trust and blast-radius boundary: a compromise or outage on one side is contained by the read-only, pull-based, LKG relationship across it.

Two data-handling facts the architecture commits to at this level, with detail deferred to [14](14-security.md): request and response *content* is the tenant's data and must be handled per the tenant's residency and retention policy (which is why residency is a routing constraint, §3.2, and cache/telemetry retention is policy, not incidental); and the canonical form, being the spine, is also the natural place to enforce content-level policy uniformly rather than per-provider.

---

## 9. Key Architectural Tradeoffs

Every significant decision made in this document is a choice against a named alternative. This section lists them explicitly, with the rejected option and the reason, and points to where the decision is (or will be) recorded in [decisions/](decisions/). A decision not written down is a decision that will be relitigated in an incident; the ADRs exist so it is relitigated on purpose or not at all.

| # | Decision | Alternative rejected | Why the alternative loses | ADR |
|---|---|---|---|---|
| 1 | **Stateless request path; state in external services** (2.1) | Stateful replicas holding cache/counters/config in-process | In-process shared state cannot span the fleet — token limits, semantic cache, and circuit state are cross-instance invariants a local copy cannot enforce ([01 §6.2](01-problem-statement.md#6-why-the-obvious-solutions-are-insufficient)). Statefulness also kills trivial horizontal scaling and boring deploys. | [decisions/](decisions/) ADR-stateless-path |
| 2 | **Canonical form as the universal spine** (2.2) | Pass provider-native payloads through; translate only at the edges the client chose | Native-payload passthrough re-leaks the vendor into every middle component, recreating the N×M explosion the layer exists to kill and making routing/caching/metering provider-specific. Accepts a schema-evolution tax to keep swappability. | [decisions/](decisions/) ADR-canonical-spine |
| 3 | **Control/data plane split, pull-based config with LKG** (2.3, 4.2) | Single plane; push config; block requests on live config reads | A single plane couples serving availability to config-system availability and makes every policy edit a deploy. Pushing config and blocking on live reads puts a human-rate, less-available system in the synchronous user path — a direct 2.6 violation. Cost: eventual-consistency window + a fast-path exception for urgent changes. | [decisions/](decisions/) ADR-plane-split |
| 4 | **Cache ahead of the router** (5.1) | Route first, cache per-provider-response | Caching after routing wastes the routing decision on requests that never needed a provider, and per-provider caches can't share hits across providers for the same canonical request. Cache-first returns before any token is billed. | [07-cache-design](07-cache-design.md); [decisions/](decisions/) ADR-cache-placement |
| 5 | **Reliability layer separate from adapters** (3.2 #7–8) | Put retry/timeout/failover inside each provider adapter | Per-adapter reliability re-implements the hard concerns N times, exactly the [01 §4](01-problem-statement.md#4-the-duplicated-concerns-in-detail) duplication, and makes cross-provider failover (which by definition spans adapters) impossible to express cleanly. | [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md) |
| 6 | **Async metering and telemetry, off the hot path** (2.6, 3.2 #9–10) | Synchronous ledger/telemetry writes per request | Synchronous writes put the latency and availability of the ledger/telemetry backend directly into the user's request — a telemetry outage would become a serving outage. Accepts bounded budget-lag and possible telemetry loss during backend outages. | [13-observability](13-observability.md), [15-cost-tracking](15-cost-tracking.md) |
| 7 | **Explicit per-tenant fail-open/fail-closed for the limiter** (Section 7) | A single global default for limiter-down behavior | One global choice is wrong for at least one tenant class: interactive traffic wants fail-open (availability), budget-hard tenants want fail-closed (no overrun). The only honest design makes it configurable and recorded. | [09-rate-limiter](09-rate-limiter.md); [decisions/](decisions/) ADR-limiter-failure-mode |
| 8 | **Shared circuit-breaker state** (6.2) | Per-instance circuit breakers | Per-instance breakers disagree — a provider "down" to one replica is "up" to another, so a fraction of the fleet keeps hammering a dead upstream and the breaker never fully protects it. Accepts a shared-state read on routing to get fleet-wide agreement. | [12-circuit-breaker](12-circuit-breaker.md) |
| 9 | **Regionalize cache/compute; explicit per-limit consistency for budgets** (6.3) | Strong global consistency everywhere, or eventual everywhere | "Strong everywhere" violates the latency budget with cross-region coordination on the hot path; "eventual everywhere" silently overspends hard budget caps. The correct answer is different per data class, chosen explicitly. | [09-rate-limiter](09-rate-limiter.md); [decisions/](decisions/) ADR-multi-region-state |
| 10 | **Inbound dialect decoupled from outbound provider** (3.2 #4) | Tie the wire format a client speaks to the provider it reaches | Coupling them means a client that speaks OpenAI's shape can only reach OpenAI, defeating provider swappability at the exact seam it should be preserved. Normalizer and adapters are kept as *separate* dialect edges precisely to decouple them. | [06-provider-abstraction](06-provider-abstraction.md) |

The through-line across all ten: **each tradeoff spends something concrete (a consistency window, a schema tax, a shared-state read, some lost telemetry) to buy a property the layer cannot exist without (fleet-wide enforcement, swappability, plane isolation, low latency).** None of them is free, and the value of stating them here is that the next engineer who wants the free version can see exactly which bill they are proposing the system pay instead.

---

## 10. What This Document Fixes, and What It Defers

**Fixed here (binding on all downstream docs):**

- The pipeline and its stage ordering (Section 3): Ingress → Auth → Limiter/Budget → Normalizer → Cache → Router → Adapters+Reliability → Egress, with Observability/Metering cross-cutting and async.
- The stateless-path / external-state invariant and the control/data plane split (Sections 2, 4).
- The canonical form as the single spine, with vendor knowledge confined to exactly two edges (Sections 2.2, 3.2).
- The failure response for every dependency, and the fail-open/fail-closed points (Section 7).
- The deployment shape (stateless replicas behind an LB; enumerated external stateful services) and the multi-region stance (Section 6).
- The trust boundaries A/B/C (Section 8).

**Deferred (owned by the named documents):**

- The canonical schema and provider-translation details → [06-provider-abstraction](06-provider-abstraction.md).
- Every component's internals: cache correctness and similarity thresholds → [07-cache-design](07-cache-design.md); routing policy → [08-routing-engine](08-routing-engine.md); token-aware limiting, budget consistency, limiter failure modes → [09-rate-limiter](09-rate-limiter.md); streaming concurrency, cancellation, partial failure → [10-streaming](10-streaming.md); failover and circuit-breaker mechanics → [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md); telemetry model → [13-observability](13-observability.md); threat model, key custody, residency → [14-security](14-security.md); metering and attribution → [15-cost-tracking](15-cost-tracking.md).
- The concrete latency envelope, availability target, and throughput numbers → [02-product-requirements](02-product-requirements.md).
- The physical config store, propagation fast-path, and admin API → [04-system-design](04-system-design.md).
- Phasing and the single-region-SPOF closure → [16-roadmap](16-roadmap.md).

If a downstream document needs to violate something fixed here, that is not a bug in the downstream document — it may be a signal that this map is wrong. The correct response is to change this document and record why in [decisions/](decisions/), not to let the two silently diverge. The map is only useful while it matches the territory.

---

*Next: [04-system-design](04-system-design.md) elaborates this map into concrete component design — the physical shape of each service, the canonical schema's realization, the config store and its propagation, and the interfaces between stages. Read [02-product-requirements](02-product-requirements.md) first if you have not, since it sets the latency and availability envelope this architecture is built to fit. Decisions referenced above are recorded in [decisions/](decisions/). Back to the [README](../README.md).*
