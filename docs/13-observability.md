# 13 — Observability

> **Status:** Design phase. This document specifies the observability design for the LLM Inference Gateway: the telemetry it emits, the dimensions it carries, how those dimensions are stored and queried, and the specific operational and financial questions the telemetry exists to answer. It is a design document, not an implementation manual — where a number appears (a retention window, a sampling rate, a cardinality budget) it is a starting point to be tuned against real traffic, not a constant to be hard-coded.
>
> **Audience:** Engineers building and operating the gateway, the platform team that will own its dashboards and alerts, and reviewers checking that the telemetry is designed to answer real questions rather than emitted by reflex. This document assumes you have run a metrics-and-tracing stack in production and have felt the bill that arrives when cardinality is not governed. It is written to be recognized by anyone who has tried to answer "why did cost spike?" from data that was never captured to answer it.

---

## Table of Contents

1. [Purpose: The Three Questions No Single Team Can Answer Today](#1-purpose-the-three-questions-no-single-team-can-answer-today)
2. [The Three Pillars and What Each Carries Here](#2-the-three-pillars-and-what-each-carries-here)
3. [The Canonical Telemetry Dimensions and the Cardinality Tradeoff](#3-the-canonical-telemetry-dimensions-and-the-cardinality-tradeoff)
4. [Key Metrics: A Catalog](#4-key-metrics-a-catalog)
5. [Distributed Tracing](#5-distributed-tracing)
6. [Structured Logging and the Sensitive-Data Problem](#6-structured-logging-and-the-sensitive-data-problem)
7. [Cost and Usage Telemetry](#7-cost-and-usage-telemetry)
8. [Quality and Degradation Detection](#8-quality-and-degradation-detection)
9. [Dashboards and Alerting](#9-dashboards-and-alerting)
10. [SLOs and SLIs](#10-slos-and-slis)
11. [Storage and the Cost of Telemetry](#11-storage-and-the-cost-of-telemetry)
12. [Design Tradeoffs and Alternatives](#12-design-tradeoffs-and-alternatives)

---

## 1. Purpose: The Three Questions No Single Team Can Answer Today

The gateway sits on the critical path of every LLM request in the organization. That position is a burden — a shared component whose failure is everyone's failure — but it is also the single most valuable observability asset the organization has, because it is the only place where *every* request, from every team, to every provider, passes through one instrumented seam. The purpose of this document is to convert that positional accident into a deliberate capability: **one queryable, org-wide view of every request, token, dollar, and latency percentile** ([README §5](../README.md), outcome stated in [01-problem-statement §10](01-problem-statement.md#10-what-solved-looks-like)).

The value of that view is defined not in the abstract but by three concrete questions the pre-gateway architecture ([01-problem-statement §3](01-problem-statement.md#3-how-the-problem-emerges-a-timeline)) structurally cannot answer, because each requires correlating data across teams that instrument themselves incompatibly:

1. **Operational health — "Is the system healthy right now, and if not, where?"** Answering this means seeing error rate, latency percentiles, and provider health *across all traffic simultaneously*, sliced by provider and model, in near real time. A single team sees only its own slice and cannot distinguish "my code is broken" from "the provider is degrading for everyone."

2. **Cost attribution — "Why did spend change, and who is responsible?"** This is [Scenario C](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record): finance sees a 5× invoice; engineering can offer only a guess, because caller identity was never captured at request time. The gateway answers this by attaching principal identity to every request's cost record and aggregating it live. The question stops being archaeology and becomes a query.

3. **Quality and degradation detection — "Is a provider getting quietly worse without erroring?"** This is [Scenario F](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record): a provider begins returning truncated or slower responses with no elevated error rate. The pattern is invisible in any one service's traffic and only emerges in aggregate. Detecting it requires baselines computed across the whole fleet — exactly the view no single team holds.

These three questions are the spec for everything that follows. A signal that does not help answer one of them is a candidate for deletion, because — as [§11](#11-storage-and-the-cost-of-telemetry) makes uncomfortably concrete — every signal has a storage and query cost, and an observability system that costs as much as it saves has defeated its own purpose. **We instrument with intent, and pay for cardinality deliberately rather than by accident** ([README §12 principles](../README.md)).

A framing note carried through the whole document: observability here is not a passive reporting layer bolted on at the end. The cost and usage data it captures ([§7](#7-cost-and-usage-telemetry)) is the *same* data the metering system enforces budgets from ([15-cost-tracking](15-cost-tracking.md)), and the health signals it computes ([§8](#8-quality-and-degradation-detection)) are the *same* signals the circuit breaker trips on ([12-circuit-breaker](12-circuit-breaker.md)). Observability is the sensory system of a control plane, not a diary it keeps after the fact.

---

## 2. The Three Pillars and What Each Carries Here

The gateway emits three kinds of telemetry — **metrics, traces, and logs** — instrumented through **OpenTelemetry (OTel)** as the single vendor-neutral standard, exported to a backend that is a deployment choice rather than a code dependency (the reasoning for OTel over vendor SDKs is in [§12](#12-design-tradeoffs-and-alternatives)). The three pillars are not redundant; they answer different question shapes at different cost points, and the central design discipline is putting each fact on the *cheapest pillar that can carry it*.

| Pillar | Question shape it answers | Cardinality it tolerates | What it carries here | Cost profile |
|---|---|---|---|---|
| **Metrics** | "How many / how fast / what percentile, over time, sliced by a few low-cardinality dimensions?" | Low — every label combination is a stored time series | Request rate, latency histograms (incl. TTFT, inter-token), error counts by code, token throughput, cost rate, cache-hit rate, rejections, breaker state, failover rate. See [§4](#4-key-metrics-a-catalog). | Cheap per data point, but cost is multiplicative in label cardinality — the trap this whole doc guards against. |
| **Traces** | "For *this one request*, where did the time and the decisions go across pipeline stages?" | High — but only on *sampled* requests | One span tree per request: ingress → limiter → cache → routing → adapter → provider, each span carrying its stage's high-cardinality attributes. See [§5](#5-distributed-tracing). | Moderate; controlled by sampling. Full fidelity on a fraction of requests. |
| **Logs** | "What exactly happened for *this* request/event, including the highest-cardinality fields and errors?" | High — arbitrary fields per line | One structured record per request (principal, ids, decision, outcome, token counts, error detail) plus discrete event logs. See [§6](#6-structured-logging-and-the-sensitive-data-problem). | Highest per-request volume; the sensitive-data surface. Prompt/response bodies are **opt-in only**. |

The division of labor is the design:

- **Metrics** are for *aggregate trends and alerting*. They answer "is error rate up?" and "what is p99 by provider?" cheaply and continuously, but they cannot tell you *which* request was slow — a histogram bucket has no request id. They carry only low-cardinality labels ([§3](#3-the-canonical-telemetry-dimensions-and-the-cardinality-tradeoff)).
- **Traces** are for *causal, per-request latency and decision attribution*. When a metric shows p99 climbing, a trace shows *where in the pipeline* the time went for a representative slow request. Traces carry the high-cardinality attributes metrics cannot afford, but only for the sampled subset ([§5](#5-distributed-tracing)).
- **Logs** are for *forensic detail and the highest-cardinality facts* — the exact error string, the routing candidate list, the full principal. They are the system of record for a single request's story.

The three are stitched together by shared correlation identifiers — the `request_id` and the trace/span ids — so that an alert on a metric leads to an exemplar trace ([§3.4](#34-exemplars-the-bridge-between-low-and-high-cardinality)) which leads to the structured log line for the same request. That stitching is what turns three separate tools into one investigative flow, and it is why the correlation ids in [§3](#3-the-canonical-telemetry-dimensions-and-the-cardinality-tradeoff) are non-negotiable fields.

---

## 3. The Canonical Telemetry Dimensions and the Cardinality Tradeoff

This section is the heart of the document. The gateway's observability is only as valuable as the *dimensions* it can slice by, and those dimensions are simultaneously the source of all its value and all its cost. Getting this table right — and getting the placement of each dimension onto the right pillar right — is the whole engineering problem of [README §8.7](../README.md#8-key-engineering-challenges).

### 3.1 The canonical dimension set

Every signal the gateway emits is drawn from one shared vocabulary of dimensions, so that a metric, a trace, and a log describing the same request agree on what they call the team, the model, and the outcome. This shared vocabulary is what makes the org-wide view *joinable*. The dimensions:

| Dimension | Example values | Cardinality | Where it belongs | Notes |
|---|---|---|---|---|
| `principal.team` | `payments`, `search`, `growth` | Low (tens) | Metric label + log + trace | The unit of cost attribution and isolation. Resolved from API key at ingress. |
| `principal.product` | `support-bot`, `coding-assistant` | Low–med (tens–low hundreds) | Metric label (guarded) + log + trace | One team may run several products. Watch the product of team×product. |
| `principal.environment` | `prod`, `staging`, `dev` | Low (single digits) | Metric label + log + trace | Cheap and high-value; almost always a legitimate metric label. |
| `principal.api_key_id` | `ak_9f2…` (opaque id, never the secret) | **High** (thousands+) | **Log/trace only** | Never a metric label. Key *id*, never the key material — see [14-security](14-security.md). |
| `model.logical` | `chat-default`, `summarize-cheap` | Low (tens) | Metric label + log + trace | The caller-facing logical alias ([08-routing-engine](08-routing-engine.md)). Stable across provider swaps. |
| `provider.name` | `openai`, `anthropic`, `bedrock`, `gemini` | Low (single digits) | Metric label + log + trace | The physical provider actually called. |
| `provider.model` | `gpt-4o-2024`, `claude-sonnet-4`, … | Low–med (tens) | Metric label + log + trace | The physical model + version. Version matters for degradation detection ([§8](#8-quality-and-degradation-detection)). |
| `cache.outcome` | `miss`, `exact_hit`, `semantic_hit` | Low (3) | Metric label + log + trace | Drives hit-rate and savings metrics ([07-cache-design](07-cache-design.md)). |
| `routing.strategy` | `cheapest_capable`, `lowest_latency`, `availability_weighted` | Low (single digits) | Metric label + log + trace | Which policy chose the target ([08-routing-engine](08-routing-engine.md)). |
| `routing.decision_reason` | `primary`, `failover_from:openai`, `residency_pinned` | Med | **Log/trace only** (bucketed for metrics) | Full reason is high-value forensics but too varied for a metric label. |
| `attempt.number` | `0`, `1`, `2` | Low (single digits) | Metric label + log + trace | Distinguishes first try from retries/failovers ([11-failover](11-failover.md)). |
| `attempt.is_failover` | `true`, `false` | Low (2) | Metric label + log + trace | The bucketed form of `decision_reason` that *is* safe as a metric label. |
| `circuit.state` | `closed`, `open`, `half_open` | Low (3) | Metric label + log + trace | Breaker state at decision time ([12-circuit-breaker](12-circuit-breaker.md)). |
| `region` | `us-east`, `eu-west` | Low (single digits) | Metric label + log + trace | Residency and provider-region health. |
| `status.code` | `ok`, `provider_5xx`, `rate_limited`, `budget_exceeded`, `timeout`, `cancelled` | Low (tens) | Metric label + log + trace | Normalized outcome taxonomy. The alerting backbone ([§9](#9-dashboards-and-alerting)). |
| `error.code` | provider-normalized error id | Med (tens–low hundreds) | **Log/trace only** (top-N bucketed for metrics) | Full provider error detail lives in logs; metrics see a bucketed class. |
| `streaming` | `true`, `false` | Low (2) | Metric label + log + trace | Streaming and non-streaming have different latency semantics ([10-streaming](10-streaming.md)). |
| `request_id` | `req_7c1…` (surfaced to caller, [05](05-api-specification.md)) | **Unbounded** (one per request) | **Log/trace only** | The correlation key. Never a metric label. |
| `trace_id` / `span_id` | OTel ids | **Unbounded** | **Trace/log only** | Stitches the pillars ([§2](#2-the-three-pillars-and-what-each-carries-here)). |

### 3.2 Why cardinality is the cost, stated plainly

A metric time series exists for **every distinct combination of label values**. A counter with labels `{provider, provider.model, model.logical, environment, cache.outcome, status.code, streaming}` has a cost equal to the *product* of the cardinalities of those labels — not the sum. Concretely, with rough live cardinalities:

```
providers (5) × provider.models (30) × logical models (20)
  × environments (3) × cache.outcome (3) × status.code (15) × streaming (2)
  ≈ 1,200,000 potential series — per metric.
```

Most combinations never occur, so the *active* series count is far lower, but it is not bounded by design — a single new provider or a burst of a rare error code multiplies the live set. Now add one high-cardinality label by mistake — `api_key_id` (thousands) or worse `request_id` (unbounded) — and the series count explodes without limit. This is the failure mode that turns an observability bill into a line item larger than the inference spend it was meant to govern. **A single mis-placed label is the difference between a metric that costs dollars a month and one that costs thousands.**

The rule that falls out of this is mechanical and enforced (see [§3.5](#35-governing-cardinality-in-practice)):

> **Metrics carry only bounded, low-cardinality dimensions. Anything per-request, per-key, or free-text goes on logs and traces, never on a metric label.**

### 3.3 The placement rule, restated as a decision procedure

For any dimension, ask in order:

1. **Is its value set bounded and small (roughly < 100) and stable over time?** If no → it is a log/trace field, full stop. (`request_id`, `api_key_id`, `error.code` free-text.)
2. **Do we need to alert on it or trend it over time, sliced?** If yes and it passed (1) → it earns a metric label. (`provider`, `status.code`, `cache.outcome`.)
3. **Is it high-cardinality but we still want to jump from an aggregate to a representative example?** → attach it to an **exemplar** ([§3.4](#34-exemplars-the-bridge-between-low-and-high-cardinality)), not a label.
4. **Is a high-cardinality field valuable only when bucketed?** → emit the *bucketed* form as a metric label and keep the *raw* form on logs/traces. (`error.code` → top-N + `other`; `routing.decision_reason` → `attempt.is_failover`.)

This procedure is why the table in [§3.1](#31-the-canonical-dimension-set) has a "Where it belongs" column that is frequently "log/trace only" even for dimensions that feel important. Importance does not earn a metric label; **bounded cardinality plus a trending/alerting need** does.

### 3.4 Exemplars: the bridge between low and high cardinality

The tension — metrics can't carry `request_id`, but when p99 spikes you desperately want *a* slow request's id — is resolved by **exemplars**. An exemplar is a single high-cardinality sample (a `trace_id` and its key attributes) attached to a metric bucket. The latency histogram stays cheap and low-cardinality, but each bucket carries a pointer to *one real trace* that landed in it.

The investigative flow this enables is the payoff of the whole design:

```
Alert fires: p99 latency for {provider=openai, model.logical=chat-default} breached SLO
   │
   ▼  click the p99 bucket's exemplar
Trace req_7c1… — a real request in that bucket
   │
   ▼  the trace shows provider span = 8.9s (the culprit stage)
   ▼  follow request_id to the structured log
Log line: full principal, routing candidates, error detail, finish_reason
```

Exemplars are the sanctioned way to get from a cheap aggregate to an expensive-but-precise example without paying high cardinality on every data point. They are why we can keep metrics lean *and* still debug specific requests.

### 3.5 Governing cardinality in practice

Discipline that is only a guideline gets violated the first time someone is debugging at 3 a.m. So placement is enforced mechanically, not by good intentions:

- **A metric-label allowlist.** The instrumentation layer accepts metric labels only from a fixed allowlist (the low-cardinality rows of [§3.1](#31-the-canonical-dimension-set)). Any other attribute passed at metric-emit time is dropped or rerouted to the log/trace context. New labels require a review that estimates the added series count.
- **Bucketing at the source.** `error.code` and `routing.decision_reason` are reduced to their bounded, allowlisted forms (`status.code`, `attempt.is_failover`, top-N error class) at emit time; the raw values continue to the log/trace.
- **A live cardinality budget with alerting.** Active series count per metric is itself a monitored signal ([§9](#9-dashboards-and-alerting)) with a ceiling; a sudden climb is treated as an incident, because it usually means a label leaked.
- **`api_key_id` and `request_id` are structurally barred from the metrics path** — not by convention but by the type of the metrics API the gateway code calls.

---

## 4. Key Metrics: A Catalog

The metric catalog is organized so that most of it maps to the **RED** method (Rate, Errors, Duration) for the request-serving path and the **USE** method (Utilization, Saturation, Errors) for the finite resources the gateway governs — provider quota, budgets, connection pools. Every metric below carries some subset of the low-cardinality labels from [§3.1](#31-the-canonical-dimension-set); the "Key labels" column names the ones that make it useful. Cross-links point to the document that owns the behavior the metric observes.

### 4.1 RED — the request-serving signals

| Metric | Type | Key labels | Answers | Source doc |
|---|---|---|---|---|
| `requests_total` | counter | `model.logical`, `provider`, `status.code`, `principal.team`, `streaming` | Request rate; the **R** in RED, and the denominator for every rate below | [04](04-system-design.md) |
| `request_duration_seconds` | histogram | `model.logical`, `provider`, `cache.outcome`, `streaming` | End-to-end latency p50/p95/p99; the **D**. Gateway-added latency is a derived SLI ([§10](#10-slos-and-slis)) | [04](04-system-design.md) |
| `errors_total` | counter | `status.code`, `error.code`(bucketed), `provider` | Error rate by normalized class; the **E** | [11](11-failover.md) |
| `stream_ttft_seconds` | histogram | `model.logical`, `provider` | Time-to-first-token — the latency users of streaming actually feel | [10](10-streaming.md) |
| `stream_inter_token_seconds` | histogram | `model.logical`, `provider` | Inter-token gap; catches "slow drip" degradation invisible to end-to-end latency | [10](10-streaming.md) |

TTFT and inter-token latency deserve emphasis: for a streaming request, end-to-end duration is a poor proxy for user experience. A response can have excellent total latency but terrible TTFT (the user stares at nothing, then everything arrives at once) or a good TTFT with a stalling inter-token rate. These are distinct histograms because they fail distinctly ([10-streaming](10-streaming.md)).

### 4.2 Tokens and cost

| Metric | Type | Key labels | Answers | Source doc |
|---|---|---|---|---|
| `tokens_input_total` | counter | `provider`, `provider.model`, `principal.team`, `model.logical` | Input token throughput | [15](15-cost-tracking.md) |
| `tokens_output_total` | counter | `provider`, `provider.model`, `principal.team`, `model.logical` | Output token throughput (the more expensive half) | [15](15-cost-tracking.md) |
| `cost_usd_total` | counter | `principal.team`, `principal.product`, `provider`, `model.logical`, `environment` | **Cost rate — the spine of Scenario C attribution** ([§7](#7-cost-and-usage-telemetry)) | [15](15-cost-tracking.md) |
| `wasted_tokens_total` | counter | `provider`, `principal.team`, `status.code` | Tokens billed for cancelled/failed-over streams — money spent on answers no one reads ([Scenario D](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)) | [10](10-streaming.md) |

`cost_usd_total` is computed at request time from token counts × the model's price at the time of the call, because price is not reconstructable later ([15-cost-tracking](15-cost-tracking.md)). It is deliberately labeled richly (team, product, provider, model, environment) — this is one metric where the attribution value justifies a larger series count, and the label set is chosen precisely to answer "who, on what, where" without a join.

### 4.3 Cache effectiveness

| Metric | Type | Key labels | Answers | Source doc |
|---|---|---|---|---|
| `cache_lookups_total` | counter | `cache.outcome`, `model.logical` | Cache hit rate = (exact_hit + semantic_hit) / total, sliceable by hit type | [07](07-cache-design.md) |
| `cache_estimated_savings_usd_total` | counter | `principal.team`, `model.logical` | Estimated dollars *not* spent because a hit avoided a provider call | [07](07-cache-design.md), [15](15-cost-tracking.md) |
| `cache_semantic_similarity` | histogram | `model.logical` | Distribution of similarity scores on semantic hits — surfaces threshold drift and false-positive risk | [07](07-cache-design.md) |

Splitting `cache.outcome` into `exact_hit` vs `semantic_hit` is deliberate: they have different correctness risk profiles ([07-cache-design](07-cache-design.md)), and the semantic-similarity histogram is an early-warning signal for a threshold set too loose (hits clustering near the cutoff = rising false-positive risk).

### 4.4 USE — the governed-resource signals

| Metric | Type | Key labels | Answers | Source doc |
|---|---|---|---|---|
| `ratelimit_rejections_total` | counter | `principal.team`, `limit_type` (`rpm`/`tpm`/`concurrency`) | Rate-limit rejections; **Saturation** of shared quota | [09](09-rate-limiter.md) |
| `budget_rejections_total` | counter | `principal.team`, `principal.product` | Requests refused for exceeding a spend budget | [09](09-rate-limiter.md), [15](15-cost-tracking.md) |
| `budget_utilization_ratio` | gauge | `principal.team`, `principal.product` | Fraction of budget consumed; feeds near-budget alerts ([§9](#9-dashboards-and-alerting)) | [15](15-cost-tracking.md) |
| `quota_utilization_ratio` | gauge | `provider`, `region` | Fraction of a provider account's quota in use; **Utilization** | [09](09-rate-limiter.md) |
| `circuit_state` | gauge (enum) | `provider`, `provider.model` | Breaker state (0/1/2 = closed/open/half_open) right now | [12](12-circuit-breaker.md) |
| `circuit_trips_total` | counter | `provider`, `provider.model` | How often breakers opened — a leading indicator of provider trouble | [12](12-circuit-breaker.md) |
| `failover_total` | counter | `from_provider`, `to_provider`, `status.code` | Failover rate and whether the fallback succeeded | [11](11-failover.md) |
| `provider_health_latency_seconds` | histogram | `provider`, `provider.model`, `region` | Provider-side latency as the gateway observes it (excludes gateway overhead) | [11](11-failover.md), [12](12-circuit-breaker.md) |
| `active_series_count` | gauge | `metric_name` | **The meta-metric:** cardinality of the telemetry itself ([§3.5](#35-governing-cardinality-in-practice)) | this doc |

The USE grouping matters because these are the signals that catch the [Scenario B](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) class of failure — one team saturating a shared resource. `quota_utilization_ratio` climbing while one team's `requests_total` spikes is that scenario rendered as a graph, before it becomes a page.

---

## 5. Distributed Tracing

Metrics tell you p99 is up; a trace tells you *why*, for a specific request, by decomposing its latency across the pipeline stages. Because the gateway is a linear pipeline of well-separated stages ([README §5](../README.md)), a trace maps cleanly onto it.

### 5.1 One trace per request, one span per stage

Each request produces a single trace whose root span is the ingress-to-response lifetime, with a child span per pipeline stage. An example breakdown for a **cache-miss, single-provider** request that ran slow:

```
Trace req_7c1a…  (total 9,240 ms)  status=ok  model.logical=chat-default
│
├─ ingress                    3 ms   auth, principal resolution, id minting
├─ rate_limiter              2 ms   token-estimate check, budget check   (09)
├─ normalize                 4 ms   canonical-form translation           (06)
├─ semantic_cache_lookup    121 ms   embedding + vector search → MISS      (07)
│    └─ attrs: cache.outcome=miss, cache.semantic_similarity=0.71 (<threshold)
├─ routing                   6 ms   strategy=cheapest_capable → openai    (08)
│    └─ attrs: candidates=[openai:gpt-4o, anthropic:claude-sonnet]
├─ provider_adapter        9,081 ms  circuit=closed, attempt=0            (06,12)
│    ├─ serialize            5 ms
│    ├─ provider_call     9,068 ms  ◀── the latency lives here
│    │     └─ attrs: provider=openai, provider.model=gpt-4o-2024, http.status=200
│    └─ deserialize         8 ms
└─ respond                  13 ms   cost record emitted, response metadata (07,15)
```

The value is immediate: the trace localizes 9,068 ms of a 9,240 ms request to the provider call itself, ruling out the gateway's own overhead in a glance. Each span carries the high-cardinality attributes that would be illegal as metric labels ([§3](#3-the-canonical-telemetry-dimensions-and-the-cardinality-tradeoff)) — the candidate list, the exact model version, the similarity score, the http status — which is precisely what tracing is for.

For a **failover** request, the trace shows the retry structure directly: two `provider_adapter` spans, the first with `status.code=provider_5xx` and `circuit` transitioning, the second with `attempt.number=1`, `attempt.is_failover=true`, `from_provider=openai`. The narrative of [11-failover](11-failover.md) becomes a picture.

### 5.2 Context propagation

Trace context is created at **ingress** (or continued, if the caller sent W3C `traceparent`/`tracecontext` headers — the gateway honors inbound context so a request traced in the calling application stitches to its gateway trace). Context propagates through every in-process stage automatically via the OTel context and, critically, **outward to the provider call span** so provider latency is measured inside the trace. The gateway does not forward its internal trace headers to third-party providers (they would be meaningless to them and could leak internal ids); the provider hop is timed by the adapter span, not by trusting provider-side tracing.

### 5.3 Sampling strategy and its tradeoff

Tracing every request at full fidelity is unaffordable at gateway volume — the storage cost ([§11](#11-storage-and-the-cost-of-telemetry)) would rival the inference bill. So traces are **sampled**, and the sampling strategy is itself a design decision with a real tradeoff:

| Strategy | Decision point | What it costs / gives |
|---|---|---|
| **Head-based** | At ingress, before the outcome is known | Cheap and simple; but samples blindly — you keep boring successful traces and *miss* the rare slow/errored ones you most need. |
| **Tail-based** | After the request completes, when latency/outcome are known | Lets you *always keep* errors and slow requests; but requires buffering all spans until completion, adding collector memory and complexity. |

The design uses a **hybrid**: a low **head-based baseline** (e.g., 1–5% of successful, fast requests — enough for aggregate latency-distribution sanity and exemplars) combined with **tail-based always-sample rules** for the requests that carry the most diagnostic value:

- **Always sample errors** (`status.code != ok`).
- **Always sample slow requests** (end-to-end latency above a percentile threshold, e.g. > p99).
- **Always sample failovers, breaker-open decisions, and semantic hits near the similarity threshold** — the events that correlate with the incidents in [01-problem-statement §5](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record).

The tradeoff stated honestly: tail sampling means we cannot compute exact request counts from traces (traces are a biased sample by construction — over-representing errors and slowness). That is fine, because **counts come from metrics, not traces** ([§2](#2-the-three-pillars-and-what-each-carries-here)). Traces are for causal debugging of representative and pathological requests, not for census. Keeping that division clear is what lets us sample aggressively without losing anything we rely on traces for.

### 5.4 The caller-visible request id

Every response carries a `request_id` in its metadata ([05-api-specification](05-api-specification.md)). That id is the same value indexed on the request's logs and set as an attribute on its trace. This is the single most operationally valuable affordance in the whole design: **a caller who reports "request `req_7c1a…` was slow" hands the operator a direct key into the trace and the log for that exact request** — no time-range guessing, no correlation archaeology. The id is opaque, carries no PII, and is safe to surface. It is the user-facing end of the correlation chain that [§2](#2-the-three-pillars-and-what-each-carries-here) builds internally.

---

## 6. Structured Logging and the Sensitive-Data Problem

### 6.1 The per-request structured log

Every request emits exactly one structured (JSON) summary log line at completion, carrying the full dimension set — including the high-cardinality fields that are illegal on metrics. This is the forensic system of record. Its schema:

| Field | Example | Purpose |
|---|---|---|
| `timestamp`, `request_id`, `trace_id` | … | Correlation across pillars ([§2](#2-the-three-pillars-and-what-each-carries-here)) |
| `principal.{team,product,environment,api_key_id}` | `payments / support-bot / prod / ak_9f2…` | Full attribution ([§3](#3-the-canonical-telemetry-dimensions-and-the-cardinality-tradeoff)) |
| `model.logical`, `provider`, `provider.model` | `chat-default / openai / gpt-4o-2024` | Logical→physical mapping actually used |
| `cache.outcome`, `cache.semantic_similarity` | `miss` / `0.71` | Cache behavior ([07](07-cache-design.md)) |
| `routing.strategy`, `routing.decision_reason` | `cheapest_capable` / `primary` | Full routing rationale ([08](08-routing-engine.md)) |
| `attempt.number`, `attempt.is_failover`, `circuit.state` | `0` / `false` / `closed` | Reliability path ([11](11-failover.md), [12](12-circuit-breaker.md)) |
| `status.code`, `error.code`, `error.detail` | `ok` / — / — | Normalized + raw outcome |
| `tokens.{input,output}`, `cost_usd`, `finish_reason` | `812 / 240 / 0.014 / stop` | Usage, cost ([15](15-cost-tracking.md)), and quality signal ([§8](#8-quality-and-degradation-detection)) |
| `latency.{total,ttft,provider}_ms` | `9240 / — / 9068` | Latency decomposition |
| `streaming`, `region` | `false` / `us-east` | Path and residency |
| **`prompt`, `completion`** | **omitted by default** | **Opt-in only — see [§6.3](#63-the-sensitive-data-problem-prompts-and-completions)** |

Discrete non-request events (breaker state changes, config reloads, provider health transitions, sampling-rate changes) are logged separately with the same correlation ids where applicable, so a breaker opening in the log timeline lines up with the `circuit_trips_total` metric and the affected requests' traces.

### 6.2 Log levels

- **ERROR** — the gateway failed to serve a request it should have (all failover attempts exhausted, internal fault). Actionable; feeds alerting.
- **WARN** — a recoverable degradation occurred (a failover happened, a breaker opened, a request was retried). Not user-visible, but a trend to watch.
- **INFO** — the one-line per-request summary above, and lifecycle events. This is the bulk volume and the default production level.
- **DEBUG** — verbose stage-internal detail; off in production, enabled per-principal or per-request for targeted investigation, never fleet-wide at volume.

### 6.3 The sensitive-data problem: prompts and completions

This is the most consequential policy in the document. **Prompts and completions are frequently the organization's single most sensitive data** — they contain customer PII, proprietary code, internal strategy, and regulated content ([README §7](../README.md#7-why-companies-build-this-internally), [01-problem-statement §4.4](01-problem-statement.md#4-the-duplicated-concerns-in-detail)). The gateway sees *all of it*, for *every team*. That concentration is exactly what makes the org-wide view valuable and exactly what makes careless logging a catastrophe: a single over-eager `log.info(prompt)` turns the observability backend into the highest-value breach target in the company.

The design is therefore strict and non-negotiable:

- **Prompt and completion bodies are NEVER logged by default.** The structured log carries token *counts*, `finish_reason`, and latency — the metadata needed for cost and quality — but not the content.
- **Content logging is OPT-IN, per-principal, and governed.** A team may enable prompt/response capture for its own traffic (for debugging or eval-set collection), but only through an explicit, audited configuration grant, never as a global default and never for another team's traffic.
- **When enabled, capture is subject to redaction, retention, and access policy owned by [14-security](14-security.md)** — PII detection and redaction on the way in, short and separate retention, encryption, and access controls distinct from (and stricter than) the metadata logs. This document defers the *how* of redaction and retention to [14-security](14-security.md) deliberately; observability's job is to make content logging *impossible by accident* and *auditable when deliberate*, not to invent the data-protection mechanism.

The tradeoff is explicit: opting out of content logging by default means some debugging is harder — you cannot always see the exact prompt that produced a bad response without having opted that principal in beforehand. We accept that cost. **The blast radius of centralizing every team's most sensitive data in a telemetry store is not worth the debugging convenience of logging it by default.** Correctness of the safety posture wins over convenience, consistent with the correctness-over-cost-savings principle in [01-problem-statement §11](01-problem-statement.md#11-constraints-and-forces).

---

## 7. Cost and Usage Telemetry

Cost is not a separate telemetry pipeline; it is a first-class dimension of the same per-request signal, because — as [01-problem-statement §7](01-problem-statement.md#7-the-cost-dimension) argues — cost is a *data-plane* problem solved on the request path, not a reporting problem solved from invoices.

### 7.1 How cost data flows

On every request, the provider adapter returns authoritative token counts (input and output). At the response stage, the gateway computes `cost_usd = tokens × price(provider.model, at request time)` and emits it three ways, once, from one computation:

1. **To metrics** as `cost_usd_total` and `tokens_*_total`, richly labeled by principal and model ([§4.2](#42-tokens-and-cost)) — the aggregatable, real-time layer.
2. **To the structured log** as `cost_usd`, `tokens.input`, `tokens.output` ([§6.1](#61-the-per-request-structured-log)) — the per-request record of truth.
3. **To the metering system** ([15-cost-tracking](15-cost-tracking.md)) as the authoritative usage event that also drives budget enforcement ([09-rate-limiter](09-rate-limiter.md)).

The single-source discipline matters: the number finance sees, the number the budget enforces against, and the number on the dashboard are *the same number*, computed once. Divergent cost figures across systems is itself a class of incident this design forecloses.

### 7.2 Real-time attribution — answering Scenario C

Because `cost_usd_total` is labeled by `principal.team`, `principal.product`, `provider`, `model.logical`, and `environment`, the [Scenario C](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) question — "why did spend go up 5×, and who is responsible?" — becomes a live query, not a quarter-late spreadsheet:

- `sum(rate(cost_usd_total)) by (principal.team)` → cost per team, right now.
- Diff against a baseline window → *which* team's spend changed, and when.
- Drill via the same dimensions → whether the increase is more requests, a shift to a pricier model, a drop in cache-hit rate, or a per-request token increase.

That drill-down is the difference between "engineering cannot attribute the invoice" (the pre-gateway reality) and "the spike is `growth / content-gen` in `prod`, driven by cache-hit rate falling from 40% to 8% after a prompt change last Tuesday." The observability system does not just report the total; it explains the delta. The dashboards that present this live in [§9](#9-dashboards-and-alerting); the metering, pricing, and budget mechanics live in [15-cost-tracking](15-cost-tracking.md).

---

## 8. Quality and Degradation Detection

[Scenario F](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) is the subtlest failure the gateway must observe: a provider that gets *quietly worse* without erroring. No 5xx, no timeout — just slower responses, or completions that stop early, or shorter outputs than the same prompts used to produce. Each individual request looks fine. The degradation exists only in the *distribution*, across many requests, over time — the aggregate view no single team has and the gateway uniquely does.

### 8.1 The silent-degradation signals

| Signal | What shifts | How we detect it |
|---|---|---|
| **Latency drift without errors** | `request_duration_seconds` / `provider_health_latency_seconds` percentiles climb while `errors_total` stays flat | Percentile trend vs a rolling baseline, per `provider.model`. Rising latency + flat error rate is the signature. |
| **Finish-reason distribution shift** | The mix of `finish_reason` (`stop` / `length` / `content_filter` / `error`) moves — e.g. `length` (truncation) rises | Track `finish_reason` as a distribution per `provider.model`; alert on a shift beyond a band. A truncation-rate jump is a quality regression even with zero errors. |
| **Output-length anomaly** | Output token count for comparable requests drops (or spikes) | Baseline the output-token distribution per `model.logical`; flag a distribution shift. Shorter answers to the same prompts = silent quality loss. |
| **Cache false-positive risk** | `cache_semantic_similarity` on hits clusters toward the threshold | Watch the similarity histogram ([§4.3](#43-cache-effectiveness)); rising density near the cutoff means the threshold is too loose ([07](07-cache-design.md)). |

`finish_reason` is the highest-value quality signal and is why it is a first-class field on every log line ([§6.1](#61-the-per-request-structured-log)) despite not being a cost or latency field. A provider silently increasing truncation is a real degradation that *only* the finish-reason distribution reveals — errors and latency both stay clean.

### 8.2 Baselines and alerting

Detection requires a *baseline* to deviate from. The design maintains rolling baselines (e.g., trailing 7-day, same-hour-of-day where diurnal patterns matter) per `provider.model` for the latency percentiles, finish-reason mix, and output-length distribution. Degradation alerts fire on *statistically meaningful deviation from baseline*, not on absolute thresholds — because the whole point is catching a *change*, and a fixed threshold either misses a slow drift or false-alarms on a model that is simply slow by nature.

Crucially, these same aggregate signals are inputs the circuit breaker and router consume: a provider degrading on latency and truncation is a candidate for deprioritization in routing ([08-routing-engine](08-routing-engine.md)) or, past a threshold, for the breaker ([12-circuit-breaker](12-circuit-breaker.md)). Observability detects the drift; the control plane reacts to it. This is the [§1](#1-purpose-the-three-questions-no-single-team-can-answer-today) framing made concrete — the sensory system feeding the reflexes.

---

## 9. Dashboards and Alerting

Dashboards are the standing answers to the [§1](#1-purpose-the-three-questions-no-single-team-can-answer-today) questions; alerts are the subset of those answers urgent enough to interrupt someone. Both are built from the metrics catalog ([§4](#4-key-metrics-a-catalog)) and drill into traces and logs via correlation ids ([§3.4](#34-exemplars-the-bridge-between-low-and-high-cardinality)).

### 9.1 The standard dashboards

| Dashboard | Primary question | Key panels |
|---|---|---|
| **Org cost** | "What are we spending, on what, trending where?" | `cost_usd_total` by team / product / provider / model; cache savings; token throughput; cost-per-request trend |
| **Per-team** | "What is *my* team's usage, cost, latency, and reliability?" | The org panels filtered to one `principal.team`; budget utilization; self-serve for the team that owns the traffic |
| **Provider health** | "How is each provider behaving for us right now?" | `provider_health_latency_seconds` percentiles; error rate by provider; breaker state; failover rate; finish-reason mix ([§8](#8-quality-and-degradation-detection)) |
| **Reliability / SLO** | "Are we meeting our promises, and how much error budget is left?" | SLI compliance vs SLO ([§10](#10-slos-and-slis)); error-budget burn-down; added-latency SLI; availability |

### 9.2 Alert conditions

| Alert | Condition | Why it pages | Source |
|---|---|---|---|
| **Near-budget** | `budget_utilization_ratio` > 0.8 (warn), > 0.95 (page) for a team/product | Prevents [Scenario B](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record)-style overspend before it happens, not after | [15](15-cost-tracking.md) |
| **Breaker opened** | `circuit_state` → open for a `provider.model` | A provider is failing enough to be pulled from rotation; failover load is now shifting | [12](12-circuit-breaker.md) |
| **Error-rate** | `errors_total` rate over `requests_total` breaches a threshold, by provider | Operational health, question 1 — sliced so a single provider's fault is distinguishable from a gateway fault | [11](11-failover.md) |
| **Latency SLO burn** | Error-budget burn rate for the added-latency or availability SLO exceeds a fast/slow-burn threshold | The disciplined form of "latency is bad" — pages on *budget burn*, not on a single spike ([§10](#10-slos-and-slis)) | this doc |
| **Silent degradation** | Latency/finish-reason/output-length deviation from baseline ([§8.2](#82-baselines-and-alerting)) | Catches [Scenario F](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) — the failure with no errors | [08](08-routing-engine.md), [12](12-circuit-breaker.md) |
| **Cardinality blowout** | `active_series_count` climbs past its budget ([§3.5](#35-governing-cardinality-in-practice)) | A label leaked; the observability bill is about to spike. The system watching itself. | this doc |

Alert design follows the SLO discipline of [§10](#10-slos-and-slis): page on symptoms users feel (burned error budget, near-budget spend) and on control-plane state changes (breaker open), not on every transient metric wobble. An alert that fires on a single slow request trains its recipients to ignore it.

---

## 10. SLOs and SLIs

The gateway is load-bearing ([README §5](../README.md), [01-problem-statement §11](01-problem-statement.md#11-constraints-and-forces)) — once every AI feature depends on it, its reliability *is* the product's reliability. So its promises must be measured, not asserted. SLIs are the measurements; SLOs are the targets; error budgets are what make the targets negotiable rather than absolute.

### 10.1 The SLIs

| SLI | Definition | Derived from |
|---|---|---|
| **Availability** | Fraction of requests the gateway serves with a non-gateway-fault outcome (`status.code` not in the gateway-fault set; provider faults that were correctly failed-over count as *served*) | `requests_total`, `errors_total` |
| **Added latency** | Gateway-attributable latency = `latency.total` − `latency.provider` (the overhead the gateway itself adds, excluding provider time) | `request_duration_seconds`, provider span ([§5](#5-distributed-tracing)) |
| **Correctness** | Fraction of responses free of gateway-caused correctness faults — chiefly the semantic-cache false-positive rate ([07](07-cache-design.md)) held below a ceiling | `cache_semantic_similarity`, sampled evals |

The **added-latency** SLI is the one unique to this system and the one that keeps the whole project honest: the gateway's entire value proposition collapses if the hop it adds is expensive enough that teams route around it ([README §8.6](../README.md#8-key-engineering-challenges)). Measuring *added* latency — not end-to-end latency, which is dominated by the provider and outside the gateway's control — is what makes the SLO fair and actionable.

### 10.2 Example SLOs and error budgets

Tied to the NFRs in [02-product-requirements](02-product-requirements.md) (illustrative targets, to be ratified there):

- **Availability:** 99.95% of requests served without gateway fault, monthly (matching NFR-AVAIL-001). Error budget: ~0.05% ≈ 22 minutes of full-fault-equivalent per month.
- **Added latency:** p99 gateway-added latency < 15 ms for cache-miss, non-streaming requests, monthly. (Cache *hits* should be far faster; provider time is excluded.)
- **Correctness:** semantic-cache false-positive rate < the explicit ceiling (target ≤ 0.1%, NFR-CORR-001), validated by sampled evals ([07](07-cache-design.md)).

The **error budget** framing is what makes these operable: a 99.95% target is a permission to be unavailable 0.05% of the time, and the reliability dashboard ([§9](#9-dashboards-and-alerting)) burns that budget down visibly. Alerts fire on *burn rate* — a fast burn (budget being spent in hours) pages immediately; a slow burn (drifting toward exhaustion over weeks) opens a ticket. This is what separates SLO-driven alerting from threshold-driven noise: it ties the urgency of a page to the rate at which a *promise* is being broken, not to a raw metric crossing a line.

---

## 11. Storage and the Cost of Telemetry

Here the document turns its own principle on itself. The gateway exists to *reduce and attribute* cost ([01-problem-statement §7](01-problem-statement.md#7-the-cost-dimension)). An observability system that costs as much as the inference it observes has failed on the project's own terms. High-cardinality telemetry is expensive, and the meta-tradeoff is real: **observing an infrastructure system deeply enough to be useful, without its telemetry costing as much as it saves.**

### 11.1 The three cost levers

The three pillars have three different cost shapes, and each is controlled differently:

- **Metrics** cost by *active series count* ([§3.2](#32-why-cardinality-is-the-cost-stated-plainly)) × retention. Controlled by the cardinality governance of [§3.5](#35-governing-cardinality-in-practice) — the single highest-leverage cost control in the whole design. A leaked label costs more than months of everything else.
- **Traces** cost by *sampled volume* × retention. Controlled by the hybrid sampling of [§5.3](#53-sampling-strategy-and-its-tradeoff) — full fidelity on a small, deliberately-chosen fraction.
- **Logs** cost by *raw volume* × retention. Controlled by log level, the one-line-per-request discipline ([§6.1](#61-the-per-request-structured-log)), and *not* logging content by default ([§6.3](#63-the-sensitive-data-problem-prompts-and-completions)) — which is a cost control as much as a security control.

### 11.2 Retention tiers and rollups

No single retention setting is right for all telemetry, so retention is *tiered* by how the data ages in value:

| Tier | Data | Retention | Rationale |
|---|---|---|---|
| **Hot / high-resolution** | Raw metrics at full scrape resolution; recent traces; recent logs | Days (e.g. 7–14) | Incident response and live debugging need full fidelity, but only recently. |
| **Warm / rolled-up** | Metrics downsampled to coarser intervals (5-min, 1-hour); aggregated per-team/day cost rollups | Weeks–months | Trend analysis and dashboards don't need per-second resolution from last quarter. |
| **Cold / aggregate** | Long-horizon cost and usage rollups (per-team, per-month), pre-aggregated | Years, if needed for finance/compliance | Attribution history and capacity planning need the *aggregate*, not the raw events. |

**Rollups are the key move.** Raw per-request cost events are enormous and mostly redundant after the fact; a pre-aggregated per-team-per-day cost table answers every historical attribution question at a tiny fraction of the storage. We keep raw data only as long as its *per-request* detail is plausibly needed (incident window), and keep *aggregates* as long as the *trends* are needed. Traces and content logs ([§6.3](#63-the-sensitive-data-problem-prompts-and-completions)) get the *shortest* retention of all — traces because they're a debugging aid with a short useful life, content because retaining sensitive data is a liability governed by [14-security](14-security.md).

### 11.3 The honest bottom line

Sampling, rollups, and cardinality caps all trade *completeness* for *affordability*. We accept, deliberately: we do not have a full-fidelity trace of every request (we sample); we do not keep per-second metrics forever (we roll up); we do not log content (we opt in). Each is a small, named loss taken so the observability system stays an order of magnitude cheaper than the spend it governs. The alternative — instrument everything, at full cardinality, forever — is the failure mode this section exists to prevent, and it is a failure precisely because it would make the observability system itself the thing that needs a gateway to control its cost.

---

## 12. Design Tradeoffs and Alternatives

The decisions below are recorded, with fuller context, in [decisions/](decisions/). Summarized here with what each gives up:

### 12.1 OpenTelemetry vs. vendor SDKs

**Chosen: OTel as the instrumentation standard, with a swappable exporter to a backend.** The gateway instruments once against a vendor-neutral API; the backend (the metrics store, the trace/log store) is a deployment choice changed by configuration, not a code rewrite. This mirrors the gateway's own core thesis — depend on a stable contract, keep the vendor swappable ([01-problem-statement §9](01-problem-statement.md#9-framing-the-problem-as-a-layer)). It would be hypocritical to build a provider-agnostic gateway on a provider-locked observability SDK. **Given up:** some vendor SDKs offer richer turnkey features and marginally lower integration effort; OTel's abstraction occasionally lags a backend's newest capability, and the collector is one more component to operate. We accept that in exchange for not re-instrumenting the entire critical path to change a backend.

### 12.2 Metric cardinality limits

**Chosen: a hard, allowlisted, enforced cardinality budget ([§3.5](#35-governing-cardinality-in-practice)).** Metrics carry only bounded low-cardinality labels; everything else lives on logs, traces, and exemplars. **Given up:** the ability to freely slice metrics by any dimension on a whim — some questions require a trace or a log query rather than a one-click metric filter. This is a deliberate constraint, chosen because the alternative (permissive labeling) is the single most common way observability bills silently exceed the systems they observe ([§3.2](#32-why-cardinality-is-the-cost-stated-plainly)).

### 12.3 Sampling strategy

**Chosen: hybrid head + tail sampling with always-sample rules for errors, slow requests, and control-plane events ([§5.3](#53-sampling-strategy-and-its-tradeoff)).** **Given up:** exact request census from traces (that comes from metrics instead) and the operational simplicity of pure head sampling — tail sampling needs the collector to buffer spans until a request completes, adding memory and a moving part. We take that complexity because blind head sampling would systematically discard the rare pathological traces that are the entire reason to keep traces.

### 12.4 Log everything vs. sample logs

**Chosen: one structured line per request at INFO, no content by default, content logging opt-in and governed ([§6](#6-structured-logging-and-the-sensitive-data-problem)).** We do *not* sample the per-request summary log — every request's metadata line is kept, because it is the forensic record of truth and its volume is bounded and modest. We *do* refuse content by default. **Given up:** the convenience of always having the exact prompt/response on hand for debugging, and the marginal storage of keeping every summary line rather than sampling them. The first is given up for the security blast-radius reason in [§6.3](#63-the-sensitive-data-problem-prompts-and-completions); the second is not worth giving up, because the summary line is the one artifact that reliably answers "what happened to *this* request."

---

*Next: [14-security](14-security.md) specifies the redaction, PII, retention, and access-control policies that govern the opt-in content logging this document defers to it, and [15-cost-tracking](15-cost-tracking.md) details the metering and budget mechanics behind the cost telemetry in [§7](#7-cost-and-usage-telemetry). Decisions referenced here are recorded in [decisions/](decisions/). Back to the [README](../README.md).*
