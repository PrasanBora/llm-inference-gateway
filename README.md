# LLM Inference Gateway

**A provider-agnostic control plane for Large Language Model inference.**

Applications talk to one gateway. The gateway talks to every provider — OpenAI, Anthropic, Azure OpenAI, Google Gemini, AWS Bedrock, and self-hosted models — and owns the hard parts that every team otherwise rebuilds: routing, failover, caching, rate limiting, cost accounting, and observability.

> Think of it as a data plane for tokens. The same way [Envoy](https://www.envoyproxy.io/) sits in front of your microservices and [Kong](https://konghq.com/) sits in front of your APIs, this sits in front of your models.

---

> **Status: Implemented.** ~47k lines of Go across 30 packages, 711 tests green under the race detector, with the design set in [`docs/`](docs/) and 18 Architecture Decision Records in [`docs/decisions/`](docs/decisions/) kept in step with the code.
>
> Phases 0–7 of the [roadmap](docs/16-roadmap.md) are built and wired end to end: the canonical contract and streaming spine, three provider adapters behind a conformance suite, retry/circuit-breaking/failover, token-aware limiting with cost metering and attribution, a two-tier cache, a policy routing engine, and the operability layer — hot reload with last-known-good, the degradation ladder, credential custody, and overload shedding. A [chaos suite](test/chaos/) kills each dependency in turn and asserts the documented degradation.
>
> Start with the [API guide](docs/api-guide.md) to call it, the [operator guide](docs/operator-guide.md) to run it, or [provider onboarding](docs/provider-onboarding.md) to add an adapter. [`TODO.md`](TODO.md) records what remains.

---

## Table of Contents

1. [Project Vision](#1-project-vision)
2. [Problem Statement](#2-problem-statement)
3. [Goals](#3-goals)
4. [Non-Goals](#4-non-goals)
5. [Who This Project Is For](#5-who-this-project-is-for)
6. [High-Level Architecture](#6-high-level-architecture)
7. [Why Companies Build This Internally](#7-why-companies-build-this-internally)
8. [Key Engineering Challenges](#8-key-engineering-challenges)
9. [Future Roadmap](#9-future-roadmap)
10. [Example Production Use Cases](#10-example-production-use-cases)
11. [Technology Stack](#11-technology-stack)
12. [Repository Structure](#12-repository-structure)
13. [Development Philosophy](#13-development-philosophy)
14. [Learning Objectives](#14-learning-objectives)

---

## 1. Project Vision

Every organization that has shipped more than one AI feature eventually discovers the same thing: the model is the easy part. The infrastructure around the model is where the cost, risk, and operational pain accumulate.

An LLM API call looks deceptively simple — an HTTP request with a prompt, an HTTP response with tokens. But in production, that single call is wrapped in retries, timeouts, streaming, authentication, provider-specific quirks, rate limits, cost tracking, prompt logging, caching, and fallback logic. Each of those concerns is non-trivial. Each is implemented slightly differently by every team. And each is a place where the system fails in production at 3 a.m.

**The vision is to make LLM inference a solved infrastructure problem** — something an application team consumes as a service, not something they re-implement. An application should send a request describing *what it wants* (a completion, an embedding, a chat turn) and remain deliberately ignorant of *how* that request is fulfilled: which provider served it, whether it was a cache hit, whether the primary was down and a fallback took over, how many tokens it cost, and how that cost is attributed back to a team's budget.

The gateway is the seam between application intent and provider mechanics. Everything above the seam is product logic. Everything below it is infrastructure. Drawing that line cleanly — and holding it — is the entire point of the project.

This is infrastructure in the same sense that Redis, Envoy, and Kong are infrastructure: boring in the best way, invisible when it works, and load-bearing for everything built on top of it.

---

## 2. Problem Statement

This section is deliberately about *engineering pain*, not features. If you have operated LLM-backed products at scale, the following should read like a description of your own on-call history.

### 2.1 The problem that exists today

In a typical organization with several AI-powered products, the integration with LLM providers is **duplicated per team and re-derived from scratch**. There is no single place where "how we call a model" is defined. Instead, the knowledge is smeared across a dozen services, each with its own copy of the same concerns, each subtly wrong in a different way.

Concretely, every team independently owns:

- **Provider SDK integration** — the OpenAI SDK here, the Anthropic SDK there, a hand-rolled Bedrock client somewhere else. Three different mental models for the same operation.
- **Authentication and secret management** — API keys copied into environment variables, rotated inconsistently, occasionally leaked into logs.
- **Retry and timeout policy** — one team retries aggressively and amplifies provider outages; another has no retries and drops requests on the first transient 500.
- **Streaming** — Server-Sent Events parsing re-implemented per language and per provider, each with its own bugs around partial chunks, connection drops, and cancellation.
- **Cost tracking** — usually absent. When it exists, it is a spreadsheet reconciled monthly against a provider invoice nobody can explain.
- **Prompt and response logging** — inconsistent, often missing, sometimes logging PII into a system with no retention policy.
- **Caching** — rarely present. Identical or near-identical prompts hit the provider repeatedly and are billed every time.
- **Rate limiting** — either non-existent (until a single misbehaving batch job exhausts the org-wide provider quota and takes down every other product) or crudely request-based, ignoring the fact that the real constraint is tokens.
- **Monitoring** — each team has partial visibility into its own calls and zero visibility into the organization's aggregate behavior against a provider.

The result is not one integration problem solved N times. It is **N subtly different integration problems, each maintained by a team that considers it a distraction from their actual product.**

### 2.2 Why this is becoming more important, not less

Three trends make this worse every quarter:

1. **The number of AI features per company is growing.** What used to be one experimental chatbot is now customer support, a coding assistant, an internal copilot, search, content generation, and analytics — each a first-class product, each making model calls on the critical path of a user request.

2. **The provider landscape is fragmenting, not consolidating.** OpenAI, Anthropic, Google, AWS Bedrock, Azure OpenAI, and a growing set of open-weight models served locally each have real, differentiated strengths. The correct strategy is increasingly *multi-provider* — route this workload to the cheapest capable model, that latency-sensitive workload to the fastest, this regulated workload to the one with the right data-residency guarantees. Multi-provider strategy is impossible when every application is hard-wired to a single vendor's SDK.

3. **LLM spend is now a material line item.** When inference cost was a rounding error, nobody cared that it was untracked. At scale, inference is one of the largest variable costs in the business, and it is being spent through an interface with no metering, no attribution, and no optimization. Finance cannot forecast it and engineering cannot control it.

The problem compounds. Each new AI feature multiplies the duplicated integration surface, and each new provider multiplies it again.

### 2.3 Why existing integrations are insufficient

The obvious objection is: *"The provider SDKs already exist. Why not just use them?"*

Because the SDK solves the trivial 20% and leaves the load-bearing 80% to you:

- **SDKs are single-provider by design.** They abstract HTTP, not vendors. Adopting a second provider means a second SDK, a second mental model, and a second copy of every cross-cutting concern. The abstraction runs the wrong direction — it hides the transport but exposes the vendor.
- **SDKs have no notion of *your* policy.** Your retry budget, your timeout tiers, your cost ceilings, your caching rules, your failover order — none of that lives in an SDK. It lives in glue code, re-written per service.
- **SDKs give you no cross-cutting visibility.** An SDK sees one process's calls. It cannot tell you the organization spent $40,000 yesterday, that 30% of it was on cache-missable duplicate prompts, or that one team's runaway job is about to exhaust a shared quota.
- **SDKs cannot fail over.** When a provider degrades, an SDK returns an error. It has no concept of "try the equivalent model on a different provider," because it does not know an equivalent model exists.

The insufficiency is structural, not a matter of SDK quality. An SDK is a *client library for one vendor*. The problem is *organizational policy across many vendors and many applications*. Those are different layers. You cannot solve a control-plane problem with a client library, any more than you can solve service discovery by writing better `curl` invocations.

### 2.4 The engineering problems this platform solves

Stated plainly, the gateway exists to convert the following recurring failures into solved infrastructure:

- **Duplicated integration effort** → one integration, consumed as a service.
- **Vendor lock-in** → a stable internal contract, with providers swappable behind it.
- **No centralized observability** → every token, every dollar, every latency percentile visible in one place.
- **Uncontrolled and unattributed cost** → per-request metering, per-team attribution, and enforceable budgets.
- **No caching** → semantic and exact-match caching that removes redundant provider calls entirely.
- **No failover** → automatic, policy-driven fallback across providers when one degrades.
- **Inconsistent reliability** → one correct implementation of retries, timeouts, and circuit breaking, applied uniformly.
- **Token-blind rate limiting** → limits enforced on the resource that actually costs money and gets exhausted: tokens.
- **Painful provider migration** → migrating providers becomes a routing-config change, not a cross-team code migration.

---

## 3. Goals

The goals define the contract the project commits to. Each is stated as an outcome, not a feature, because the implementation is expected to change while the outcome must not.

- **G1 — Provider abstraction.** Present a single, stable request/response contract that is independent of any provider's wire format. Applications depend on the gateway's contract, never on a vendor's SDK.
- **G2 — Intelligent routing.** Route each request to a target selected by policy — cost, latency, capability, availability, or data-residency constraints — rather than by a hard-coded vendor choice in application code.
- **G3 — High availability.** Survive the failure or degradation of any single provider through automatic, policy-driven failover, without the calling application being aware that failover occurred.
- **G4 — Semantic caching.** Serve responses to identical and *semantically equivalent* requests from cache, eliminating redundant and billable provider calls while respecting correctness constraints (e.g. never caching where determinism is not acceptable).
- **G5 — Cost optimization and attribution.** Meter every request in tokens and currency, attribute every unit of spend to a team, product, and environment, and make cost a first-class, queryable signal — not a monthly invoice surprise.
- **G6 — Token-aware rate limiting.** Enforce limits on tokens and cost, not merely request counts, because tokens are the resource that is actually scarce, billed, and capable of exhausting a shared quota.
- **G7 — First-class observability.** Emit structured logs, metrics, and traces for every request, with the cardinality needed to answer operational and financial questions without bespoke instrumentation per application.
- **G8 — Correct streaming.** Support streaming responses end-to-end — including backpressure, cancellation, and mid-stream provider failure — as a core capability, not an afterthought bolted onto a request/response core.
- **G9 — Reliability primitives.** Provide one correct, shared implementation of retries, timeouts, circuit breaking, and load shedding, applied uniformly so that reliability is a property of the platform rather than of each team's glue code.
- **G10 — Operability.** Be safe to run in production: configuration over code changes, safe rollouts, graceful degradation, and clear failure modes that an on-call engineer can reason about under pressure.

---

## 4. Non-Goals

Explicit non-goals are as important as goals. They keep the project from accreting scope until it becomes the thing it was built to replace. The following are deliberately **out of scope**, at least for the foreseeable horizon:

- **Not a model.** The gateway does not train, fine-tune, host, or serve model weights. It is a control and data plane in front of inference, not an inference engine. (Self-hosted models are *routed to*, not *run by*, the gateway.)
- **Not a prompt-engineering framework.** It does not own prompt templates, chains, agents, or orchestration logic. Those belong to the application. The gateway transports and governs calls; it does not compose them.
- **Not an application or a chatbot.** There is no end-user product here. The only consumers are other services.
- **Not a vector database or a RAG system.** It may *use* an embedding store internally for semantic caching, but it is not a general-purpose retrieval platform for applications to build on.
- **Not a billing system.** It produces accurate, attributable cost telemetry; it does not issue invoices, manage contracts, or reconcile payments. It feeds finance systems; it is not one.
- **Not a data-labeling, evaluation, or experimentation platform.** Model evaluation and offline analysis are adjacent problems with their own tools. The gateway may emit the data such tools consume, but does not become them.
- **Not a general-purpose API gateway.** It is specialized for LLM inference semantics — tokens, streaming, model capabilities, provider fallback. It is not a replacement for Kong or Envoy for arbitrary HTTP traffic, and will not try to be.

If a proposed feature does not directly serve the [Goals](#3-goals), the default answer is no, and the burden of proof is on the feature.

---

## 5. Who This Project Is For

- **Platform and infrastructure teams** who are tired of every product team reinventing LLM integration and want to own that layer once, correctly.
- **Staff and principal engineers** responsible for reliability and cost of AI-backed systems, who need failover, metering, and observability that the provider SDKs structurally cannot provide.
- **Organizations with more than one AI product**, where the duplication and lock-in described above have become a real tax on velocity.
- **Teams pursuing a multi-provider strategy**, who need a stable internal contract so that provider choice becomes an operational decision rather than a code migration.
- **FinOps and engineering leaders** who need to forecast, attribute, and control inference spend with the same rigor applied to compute and storage.
- **Engineers who want to learn how this class of infrastructure is actually built** — see [Learning Objectives](#14-learning-objectives).

It is **not** for someone building their first single-feature AI prototype. At that stage, a provider SDK is the correct tool, and this gateway would be premature infrastructure. The gateway earns its keep at the point where the *second* AI feature or the *second* provider appears — that is when the duplication and lock-in it eliminates begin to cost real money.

---

## 6. High-Level Architecture

The gateway is a **stateless request-processing plane** in front of a set of **stateful supporting services** (cache, metering, config). Statelessness in the request path is a deliberate choice: it makes the gateway horizontally scalable and disposable, and pushes all durable state into systems built to hold it.

A request flows through a pipeline of well-separated stages. Each stage has a single responsibility and can fail independently and observably.

```
                         ┌──────────────────────────────────────────────┐
   Applications          │            LLM Inference Gateway             │
 ┌───────────────┐       │                                              │
 │ Support Bot   │       │   ┌────────────┐   Auth / API keys / quotas  │
 │ Coding Assist │──────▶│   │  Ingress   │──────────┐                  │
 │ Internal Copilot      │   │  (HTTP/SSE)│          ▼                  │
 │ Search        │       │   └────────────┘   ┌─────────────┐           │
 │ Content Gen   │       │         │          │ Rate Limiter│ (token-   │
 └───────────────┘       │         ▼          │  & Budgets  │  aware)   │
        │  one stable     │   ┌────────────┐   └─────────────┘           │
        │  contract       │   │ Normalize  │          │                  │
        └────────────────▶│   │ (to canon- │          ▼                  │
                          │   │  ical form)│   ┌─────────────┐           │
                          │   └────────────┘   │  Semantic   │──hit────┐ │
                          │         │          │   Cache     │         │ │
                          │         ▼          └─────────────┘         │ │
                          │   ┌────────────┐          │ miss           │ │
                          │   │  Routing   │◀─────────┘                │ │
                          │   │  Engine    │  policy: cost / latency / │ │
                          │   └────────────┘  capability / availability│ │
                          │         │                                  │ │
                          │         ▼                                  │ │
                          │   ┌────────────┐  circuit breaker per      │ │
                          │   │  Provider  │  provider; retries;       │ │
                          │   │  Adapters  │  timeouts; failover       │ │
                          │   └────────────┘                           │ │
                          │      │   │   │                             │ │
                          └──────┼───┼───┼─────────────────────────────┼─┘
                                 ▼   ▼   ▼                             │
                          ┌────────┐┌────────┐┌────────┐              │
                          │ OpenAI ││ Claude ││ Bedrock│  ...          │
                          │ Azure  ││ Gemini ││ Local  │              │
                          └────────┘└────────┘└────────┘              │
                                                                       │
   Cross-cutting (every stage emits to):                              │
   ┌─────────────────────────────────────────────────────────────┐   │
   │  Observability (logs / metrics / traces)  •  Cost Metering ◀─┼───┘
   │  Config & Policy store  •  Secret management                 │
   └─────────────────────────────────────────────────────────────┘
```

**The request pipeline, stage by stage:**

1. **Ingress** — terminates HTTP/SSE, authenticates the caller (API key → principal: team, product, environment), and rejects malformed or unauthorized requests early and cheaply.
2. **Rate limiter & budgets** — checks the request against token-aware limits and remaining budget *before* any expensive work. Rejection here is fast and protects both shared provider quota and cost ceilings.
3. **Normalization** — translates the incoming request into a single canonical internal representation, independent of both the caller's convenience format and any provider's wire format. This canonical form is the contract everything downstream depends on.
4. **Semantic cache** — looks up an exact or semantically equivalent prior response. A hit returns immediately, having spent zero provider tokens. A miss proceeds, and the eventual response is written back subject to correctness policy.
5. **Routing engine** — selects a target model/provider from the set of *capable* candidates according to policy: cheapest capable, lowest-latency, availability-weighted, or residency-constrained. Routing decides *where*; it does not talk to providers itself.
6. **Provider adapters** — translate the canonical request into a specific provider's wire format and back, wrapped in the shared reliability primitives: per-provider circuit breakers, bounded retries, timeout tiers, and failover to the next candidate when a provider is degraded.
7. **Cross-cutting services** — every stage emits structured telemetry and cost data. Configuration and secrets are read from dedicated stores so that policy changes are configuration, not deployments.

**Two architectural invariants hold throughout:**

- **The canonical form is the spine.** Callers depend on it; providers are translated to and from it. This is what makes providers swappable and what prevents any vendor's wire format from leaking upward into application code.
- **The request path is stateless; state lives in dedicated services.** Any gateway instance can serve any request. Cache, metering, and config are external, replicated, and independently operable. This keeps the plane horizontally scalable and individual instances freely disposable.

The detailed treatment of each component lives in [`docs/`](docs/):
[system design](docs/04-system-design.md) ·
[provider abstraction](docs/06-provider-abstraction.md) ·
[cache design](docs/07-cache-design.md) ·
[routing engine](docs/08-routing-engine.md) ·
[rate limiter](docs/09-rate-limiter.md) ·
[streaming](docs/10-streaming.md) ·
[failover](docs/11-failover.md) ·
[circuit breaker](docs/12-circuit-breaker.md) ·
[observability](docs/13-observability.md).

---

## 7. Why Companies Build This Internally

There is a reasonable question: *if this is such a common problem, why not buy a vendor product?* Many companies do start there. But the largest AI-consuming organizations consistently end up building this layer themselves, for reasons that are structural rather than "not-invented-here":

- **It is on the critical path of revenue-generating traffic.** When every user-facing AI feature routes through one component, that component's reliability *is* the product's reliability. Organizations are reluctant to put a black-box third party on that path, where they cannot debug a latency spike or reason about a failure mode at 3 a.m.
- **Cost control is the entire point, and a middleman inverts it.** The gateway exists to *reduce and attribute* inference spend. Routing that spend through a vendor that takes a margin, or whose optimization goals are not perfectly aligned with yours, undercuts the reason for building it.
- **The policy is organization-specific.** Routing rules, budget hierarchies, data-residency constraints, and caching correctness rules encode a specific company's business and compliance reality. These are hard to express through someone else's configuration surface and expensive to get slightly wrong.
- **Data governance and trust boundaries.** Prompts and completions frequently contain the company's most sensitive data. Sending all of it through an external gateway expands the trust boundary and the compliance surface in ways many organizations cannot accept.
- **It is a source of leverage, not just cost.** Owning this layer lets a platform team ship org-wide capabilities — a new provider, a new caching strategy, a new cost control — once, for everyone, without touching a single product team's code. That leverage is strategic, and companies are reluctant to rent it.
- **Avoiding a second lock-in.** Adopting a proprietary gateway to escape provider lock-in merely relocates the lock-in one layer up. An owned (or open-source) gateway keeps the exit costs low by construction.

This is the same reasoning that led large organizations to build and then open-source their own infrastructure at other layers — service meshes, API gateways, observability pipelines. The gateway is the LLM-era instance of that pattern.

---

## 8. Key Engineering Challenges

These are the problems that make the project genuinely hard. They are called out early and honestly because they, not the happy path, determine whether the system is production-grade. Each has a dedicated design document.

- **8.1 A canonical model that is neither lowest-common-denominator nor leaky.** Providers differ in real, semantically significant ways — tool/function calling, system-prompt handling, streaming event shapes, stop conditions, token accounting, multimodal inputs. A canonical form that flattens these to their intersection is useless; one that exposes every provider quirk defeats the abstraction. The design must expose *capabilities* and degrade predictably, so callers can rely on a stable contract while still reaching provider-specific power when they explicitly ask for it. See [provider abstraction](docs/06-provider-abstraction.md).

- **8.2 Semantic caching that never trades correctness for a cache hit.** Exact-match caching is easy. *Semantic* caching — treating "reset my password" and "how do I change my password" as the same request — requires embedding similarity, a threshold, and an honest reckoning with false positives. A wrong cache hit returns a confidently incorrect answer, which is worse than a cache miss. The design must bound this risk, respect determinism and freshness requirements, and never cache what must not be cached. See [cache design](docs/07-cache-design.md).

- **8.3 Token-aware rate limiting under distributed state.** The scarce resource is tokens, and token count is only *estimated* before a call and *known* after it. Enforcing token-and-cost budgets across a fleet of stateless gateway instances requires shared, low-latency counters that stay consistent enough to prevent overspend without adding prohibitive latency to every request. This is a distributed-systems problem wearing a rate-limiter costume. See [rate limiter](docs/09-rate-limiter.md).

- **8.4 Failover that is correct, not just present.** Retrying a failed request against another provider sounds simple until you consider non-idempotent effects, in-flight streaming responses that have already emitted tokens, retry storms that amplify an outage, and distinguishing "provider is down" from "this specific prompt is malformed." Failover must be bounded, circuit-breaker-gated, and aware of what has already been delivered to the caller. See [failover](docs/11-failover.md) and [circuit breaker](docs/12-circuit-breaker.md).

- **8.5 Streaming as a first-class path.** Streaming is not "the response, but in pieces." It changes cancellation, backpressure, error handling, cost accounting (tokens are counted as they flow), and failover (you cannot transparently retry a stream that has already sent half an answer). Treating streaming as a core path rather than a special case is one of the load-bearing decisions of the design. See [streaming](docs/10-streaming.md).

- **8.6 Latency budget discipline.** The gateway adds a hop. If that hop is expensive, teams will route around it, and the platform dies. Every stage — auth, rate limiting, cache lookup, routing — spends part of a strict latency budget. Keeping the added overhead low enough to be a non-decision for application teams is a permanent constraint, not a one-time optimization.

- **8.7 Observability with the right cardinality.** Answering "why did this cost spike?" or "which team's traffic degraded p99 for everyone?" requires high-cardinality telemetry (per team, product, model, provider, cache-outcome). Emitting it cheaply, storing it affordably, and querying it usefully is its own engineering problem. See [observability](docs/13-observability.md).

- **8.8 Safe evolution of a load-bearing component.** Once every AI feature depends on the gateway, changing it is dangerous. Config-driven behavior, safe rollouts, backward-compatible contract evolution, and graceful degradation are prerequisites for the system to be operable at all.

- **8.9 Handling provider heterogeneity in failure.** Providers fail differently: rate-limit responses, silent truncation, elevated latency without errors, degraded quality, region-specific outages. The gateway must classify these correctly, because the right reaction to each differs and a misclassification either masks a real problem or triggers unnecessary failover. See [security](docs/14-security.md) and [failover](docs/11-failover.md).

---

## 9. Future Roadmap

The roadmap is sequenced by dependency and risk, not by feature attractiveness. Earlier phases establish the invariants that later phases depend on. Detailed and versioned in [`docs/16-roadmap.md`](docs/16-roadmap.md).

**Phase 0 — Design (current).** Problem framing, requirements, architecture, and decision records. No code. The deliverable is a design that a team could implement without re-litigating fundamentals.

**Phase 1 — Core data plane.** Single-provider passthrough with the canonical contract, ingress, authentication, structured observability, and correct request/response and streaming semantics. Proves the spine.

**Phase 2 — Multi-provider abstraction.** A second and third provider adapter behind the same canonical contract. Validates that the abstraction holds against real provider heterogeneity — the moment the core thesis is tested.

**Phase 3 — Reliability primitives.** Shared retries, timeout tiers, per-provider circuit breakers, and policy-driven failover across providers. Turns "it works" into "it stays up."

**Phase 4 — Cost and control.** Token-aware rate limiting, budget enforcement, and per-team/product cost attribution. Makes spend visible and controllable.

**Phase 5 — Caching.** Exact-match caching first, then semantic caching with correctness safeguards. Removes redundant provider calls.

**Phase 6 — Intelligent routing.** Policy-driven routing across cost, latency, capability, and availability, informed by the telemetry earlier phases produce.

**Phase 7 — Hardening and operability.** Load shedding, graceful degradation, config-driven rollout, multi-region considerations, and the operational tooling required to run this as genuine production infrastructure.

Later, exploratory directions (explicitly *not* commitments): request/response transformation policies, semantic-cache warming, quality-aware routing, and pluggable policy extensions.

---

## 10. Example Production Use Cases

Concrete scenarios that motivate specific design decisions:

- **Customer support automation.** Thousands of near-duplicate questions per hour ("how do I reset my password"). Semantic caching turns a large fraction of provider-billed calls into zero-cost cache hits, and token-aware limits prevent a traffic spike from exhausting the shared provider quota that other products also depend on.

- **Coding assistant.** Latency-sensitive, streaming, high-volume. Routing prefers the fastest capable model; streaming must handle cancellation cleanly when a developer edits past a suggestion; failover must not corrupt an in-flight completion. Exercises the streaming and latency-budget challenges directly.

- **Internal copilot across many teams.** Dozens of teams, one platform. Per-team budgets and cost attribution turn "AI spend" from an unallocated mystery into a line item each team owns, while shared rate limits stop one team's batch job from degrading everyone else's interactive traffic.

- **Content generation pipeline.** Batch, cost-sensitive, latency-tolerant. Routing prefers the cheapest capable model and can tolerate failover to a slower provider. The opposite optimization target from the coding assistant — proving the routing engine must be policy-driven, not one-size-fits-all.

- **Provider migration under fire.** A provider raises prices, degrades, or must be dropped for compliance. Because applications depend only on the canonical contract, migration is a routing-configuration change validated with real traffic shadowing — not a coordinated code migration across every product team.

- **Regulated / data-residency workload.** Certain traffic must stay within a region or provider for compliance. Routing policy enforces residency constraints centrally, so individual application teams cannot accidentally violate them.

---

## 11. Technology Stack

> The stack is being selected during the design phase and recorded as decision records in [`docs/decisions/`](docs/decisions/). What follows is the *shape* of the stack and the *reasoning*, not a locked-in bill of materials. Each choice will be justified against alternatives before adoption.

- **Request-path runtime** — a language and runtime with strong concurrency, low and predictable latency, first-class streaming, and mature HTTP/2 and SSE support. The request path is latency-critical (see [challenge 8.6](#8-key-engineering-challenges)), so tail-latency behavior and backpressure control weigh more heavily than raw throughput or ecosystem breadth.
- **Transport** — HTTP for request/response, Server-Sent Events for streaming, with the internal contract versioned explicitly so it can evolve without breaking callers.
- **Shared state (rate limits, budgets, exact-match cache)** — a low-latency in-memory data store (Redis-class) for the distributed counters and hot cache that the [rate limiter](docs/09-rate-limiter.md) and [cache](docs/07-cache-design.md) depend on.
- **Semantic cache index** — an embedding store / vector index for similarity lookups, chosen against the cache design's correctness and latency constraints.
- **Configuration & policy** — a versioned, hot-reloadable config store so routing and policy changes are configuration, not deployments (see [challenge 8.8](#8-key-engineering-challenges)).
- **Observability** — OpenTelemetry for traces and metrics, structured logs, and a metrics/trace backend capable of the high cardinality that [observability](docs/13-observability.md) requires.
- **Secret management** — a dedicated secrets system for provider credentials; keys never live in application config or logs.
- **Deployment** — containerized, horizontally scalable stateless instances behind a load balancer, orchestrated on a standard platform.

Deliberately, the stack favors **boring, proven, operable infrastructure** over novelty. This is load-bearing plumbing; the interesting parts are the design decisions above the components, not the components themselves.

---

## 12. Repository Structure

The repository was documentation-first through Phase 0. Implementation directories are added as the corresponding phases begin — and not before, so that structure follows design rather than anticipating it. The tree below reflects Phase 1 (core data plane); later phases add to it.

```
llm-inference-gateway/
├── README.md                       # This document — product vision and entry point
├── TODO.md                         # Execution backlog, phase by phase
├── Makefile                        # build · test · lint · run · up
├── cmd/
│   ├── gateway/                    # The service entry point
│   └── mockprovider/               # Standalone mock upstream for offline dev
├── internal/
│   ├── canonical/                  # The vendor-free spine: request, response,
│   │                               #   error taxonomy, stream events, capabilities
│   ├── gateway/                    # Request context + the uniform stage envelope
│   ├── ingress/                    # HTTP termination, routing table, SSE pump
│   ├── provider/                   # Adapter seam and capability registry
│   │   └── anthropic/              # The only code that knows this vendor exists
│   ├── auth/                       # Credential → principal resolution
│   ├── config/                     # Schema + versioned snapshot loader
│   └── obs/                        # Structured logging, request ids, redaction
├── test/
│   └── mockprovider/               # Wire-format, latency, and failure-mode emulation
├── config/gateway.yaml             # Local configuration (credentials by reference only)
├── deploy/                         # Dockerfile, docker-compose, OTel collector config
└── docs/
    ├── 01-problem-statement.md      # The engineering pain, in depth
    ├── 02-product-requirements.md   # Functional and non-functional requirements
    ├── 03-high-level-architecture.md# Component map and request lifecycle
    ├── 04-system-design.md          # Detailed system design
    ├── 05-api-specification.md      # The canonical request/response contract
    ├── 06-provider-abstraction.md   # Canonical model & provider adapters
    ├── 07-cache-design.md           # Exact + semantic caching, correctness rules
    ├── 08-routing-engine.md         # Policy-driven routing
    ├── 09-rate-limiter.md           # Token-aware limits & budgets
    ├── 10-streaming.md              # Streaming, cancellation, backpressure
    ├── 11-failover.md               # Failover semantics and correctness
    ├── 12-circuit-breaker.md        # Per-provider circuit breaking
    ├── 13-observability.md          # Logs, metrics, traces, cardinality
    ├── 14-security.md               # AuthN/Z, secrets, data governance
    ├── 15-cost-tracking.md          # Metering and attribution
    ├── 16-roadmap.md                # Phased delivery plan
    └── decisions/                   # Architecture Decision Records (ADRs)
```

Each `docs/` file is a standalone design document. Each ADR in `decisions/` records a single decision: the context, the options considered, the choice, and the consequences accepted. The ADR log is the project's memory — it is how a future engineer understands *why* something is the way it is without re-running the argument.

### Running it locally

The gateway runs fully offline against a mock provider, so no vendor credential is needed to see it work end to end.

```bash
make build                    # build the gateway and the mock provider
make run-mock &               # deterministic upstream on :9090
make run                      # gateway on :8080

# Point config/gateway.yaml's anthropic provider at base_url: http://localhost:9090
```

A non-streaming completion:

```bash
curl -s localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer glw_local_dev_key' \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"Hello"}]}'
```

The same request as a stream — note it is a *response-mode flag*, not a different endpoint:

```bash
curl -N localhost:8080/v1/chat/completions \
  -H 'Authorization: Bearer glw_local_dev_key' \
  -d '{"model":"chat-default","messages":[{"role":"user","content":"Hello"}],"stream":true}'
```

`make test` runs the suite under the race detector; `make up` brings up the full dev environment (mock provider, Redis, vector store, OTel collector) via docker-compose. To run against a real provider, set `ANTHROPIC_API_KEY` and remove the `base_url` override.

---

## 13. Development Philosophy

The way this project is built is part of its design. These are principles, not slogans.

- **Design before code.** The reason this repository opens with documents and not source is that the expensive mistakes in infrastructure are architectural, and architecture is cheapest to change on paper. Phase 0 exists precisely so that Phase 1 does not re-litigate fundamentals.
- **Decisions are written down.** Every non-obvious choice becomes an ADR. If a decision cannot be explained in writing, it is not yet understood well enough to implement.
- **Correctness outranks cleverness.** A wrong cache hit, a corrupted failover, or a silently miscounted budget is worse than a slower correct path. When the two conflict, correctness wins, and the tradeoff is made explicit rather than assumed.
- **Boring where it counts.** Novelty is spent on the genuinely hard problems (canonical model, semantic caching, token-aware limiting) and conserved everywhere else. Proven, operable components underpin the interesting parts.
- **The abstraction earns its keep or it goes.** Every layer of indirection must pay for itself in eliminated duplication or added capability. Indirection that only adds latency and cognitive load is removed, not defended.
- **Operability is a feature.** A component that cannot be safely deployed, observed, and reasoned about under pressure is not done, regardless of what it does on the happy path.
- **Tradeoffs are stated, not hidden.** Every design document names what is being given up, not just what is being gained. A design with no stated costs is a design that has not been thought through.

---

## 14. Learning Objectives

Beyond its production purpose, this project is intended to be a rigorous, worked example of how real infrastructure is designed and built. A reader who works through the design and (eventually) the implementation should come away able to reason about:

- **How to abstract heterogeneous backends** behind a stable contract without flattening away their meaningful differences — the canonical-model problem that recurs across every gateway, driver, and adapter layer in systems software.
- **Distributed rate limiting and budgeting** — shared, low-latency, eventually-consistent counters, and the real tradeoffs between accuracy, latency, and cost.
- **Reliability engineering in practice** — retries, timeout tiers, circuit breakers, load shedding, and failover, and specifically why naive versions of each *amplify* outages instead of surviving them.
- **Streaming systems** — backpressure, cancellation, and partial-failure semantics, and why streaming is a different problem from request/response rather than a variation of it.
- **Caching under correctness constraints** — including semantic caching, similarity thresholds, and the honest treatment of false positives that separates a real cache from a plausible-looking bug.
- **Observability with intent** — designing telemetry to answer specific operational and financial questions, and paying for cardinality deliberately rather than by accident.
- **Cost as an engineering signal** — metering, attribution, and turning spend into something engineers can see, forecast, and control.
- **The discipline of designing before building** — problem framing, requirements, architecture, and decision records as the actual work of a staff engineer, of which code is the final and least surprising step.

---

*This README is a design-phase document. It describes what the LLM Inference Gateway is, why it exists, and the reasoning behind its architecture — before a line of implementation is written. The detailed designs live in [`docs/`](docs/); the decisions behind them live in [`docs/decisions/`](docs/decisions/).*
