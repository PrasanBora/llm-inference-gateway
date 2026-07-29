# ADR-0015: Go for the request-path runtime

## Status

**Accepted** — Phase 0.

## Context

Every prior ADR deliberately avoided naming a language. [ADR-0011](0011-async-execution-model.md)
specified an *execution model* (non-blocking event loop + bounded offload pool)
and explicitly deferred the runtime, recording under its Alternative B that a
cheap-user-space-thread runtime is "genuinely viable and explicitly left open —
this ADR should be **revisited** if the selected runtime makes virtual threads
strictly better." This ADR is that revisit, and it is the last load-bearing
decision blocking implementation ([TODO §Repository & tooling scaffolding](../../TODO.md)).

The request path is the constrained surface. [02-product-requirements](../02-product-requirements.md)
sets the added-latency envelope at **≤3 ms p50 / ≤15 ms p99** — the standing gate
that, per [01-problem-statement §11](../01-problem-statement.md), keeps every other
outcome honest, because a gateway teams route around delivers none of its benefits.
[04-system-design §8](../04-system-design.md) budgets the gateway's own CPU work at
single-digit milliseconds against provider latencies of hundreds of milliseconds to
tens of seconds. The dominant runtime property is therefore **predictable tail
latency under many concurrent, mostly-idle connections**, not raw throughput.

