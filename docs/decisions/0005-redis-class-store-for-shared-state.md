# ADR-0005: Redis-class in-memory store for hot shared state

## Status

**Accepted** — Phase 0.

## Context

The stateless request path ([ADR-0002](0002-stateless-request-path.md)) pushes
all shared state out of gateway instances into external services. A specific
class of that state is **hot**: it is read and/or written on the critical path of
nearly every request, and stale or slow access directly degrades correctness or
latency. Concretely:

- **Rate-limit and budget counters** — checked and updated on every request, with
  reserve/settle semantics ([ADR-0006](0006-token-aware-rate-limiting.md)). Must
  be globally consistent and updated atomically or clients overspend.
- **Exact-match cache** — deterministic response cache keyed on the canonical
  request; a fast lookup on the request path.
- **Circuit-breaker / provider health state** — shared across instances so the
  whole fleet reacts to a failing provider together rather than each instance
  learning independently.

These share a profile: small values, very high read/write rate, extreme latency
sensitivity, need for atomic read-modify-write, and tolerable (even desirable)
volatility — most of this state is reconstructable and short-lived. This is
distinct from the semantic cache's vector index and from the config/policy and
secrets stores, which have different access patterns and are covered by their own
decisions.

The tension is **consistency vs. latency**. We need atomic, globally-visible
counter updates fast enough to sit on every request without dominating latency.

## Decision

We use an **in-memory, Redis-class key-value store** as the backing service for
hot shared state: rate-limit/budget counters, the exact-match cache, and
circuit-breaker health. "Redis-class" means an in-memory data-structure store
with sub-millisecond-to-low-single-digit-millisecond latency, atomic operations
(including atomic counters and server-side scripting for compound
reserve/settle logic), TTL-based expiry, and pub/sub for change propagation. It
is deployed as a managed/clustered dedicated service, not embedded in gateway
instances.

We rely on its atomic primitives for correctness of counters and reserve/settle,
its TTLs for cache and reservation expiry, and its speed to keep the shared-state
hop cheap enough to sit on the request path.

## Alternatives Considered

### Alternative A: Relational database (RDBMS)

Hold counters, cache, and health rows in a transactional SQL database.

- **Pros:** Strong consistency and durability; ACID transactions make
  reserve/settle straightforward; one familiar system; rich querying for
  reporting.
- **Cons:** Latency is one to two orders of magnitude worse than an in-memory
  store for the tiny, ultra-frequent updates we do — putting an RDBMS on every
  request's counter path would dominate gateway latency. High-contention counter
  rows create lock contention and hot-row problems. Durability we don't need for
  volatile counters is paid for on every write. It does not scale to this write
  rate cheaply.
- **Why rejected:** The access pattern (huge volume of tiny atomic updates,
  latency-critical, volatility-tolerant) is the exact opposite of what an RDBMS
  is optimized for. We do use durable stores for *durable* records (cost
  history, config), just not for hot counters.

### Alternative B: Per-instance local state + gossip

Keep counters and health locally in each instance and reconcile via gossip.

- **Pros:** Fastest possible reads (in-process); no external dependency on the
  request path; survives store outages.
- **Cons:** Eventual consistency means counters lag across the fleet, and lag on
  a *budget* counter is literally money overspent during the convergence window.
  This is the same objection raised and rejected in
  [ADR-0002](0002-stateless-request-path.md), Alternative B — it moves the
  consistency problem into the request path rather than solving it.
- **Why rejected:** Timely global consistency for money and quotas is the whole
  point; gossip gives us weakest consistency exactly there. A shared atomic store
  gives it directly.

### Alternative C: Dedicated coordination/consensus service

Use a strongly-consistent coordination service (Raft/Paxos-based) as the source
of truth for counters and health.

- **Pros:** Linearizable, strongly consistent, purpose-built for correctness-
  critical shared state; no overspend windows at all.
- **Cons:** Consensus writes are markedly slower than in-memory single-node
  atomic ops; throughput ceilings are far lower than our per-request write rate;
  it is designed for low-volume critical metadata (leader election, config
  epochs), not high-frequency request-path counters. Operationally heavier.
- **Why rejected:** It optimizes for a consistency level stronger than we need at
  a throughput/latency cost we can't afford on the request path. We accept a
  slightly weaker model (a single-writer-region in-memory store with atomic ops)
  to keep the per-request cost low. A coordination service may still be used for
  genuinely low-volume control-plane metadata, but not for hot counters.

## Consequences

**Positive:**

- Shared-state access on the request path is fast (sub-ms to low single-digit
  ms), keeping the externalized-state tax from [ADR-0002](0002-stateless-request-path.md)
  affordable.
- Atomic counters and server-side scripting give race-free reserve/settle
  ([ADR-0006](0006-token-aware-rate-limiting.md)) and race-free cache and
  circuit-state updates without distributed-transaction machinery.
- TTLs handle expiry (reservations, cache entries, transient health) for free,
  which removes a class of cleanup logic.
- Pub/sub lets circuit-state and config invalidations propagate to all instances
  quickly.

**Negative / accepted costs:**

- The store is a **shared failure domain on the critical path**. If it is slow or
  unavailable, every rate-limited/cached request is affected. We must define
  explicit degradation policy per consumer: e.g. rate limiting may fail-closed
  (protect providers/budgets) or fail-open (protect availability) — a deliberate
  choice per policy, not a default — and cache lookups fail-open (miss → proceed).
- In-memory storage is **volatile**. A store failover or flush can lose counter
  state; a lost budget counter could briefly under-count spend. We accept this
  for volatile hot state and keep the *authoritative durable* cost record in the
  telemetry/cost backend ([ADR-0010](0010-openTelemetry-for-observability.md)),
  reconciling against it rather than treating the hot counter as the ledger.
- Consistency is not linearizable. A clustered Redis-class deployment with
  replicas can serve a brief stale read on failover; reserve/settle windows can
  double-count or under-count at the edges. We bound overspend by reserving on
  estimate and settling on actual, but we do not eliminate small edge errors.
- We now operate and scale another stateful service (memory sizing, eviction
  policy, clustering, failover) — real operational surface, and its capacity
  becomes a gateway scaling limit.

**Assumption being bet on:** that a Redis-class store sustains our request-path
read/write rate at low latency, and that the weaker-than-linearizable consistency
is acceptable given reserve/settle bounding. If overspend at the edges proves
material, the fix is tighter reservation logic (or, for specific tenants, a
stronger backing store), not abandoning the in-memory store for the common case.

## Links

- Related ADRs: [ADR-0002](0002-stateless-request-path.md) (why this state is
  external at all); [ADR-0006](0006-token-aware-rate-limiting.md) (reserve/settle
  relies on atomic counters here); [ADR-0007](0007-semantic-cache-correctness-threshold.md)
  (the *semantic* cache uses a vector index, distinct from the exact cache here);
  [ADR-0010](0010-openTelemetry-for-observability.md) (durable cost ledger the
  hot counters reconcile against).
- Design docs: [04-system-design](../04-system-design.md),
  [09-rate-limiter](../09-rate-limiter.md), [12-circuit-breaker](../12-circuit-breaker.md).
- [README](../../README.md) — state lives in dedicated services.
