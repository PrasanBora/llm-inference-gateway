# ADR-0014: Edge-cached, last-known-good configuration propagation

## Status

**Accepted** — Phase 0. Amended by
[ADR-0017](0017-cold-start-unready-and-persisted-lkg.md), which adds a persisted
last-known-good snapshot and settles the cold-start posture this ADR left
ambiguous. The propagation model below is unchanged.

## Context

The gateway's behavior is driven by policy that changes without code deploys:
routing policy ([ADR-0008](0008-routing-as-configuration.md)), rate-limit and
budget definitions ([ADR-0006](0006-token-aware-rate-limiting.md)), cache rules,
provider registries and capabilities, and residency constraints. This policy lives
in a configuration/policy store and must reach every stateless instance
([ADR-0002](0002-stateless-request-path.md)).

Two forces pull against each other. **Freshness:** a policy change (disable a
degraded provider, tighten a budget, enforce a new residency rule) should take
effect quickly and fleet-wide. **Latency and availability:** the config store must
*not* be a synchronous dependency on the hot path — a per-request fetch would add a
network round trip to every request (violating the added-latency budget,
[02 NFR-LAT-001](../02-product-requirements.md)) and make the config store a
correlated failure domain that can take the whole gateway down.

## Decision

Serve configuration from an **in-process snapshot**, refreshed **out of band**, and
fall back to **last-known-good** when the store is unavailable.

- Each instance holds the current policy as an immutable, versioned in-memory
  snapshot. Every request reads from this local snapshot — **zero network hops** on
  the path.
- A background watcher refreshes the snapshot (watch/subscribe, or poll) and
  **atomically swaps** it in when a new version arrives. In-flight requests finish
  against the version they started with; new requests see the new version. There is
  no partially-applied config.
- **Last-known-good under outage:** if the store becomes unreachable, a *running*
  instance keeps serving its last good snapshot (stale but safe) rather than
  failing. Policy changes simply stop propagating until the store returns; the data
  plane keeps running.
- **Cold-start asymmetry:** an instance that has *never* loaded config cannot invent
  a safe default (a wrong routing/residency/budget default could misroute, breach
  residency, or over-spend). Such an instance reports **not-ready** and takes no
  traffic until it has loaded a valid snapshot — it fails closed at startup, not
  open.

## Alternatives Considered

### Alternative A: Synchronous per-request config fetch

Read the authoritative config from the store on each request.

- **Pros:** Always current — no staleness window; conceptually simple ("the store
  is the truth, ask it").
- **Cons:** A network round trip on the hottest path, blowing the latency budget;
  the config store becomes a per-request dependency whose latency and availability
  bound every request; a store outage is an immediate total outage.
- **Why rejected:** Puts a synchronous external dependency on the critical path —
  exactly what the architecture forbids ([04-system-design §8](../04-system-design.md)).
  The freshness gain is not worth turning config into a hot-path SPOF.

### Alternative B: Baked-in config (deploy to change policy)

Ship configuration as part of the build; change it by redeploying.

- **Pros:** No runtime config dependency at all; fully deterministic per version;
  trivial to reason about.
- **Cons:** Defeats config-over-code ([ADR-0008](0008-routing-as-configuration.md)).
  Every policy change — disabling a degraded provider, adjusting a budget — becomes
  a full deploy, far too slow for operational reactions that must happen in seconds
  (e.g. pulling a provider mid-incident).
- **Why rejected:** The whole point of routing/limit/cache policy as configuration
  is to change behavior *without* a deploy. Baking it in removes the leverage the
  gateway exists to provide.

### Alternative C: Push-only, no last-known-good

Instances apply pushed updates but hold no durable local fallback; on store loss
they error.

- **Pros:** Always reflects the latest successful push; less local state to reason
  about.
- **Cons:** Couples data-plane availability to config-plane availability — a config
  store blip becomes a data-plane outage, the opposite of the fail-safe posture.
- **Why rejected:** Last-known-good is what lets a config outage be *invisible* to
  traffic; giving it up trades a large availability benefit for a small consistency
  gain.

## Consequences

**Positive:**

- **Zero config round trips on the hot path** — reads are a local memory access,
  protecting the latency budget.
- **Config-plane failures are survivable:** a running fleet rides out a config-store
  outage on last-known-good, degrading only the *freshness* of policy, not the
  serving of requests.
- **Atomic version swaps** mean no request ever sees a half-applied policy; behavior
  is always some coherent version.
- Policy changes remain a config edit, not a deploy — preserving the operational
  leverage of [ADR-0008](0008-routing-as-configuration.md).

**Negative / accepted costs:**

- **Bounded staleness.** Between a change landing in the store and the watcher
  swapping it in, instances serve the old policy — and different instances may
  briefly disagree during propagation. Changes are therefore *eventually*
  consistent across the fleet, not instantaneous. Time-critical changes (pull a
  provider now) are bounded by the refresh interval, which must be kept short.
- **A stale-serving instance can act on withdrawn policy** during an outage — e.g.
  keep routing to a provider an operator just disabled, until propagation resumes.
  Acceptable because the alternative (failing) is worse, and failover/circuit
  breaking still react to real provider health independently.
- **Cold-start unreadiness** means a fresh instance is briefly non-serving until it
  loads config — a deliberate trade of a little startup latency for never serving
  under an unsafe default.
- **Local snapshot memory and swap machinery** are per-instance complexity to build
  and monitor (a staleness metric is required, [13-observability](../13-observability.md)).

**Assumption being bet on:** that a short bounded staleness window is acceptable for
all policy — that no change is so urgent it cannot tolerate seconds of propagation.
Anything needing instant fleet-wide effect (a kill switch) would need a faster path
than snapshot refresh, and would be designed explicitly rather than by shortening
this interval toward per-request reads.

## Links

- Amended by: [ADR-0017](0017-cold-start-unready-and-persisted-lkg.md) — persists
  the last-known-good snapshot and settles the cold-start posture.
- Related ADRs: [ADR-0008](0008-routing-as-configuration.md) (routing policy is the
  primary config being propagated); [ADR-0002](0002-stateless-request-path.md)
  (config is external state, snapshotted locally); [ADR-0006](0006-token-aware-rate-limiting.md)
  (limit/budget definitions propagate this way too).
- Design docs: [04-system-design §6](../04-system-design.md),
  [08-routing-engine §4](../08-routing-engine.md),
  [03-high-level-architecture §4](../03-high-level-architecture.md).
- [README](../../README.md) — config-over-code principle.
