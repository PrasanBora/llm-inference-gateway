# ADR-0008: Routing policy as hot-reloadable configuration

## Status

**Accepted** — Phase 0.

## Context

The routing engine decides, for each canonical request, which provider/model
actually serves it — subject to capability matching
([ADR-0003](0003-capability-based-provider-abstraction.md)), health/circuit
state, cost, latency, and failover order. Routing policy is exactly the kind of
thing that changes often and for non-engineering reasons:

- A provider has an outage and traffic must shift *now*.
- A cheaper or faster model becomes available and should take a share of traffic.
- A tenant negotiates a contract that pins them to a specific provider/region.
- An operator wants to canary a new provider at 5% before committing.
- A price change makes a previously-secondary provider the cost-optimal primary.

If routing policy is expressed in **code**, every one of these is a code change,
review, build, and deploy — far too slow for an outage response and far too
heavyweight for a routine traffic-share tweak, and it puts routing changes in the
hands of engineers rather than the operators who own the decisions.

The design goal is **provider-migration-as-config** and **no-code policy
change**: shifting traffic between providers, adjusting failover chains, and
setting per-tenant routing should be data changes that take effect quickly,
without redeploying the data plane. This rests on the canonical model
([ADR-0001](0001-canonical-request-model.md)) making providers interchangeable
and on capability profiles ([ADR-0003](0003-capability-based-provider-abstraction.md))
making routing safe.

## Decision

Routing policy is expressed as **hot-reloadable configuration**, held in the
config/policy store (external state per
[ADR-0002](0002-stateless-request-path.md)), not compiled into the data plane.

- Policy is **data**: declarative rules describing how logical models and
  capability requests map to concrete provider/model targets, with weights for
  traffic splitting, ordered failover chains, per-tenant/route overrides, and
  cost/latency preferences.
- Changes are **hot-reloaded**: the data plane picks up new policy without a
  restart or redeploy, within a bounded propagation delay, using change
  propagation from the config store (e.g. pub/sub invalidation per
  [ADR-0005](0005-redis-class-store-for-shared-state.md)) plus a short-lived
  local cache of the active policy.
- Policy changes are **versioned and auditable** in the config store, so a
  routing change is a reviewable, revertible artifact even though it is not code.
- The routing *engine* (the mechanism that evaluates policy) is code; the
  *policy* (what to do) is configuration. This ADR is about that split.

## Alternatives Considered

### Alternative A: Hard-coded routing in the data plane

Express routing decisions directly in the gateway's code — conditionals,
provider-selection logic, failover order in source.

- **Pros:** Simplest to build initially; full expressive power of a programming
  language; no config schema to design; routing logic is unit-testable as code.
- **Cons:** Every routing change is a deploy. Outage response is gated on
  build/release time. Operators can't change policy without engineers.
  Per-tenant routing means either a combinatorial explosion of code branches or
  ad-hoc data lookups that reinvent configuration badly. Provider-migration
  becomes a code project.
- **Why rejected:** It makes the most operationally time-sensitive change
  (shifting traffic off a failing provider) the slowest kind of change. The whole
  value of a control plane is decoupling policy from redeploy.

### Alternative B: ML / predictive routing now

Route with a learned model that predicts the best provider per request from
features (predicted cost, latency, quality) in real time.

- **Pros:** Potentially optimal routing — adapts to live conditions, could
  squeeze out cost/latency/quality gains a static policy can't; a compelling
  long-term capability.
- **Cons:** Opaque and hard to reason about, audit, or override — the opposite of
  what operators need during an incident ("why did it route here?" must have a
  clear answer). Needs training data, a feedback loop, and evaluation
  infrastructure we don't have at Phase 0. Failure modes are subtle
  (mis-prediction quietly degrades quality). It's a large bet layered on top of
  routing basics that don't exist yet.
- **Why rejected:** It's premature. We need explainable, operator-controllable
  routing first, and configuration provides that. Predictive/adaptive routing is
  on the roadmap ([16-roadmap](../16-roadmap.md)) as a *layer on top of* the
  config-driven engine — it can *inform* policy (e.g. suggest weights) without
  replacing the auditable configuration as the source of truth.

## Consequences

**Positive:**

- **Provider-migration-as-config**: shifting traffic between providers, changing
  failover order, or pinning a tenant is a config edit that propagates in
  seconds — the core operational capability of the control plane.
- **No-code, fast incident response**: an operator drains a failing provider
  without engineering involvement or a deploy.
- Policy is **auditable and revertible** as versioned data, so routing history is
  inspectable and mistakes roll back cleanly.
- Per-tenant/route overrides are expressible as data without code branching, and
  canary/weighted rollouts are just weights.

**Negative / accepted costs:**

- **Configuration is now a program in a weaker language.** As routing needs grow
  (conditionals, precedence, overrides, weights), the config schema accretes
  expressiveness and starts to resemble a DSL — with the validation, versioning,
  and "why did this route here?" debuggability burden that implies, but without a
  general-purpose language's tooling. We own that schema's design and evolution.
- **A bad config change can misroute or break routing fleet-wide, fast** — the
  same hot-reload speed that helps in an incident also propagates mistakes
  quickly. We must invest in config validation, staged rollout, and safe defaults
  (e.g. reject a policy that leaves a logical model with no viable target) to
  contain this.
- **Propagation is not instantaneous or perfectly consistent.** During the
  hot-reload window, different instances may briefly run different policy
  versions. Routing must tolerate this (no correctness dependence on all
  instances being on the same version at the same instant), which constrains what
  a policy change can safely assume.
- **A stale local policy cache can outlive a change** if invalidation is missed;
  we bound this with TTLs, accepting a small worst-case staleness window.

**Assumption being bet on:** that routing needs can be expressed declaratively
without requiring arbitrary code, and that config validation can catch dangerous
policies before they propagate. If policy genuinely needs Turing-complete logic,
the answer is a constrained, sandboxed policy language — still data, still
auditable — not routing logic scattered back into the data-plane code.

## Links

- Related ADRs: [ADR-0001](0001-canonical-request-model.md) (interchangeability
  that makes config-driven routing meaningful);
  [ADR-0003](0003-capability-based-provider-abstraction.md) (routing consumes
  capability profiles); [ADR-0002](0002-stateless-request-path.md) (policy is
  external state); [ADR-0005](0005-redis-class-store-for-shared-state.md) (change
  propagation).
- Design docs: [08-routing-engine](../08-routing-engine.md),
  [16-roadmap](../16-roadmap.md).
- [README](../../README.md) — routing engine stage.
