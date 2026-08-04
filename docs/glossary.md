# Glossary

Terms that carry a specific, load-bearing meaning in this project and a looser or
different one elsewhere. Each entry says what the term means **here**, and — where
the confusion is predictable — what it is often mistaken for.

This is a reference for the design set, not a summary of it. Where a term has a
home document, the entry points at it.

---

## Canonical form (the spine)

The provider-neutral request, response, error, stream-event, and capability types
defined in [`internal/canonical/`](../internal/canonical/). Callers depend on
these; every provider is translated to and from them
([ADR-0001](decisions/0001-canonical-request-model.md),
[06 §4.2](06-provider-abstraction.md)).

The invariant is mechanical rather than stylistic: **nothing in the canonical
package may name a vendor or carry a vendor field.** A provider name or vendor
field name appearing outside an adapter package is a defect regardless of
behavior, because it is a future migration break. The conformance suite enforces
this by serializing every canonical artifact an adapter produces and searching it
for a curated vocabulary of vendor spellings
(`conformance.SharedVendorVocabulary`).

"Spine" is the same thing viewed structurally: it is the one shape every stage
between ingress and egress reads, so a stage can be added, removed, or reordered
without any other stage learning about it.

*Not to be confused with:* a lowest-common-denominator format. The canonical form
deliberately keeps differences that matter — `capability_unsupported` exists
precisely so a real provider difference surfaces as an honest error rather than
being flattened away.

## Principal

The identity the gateway acts on behalf of: `Team`, `Product`, `Environment`,
plus `KeyID`, `Scopes`, and `PolicyRef` ([`internal/auth`](../internal/auth/),
[05 §3](05-api-specification.md), [14 §4](14-security.md)).

A principal is derived **from the credential and never from the request body**.
That is what makes it unspoofable by the payload and what bounds a compromised
key's blast radius to exactly one principal. `metadata` and `user` on the request
refine attribution *within* a principal; they cannot claim a different one.

The team/product/environment triple is the join key for most of the system: cost
is attributed against it ([15](15-cost-tracking.md)), limits and budgets are
scoped to it ([09 §2.2](09-rate-limiter.md)), classification rules match on it
([`internal/classify`](../internal/classify/)), and routing bundles are selected
by its `PolicyRef` ([08 §4.4](08-routing-engine.md)).

*Not to be confused with:* an end user. `Request.User` is an opaque caller-supplied
string for the caller's own attribution; it is not authenticated and is not a
principal.

## Logical model vs. physical (concrete) model

A **logical model** is a caller-facing alias — `chat-default`, `chat-quality`,
`chat-fast` — declared under `models:` in configuration. A **physical** or
**concrete** model is a real vendor model on a real provider, named by the
`(provider, model, region)` triple that `provider.Target` carries.

The indirection is the migration mechanism ([ADR-0008](decisions/0008-routing-as-configuration.md)):
the caller asks for `chat-default` forever, and which concrete model answers is
data. Reordering a candidate list *is* a provider migration, with zero
caller-code change.

Three consequences follow, and all three are visible in the contract:

- `Response.Model` echoes the **logical** id. The concrete model appears only in
  `gateway.served_by`. Conformance asserts this on every adapter.
- `GET /v1/models` reports logical models, and advertises the **intersection** of
  its candidates' capabilities — advertising the union would be a promise the
  failover path cannot keep.
- A logical model is a *pool*, not an answer. See **plan vs. pick**.

*Not to be confused with:* an OpenAI-style model string. `"model": "gpt-5-mini"`
is not a valid target here unless an operator has declared it as a logical alias.

## Seam

The single interface across which provider-specific knowledge is confined: the
`Adapter` interface in [`internal/provider/adapter.go`](../internal/provider/adapter.go).
Above the seam everything is canonical; below it, everything is a vendor's wire
format.

The word is used in the same sense as the README's framing — "the gateway is the
seam between application intent and provider mechanics." The test for whether the
seam holds is not a code review convention but a property: canonical types on the
left of every signature carry no provider-specific field, and vendor types on the
right never escape the adapter package.

