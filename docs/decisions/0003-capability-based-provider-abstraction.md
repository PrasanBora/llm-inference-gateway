# ADR-0003: Capability-based provider abstraction

## Status

**Accepted** — Phase 0.

## Context

The canonical model ([ADR-0001](0001-canonical-request-model.md)) gives us a
common language, but providers and models are not interchangeable in practice.
One model supports tool calling, another does not; one accepts image input, one
is text-only; context windows, structured-output support, streaming behavior,
and provider-specific controls all differ — and they differ *per model*, not
just per provider, and they change frequently as vendors ship.

The gateway routes requests across these providers and fails over between them
([ADR-0008](0008-routing-as-configuration.md)). For routing to be safe, the
system must know what each target *can actually do* with a given request, and it
must have a defined behavior when a caller asks for something a chosen target
cannot honor. Otherwise routing silently sends a tool-calling request to a
model that ignores tools, and the caller gets a wrong answer with no signal.

There are two failure modes to avoid:

1. **Silent capability loss** — the request routes somewhere that can't do the
   job and the caller isn't told.
2. **Lowest-common-denominator flattening** — the gateway refuses to expose any
   capability that isn't universal, making itself less useful than a direct
   provider call.

We need an abstraction that lets callers state *what they need* rather than
*which exact model*, lets the gateway match need to capability, and still lets
sophisticated callers reach provider-specific power deliberately.

## Decision

Providers and models **advertise capabilities**. Each model in the registry
declares a capability profile (e.g. tool calling, multimodal input, structured
output, max context, streaming semantics, provider-specific extensions).

Callers request either a **capability set** ("I need tool calling and a ≥128k
context") or a **logical model** (a stable, gateway-defined alias like
`fast-reasoning` or `cheap-summarize` that maps, via configuration, to concrete
provider models). Callers may also name a concrete provider model directly when
they want exactly that.

The routing engine matches the request's required capabilities against candidate
targets' advertised capabilities. When a perfect match is unavailable, the
gateway **degrades predictably** according to policy:

- If the caller's requirements are hard (declared required), an unsatisfiable
  request fails fast with a clear, capability-specific error rather than routing
  to a target that will silently drop the feature.
- If a requirement is declared as a soft preference, the gateway may route to a
  best-available target and surfaces, in the response metadata, exactly which
  capability was not honored.

**Provider-specific power is opt-in.** Features that exist on one provider and
have no canonical equivalent are reachable only through the explicit extension
channel ([ADR-0001](0001-canonical-request-model.md)). A caller who uses a
provider-specific extension is, by that act, opting out of portability for that
request, and the gateway makes that consequence explicit (such a request will
not transparently fail over to a provider that lacks the feature).

## Alternatives Considered

### Alternative A: Static per-provider model lists

Hard-code, per release, which models exist and treat them as opaque names.
Callers pick a model string; the gateway just forwards it.

- **Pros:** Dead simple; no capability modeling; matches how provider SDKs work
  today; zero abstraction to maintain.
- **Cons:** The gateway cannot reason about routing or failover safely because it
  doesn't know what a model can do — so it can't pick an equivalent when the
  primary is down. Callers hard-bind to model strings, killing
  provider-migration-as-config. Every new model is a code/release event.
- **Why rejected:** It forfeits safe routing and failover, which are core to the
  gateway. Failover *between unlike models* requires knowing capabilities.

### Alternative B: Feature-flag matrix maintained by hand

Keep a central matrix of provider × feature booleans, edited manually, and gate
routing on it.

- **Pros:** Explicit and centrally visible; easy to query; captures the
  capability idea without per-model self-description.
- **Cons:** It rots. Providers change behavior faster than a hand-maintained
  matrix can track, and a stale matrix causes exactly the silent-failure and
  false-rejection problems we're trying to prevent. It also tends to collapse to
  provider granularity when capabilities are really per-model.
- **Why rejected:** Correctness depends on the matrix being current, and a
  human-maintained matrix will not be. We prefer capability profiles owned
  alongside each adapter and versioned with it, so they move with the code that
  knows the truth. (A matrix is a fine *representation*; the failure is making
  its maintenance manual and detached from the adapters.)

### Alternative C: No abstraction — raw passthrough

Expose providers directly and let callers deal with capability differences
themselves.

- **Pros:** Maximum fidelity and zero gateway opinion; callers who know their
  provider get exactly what they expect.
- **Cons:** No portability, no safe automatic failover, no logical models — the
  caller owns all the complexity the gateway was supposed to absorb. Undermines
  the value of [ADR-0001](0001-canonical-request-model.md) and
  [ADR-0008](0008-routing-as-configuration.md).
- **Why rejected:** Pushing capability management back onto every caller defeats
  the purpose of an abstraction layer.

## Consequences

**Positive:**

- Routing and failover are *capability-safe*: the gateway never silently sends a
  request to a target that can't fulfill it. Degradation is a policy decision,
  not an accident.
- Callers can code to intent (capabilities or logical models) and let operators
  remap the concrete backing model via configuration — this is the mechanism
  behind provider-migration-as-config
  ([ADR-0008](0008-routing-as-configuration.md)).
- Sophisticated callers still get full provider power through the opt-in
  extension channel, so the gateway is never *less* capable than a direct call.
- Capability profiles live with their adapters, so they stay truthful as the
  adapter is updated for provider changes.

**Negative / accepted costs:**

- Capability profiles are metadata we must keep accurate. A wrong profile causes
  either false rejections (routing refuses a request it could have served) or
  false acceptances (routing to a target that then fails). This is a real,
  ongoing correctness burden and a likely source of production surprises.
- Logical models and capability negotiation add cognitive surface: callers now
  have three ways to ask (capabilities, logical model, concrete model) and must
  understand hard vs. soft requirements and how degradation is surfaced.
- The opt-in extension channel is a portability escape hatch that, if overused,
  quietly re-couples callers to specific providers — the very thing the
  abstraction exists to prevent. We accept the risk and rely on making the
  portability cost explicit at the point of use.
- Predictable degradation means some requests fail fast that a naive proxy would
  have (wrongly) served. That is intended, but it is a visible behavioral cost.

## Links

- Related ADRs: [ADR-0001](0001-canonical-request-model.md) (the canonical model
  and extension channel this builds on);
  [ADR-0008](0008-routing-as-configuration.md) (routing consumes capability
  profiles).
- Design docs: [06-provider-abstraction](../06-provider-abstraction.md),
  [08-routing-engine](../08-routing-engine.md).
- [README](../../README.md) — provider abstraction stage.
