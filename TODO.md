# LLM Inference Gateway — Implementation Status

> **How to read this:** `- [x]` done and *reachable from the request path* · `- [ ]` open. That second qualifier is load-bearing. Three subsystems in this project were, at one point, fully built and fully unit-tested while no real request could reach them — the semantic cache, the routing engine, and cost metering. A package with green tests is not a shipped feature, so nothing is checked here until an end-to-end test drives it through the HTTP surface.
>
> Phases are from [16-roadmap](docs/16-roadmap.md). A task marked **(gate)** is an exit criterion.

**Current state:** ~47k lines of Go, 30 packages, 711 tests green under `-race`.
NFR-LAT-001 measured at p50 = 0 ms, p99 = 1 ms added latency (budget: ≤3 ms / ≤15 ms).

---

## Phase 0 — Foundation & Design ✅

- [x] Design set [`01`](docs/01-problem-statement.md)–[`16`](docs/16-roadmap.md) and 18 ADRs, with reciprocal supersedes/amends links
- [x] Go chosen and recorded ([ADR-0015](docs/decisions/0015-go-for-request-path.md)), resolving ADR-0011's open virtual-thread question
- [x] Repo scaffolding, `gofmt`/`go vet`/golangci, CI with the race detector and a credential scan
- [x] Mock provider servers with injectable failure modes; they count requests and cancellations, so amplification and wasted-token claims are *assertable*
- [x] `LICENSE`, `SECURITY.md`, `CONTRIBUTING.md`, `CODE_OF_CONDUCT.md`, issue/PR templates
- [x] Local dev environment (Redis, Qdrant, OTel collector, mock provider) — runs offline with no credential
- [ ] **Design review**: a named reviewer signs off per doc. *Not something the implementation can do for itself.*
- [x] Glossary ([`docs/glossary.md`](docs/glossary.md))

## Phase 1 — Core Data Plane ✅

- [x] HTTP surface, `/health` + `/health/ready`, size limits, content negotiation
- [x] Canonical request/response/error model; request context and the uniform stage envelope
- [x] Anthropic adapter end to end, errors mapped into the taxonomy
- [x] SSE stream contract — six events, monotonic `seq`, one terminal event, `[DONE]`
- [x] Cancellation verified **at the upstream boundary**, not merely that the gateway returned
- [x] Three stream timeouts; clean vs error termination
- [x] API-key auth → principal; hash-only storage; every failure mode indistinguishable
- [x] **(gate)** Non-streaming and streaming requests end to end, with verified upstream cancellation
- [x] **(gate)** Structured log + trace + RED metrics per request
- [x] **(gate)** Measured added latency meets NFR-LAT — [`test/latency`](test/latency/), asserted in CI
- [x] **(gate)** Credentials never in logs or error bodies — asserted over real captured output

## Phase 2 — Multi-Provider Abstraction ✅

- [x] OpenAI and Gemini adapters behind the identical contract
- [x] Capability registry, negotiation, `/v1/models`, logical→physical aliasing, `provider_options`
- [x] System prompt, tool dialect, streaming shape, finish reason, and token accounting normalized per adapter
- [x] Conformance suite run against all three adapters
- [x] **(gate)** One canonical request served correctly by every provider
- [x] **(gate)** Switching provider behind a logical model is config-only ([`migration_test.go`](internal/ingress/migration_test.go), Scenario E)
- [x] **(gate)** Capability mismatch produces a typed error, never a leaked vendor error — including `frequency_penalty`, which used to be *silently dropped* by two adapters
- [ ] Self-hosted/local-model adapter (validates the non-per-token cost basis)

## Phase 3 — Reliability Primitives ✅