The seam is deliberately narrow — two methods that do work (`Complete`, `Stream`)
plus `Name` and `DeclareCapabilities` — because a small interface is what makes
onboarding provider N+1 bounded, mechanical work
([06 §8](06-provider-abstraction.md)). See
[provider-onboarding.md](provider-onboarding.md).

## Plan vs. pick

Routing produces a **plan** — an ordered list of concrete targets — not a single
**pick**. `Ctx.Route` is `[]Candidate`; position 0 is the primary and the rest are
the failover order ([04 §2.6](04-system-design.md), [08 §2](08-routing-engine.md)).

The distinction is load-bearing. If routing returned one target, failover would
have to re-enter the router after each failure — re-running ranking against
signals that have since changed, with no bound on how many times. Because it
returns a plan, failover is a walk over a fixed list, the breadth bound
(`fallback.max_candidates`) is enforced in exactly one place, and the attempt
history in `gateway.attempts` reconstructs the decision exactly.

"The router decides; it does not call." Nothing in `internal/routing` opens a
socket.

## The candidate funnel

Routing's four-stage narrowing, recorded per request as `routing.Funnel`
([08 §2](08-routing-engine.md), [`internal/routing/decision.go`](../internal/routing/decision.go)):

| Stage | What survives | Kind of filter |
|---|---|---|
| **registered** | every candidate the pool offered (or, for a capability selector, the whole registry) | none |
| **capable** | those whose declared capabilities satisfy the request and the policy | hard correctness gate |
| **eligible** | those usable *right now, for this caller* — circuit closed, residency satisfied, provider permitted, within the latency bound, not excluded by a hint | hard availability/authorization gate |
| **ranked → plan** | the strategy's order, truncated to `max_candidates` | preference, then policy shaping |

Two things make the funnel worth naming rather than describing as "filtering".

First, **capable and eligible are different failures**: an empty capable set is
`capability_unsupported` (no provider can serve this request), an empty eligible
set is `provider_unavailable` (someone could, but not now). Collapsing them
would send an operator looking in the wrong place.

Second, **the funnel is emitted on success too**. Questions like "which
capability causes the most exclusions?" and "is this canary weight actually being
honored?" are about requests that *succeeded*; a funnel recorded only on failure
cannot answer either.

Every exclusion carries a closed-vocabulary reason — `capability_missing`,
`context_window`, `stop_sequences`, `circuit_open`, `budget_exhausted`,
`residency`, `provider_not_permitted`, `latency_bound`, `excluded_by_hint`,
`zero_weight`, `beyond_max_candidates`, `unknown_candidate` — because these are
aggregated, and free text does not aggregate.

## Exact tier vs. semantic tier

Two caches, consulted in that order, with different guarantees
([07](07-cache-design.md), [ADR-0007](decisions/0007-semantic-cache-correctness-threshold.md)).

The **exact tier** asserts an **identity**: this request is byte-for-byte the
same question, under the same model version and cache semantics, as one already
answered. An exact hit cannot be *wrong*, only stale or ill-advised to store. It
defaults **on**.

The **semantic tier** asserts a **similarity**: this request means the same thing
as one already answered, to within a cosine threshold τ. A false positive here
returns a confidently wrong answer to a question nobody asked. It defaults
**off**, and turning it on requires three things simultaneously —
`cache.semantic.enabled`, a non-empty `safe_classes`, and a `calibration_ref`
naming the eval run that chose τ. Configuration validation rejects a
`safe_classes` entry that no classification rule ever assigns, because a tier
that is on, configured, and permanently inert fails invisibly.

Order matters and is not an optimization detail: exact first, semantic second,
never in parallel. The exact tier is free and certain; consulting the expensive,
probabilistic tier for a question the free, certain one can answer pays latency
to be *less* sure.

The two write independently. A response can be legitimately storable exactly and
ineligible semantically — a high-stakes request is the everyday case — so each
tier's write is gated on its own token.

*Not to be confused with:* provider-side prompt caching, which is a separate
capability (`prompt_caching`) implemented by the vendor and invisible to these
tiers.

