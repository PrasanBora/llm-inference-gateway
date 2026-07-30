# ADR-0017: Cold start stays unready; last-known-good is persisted

## Status

**Accepted** — Phase 7. Amends [ADR-0014](0014-config-propagation.md) and
resolves an ambiguity between it and
[04-system-design §6.3](../04-system-design.md).

## Context

Two questions surfaced while implementing config hot reload, and the design set
does not answer either unambiguously.

**1. What does an instance do when it starts and cannot reach the config store?**

[ADR-0014](0014-config-propagation.md) specifies a **fail-closed cold start**,
reasoning that a freshly-started instance "has no proof it ever had valid
policy" and therefore must not serve. [04 §6.3](../04-system-design.md)
describes the same situation as the instance **waiting, unready**.

These sound similar and are operationally very different. *Refusing to start*
means the process exits; under an orchestrator that is a crash-loop, which
escalates with backoff and pages someone. *Starting unready* means the process
lives, fails its readiness probe so the load balancer sends it nothing, and
retries — recovering by itself the moment the store returns.

Both satisfy the safety requirement, which is that **no request is served under
a policy nobody authored**. They differ only in how the instance behaves while
waiting. The design set never says which, so an implementer picks — and picking
silently is how an operational property gets decided by whoever typed fastest.

**2. May last-known-good survive a restart?**

[04 §6.3](../04-system-design.md)'s table distinguishes only "instance has a
snapshot" (in memory) from "newly started with no snapshot". Persisting the
snapshot to disk is not contemplated. But ADR-0014's own justification for
failing closed is evidentiary — *no proof it ever had valid policy* — and an
LKG file written by a previous instance of the same deployment is exactly that
proof. The premise is weaker than ADR-0014 assumed.

This matters most in the correlated failure: the config store is down **and**
the fleet is restarting (a node drain, a rollout, an availability-zone event).
That is precisely when refusing to start converts a recoverable
control-plane outage into a total data-plane outage.

## Decision

**1. A cold instance that cannot obtain a config STARTS and stays UNREADY.**

It does not exit. It fails `/health/ready`, serves no traffic, retries the
source on its interval, and becomes ready the moment it obtains a valid
snapshot. The safety property is enforced by **readiness gating**, not by
process death.

**2. Last-known-good is PERSISTED to disk and is valid proof at cold start.**

On every successful apply the snapshot is written to an LKG path. At startup an
instance may prime from that file when the source is unreachable, and serve
from it — recording a degradation, because serving known-stale policy is a
degraded mode and must be observable as one.

**3. The order of preference at startup is fixed:**

| # | Source | Result |
|---|---|---|
| 1 | The configured source | Ready, not degraded |
| 2 | Persisted LKG, source unreachable | Ready, **degraded** — stale policy recorded |
| 3 | Neither | **Live but never ready**, retrying |

An invalid config is never a fallback at any rung. A config that parses but
fails validation is rejected and the previous snapshot retained
([04 §6.1](../04-system-design.md)) — a broken config swapped in is an operator
typo converted into an outage, which is the failure ADR-0014 exists to prevent.

**4. A DEGRADED rung must not fail readiness.** Only a BLOCKED one may. Serving
from stale-but-valid policy is degraded; having no policy at all is blocked.
This is stated as a decision because it is the single wiring mistake that
inverts the entire ladder: `04 §9.2` says degradations must "not fail
requests", but nothing said plainly that a degraded rung must keep an instance
*ready*, and a handler that returns 503 on any non-OK status turns every cache
blip into an outage.

## Alternatives Considered

### Alternative A: Exit on cold start with no config (ADR-0014 read literally)

- **Pros:** Unambiguous and loud. A misconfigured deployment fails immediately
  and visibly rather than sitting in a half-state. No risk of an operator
  mistaking "unready forever" for "running fine".
- **Cons:** Does not self-heal. The instance is gone, so recovery requires the
  orchestrator to restart it, with backoff that grows exactly while the outage
  continues. In the correlated case — config store down during a rollout — the
  fleet crash-loops itself into a full outage from a control-plane fault the
  data plane could have survived. It also discards the deployment's own
  evidence that valid policy existed.
- **Why rejected:** It converts a recoverable dependency outage into an
  unrecoverable one, and the visibility it buys is available anyway from a
  readiness metric and an alert on unready duration.

### Alternative B: Start and serve with built-in defaults

- **Pros:** Maximum availability. Never a cold-start outage.
- **Cons:** Serves traffic under a policy nobody wrote. Routing, budgets, and
  cache directives would all silently revert to defaults, meaning spend
  controls and residency constraints are not enforced while it looks healthy.
  This is worse than not serving, because the failure is invisible.
- **Why rejected:** Directly contradicts ADR-0014's premise, and violates the
  project's stated ordering that correctness outranks availability where the
  two conflict ([README §13](../../README.md#13-development-philosophy)).

### Alternative C: Persist LKG but still exit when the source is unreachable

- **Pros:** Keeps ADR-0014's letter while gaining faster warm restarts.
- **Cons:** Incoherent. If the persisted snapshot is trustworthy enough to serve
  from a second after startup, it is trustworthy enough to start with; if it is
  not, it should not be used at all.
- **Why rejected:** The distinction has no principled basis.

## Consequences

**Positive:**

- A control-plane outage can no longer take down the data plane by itself, even
  across a restart. That is the failure mode the LKG mechanism exists for, now
  actually reachable at the moment it matters most.
- Recovery is automatic and quiet. No restart churn, no backoff escalation, no
  page for a condition that resolves itself.
- The degraded/blocked split makes the ladder's postures observable in exactly
  the place operators look — `/health/ready` reports *which* rung is degraded
  rather than a single opaque status.

**Negative / accepted costs:**

- **An instance can now sit unready indefinitely and look "up".** A process
  that is alive but never ready is easy to overlook. Mitigation: unready
  duration is an alertable metric, and the readiness body names the blocked
  dependency rather than reporting a bare failure.
- **The LKG file is new state on a stateless instance**, which sits awkwardly
  with [ADR-0002](0002-stateless-request-path.md). The reconciliation is that
  it is a *cache of control-plane data*, never request state: it is derivable,
  disposable, and its absence only costs the rung-2 fallback. It must not
  become a place anything else is stored.
- **Stale policy can be served for an unbounded time** if the source stays
  unreachable. The staleness duration is recorded and should be alerted on;
  this ADR deliberately does not add a maximum-staleness cutoff, because
  cutting over from stale-but-valid policy to no policy makes the outage worse
  at exactly the wrong moment.
- **A writable path is now a deployment requirement** for the LKG benefit.
  Without one the instance still runs — it simply falls back to rung 3.

**Assumption being bet on:** that a persisted snapshot from a prior instance of
the same deployment is trustworthy. This holds only if the LKG file is written
by this deployment and not shared across versions or environments — so the path
must be per-deployment, and a snapshot whose version is not greater than the
current one is refused regardless of source.

## Links

- Amends: [ADR-0014](0014-config-propagation.md) (adds persisted LKG; resolves
  the cold-start posture in favour of unready-not-exit).
- Related: [ADR-0002](0002-stateless-request-path.md) (LKG is control-plane
  cache, not request state); [ADR-0013](0013-split-limiter-failure-mode.md)
  (another rung of the same ladder, already decided).
- Design docs: [04-system-design §6](../04-system-design.md) (propagation),
  [§9](../04-system-design.md) (the degradation ladder),
  [05-api-specification §4.4](../05-api-specification.md) (liveness vs
  readiness).
