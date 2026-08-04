# ADR-0018 — Usage provenance, reasoning tokens, and the two error vocabularies

- **Status:** Accepted
- **Date:** 2026-08-04
- **Supersedes:** none
- **Related:** [ADR-0001](0001-canonical-request-response-model.md), [ADR-0006](0006-token-reservation.md), [ADR-0016](0016-two-phase-token-estimation.md), [06 §5.6, §7.1](../06-provider-abstraction.md), [15 §3](../15-cost-tracking.md)

## Context

Three gaps between the canonical model as designed and the canonical model as
built were carried as open questions through Phases 1–6. They are grouped into
one ADR because they share a root cause: each is a place where the canonical
model was tempted to present a weaker fact as a stronger one, and the design set
says clearly that it must not.

**1. `reasoning_tokens` was absent.** [06 §5.6](../06-provider-abstraction.md)
lists it in the canonical usage record and [06 §5.7's](../06-provider-abstraction.md)
capability matrix marks it billed by some models on four of six providers. The
implementation had no field, so hidden deliberation tokens were either invisible
or silently folded into `completion_tokens`.

**2. There was no provenance on token counts.** 06 §5.6 is emphatic: token
accounting "is where the abstraction is most tempted to lie, and it must not…
The canonical usage record's job is to be **honest about provenance**: it records
whether the numbers came from the provider or were estimated by the gateway."
The gateway *knew* the provenance — `internal/cost` has carried a `UsageSource`
since Phase 4 — and did not put it on the wire.

**3. The error taxonomy had ten codes where 06 §7.1 tabulates twelve
categories.** This read as an implementation shortfall for most of the project.

## Decision

### Reasoning tokens are a separate, optional field

`canonical.Usage.ReasoningTokens *int`.

A **pointer**, because absent and zero are different facts. A model that does not
bill reasoning separately reports nothing; a reasoning model that deliberated
briefly reports zero. Collapsing them makes "does this provider bill hidden
tokens?" unanswerable from the data — precisely the question a surprising
invoice raises.

**Not** folded into `completion_tokens`. A caller comparing output length across
providers is asking about content they received; a caller reconciling cost is
asking about tokens they were billed for. One field serving both answers neither
honestly, and the discrepancy would surface as an unexplainable gap between
content length and invoice.

### Provenance is on the wire, and reports the weakest claim

`canonical.Usage.TokenSource` with three ordered values: `provider_reported`,
`gateway_counted`, `estimated`.

When a record's dimensions have mixed provenance, it reports the **weakest**.
A record whose input came from the provider and whose output the gateway tallied
is `gateway_counted`, never `provider_reported`. Over-claiming on a mixed record
is the specific error that would let the estimation-error metric report its own
bug as a provider discrepancy — a monitoring system blaming an upstream for its
own inaccuracy is worse than one that reports nothing.

This mirrors, rather than duplicates, `cost.UsageSource`. The cost package's
value drives internal accounting; this one is the caller-facing contract. They
are kept as separate types because they have different consumers and different
stability guarantees: adding a value to the internal one is a refactor, adding
one to the wire type is a breaking API change.

### The two error vocabularies are deliberately different sizes

**This is the substantive finding, and it reframes the third gap as a
misreading rather than a shortfall.**

06 §7.1's twelve rows are a **classification** table. Its columns are
"Retryable? / Failover? / Trips breaker?" — these are *reliability reactions*.
The table's consumer is the retry, failover, and circuit-breaker policy, and it
needs fine granularity to distinguish `capacity` from `upstream_5xx` from
`timeout`, all of which produce different backoff and breaker weights.

`canonical.Code` is a **wire contract**. Its consumer is a caller's error
handling, and its design rule (stated at the type) is the opposite: "collapse
aggressively, because the caller's correct action is what distinguishes codes."
A provider 500, a connection refusal, and an open circuit all become
`provider_unavailable` — the caller does the same thing in all three cases.

So the counts *should* differ, and expecting them to match was the error. Several
of §7.1's categories are correctly invisible on the wire:

| §7.1 category | Where it lives instead |
| --- | --- |
| `authentication` | A *provider* credential failure maps to `internal` — it is the gateway's problem, and surfacing it as the caller's 401 would send them to rotate a key that is not the broken one. |
| `capacity` / `overloaded` / `upstream_5xx` | All `provider_unavailable`: one caller action. The distinction survives in the breaker's classification. |
| `truncated` | The normalized `finish_reason`, where a caller can act on it per choice. |
| `degraded_quality` | Not per-request at all — an aggregate signal (13 §8). No per-response code could carry it truthfully. |
| `stream_broken` | The SSE `error` event, non-retryable once content is delivered (10 §7). |

**One category was genuinely missing, and is now added:** `context_length`.

It earns a wire code on the same rule everything else is judged by — the
caller's correct action is distinct and specific: shorten the prompt, or request
a larger-context model. Reporting it as `invalid_request` sends them hunting for
a schema error they will not find. It maps to **413 Content Too Large**, not
422: the request is semantically valid and simply too big.

It is also the only non-retryable 4xx that may legitimately **fail over** — to a
model with a larger window — which is why it could not be left folded into
`invalid_request`, whose whole reliability meaning is "never fail this over."

## Consequences

**Good.** A caller can now tell a measured token count from a guess, which is the
prerequisite for them trusting either. Reasoning-model spend stops being
invisible. `context_length` becomes an actionable error and a routable one.

**Cost.** Two fields on the wire contract that can never be removed, and one more
error code that every client's exhaustive switch must handle. Both are additive:
`omitempty` on the new usage fields keeps existing responses byte-identical when
a provider reports no reasoning tokens, and a client that does not know
`context_length` still sees a 4xx it correctly treats as non-retryable.

**Accepted risk.** `TokenSource` is only as honest as the adapters that set it.
An adapter that labels an estimate `provider_reported` produces a confidently
wrong figure, which is worse than the absent field it replaces. The conformance
suite (06 §8) is where that is held to account, and a provenance check belongs in
it.

## Alternatives considered

**Fold reasoning tokens into `completion_tokens`.** Rejected: it makes the
canonical record lie by omission in exactly the way 06 §5.6 forbids, and the
symptom — invoice larger than output length explains — is the one that erodes
trust in the whole cost subsystem.

**Report provenance only in telemetry, not on the wire.** Rejected. It leaves
the caller unable to distinguish a measurement from a guess in their own
reconciliation, and "the gateway knows but will not tell you" is a strange
position for a component whose value proposition is attribution.

**Add all twelve §7.1 categories as wire codes.** Rejected on the type's own
stated rule. `degraded_quality` cannot be emitted per-response truthfully at all;
`capacity` versus `upstream_5xx` is a distinction with no caller-side difference,
and shipping it would invite clients to branch on it and thereby couple
themselves to provider behaviour the gateway exists to hide.