## Gate / reserve / settle

The limiter's three-step lifecycle
([ADR-0006](decisions/0006-token-aware-rate-limiting.md),
[ADR-0016](decisions/0016-two-phase-token-estimation.md),
[09 §3](09-rate-limiter.md)).

- **Gate** — a coarse, provider-agnostic admission check made *before* routing,
  against an estimate derived from the raw body size
  (`Policy.EstimateInputTokens`, default 4 bytes/token). It exists so that
  rejection is cheaper than admission: a shed request pays one identity
  resolution and a handful of counter operations — no cache key, no routing
  decision, no provider socket. It is deliberately conservative: it may decline
  to reject, but never admits what the authoritative check would refuse.
- **Reserve** — the atomic decrement that holds capacity for the request, biased
  by the limit's own character. `worst-case` reserves the caller's declared
  `max_tokens` (or `estimate.default_max_output_tokens`, 4096); `typical` reserves
  a tight figure (`estimate.typical_output_tokens`, 512). Hard limits default to
  worst-case, soft limits to typical, because a spurious rejection and a
  transient overspend are not equally bad for the two.
- **Settle** — the reconciliation against the provider-reported actual, once the
  response or stream has finished. A reservation that is never settled leaks
  until `reservation.ttl` (default 5 minutes) sweeps it, during which the tenant
  looks busier than it is and sheds traffic it should have admitted.

A cancelled stream **cancels** rather than settles: it charges what was generated
and refunds what was not. Cancellation stops further spend but does not make
already-generated tokens free.

The precise post-routing reservation against the target provider's own tokenizer
is ADR-0016's phase 2 and **is not implemented**; today a hard ceiling is enforced
against the coarse figure alone.

## Workload class

An operator-assigned label — `faq`, `high-stakes`, `internal-dev`, `batch`,
`interactive` — assigned by [`internal/classify`](../internal/classify/) from the
**principal and the logical model only**, and never from the request body.

One vocabulary answers three questions that would otherwise be answered
separately and inconsistently: which partitioned capacity share the limiter draws
on (`limit.class`), whether the semantic tier may serve this request
(`cache.semantic.safe_classes`), and — alongside the class — the correctness-floor
flags `requires_freshness`, `non_persistable`, and `high_stakes`.

The body is excluded on consent grounds, not for tidiness: a caller who could
name their own class could name `faq` and opt themselves into probabilistic
answers on behalf of an end user who never agreed to one.

The default is asymmetric and deliberately so. A request matching no rule gets
the empty class, which makes it **ineligible for the semantic tier** while
leaving exact-tier behavior exactly as it was. Silence means "no" where a wrong
answer is possible and "unchanged" where it is not.

*Not to be confused with:* the reliability **tier** (`reliability.tiers`), which
is a separate vocabulary — `interactive` / `batch` — selecting a failover posture
(retry budget, attempt cap, first-token timeout). The two happen to share the
words `interactive` and `batch`; they are different maps read by different
subsystems.

## Fail-open vs. fail-closed

What a component does when a dependency it needs is unavailable.

**Fail-open** proceeds *without* the capability. The cache fails open — an
unreachable store, a timeout, or a corrupt entry is a **miss, never an error**.
`cache.Lookup` returns no error at all, so no stage can be tempted to propagate
one.

**Fail-closed** refuses the affected work rather than proceeding unverified.

The limiter's posture is **split and deliberately asymmetric**
([ADR-0013](decisions/0013-split-limiter-failure-mode.md)): on a shared-store
outage, rate limits fail **open** to a conservative per-instance local bucket,
while hard spend ceilings fail **closed**. `Limit.IsSpendCeiling()` is the pivot —
a hard limit is a spend ceiling if it is on a calendar period, or on the `cost`
dimension, or on `provider_quota`. Everything else protects contention, which is
recoverable, and so fails open.

Inverting either half is a severe defect: a self-inflicted blackout in one
direction, an unbounded invoice in the other.

Fail-open is never *truly* open. The degraded local bucket still bounds
admission, tightens after `degraded.tighten_after`, and — if
`degraded.fail_closed_after` is set — eventually rejects.

