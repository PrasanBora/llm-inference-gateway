# ADR-0009: Centralized custody of provider API keys

## Status

**Accepted** — Phase 0.

## Context

Every call the gateway makes to an upstream LLM provider must be authenticated
with that provider's API key. The question is *who holds those keys*. In the
status-quo world before the gateway ([01-problem-statement](../01-problem-statement.md)), each
application holds its own provider keys and calls providers directly. Introducing
a gateway forces a decision about custody:

- **Apps keep holding their keys** and hand them to the gateway per request
  (pass-through), or
- **The gateway holds the keys centrally** in a dedicated secrets system and apps
  authenticate to the *gateway* with gateway-issued credentials, never seeing
  provider keys.

This is a security-architecture decision with a genuine duality. Centralizing
custody is simultaneously a large security *improvement* (keys leave client apps
entirely) and a large security *concentration* (the gateway becomes a
high-value target holding the keys to every provider account). Both are true; the
ADR must own both.

It also interacts with the core capabilities of the gateway: routing
([ADR-0008](0008-routing-as-configuration.md)) and failover across providers only
work if the gateway can authenticate to *any* eligible provider on the caller's
behalf — which requires the gateway to hold provider credentials regardless.

## Decision

Provider API keys are held **centrally by the gateway** in a **dedicated secrets
management system**, and are **never held by client applications**.

- Client apps authenticate to the gateway using **gateway-issued credentials**
  (gateway API keys/tokens scoped to a tenant/key with its own policy, budgets,
  and rate limits). These are distinct from, and reveal nothing about, provider
  keys.
- Provider keys live in the secrets system (external state per
  [ADR-0002](0002-stateless-request-path.md)), are fetched by provider adapters
  at call time (with in-memory, short-lived caching), and are never written to
  logs, traces, config, cache, or responses.
- The gateway maps a caller and a routing decision to the appropriate provider
  credential; callers do not select or supply provider keys.
- Secrets access is least-privilege, audited, and rotatable without app changes.

## Alternatives Considered

### Alternative A: Apps hold their own keys (status quo, pass-through)

Each application continues to own its provider keys and passes them to the
gateway on each request; the gateway uses the supplied key for the upstream call.

- **Pros:** No change to app key ownership; the gateway holds no long-lived
  provider secrets, so it is a smaller breach target for those secrets; billing
  attribution to a provider account is unambiguous (the app's own key).
- **Cons:** Keys are now in transit on every request and must be handled by the
  gateway anyway (in memory, in flight) — so the gateway is *not actually*
  relieved of custody, it just holds keys more transiently and less carefully.
  Keys remain spread across every client app (the exact sprawl that makes
  rotation and leak-containment hard today). Routing/failover across providers is
  awkward: to fail over to provider B, the caller must have *also* supplied a
  provider-B key, so the caller must hold keys for every provider it might route
  to — pushing multi-provider credential management back onto every app.
- **Why rejected:** It preserves key sprawl (the status-quo problem), still
  forces the gateway to handle keys transiently, and breaks clean cross-provider
  failover unless apps hold every provider's key anyway. It gets the concentration
  risk of handling keys without the benefit of removing them from clients.

### Alternative B: Pass-through with a key vault the app points at

Apps store keys in their own vault and grant the gateway scoped, revocable
access to fetch them per request.

- **Pros:** Apps retain ownership/attribution; access is revocable and auditable;
  better than raw pass-through because keys aren't in request bodies.
- **Cons:** Substantially more complex (the gateway integrates with N app-owned
  vaults with N trust relationships); still doesn't consolidate custody for clean
  multi-provider routing; latency and failure modes of per-request cross-account
  secret fetches; operational burden pushed onto every app team.
- **Why rejected:** It's the complexity of centralization without the
  consolidation benefit. If the gateway must have per-request access to keys
  anyway, holding them in one hardened, gateway-owned secrets system is simpler
  and enables clean routing/failover, at the cost of accepting the concentration
  risk explicitly (which we do, below).

## Consequences

**Positive:**

- **Keys leave client applications entirely.** The largest source of key leakage
  — copies of provider keys spread across app code, CI, env files, and developer
  machines — is eliminated. Apps hold only gateway credentials, which are scoped,
  revocable, and blast-radius-limited.
- **Rotation and revocation become central and cheap.** A provider key can be
  rotated in one place with no app deploy; a compromised gateway credential is
  revoked without touching provider keys.
- **Clean routing and failover.** Because the gateway holds credentials for all
  eligible providers, it can route and fail over across providers
  ([ADR-0008](0008-routing-as-configuration.md)) without callers holding any
  provider keys.
- **Central enforcement point** for per-caller policy, budgets, and audit, since
  the gateway credential is the identity everything attaches to.

**Negative / accepted costs:**

- **Concentrated risk — the gateway is now a crown-jewels target.** It holds the
  keys to every connected provider account. A gateway/secrets-system compromise
  is catastrophic in a way that no single app's key leak was. This is the central
  cost, and it is not hypothetical: we are trading distributed, frequent, small
  leaks for a rare, total one. We accept it *only* because it is paired with a
  hardened dedicated secrets system, least-privilege access, strict
  no-secrets-in-telemetry rules, short-lived in-memory caching, and audit — i.e.
  the concentration is defensible precisely because it can be defended in one
  well-controlled place, unlike sprawl.
- **The gateway is on the critical path for secret access.** Adapter calls depend
  on the secrets system being available and fast; its outage blocks upstream
  calls. Mitigated by short-lived in-memory caching of fetched credentials, which
  itself is a (bounded, controlled) place secrets briefly live.
- **Billing/attribution shifts.** Provider usage now bills to gateway-held
  accounts, so per-tenant cost attribution moves into the gateway's cost metering
  ([15-cost-tracking](../15-cost-tracking.md)) rather than being naturally
  separated by each app's own provider account. We own that attribution.
- **A new, high-stakes operational responsibility.** Secrets rotation policy,
  access auditing, and secrets-system availability/DR are now the gateway team's
  burden, and the standard of care is high because the concentration is high.

**Assumption being bet on:** that a single hardened secrets system with
least-privilege access and disciplined no-leak handling is *more* defensible than
key sprawl across every client — i.e. that concentration plus hardening beats
distribution plus neglect. This is the standard security argument for
centralization, and it holds only as long as the hardening is real; if the
gateway's secret-handling discipline lapses, the concentration becomes pure
downside.

## Links

- Related ADRs: [ADR-0002](0002-stateless-request-path.md) (secrets are external
  state); [ADR-0008](0008-routing-as-configuration.md) (cross-provider routing
  requires the gateway to hold all eligible providers' keys);
  [ADR-0010](0010-openTelemetry-for-observability.md) (telemetry must never
  capture secrets).
- Design docs: [01-problem-statement](../01-problem-statement.md),
  [14-security](../14-security.md), [15-cost-tracking](../15-cost-tracking.md).
- [README](../../README.md) — secret management crosscutting concern.