Selection criteria, drawn from [README §11](../../README.md#11-technology-stack) and
the design set:

1. **Predictable tail latency** — p99 is the constraint, and p99 is where runtime
   pauses (GC, JIT warm-up, scheduler stalls) show up. Mean throughput is not the test.
2. **Cheap concurrency for idle connections** — [ADR-0011](0011-async-execution-model.md)
   requires one instance to hold tens of thousands of mostly-idle streams.
3. **First-class cancellation propagation** — [10-streaming §5](../10-streaming.md)
   makes client-disconnect → upstream-cancel a *correctness* requirement, not an
   optimization; the wasted-token leak (Scenario D) must never ship.
4. **Mature HTTP/2 + SSE** — [ADR-0004](0004-sse-for-streaming.md) puts SSE on the
   critical path for every streaming request.
5. **Operability** — static deployment artifacts, mature profiling, boring failure modes
   ([README §13](../../README.md#13-development-philosophy): "boring where it counts").
6. **A low-friction contribution surface for adapters** — [16-roadmap §17](../16-roadmap.md)
   makes adapter-writing the deliberately cheap contribution, which only works if the
   language is one a drive-by contributor already reads.

## Decision

Adopt **Go** for the request path.

Concretely, this resolves [ADR-0011](0011-async-execution-model.md)'s open question
in favour of its Alternative B: **goroutines are the cheap-user-space-thread runtime
that ADR-0011 said should displace the explicit event loop if one were available.**
ADR-0011's *intent* — cheap concurrency, precise cancellation, no thread-per-request
cost — is preserved exactly; only its mechanism changes. The stage contract in
[04-system-design §2.1](../04-system-design.md) is unaffected: stages still receive a
context, respect a deadline, and record their outcome. What changes is that stages are
written in ordinary blocking style and the runtime multiplexes them, rather than
being written as explicit continuations.

Three properties of Go map onto the design's hardest requirements:

- **`context.Context` is the deadline and cancellation carrier.** [ADR-0012](0012-absolute-deadline-propagation.md)'s
  absolute deadline is `context.WithDeadline`; [10-streaming §5](../10-streaming.md)'s
  client-disconnect-cancels-upstream is the standard-library behaviour of
  `http.Request.Context()` — cancellation propagates into the outbound provider call
  with no bespoke machinery. The correctness requirement is satisfied by the idiom
  rather than by discipline, which is what [04-system-design §2.1](../04-system-design.md)
  means when it says cross-cutting correctness should be enforced by the harness.
- **A goroutine per stream is affordable.** A few KB of growable stack, scheduled in
  user space. Holding tens of thousands of idle streams is the case the runtime was
  built for.
- **GC pauses are sub-millisecond and concurrent.** Go's collector is tuned for latency,
  not throughput, which is the correct trade for a ≤15 ms p99 added-latency budget.

## Alternatives Considered

### Alternative A: Rust (Tokio + axum/hyper)

- **Pros:** The best tail-latency story available — no GC, so no pause class at all;
  `Drop` gives deterministic cleanup on cancellation, which fits [10-streaming](../10-streaming.md)
  precisely; hyper is a first-rate HTTP/2 implementation. On criteria 1–4 it is at
  least Go's equal and on criterion 1 it is strictly better.
- **Cons:** Substantially slower to build the parts of this system that are *not*
  performance-critical, which is most of them. The canonical model
  ([06-provider-abstraction §2](../06-provider-abstraction.md)) is a large sum-type
  translation layer, and expressing heterogeneous provider adapters behind one trait
  involves real design work (object safety, async traits, error variance) that buys
  nothing this design asks for. It also raises the bar on criterion 6: the adapter
  contribution surface is only cheap if contributors can write one in an afternoon.
- **Why rejected:** The latency budget is an *envelope*, not a race. Go meets ≤3 ms p50 /
  ≤15 ms p99 with margin, and once the envelope is met, additional headroom buys nothing —
  no requirement in [02-product-requirements](../02-product-requirements.md) rewards it.
  Rust's advantage is therefore largely unspent, while its cost is paid on every
  non-critical line. Worth revisiting only if measurement shows Go missing the
  NFR-LAT gate; that measurement is a Phase 1 exit criterion, so the decision is falsifiable.

### Alternative B: Python (asyncio + FastAPI)

- **Pros:** The richest ecosystem for the adjacent work — provider SDKs, tokenizers,
  embedding and vector-store clients ([07-cache-design](../07-cache-design.md)) are
  all first-class. Fastest path to a working prototype.
- **Cons:** Fails criterion 1, which is the criterion that matters most. Interpreter
  overhead makes single-digit-millisecond per-stage budgets
  ([04-system-design §8](../04-system-design.md)) hard, and the GIL means the
  "bounded offload pool" of [ADR-0011](0011-async-execution-model.md) does not
  actually get parallelism without process-level workarounds. Tail latency under
  concurrency is the known weak point.
- **Why rejected:** It concedes the one property the project cannot concede. The
  gateway's entire value proposition rests on teams having no latency reason to route
  around it ([TODO Definition of Done](../../TODO.md)); a runtime whose weakest axis is
  tail latency contradicts the premise. Python remains appropriate for **off-path**
  components — the eval harness for semantic-cache false positives
  ([07-cache-design §10](../07-cache-design.md)), offline cost reconciliation
  ([15-cost-tracking §8](../15-cost-tracking.md)) — where its ecosystem is a genuine
  advantage and latency is irrelevant.

### Alternative C: TypeScript on Node

- **Pros:** The single-threaded event loop is a literal implementation of
  [ADR-0011](0011-async-execution-model.md) as originally written; web-streams handle
  SSE well; provider SDKs are first-class; a large contributor pool.
- **Cons:** CPU-bound pipeline stages block the one loop that serves every other
  in-flight request. This project has several such stages by design — cache-key hashing
  over the normalized request ([07-cache-design §4](../07-cache-design.md)) and
  pre-flight token estimation for the limiter
  ([09-rate-limiter §3](../09-rate-limiter.md)) run on *every* request, not rarely.
  ADR-0011's offload pool exists precisely to absorb these, and on Node that means
  worker threads with serialization costs across the boundary.
- **Why rejected:** The failure mode is exactly the one ADR-0011 names as its principal
  accepted risk — "a single accidental blocking call stalls the shared loop and degrades
  *all* concurrent requests" — and this design puts per-request CPU work on the hot path
  by construction, converting a rare hazard into a routine one.

### Alternative D: Java / JVM (virtual threads, Loom)

- **Pros:** Virtual threads are the same answer as goroutines; the JVM has the best
  profiling and observability tooling of any option; Netty is battle-tested.
- **Cons:** JIT warm-up makes early-request latency unrepresentative, which interacts
  badly with autoscaling and with the canary rollouts in
  [16-roadmap Phase 7](../16-roadmap.md) — a freshly-admitted instance is slowest exactly
  when health-gated rollout is judging it. Heap tuning becomes an operational surface
  ([README §13](../../README.md#13-development-philosophy) argues against exactly this
  kind of tuning burden), and container footprint is materially larger.
- **Why rejected:** Delivers the same concurrency model as Go with more operational
  surface and a warm-up characteristic that fights the deployment model. Ecosystem
  gravity in this problem domain also points elsewhere.

## Consequences

**Positive:**

- **Cancellation correctness is idiomatic rather than bespoke.** The single hardest
  streaming requirement ([10-streaming §5](../10-streaming.md)) is `ctx` plumbing that
  the standard library already wires from client disconnect to outbound request.
- **The stage envelope in [04-system-design §2.1](../04-system-design.md) is directly
  expressible** — a `func(ctx, *Ctx) error` per stage, wrapped once by a harness that
  opens the span, checks the deadline, and records the outcome. Cross-cutting concerns
  are enforced by the wrapper, not by each author's discipline.
- **Deployment is a static binary in a scratch container** — small images, fast starts
  (relevant to autoscaling and canary), no runtime to install or version-match.
- **Adapter contribution is cheap** ([16-roadmap §17](../16-roadmap.md)): implementing
  one interface in a widely-read language, validated by the conformance suite
  ([06-provider-abstraction §8](../06-provider-abstraction.md)).
- **First-class profiling** — `pprof` and the execution tracer make the latency-budget
  ledger of [04-system-design §8](../04-system-design.md) measurable rather than
  aspirational.

**Negative / accepted costs:**

- **Goroutine leaks replace blocking calls as the characteristic bug.** ADR-0011's
  hazard does not vanish, it changes shape: a goroutine that outlives its request —
  a stream pump whose reader is gone, a send on a channel nobody drains — leaks memory
  and, worse, keeps an upstream provider stream open and *billing*. Every spawn needs a
  clear owner and a termination path tied to `ctx`. Mitigation: goroutine-count metrics
  in the Phase 1 baseline ([13-observability §4](../13-observability.md)), and leak
  assertions in the streaming tests.
- **GC pauses are small but nonzero.** Sub-millisecond and concurrent, but real, and
  they land in the p99 the NFR-LAT gate measures. Mitigation: minimize per-request
  allocation on the hot path (buffer reuse in the stream pump), and treat the Phase 1
  load test as the actual verdict rather than assuming headroom.
- **The type system will not express the canonical model as precisely as a sum-typed
  language would.** [06-provider-abstraction §2](../06-provider-abstraction.md)'s content
  parts and tool-call shapes are naturally sum types; Go encodes them as tagged structs
  or interfaces, and exhaustiveness is a test and lint obligation rather than a compiler
  guarantee. Mitigation: the conformance suite
  ([06-provider-abstraction §8](../06-provider-abstraction.md)) is where this is caught,
  which is where the design already places adapter correctness.
- **A thinner ML/embedding ecosystem than Python.** Affects the semantic cache
  ([07-cache-design §5](../07-cache-design.md)) most. Accepted deliberately: embedding is
  a *network call to an embedding service* on the request path, not in-process
  computation, so the request path needs an HTTP client, not a model runtime. Off-path
  tooling (eval harness, cost reconciliation) is free to be Python.

**Assumption being bet on:** that Go meets the ≤3 ms p50 / ≤15 ms p99 added-latency
envelope with enough margin that the remaining budget is spent on features rather than
on fighting the runtime. This is deliberately falsifiable and deliberately early — it is
tested by the NFR-LAT gate in [Phase 1](../../TODO.md#gates), before the system is large
enough that reversing would be prohibitive. If that gate fails on runtime grounds rather
than on implementation grounds, this ADR is superseded rather than patched.

## Links

- Supersedes the open question in [ADR-0011 Alternative B](0011-async-execution-model.md)
  — goroutines are adopted as the concurrency mechanism; ADR-0011's model and stage
  contract are otherwise unchanged.
- Related ADRs: [ADR-0012](0012-absolute-deadline-propagation.md) (absolute deadline is
  `context.WithDeadline`); [ADR-0004](0004-sse-for-streaming.md) (SSE on the hot path);
  [ADR-0002](0002-stateless-request-path.md) (static binary, disposable instances);
  [ADR-0003](0003-capability-based-provider-abstraction.md) (adapter interface shape).
- Design docs: [02-product-requirements](../02-product-requirements.md) (NFR-LAT),
  [04-system-design §2, §4, §8](../04-system-design.md),
  [10-streaming](../10-streaming.md),
  [06-provider-abstraction](../06-provider-abstraction.md).
- [README §11 Technology Stack](../../README.md#11-technology-stack),
  [§13 Development Philosophy](../../README.md#13-development-philosophy).
