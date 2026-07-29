# ADR-0012: Absolute deadlines over per-hop timeouts

## Status

**Accepted** — Phase 0.

## Context

A single logical request can fan out into multiple provider attempts: a retry
after a transient failure, a failover to a second provider ([11-failover](../11-failover.md)),
each wrapped in its own timeout. The naive approach gives every hop its own
independent relative timeout ("wait up to 30s for this call"). Under
retry × failover this composes badly: three attempts at a 30s per-hop timeout can
legally consume 90s of wall-clock, blowing any end-to-end latency promise the
caller was given, and doing so *silently* — each individual hop behaved "within
its timeout."

The gateway makes an end-to-end commitment (a request deadline, whether the
caller's or a policy default), and every stage — cache lookup, routing, each
provider attempt, failover — spends from the *same* finite time budget. The
execution model ([ADR-0011](0011-async-execution-model.md)) already threads
suspended tasks through the pipeline; the question is what time-limit semantics
ride along with them.

## Decision

Thread **one absolute deadline** (a wall-clock instant, e.g. "no later than
T+20s") through every stage and every attempt of a request, rather than a fresh
relative timeout per hop.

- The deadline is established once at ingress from the caller's request deadline
  or a policy default, and is carried on the request context
  ([04-system-design §3](../04-system-design.md)).
- Every stage that is about to wait — a provider call, a cache lookup, a shared-
  store round trip — first checks remaining time (`deadline − now`) and bounds its
  own wait by it. A stage entered with no time left fails fast rather than starting
  work it cannot finish.
- Retries and failover attempts draw from the *same* remaining budget; the
  attempt loop stops issuing attempts once the deadline leaves no room for one
  ([11-failover §6](../11-failover.md)).

## Alternatives Considered

### Alternative A: Independent per-hop relative timeouts

Each call sets its own "wait up to N seconds," reset per attempt.

- **Pros:** Trivially simple — set a timeout on each client call and forget it; no
  need to pass remaining-time context around; each stage is self-contained.
- **Cons:** Timeouts **compose additively** under retry and failover, so the
  end-to-end latency is `attempts × per-hop`, unbounded by any single number the
  caller sees. A caller asking for "an answer within 20s or fail" can wait far
  longer while every hop reports success-within-timeout. It makes the end-to-end
  promise unenforceable.
- **Why rejected:** The gateway's contract is end-to-end; per-hop timeouts cannot
  express or enforce an end-to-end bound once there is more than one hop.

### Alternative B: A single overall timer with no per-hop awareness

One timer fires at the deadline and cancels whatever is in flight, but individual
stages don't consult remaining time.

- **Pros:** Enforces the end-to-end bound; simpler than threading remaining-time
  into every stage.
- **Cons:** Wastes work and money. A stage will happily *start* a fresh provider
  attempt with 200ms left on the clock, spend tokens, and get cancelled mid-flight
  — burning cost for a result that can never be returned. It also produces abrupt
  mid-work cancellation instead of graceful fail-fast.
- **Why rejected:** Deadline-awareness at each stage lets the gateway decline to
  *start* work it cannot finish, which avoids wasted provider spend (a first-class
  concern, [15-cost-tracking](../15-cost-tracking.md)) and produces cleaner
  failures. The overall timer is kept as a backstop, but stages are deadline-aware.

## Consequences

**Positive:**

- The end-to-end latency promise is **enforceable and honest**: total time is
  bounded by the single deadline regardless of how many retries or failovers occur.
- No wasted attempts: the loop won't start a provider call it cannot complete in
  time, avoiding spend on results that would be discarded.
- Composes correctly with failover and hedging — all attempts share one clock, so
  aggressive failover cannot silently inflate tail latency.

**Negative / accepted costs:**

- **Every stage must respect remaining time.** The simplicity of "set a timeout and
  forget it" is gone; remaining-time is a piece of context every waiting stage must
  read and honor, which is discipline and surface area for bugs (a stage that
  ignores it reintroduces the composition problem locally).
- **Clock discipline.** Absolute deadlines assume a coherent monotonic clock within
  an instance; propagating a caller-supplied deadline across process boundaries
  requires care about clock skew (mitigated by treating the caller's value as a
  relative budget converted to a local absolute instant at ingress).
- **Partial-work accounting.** A request that fails on deadline may have consumed
  tokens on an attempt that was cancelled; that spend is still metered
  ([15-cost-tracking](../15-cost-tracking.md)), so "deadline exceeded" is not always
  "zero cost."

**Assumption being bet on:** that callers either supply a meaningful deadline or
are well-served by a policy default, and that bounding total latency is more
valuable than maximizing the number of failover attempts. If a workload would
rather try harder than finish sooner, that is expressed by giving it a larger
deadline, not by abandoning the single-deadline model.

## Links

- Related ADRs: [ADR-0011](0011-async-execution-model.md) (the async pipeline the
  deadline rides through); relates to failover attempt-bounding.
- Design docs: [04-system-design §4](../04-system-design.md),
  [11-failover §6](../11-failover.md), [10-streaming §9](../10-streaming.md)
  (stream-specific timeouts: time-to-first-token, inter-token idle, total).
- [README](../../README.md) — reliability primitives.
