# Architecture Decision Records

This directory is the **decision log** for the LLM Inference Gateway. It records
the load-bearing architectural choices made during Phase 0 (design), the forces
that shaped them, the alternatives that were rejected, and the consequences —
good and bad — that we knowingly accepted.

For what the gateway *is* (a provider-agnostic control/data plane between
applications and LLM providers) and how the pipeline is structured, see the
[README](../../README.md).

## What an ADR is

An Architecture Decision Record captures a single significant decision: the
context that forced it, the option we chose, the options we didn't, and what
follows from the choice. Each ADR is short, immutable once accepted, and
narrowly scoped to one decision.

An ADR is **not** design documentation. The design docs (`../NN-name.md`)
describe *how the system works today* and are updated continuously. An ADR
describes *why we committed to a direction at a point in time* and is frozen —
if the direction changes, we write a new ADR that supersedes the old one rather
than editing history.

## Why this project keeps them

Per README §13 (development philosophy), the ADR log is the project's **memory**.
Infrastructure lives for years and outlives the people who built it. A future
engineer — deciding whether it is safe to change the streaming transport, or
why the request path refuses to hold state, or why the cache is off by default —
needs to recover the *reasoning*, not just the outcome. Without a decision log,
every such question forces someone to re-run the original argument from scratch,
usually with less context than we have now, and often arriving at a worse answer
because the constraints that drove the original decision are invisible.

The test for whether something belongs here: **would reversing this decision be
expensive, and would a competent engineer six months from now reasonably ask
"why on earth did they do it this way?"** If yes, it gets an ADR.

## Lifecycle and statuses

Every ADR carries a status:

- **Proposed** — written and under discussion; not yet binding.
- **Accepted** — agreed and in force. The decision governs the design.
- **Deprecated** — no longer recommended, but not replaced by a specific
  successor. Kept for historical context.
- **Superseded by ADR-XXXX** — replaced by a later decision. The record stays;
  the link points forward to what replaced it.

Accepted ADRs are immutable. We do not silently rewrite them. A changed mind
produces a new ADR and a status change on the old one. This is what makes the
log trustworthy as history.

## The log

All seventeen decisions below are **Accepted** and in force. ADRs 0001–0015 are
**Phase-0 design decisions** — committed on the basis of design reasoning, and
explicitly revisable as implementation and production traffic validate or refute
the assumptions behind them. ADRs 0016 and 0017 were written later, during
implementation, because implementing the design surfaced a contradiction and an
ambiguity the design set did not resolve. Where a decision rests on an assumption
we expect to test, the Consequences section says so.

