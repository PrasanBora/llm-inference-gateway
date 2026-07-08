# 02 — Product Requirements

> **Status:** Design phase. This document turns the named failures in [01-problem-statement](01-problem-statement.md) into precise, testable requirements. It is the contract between "what is broken" and "what we will build." Every requirement here traces backward to a stated problem and forward to the design document that owns its solution. A requirement with no upstream problem is scope creep; a problem with no downstream requirement is an omission. Both are defects this document exists to prevent.
>
> **Audience:** The team that will implement the gateway, reviewers deciding whether the scope is right, and anyone who later proposes a change and needs to know whether it is in-scope, out-of-scope, or a new requirement. This document assumes you have read 01 and the [README](../README.md). It states *what* and *how well*, not *how* — mechanism lives in the component design documents.

---

## Table of Contents

1. [Purpose and How to Read This Document](#1-purpose-and-how-to-read-this-document)
2. [Functional Requirements](#2-functional-requirements)
   - [2.1 Ingress, Canonical Contract, and Provider Abstraction (FR-ING)](#21-ingress-canonical-contract-and-provider-abstraction-fr-ing)
   - [2.2 Routing (FR-ROUTE)](#22-routing-fr-route)
   - [2.3 Caching (FR-CACHE)](#23-caching-fr-cache)
   - [2.4 Rate Limiting and Budgets (FR-RL)](#24-rate-limiting-and-budgets-fr-rl)
   - [2.5 Streaming (FR-STREAM)](#25-streaming-fr-stream)
   - [2.6 Reliability: Retries, Timeouts, Circuit Breaking, Failover (FR-FO)](#26-reliability-retries-timeouts-circuit-breaking-failover-fr-fo)
   - [2.7 Observability (FR-OBS)](#27-observability-fr-obs)
   - [2.8 Cost Metering and Attribution (FR-COST)](#28-cost-metering-and-attribution-fr-cost)
   - [2.9 Security, Secrets, and Multi-Tenancy (FR-SEC)](#29-security-secrets-and-multi-tenancy-fr-sec)
   - [2.10 Configuration and Policy (FR-CFG)](#210-configuration-and-policy-fr-cfg)
3. [Non-Functional Requirements](#3-non-functional-requirements)
   - [3.1 Latency (NFR-LAT)](#31-latency-nfr-lat)
   - [3.2 Availability (NFR-AVAIL)](#32-availability-nfr-avail)
   - [3.3 Scalability and Throughput (NFR-SCALE)](#33-scalability-and-throughput-nfr-scale)
   - [3.4 Correctness (NFR-CORR)](#34-correctness-nfr-corr)
   - [3.5 Security and Data Governance (NFR-SEC)](#35-security-and-data-governance-nfr-sec)
   - [3.6 Operability (NFR-OPS)](#36-operability-nfr-ops)
4. [Requirement Priorities and Phase Mapping](#4-requirement-priorities-and-phase-mapping)
5. [Out-of-Scope Requirements](#5-out-of-scope-requirements)
6. [Traceability](#6-traceability)
7. [Acceptance Criteria and Definition of Done](#7-acceptance-criteria-and-definition-of-done)

---

## 1. Purpose and How to Read This Document

The problem statement establishes that an LLM API call is a distributed-systems problem wearing the costume of a function call, and that the cross-cutting concerns around it are currently owned by nobody and re-implemented by everybody. This document converts that diagnosis into a specification: a numbered, individually addressable set of things the gateway must do, and how well it must do them, such that a team could build it and a reviewer could later confirm it was built.

Two disciplines are enforced here.

- **Requirements are stated as behavior and thresholds, not mechanism.** "The gateway MUST enforce a token budget per principal before dispatching a request" is a requirement; "using a Redis sorted set with a sliding window" is a design decision that belongs in [09-rate-limiter](09-rate-limiter.md). Keeping mechanism out keeps the requirement stable while the implementation is free to change.
- **Every requirement is traceable in both directions.** Backward to a problem in [01-problem-statement](01-problem-statement.md) (or a goal in [README §3](../README.md#3-goals)); forward to the design document that will satisfy it. The [traceability table](#6-traceability) is the audit surface for this.

### 1.1 Reading a requirement ID

Requirement IDs are stable identifiers. Once assigned, an ID is never reused for a different requirement and never renumbered; a superseded requirement is marked deprecated in place, so that decision records and design docs can cite an ID permanently.

```
FR-ROUTE-004
│  │     │
│  │     └── zero-padded sequence within the group (stable)
│  └──────── functional group (ING, ROUTE, CACHE, RL, STREAM, FO, OBS, COST, SEC, CFG)
└─────────── class: FR = functional, NFR = non-functional
```

Non-functional IDs follow the same shape with a dimension in place of the group: `NFR-LAT-001`, `NFR-AVAIL-002`, and so on.

### 1.2 Normative language

Requirement keywords follow RFC 2119. **MUST** / **MUST NOT** are hard constraints; a build that violates one is non-conforming. **SHOULD** / **SHOULD NOT** are strong defaults that may be traded off only with a recorded justification in [decisions/](decisions/). **MAY** marks a genuinely optional capability. The **Priority** column ([§4](#4-requirement-priorities-and-phase-mapping)) governs *when* a requirement is delivered; the keyword governs *whether* it is negotiable at all.

### 1.3 What a requirement does not decide

These requirements deliberately do not choose vendors, languages, datastores, or wire encodings. Those are recorded as decision records once justified against alternatives ([README §11](../README.md#11-technology-stack)). Where a requirement references a concrete number (a latency target, a false-positive ceiling), that number is a **design target to be validated**, not a measured result — Phase 0 has no running system. Section [§3](#3-non-functional-requirements) restates this caveat for every NFR.

---

## 2. Functional Requirements

Functional requirements are grouped by pipeline stage, following the canonical vocabulary from the README: Ingress → Rate limiter & budgets → Normalization → Semantic cache → Routing engine → Provider adapters, with Observability, Cost metering, Config/Policy, and Secret management as cross-cutting concerns. Two architectural invariants constrain every requirement below and are therefore stated once here rather than repeated:

- **INV-1 — The canonical form is the spine.** Callers depend on it; providers are translated to and from it. No requirement may be satisfied in a way that leaks a provider's wire format above the normalization stage.
- **INV-2 — The request path is stateless.** All durable state (cache, budgets, config, circuit state, telemetry) lives in dedicated services. No requirement may be satisfied by holding request-spanning state inside a gateway instance.

### 2.1 Ingress, Canonical Contract, and Provider Abstraction (FR-ING)

This group owns the entry point and the abstraction that is the reason the project exists: a single stable request/response contract independent of any provider, and the translation between that contract and each provider's wire format. It is the direct answer to the "just use the SDK" and "migration that cannot happen" failures.

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-ING-001 | The gateway MUST expose a single, versioned, provider-agnostic request/response contract (the **canonical form**) over HTTP. Applications depend only on this contract, never on a provider SDK or wire format. | MUST |
| FR-ING-002 | The gateway MUST translate every canonical request into the target provider's native wire format, and translate the provider's native response back into canonical form, such that a caller cannot distinguish which provider served a request from the shape of a successful response. | MUST |
| FR-ING-003 | The canonical form MUST represent, at minimum: model/capability selector, message list with roles, system instruction, sampling parameters (temperature, top-p, max output tokens, stop), tool/function definitions and tool-call results, and multimodal input references. Fields a target provider cannot honor MUST be handled per FR-ING-006, not silently dropped. | MUST |
| FR-ING-004 | The contract MUST expose provider capabilities explicitly (e.g. tool calling, streaming, multimodality, JSON/structured output, context-window size) so a caller can request a *capability* and let routing choose a provider that has it, rather than naming a vendor. | MUST |
| FR-ING-005 | The gateway MUST authenticate every request at ingress, resolving an API key to a **principal** = (team, product, environment) before any downstream stage runs. Unauthenticated or malformed requests MUST be rejected early and cheaply, before rate-limiting, cache, routing, or provider work. | MUST |
| FR-ING-006 | When a routed provider cannot honor a canonical field, the gateway MUST apply a declared, deterministic degradation policy — reject, substitute, or drop-with-annotation — and MUST surface which policy was applied in the response metadata and telemetry. It MUST NOT silently alter semantics. | MUST |
| FR-ING-007 | The gateway MUST validate incoming requests against the canonical schema and return structured, machine-readable errors (stable error codes, not provider-specific error strings) for contract violations. | MUST |
| FR-ING-008 | The canonical contract MUST be versioned, and the gateway MUST support serving at least one prior contract version during a deprecation window so that contract evolution does not force a lockstep client migration. | SHOULD |
| FR-ING-009 | The gateway SHOULD offer an OpenAI-compatible ingress surface as an *adapter over* the canonical form (not as the canonical form itself) to lower adoption cost for existing clients, without allowing that surface's semantics to become the internal spine. | SHOULD |
| FR-ING-010 | The gateway MUST attach a stable request identifier at ingress and propagate it through every downstream stage and into all telemetry, so a single request is correlatable end-to-end. | MUST |

**Notes.** FR-ING-004 is the load-bearing requirement of the whole project: it is what makes provider choice an operational decision (FR-CFG, FR-ROUTE) instead of a code change (Scenario E). The tension it manages — a contract abstract enough to swap providers yet faithful enough not to flatten real capabilities — is owned by [06-provider-abstraction](06-provider-abstraction.md); the wire-level contract itself is specified in [05-api-specification](05-api-specification.md).

### 2.2 Routing (FR-ROUTE)

Routing decides *where* a request goes among the set of *capable* providers. It does not talk to providers (that is FR-FO) and it does not decide *whether* to call one at all (that is FR-CACHE and FR-RL upstream). It is the answer to "expensive models serve requests a cheaper model could have handled" and to residency and availability control.

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-ROUTE-001 | The gateway MUST select the target provider/model for each request from a configured **candidate set** by evaluating a declared routing policy, rather than from a vendor named in application code. | MUST |
| FR-ROUTE-002 | Routing MUST first filter the candidate set to providers *capable* of serving the request (required capabilities per FR-ING-004, context-window sufficiency, modality support) before applying any preference policy. An incapable provider MUST never be selected. | MUST |
| FR-ROUTE-003 | The gateway MUST support a **cost-optimized** policy that prefers the cheapest capable candidate, using current per-model pricing from the config/policy store. | MUST |
| FR-ROUTE-004 | The gateway MUST support a **latency-optimized** policy that prefers the lowest-latency capable candidate, informed by observed latency telemetry (FR-OBS), not static assumptions. | MUST |
| FR-ROUTE-005 | The gateway MUST support an **availability-weighted** policy that steers traffic away from candidates whose circuit breaker is open or degraded (FR-FO), and MUST integrate the routing decision with failover so the chosen order is the failover order. | MUST |
| FR-ROUTE-006 | The gateway MUST support a **data-residency / compliance** policy that constrains the candidate set to providers or regions permitted for the principal or request, and MUST treat a residency constraint as a hard filter that no preference policy can override. | MUST |
| FR-ROUTE-007 | Routing policy MUST be expressible per principal (team/product/environment) and per request class, so that a latency-sensitive coding assistant and a cost-sensitive batch pipeline can have opposite policies without code changes. | MUST |
| FR-ROUTE-008 | The gateway MUST record, for every request, which candidates were considered, which was chosen, and why (the deciding policy factor), as structured telemetry, so routing decisions are auditable and explainable. | MUST |
| FR-ROUTE-009 | The gateway SHOULD support weighted / percentage-based splitting and shadow (mirror) routing to a candidate whose response is discarded, to enable safe provider evaluation and migration validation with real traffic. | SHOULD |
| FR-ROUTE-010 | The gateway MAY support quality- or outcome-aware routing signals as an extension; this is explicitly *not* required for the core and is listed among exploratory directions ([README §9](../README.md#9-future-roadmap)). | MAY |

**Notes.** The precedence rule — hard filters (capability, residency) before soft preferences (cost, latency), before availability ordering — is a correctness requirement, not a design detail, and is owned by [08-routing-engine](08-routing-engine.md). FR-ROUTE-006 is what makes the regulated-workload use case ([README §10](../README.md#10-example-production-use-cases)) enforceable centrally rather than by trusting each team.

### 2.3 Caching (FR-CACHE)

Caching removes billable, redundant provider calls. Its requirements are dominated by a single tension: the cheapest call is the one you do not make, but a wrong cache hit returns a confidently incorrect answer, which is worse than a miss. Correctness controls are therefore first-class requirements, not caveats.

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-CACHE-001 | The gateway MUST support **exact-match** caching keyed on the canonical request (including model/capability, all parameters that affect output, and principal-scoping per FR-CACHE-006). An exact-match hit MUST return a byte-equivalent prior response without a provider call. | MUST |
| FR-CACHE-002 | The gateway MUST support **semantic** caching that can serve a stored response for a request judged semantically equivalent to a prior one, subject to a configurable similarity threshold and the correctness controls below. | SHOULD |
| FR-CACHE-003 | Cache lookup MUST occur on the request path after normalization and before routing, and a hit MUST short-circuit routing and provider dispatch entirely. | MUST |
| FR-CACHE-004 | The gateway MUST honor a per-request and per-policy **cacheability declaration**. Requests marked non-cacheable (or requiring freshness/non-determinism) MUST NOT be served from cache and MUST NOT be written to cache. | MUST |
| FR-CACHE-005 | Semantic caching MUST NOT be applied when the request's sampling configuration implies non-determinism is required, nor when the policy for that principal/request class disables it. When in doubt, the gateway MUST prefer a miss over a semantic hit. | MUST |
| FR-CACHE-006 | Cache entries MUST be scoped so that one principal cannot receive another principal's cached response unless a cache scope is *explicitly* configured as shared. The default MUST be non-shared. | MUST |
| FR-CACHE-007 | The similarity threshold, TTL, and per-class enable/disable for semantic caching MUST be configurable (FR-CFG) and hot-reloadable, so the correctness/savings trade-off can be tuned without a deploy. | MUST |
| FR-CACHE-008 | The gateway MUST record cache outcome (exact hit / semantic hit / miss / bypass) as telemetry on every request, and MUST attribute the avoided cost of a hit (FR-COST-005), so cache effectiveness is a measured quantity, not an assumption. | MUST |
| FR-CACHE-009 | The gateway MUST support cache invalidation and MUST bound staleness via TTL; it MUST NOT serve an entry past its configured freshness window. | MUST |
| FR-CACHE-010 | Semantic caching MUST be evaluatable against a labeled correctness set so its false-positive rate can be measured against the ceiling in [NFR-CORR-001](#34-correctness-nfr-corr). A semantic cache that cannot be measured MUST NOT be enabled in production. | MUST |

**Notes.** FR-CACHE-005 and FR-CACHE-010 encode the invariant from [01 §11](01-problem-statement.md#11-constraints-and-forces): when correctness and cost savings conflict, correctness wins, and the design must say so. Mechanism (embedding model, index, threshold calibration) is owned by [07-cache-design](07-cache-design.md).

### 2.4 Rate Limiting and Budgets (FR-RL)

The scarce resource is tokens against a shared quota, not request count. These requirements make Scenario B (the batch job that took down the chatbot) structurally impossible rather than merely less likely.

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-RL-001 | The gateway MUST enforce **token-aware** rate limits — limits expressed in tokens and/or cost per unit time — not merely request-count limits, because tokens are the resource that is billed and that exhausts a shared provider quota. | MUST |
| FR-RL-002 | Rate-limit and budget checks MUST occur *before* cache-miss provider dispatch and before any expensive downstream work, so a rejected request is cheap and protects both cost ceilings and shared provider quota. | MUST |
| FR-RL-003 | The gateway MUST enforce **budgets** scoped per team, per product, and per environment, with a defined hierarchy (e.g. an environment budget bounds the sum of its products'), configurable via the policy store. | MUST |
| FR-RL-004 | Because token count is *estimated* before a call and *known* only after, the gateway MUST reserve an estimate before dispatch and reconcile against actual usage after completion, so that budgets converge to true consumption. The estimation and reconciliation MUST be defined such that overspend is bounded (see [NFR-CORR-002](#34-correctness-nfr-corr)). | MUST |
| FR-RL-005 | The gateway MUST enforce limits and budgets consistently across a fleet of stateless instances (INV-2), such that limits apply to aggregate traffic, not per-instance traffic. | MUST |
| FR-RL-006 | Limit and budget breaches MUST produce a structured, retryable-or-not error that communicates *which* limit was hit and, where safe, a retry hint, so a caller can react correctly. | MUST |
| FR-RL-007 | The gateway MUST isolate principals: one principal's consumption MUST NOT be able to exhaust another principal's configured allocation. Shared upstream quota MUST be governed centrally so that a well-behaved product is not starved by a misbehaving one. | MUST |
| FR-RL-008 | The gateway SHOULD support a distinct, tighter limiting posture for the upstream provider quota itself (protecting the shared account) separately from per-principal budgets, so the gateway can shed load before a provider returns 429s. | SHOULD |
| FR-RL-009 | Budget state and remaining allowance MUST be observable in near real time (FR-OBS, FR-COST), so a team can see it is approaching a ceiling before it hits one. | MUST |
| FR-RL-010 | Budget-exhaustion behavior MUST be a declared policy per principal — hard-reject vs. degrade (e.g. route to a cheaper model) vs. alert-and-allow — and MUST NOT be an implicit default. | SHOULD |

**Notes.** FR-RL-004 and FR-RL-005 are the hard part and the reason this is "a distributed-systems problem wearing a rate-limiter costume" ([README §8.3](../README.md#8-key-engineering-challenges)). The consistency-vs-latency trade-off in shared counters is owned by [09-rate-limiter](09-rate-limiter.md); the overspend bound it must hit is [NFR-CORR-002](#34-correctness-nfr-corr).

### 2.5 Streaming (FR-STREAM)

Streaming is a different concurrency model, not "the response in pieces." These requirements make it a first-class path with correct cancellation, backpressure, and mid-stream failure handling — the answer to Scenario D (the streaming cancellation leak).

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-STREAM-001 | The gateway MUST support streaming responses end-to-end over SSE (or an equivalent canonical streaming transport), emitting provider tokens to the caller incrementally as they arrive. | MUST |
| FR-STREAM-002 | Streaming events MUST be normalized to canonical stream-event shapes (INV-1), so a caller consuming a stream cannot tell which provider produced it. | MUST |
| FR-STREAM-003 | When a caller cancels or disconnects, the gateway MUST propagate cancellation upstream and stop consuming (and stop paying for) provider tokens promptly. It MUST NOT continue draining a provider stream whose result no one will read. | MUST |
| FR-STREAM-004 | The gateway MUST handle **backpressure**: if the caller reads slower than the provider writes, the gateway MUST NOT buffer without bound. It MUST apply a bounded buffering / flow-control policy. | MUST |
| FR-STREAM-005 | On mid-stream provider failure (the stream dies after emitting partial content), the gateway MUST NOT transparently retry against another provider in a way that duplicates or silently loses already-delivered content. It MUST surface a well-defined partial-failure signal to the caller and record it. | MUST |
| FR-STREAM-006 | Token accounting for streamed responses MUST be incremental — usage and cost MUST be metered as tokens flow (or reconciled at stream end), not assumed to be zero because no single final usage object was returned. | MUST |
| FR-STREAM-007 | Cache interaction with streaming MUST be defined: a streamed response MAY be assembled and written to cache on successful completion, but a partial/cancelled stream MUST NOT be cached. | MUST |
| FR-STREAM-008 | The gateway MUST enforce timeouts on streams, distinguishing time-to-first-token from inter-token stall, so a stalled stream is detected and terminated rather than hanging a connection indefinitely. | SHOULD |

**Notes.** FR-STREAM-005 is where failover (FR-FO) and streaming collide: once bytes are on the wire to the caller, transparent retry is unsafe. This boundary is owned jointly by [10-streaming](10-streaming.md) and [11-failover](11-failover.md).

### 2.6 Reliability: Retries, Timeouts, Circuit Breaking, Failover (FR-FO)

One correct, shared implementation of the reliability primitives, applied uniformly. This is the answer to Scenario A (the retry storm that extended an outage) and Scenario F (silent quality degradation). Provider adapters live here: they translate to a vendor's wire format (with FR-ING) and wrap the call in these primitives.

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-FO-001 | The gateway MUST implement bounded retries with exponential backoff and jitter. Retry attempts MUST be capped, and MUST NOT be applied to non-retryable errors (e.g. a 4xx contract error is not retried). | MUST |
| FR-FO-002 | The gateway MUST implement per-workload **timeout tiers** (e.g. interactive vs. batch), so a single global timeout is not imposed on workloads with opposite timeout economics. | MUST |
| FR-FO-003 | The gateway MUST implement a **per-provider circuit breaker** that opens when a provider's error/latency signals cross configured thresholds, halts traffic to a known-bad provider, and probes for recovery before closing. Retries MUST be gated by circuit state so they stop when the provider is known-down. | MUST |
| FR-FO-004 | The gateway MUST support policy-driven **failover** to the next candidate provider (in the routing order, FR-ROUTE-005) when the primary is failed, degraded, or circuit-open, without the calling application being aware failover occurred. | MUST |
| FR-FO-005 | Failover MUST respect idempotency and effect safety: a request with non-idempotent effects, or a streaming response that has already delivered content (FR-STREAM-005), MUST NOT be blindly re-issued in a way that duplicates work or output. | MUST |
| FR-FO-006 | The gateway MUST classify provider failures by type — rate-limit (429), transient server error, timeout, silent truncation, elevated latency without error, region outage — because the correct reaction differs per type, and a misclassification either masks a real problem or triggers unnecessary failover. | MUST |
| FR-FO-007 | Retry and failover behavior MUST be coordinated across the fleet enough to avoid a synchronized retry storm amplifying a provider blip into an outage (Scenario A). Aggregate provider-bound load under failure MUST be bounded. | MUST |
| FR-FO-008 | The gateway MUST implement **load shedding**: under overload or when protecting a shared quota, it MUST reject or degrade at the edge (cheaply) rather than accept work it cannot serve. | SHOULD |
| FR-FO-009 | Timeout, retry, and circuit-breaker parameters MUST be configurable per provider and per workload class via the policy store (FR-CFG) and hot-reloadable, so reliability posture is tuned without a deploy. | MUST |
| FR-FO-010 | Every retry, circuit state transition, and failover event MUST be emitted as telemetry (FR-OBS) with cause classification, so operators can distinguish "provider is erroring" from "provider is quietly degrading." | MUST |

**Notes.** FR-FO-003, FR-FO-004, and FR-FO-006 are owned respectively by [12-circuit-breaker](12-circuit-breaker.md), [11-failover](11-failover.md), and the failure-classification design shared between failover and [14-security](14-security.md). The through-line is that failover must be *correct*, not merely *present* ([README §8.4](../README.md#8-key-engineering-challenges)).

### 2.7 Observability (FR-OBS)

High-cardinality telemetry on every request, cheap to emit and affordable to store, so organizational questions ("why did cost spike?", "who degraded p99 for everyone?") have answers from data rather than archaeology. Answers Scenario C and Scenario F.

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-OBS-001 | The gateway MUST emit structured logs, metrics, and traces for every request, correlatable by the request ID from FR-ING-010. | MUST |
| FR-OBS-002 | Telemetry MUST carry the cardinality needed to answer operational and financial questions: per team, product, environment, model, provider, cache outcome, routing decision, and failure class. | MUST |
| FR-OBS-003 | The gateway MUST record latency broken down by pipeline stage (ingress/auth, rate-limit, cache, routing, provider) and end-to-end, so the gateway's own added latency (NFR-LAT) is separable from provider time. | MUST |
| FR-OBS-004 | The gateway MUST emit cost telemetry (tokens and currency) per request, joined to the principal, as first-class signal — not reconstructed later from provider invoices (FR-COST). | MUST |
| FR-OBS-005 | The gateway MUST emit distributed traces spanning ingress through provider response (including retries and failover hops) so a single slow or failed request is diagnosable end-to-end. | MUST |
| FR-OBS-006 | The gateway MUST expose health and readiness signals and key operational metrics (throughput, error rate, saturation, circuit states) suitable for alerting and dashboards. | MUST |
| FR-OBS-007 | Telemetry emission MUST NOT materially degrade request-path latency (it is subject to NFR-LAT) and MUST degrade gracefully: a telemetry backend outage MUST NOT take down the request path. | MUST |
| FR-OBS-008 | Logs MUST support redaction/exclusion of prompt and completion content per policy (FR-SEC), so observability does not become a data-governance liability. | MUST |
| FR-OBS-009 | The gateway SHOULD emit signals sufficient to detect *silent* degradation (elevated latency without elevated error rate, truncation, quality drift) in aggregate, since no single caller can see it (Scenario F). | SHOULD |
| FR-OBS-010 | Telemetry SHOULD be emitted in an open, vendor-neutral format (e.g. OpenTelemetry semantics) so it aggregates into existing pipelines without bespoke per-application instrumentation. | SHOULD |

**Notes.** Owned by [13-observability](13-observability.md). FR-OBS-008 is the seam between observability and security: the same content that answers "why did quality drop?" is also the organization's most sensitive data.

### 2.8 Cost Metering and Attribution (FR-COST)

Cost is a request-time problem, not a reporting problem: attribution requires capturing caller identity *on the request*, and none of it can be reconstructed after the fact. Answers Scenario C and the cost dimension of Scenario B. The gateway produces attributable cost telemetry; it is explicitly **not a billing system** ([README §4](../README.md#4-non-goals)).

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-COST-001 | The gateway MUST meter every request in tokens (input and output) and in currency, using the price of the selected model at the time of the call from the policy store. | MUST |
| FR-COST-002 | Every metered unit of spend MUST be attributable to a principal (team, product, environment) captured at request time, so attribution never depends on after-the-fact reconstruction. | MUST |
| FR-COST-003 | Cost telemetry MUST be available in near real time, so budget state (FR-RL-009) and spend questions are answerable within operational timeframes, not at month-end. | MUST |
| FR-COST-004 | The gateway MUST meter streamed responses correctly and incrementally (FR-STREAM-006), including tokens consumed for requests later cancelled. | MUST |
| FR-COST-005 | The gateway MUST record **avoided** cost on cache hits (FR-CACHE-008), so cache savings are a measured, attributable quantity rather than an estimate. | MUST |
| FR-COST-006 | Pricing data MUST be sourced from configuration (FR-CFG) and versioned, so a price change is a config update and historical cost remains computed at the price that applied when the call was made. | MUST |
| FR-COST-007 | Cost metering MUST reconcile estimated vs. actual token usage (FR-RL-004) so that reported spend converges to true provider-billed consumption within a bounded error. | MUST |
| FR-COST-008 | The gateway MUST expose cost data in a form finance/FinOps systems can consume (export or query), feeding downstream systems without becoming one. | SHOULD |

**Notes.** Owned by [15-cost-tracking](15-cost-tracking.md). FR-COST-006's "price at time of call" rule is what keeps historical cost correct across pricing changes and is easy to get wrong.

### 2.9 Security, Secrets, and Multi-Tenancy (FR-SEC)

Centralized key custody is a security requirement, not a convenience (concern 4.4). Multi-tenancy isolation is what makes per-team budgets and caches safe to share infrastructure.

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-SEC-001 | The gateway MUST authenticate callers via API keys and resolve each to a principal (FR-ING-005). It MUST support per-key scoping (which models, providers, budgets, and policies a key may use). | MUST |
| FR-SEC-002 | Provider credentials MUST be held centrally in a dedicated secret store, never distributed to or held by calling applications, so key custody is single-sourced and a compromised key can be confidently and completely revoked. | MUST |
| FR-SEC-003 | Provider secrets MUST support rotation without downtime and without a code change in any calling application. | MUST |
| FR-SEC-004 | Secrets MUST NOT appear in logs, traces, error messages, cache keys, or any telemetry, in plaintext, ever. | MUST |
| FR-SEC-005 | The gateway MUST isolate tenants (principals): one tenant MUST NOT be able to read another tenant's cached responses (FR-CACHE-006), consume another's budget (FR-RL-007), or observe another's telemetry or prompt/completion content. | MUST |
| FR-SEC-006 | The gateway MUST support redaction/handling policies for prompt and completion content (PII, sensitive data) governing what is logged, cached, and retained (FR-OBS-008), configurable per principal. | MUST |
| FR-SEC-007 | Client-to-gateway and gateway-to-provider transport MUST be encrypted, and sensitive stored state (cache content, secrets, telemetry containing content) MUST be encryptable at rest. | MUST |
| FR-SEC-008 | The gateway MUST support revoking a caller's API key immediately, halting that principal's access without a redeploy. | MUST |
| FR-SEC-009 | The gateway SHOULD produce an audit trail of privileged actions (policy changes, secret rotation, key revocation) sufficient for security review. | SHOULD |
| FR-SEC-010 | Content-retention windows for logs, traces, and cache MUST be configurable per policy so the organization can satisfy its data-governance and compliance obligations (see [NFR-SEC-004](#35-security-and-data-governance-nfr-sec)). | MUST |

**Notes.** Owned by [14-security](14-security.md). Residency enforcement is FR-ROUTE-006; this group governs custody, isolation, and content governance.

### 2.10 Configuration and Policy (FR-CFG)

The resolution of the central-control-vs-team-autonomy tension: central policy delivered as configuration and self-service, so the gateway is not a ticket queue. This is also what makes provider migration a config change (Scenario E) rather than a code migration.

| ID | Requirement | Keyword |
|----|-------------|---------|
| FR-CFG-001 | All policy — routing, caching, rate limits, budgets, timeouts, retries, circuit-breaker thresholds, pricing, residency, redaction, and retention — MUST be expressed as configuration in a dedicated policy store, not hard-coded in the request path. | MUST |
| FR-CFG-002 | Policy changes MUST be applyable via **hot reload** without restarting or redeploying gateway instances, and within a bounded propagation time ([NFR-OPS-002](#36-operability-nfr-ops)). | MUST |
| FR-CFG-003 | Adding, removing, or switching a provider for a workload MUST be achievable as a configuration change (candidate set + routing policy), with no application code change (INV-1, FR-ING-004). | MUST |
| FR-CFG-004 | Configuration MUST be validated before it takes effect; an invalid policy MUST be rejected at apply time and MUST NOT be able to put the request path into an undefined state. | MUST |
| FR-CFG-005 | Configuration MUST be versioned and auditable (who changed what, when), and MUST support rollback to a prior known-good version. | MUST |
| FR-CFG-006 | Policy MUST be scopeable hierarchically (global → environment → product → team → key) with a well-defined precedence and override model, so central defaults and team-level specifics coexist predictably. | MUST |
| FR-CFG-007 | The gateway MUST fail safe on config-source unavailability: it MUST continue operating on the last known-good configuration rather than failing the request path when the policy store is briefly unreachable. | MUST |
| FR-CFG-008 | Configuration changes SHOULD be rollout-safe: support for staged rollout (e.g. canary scope, percentage) so a risky policy change can be validated on a slice of traffic before global application. | SHOULD |

**Notes.** Owned by [04-system-design](04-system-design.md) (config/policy store) with per-domain schemas defined in each component doc. FR-CFG-003 is the requirement that operationalizes the entire provider-abstraction thesis.

---

## 3. Non-Functional Requirements

Non-functional requirements state *how well*, with a concrete, testable target wherever one can be stated. **Every number below is a design target to be validated against a running system in Phase 1 and beyond, not a measured result.** Phase 0 has no implementation; these targets exist to make later validation objective and to constrain the design now. Where a target proves wrong under measurement, it is revised via a decision record, not silently abandoned.

### 3.1 Latency (NFR-LAT)

The gateway adds a hop. If that hop is expensive, teams route around it and the platform dies ([README §8.6](../README.md#8-key-engineering-challenges)). The overhead must be low enough that routing through the gateway is a non-decision.

| ID | Target | Rationale |
|----|--------|-----------|
| NFR-LAT-001 | Gateway-internal added latency (excluding provider time and excluding semantic-embedding compute, accounted separately) SHOULD be **≤ ~3 ms p50** and **≤ ~15 ms p99** on a cache miss. | The miss-path work — auth (key→principal lookup), a token-aware limit check, normalization, a routing table evaluation — is either in-memory or a single low-latency round trip to shared state. None is inherently expensive; the p99 budget absorbs one shared-state round trip and GC/scheduling tails. Against a provider RTT of hundreds of milliseconds to seconds, single-digit-ms overhead is a small single-digit percentage of end-to-end latency — small enough to be a non-decision. |
| NFR-LAT-002 | Exact-cache-hit responses SHOULD return in **≤ ~10 ms p99** total, since a hit skips routing and all provider work. | A hit is a keyed lookup plus serialization; it should be dramatically faster than any provider call, which is most of the cache's value. |
| NFR-LAT-003 | Semantic-cache candidate evaluation (embedding + similarity search) is budgeted **separately** and SHOULD be bounded (target on the order of tens of ms) and applied only where policy enables it, because embedding compute is real work that must not silently inflate the FR-CACHE path for everyone. | Semantic lookup trades latency for avoided provider cost; the trade is only worth it when the provider call it avoids is much more expensive than the lookup. The budget keeps that inequality true. |
| NFR-LAT-004 | Streaming **time-to-first-token** overhead added by the gateway SHOULD be within the NFR-LAT-001 budget; the gateway MUST NOT buffer a stream in a way that converts a streaming response into a non-streaming one. | For interactive workloads, time-to-first-token is the perceived latency; the gateway must be transparent to it. |
| NFR-LAT-005 | Per-stage latency MUST be independently measurable (FR-OBS-003) so these budgets are validated per stage, not just end-to-end. | A budget you cannot attribute to a stage is a budget you cannot defend or regress-test. |

### 3.2 Availability (NFR-AVAIL)

Two distinct availabilities matter and must not be conflated: the gateway's own control-plane availability, and the *effective* inference availability the gateway delivers to applications by failing over across providers.

| ID | Target | Rationale |
|----|--------|-----------|
| NFR-AVAIL-001 | The gateway request plane SHOULD target **≥ 99.95%** availability. | The plane is stateless (INV-2) and horizontally replicated, so instance failure is absorbed by peers; the realistic limits are shared-state dependencies and rollout safety, not the plane itself. This is a starting target to validate, not a contractual SLO. |
| NFR-AVAIL-002 | The gateway MUST deliver **effective inference availability higher than any single provider's**, by failing over across independent providers (FR-FO-004). | This is the core availability argument: if two providers fail independently, the probability both are unavailable is far lower than either alone. Failover is what turns "provider had a bad hour" into a non-event for the application (Scenario A, F). |
| NFR-AVAIL-003 | No single provider's failure or degradation MUST produce a user-facing outage for a workload that has a configured failover candidate. | Direct restatement of goal G3; the acceptance test is a provider blackhole exercise with the application observing no error. |
| NFR-AVAIL-004 | The gateway MUST degrade gracefully when a *dependency* (cache, policy store, telemetry backend) is unavailable: serve on last-known-good config (FR-CFG-007), treat cache-down as a miss, and never let a telemetry outage fail the request path (FR-OBS-007). | A load-bearing component must fail open on its non-critical dependencies and fail safe on its critical ones; the design must classify which is which. |
| NFR-AVAIL-005 | Shared-state services on the critical path (rate-limit counters, secret store) MUST themselves be replicated/HA, since the stateless plane's availability is bounded by theirs. | Statelessness moves the availability problem into the state tier; it does not remove it. |

### 3.3 Scalability and Throughput (NFR-SCALE)

| ID | Target | Rationale |
|----|--------|-----------|
| NFR-SCALE-001 | The request plane MUST scale **horizontally and near-linearly** by adding stateless instances, with no instance holding request-spanning state (INV-2). | Any-instance-serves-any-request is what makes capacity a function of replica count, and instances freely disposable. |
| NFR-SCALE-002 | The gateway MUST sustain the target production request rate (to be set per deployment; the design MUST NOT contain an architectural throughput ceiling below the largest example workload in [README §10](../README.md#10-example-production-use-cases)) while holding the NFR-LAT budgets. | Throughput that violates the latency budget is not throughput; the two targets are validated jointly. |
| NFR-SCALE-003 | The shared-state tier (cache, budget counters, config) MUST be identified as the scaling ceiling and MUST be independently scalable, because it — not the stateless plane — is where throughput saturates first. | Naming the real bottleneck early is what keeps the "just add replicas" story honest. |
| NFR-SCALE-004 | Streaming connections MUST scale to the target concurrent-stream count without per-connection cost (buffers, threads) that makes concurrency prohibitively expensive. | Streaming workloads are connection-bound, not request-rate-bound; they stress a different axis than NFR-SCALE-002. |
| NFR-SCALE-005 | Per-request memory and CPU overhead MUST be bounded and roughly constant with respect to fleet size, so cost-to-serve scales with traffic, not with the number of instances. | Overhead that grows with fleet size caps horizontal scaling regardless of NFR-SCALE-001. |

### 3.4 Correctness (NFR-CORR)

Correctness floors are where cost-optimization requirements are prevented from trading away accuracy. When a floor conflicts with a savings target, the floor wins (INV / [01 §11](01-problem-statement.md#11-constraints-and-forces)).

| ID | Target | Rationale |
|----|--------|-----------|
| NFR-CORR-001 | Semantic-cache **false-positive rate** (serving a stored response for a request that was not actually equivalent) MUST be held below a small, explicit ceiling — target **≤ 0.1%** — measured against a labeled evaluation set (FR-CACHE-010). Exact-match caching MUST have a **zero** false-positive rate by construction. | A wrong cache hit is a confidently wrong answer, worse than a miss. The ceiling is what makes semantic caching honest; a semantic cache whose false-positive rate is unmeasured MUST NOT run in production. The specific number is a starting target to calibrate against real data. |
| NFR-CORR-002 | Token-budget **overspend** past a limit MUST be bounded — target within **one in-flight reservation window / ≤ ~2%** of the limit — given estimate-before / reconcile-after accounting (FR-RL-004) across the stateless fleet. | Perfectly consistent distributed counters are too slow for the request path; the design accepts bounded, quantified overshoot rather than unbounded overspend or prohibitive latency. The bound is the contract. |
| NFR-CORR-003 | Response fidelity: a successful canonical response MUST faithfully represent the provider's output; any lossy degradation (FR-ING-006) MUST be explicit, declared, and surfaced in metadata — never silent. | Silent semantic alteration would make the abstraction untrustworthy and defeat FR-ING-002. |
| NFR-CORR-004 | Cost figures MUST reconcile to provider-billed reality within a bounded error (FR-COST-007), and the error MUST be measurable. | Attribution that does not sum to the invoice is not attribution; the reconciliation bound makes the claim testable. |
| NFR-CORR-005 | Failover and retry MUST NOT duplicate non-idempotent effects or corrupt an in-flight stream (FR-FO-005, FR-STREAM-005); "at-most-once for effectful, already-delivered content" is the correctness floor. | Availability gained by unsafe retry is not a gain; correctness constrains how failover may be implemented. |

### 3.5 Security and Data Governance (NFR-SEC)

| ID | Target | Rationale |
|----|--------|-----------|
| NFR-SEC-001 | Provider secrets MUST be single-sourced in a dedicated store and MUST NEVER leave it in plaintext onto the request path, into logs, or into caller processes (FR-SEC-002/004). Compromise of a caller MUST NOT expose provider credentials. | Centralized custody is the whole security argument for concern 4.4; it is a hard floor, not a target to approximate. |
| NFR-SEC-002 | Tenant isolation MUST be enforced by construction such that cross-tenant data exposure (cache, budget, telemetry, content) is not merely unlikely but structurally prevented (FR-SEC-005). | Multi-tenant infrastructure that only probabilistically isolates tenants is not multi-tenant infrastructure. |
| NFR-SEC-003 | All transport MUST be encrypted; sensitive state at rest MUST be encryptable; the default posture MUST be least-privilege (FR-SEC-007). | Prompts and completions are frequently the organization's most sensitive data ([README §7](../README.md#7-why-companies-build-this-internally)); the trust boundary must be tight by default. |
| NFR-SEC-004 | Content retention MUST be governable: retention windows for logged/cached prompt and completion content MUST be configurable and enforced (FR-SEC-010), so the gateway can satisfy data-governance and compliance obligations rather than becoming a liability. | Observability's appetite for content and governance's need to limit it are in tension; retention policy is the resolution and must be a first-class, enforced control. |
| NFR-SEC-005 | Key revocation and secret rotation MUST take effect within a bounded, short propagation time, with no redeploy (FR-SEC-003/008). | A credential you cannot promptly and completely revoke is a credential you cannot trust; bounded revocation time makes the guarantee real. |

### 3.6 Operability (NFR-OPS)

Once every AI feature depends on the gateway, its own failure is catastrophic and its own changes are dangerous ([01 §11](01-problem-statement.md#11-constraints-and-forces)). Being safe to run and safe to change is a first-order constraint.

| ID | Target | Rationale |
|----|--------|-----------|
| NFR-OPS-001 | Behavior MUST be governed by configuration over code (FR-CFG-001): routing, limits, budgets, reliability, and pricing change without a deploy. | Config-over-code is what lets the platform team ship org-wide change once, for everyone, without touching product code — the leverage argument. |
| NFR-OPS-002 | Policy hot-reload MUST propagate to the fleet within a bounded time — target on the order of **seconds** — and the propagation time MUST be observable. | A control plane whose changes take unbounded time to apply cannot be operated under pressure; the bound is what makes it usable in an incident. |
| NFR-OPS-003 | Rollouts of the gateway itself and of policy MUST be **safe**: staged/canary, observable, and reversible (rollback for both binary and config, FR-CFG-005/008). | Safe rollout is the mitigation for the load-bearing-component risk; a change you cannot stage or reverse is a change you cannot safely make. |
| NFR-OPS-004 | Failure modes MUST be explicit and reason-about-able: clear, classified errors (FR-FO-006), documented degradation behavior (NFR-AVAIL-004), and health signals (FR-OBS-006), such that an on-call engineer can diagnose under pressure at 3 a.m. | An operable system is one whose failures are legible; opacity in a load-bearing component is itself an outage risk. |
| NFR-OPS-005 | The gateway MUST be diagnosable end-to-end for a single request (request ID correlation, distributed traces, per-stage timing: FR-ING-010, FR-OBS-003/005). | "Why was this one request slow/failed?" must be answerable from telemetry, not by adding logging and waiting for a recurrence. |
| NFR-OPS-006 | Backward-compatible contract evolution (FR-ING-008) MUST allow the gateway to change without a lockstep client migration. | A load-bearing contract that cannot evolve without coordinating every client re-creates the migration problem the gateway exists to eliminate. |

---

## 4. Requirement Priorities and Phase Mapping

Priorities use MoSCoW **for the Phase-1 minimum viable gateway (MVP)** and a phase column tying each group to the dependency-sequenced roadmap in [16-roadmap](16-roadmap.md) (mirroring [README §9](../README.md#9-future-roadmap)). The sequencing is by dependency and risk, not feature attractiveness: earlier phases establish the invariants later phases depend on.

- **Must** — without it there is no gateway; it is in the MVP.
- **Should** — high value, delivered in its roadmap phase, not required for the MVP to be coherent.
- **Could** — desirable, delivered opportunistically or later in its phase.
- **Won't (now)** — explicitly deferred; see [§5](#5-out-of-scope-requirements) for hard non-goals (distinct from deferrals).

| Requirement group | Representative IDs | MoSCoW (for MVP) | Delivering phase |
|-------------------|--------------------|------------------|------------------|
| Ingress, contract, provider abstraction | FR-ING-001..007, 010 | Must | Phase 1 (contract, single provider), Phase 2 (multi-provider translation) |
| Streaming | FR-STREAM-001..006 | Must | Phase 1 (core streaming), refined Phase 3 (failover interaction) |
| Observability | FR-OBS-001..007 | Must | Phase 1 (spine), extended every later phase |
| Security & secrets (custody, isolation, transport) | FR-SEC-001..005, 007..008 | Must | Phase 1 |
| Config & policy (store, hot reload, provider-as-config) | FR-CFG-001..007 | Must | Phase 1 (foundation), deepened Phase 7 |
| Provider adapters (2nd/3rd provider) | FR-ING-002, FR-FO adapters | Must (for the thesis) | Phase 2 |
| Reliability: retries, timeouts, circuit breakers, failover | FR-FO-001..010 | Should (Must by Phase 3) | Phase 3 |
| Cost metering & attribution | FR-COST-001..007 | Should (Must by Phase 4) | Phase 4 |
| Token-aware rate limiting & budgets | FR-RL-001..009 | Should (Must by Phase 4) | Phase 4 |
| Exact-match caching | FR-CACHE-001, 003..004, 006, 008..009 | Should | Phase 5 (exact first) |
| Semantic caching + correctness controls | FR-CACHE-002, 005, 007, 010 | Could | Phase 5 (after exact) |
| Intelligent routing (cost/latency/capability/availability/residency) | FR-ROUTE-001..008 | Should (capability filter is Must once multi-provider) | Phase 6 (informed by Phase 3–4 telemetry) |
| Shadow/weighted routing, quality-aware routing | FR-ROUTE-009, 010 | Could / Won't-now | Phase 6+ (010 exploratory) |
| Hardening: load shedding, graceful degradation, safe rollout, multi-region | FR-FO-008, FR-CFG-008, NFR-OPS-003 | Should | Phase 7 |
| Contract versioning, OpenAI-compat surface | FR-ING-008, 009 | Could | Phase 1–2 |

Non-functional targets are **cross-cutting and continuous**: NFR-LAT, NFR-AVAIL, NFR-SCALE, NFR-CORR, NFR-SEC, and NFR-OPS are validated from Phase 1 onward and re-validated as each functional phase adds request-path work. A latency budget that held in Phase 1 must be re-proven after caching and routing are added; that is why the budgets are per-stage (NFR-LAT-005).

Two ordering rules are worth stating explicitly because they are counterintuitive:

- **Reliability (Phase 3) precedes cost and caching (Phases 4–5).** "It works" must become "it stays up" before optimization is layered on, because optimizations (cache, cheaper-model routing) are only trustworthy on top of correct failure handling.
- **Routing (Phase 6) is last among the value features** because good routing decisions require the latency, cost, and availability telemetry that Phases 3–5 produce. Routing on guesses is worse than not routing.

---

## 5. Out-of-Scope Requirements

Explicit non-goals keep the project from accreting scope until it becomes the thing it was built to replace. These are **hard** exclusions (distinct from the phase *deferrals* in [§4](#4-requirement-priorities-and-phase-mapping)), restating [README §4](../README.md#4-non-goals) as negative requirements. A feature request that maps to one of these is answered "no" by default, with the burden of proof on the request.

| ID | The gateway MUST NOT | Because |
|----|----------------------|---------|
| OOS-001 | Train, fine-tune, host, or serve model weights. | It is a control/data plane *in front of* inference, not an inference engine. Self-hosted models are *routed to*, not run by, the gateway. |
| OOS-002 | Own prompt templates, chains, agent orchestration, or prompt-composition logic. | It transports and governs calls; it does not compose them. Prompting belongs to the application. |
| OOS-003 | Be an end-user application or chatbot. | Its only consumers are other services; there is no end-user product here. |
| OOS-004 | Be a general-purpose vector database or RAG platform. | It MAY use an embedding store *internally* for semantic caching, but MUST NOT expose a general retrieval platform for applications to build on. |
| OOS-005 | Issue invoices, manage contracts, or reconcile payments. | It produces attributable cost telemetry and feeds finance systems; it is not one (bounds FR-COST-008). |
| OOS-006 | Be a data-labeling, model-evaluation, or experimentation platform. | It may emit data such tools consume; it does not become them. |
| OOS-007 | Be a general-purpose API gateway for arbitrary HTTP traffic. | It is specialized for LLM inference semantics (tokens, streaming, capabilities, provider fallback); it is not a Kong/Envoy replacement. |

These exclusions are load-bearing: several requirements (FR-CACHE's internal embedding use, FR-COST's export, FR-ROUTE's capability model) sit right against a boundary, and the boundary is what stops them from metastasizing into the adjacent product.

---

## 6. Traceability

Every requirement traces backward to a problem in [01-problem-statement](01-problem-statement.md) (by scenario A–F, concern 4.x, or timeline step Tn) and forward to the design document that owns its satisfaction. This table is the audit surface: a requirement group with no upstream problem is scope creep; a Section-5 scenario with no downstream requirement is a gap. The mapping below is at the group level; individual IDs inherit their group's trace unless noted in-line above.

| Requirement group | Traces back to (01 problem / README goal) | Owning design doc(s) |
|-------------------|-------------------------------------------|----------------------|
| FR-ING — ingress, canonical contract, provider abstraction | Scenario E (migration that took two quarters); concern 4.4; §6.1 "just use the SDK"; timeline T5–T6; G1 | [05-api-specification](05-api-specification.md), [06-provider-abstraction](06-provider-abstraction.md) |
| FR-ROUTE — routing policies | Cost dimension §7.2 (unoptimized); Scenario E; residency use case; timeline T5; G2 | [08-routing-engine](08-routing-engine.md) |
| FR-CACHE — exact + semantic caching | Concern 4.6; Scenario C (cache-missable spend); cost dimension §7.2; correctness force §11; G4 | [07-cache-design](07-cache-design.md) |
| FR-RL — token-aware limits & budgets | Concern 4.7; Scenario B (batch job took down chatbot); timeline T3 (shared-quota); cost dimension §7.3; G6 | [09-rate-limiter](09-rate-limiter.md) |
| FR-STREAM — streaming | Concern 4.3; Scenario D (cancellation leak); G8 | [10-streaming](10-streaming.md) |
| FR-FO — retries, timeouts, circuit breaking, failover | Concerns 4.1, 4.2; Scenarios A (retry storm), F (silent degradation); timeline T1; G3, G9 | [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md) |
| FR-OBS — observability | Concern 4.8; Scenarios C, F; G7 | [13-observability](13-observability.md) |
| FR-COST — metering & attribution | Concern 4.5; Scenario C (invoice nobody could explain); cost dimension §7; timeline T4; G5 | [15-cost-tracking](15-cost-tracking.md) |
| FR-SEC — auth, secrets, multi-tenancy | Concern 4.4; timeline T3 (shared account); org dimension §8; G10 | [14-security](14-security.md) |
| FR-CFG — config-driven policy & hot reload | Scenario E; central-vs-autonomy force §11; coordination tax §8; G10 | [04-system-design](04-system-design.md) |
| NFR-LAT | Latency-vs-capability force §11; §8.6 latency budget; "solved" outcome (overhead a non-decision) | [04-system-design](04-system-design.md), all component docs |
| NFR-AVAIL | Scenarios A, F; availability-vs-consistency force §11; G3 | [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md) |
| NFR-SCALE | Framing as a layer §9; stateless-plane invariant; §8.3 distributed state | [04-system-design](04-system-design.md) |
| NFR-CORR | Correctness-vs-cost force §11; concerns 4.6, 4.7; Scenario D | [07-cache-design](07-cache-design.md), [09-rate-limiter](09-rate-limiter.md), [11-failover](11-failover.md) |
| NFR-SEC | Concern 4.4; org/trust-boundary §7 (README); data governance | [14-security](14-security.md) |
| NFR-OPS | Load-bearing-component force §11; §8.8 safe evolution; G10 | [04-system-design](04-system-design.md), [16-roadmap](16-roadmap.md) |

Reverse check — every Section-5 scenario in 01 is covered: **A** → FR-FO, FR-RL, NFR-AVAIL; **B** → FR-RL, FR-SEC (isolation), FR-COST; **C** → FR-COST, FR-CACHE, FR-OBS; **D** → FR-STREAM, FR-COST-004; **E** → FR-ING, FR-CFG-003, FR-ROUTE-009; **F** → FR-OBS-009, FR-FO-006, NFR-AVAIL-002. No scenario is unaddressed and no requirement group lacks an upstream cause.

---

## 7. Acceptance Criteria and Definition of Done

This section defines when the *requirement set* — not the product — is considered complete and correctly specified, and the observable bar each requirement class must clear to be called satisfied.

### 7.1 Definition of done for the requirements set (this document)

The requirements are "done" as a specification when all of the following hold:

- **Bidirectional traceability is complete.** Every FR and NFR appears in [§6](#6-traceability) with a named upstream problem and an owning design document, and every scenario and concern in 01 maps to at least one requirement (the reverse check in §6 passes).
- **Every requirement is individually testable.** Each states an observable behavior or a threshold, not a mechanism, such that a reviewer could in principle write a pass/fail check for it. NFRs carry a concrete target or an explicit "to be set per deployment" with a stated architectural floor.
- **Priorities and phases are assigned.** Every requirement group has a MoSCoW priority for the MVP and a delivering phase consistent with the dependency ordering in [16-roadmap](16-roadmap.md).
- **The invariants are respected.** No requirement, as written, can only be satisfied by violating INV-1 (canonical form is the spine) or INV-2 (stateless request path).
- **Scope boundaries are explicit.** Every hard non-goal in [§5](#5-out-of-scope-requirements) is stated as a negative requirement, and no functional requirement crosses one.

### 7.2 Acceptance bar per requirement class (for the built system)

These are the outcome-level tests each class must pass once implemented, echoing "What 'solved' looks like" ([01 §10](01-problem-statement.md#10-what-solved-looks-like)). They are the checks Phase-N exit criteria in the roadmap will instantiate.

| Class | Accepted when… |
|-------|----------------|
| Provider abstraction (FR-ING) | An application ships an AI feature against the canonical contract and its provider is swapped by config alone (FR-CFG-003), with no client change and no observable difference in a successful response. |
| Routing (FR-ROUTE) | The same request class is demonstrably routed to the cheapest capable model under one policy and the fastest under another, changed by config; a residency-constrained request never leaves its permitted set; every decision is explained in telemetry. |
| Caching (FR-CACHE) | Exact duplicates return from cache with zero false positives; semantic caching's measured false-positive rate is at or below NFR-CORR-001 on the labeled set; non-cacheable requests are provably never cached; cache-hit rate and avoided cost are queryable. |
| Rate limiting & budgets (FR-RL) | A load-generating principal cannot exhaust another principal's allocation (Scenario B reproduced and contained); measured overspend past a budget is within NFR-CORR-002 across a multi-instance fleet. |
| Streaming (FR-STREAM) | A cancelled stream stops upstream token consumption promptly (measured); a mid-stream failure yields a defined partial-failure signal, never a silently duplicated or corrupted answer; streamed tokens are metered incrementally. |
| Reliability (FR-FO) | A provider blackhole exercise produces no user-facing error for a workload with a failover candidate (NFR-AVAIL-003); an induced provider-error burst does not amplify into a retry storm (aggregate provider load stays bounded); circuit transitions and failovers are all in telemetry with cause classification. |
| Observability (FR-OBS) | "Why did cost spike?" and "which principal degraded p99?" are answerable from telemetry alone, per team/product/model/provider/cache-outcome, without adding instrumentation; a telemetry-backend outage does not fail the request path. |
| Cost (FR-COST) | Any unit of spend is attributed to team/product/environment in near real time; reported spend reconciles to provider-billed reality within NFR-CORR-004; cache-avoided cost is measured. |
| Security & tenancy (FR-SEC) | Provider secrets are never present in any log/trace/cache/caller process; a key is revoked and takes effect within the bounded window with no redeploy; cross-tenant data exposure is structurally prevented in a tenancy test. |
| Config & policy (FR-CFG) | A policy change (limit, route, price, timeout) takes effect fleet-wide within seconds with no deploy (NFR-OPS-002); an invalid policy is rejected at apply time; a bad change is rolled back to known-good; the policy store being briefly unreachable does not fail the request path. |
| Non-functional (all NFR) | Each target is validated against the running system with measurements attached, or revised via a decision record with the reason; no NFR is left as an untested assertion once its phase ships. |

### 7.3 Standing gate

Beyond the per-class bar, one gate stands over the whole set and echoes the constraint that keeps every other outcome honest: **the gateway's own overhead (NFR-LAT) must stay low enough that no team has a latency reason to route around it.** If that ceases to hold as functionality is added, the requirement set is not satisfied regardless of how many functional boxes are ticked — because a gateway teams bypass has failed at the one thing that makes it a platform.

---

*Next: [03-high-level-architecture](03-high-level-architecture.md) proposes the layer and pipeline that satisfy these requirements, and [04-system-design](04-system-design.md) details the stateless plane and stateful services behind them. Component requirements are elaborated in their owning documents ([06-provider-abstraction](06-provider-abstraction.md) through [15-cost-tracking](15-cost-tracking.md)); phase sequencing lives in [16-roadmap](16-roadmap.md); and choices made along the way are recorded in [decisions/](decisions/).*
