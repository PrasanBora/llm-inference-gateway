# ADR-0002: Stateless request-processing path

## Status

**Accepted** — Phase 0.

## Context

The gateway's data plane processes every request through the pipeline: ingress →
rate limiter/budgets → normalization → semantic cache → routing → provider
adapters, with observability and cost metering crosscutting. Some of what these
stages do is inherently *stateful*: rate-limit and budget counters accumulate
across requests, the cache remembers prior responses, circuit breakers track
per-provider health, cost meters aggregate spend.

The question is *where that state lives*: inside the request-handling process
(so an instance carries its own counters, cache, and health state), or outside
it in dedicated services that the stateless request path consults.

This is a control-plane/data-plane scaling decision. The gateway is meant to be
horizontally scaled, deployed across zones, and to fail over cleanly. Any state
pinned to a specific instance becomes a scaling constraint and a failure blast
radius. The README states the invariant directly: **the request path is
stateless; state lives in dedicated services** (Redis-class store, vector index,
config store, secrets, telemetry backend). This ADR commits to that invariant.

## Decision

The request-processing path is **stateless**. Any gateway instance can serve any
request with no dependence on state accumulated on that particular instance. All
durable or cross-request shared state is externalized to dedicated services:

- Hot shared counters and health (rate-limit/budget counters, exact cache,
  circuit-breaker state) → an in-memory Redis-class store
  ([ADR-0005](0005-redis-class-store-for-shared-state.md)).
- Semantic cache vectors → a vector index.
- Routing/policy and configuration → a config/policy store.
- Provider credentials → a secrets system
  ([ADR-0009](0009-centralized-provider-key-custody.md)).
- Logs/metrics/traces and cost records → a telemetry backend
  ([ADR-0010](0010-openTelemetry-for-observability.md)).

Instances may hold *ephemeral, non-authoritative* caches of this state (e.g. a
short-lived local copy of config, a best-effort local rate-limit pre-check) as a
latency optimization, but the external service is always the source of truth and
correctness must not depend on any instance-local copy surviving.

## Alternatives Considered

### Alternative A: Stateful instances with sticky routing

Pin each client (or key, or tenant) to a specific instance via a load balancer's
session affinity, and keep that client's counters, cache, and health locally in
that instance.

- **Pros:** State access is in-process and therefore extremely fast — no network
  hop for rate-limit checks or cache lookups. Counters are exact because a single
  owner sees all of that client's traffic. Simpler to reason about per-request.
- **Cons:** Stickiness is fragile. An instance restart, deploy, or crash loses
  that client's state and forces re-warming; failover means either losing
  counters (over-serving) or double-counting. Load is uneven — a hot tenant
  overloads its pinned instance while others idle, and you can't rebalance
  without moving state. Autoscaling fights affinity. Rolling deploys become
  stateful migrations.
- **Why rejected:** It trades away exactly the properties the gateway exists to
  provide — clean horizontal scaling and clean failover. Stickiness turns every
  deploy and every instance failure into a correctness event.

### Alternative B: Embedded state with no external dependency

Each instance keeps state locally and instances coordinate peer-to-peer
(gossip/CRDT replication) so any instance can serve any request while state
converges in the background.

- **Pros:** No hard dependency on an external store; no extra service to operate;
  local reads are fast; survives partitions gracefully with eventual
  convergence.
- **Cons:** Rate limiting and budgets need *timely* global agreement — eventual
  convergence lets clients overspend during the convergence window, which for a
  cost-control component is a direct financial leak. Gossip complexity, memory
  duplication across instances, and hard-to-debug convergence bugs are
  significant. The consistency model is weakest exactly where we need it
  strongest (money and quotas).
- **Why rejected:** The correctness cost lands on budgets and quotas, where lag
  equals overspend. A shared store gives us a single, timely source of truth for
  these counters. We accept its cost (see
  [ADR-0005](0005-redis-class-store-for-shared-state.md)) instead.

## Consequences

**Positive:**

- Instances are cattle. Scale out by adding instances behind a plain
  load balancer; scale in by removing them. No rebalancing, no state migration.
- Failover is trivial: if an instance dies, in-flight requests retry on any other
  instance, which reads the same external state. No client is stranded.
- Rolling deploys, blue/green, and zonal evacuation are ordinary because no
  instance holds anything irreplaceable.
- Rate limits, budgets, and circuit health are *global and consistent* across the
  fleet because they come from a shared source of truth, not per-instance
  guesses.

**Negative / accepted costs:**

- We now have a hard dependency on low-latency shared state. Every request that
  touches a counter, the exact cache, or circuit health pays at least one network
  round trip to the store. This puts the store on the critical path and makes its
  latency and availability our latency and availability
  ([ADR-0005](0005-redis-class-store-for-shared-state.md)).
- The external store is a shared failure domain and a potential bottleneck. We
  must design for its degradation (fail-open vs. fail-closed policies per stage)
  and protect it (connection pooling, local pre-checks, backpressure).
- Some things that would be a local function call become distributed-systems
  problems: atomic counter updates, race-free reserve/settle for budgets, cache
  stampede control — all now happen over the network.
- We forgo the raw speed of in-process state for the operability of statelessness.
  For latency-sensitive stages we mitigate with best-effort local pre-checks, but
  the authoritative check is remote.

**Assumption being bet on:** that a Redis-class store can deliver single-digit-
millisecond shared-state access reliably enough that externalizing state does not
dominate request latency. If that proves false under load, the mitigation is more
aggressive local pre-checking, not re-pinning state to instances.

## Links

- Related ADRs: [ADR-0005](0005-redis-class-store-for-shared-state.md) (the store
  that holds the hot state); [ADR-0006](0006-token-aware-rate-limiting.md)
  (reserve/settle depends on shared counters);
  [ADR-0009](0009-centralized-provider-key-custody.md) (secrets as external
  state).
- Design docs: [03-high-level-architecture](../03-high-level-architecture.md),
  [04-system-design](../04-system-design.md).
- [README](../../README.md) — stateless request-path invariant.
