# ADR-0013: Split limiter failure mode — fail-open rate, fail-closed budget

## Status

**Accepted** — Phase 0.

## Context

Token-aware rate limiting and budgeting ([ADR-0006](0006-token-aware-rate-limiting.md))
depend on a shared counter store ([ADR-0005](0005-redis-class-store-for-shared-state.md))
that every stateless instance ([ADR-0002](0002-stateless-request-path.md)) consults
on the request path. That store can be slow or unreachable. When an instance
*cannot check a limit*, it must choose, per request, between two failure modes:

- **Fail-open** — admit the request despite being unable to verify the limit.
  Preserves availability; risks transient over-admission and over-spend while
  limits go briefly unenforced.
- **Fail-closed** — reject the request because it cannot be verified. Preserves the
  limit guarantee; converts a counter-store blip into a **full traffic outage** for
  every affected principal.

A single uniform choice is wrong, because the two things the limiter enforces have
**opposite cost-of-failure**. A rate/fairness limit exists to smooth load; briefly
relaxing it is recoverable. A hard budget/spend cap exists to prevent irreversible
overspend; relaxing it defeats its only purpose exactly when it matters. This is
the availability-vs-consistency tension from [01 §11](../01-problem-statement.md#11-constraints-and-forces)
made concrete at the point of a dependency failure.

## Decision

**Split the failure mode by limit type.**

- **Rate / fairness / smoothing limits → fail-open, with a conservative local
  cap.** On loss of the shared store, an instance falls back to a **local
  per-instance token bucket** — a coarse limit that still throttles the worst abuse
  without the shared counter. Global exactness is given up (the fleet may
  collectively over-admit by a bounded margin); the service stays up.
- **Hard budget ceilings / spend caps → fail-closed.** If the store cannot confirm
  a principal is under a hard cap, requests against that cap are **rejected**.
  Availability for those principals is given up to preserve the one guarantee whose
  violation is unrecoverable — money spent cannot be un-spent.

Every such decision is recorded on the request context's `degradations` field
([04-system-design §3, §9](../04-system-design.md)) so that "served under a
fail-open limiter" and "rejected under fail-closed budget" are both observable
after the fact.

## Alternatives Considered

### Alternative A: Uniform fail-open

On store outage, admit everything.

- **Pros:** Maximum availability; a counter-store outage never causes a rejection;
  simplest single rule.
- **Cons:** A spend cap that evaporates the moment the store hiccups is not a cap.
  Under a burst during an outage, unbounded overspend can occur precisely when
  nobody is watching. It sacrifices the irreversible guarantee to protect the
  recoverable one — backwards.
- **Why rejected:** It fails the one thing that cannot be undone (overspend) to
  protect something that can (throughput).

### Alternative B: Uniform fail-closed

On store outage, reject everything that can't be checked.

- **Pros:** No limit is ever violated; strong correctness.
- **Cons:** Turns a transient dependency blip into a **total outage** for all
  traffic, including the vast majority of requests nowhere near any limit. A
  brief, recoverable store problem becomes a full-blown incident — a self-inflicted
  outage far worse than brief over-admission.
- **Why rejected:** The blast radius is catastrophic and wildly disproportionate to
  the risk (most requests are not near a limit).

## Consequences

**Positive:**

- The design protects the **irreversible** thing (money) with consistency and the
  **recoverable** thing (throughput/fairness) with availability — each limit gets
  the failure mode whose risk it can actually afford.
- A shared-store outage degrades gracefully: rate limiting drops to a coarse local
  bucket rather than vanishing or blacking out traffic; only hard-capped principals
  see rejections, and only when their cap genuinely cannot be verified.
- Every degradation is observable (`degradations`), so operators can quantify "how
  much traffic ran under fail-open limits during the incident."

**Negative / accepted costs:**

- **Two code paths and two mental models.** The limiter must classify every limit
  as rate-class or hard-cap-class and implement both failure modes correctly —
  more complexity than one uniform rule.
- **Bounded fleet-wide over-admission during outages.** Local coarse buckets do not
  coordinate, so the fleet can collectively exceed a soft/rate limit by up to
  roughly (per-instance cap × instances) until the store returns. This is accepted
  and should be monitored ([09-rate-limiter §11](../09-rate-limiter.md)).
- **Availability hit for hard-capped principals** precisely during a store outage —
  a deliberate trade, but a real unavailability for those specific callers.

**Assumption being bet on:** that hard spend caps are a minority of limits and
apply to a minority of traffic, so fail-closing them during a store outage affects
few requests, while fail-opening the common rate limits keeps the bulk of traffic
flowing. If hard caps become the common case, the availability cost of fail-closed
grows and the classification would need revisiting.

## Links

- Related ADRs: [ADR-0006](0006-token-aware-rate-limiting.md) (what is being
  limited); [ADR-0005](0005-redis-class-store-for-shared-state.md) (the store whose
  outage triggers this decision); [ADR-0002](0002-stateless-request-path.md)
  (local fallback buckets are per-instance);
  [ADR-0016](0016-two-phase-token-estimation.md) (the fail-closed posture decided
  here is what makes an imprecise reservation unacceptable there).
- Design docs: [09-rate-limiter §7](../09-rate-limiter.md),
  [04-system-design §9.4, §11.4](../04-system-design.md),
  [14-security](../14-security.md) (cost-exhaustion as an attack surface).
- [README](../../README.md) — token-aware rate limiting & budgets.