| ADR | Title | Status | Summary |
|-----|-------|--------|---------|
| [0000](0000-template.md) | ADR template | — | The reusable structure every ADR follows. |
| [0001](0001-canonical-request-model.md) | Canonical request/response model | Accepted | A provider-neutral canonical form is the internal spine; providers translate to/from it. |
| [0002](0002-stateless-request-path.md) | Stateless request path | Accepted | The request-processing path holds no durable state; all shared state lives in external services. |
| [0003](0003-capability-based-provider-abstraction.md) | Capability-based provider abstraction | Accepted | Callers request capabilities or logical models; the gateway degrades predictably and gates provider-specific power behind explicit opt-in. |
| [0004](0004-sse-for-streaming.md) | SSE as the default streaming transport | Accepted | Server-Sent Events is the default streaming surface, trading bidirectionality for simplicity and ubiquitous compatibility. |
| [0005](0005-redis-class-store-for-shared-state.md) | Redis-class store for hot shared state | Accepted | An in-memory Redis-class store backs rate-limit counters, exact cache, and circuit health, chosen for latency over strong consistency. |
| [0006](0006-token-aware-rate-limiting.md) | Token- and cost-aware rate limiting | Accepted — extended by [0016](0016-two-phase-token-estimation.md) | Limits are enforced on tokens and cost via reserve-on-estimate / settle-on-actual, not request counts alone. |
| [0007](0007-semantic-cache-correctness-threshold.md) | Semantic cache correctness threshold | Accepted | Semantic caching is opt-in and conservatively gated; correctness outranks hit-rate. |
| [0008](0008-routing-as-configuration.md) | Routing as hot-reloadable configuration | Accepted | Routing policy is data, not code — enabling provider-migration-as-config and no-code policy change. |
| [0009](0009-centralized-provider-key-custody.md) | Centralized provider key custody | Accepted | Provider API keys are held centrally in a dedicated secrets system, never by client apps. |
| [0010](0010-openTelemetry-for-observability.md) | OpenTelemetry for observability | Accepted | OpenTelemetry is the instrumentation standard for logs, metrics, and traces. |
| [0011](0011-async-execution-model.md) | Asynchronous event-loop execution model | Accepted — partially superseded by [0015](0015-go-for-request-path.md) | A non-blocking async loop with a bounded CPU-offload pool, chosen to hold many idle streams cheaply; virtual threads left open for revisit. |
| [0012](0012-absolute-deadline-propagation.md) | Absolute deadlines over per-hop timeouts | Accepted | One absolute deadline is threaded through every stage and attempt, so retry × failover cannot silently blow the end-to-end promise. |
| [0013](0013-split-limiter-failure-mode.md) | Split limiter failure mode | Accepted | On shared-store outage: fail-open (local coarse bucket) for rate limits, fail-closed for hard spend caps. |
| [0014](0014-config-propagation.md) | Edge-cached, last-known-good config propagation | Accepted — amended by [0017](0017-cold-start-unready-and-persisted-lkg.md) | Config is served from an in-process snapshot refreshed out of band, with last-known-good under store outage and fail-closed cold start. |
| [0015](0015-go-for-request-path.md) | Go for the request-path runtime | Accepted | Go is the request-path language; goroutines resolve ADR-0011's open virtual-thread question, and `context` carries deadlines and cancellation. |
| [0016](0016-two-phase-token-estimation.md) | Two-phase token estimation | Accepted | Estimate twice: a conservative pre-routing gate keeps rejection cheap, an authoritative post-routing reservation uses the target provider's tokenizer. Resolves a 15 ↔ 04/09 contradiction. |
| [0017](0017-cold-start-unready-and-persisted-lkg.md) | Cold start stays unready; last-known-good is persisted | Accepted | An instance with no configuration starts and stays unready rather than exiting, and last-known-good is persisted to disk so a restart during a config-store outage has a fallback. |

### How these interact

Four pairs are worth reading together, because the later ADR changes how the
earlier one should be read:

- **[0011](0011-async-execution-model.md) ↔ [0015](0015-go-for-request-path.md)** —
  0011 chose an async model and left the virtual-thread question open. 0015
  closes it: goroutines. 0011's execution model and stage contract are unchanged.
- **[0006](0006-token-aware-rate-limiting.md) ↔ [0016](0016-two-phase-token-estimation.md)** —
  0006 established reserve → settle. 0016 refines it into gate → reserve →
  settle, so that rejection stays cheap without making the reservation
  imprecise. It also reconciles a direct contradiction between two design docs
  about whether estimation precedes or follows routing.
- **[0014](0014-config-propagation.md) ↔ [0017](0017-cold-start-unready-and-persisted-lkg.md)** —
  0014 established the in-process snapshot and last-known-good. 0017 adds
  persistence for that snapshot and settles the cold-start posture 0014 left
  ambiguous, in favour of unready-not-exit.
- **[0013](0013-split-limiter-failure-mode.md) ↔ [0016](0016-two-phase-token-estimation.md)** —
  0013's fail-closed posture on hard spend ceilings is precisely what makes an
  imprecise reservation unacceptable, which is the force 0016 responds to. 0013
  is unchanged; 0016 depends on it.

[0007](0007-semantic-cache-correctness-threshold.md) stands alone and is
unamended, but note that its opt-in is expressed three times in the shipped
configuration's zero value — `enabled: false`, empty `safe_classes`, and empty
`calibration_ref` — so a deployment that pastes the block in with only
`enabled: true` gets a tier that still refuses to serve. That is the ADR working
as designed, not a bug.

## Adding a new ADR

1. Copy [`0000-template.md`](0000-template.md) to the next number.
2. Fill in every section. An ADR with an empty Alternatives or Consequences
   section is not done — those sections are the entire point.
3. Add a row to the table above.
4. Open it as **Proposed**; move to **Accepted** once agreed.