- [x] Bounded retry with jittered backoff; only retryable classes; deadline across all attempts
- [x] Circuit breaker: closed/open/half-open, latency tripping, per provider+model, distributed state with a shared probe token, gradual re-admission, anti-flap
- [x] Ordered-candidate failover; decision table keyed on the taxonomy
- [x] **Streaming failover limit** — transparent only before the first byte
- [x] Idempotency-key handling
- [x] **(gate)** Single-provider outage survived transparently
- [x] **(gate)** No self-inflicted retry storm — **measured at 0.40× amplification** against a 6.0× bound (Scenario A)
- [x] **(gate)** Breaker opens fleet-wide and re-admits gradually
- [x] **(gate)** A malformed 400 is never failed over

## Phase 4 — Cost & Control ✅

- [x] Per-attempt metering records; versioned price table; estimate → reconcile; attribution rollups
- [x] Async off-path emission; records kept separate from prompt content
- [x] Token-aware limiter: reserve on estimate, settle on actual, refund the delta
- [x] Limit dimensions × subjects; token bucket and fixed window; distributed enforcement
- [x] Fail-open vs fail-closed split per limit type ([ADR-0013](docs/decisions/0013-split-limiter-failure-mode.md))
- [x] Per-tenant capacity reservations
- [x] Quota/budget response headers — on **every** response, including successes and streams
- [x] Streaming per-chunk settlement and cancellation refunds
- [x] **(gate)** Every request produces an attributable cost record; per-team spend is queryable (Scenario C)
- [x] **(gate)** One tenant cannot exhaust another's capacity (Scenario B, reproduced and blocked)
- [x] **(gate)** Metering adds no measurable latency — async emission verified

## Phase 5 — Caching ✅

- [x] Deterministic key over the canonical request with tenant scope; TTL, model-version invalidation, purge
- [x] Non-determinism handling; per-request directives; streamed capture and replay-as-a-stream
- [x] Semantic tier: embedding, vector search, conservative threshold tuned to a false-positive budget
- [x] Correctness floor and safe-class gating, driven by [`internal/classify`](internal/classify/)
- [x] Tenant isolation in the semantic index
- [x] Hit-rate and savings metrics; shadow-sampled false-positive measurement
- [x] **(gate)** Exact duplicates served with zero provider tokens, indistinguishable to the caller
- [x] **(gate)** Semantic false-positive rate under the NFR-CORR ceiling in eval
- [x] **(gate)** No cross-tenant hit is possible
- [x] **(gate)** Savings reported from real metering data

## Phase 6 — Intelligent Routing ✅

- [x] Candidate funnel: all → capable → eligible → ranked, with the funnel emitted on the **success** path too
- [x] Strategies: cheapest-capable, lowest-latency, availability-weighted, capability-first, residency-constrained, weighted/canary, pinned
- [x] Hot-reloadable policy; precedence model; signal ingestion with freshness discipline
- [x] Cost-aware routing on live price tables; router orders, failover walks
- [x] Weighted and shadow traffic; stickiness with thundering-herd damping
- [x] Live latency and budget feeds
- [x] **(gate)** A cost policy routes to the cheapest capable target and a reversed price table reverses the route — config only
- [x] **(gate)** Routing decision latency inside its NFR-LAT slice
- [x] **(gate)** Every decision auditable from the response and telemetry
- [ ] **(gate)** A new provider introduced to production via shadow routing and cut over. *Mechanism built and tested; the gate is about a real production cutover.*

## Phase 7 — Hardening & Operability

