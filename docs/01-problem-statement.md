# 01 — Problem Statement

> **Status:** Design phase. This is a foundational design document. It defines the problem the LLM Inference Gateway exists to solve, in enough depth that every downstream design decision can be traced back to a specific, named failure. If a later design document proposes something that does not address a problem stated here, that is a signal the scope has drifted.
>
> **Audience:** Engineers and technical leads evaluating whether this class of infrastructure is worth building, and the team that will implement it. This document assumes you have operated LLM-backed systems in production. It is written to be recognized, not merely understood.

---

## Table of Contents

1. [Purpose of This Document](#1-purpose-of-this-document)
2. [The Shape of the Problem](#2-the-shape-of-the-problem)
3. [How the Problem Emerges: A Timeline](#3-how-the-problem-emerges-a-timeline)
4. [The Duplicated Concerns, in Detail](#4-the-duplicated-concerns-in-detail)
5. [Failure Scenarios from the On-Call Record](#5-failure-scenarios-from-the-on-call-record)
6. [Why the Obvious Solutions Are Insufficient](#6-why-the-obvious-solutions-are-insufficient)
7. [The Cost Dimension](#7-the-cost-dimension)
8. [The Organizational Dimension](#8-the-organizational-dimension)
9. [Framing the Problem as a Layer](#9-framing-the-problem-as-a-layer)
10. [What "Solved" Looks Like](#10-what-solved-looks-like)
11. [Constraints and Forces](#11-constraints-and-forces)
12. [Summary: The Problem in One Paragraph](#12-summary-the-problem-in-one-paragraph)

---

## 1. Purpose of This Document

Most infrastructure projects fail not because the implementation is wrong, but because the problem was never stated precisely enough to know when it had been solved. This document exists to prevent that.

Its job is to establish, before any architecture is proposed:

- **What** is actually broken today (Sections 2–5).
- **Why** the broken thing is not fixed by the obvious remedies (Section 6).
- **How much** it costs — in money, reliability, and organizational velocity (Sections 7–8).
- **Where** the problem sits as an architectural layer (Section 9).
- **What** the finish line is, expressed as observable outcomes rather than features (Section 10).

Everything here is stated as a problem, not a solution. Solutions belong in [03-high-level-architecture](03-high-level-architecture.md) and the component design documents. The discipline of keeping this document solution-free is deliberate: a problem statement contaminated with premature solutions quietly narrows the design space before the design has begun.

A note on tone: the scenarios below are written as if drawn from a real on-call record because that is the register in which this problem is actually experienced. The specifics are illustrative, but every failure mode described is one that recurs across organizations running LLM features at scale.

---

## 2. The Shape of the Problem

Strip away the specifics and the problem has a simple shape:

> **An LLM API call appears to be a leaf operation — one HTTP request, one response — but in production it is a distributed-systems problem wearing the costume of a function call. Every team that makes such a call independently re-discovers, and independently mis-implements, the same set of cross-cutting concerns.**

The deception is in the leaf. A junior engineer's first LLM integration is three lines: construct a client, send a prompt, read a string. It works in the demo. It works in staging. It works for the first thousand requests in production.

Then the request that is supposed to be a leaf grows a tree beneath it:

- The provider returns a 500. Do you retry? How many times? With what backoff? What if the retry also fails?
- The provider takes 40 seconds instead of 2. Do you wait? For how long? What does the user see meanwhile?
- The provider returns a 429. Whose fault is that — this request, this service, or another team sharing the same key?
- The response needs to stream. Now the three lines are three hundred, and they have bugs around partial chunks and cancellation.
- Finance asks what this feature cost last month. Nobody knows.
- A second team ships a second feature and writes all of this again, differently.

None of these are model problems. They are infrastructure problems. And critically, **they do not appear at integration time — they appear at scale, in production, on the critical path of a user request, distributed across teams that have each solved them incompatibly.**

The shape of the problem, then, is not "LLM integration is hard." It is: **the hard parts of LLM integration are cross-cutting infrastructure concerns that are currently owned by nobody and re-implemented by everybody.**

---

## 3. How the Problem Emerges: A Timeline

The problem is best understood developmentally. It is not present at the start; it accretes. Understanding *how* it accretes is what reveals *where* it must be cut.

**T0 — The first feature.** One team ships one AI feature using one provider's SDK. Three lines of code. This is correct. At this stage, a gateway would be premature infrastructure — pure overhead with no duplication to eliminate. **This is important to state plainly: the gateway is wrong at T0.** The problem it solves does not yet exist.

**T1 — The first production incident.** The provider has a bad hour. The three lines had no retry and no timeout, so the feature simply breaks, and a user-facing product is down because of a transient upstream blip. The team adds retries and a timeout. They pick the numbers by intuition. The three lines are now thirty. The organization's first, private, undocumented reliability policy has been born inside one service.

**T2 — The second feature.** A different team ships a different AI feature. They have never seen the first team's thirty lines. They write their own, with different retry counts, a different timeout, and a different opinion about streaming. There are now two incompatible reliability policies. Neither is written down. Neither team knows the other exists.

**T3 — The shared-quota incident.** Both features use the same provider account, because that is how the billing was set up. The second team ships a batch job that, one afternoon, consumes the entire account's rate limit. The *first* team's user-facing feature — which did nothing wrong — starts returning 429s. The on-call engineer for the first feature debugs a problem that originates entirely in a service they cannot see, owned by a team they have to go find. This is the first time anyone realizes the resource being shared is not "requests" but "tokens against a common quota," and that nobody is governing it.

**T4 — The cost question.** Finance notices the provider invoice has grown 5× in a quarter and asks engineering to attribute it. Engineering cannot. The spend is a single undifferentiated number on a vendor invoice. There is no per-team, per-feature, or per-environment breakdown, because no such breakdown was ever captured. A spreadsheet is created. It is wrong within a week.

**T5 — The second provider.** A new model from a different vendor is meaningfully better (or cheaper, or required for a compliance reason) for one workload. Adopting it means a second SDK, a second mental model, and a second copy of every concern from T1–T4 — now multiplied across every team that wants access. The organization discovers it is not vendor-diversified; it is vendor-*multiplied*. Each provider adds its integration surface to each team.

**T6 — The migration that cannot happen.** The primary provider raises prices, degrades, or must be dropped for a compliance reason. Migrating away requires a coordinated code change across every team that integrated directly. Because each integration is bespoke, the migration is not one project; it is N projects that must all land, and the organization discovers it is locked in — not by a contract, but by the diffusion of the integration across its own codebase.

By T6, the problem is fully formed. Notice what happened: **at no single step did anyone make an obviously wrong decision.** Each team locally did the reasonable thing. The dysfunction is emergent — a property of the *absence of a shared layer*, not of any individual's mistake. This is why the problem is invisible until it is expensive: there is no single bad commit to point at.

The timeline also reveals the inflection point. The gateway is wrong at T0 and becomes right somewhere around **T2–T3 — the moment the second feature or the second shared-quota consumer appears.** That is the earliest point at which the duplication and contention it eliminates are real. Building it earlier is premature; building it later means paying down accumulated divergence.

---

## 4. The Duplicated Concerns, in Detail

The README lists the duplicated concerns. This section explains *why each one is genuinely hard*, because "just share the code" underestimates every item on this list. The difficulty is the reason they are mis-implemented, and the mis-implementation is the reason a shared, correct implementation has value.

### 4.1 Retries

Naive retries are worse than no retries. A retry loop with no jitter and no circuit awareness turns a provider's partial degradation into a self-inflicted denial-of-service: every client retries simultaneously, the provider's recovery is smothered under a retry storm, and the outage extends itself. Correct retry policy requires bounded attempts, exponential backoff with jitter, awareness of which errors are even retryable (a 400 is not), and coordination with a circuit breaker so that retries stop when the provider is known-down. Almost no first implementation gets this right, because the failure mode only appears under the exact conditions — a real outage — that are hard to test for.

### 4.2 Timeouts

A timeout is a claim about how long a response is worth waiting for, and that claim differs by workload. An interactive coding assistant and a batch content generator have opposite timeout economics. A single global timeout is wrong for at least one of them. Worse, timeouts interact with retries: a timeout that fires and triggers a retry, while the original request is still being processed upstream, can double the load and double the cost. Getting timeouts right requires per-workload tiers and coordination with the retry and idempotency logic.

### 4.3 Streaming

Streaming is not "the response in pieces." It is a different concurrency model. It introduces backpressure (what if the client reads slower than the provider writes?), cancellation (the user navigated away — stop paying for tokens now), partial failure (the stream died after emitting half an answer — you cannot transparently retry it without either duplicating or losing content), and cost accounting that must happen incrementally as tokens flow rather than once at the end. Every one of these is a place where a hand-rolled per-service implementation has a bug. See [10-streaming](10-streaming.md).

### 4.4 Authentication and secrets

Provider API keys are high-value secrets that grant spend authority. When each service holds its own copy, the key sprawls across environments, gets copied into config files, occasionally leaks into logs, and is rotated inconsistently — so a rotation misses a service and breaks it, or worse, a compromised key cannot be confidently revoked because nobody knows every place it lives. Centralizing key custody is a security requirement, not a convenience. See [14-security](14-security.md).

### 4.5 Cost tracking

You cannot track what you do not measure, and the provider's response only tells you the token count for *that* call. Turning per-call token counts into per-team, per-feature, per-environment cost attribution requires capturing the identity of the caller and the price of the model at the time of the call, and doing so on every single request without adding latency. No SDK does this because an SDK has no concept of "team" or "budget." See [15-cost-tracking](15-cost-tracking.md).

### 4.6 Caching

The cheapest LLM call is the one you do not make. But caching LLM responses is subtle: exact-match caching catches only literal duplicates, while the real savings are in *semantically equivalent* requests — which requires embeddings, a similarity threshold, and an honest reckoning with the fact that a false positive returns a confidently wrong answer. And some requests must never be cached at all (anything requiring freshness or non-determinism). A per-service cache, if it exists, is almost always naive exact-match and captures a fraction of the available savings. See [07-cache-design](07-cache-design.md).

### 4.7 Rate limiting

The resource that runs out is not requests — it is tokens against a shared provider quota. A request-count limiter does not protect the actual scarce resource, and a token limiter has to contend with the fact that token count is only *estimated* before a call and *known* after it. Enforcing this across a fleet of stateless instances is a distributed-consensus problem. See [09-rate-limiter](09-rate-limiter.md).

### 4.8 Observability

Answering "why did cost spike?" or "which team degraded p99 for everyone?" requires high-cardinality telemetry — per team, product, model, provider, and cache outcome — emitted on every request and stored affordably. Each service instrumenting itself produces incompatible, partial views that cannot be aggregated into an organizational answer. See [13-observability](13-observability.md).

**The through-line:** every item on this list is hard for a reason that is invisible at integration time and only becomes visible at scale, under failure, or at the org level. That is exactly the profile of a concern that should be owned by a shared infrastructure layer rather than re-derived per team — because the cost of getting it wrong is paid in production, and the knowledge required to get it right is exactly the knowledge a product team does not want to specialize in.

---

## 5. Failure Scenarios from the On-Call Record

Abstract concerns become convincing only as concrete incidents. Each scenario below maps to one or more of the concerns in Section 4 and to a design document that addresses it.

### Scenario A — The retry storm that extended an outage

A provider enters a 90-second period of elevated error rates — a routine blip that would have self-healed. Three services, each with its own aggressive, jitter-free retry loop, respond by retrying every failed request up to five times with no backoff. Provider-bound traffic from the organization instantly quintuples at the exact moment the provider is least able to absorb it. The 90-second blip becomes an 11-minute outage, most of it self-inflicted. Root cause: three uncoordinated, individually-reasonable retry policies summing to an organizational denial-of-service. *(Concerns 4.1, 4.7; see [11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md).)*

### Scenario B — The batch job that took down the chatbot

A data team runs an overnight batch enrichment job that makes hundreds of thousands of LLM calls. It shares a provider account with a customer-facing support chatbot. At 2 a.m. the batch job saturates the account's rate limit. The chatbot — doing nothing wrong, serving normal traffic — begins returning 429s to real customers. The chatbot's on-call engineer is paged for an outage whose cause lives in a completely different team's batch job, in a service they have no visibility into and no authority over. Resolution requires finding and throttling the batch job by hand. Root cause: an ungoverned shared quota with no token-aware limiting and no per-team isolation. *(Concerns 4.7, 4.5; see [09-rate-limiter](09-rate-limiter.md).)*

### Scenario C — The invoice nobody could explain

Finance escalates: LLM spend is up 5× quarter-over-quarter, and the board wants to know why. Engineering is asked for a breakdown by product. There is none. The spend is one number on a vendor invoice. Reconstructing attribution after the fact is impossible because the caller identity was never captured at request time. The best anyone can offer is a guess. A quarter of potential savings — duplicate prompts that a cache would have eliminated — is invisible because cache-outcome was never measured either. Root cause: cost and caching treated as afterthoughts rather than as request-time telemetry. *(Concerns 4.5, 4.6, 4.8; see [15-cost-tracking](15-cost-tracking.md), [07-cache-design](07-cache-design.md).)*

### Scenario D — The streaming cancellation leak

A coding assistant streams completions. A user triggers a suggestion, then immediately keeps typing, invalidating it. The frontend drops the connection, but the backend's hand-rolled streaming code does not propagate the cancellation upstream — it keeps consuming the provider's stream to completion and pays for every token of an answer no one will ever read. Under normal editing behavior, a large fraction of streamed tokens are for cancelled requests. The waste is invisible because, again, it was never measured. Root cause: streaming cancellation is genuinely hard and was implemented once, quickly, by a team that did not specialize in it. *(Concern 4.3; see [10-streaming](10-streaming.md).)*

### Scenario E — The migration that took two quarters

A better and cheaper model becomes available from a different provider. The platform team wants to move one workload to it. They discover the workload's provider choice is hard-coded across eleven services owned by six teams, each integration slightly different. What should be a routing change becomes a two-quarter cross-team migration project with its own program manager. Meanwhile the organization keeps paying the higher price on the old provider because the switching cost is a coordination nightmare. Root cause: applications depend on a vendor SDK instead of on a stable internal contract, so provider choice is diffused into application code. *(Concerns 4.4 and the abstraction gap; see [06-provider-abstraction](06-provider-abstraction.md).)*

### Scenario F — The silent quality degradation

A provider begins, without any error, returning truncated or lower-quality responses for a subset of requests — elevated latency with no elevated error rate, or completions that stop early. Because each service only sees its own traffic and has no shared baseline, nobody notices the pattern for days. The degradation is only visible in aggregate, across many requests and many services — exactly the view no single team has. Root cause: no centralized observability capable of distinguishing "provider is erroring" from "provider is quietly getting worse." *(Concerns 4.8, 4.1; see [13-observability](13-observability.md), [12-circuit-breaker](12-circuit-breaker.md).)*

Every one of these scenarios shares a structural signature: **the cause lives in a layer that does not exist, so the failure surfaces in a layer that cannot fix it.** That absent layer is the gateway.

---

## 6. Why the Obvious Solutions Are Insufficient

Any competent engineer proposes the same three remedies on hearing this problem. Each is insufficient, and understanding *why* is what justifies building a gateway rather than doing something cheaper.

### 6.1 "Just use the provider SDK."

The SDK abstracts the *transport* (HTTP, auth headers, serialization) but not the *vendor* and not *your policy*. It is a client library for one provider, and the problem is organizational policy across many providers and many applications. The abstraction runs the wrong direction: it hides the thing that is easy (HTTP) and exposes the thing that is hard (which vendor, with what retry budget, under whose quota, at what cost, cached how). An SDK sees one process's calls; it structurally cannot fail over to a provider it does not know exists, cannot enforce a budget it has no concept of, and cannot aggregate telemetry across services it never sees. The insufficiency is architectural, not a matter of SDK quality. You cannot solve a control-plane problem with a client library.

### 6.2 "Just write a shared internal library."

This is closer, and it is the remedy most organizations try first. A shared library can, in principle, hold one correct retry policy, one streaming implementation, one cost-tracking hook. But a library has three fatal limitations for *this* problem:

- **It runs in the caller's process, so it cannot hold shared state.** Token-aware rate limiting across a fleet, a shared cache, and a global circuit-breaker state are cross-process, cross-service concerns. A library instance in each process cannot enforce a limit that spans all processes without an external coordinating service — at which point you have built a gateway and are merely accessing it through a library.
- **It cannot be upgraded centrally.** Fixing a retry bug means every service must adopt the new version and redeploy. In a large organization, "every service upgrades a shared library" is a multi-quarter effort, and until it completes you have N versions of your policy live simultaneously. The library does not eliminate divergence; it version-controls it.
- **It is language-bound.** A library helps only the services written in the language it targets. A polyglot organization needs the same policy in every language, which means N libraries to keep in sync — reintroducing the exact duplication the library was meant to remove.

A shared library is a real improvement over per-service copy-paste, and it is not nothing. But it addresses duplication of *code* while leaving duplication of *runtime state and policy enforcement* unsolved. The concerns that require shared state — rate limiting, caching, circuit breaking, cross-service observability — are precisely the ones a library cannot own.

### 6.3 "Just buy a vendor gateway product."

Vendor products exist and can be the right call for some organizations. But for the large AI-consumers this project targets, buying has structural drawbacks covered in the README's [§7](../README.md#7-why-companies-build-this-internally): it places a third-party black box on the revenue-critical path where you cannot debug it; it inserts a margin-taking middleman into the exact spend the gateway exists to reduce; it struggles to express org-specific routing, budget, and residency policy; it expands the trust boundary for your most sensitive data; and it merely relocates lock-in one layer up. Adopting a proprietary gateway to escape provider lock-in is escaping a room by walking into a smaller one.

### 6.4 The synthesis

The obvious solutions are not wrong so much as *under-scoped*. The SDK solves transport. The library solves code duplication. The vendor product solves it for someone else's priorities. The actual problem — **shared, stateful, centrally-upgradable, language-agnostic, org-policy-aware governance of inference across many providers and many applications** — is a *networked service* sitting between applications and providers. That is not a library and not an SDK. It is a gateway. The problem statement, followed honestly, produces the shape of the solution as its only remaining option.

---

## 7. The Cost Dimension

Cost deserves its own treatment because it is simultaneously the strongest justification for the project and the concern most consistently under-measured.

**Inference cost has changed category.** When LLM spend was an experimental rounding error, its being untracked was harmless. At production scale it becomes one of the largest *variable* costs in the business — variable meaning it scales with usage, unpredictably, and can spike without a corresponding deploy. It is now a cost of goods sold for AI features, and it is being spent through an interface with no meter.

**The three cost failures compound:**

1. **It is untracked.** No per-request metering means no attribution, no forecasting, and no accountability. Finance sees a total; engineering sees nothing. (Scenario C.)
2. **It is unoptimized.** Without caching, identical and semantically-equivalent prompts are billed every time. Without routing, expensive models serve requests a cheaper model could have handled. The overspend is not a small percentage; duplicate-prompt-heavy workloads like support automation can waste a large fraction of spend on cache-missable calls alone.
3. **It is uncontrolled.** Without token-aware budgets, there is no ceiling. A runaway job or a traffic spike translates directly and immediately into an unbounded invoice, discovered only after the money is spent. (Scenario B is a reliability incident and a cost incident at once.)

**Why this maps to the gateway specifically:** each of these three failures is a request-time problem. Attribution requires capturing caller identity *on the request*. Optimization requires cache lookup and routing *on the request path*. Control requires budget enforcement *before the request is made*. None of these can be reconstructed after the fact, and none can be done by a component that does not sit on the path. Cost, properly understood, is not a reporting problem to be solved by a dashboard reading provider invoices. It is a data-plane problem, and it is solved in the same place the request is served. See [15-cost-tracking](15-cost-tracking.md).

---

## 8. The Organizational Dimension

The problem is usually presented as technical, but a large part of its cost is organizational, and ignoring that dimension leads to under-valuing the fix.

**Ownership diffusion.** When "how we call a model" lives in every service, it is owned by no one. No single team is accountable for the org's reliability against a provider, its total spend, or its migration readiness. Accountability requires a locus, and the current architecture has none. The gateway creates one: a platform team can own inference the way a platform team owns the service mesh or the CI system.

**The velocity tax.** Every product team that re-implements retries, streaming, and cost tracking is spending engineering time on infrastructure that is not their product. Multiplied across teams and re-paid every time a provider or requirement changes, this is a continuous drain on exactly the teams the organization most wants shipping product. The gateway converts N teams' recurring infrastructure work into one team's amortized investment.

**The coordination tax.** Cross-cutting changes — a new provider, a new compliance requirement, a global cost control — currently require coordinating a change across every team. That coordination is slow, error-prone, and scales superlinearly with the number of teams. A gateway makes such changes *central*: shipped once, for everyone, without touching a product team's code. This is the leverage argument, and it is why owning this layer is strategic and not merely tidy. (Scenario E is the coordination tax presented as a bill.)

**The knowledge concentration argument.** The concerns in Section 4 are hard, and doing them right requires specialized knowledge — retry storms, distributed rate limiting, streaming backpressure, semantic-cache correctness. It is unreasonable to expect every product team to hold that knowledge, and wasteful to have them each acquire it partially. Concentrating it in one team that owns one correct implementation is how organizations handle every other specialized infrastructure concern, and there is no reason inference should be the exception.

The organizational dimension reframes the project. It is not only "reduce duplication and improve reliability." It is "create a locus of ownership and a point of leverage for one of the business's largest and fastest-growing cost and reliability surfaces." That is a platform-team mandate, not a refactor.

---

## 9. Framing the Problem as a Layer

The cleanest way to see the problem — and the reason the solution is a gateway rather than anything else — is to locate it as a missing layer.

Every mature area of infrastructure resolved the same tension the same way: a proliferation of point-to-point integrations, each re-solving cross-cutting concerns, was replaced by a dedicated intermediating layer that owned those concerns once.

- Services calling services directly, each re-implementing retries, load balancing, and mTLS → the **service mesh** (Envoy, Linkerd).
- Clients calling APIs directly, each re-implementing auth, rate limiting, and routing → the **API gateway** (Kong, Envoy).
- Applications talking to databases directly, each managing connections → **connection poolers and proxies**.
- Services emitting telemetry in incompatible formats → **OpenTelemetry** and collectors.

In each case the pattern is identical: **cross-cutting concerns that were being re-solved at every integration point were extracted into an intermediating layer, turning N×M bespoke integrations into N + M integrations against a stable contract.**

LLM inference is currently pre-layer. Applications integrate directly with providers, each re-solving the concerns in Section 4, producing exactly the N×M bespoke-integration explosion that every prior generation of infrastructure eventually cut with a layer. The LLM Inference Gateway is that layer for that tension. It is the LLM-era instance of a pattern the industry has run several times and knows the shape of.

This framing does real work. It tells us what the solution *is* (an intermediating layer with a stable contract), what its non-goals *must* be (it transports and governs; it does not become the application, per [README §4](../README.md#4-non-goals)), and why the obvious under-scoped remedies fail (a library cannot be a layer because it runs in-process and cannot hold shared state). The problem, correctly located, names its own solution's category.

---

## 10. What "Solved" Looks Like

A problem statement must define its finish line, and it must do so in observable outcomes rather than features — because features are how you build the thing, and outcomes are how you know you built the right thing. The problem is solved when the following are true:

- **An application team can ship an AI feature without implementing a single concern from Section 4.** They send a request describing what they want and receive a response. Retries, timeouts, streaming, auth, caching, cost tracking, and failover are simply not their code. *(Solves: duplication, velocity tax.)*
- **A single provider's failure or degradation does not produce a user-facing outage.** Failover happens below the seam, and the application never learns it occurred. *(Solves: Scenarios A, F.)*
- **One team's traffic cannot exhaust another team's capacity or budget.** Token-aware limits and per-team isolation make Scenario B structurally impossible, not merely less likely. *(Solves: Scenario B.)*
- **Any unit of spend can be attributed to a team, product, and environment, in near real time.** The question in Scenario C has an immediate, correct answer. *(Solves: cost attribution.)*
- **Redundant provider calls are eliminated before they are billed.** Identical and semantically-equivalent requests are served from cache, subject to correctness rules, and the cache-hit rate is a measured quantity. *(Solves: cost optimization.)*
- **Switching or adding a provider is a configuration change, not a cross-team code migration.** Because applications depend only on the canonical contract, Scenario E becomes a routing edit validated with shadow traffic. *(Solves: lock-in, migration cost.)*
- **The organization has one queryable view of every request, token, dollar, and latency percentile.** Operational and financial questions are answered from telemetry, not archaeology. *(Solves: observability gap.)*
- **The gateway's own overhead is low enough that routing through it is a non-decision.** If teams have a latency reason to bypass it, the platform fails; "solved" includes the gateway being cheap enough that no one wants to route around it. *(This is the constraint that keeps every other outcome honest.)*

Note what is *not* on this list: nothing about the gateway being feature-rich, clever, or novel. The finish line is entirely about the disappearance of the failures in Sections 3–5. That is the correct test for infrastructure: it has succeeded when the problems it was built to solve stop happening and no new ones take their place.

---

## 11. Constraints and Forces

Any solution to this problem operates under forces that pull against each other. Naming them here — before the architecture — keeps the design honest, because a design that ignores a force will be defeated by it in production. These are stated as tensions, not requirements; the requirements document ([02-product-requirements](02-product-requirements.md)) will resolve them into specifics.

- **Latency vs. capability.** Every concern the gateway takes on adds work to the request path, and every millisecond added is a millisecond the application did not have before. The gateway must do a great deal (auth, limiting, cache lookup, routing) while adding little. This tension is permanent and shapes every component design.
- **Correctness vs. cost savings.** The cache and the router exist to reduce cost, but a wrong cache hit or a misrouted request to an incapable model returns a bad answer. Every cost optimization must have a correctness floor it will not cross. When the two conflict, correctness wins, and the design must say so explicitly rather than assume it.
- **Abstraction vs. fidelity.** The canonical contract must be stable enough that providers are swappable, yet expressive enough that meaningful provider capabilities (tool calling, multimodality, streaming semantics) are not flattened away. A contract that is too abstract is useless; one that is too faithful leaks the vendor and defeats its own purpose. See [06-provider-abstraction](06-provider-abstraction.md).
- **Central control vs. team autonomy.** Centralizing inference creates leverage but also a chokepoint and a potential bottleneck on team velocity. The gateway must give the organization central policy without making itself a ticket queue that teams must wait on. Configuration-driven, self-service policy is the resolution, but the tension is real.
- **Availability vs. consistency in shared state.** Token budgets and circuit-breaker state are shared across the fleet. Perfectly consistent shared state is slow; eventually-consistent shared state can briefly overspend or mis-trip. The design must choose deliberately where on this spectrum each piece of state sits. See [09-rate-limiter](09-rate-limiter.md).
- **The gateway is load-bearing, so it must be operable and evolvable.** Once every AI feature depends on it, the gateway's own failure is catastrophic and its own changes are dangerous. Being safe to run and safe to change is not a Phase-7 nicety; it is a first-order constraint that shapes the architecture from the start.

The presence of these tensions is why the problem is worth a serious design phase. If any of them were absent — if latency were free, correctness automatic, abstraction lossless — the solution would be trivial. It is the simultaneous management of all of them that makes this infrastructure rather than a script.

---

## 12. Summary: The Problem in One Paragraph

> An LLM API call is a distributed-systems problem disguised as a function call, and today every application team independently re-discovers and mis-implements the same cross-cutting concerns around it — retries, timeouts, streaming, auth, caching, cost tracking, rate limiting, failover, and observability — producing not one integration problem solved many times but many subtly-different problems, each owned by a team that considers it a distraction. This diffusion has emergent costs no single team can see or fix: self-inflicted retry-storm outages, one team's batch job exhausting another's shared quota, inference spend that cannot be attributed or controlled, streaming waste no one measures, and provider migrations that stall for quarters because vendor choice is hard-wired into application code. The obvious remedies are under-scoped — an SDK abstracts transport but not vendor or policy, a shared library cannot hold the cross-process state that rate limiting and caching require, and a vendor product relocates lock-in while placing a black box on the revenue-critical path. The problem is a missing architectural layer, the same missing layer that service meshes and API gateways once filled at their own tiers: a stateful, centrally-upgradable, language-agnostic, policy-aware intermediary that owns these concerns once, correctly, on behalf of every application and against every provider. That layer is the LLM Inference Gateway.

---

*Next: [02-product-requirements](02-product-requirements.md) turns these problems into functional and non-functional requirements, and [03-high-level-architecture](03-high-level-architecture.md) proposes the layer that solves them. Decisions made along the way are recorded in [decisions/](decisions/).*
