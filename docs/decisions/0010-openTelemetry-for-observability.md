# ADR-0010: OpenTelemetry as the observability standard

## Status

**Accepted** — Phase 0.

## Context

The gateway sits on the critical path of other applications' LLM traffic. When
something is slow, failing, or expensive, operators need to see it — across
logs, metrics, and traces — and they need to correlate a client request with the
provider call(s) it triggered, the routing decision, cache outcome, retries,
token usage, and cost. Observability is not an add-on here; it is a core product
surface ([13-observability](../13-observability.md)), because "which provider is
degrading and how is it affecting whom?" is a question operators will ask
constantly.

We must choose the instrumentation standard the whole gateway emits through. The
realistic options are: a single vendor's proprietary SDK/agent, a bespoke
in-house telemetry format, or the OpenTelemetry (OTel) standard — a
vendor-neutral specification and SDK for logs, metrics, and traces with a broad
backend ecosystem, in the lineage of the open infrastructure standards this
project aligns itself with ([README](../../README.md)).

There is a real tension around **cardinality and cost**: rich per-request
telemetry (per-tenant, per-model, per-route, per-provider labels; full traces)
is exactly what makes the gateway debuggable, and is also exactly what makes
telemetry backends expensive and can itself add latency/overhead to the hot
path. The standard we pick has to let us *control* that, not just emit
everything.

## Decision

We adopt **OpenTelemetry** as the instrumentation standard for all three
signals — logs, metrics, and traces — across the gateway. Every pipeline stage
(ingress, rate limiter, normalization, cache, routing, adapters) emits OTel
signals with a shared trace context so a single client request is traceable
end to end, including the upstream provider call(s) it spawns.

- Instrumentation targets the **OTel API**; export goes through the **OTel
  Collector**, which decouples the gateway from any specific backend — operators
  point the collector at whatever telemetry backend they run (the telemetry
  backend is external state per [ADR-0002](0002-stateless-request-path.md)).
- We define a **stable semantic convention** for gateway-specific attributes
  (tenant/key, logical + concrete model, provider, route, cache outcome, retry
  count, token counts, cost) so signals are consistent and queryable.
- **Cardinality is governed deliberately**: high-cardinality identifiers go on
  traces/exemplars (sampled), not on metric labels; metrics carry only bounded-
  cardinality dimensions. Sampling and redaction are configured at the collector.
- Telemetry **must never carry secrets or raw prompt/response content by
  default** — see [ADR-0009](0009-centralized-provider-key-custody.md); prompt
  logging, if enabled, is explicit opt-in and redaction-gated.

## Alternatives Considered

### Alternative A: A single vendor's proprietary SDK/agent

Instrument with one observability vendor's SDK and ship directly to their
backend.

- **Pros:** Fastest path to a polished experience — turnkey dashboards, low
  initial integration effort, vendor support, features that may exceed OTel's on
  day one.
- **Cons:** Lock-in. As an open-source infrastructure project, hard-coding a
  telemetry vendor forces that choice on every operator who runs the gateway,
  many of whom already run a different backend. Migrating later means
  re-instrumenting the entire codebase. It contradicts the vendor-neutral posture
  the gateway takes toward its *own* providers — we shouldn't be provider-agnostic
  about LLMs and vendor-locked about telemetry.
- **Why rejected:** Lock-in is unacceptable for an OSS component whose operators
  bring their own observability stack. OTel gives us backend choice without
  re-instrumentation.

### Alternative B: Custom in-house telemetry

Define our own logging/metrics/tracing format and emit that.

- **Pros:** Total control over format and semantics; no external dependency; can
  be perfectly tailored to gateway concepts.
- **Cons:** We would rebuild — badly and forever — what OTel already
  standardizes: context propagation, exporters, samplers, semantic conventions,
  and the enormous ecosystem of backends that already ingest OTel. Every operator
  would need a custom pipeline to consume our bespoke format. It is undifferentiated
  heavy lifting that adds no value over the standard.
- **Why rejected:** Reinventing an interoperability standard is pure cost with no
  upside. Operators already have OTel-compatible backends; meeting them there is
  strictly better.

## Consequences

**Positive:**

- **Backend freedom.** Operators send telemetry to whatever they already run; the
  gateway is not coupled to any observability vendor. Switching backends is a
  collector config change, not a re-instrumentation.
- **End-to-end correlation.** Shared trace context ties a client request to its
  routing decision, cache outcome, retries, and provider calls — the exact view
  needed to debug latency and failure across the pipeline.
- **Ecosystem leverage.** Standard semantic conventions, auto-instrumentation,
  samplers, and the collector's processing (batching, redaction, sampling) come
  for free, and align the project with the open-standards lineage it claims.
- **A single instrumentation model** for logs, metrics, and traces instead of
  three disparate systems.

**Negative / accepted costs:**

- **Cardinality is a standing cost and footgun.** The per-tenant/per-model/
  per-route/per-provider detail that makes the gateway debuggable can explode
  metric cardinality and telemetry bills, and over-instrumentation can add hot-
  path overhead. We must *actively* govern this (high-cardinality data on sampled
  traces, bounded labels on metrics, tunable sampling) — it does not manage
  itself, and getting it wrong is expensive. This is the real ongoing tradeoff.
- **OTel maturity varies by signal and language.** Tracing and metrics are
  mature; some pieces (and specific-language SDKs) are less so, and the spec
  evolves. We accept tracking a moving standard and occasional rough edges versus
  a proprietary SDK's day-one polish.
- **An extra moving part on the telemetry path.** The collector is another
  component to deploy, scale, and operate; a misconfigured collector can drop or
  mis-sample data. We accept this for the decoupling it buys.
- **Redaction discipline is now load-bearing.** Because traces can carry rich
  per-request context, we must guarantee secrets and (by default) prompt content
  never enter telemetry ([ADR-0009](0009-centralized-provider-key-custody.md)) —
  a correctness/security obligation we now own on every span and log line.

**Assumption being bet on:** that OTel's ecosystem and vendor-neutrality outweigh
its rough edges and the cardinality-governance burden. If a specific signal's
OTel support proves inadequate, the fallback is to supplement that signal, not to
abandon the standard and accept lock-in.

## Links

- Related ADRs: [ADR-0002](0002-stateless-request-path.md) (telemetry backend is
  external state); [ADR-0009](0009-centralized-provider-key-custody.md) (secrets
  must never enter telemetry); [ADR-0006](0006-token-aware-rate-limiting.md) (token
  and cost figures are key telemetry attributes).
- Design docs: [13-observability](../13-observability.md).
- [README](../../README.md) — observability crosscutting concern.
