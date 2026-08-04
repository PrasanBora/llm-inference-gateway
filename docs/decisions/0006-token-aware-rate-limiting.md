# ADR-0006: Token- and cost-aware rate limiting

## Status

**Accepted** — Phase 0. Extended by
[ADR-0016](0016-two-phase-token-estimation.md), which refines this ADR's
reserve → settle cycle into gate → reserve → settle. The decision below is
unchanged.

## Context

The gateway is the enforcement point for how much load and spend each caller,
key, or tenant is allowed to push at LLM providers. Traditional API gateways
rate-limit on **request counts** (N requests per window). For LLM traffic this
is close to meaningless as a control:

- The cost and load of one request varies by *orders of magnitude*. A 50-token
  completion and a 100k-token completion are "one request" each, but their
  provider cost, their consumption of provider rate limits (which are themselves
  token-per-minute based), and their latency differ enormously.
- Providers themselves enforce **token-per-minute** and **token-per-day** limits.
  A gateway that only counts requests cannot align with, or protect against
  breaching, the limits its upstreams actually impose.
- The thing operators care about controlling is usually **money** and **token
  throughput**, not request cardinality. "Don't let team X spend more than $500
  today" and "cap this key at 200k tokens/min" are the real requirements.

The complication is that the primary quantity — tokens — is **not fully known at
admission time**. We can count/estimate the input tokens of a request before
sending it, but the *output* token count (the larger and more variable part) is
only known after the provider generates the response. So a token-aware limiter
has to make an admission decision on an estimate and correct it against reality.

This decision builds on the stateless path ([ADR-0002](0002-stateless-request-path.md))
and the shared atomic counters in the Redis-class store
([ADR-0005](0005-redis-class-store-for-shared-state.md)).

## Decision

Rate limiting and budgeting are **token- and cost-aware**, enforced with a
**reserve-on-estimate / settle-on-actual** protocol:

1. **Estimate.** At admission, the limiter estimates the request's token cost:
   input tokens are counted from the canonical request; output tokens are
   bounded by the request's `max_tokens` (or a policy default cap when unset).
   Cost is derived from the target model's price.
2. **Reserve.** The limiter atomically reserves the estimated tokens/cost against
   the relevant counters (per key/tenant/budget) in the shared store. If the
   reservation would exceed a limit, the request is rejected *before* it reaches
   a provider. Reservations carry a TTL so an abandoned/failed request's hold is
   automatically released.
3. **Settle.** When the response completes (including the final usage numbers
   from the provider, or metered token counts for streaming), the limiter
   settles: it replaces the reservation with the *actual* consumption, releasing
   over-reserved amounts or recording the true (occasionally higher) figure.

Limits are expressed primarily in tokens and cost (per minute / per day / per
budget period), with request-count limits available as an *additional*, coarser
guard rather than the primary control.

## Alternatives Considered

### Alternative A: Request-count limiting only

Limit purely on requests per window, as a conventional API gateway does.

- **Pros:** Trivial to implement (a single atomic counter per window, no
  estimation, no settle step); predictable; well-understood algorithms
  (token-bucket/sliding-window on request count).
- **Cons:** Does not control the quantities that matter (tokens, money) and does
  not align with providers' token-based limits. A single abusive large request
  can blow a budget or trip a provider's TPM limit while sitting well under any
  request-count cap. Effectively no protection against the dominant risk.
- **Why rejected:** It fails at the actual job — controlling spend and token
  throughput. We keep request-count as a *secondary* guard (cheap protection
  against pathological request rates) but not as the primary control.

### Alternative B: Post-hoc billing caps (measure, then cut off)

Don't gate admission on tokens at all. Meter actual usage after the fact and
disable a key once it crosses a threshold.

- **Pros:** Perfectly accurate (uses only real usage, no estimation); simple
  admission path (let everything through); no reserve/settle machinery.
- **Cons:** Enforcement lags reality. Between crossing the cap and the meter
  reacting, unbounded spend can occur — a single burst of large requests can
  overshoot a budget massively before the cutoff fires. It converts a *limit*
  into a *notification*. For a cost-control component this is the central failure
  mode.
- **Why rejected:** A budget that can be arbitrarily overshot is not a budget.
  Reserve-on-estimate gives us *pre-admission* enforcement that bounds overshoot
  to roughly one in-flight request's worth per limiter, which is the property we
  need. (We still keep post-hoc metering — as reconciliation and reporting, not
  as the enforcement mechanism.)

## Consequences

**Positive:**

- Limits are enforced in the units operators actually care about — tokens and
  money — and align with providers' own token-based limits, so the gateway can
  protect upstreams from TPM breaches.
- Enforcement is *pre-admission*: a request that would breach a budget is
  rejected before spending anything, bounding overshoot to at most the
  in-flight/estimation error rather than an unbounded burst.
- Reservation TTLs mean crashed or abandoned requests self-heal — holds expire
  without manual cleanup, consistent with the stateless path.
- Settle-on-actual keeps counters honest over time, so estimation error does not
  accumulate.

**Negative / accepted costs:**

- **Estimation is imperfect and asymmetric.** Output length is unknown at
  admission, so we reserve against `max_tokens`, which is usually an
  overestimate. This makes the limiter *conservative*: it can reject requests
  that would in fact have fit, because it must reserve for the worst case. Tuning
  the estimate (e.g. learned output-length priors) is future work
  ([16-roadmap](../16-roadmap.md)); until then we accept some over-rejection as
  the price of not over-spending.
- **Two round trips to the counter store per request** (reserve, then settle)
  instead of one, adding load and latency to the store on the critical path
  ([ADR-0005](0005-redis-class-store-for-shared-state.md)).
- **Reserve/settle is a distributed protocol with edge cases**: a settle that
  never arrives (relies on TTL), a settle whose actual exceeds the reservation
  (a real but bounded overspend we record honestly), streaming requests where the
  actual accrues over time. Each is handled, but each is complexity we now own.
- **Pricing and tokenizer accuracy become correctness inputs.** Cost enforcement
  is only as good as our per-model price table and token counting; drift in
  either silently miscounts budgets. This couples the limiter to the cost-metering
  data ([15-cost-tracking](../15-cost-tracking.md)).

**Assumption being bet on:** that per-request estimation (input exact, output
bounded by `max_tokens`) is accurate enough that conservative reservation does
not cause unacceptable over-rejection. If it does, the fix is better output
estimation, not abandoning reserve/settle.

## Links

- Extended by: [ADR-0016](0016-two-phase-token-estimation.md) — refines
  reserve → settle into gate → reserve → settle.
- Related ADRs: [ADR-0002](0002-stateless-request-path.md) (counters are external
  shared state); [ADR-0005](0005-redis-class-store-for-shared-state.md) (atomic
  reserve/settle relies on the store's primitives).
- Design docs: [09-rate-limiter](../09-rate-limiter.md),
  [15-cost-tracking](../15-cost-tracking.md), [16-roadmap](../16-roadmap.md).
- [README](../../README.md) — token-aware rate limiter & budgets stage.
