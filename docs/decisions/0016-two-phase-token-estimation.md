# ADR-0016: Two-phase token estimation (coarse gate, precise reservation)

## Status

**Accepted** — Phase 4. Resolves a direct contradiction between
[15-cost-tracking §3.2](../15-cost-tracking.md) and
[04-system-design §2.3](../04-system-design.md) / [09-rate-limiter §1](../09-rate-limiter.md).

## Context

Two design documents each state, as *the correct order*, opposite orderings of
estimation and routing.

[09-rate-limiter §1](../09-rate-limiter.md) puts the limiter first and argues the
point forcefully:

> The limiter sits immediately after ingress/auth and before normalization, cache
> lookup, routing, and provider dispatch. This placement is deliberate: rejection
> must be cheaper than admission. […] **Rejection is only a defense if it happens
> before the thing being defended.**

[04-system-design §2.3](../04-system-design.md) restates it and names the price
being paid — "it therefore works from a coarse estimate, accepting some estimate
error in exchange for shedding load at the cheapest possible point."

[15-cost-tracking §3.2](../15-cost-tracking.md) asserts the reverse:

> every estimate is computed against the tokenizer of the provider the request is
> *actually* routed to — not a default. **Routing before estimation is the correct
> order**; estimating with the wrong tokenizer produces a wrong budget check.

Both arguments are individually sound. Rejection genuinely must be cheap, or the
limiter cannot defend against the cost-exhaustion attack surface that
[14-security §10](../14-security.md) treats as a security concern rather than an
operational one. And token counts genuinely differ per provider — enough that a
default tokenizer produces a materially wrong figure, which matters because
[09 §6](../09-rate-limiter.md) makes hard spend ceilings a correctness promise,
not a best-effort one.

They cannot both hold as written, because a single check cannot be both before
routing and after it. The contradiction was latent while the limiter did not
exist; it became blocking the moment Phase 4 needed to know where the estimate
comes from. It was surfaced by implementation, which is the failure mode the
design phase exists to prevent — and having surfaced, it gets resolved in the
design before more code is built on either reading.

## Decision

**Estimate twice, at different precisions, for different purposes.** The
reserve/settle protocol of [ADR-0006](0006-token-aware-rate-limiting.md) gains one
step, becoming **gate → reserve → settle**:

| Phase | Where | Precision | Purpose | Failure of accuracy costs |
|---|---|---|---|---|
| **1. Coarse gate** | Pre-normalization, immediately after auth (09 §1's position) | Provider-agnostic, length-based over the raw body | Shed obviously-inadmissible traffic at the cheapest possible point | A rejected request that should have been admitted, or vice versa — bounded by the conservatism rule below |
| **2. Precise reservation** | Post-routing, immediately before the provider call (15 §3.2's position) | The chosen provider's own tokenizer, via the adapter | Reserve against the hard ceiling with the right number | An inaccurate reservation, corrected at settle |
| **3. Settle** | Post-response / per-chunk | Provider-reported actuals | Reconcile; refund or charge the delta | Nothing — this is ground truth |

The rule that makes phase 1 safe is **conservatism, not accuracy**:

> The coarse gate MUST reject only when the request is inadmissible under the
> most favourable estimate it could plausibly have. It is a filter, not a
> reservation.

A caller is never rejected because the cheap estimator guessed high. Requests
that pass the gate are still subject to the authoritative check in phase 2, so
the gate can never *admit* something the precise check would refuse — it only
ever declines to reject early. Phase 1 is one-directional.

Phase 2 is where the reservation is actually taken, because that is the first
moment the correct tokenizer is knowable. On failover to a different provider the
reservation is re-derived for the new target, since a different tokenizer means a
different number — this is exactly why the estimate cannot be computed once and
carried.

## Alternatives Considered

### Alternative A: Follow 09 only — one coarse estimate, pre-routing

Reserve against the length-based estimate and rely on settle to correct it.

- **Pros:** Simplest. One check, one counter interaction, no second round trip on
  the hot path. Preserves cheap rejection exactly as 09 §1 argues.
- **Cons:** The reservation against a **hard** ceiling is taken with a knowingly
  wrong number. [09 §6](../09-rate-limiter.md) distinguishes hard from soft
  limits precisely because a hard ceiling must not be blown, and
  [ADR-0013](0013-split-limiter-failure-mode.md) goes as far as failing *closed*
  on store outage to protect it. Reserving 30% low against such a ceiling and
  correcting afterwards contradicts that posture: the overspend has already
  happened by the time settle notices.
- **Why rejected:** It trades a correctness promise for a latency saving on a
  path that is already dominated by provider RTT. The asymmetry is wrong.

### Alternative B: Follow 15 only — estimate once, post-routing

Move the limiter after routing so there is exactly one, accurate estimate.

- **Pros:** One estimate, always correct, no conservatism rule to reason about.
  Matches 15 §3.2 literally.
- **Cons:** Destroys the property 09 §1 is built on. A rejected request would
  first pay normalization, a cache lookup (including, where enabled, an embedding
  computation per [07 §5](../07-cache-design.md)), and a routing decision. Under
  the cost-exhaustion attack of [14 §10](../14-security.md) an attacker gets the
  gateway to perform all of that work for free, at whatever rate they choose.
  "Rejection is only a defense if it happens before the thing being defended" is
  the correct principle and this alternative abandons it.
- **Why rejected:** It converts the limiter from a defense into an accounting
  formality.

### Alternative C: A universal tokenizer for estimation

Estimate once, pre-routing, using a single tokenizer for all providers.

- **Pros:** One estimate, one code path, cheap, and more accurate than
  length-based counting.
- **Cons:** It is the specific thing 15 §3.2 forbids — "not a default". Tokenizer
  divergence between provider families is large and not a constant factor, so a
  universal tokenizer is biased per provider rather than uniformly imprecise. It
  also creates a maintenance trap: the number looks authoritative, so downstream
  code stops treating it as an estimate.
- **Why rejected:** It buys accuracy that is still wrong, while removing the
  signal that it is wrong. A visibly-coarse estimate is safer than a
  plausibly-wrong one.

### Alternative D: Gate on request-shape proxies instead of tokens

Rate-limit pre-routing on bytes, message count, and concurrency; apply
token/cost limits only post-routing.

- **Pros:** Honest — no fake token number exists anywhere. Cheap.
- **Cons:** Reintroduces the meter this project exists to reject.
  [09 §1](../09-rate-limiter.md) is titled for the argument that request-count
  limiting is the wrong meter, and a byte proxy is the same error one step
  removed: two requests of equal size can differ by orders of magnitude in output
  tokens, which is where the cost is.
- **Why rejected:** Contradicts ADR-0006's premise. Retained in spirit only —
  concurrency limits, which genuinely are shape-based, are enforced at the gate.

## Consequences

**Positive:**

- Both source requirements are satisfied without either being weakened: rejection
  stays cheap, and the reservation against a hard ceiling uses the right number.
- The conservatism rule makes phase 1 provably safe to be wrong. Because it can
  only fail to reject, its accuracy is a cost-efficiency question rather than a
  correctness one — which is the right place for a cheap heuristic.
- Failover correctness follows naturally: re-deriving the reservation per
  candidate is required by construction rather than being a special case someone
  has to remember.
- The estimator boundary is explicit, so the coarse estimator can be improved
  later (or replaced per-provider) without touching admission semantics.

**Negative / accepted costs:**

- **Two counter interactions on the admitted path**, not one. The gate is a read;
  the reservation is a read-modify-write. This lands in the NFR-LAT p99 budget,
  which [02 §3.1](../02-product-requirements.md) sized to absorb "one
  shared-state round trip" — so this decision spends that allowance and leaves
  less headroom for anything else that wants a round trip. Mitigation: the gate
  is a local/cached read wherever the limit permits it, and the measured budget
  is re-verified after the limiter lands, per the NFR-LAT-005 requirement that
  budgets are re-proven as request-path work is added.
- **Two estimators to maintain**, and a standing risk that they drift into
  disagreement in a way that surprises an operator ("why did this get admitted
  and then rejected?"). Mitigation: the gate's rejection reason and the
  reservation's rejection reason are distinct and both recorded on the request
  context, so the two decisions are never conflated in telemetry.
- **A caller can be admitted by the gate and rejected at the reservation.** This
  is correct behavior but is a worse caller experience than a single decision
  point, because the rejection arrives later. It is bounded: it can only happen
  when the coarse estimate was optimistic *and* the precise estimate crosses a
  ceiling, which is a narrow band.
- The per-provider tokenizer becomes a required part of the adapter contract for
  any provider subject to hard cost ceilings. [06 §4.1](../06-provider-abstraction.md)'s
  interface does not currently name it; that is follow-on work.

**Assumption being bet on:** that the coarse gate rejects a large enough
proportion of abusive traffic to be worth its place on the path. If in practice
almost everything reaches phase 2, the gate is pure overhead and Alternative B
becomes correct — so the gate's rejection rate should be a monitored metric, and
this ADR revisited if it trends toward zero.

## Links

- Extends: [ADR-0006](0006-token-aware-rate-limiting.md) (gate → reserve → settle
  refines reserve → settle).
- Related: [ADR-0013](0013-split-limiter-failure-mode.md) (the fail-closed posture
  on hard ceilings is what makes an inaccurate reservation unacceptable);
  [ADR-0012](0012-absolute-deadline-propagation.md) (both phases run inside the
  one deadline).
- Reconciles: [15-cost-tracking §3.2](../15-cost-tracking.md) ↔
  [04-system-design §2.3](../04-system-design.md) /
  [09-rate-limiter §1](../09-rate-limiter.md).
- Design docs: [02-product-requirements §3.1](../02-product-requirements.md)
  (NFR-LAT budget this decision spends against),
  [14-security §10](../14-security.md) (cost exhaustion as attack surface).
