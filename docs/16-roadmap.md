# 16 — Roadmap

> **Status:** Design phase. This is the authoritative delivery plan for the LLM Inference Gateway. It sequences the work into phases ordered by *dependency and risk*, not by feature attractiveness, and defines for each phase what is in scope, what is deliberately deferred, which requirements and design documents it realizes, and — most importantly — an observable, testable exit criterion. If a proposed piece of work cannot be placed in this plan, or jumps ahead of a phase it depends on, that is a signal to stop and reconcile the plan before writing code.
>
> **Audience:** The team that will implement the gateway, the platform leadership sequencing the investment, and open-source contributors deciding where to plug in. This document assumes you have read [01-problem-statement](01-problem-statement.md) and [02-product-requirements](02-product-requirements.md); it repeatedly ties phases back to the "what solved looks like" outcomes in [01 §10](01-problem-statement.md#10-what-solved-looks-like) and to the requirement targets those outcomes imply.

---

## Table of Contents

1. [Purpose & Sequencing Philosophy](#1-purpose--sequencing-philosophy)
2. [Phase Dependency Graph](#2-phase-dependency-graph)
3. [Requirement & Document Reference Key](#3-requirement--document-reference-key)
4. [Phase 0 — Design](#4-phase-0--design)
5. [Phase 1 — Core Data Plane](#5-phase-1--core-data-plane)
6. [Phase 2 — Multi-Provider Abstraction](#6-phase-2--multi-provider-abstraction)
7. [Phase 3 — Reliability Primitives](#7-phase-3--reliability-primitives)
8. [Phase 4 — Cost & Control](#8-phase-4--cost--control)
9. [Phase 5 — Caching](#9-phase-5--caching)
10. [Phase 6 — Intelligent Routing](#10-phase-6--intelligent-routing)
11. [Phase 7 — Hardening & Operability](#11-phase-7--hardening--operability)
12. [What Each Phase Proves](#12-what-each-phase-proves)
13. [Cross-Cutting Workstreams](#13-cross-cutting-workstreams)
14. [Milestones & Rough Sequencing](#14-milestones--rough-sequencing)
15. [Later / Exploratory Directions](#15-later--exploratory-directions)
16. [Project-Level Success Metrics](#16-project-level-success-metrics)
17. [How to Contribute, Per Phase](#17-how-to-contribute-per-phase)

---

## 1. Purpose & Sequencing Philosophy

A roadmap for infrastructure is not a wish list ordered by excitement. It is a **dependency-resolution problem**: some capabilities are load-bearing for others, and building them out of order means either building on sand or building the same thing twice. This document exists to make that ordering explicit and defensible, so that when there is pressure to pull an attractive feature forward — semantic caching, intelligent routing, the demo-friendly parts — the cost of doing so out of sequence is visible rather than discovered later in production.

The sequencing rests on two organizing principles.

**Principle 1 — Order by dependency, not by attractiveness.** Each phase establishes an *invariant* that later phases consume. The order is forced by the architecture described in [03-high-level-architecture](03-high-level-architecture.md), not chosen for narrative appeal:

- You cannot do **cost-aware routing** (Phase 6) before you have **cost metering** (Phase 4). A router that optimizes for cost needs a trustworthy per-request cost signal to optimize against; without it, "cheapest capable model" is a guess.
- You cannot **fail over** between providers (Phase 3) before you have **more than one provider** behind the canonical contract (Phase 2). Failover to a provider that does not yet exist in the system is untestable.
- You cannot make **caching correct** (Phase 5) before the **canonical contract** is the spine (Phase 1). A cache key computed over a provider-specific wire format caches the wrong thing and cannot be shared across providers; the canonical form is what makes a cache entry meaningful and reusable.
- You cannot build **token-aware rate limiting** (Phase 4) before the request path reliably produces **token counts and caller identity** (Phase 1's observability and normalization), because the limiter meters the very quantities those stages establish.
- You cannot route by **availability** (Phase 6) before you have **circuit-breaker state** (Phase 3) that knows which providers are healthy.

Reading the graph in [§2](#2-phase-dependency-graph) top-to-bottom is reading the forced order.

**Principle 2 — Retire the highest risk earliest.** Within the space the dependency graph leaves open, phases are ordered to **de-risk the core thesis as early as possible**. The central bet of this project is that a canonical contract can sit between applications and heterogeneous providers without either flattening away real capability or leaking vendor specifics upward (the tension named in [01 §11](01-problem-statement.md#11-constraints-and-forces) and challenge [8.1](../README.md#8-key-engineering-challenges)). That bet is tested the moment a *second* provider is put behind the same contract — which is why multi-provider abstraction is **Phase 2**, immediately after the spine exists and long before the more elaborate features that would be wasted effort if the thesis were wrong. Each phase is framed in [§12](#12-what-each-phase-proves) as retiring one specific thesis; a phase that does not de-risk a stated assumption is doing feature work, not foundation work, and should be challenged.

A consequence worth stating plainly, consistent with [01 §3](01-problem-statement.md#3-how-the-problem-emerges-a-timeline): **the gateway is only correct once it eliminates real duplication.** These phases describe how the layer is built, not a mandate to adopt it before the second AI feature or second provider makes it worth adopting. Phase ordering is about build sequence; the adoption inflection (T2–T3 in the problem statement) is a separate, organization-specific decision.

Two workstreams — **observability** ([13-observability](13-observability.md)) and **security** ([14-security](14-security.md)) — are deliberately *not* phases. They are threads present from Phase 1 onward, because a load-bearing component that is instrumented or secured "later" is never adequately instrumented or secured. [§13](#13-cross-cutting-workstreams) explains how they are woven through every phase.

---

## 2. Phase Dependency Graph

Arrows mean *depends on* (the phase at the arrow's tail cannot be completed until the phase at its head is done). The graph is a DAG, and its longest path is the critical path.

```
                         ┌───────────────────────────┐
                         │  Phase 0 — Design          │
                         │  (invariants on paper)     │
                         └─────────────┬─────────────┘
                                       │  the canonical contract,
                                       │  architecture, and ADRs
                                       ▼
                         ┌───────────────────────────┐
                         │  Phase 1 — Core Data Plane │
                         │  spine: ingress, auth,     │
                         │  canonical form, streaming,│
                         │  observability baseline    │
                         └─────────────┬─────────────┘
                                       │  a stable contract + a
                                       │  request path that emits
                                       │  tokens, identity, latency
             ┌─────────────────────────┴───────────────┐
             ▼                                          │
 ┌───────────────────────────┐                          │
 │  Phase 2 — Multi-Provider  │                          │
 │  Abstraction               │   the thesis is tested   │
 │  2nd/3rd adapter, one form │                          │
 └───────┬───────────────┬───┘                          │
         │               │                              │
         │               │        ┌─────────────────────┘
         ▼               │        ▼
 ┌───────────────────────────┐  ┌───────────────────────────┐
 │  Phase 3 — Reliability     │  │  Phase 4 — Cost & Control  │
 │  retries, timeouts,        │  │  token-aware limits,       │
 │  circuit breakers,         │  │  budgets, cost attribution │
 │  policy-driven failover    │  │  (needs P1 tokens/identity;│
 │  (needs ≥2 providers)      │  │   independent of P3)       │
 └───────┬───────────────────┘  └───────┬───────────────────┘
         │                              │
         │   ┌──────────────────────────┘
         │   │        ┌───────────────────────────┐
         │   │        │  Phase 5 — Caching         │
         │   │        │  exact-match, then         │
         │   │        │  semantic w/ safeguards    │
         │   │        │  (needs canonical form P1; │
         │   │        │   cost signal P4 to prove  │
         │   │        │   savings)                 │
         │   │        └───────┬───────────────────┘
         ▼   ▼                │
 ┌───────────────────────────────────────┐
 │  Phase 6 — Intelligent Routing         │
 │  cost / latency / capability /         │
 │  availability policy                   │
 │  needs: capability model (P2),         │
 │         health/breaker state (P3),     │
 │         cost signal (P4),              │
 │         cache-outcome telemetry (P5)   │
 └───────────────────┬───────────────────┘
                     ▼
 ┌───────────────────────────────────────┐
 │  Phase 7 — Hardening & Operability     │
 │  load shedding, graceful degradation,  │
 │  config-driven rollout, multi-region,  │
 │  ops tooling                           │
 └───────────────────────────────────────┘

 Cross-cutting threads (NOT phases), present from Phase 1 onward:
   ═══ Observability (13-observability) ═════════════════════════▶
   ═══ Security       (14-security)     ═════════════════════════▶
```

Notable structure:

- **Phase 4 does not depend on Phase 3.** Cost metering and rate limiting consume the token counts and caller identity that Phase 1 produces; they do not need failover. Phases 3 and 4 can proceed in parallel once Phase 2 lands (Phase 4 strictly needs only Phase 1, but is placed after Phase 2 so cost is attributed per-provider from the start). This is the one place the linear README ordering hides an available parallelism.
- **Phase 6 is the confluence.** Intelligent routing is deliberately last-but-one because a router is only as good as the signals it routes on, and those signals — capability metadata (Phase 2), health/breaker state (Phase 3), a trustworthy cost figure (Phase 4), and cache-outcome telemetry (Phase 5) — are the *outputs* of every phase before it. Routing built earlier would be routing on guesses.
- **Phase 7 wraps everything** because you cannot harden a surface that is still growing. Operability work applied to a moving target is re-done each time the target moves.

---

## 3. Requirement & Document Reference Key

Per-phase sections reference functional requirements (**FR-n**), non-functional requirements (**NFR-n**), goals (**Gn**, from [README §3](../README.md#3-goals)), engineering challenges (**8.x**, from [README §8](../README.md#8-key-engineering-challenges)), and on-call scenarios (**A–F**, from [01 §5](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)). The FR/NFR identifiers below are the conceptual spine; their normative, testable definitions live in [02-product-requirements](02-product-requirements.md), and this roadmap defers to that document where numbers must be exact.

| ID | Requirement (conceptual) | Goal | Primary design doc |
|----|--------------------------|------|--------------------|
| FR-1 | Provider abstraction via a stable canonical contract | G1 | [06-provider-abstraction](06-provider-abstraction.md), [05-api-specification](05-api-specification.md) |
| FR-2 | Policy-driven routing across candidates | G2 | [08-routing-engine](08-routing-engine.md) |
| FR-3 | Automatic, policy-driven failover | G3 | [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md) |
| FR-4 | Exact + semantic caching under correctness rules | G4 | [07-cache-design](07-cache-design.md) |
| FR-5 | Per-request metering + per-team/product/env attribution | G5 | [15-cost-tracking](15-cost-tracking.md) |
| FR-6 | Token-aware rate limiting & budgets | G6 | [09-rate-limiter](09-rate-limiter.md) |
| FR-7 | First-class structured observability | G7 | [13-observability](13-observability.md) |
| FR-8 | Correct streaming (backpressure, cancel, mid-stream failure) | G8 | [10-streaming](10-streaming.md) |
| FR-9 | Shared reliability primitives (retry/timeout/breaker/shed) | G9 | [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md) |
| FR-10 | Operability (config over code, safe rollout, degradation) | G10 | [04-system-design](04-system-design.md) |
| NFR-1 | Added-latency budget (bounded p50/p99 gateway overhead) | — | [04-system-design](04-system-design.md), challenge 8.6 |
| NFR-2 | Availability: survive any single provider's failure | — | [11-failover](11-failover.md) |
| NFR-3 | Tenant isolation: no cross-team capacity/budget bleed | — | [09-rate-limiter](09-rate-limiter.md) |
| NFR-4 | Horizontal scalability via a stateless request path | — | [04-system-design](04-system-design.md) |
| NFR-5 | Near-real-time cost attribution | — | [15-cost-tracking](15-cost-tracking.md) |
| NFR-6 | Cache correctness floor (bounded false-positive rate) | — | [07-cache-design](07-cache-design.md) |
| NFR-7 | Security: centralized secret custody, authn/z, data governance | — | [14-security](14-security.md) |
| NFR-8 | Safe evolution of a load-bearing component | — | [04-system-design](04-system-design.md), challenge 8.8 |

Exit criteria below are written as checklists so a phase's "done" is a shared observation, not an opinion. Numeric targets (latency percentiles, cache-hit rates, false-positive bounds) are stated as *thresholds owned by [02-product-requirements](02-product-requirements.md)*; this document commits to the *shape* of the criterion, not to a number the requirements doc has not yet ratified.

---

## 4. Phase 0 — Design

**Goal / thesis.** Produce a design complete enough that a team can implement Phase 1 without re-litigating fundamentals. The bet is [01 §1](01-problem-statement.md#1-purpose-of-this-document)'s: the expensive mistakes in infrastructure are architectural, and architecture is cheapest to change on paper. *(This is the current phase.)*

**Scope (what's in).** Problem framing ([01-problem-statement](01-problem-statement.md)); functional and non-functional requirements ([02-product-requirements](02-product-requirements.md)); high-level architecture and request lifecycle ([03-high-level-architecture](03-high-level-architecture.md)); the canonical contract and its versioning strategy ([05-api-specification](05-api-specification.md), [06-provider-abstraction](06-provider-abstraction.md)); component-level designs for every downstream concern ([04](04-system-design.md), [07](07-cache-design.md)–[15](15-cost-tracking.md)); and the Architecture Decision Records that pin the load-bearing choices ([decisions/](decisions/)).

**Non-scope (deferred).** No source code. No stack lock-in beyond the *shape* recorded in [README §11](../README.md#11-technology-stack); concrete component selections become ADRs when the consuming phase begins, not before. No premature benchmarking of components not yet chosen.

**Requirements satisfied.** None directly — Phase 0 *defines* FR-1…FR-10 and NFR-1…NFR-8 rather than realizing them. Its output is the specification the rest of the roadmap is measured against.

**Design docs implemented.** All of them, as authored artifacts: [01](01-problem-statement.md)–[15](15-cost-tracking.md) and the [decisions/](decisions/) log.

**Key risks.** Analysis paralysis (design that never converges); and its opposite, false precision (specifying details that should be deferred to the phase that implements them). The mitigation for both is the same: a document is done when a competent implementer could build from it and disagree only on taste, not on substance.

**Exit criteria (definition of done).**

- [ ] Every document [01](01-problem-statement.md)–[15](15-cost-tracking.md) exists and cross-links its siblings and [decisions/](decisions/).
- [ ] The canonical contract ([05](05-api-specification.md)/[06](06-provider-abstraction.md)) is specified precisely enough to normalize at least two real providers on paper, including the hard cases from challenge 8.1 (tool calling, streaming event shapes, token accounting).
- [ ] Every FR/NFR in [02-product-requirements](02-product-requirements.md) has an owning design doc and a stated, testable target.
- [ ] Each load-bearing choice from [01 §11](01-problem-statement.md#11-constraints-and-forces) (latency vs. capability, correctness vs. savings, abstraction vs. fidelity, consistency vs. availability of shared state) has an ADR recording the decision and the cost accepted.
- [ ] A reviewer who did not write the docs can trace every proposed component back to a named failure in [01 §3–§5](01-problem-statement.md#3-how-the-problem-emerges-a-timeline).

---

## 5. Phase 1 — Core Data Plane

**Goal / thesis.** Stand up the spine: a single-provider passthrough that proves the request path — ingress, auth, normalization to canonical form, provider adapter, correct request/response *and* streaming — works end-to-end within the latency budget. The thesis is that the pipeline in [03-high-level-architecture](03-high-level-architecture.md) is real and cheap; if the empty pipeline already blows the added-latency budget, nothing built on top of it will recover.

**Scope (what's in).**
- Ingress: HTTP/SSE termination, request validation, early cheap rejection ([04-system-design](04-system-design.md)).
- Authentication: API key → principal (team, product, environment) — the identity every later phase attributes against ([14-security](14-security.md)).
- Normalization: incoming request → canonical form; canonical response → caller format ([05-api-specification](05-api-specification.md), [06-provider-abstraction](06-provider-abstraction.md)). **One** provider adapter only.
- Streaming as a first-class path — backpressure, cancellation propagation to the upstream, incremental token accounting, mid-stream error surfacing ([10-streaming](10-streaming.md), challenge 8.5).
- The observability baseline: structured logs, metrics, and traces on every request, carrying identity, model, provider, token counts, latency, and outcome ([13-observability](13-observability.md)). This is the substrate Phases 4–6 consume.
- Stateless request path with state (config, secrets) in dedicated stores ([04-system-design](04-system-design.md), invariant from [README §6](../README.md#6-high-level-architecture)).

**Non-scope (deferred).** No second provider (Phase 2). No retries/timeouts/circuit breaking beyond the minimum to not hang forever (Phase 3). No rate limiting or budgets (Phase 4). No cache (Phase 5). No routing policy — the single provider is the route (Phase 6). Deliberately, the system is *not yet reliable or optimized*; it is only *correct and observable*.

**Requirements satisfied.** FR-1 (single-provider slice of the canonical contract), FR-7 (observability baseline), FR-8 (streaming), FR-10 (config-over-code beginnings); NFR-1 (latency budget), NFR-4 (statelessness), NFR-7 (secret custody, authn).

**Design docs implemented.** [03](03-high-level-architecture.md), [04](04-system-design.md), [05](05-api-specification.md), [06](06-provider-abstraction.md) (one adapter), [10](10-streaming.md), [13](13-observability.md), [14](14-security.md).

**What it proves.** That the seam holds and is cheap. See [§12](#12-what-each-phase-proves).

**Key risks.** Streaming cancellation not propagating upstream (Scenario D's waste, re-created inside the gateway); the canonical form being quietly shaped by the one provider it currently talks to, so that Phase 2 discovers it is really a single-vendor format wearing a canonical name; latency overhead already exceeding budget before any real work is added.

**Exit criteria (definition of done).**

- [ ] A request describing intent (chat/completion/embedding) is served end-to-end through the full pipeline against one real provider, in both buffered and streaming modes.
- [ ] Canceling a streaming request (client disconnect) demonstrably stops upstream token consumption — verified by provider-side token accounting, closing Scenario D against ourselves.
- [ ] Added gateway latency (empty of cache/routing/limits) is within the NFR-1 budget owned by [02](02-product-requirements.md), at both p50 and p99, under representative load.
- [ ] Every request emits a structured record with principal, provider, model, prompt/completion token counts, latency, and outcome — queryable in one place ([13](13-observability.md)).
- [ ] No provider API key is present in application config, request logs, or traces ([14](14-security.md)); keys are read from the secret store only.
- [ ] Any gateway instance can serve any request (statelessness verified by killing an instance mid-fleet with no correctness loss) — NFR-4.
- [ ] The canonical schema has an explicit version and a documented compatibility policy ([05](05-api-specification.md)) — NFR-8 groundwork.

---

## 6. Phase 2 — Multi-Provider Abstraction

**Goal / thesis.** Put a second and third provider adapter behind the *same* canonical contract, with no change to the caller-facing form. This is the moment the core thesis is tested against real heterogeneity: tool/function calling, system-prompt handling, divergent streaming event shapes, stop conditions, token accounting, and multimodal inputs (challenge 8.1). If the canonical model is right, adding a provider is writing an adapter; if it is wrong, adding a provider forces a change to the contract and every caller — and we would rather learn that now than in Phase 6.

**Scope (what's in).**
- Two additional provider adapters (e.g., a second hosted provider and a differently-shaped one such as Bedrock or a self-hosted model) translating canonical ⇄ wire in both directions, including streaming events ([06-provider-abstraction](06-provider-abstraction.md)).
- A **capability model**: each provider/model declares what it supports (tool calling, modalities, streaming semantics, context window), and the contract degrades predictably when a capability is absent — the "expose capabilities, degrade predictably" requirement from challenge 8.1. This metadata is a direct input to Phase 6 routing.
- Conformance test suite: the same canonical request run across all adapters must produce responses that are contract-equivalent (not byte-identical), and each provider's hard cases are covered.
- Explicit target selection by configuration (not yet policy): a caller or config names the provider. This is the manual precursor to Phase 6.

**Non-scope (deferred).** No automatic failover between the now-multiple providers (Phase 3 — the providers exist but the gateway does not yet move between them on failure). No *policy* choosing among them (Phase 6). No cost-based preference (Phase 4/6).

**Requirements satisfied.** FR-1 fully (abstraction against real heterogeneity), and the capability-metadata prerequisite for FR-2.

**Design docs implemented.** [06-provider-abstraction](06-provider-abstraction.md) (its central claim), [05-api-specification](05-api-specification.md) (contract stability under a second and third consumer).

**What it proves.** That the abstraction survives contact with heterogeneity — the project's central bet. See [§12](#12-what-each-phase-proves).

**Key risks.** Discovering the canonical form leaks a provider's quirks (contract churn); a capability that resists clean modeling (e.g., divergent tool-calling semantics) forcing either a lossy flattening or a leaky escape hatch — the abstraction-vs-fidelity tension from [01 §11](01-problem-statement.md#11-constraints-and-forces). Better surfaced here, under two or three providers, than under six.

**Exit criteria (definition of done).**

- [ ] Three providers are reachable through one unchanged canonical contract; adding the third required an adapter and capability declaration, **not** a contract change.
- [ ] The conformance suite passes for all adapters on the same canonical inputs, including streaming and at least one hard case per provider (tool calling, stop conditions, token accounting).
- [ ] Switching a workload from one provider to another is a configuration edit with no application code change (the mechanical precondition for Scenario E's resolution, minus the routing intelligence).
- [ ] The capability model is queryable and each provider's supported/unsupported features are declared, ready to feed Phase 6.
- [ ] A capability a caller requests but the target lacks fails predictably and observably, never silently.

---

## 7. Phase 3 — Reliability Primitives

**Goal / thesis.** Turn "it works" into "it stays up." Add the shared, single-correct implementation of retries, timeout tiers, per-provider circuit breakers, and policy-driven failover across the providers Phase 2 established. The thesis is that reliability becomes a property of the platform rather than of each team's glue code (G9), and — critically — that these primitives are implemented *correctly*, because naive versions amplify outages (Scenario A) rather than surviving them.

**Scope (what's in).**
- Bounded retries with exponential backoff and jitter, restricted to retryable errors, coordinated with the breaker so retries stop when a provider is known-down ([11-failover](11-failover.md), challenges 4.1/8.4).
- Timeout tiers keyed to workload class (interactive vs. batch economics), coordinated with retry/idempotency so a fired timeout does not double load and double cost ([04](04-system-design.md), [11](11-failover.md)).
- Per-provider circuit breakers that classify provider heterogeneity in failure — rate-limit responses, silent truncation, elevated latency without errors, region-specific outages (challenge 8.9) — because the correct reaction differs per class ([12-circuit-breaker](12-circuit-breaker.md)).
- Policy-driven failover to the next capable candidate when a provider is degraded, bounded and breaker-gated, and **aware of what has already been delivered** — a stream that emitted half an answer cannot be transparently retried without duplicating or losing content ([11-failover](11-failover.md), challenge 8.4).

**Non-scope (deferred).** No cost- or latency-*optimized* selection of the failover target beyond "next capable candidate" (that intelligence is Phase 6; here failover order is static policy). No load shedding under overload (Phase 7). No routing across candidates for reasons other than failure.

**Requirements satisfied.** FR-3 (failover), FR-9 (reliability primitives); NFR-2 (survive any single provider's failure).

**Design docs implemented.** [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md), and the retry/timeout portions of [04-system-design](04-system-design.md).

**What it proves.** That failover is *correct*, not merely present — the distinction challenge 8.4 insists on. See [§12](#12-what-each-phase-proves).

**Key risks.** A retry policy that re-creates Scenario A (retry storm) inside the gateway itself; a breaker that mistakes a malformed prompt (a per-request 4xx) for a down provider and trips unnecessarily, or misses a silent-quality degradation (Scenario F) and fails to trip at all; failover corrupting an in-flight stream.

**Exit criteria (definition of done).**

- [ ] Injecting a full provider outage causes automatic failover to a capable alternative with no user-facing error — NFR-2, directly closing Scenario A's failure mode.
- [ ] A simulated provider blip does **not** produce a retry storm: aggregate upstream traffic during degradation stays bounded (verified against a load model), proving retries are jittered, capped, and breaker-coordinated.
- [ ] Timeout tiers are configurable per workload class and a fired timeout provably does not double upstream load.
- [ ] The breaker distinguishes at least: hard errors, rate-limit (429), timeout/elevated-latency, and (where detectable) truncated/degraded responses — each mapped to the correct reaction per challenge 8.9.
- [ ] Failover on a streaming request never delivers a duplicated or truncated answer to the caller; the delivered-content boundary is respected.
- [ ] Non-idempotent requests are handled per an explicit, documented policy (no silent double-execution).

---

## 8. Phase 4 — Cost & Control

**Goal / thesis.** Make spend visible, attributable, and controllable at request time. Add token-aware rate limiting, budget enforcement, and per-team/product/environment cost attribution. The thesis, from [01 §7](01-problem-statement.md#7-the-cost-dimension), is that cost is a **data-plane** problem — attribution needs caller identity *on the request*, control needs budget enforcement *before the call* — and cannot be reconstructed from an invoice afterward. This phase depends only on Phase 1 (it consumes the token counts and identity the spine emits) and runs independently of Phase 3.

**Scope (what's in).**
- Per-request metering in tokens and currency, using caller identity (Phase 1) and model price-at-time-of-call, emitted on every request without adding meaningful latency ([15-cost-tracking](15-cost-tracking.md), NFR-1 constraint).
- Cost attribution to team, product, and environment, queryable in near real time ([15-cost-tracking](15-cost-tracking.md), NFR-5).
- Token-aware rate limiting: limits on the resource that is actually scarce (tokens/cost), not request counts, enforced across a stateless fleet via shared low-latency counters — the distributed-consensus problem of challenge 8.3 ([09-rate-limiter](09-rate-limiter.md)). Handles the estimate-before / known-after nature of token counts.
- Budget enforcement: per-team/product ceilings that reject *before* the provider call, giving the cost dimension a hard floor (closing Scenario B's cost half).
- Per-tenant isolation so one team's traffic or budget cannot exhaust another's (NFR-3) — the structural fix for Scenario B.

**Non-scope (deferred).** No cost-*aware routing* — attribution and limits are produced here; using cost to choose a provider is Phase 6. No caching-driven savings yet (Phase 5). No cross-region budget reconciliation (Phase 7).

**Requirements satisfied.** FR-5 (metering/attribution), FR-6 (token-aware limiting); NFR-3 (tenant isolation), NFR-5 (near-real-time attribution).

**Design docs implemented.** [15-cost-tracking](15-cost-tracking.md), [09-rate-limiter](09-rate-limiter.md).

**What it proves.** That the shared, cross-process state problem (rate limits, budgets) is solvable within the latency budget and consistently enough to prevent overspend — the availability-vs-consistency tension from [01 §11](01-problem-statement.md#11-constraints-and-forces). See [§12](#12-what-each-phase-proves).

**Key risks.** The shared-counter consistency/latency tradeoff either overspending (too loose) or adding prohibitive latency (too tight); token *estimation* error before the call causing budget checks to admit or reject wrongly; metering that drifts from the provider's own billing and cannot be reconciled.

**Exit criteria (definition of done).**

- [ ] Every served request produces a cost record attributed to team, product, and environment, visible in near real time (NFR-5) — Scenario C now has an immediate, correct answer.
- [ ] A batch workload cannot exhaust another team's capacity or budget: an isolation test (one tenant saturating its own limit) leaves other tenants unaffected — NFR-3, making Scenario B structurally impossible.
- [ ] Token-aware limits enforce on tokens/cost, not request counts, and hold across a multi-instance fleet (verified with instances added/removed mid-test).
- [ ] A budget ceiling rejects over-budget requests *before* the provider call, cheaply and observably.
- [ ] Metered cost reconciles against provider billing within an agreed tolerance owned by [02](02-product-requirements.md)/[15](15-cost-tracking.md).
- [ ] The added latency of metering + limit checks stays within the NFR-1 budget.

---

## 9. Phase 5 — Caching

**Goal / thesis.** Eliminate redundant provider calls before they are billed — the cheapest call is the one you do not make. Ship exact-match caching first, then semantic caching with correctness safeguards. The thesis, from challenge 8.2, is that caching can be made to **never trade correctness for a cache hit**: a wrong semantic hit returns a confidently incorrect answer, which is worse than a miss. This phase needs the canonical form (Phase 1) so keys are provider-independent and entries reusable, and benefits from the cost signal (Phase 4) to *prove* savings rather than assume them.

**Scope (what's in).**
- Exact-match cache first: canonical-form keys, hot store (Redis-class), correctness rules for what must never be cached (freshness/non-determinism requirements) ([07-cache-design](07-cache-design.md)).
- Semantic cache: embedding similarity with a tuned threshold and an honest false-positive treatment, gated by a correctness floor (NFR-6) — "reset my password" ≈ "how do I change my password" only when the risk is bounded ([07-cache-design](07-cache-design.md), challenge 8.2).
- Cache-outcome telemetry on every request (hit/miss/semantic-hit, similarity score) feeding [13-observability](13-observability.md) and, later, Phase 6 routing.
- Determinism/freshness policy: requests marked must-not-cache bypass the cache entirely.

**Non-scope (deferred).** No cache *warming* (pre-populating expected entries) — explicitly an exploratory direction ([§15](#15-later--exploratory-directions)), not committed here. No routing decisions based on cache state (Phase 6). Semantic caching ships only *after* exact-match is proven, never as the first cut.

**Requirements satisfied.** FR-4 (caching under correctness rules); NFR-6 (bounded false-positive rate).

**Design docs implemented.** [07-cache-design](07-cache-design.md).

**What it proves.** That semantic caching can be operated with a measured, bounded false-positive rate — that the correctness floor holds. See [§12](#12-what-each-phase-proves).

**Key risks.** Semantic false positives returning confidently wrong answers (the failure that makes this the most dangerous phase); a similarity threshold tuned to a benchmark that does not match production distribution; caching something that required freshness. The mitigation is sequencing — exact-match, measured, before semantic — and the correctness-wins principle from [01 §11](01-problem-statement.md#11-constraints-and-forces).

**Exit criteria (definition of done).**

- [ ] Exact-match caching serves identical canonical requests from cache with zero provider tokens spent, and the hit rate is a measured quantity ([13](13-observability.md)).
- [ ] The semantic cache's false-positive rate is measured and within the NFR-6 bound owned by [02](02-product-requirements.md); the threshold is documented and tunable.
- [ ] Requests marked non-cacheable (freshness/determinism) provably bypass the cache.
- [ ] Cache savings are quantified against the Phase 4 cost signal (dollars not spent), not merely asserted — closing the cost-optimization half of Scenario C.
- [ ] A wrong-hit incident path exists: cache entries are attributable and invalidatable, so a discovered false positive can be purged.

---

## 10. Phase 6 — Intelligent Routing

**Goal / thesis.** Replace configured provider choice with policy-driven routing across the set of *capable* candidates, optimizing per-workload for cost, latency, capability, or availability. The thesis is that routing is the payoff of every prior phase: it can only be as good as the signals it routes on, and those signals now exist — capability metadata (Phase 2), health/breaker state (Phase 3), a trustworthy cost figure (Phase 4), and cache-outcome telemetry (Phase 5). Routing decides *where*; it does not talk to providers itself ([03 pipeline](03-high-level-architecture.md), [README §6](../README.md#6-high-level-architecture)).

**Scope (what's in).**
- A routing engine selecting among capable candidates by policy: cheapest-capable, lowest-latency, availability-weighted, residency-constrained ([08-routing-engine](08-routing-engine.md)).
- Policies expressed as configuration, per workload — the coding-assistant (latency-first) and content-pipeline (cost-first) use cases from [README §10](../README.md#10-example-production-use-cases) proving routing must be policy-driven, not one-size-fits-all.
- Availability-aware routing consuming Phase 3 breaker state (route away from a degrading provider *before* it hard-fails).
- Data-residency constraints enforced centrally, so a product team cannot accidentally violate them ([README §10](../README.md#10-example-production-use-cases), regulated workload).
- Shadow/validation tooling: a routing change can be validated against real traffic before it takes effect — the mechanism that makes Scenario E's migration a safe config edit.

**Non-scope (deferred).** No *quality-aware* routing (routing on response-quality signals) — an exploratory direction ([§15](#15-later--exploratory-directions)), not committed. No pluggable third-party policy extensions (exploratory). No multi-region routing topology (Phase 7).

**Requirements satisfied.** FR-2 (policy-driven routing), completing the mechanism behind FR-3's target selection.

**Design docs implemented.** [08-routing-engine](08-routing-engine.md).

**What it proves.** That the accumulated signals compose into decisions better than a static choice — that the layered architecture pays off. See [§12](#12-what-each-phase-proves).

**Key risks.** Routing on a stale or wrong cost/latency signal producing worse outcomes than a fixed choice; policy complexity outrunning operators' ability to reason about *why* a request went where it did (observability of routing decisions is mandatory, not optional); residency constraints silently violated by a misconfigured policy.

**Exit criteria (definition of done).**

- [ ] A latency-sensitive workload and a cost-sensitive workload, under one engine, demonstrably route to different providers per their policies (the coding-assistant vs. content-pipeline contrast) — FR-2.
- [ ] Routing consumes live breaker/health state and steers away from a degrading provider before hard failure — availability-weighted routing verified under injected degradation.
- [ ] Every routing decision is explained in telemetry: which candidates were considered, why the winner won ([13](13-observability.md)).
- [ ] A residency-constrained workload never leaves its permitted providers/regions under any policy — verified by attempting to misroute it and observing rejection.
- [ ] A provider migration is executed as a shadow-validated routing config change with no application code touched — Scenario E resolved end-to-end.

---

## 11. Phase 7 — Hardening & Operability

**Goal / thesis.** Make the now-complete system safe to run and safe to change as genuine production infrastructure. Once every AI feature depends on the gateway, its own failure is catastrophic and its own changes are dangerous ([01 §11](01-problem-statement.md#11-constraints-and-forces), challenge 8.8). The thesis is that operability is a *feature*, not a phase-end nicety — but the hardening work is placed last because you cannot harden a surface that is still growing.

**Scope (what's in).**
- Load shedding and graceful degradation under overload: when the gateway itself is saturated, it sheds deliberately (by policy/priority) rather than collapsing, and degrades in a defined order (e.g., disable semantic cache before dropping requests) ([04-system-design](04-system-design.md)).
- Config-driven rollout: safe rollout mechanisms (canary, staged, instant rollback) for behavior changes, so policy is configuration and rollout is controlled — NFR-8.
- Backward-compatible contract evolution: the canonical form can change without breaking callers (versioning from [05](05-api-specification.md) exercised in anger).
- Multi-region considerations: topology, state locality for shared counters/cache, and residency-aware regional routing ([04](04-system-design.md), [09](09-rate-limiter.md)). *Active-active multi-region is explicitly exploratory ([§15](#15-later--exploratory-directions)); this phase covers the operability groundwork, not a commitment to active-active.*
- Ops tooling: runbooks, health/readiness surfaces, dashboards and alerts on the SLOs the observability thread has been emitting since Phase 1, and clear, reason-about-able failure modes for on-call.

**Non-scope (deferred).** The exploratory directions in [§15](#15-later--exploratory-directions) remain out of scope unless they graduate. Multi-region *active-active* is not committed here.

**Requirements satisfied.** FR-9 (load shedding completes the reliability set), FR-10 (operability); NFR-8 (safe evolution), and the durability of NFR-1…NFR-7 under production conditions.

**Design docs implemented.** The operability portions of [04-system-design](04-system-design.md), plus the multi-region facets of [09-rate-limiter](09-rate-limiter.md) and [07-cache-design](07-cache-design.md).

**What it proves.** That the load-bearing layer is safe to operate and safe to evolve — the final constraint from [01 §11](01-problem-statement.md#11-constraints-and-forces) that keeps every other outcome honest. See [§12](#12-what-each-phase-proves).

**Key risks.** Hardening a target that is still changing (re-work); degradation logic that behaves worse than a clean failure; a contract-versioning bug that breaks a caller during an "innocent" rollout.

**Exit criteria (definition of done).**

- [ ] Under injected overload, the gateway sheds load by policy and degrades in a defined order without cascading collapse — verified by a saturation test.
- [ ] A behavior change can be canaried, staged, and instantly rolled back via configuration, with no redeploy — NFR-8.
- [ ] A canonical-contract version bump ships without breaking an existing caller (backward compatibility verified against a pinned older client).
- [ ] On-call runbooks, health/readiness endpoints, and SLO dashboards/alerts exist for every failure mode named across [11](11-failover.md)/[12](12-circuit-breaker.md)/challenge 8.9.
- [ ] Multi-region operability groundwork (shared-state locality, residency-aware regional routing) is in place, with active-active explicitly documented as a future decision, not an implicit assumption.

---

## 12. What Each Phase Proves

Every phase is framed as retiring one specific thesis. If a phase's experiment fails, the phases downstream of it in [§2](#2-phase-dependency-graph) are built on a false premise — which is the entire reason for retiring the risk early.

| Phase | Thesis it de-risks | Falsified if... |
|-------|--------------------|-----------------|
| 0 — Design | The problem and contract can be specified precisely enough to build from without re-litigation. | An implementer cannot proceed without re-opening a fundamental. |
| 1 — Core data plane | The pipeline seam is real and the empty gateway is cheap (within NFR-1). | The bare path already blows the latency budget, or streaming cancellation cannot propagate upstream. |
| 2 — Multi-provider | **The canonical contract survives real provider heterogeneity.** *(The central bet of the project.)* | Adding a third provider forces a contract change and touches every caller. |
| 3 — Reliability | Failover and retries can be made *correct* — surviving outages instead of amplifying them. | The gateway's own retries re-create a retry storm (Scenario A), or failover corrupts an in-flight stream. |
| 4 — Cost & control | Cross-process cost/limit state is enforceable within the latency budget and consistent enough to prevent overspend. | Enforcement either overspends (too loose) or adds prohibitive latency (too tight). |
| 5 — Caching | Semantic caching can run with a measured, bounded false-positive rate — the correctness floor holds. | The measured false-positive rate exceeds the NFR-6 bound at any useful hit rate. |
| 6 — Routing | The accumulated signals (capability, health, cost, cache-outcome) compose into decisions better than a static choice. | Policy routing produces worse or unexplainable outcomes than a fixed provider. |
| 7 — Hardening | The load-bearing layer is safe to run and safe to change. | It cannot shed load gracefully or evolve its contract without breaking callers. |

The moment of maximum project risk is **Phase 2**. Everything before it is scaffolding for the test; everything after it assumes the test passed. This is why the roadmap spends no effort on caching, routing, or cost intelligence until the abstraction has been proven against at least three real providers.

---

## 13. Cross-Cutting Workstreams

Two concerns are threads, not phases. Sequencing them as phases would mean running the system un-instrumented or un-secured for the phases before their turn — which for a load-bearing component is never acceptable.

**Observability ([13-observability](13-observability.md)) — woven from Phase 1.** The observability baseline is part of Phase 1's exit criteria precisely because every later phase *consumes* it: Phase 4 attributes cost from the token/identity telemetry Phase 1 emits; Phase 5 measures hit-rate and false-positive rate through it; Phase 6 routes on latency/health signals it carries and explains routing decisions through it; Phase 7 alerts on the SLOs it has been recording all along. Observability added late would mean each of those phases first building the telemetry it needs — re-deriving the cross-service view whose absence is the whole point of Scenarios C and F. The rule: **a phase is not done until its new behavior is observable in the same one queryable view** ([01 §10](01-problem-statement.md#10-what-solved-looks-like)).

**Security ([14-security](14-security.md)) — woven from Phase 1.** Secret custody, authentication (API key → principal), and data governance are Phase 1 exit criteria, not a hardening afterthought. Centralizing provider-key custody is the reason the gateway can exist without sprawling secrets (concern 4.4); the caller principal established at ingress is the identity *every* later phase attributes, isolates, and limits against — Phase 4 tenant isolation is meaningless without it. Each subsequent phase carries its own security surface (new adapters mean new credentials; caching means governing what sensitive content is stored and for how long; multi-region means residency), so security is reviewed *per phase* as a standing gate, not solved once. The rule: **each phase's exit review includes its security surface**, and no phase expands the trust boundary without an ADR.

Neither thread has a "done"; both advance with every phase and are audited at every phase gate.

---

## 14. Milestones & Rough Sequencing

Sequencing is expressed as ordinal, dependency-anchored milestones rather than calendar dates. Fixed dates on a design-phase infrastructure project are fiction; the dependency order is not. *(For context, this plan is authored at the Phase 0 milestone, 2026-07-05; the milestones below are relative to that starting point, not scheduled to specific dates.)*

| Milestone | Gate (entry precondition) | Phase(s) active | Definition of "milestone reached" |
|-----------|---------------------------|-----------------|-----------------------------------|
| **M0 — Design ratified** | — | 0 | All Phase 0 exit criteria met; ADRs recorded. |
| **M1 — Spine alive** | M0 | 1 | End-to-end single-provider passthrough + streaming, within latency budget, fully observable and secured. |
| **M2 — Thesis proven** | M1 | 2 | Three providers behind one unchanged contract; conformance suite green. *(Highest-risk gate — see [§12](#12-what-each-phase-proves).)* |
| **M3 — Stays up** | M2 | 3 *(and 4 in parallel)* | Single-provider outage survived with no user-facing error; no self-inflicted retry storm. |
| **M4 — Spend under control** | M1 *(may overlap M3)* | 4 | Real-time per-tenant attribution + token-aware isolation; Scenario B structurally impossible. |
| **M5 — Redundant calls eliminated** | M1 + M4 | 5 | Exact-match then bounded-false-positive semantic cache; savings measured against the cost signal. |
| **M6 — Routing pays off** | M2 + M3 + M4 + M5 | 6 | Policy routing beats static choice on cost/latency per workload; migration is a safe config edit. |
| **M7 — Production-hardened** | M6 | 7 | Graceful degradation, config-driven safe rollout, contract evolution, ops tooling, multi-region groundwork. |

The critical path runs M0 → M1 → M2 → M3 → M6 → M7. Phase 4 (M4) and the earlier reach of Phase 5 can proceed alongside Phase 3, since cost/limits depend on the spine (M1), not on failover (M3) — the one meaningful parallelism the linear README ordering conceals (see [§2](#2-phase-dependency-graph)). Phase 6 is a hard join: it cannot start until M2, M3, M4, and M5 have all landed, because it routes on all of their outputs.

---

## 15. Later / Exploratory Directions

These are **explicitly not commitments.** They are listed so the design does not accidentally foreclose them, and so contributors know they are out of scope until a phase-gate decision graduates them. Each has a stated graduation criterion — the observable condition under which it would earn a committed phase.

| Direction | What it is | Graduates to committed when... |
|-----------|-----------|-------------------------------|
| **Request/response transformation policies** | Centrally-applied, config-driven transforms on canonical requests/responses (redaction, prompt-policy injection, output filtering). | A concrete governance or compliance requirement cannot be met by the application and demonstrably belongs on the shared path — and it can be done without violating the "not a prompt-engineering framework" non-goal ([README §4](../README.md#4-non-goals)). |
| **Semantic-cache warming** | Pre-populating the cache with anticipated entries rather than filling it reactively. | Phase 5 telemetry shows a large, predictable body of cache-missable requests whose pre-warming would beat reactive caching on measured savings — and warming's correctness risk is bounded like Phase 5's. |
| **Quality-aware routing** | Routing on response-*quality* signals, not just cost/latency/capability/availability. | A trustworthy, low-latency quality signal exists (the current blocker), and Phase 6 telemetry shows quality-blind routing leaving material value on the table. |
| **Pluggable policy extensions** | A stable extension point for third parties to add routing/caching/limit policies. | The internal policy surface (Phases 4–6) has stabilized enough that an external contract can be committed to without churning it — extension points on a moving target are a maintenance trap. |
| **Additional providers** | Adapters beyond the initial set. | Ongoing and cheap *by construction* once Phase 2 proves the contract — each new provider is an adapter + capability declaration, not a project. This is the payoff of the abstraction, not a research risk. |
| **Multi-region active-active** | Active-active topology with regionally-distributed shared state. | Phase 7's multi-region groundwork is in place and a residency, latency, or availability requirement makes active-passive insufficient — with the shared-state consistency cost ([01 §11](01-problem-statement.md#11-constraints-and-forces)) explicitly accepted in an ADR. |

The discipline here mirrors [README §4](../README.md#4-non-goals): if an exploratory direction does not serve a named [Goal](../README.md#3-goals) and retire a stated risk, the default answer is *not yet*, and the burden of proof is on the feature.

---

## 16. Project-Level Success Metrics

The project's definition of done is not "all phases shipped" — it is the disappearance of the failures in [01 §3–§5](01-problem-statement.md#3-how-the-problem-emerges-a-timeline), stated as the observable outcomes in [01 §10](01-problem-statement.md#10-what-solved-looks-like). The gateway has succeeded when all of the following hold in production, each traceable to the phase that delivers it and the scenario it closes.

| Success outcome ([01 §10](01-problem-statement.md#10-what-solved-looks-like)) | Observable test | Delivered by | Closes |
|------|-----------------|--------------|--------|
| An app team ships an AI feature implementing **zero** concerns from [01 §4](01-problem-statement.md#4-the-duplicated-concerns-in-detail). | A new feature integrates via the canonical contract only; no retry/stream/cache/cost code. | P1–P6 cumulatively | Duplication, velocity tax |
| A single provider's failure produces **no user-facing outage**. | Injected provider outage → automatic failover, caller unaware — NFR-2. | P3 | Scenarios A, F |
| One team's traffic **cannot** exhaust another's capacity or budget. | Tenant-isolation test: one tenant saturates its own limit, others unaffected — NFR-3. | P4 | Scenario B |
| Any unit of spend is attributed to team/product/env **in near real time**. | Cost query returns correct per-tenant attribution live — NFR-5. | P4 | Scenario C (attribution) |
| Redundant provider calls are **eliminated before billing**, and the hit rate is measured. | Cache-hit rate and dollars-not-spent are quantified against the cost signal. | P5 | Scenario C (optimization) |
| Switching/adding a provider is a **config change**, not a code migration. | A migration ships as a shadow-validated routing edit, no app code touched. | P2 + P6 | Scenario E |
| **One** queryable view of every request, token, dollar, and latency percentile. | Operational and financial questions answered from telemetry, not archaeology. | P1 observability thread, enriched each phase | Observability gap (Scenario F) |
| Gateway overhead is low enough that routing through it is a **non-decision**. | Added p50/p99 latency within NFR-1 across all phases — no team has a latency reason to bypass. | P1, held through P7 | The constraint keeping all others honest |

The last row is the meta-criterion from [01 §10](01-problem-statement.md#10-what-solved-looks-like): if any phase's added latency gives teams a reason to route around the gateway, the platform fails regardless of how many other boxes are checked. NFR-1 is therefore re-verified at *every* phase gate, not just Phase 1's.

---

## 17. How to Contribute, Per Phase

This is intended to be a worked, open example of how this class of infrastructure is built ([README §14](../README.md#14-learning-objectives)). Where a contributor plugs in depends on the active phase; the contract-and-adapter shape means the surface area for external contribution *grows* precisely where the design intends it to (new adapters, new policies).

| Phase | Where a contributor plugs in |
|-------|------------------------------|
| 0 — Design | Review design docs and ADRs; challenge a tradeoff or a canonical-form decision *before* it is built. This is the cheapest place to change the design ([README §13](../README.md#13-development-philosophy)). |
| 1 — Core data plane | Ingress, normalization, the streaming path, and the observability/security baseline. High-bar, foundational work — the spine everything else assumes. |
| 2 — Multi-provider | **The natural contribution surface: write a provider adapter.** Each adapter is a self-contained translation of canonical ⇄ wire plus a capability declaration and conformance tests ([06](06-provider-abstraction.md)). This is where the design deliberately makes contribution cheap. |
| 3 — Reliability | Failure-classification logic ([12](12-circuit-breaker.md), challenge 8.9), retry/timeout policy, failover correctness tests — especially adversarial tests that try to induce a retry storm or a corrupted-stream failover. |
| 4 — Cost & control | Model price tables, distributed-counter implementations under the consistency/latency tradeoff ([09](09-rate-limiter.md)), reconciliation against provider billing. |
| 5 — Caching | Similarity thresholds and, above all, false-positive test corpora — the correctness safeguards are the hard, valuable part ([07](07-cache-design.md)). |
| 6 — Routing | New routing policies expressed as configuration, and the decision-explanation telemetry that keeps routing debuggable ([08](08-routing-engine.md)). |
| 7 — Hardening | Degradation strategies, rollout tooling, runbooks, dashboards, and multi-region groundwork ([04](04-system-design.md)). |
| Cross-cutting | Observability ([13](13-observability.md)) and security ([14](14-security.md)) contributions are welcome in *every* phase and reviewed at every gate — see [§13](#13-cross-cutting-workstreams). |

The general contribution rule follows the [Development Philosophy](../README.md#13-development-philosophy): a change is not done until it is observable, secure, within the latency budget, and — if it is a non-obvious decision — recorded as an ADR in [decisions/](decisions/). Correctness outranks cleverness; a contribution that adds a cache hit at the cost of a wrong answer, or a routing win at the cost of an unexplainable decision, will be declined on principle, not on taste.

---

*Next: this roadmap closes the design set opened by [01-problem-statement](01-problem-statement.md) and specified across [02-product-requirements](02-product-requirements.md) through [15-cost-tracking](15-cost-tracking.md). Implementation begins at Phase 1 once the [Phase 0 exit criteria](#4-phase-0--design) are met; the decisions taken along the way are recorded in [decisions/](decisions/). Return to the [README](../README.md) for the product-level overview.*