- [x] Hot reload with versioned snapshots, atomic swap, last-known-good, and **live policy application** to the limiter and router
- [x] Complete degradation ladder, with every rung recording to the request *and* to `/health/ready`
- [x] Cold start: start UNREADY and retry rather than exit ([ADR-0017](docs/decisions/0017-cold-start-unready-and-persisted-lkg.md))
- [x] Load shedding and graceful overload ([`internal/shed`](internal/shed/))
- [x] Graceful shutdown / drain
- [x] Secret custody with rotation, revocation, per-account scoping, fail-closed ([`internal/secrets`](internal/secrets/))
- [x] TLS in transit, optional mTLS
- [x] Runbooks per failure domain ([`docs/operator-guide.md`](docs/operator-guide.md))
- [x] **(gate)** Every dependency can fail and the gateway degrades per the ladder — **chaos-tested**, [`test/chaos`](test/chaos/)
- [x] **(gate)** A config change ships with no redeploy and no request errors during reload
- [ ] Safe rollout tooling: canary deploys, health-gated rollout, fast rollback
- [ ] Horizontal scale-out validated; hot-partition mitigation for shared counters
- [ ] Load/soak/stress testing to NFR-SCALE *(the latency harness measures added latency, not sustained throughput)*
- [ ] Multi-region: regionalized cache/compute, per-limit consistency posture
- [ ] Capacity planning and autoscaling policy
- [ ] **(gate)** Sustained load test meets NFR-SCALE with headroom
- [ ] **(gate)** A full deploy → canary → rollback cycle demonstrated

---

## Known gaps

Recorded rather than hidden. Each is a deliberate stopping point, not an oversight.

**Secrets are built but not yet the credential path.** [`internal/secrets`](internal/secrets/) has custody, rotation, revocation, and fail-closed semantics with 93% coverage. Adapters still resolve keys from the environment at construction. Wiring it means moving credential resolution to call time, which touches all three adapters.

**Token counting is structural, not BPE.** The [ADR-0016](docs/decisions/0016-two-phase-token-estimation.md) phase-2 seam is live and refines against per-provider profiles that count message framing, tool schemas, and media — the parts a length heuristic misses, and misses in the under-reserving direction. A real tokenizer plugs into `provider.TokenCounter` with no call-site change.

**Not everything hot-reloads, and the guide says which.** Policy values swap live (limiter, routing, classification). Providers, cache stores, the meter, and telemetry are built with connections and goroutines and need a restart — [ADR-0014](docs/decisions/0014-config-propagation.md) scopes reload to policy for that reason.

**The metering sink is in-memory.** Spend is queryable for the life of the process. A durable sink is a few lines against `cost.Sink`; which one is a deployment choice this binary should not guess at.

**Adapter stream-open semantics are asymmetric.** OpenAI validates the upstream status inside `Stream` and errors; Anthropic returns the SDK's lazily-opening stream. The same total outage therefore yields a 503 or a 200 with an in-band `error` frame depending on the plan's shape. Both are legitimate under [10 §5](docs/10-streaming.md); the chaos suite asserts the invariant that holds either way.

**Spec-vs-code divergences found by the documentation audit** and not yet reconciled — in each case the code is deliberate and the spec predates it: [05 §7.1](docs/05-api-specification.md)'s four-event SSE example (the code implements [10 §2](docs/10-streaming.md)'s six-event model), §7.2's placement of authoritative usage before `done` rather than inside it, and the `ModelInfo` shape. `POST /v1/embeddings` and `GET /v1/models/{id}` are specified and not implemented. `DisallowUnknownFields` on the request decoder cannot coexist with §9.2's "adding an optional request field is non-breaking"; one of the two has to move.

---

## Cross-cutting

- [x] **Observability** — OTel traces and metrics, cardinality allowlist, per-phase metric catalog, prompt logging opt-in and governed
- [x] **Security** — auth, keys never logged, multi-tenancy isolation asserted across cache/counters/telemetry, SSRF-safe media fetching, TLS, secret custody
- [x] **Testing** — unit, conformance, contract, integration, chaos, latency regression; Scenarios A–F each reproduced and asserted prevented
- [x] **CI** — lint, vet, race, coverage, credential scan
- [ ] Container build, image scanning, SBOM
- [ ] Staged deploy pipeline with canary and automated rollback
- [ ] External security review before first production use
- [x] **Docs** — [API guide](docs/api-guide.md), [operator guide](docs/operator-guide.md), [provider onboarding](docs/provider-onboarding.md), [glossary](docs/glossary.md), ADR index

---

*When a task uncovers a design gap, fix the design doc and the [ADR log](docs/decisions/) first, then the code.*