*Not to be confused with:* **last-known-good**, which is a third posture, below.

## Last-known-good (LKG)

The posture the config subsystem takes when the config **source** is unreachable:
keep serving the last snapshot that validated, record a degradation, and retry
([ADR-0014](decisions/0014-config-propagation.md),
[ADR-0017](decisions/0017-cold-start-unready-and-persisted-lkg.md),
[04 §9.2](04-system-design.md)).

It is a distinct posture from fail-open, and the distinction is the whole point:
fail-open proceeds with the capability **absent**, last-known-good proceeds with
it **stale**. The risk is acting on withdrawn policy, not acting without policy —
and the design accepts the first while refusing the second.

Two failures the loader deliberately keeps apart:

- **Cannot read the source** — a staleness condition. Serve LKG, degrade, retry.
  It self-heals.
- **Read it, but it is invalid** — an operator typo. Reject and keep the previous
  snapshot; a human must fix it. Treating this as the first would keep serving
  stale policy while a broken config sat unnoticed in the store.

ADR-0017 adds *persisted* LKG (`-lkg-path`), so a restart during a config-store
outage has something to fall back to, and fixes the cold-start posture at
**unready, not exit**: an instance with no config and no proof it ever had one
should stay out of the load balancer and self-heal, not crash-loop.

## Degradation ladder

The ordered list of capabilities the gateway gives up, cheapest first, when
dependencies fail ([04 §9](04-system-design.md),
[`internal/degrade/ladder.go`](../internal/degrade/ladder.go)). It is code, not
configuration — there is no constructor that takes overrides, because a posture
is an ADR-level judgment and config that can silently invert a safety posture is
worse than no config.

| Order | Dependency | Posture | Cost when taken |
|---|---|---|---|
| 1 | exact cache | fail-open | slightly higher latency and spend |
| 1 | vector index | fail-open | slightly higher latency and spend |
| 2 | config store | last-known-good | policy changes stop propagating |
| 3 | telemetry | best-effort drop | gap in the observability record |
| 4 | metering | best-effort drop | gap in the cost record |
| 5 | limiter store (rate) | fail-open | bounded fleet-wide over-admission |
| 6 | limiter store (budget) | fail-closed | availability for that principal |
| 7 | secrets | fail-closed | that provider unavailable after its cache TTL |
| 8 | provider | failover | latency of the extra attempts |

The **order** is the part most worth protecting. It runs from degradations that
cost only money and observability to ones that cost correctness and availability,
so an implementation that sheds in this order always gives up the cheapest thing
it can. Rejecting a request for an unverifiable budget while the semantic cache is
still burning embedding calls is exactly the inversion the sequence prevents.

Two rungs share order 1 — neither the exact cache nor the vector index is shed
before the other. Only the limiter rung is subdivided by class, and only because
ADR-0013's split cannot be expressed with one posture per dependency.

**Degraded is still ready.** `/health/ready` returns 200 with the affected rungs
named; only a blocked rung, a missing prerequisite, or draining returns 503.
Returning 503 for any non-`ok` status would turn every cache blip — a fail-open
rung whose entire purpose is to keep serving — into an instance pulled from the
load balancer, and the ladder would then amplify the faults it exists to absorb.

Every rung taken is recorded per request in `gateway.degradations` with a
`stage`/`kind` pair, so the ladder is a per-request observable rather than a
design-doc concept. The kinds are: `cache_miss_through`, `semantic_miss_through`,
`config_last_known_good`, `telemetry_dropped`, `metering_dropped`,
`limiter_fail_open`, `limiter_fail_closed`, `secrets_fail_closed`,
`provider_failover`.

---

## See also

- [operator-guide.md](operator-guide.md) — configuration reference, health
  endpoints, runbooks.
- [api-guide.md](api-guide.md) — what a calling application needs to know.
- [provider-onboarding.md](provider-onboarding.md) — writing and certifying an
  adapter.
- [decisions/](decisions/) — why each of the above is the way it is.
