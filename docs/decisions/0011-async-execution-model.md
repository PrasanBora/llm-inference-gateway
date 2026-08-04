# ADR-0011: Asynchronous event-loop execution model

## Status

**Accepted** — Phase 0. Partially superseded by
[ADR-0015](0015-go-for-request-path.md), which resolves this ADR's open
virtual-thread question in favour of goroutines. The execution model and the
stage contract below are otherwise unchanged and remain in force.

## Context

The gateway's request path is overwhelmingly **I/O-bound waiting**, not
computation. A request spends almost all of its wall-clock time waiting on a
provider to generate tokens — hundreds of milliseconds to tens of seconds — while
the gateway's own CPU work (auth lookup, normalization, routing evaluation,
serialization) is single-digit milliseconds ([04-system-design §8](../04-system-design.md)).
Streaming amplifies this: a single request can hold a connection open for the
entire generation, and the gateway must hold *tens of thousands* of such
concurrent, mostly-idle connections per instance without exhausting resources.

The execution model determines how many concurrent requests and streams one
stateless instance ([ADR-0002](0002-stateless-request-path.md)) can economically
hold, and how cancellation ([10-streaming](../10-streaming.md)) and deadlines
([ADR-0012](0012-absolute-deadline-propagation.md)) propagate through the
pipeline. It is a foundational choice that the stage contract in
[04-system-design §2.1](../04-system-design.md) depends on.

## Decision

Adopt a **non-blocking, asynchronous event-loop execution model** with a **small
bounded worker pool for genuinely CPU-bound offloads** (tokenizer runs for
estimation, in-process embedding computation, serialization of large response
bodies).

- The event loop owns all I/O and all waiting; a request that is waiting on a
  provider consumes essentially no thread — only a cheap suspended task and its
  connection state.
- The offload pool absorbs the rare CPU spike so that a heavy computation cannot
  stall the loop and, through it, every other request sharing it.
- Every pipeline stage is contractually **non-blocking or explicitly offloaded**
  ([04-system-design §2.1](../04-system-design.md)); one accidental blocking call
  is a defect that degrades every concurrent request on that loop.

## Alternatives Considered

### Alternative A: Thread-per-request (synchronous blocking)

Each request owns a thread that blocks on the provider call.

- **Pros:** Simplest possible programming model — linear, blocking code; easy
  stack traces; no async discipline required; hard to write an accidental
  loop-stalling bug because there is no shared loop.
- **Cons:** A thread is expensive (stack memory, scheduler pressure). Holding tens
  of thousands of idle streaming connections means tens of thousands of parked
  threads — economically infeasible. Cancellation is coarse (interrupting a
  blocked thread is crude and error-prone).
- **Why rejected:** The workload is *many idle waits*, which is precisely the case
  thread-per-request handles worst. The connection-holding cost alone disqualifies
  it for a streaming-first gateway.

### Alternative B: Full virtual-thread / green-thread model

Use a runtime that gives cheap user-space threads with blocking-style syntax
(e.g. virtual threads, goroutines).

- **Pros:** Combines cheap concurrency with simple blocking-style code — arguably
  the best of both. Cancellation and structured concurrency are increasingly
  first-class in such runtimes.
- **Cons:** Availability and maturity depend heavily on the chosen language/runtime
  (still to be recorded in its own ADR). Pinning, ecosystem library compatibility
  (a library that blocks the carrier thread defeats it), and profiling maturity
  vary. Adopting it as the *primary* model bets on runtime specifics not yet fixed.
- **Why rejected (for now):** Genuinely viable and explicitly left open — this ADR
  should be **revisited** if the selected runtime makes virtual threads strictly
  better. We default to the async event loop because it is the most broadly
  available, well-understood way to get the concurrency the workload demands today,
  without betting on runtime-specific features.

## Consequences

**Positive:**

- One instance economically holds a very large number of concurrent, mostly-idle
  requests and streams — the property a streaming-first, provider-waiting workload
  requires.
- Cancellation is precise: dropping a suspended task and closing its upstream is
  clean, which is what makes the streaming cancellation guarantee
  ([10-streaming §5](../10-streaming.md)) and the wasted-token savings achievable.
- Deadlines and backpressure thread naturally through an async pipeline
  ([ADR-0012](0012-absolute-deadline-propagation.md)).

**Negative / accepted costs:**

- **Async discipline is mandatory and unforgiving.** Every stage must be
  non-blocking or explicitly offloaded; a single accidental blocking call (a sync
  DNS lookup, a CPU-heavy loop, a blocking library) stalls the shared loop and
  degrades *all* concurrent requests. This is a real, recurring source of subtle
  bugs and a permanent code-review burden.
- **Debugging is harder.** Async stack traces are less legible than linear ones;
  causal flow is spread across callbacks/continuations.
- **The offload pool is a tuning surface.** Sized wrong, it either starves CPU
  work or lets it monopolize cores; it is one more thing to size and monitor.

**Assumption being bet on:** that the workload stays I/O-dominated and the CPU
offloads (tokenization, optional in-process embedding, large-body serialization)
remain rare enough that a small bounded pool absorbs them. If in-process embedding
for the semantic cache ([07-cache-design](../07-cache-design.md)) turns out to be
heavy and frequent, it moves out-of-process rather than growing the pool
unbounded.

## Links

- Partially superseded by: [ADR-0015](0015-go-for-request-path.md) — adopts
  goroutines, closing the virtual-thread question left open in Alternative B.
- Related ADRs: [ADR-0002](0002-stateless-request-path.md) (statelessness makes
  instances disposable, so per-instance concurrency density matters);
  [ADR-0012](0012-absolute-deadline-propagation.md) (deadlines ride the async
  pipeline); [ADR-0004](0004-sse-for-streaming.md) (streaming is the workload that
  most demands cheap concurrency).
- Design docs: [04-system-design §4](../04-system-design.md),
  [10-streaming](../10-streaming.md).
- [README](../../README.md) — low added latency & streaming as first-order constraints.
