<!--
One logical change per PR. If you cannot describe it in a sentence, split it.

Say WHY, not just what. The diff shows what changed; this description should
explain the reasoning a reviewer cannot reconstruct from it.
-->

## What this changes

<!-- One or two sentences. -->

## Why

<!--
The reasoning, not the restatement. If this fixes a bug, what was the wrong
assumption? If it adds a capability, what does it make possible that was not?
-->

## What it implements

<!--
Reference the design doc section, the ADR, or the TODO item this comes from.
A change with no anchor in the design set is not necessarily wrong, but it needs
a paragraph explaining why it does not need one.
-->

- Design doc / section:
- ADR:

## Tradeoffs and costs

<!--
Every design document in this project names what is being given up, not just what
is gained. Do the same here. Latency on the request path? A new dependency?
Operational surface? Metric cardinality? Config that could silently invert a
safety posture? "None that I can see" is an acceptable answer if it is true.
-->

## Contract impact

- [ ] No caller-visible change.
- [ ] Additive and non-breaking — a new optional request field, a new capability, a new metric, a new response field.
- [ ] **Breaking** — a new value in a closed enumeration (`finish_reason`, the error `code` set), changed semantics of an existing field, or tightened validation. See [05 §9](../docs/05-api-specification.md).

<!-- If breaking, say what the migration is. -->

## Checks

- [ ] `make check` passes (fmt, vet, lint, test).
- [ ] Tests run under `-race`. This is not optional — the streaming pump is concurrent by construction, and a suite that does not race-test does not exercise the risk the project signed up for.
- [ ] No credential, key, or prompt content is committed. If a test needs a realistic-looking credential, it is shaped so it does **not** match a real key pattern.
- [ ] Comments explain *why*, not *what*, and match the density of the code around them. A comment that restates the line below it is deleted.
- [ ] If this contradicts a design doc or an ADR, that document is updated **in this PR or a preceding one** — not left to drift.

## If this touches a provider adapter

- [ ] No vendor type, field name, or stop-reason spelling escapes the adapter package.
- [ ] Exactly one upstream call per `Complete` / `Stream`. No adapter-level retries, including a vendor SDK's built-in ones.
- [ ] Every declared capability is honored; every undeclared one returns `capability_unsupported` naming what is missing.
- [ ] The conformance suite passes, including `TestEveryAdapterServesTheSameCanonicalRequest`.
- [ ] `Close()` cancels the upstream generation, not merely the response body.

See [docs/provider-onboarding.md](../docs/provider-onboarding.md).

## If this touches configuration

- [ ] Every new key has a doc comment saying what it does and what the default means.
- [ ] Validation rejects the mistakes that are cheap to catch now and expensive to discover at 3am.
- [ ] [docs/operator-guide.md §3](../docs/operator-guide.md) is updated, including whether the key takes effect on reload or requires a restart.
- [ ] No credential is stored in config — only the name of the environment variable holding it ([ADR-0009](../docs/decisions/0009-centralized-provider-key-custody.md)).

## If this touches the degradation ladder or a failure posture

- [ ] The rung's order relative to the others is unchanged, or the change is argued. The sequence runs cheapest-first for a reason: an implementation that sheds in this order always gives up the least it can.
- [ ] Fail-open vs fail-closed matches [ADR-0013](../docs/decisions/0013-split-limiter-failure-mode.md), or the departure is stated.
- [ ] A degraded rung still passes readiness. Only a blocked rung, a missing prerequisite, or draining returns 503.
