# 15 — Cost Tracking

> **Status:** Design phase. This document specifies how the gateway meters, prices, and attributes the cost of every inference request. It owns *tracking* and *attribution*. It does not own *optimization* (that is the cache, [07-cache-design](07-cache-design.md), and the router, [08-routing-engine](08-routing-engine.md)) nor *control* (that is the rate limiter's budget enforcement, [09-rate-limiter](09-rate-limiter.md)). Where those concerns touch cost, this document defines the telemetry they consume and produce, and hands the enforcement decision off explicitly.
>
> **Audience:** Engineers implementing the cost-metering path, and the platform, finance, and FinOps stakeholders who will read what it produces. This document assumes you have seen an LLM invoice you could not explain — [Scenario C](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) — and want to know precisely how the gateway makes that impossible.

---

## Table of Contents

1. [Purpose and Scope: Cost Is a Data-Plane Problem](#1-purpose-and-scope-cost-is-a-data-plane-problem)
2. [The Metering Record](#2-the-metering-record)
3. [Token Accounting: Estimate versus Actual](#3-token-accounting-estimate-versus-actual)
4. [The Pricing Model](#4-the-pricing-model)
5. [The Attribution Hierarchy](#5-the-attribution-hierarchy)
6. [Cost from Cache and Routing: Measuring Savings](#6-cost-from-cache-and-routing-measuring-savings)
7. [Budgets and the Enforcement Interplay](#7-budgets-and-the-enforcement-interplay)
8. [Real-Time versus Reconciled](#8-real-time-versus-reconciled)
9. [Reporting and Export](#9-reporting-and-export)
10. [The Data Pipeline](#10-the-data-pipeline)
11. [Privacy: Attribution Metadata Is Not Prompt Content](#11-privacy-attribution-metadata-is-not-prompt-content)
12. [Design Tradeoffs and Alternatives](#12-design-tradeoffs-and-alternatives)
13. [Summary](#13-summary)

---

## 1. Purpose and Scope: Cost Is a Data-Plane Problem

Inference cost has changed category. When LLM spend was an experimental rounding error, leaving it untracked was harmless. At production scale it is one of the largest *variable* costs in the business — a cost of goods sold for AI features — and it is being spent through an interface with no meter. [Problem statement §7](01-problem-statement.md#7-the-cost-dimension) names the three compounding failures this creates: spend that is **untracked**, **unoptimized**, and **uncontrolled**. This document owns the first. Optimization is measured here but delivered by the cache and router; control is measured here but enforced by the rate limiter. The division matters: *observing* spend and *changing* spend are different jobs with different failure modes, and conflating them produces a metering system that is also a bottleneck.

The central claim of this document is that cost is a **data-plane problem, not a reporting problem**, and it must be solved on the request path or it cannot be solved at all.

Here is why. Attribution is the act of assigning a unit of spend to the party responsible for it — a team, a product, an environment, an API key. The information required to do that assignment exists in exactly one place and at exactly one moment: **on the request, at the time it is made.** The caller's identity, the logical model they asked for, the physical model they actually got, whether a cache served them, whether a failover cost them a second provider call — all of this is present in the gateway's own memory while the request is in flight, and nowhere else afterward.

A provider invoice cannot reconstruct any of it. The invoice is a monthly total against one API key, aggregated across every team, product, and environment that shared that key. It does not know your org chart. It does not know that 60% of those tokens belong to the support chatbot and 40% to a batch enrichment job, because the concept "chatbot" never crossed the provider's boundary. This is the mechanism behind Scenario C: the spend was one undifferentiated number *because the caller identity was never captured at request time*, and no amount of after-the-fact analysis can recover a dimension that was never recorded. You cannot un-mix paint.

The consequence for the design is strict:

- **Every request must be metered** — there is no sampling for cost, because a sampled cost record cannot be summed into an accurate total.
- **Metering must capture principal identity from the request itself** — see [05-api-specification](05-api-specification.md) for where principal identity enters and [14-security](14-security.md) for how it is authenticated. Cost attribution is only as trustworthy as the identity it is stamped with.
- **Metering must not add latency to the hot path** — the record is assembled on-path but emitted off-path (§10). The gateway is load-bearing; if metering slows requests, teams route around it and the meter goes dark exactly where the money is.

What this document is **not**: it is not a billing system. That is a stated non-goal ([README §4](../README.md#4-non-goals)). The gateway produces accurate, attributable *telemetry* about spend; it does not generate invoices, charge customers, or move money. It is the meter and the sub-meters, not the utility company's billing department. Its output feeds finance and FinOps systems (§9) — "Stripe for LLM APIs" in the sense of instrumentation and attribution, not in the sense of processing payments.

---

## 2. The Metering Record

Everything in this document reduces to one artifact: a single immutable record emitted per request (and, as we will see, per *attempt*). If this record is right, every rollup, dashboard, budget check, and export is a query over it. If it is wrong or missing a field, no downstream system can repair it. The record is therefore the load-bearing schema of the entire cost subsystem, and it is specified before anything else.

### 2.1 Schema

| Field | Type | Source | Notes |
|---|---|---|---|
| `record_id` | UUID | gateway | Unique per emitted record. One request may emit multiple records (see `attempt_number`). |
| `request_id` | UUID | gateway | Correlates to the observability trace ([13-observability](13-observability.md)) and to all attempts of one logical request. |
| `timestamp_start` | RFC3339 (UTC) | gateway | When the request entered the provider-adapter stage. |
| `timestamp_end` | RFC3339 (UTC) | gateway | When the response (or terminal error) completed. |
| `principal.team` | string | request identity | Attribution dimension. Required. |
| `principal.product` | string | request identity | Attribution dimension. Required. |
| `principal.environment` | enum(`prod`,`staging`,`dev`) | request identity | Attribution dimension. Required. |
| `principal.api_key_id` | string | request identity | The key *identifier*, never the key material. Finest attribution grain. |
| `principal.org` | string | request identity | Top of the hierarchy; usually implicit/constant in single-tenant deployments. |
| `logical_model` | string | request | What the caller asked for, e.g. `chat-standard`. The stable contract ([06-provider-abstraction](06-provider-abstraction.md)). |
| `physical_provider` | string | routing | Who actually served it, e.g. `openai`, `anthropic`, `self-hosted`. |
| `physical_model` | string | routing | The concrete model, e.g. `gpt-4o-2024-08-06`. |
| `routing_reason` | enum | router | `primary`, `cheapest_capable`, `failover`, `override`. Links this record to [08-routing-engine](08-routing-engine.md). |
| `input_tokens` | int | provider usage | Prompt tokens. Estimated pre-call, reconciled to actual post-call (§3). |
| `output_tokens` | int | provider usage | Completion tokens. Known only post-call. |
| `cached_tokens` | int (nullable) | provider usage | Provider-side prompt-cache tokens, where the provider reports them (distinct from gateway cache hits; see §6). |
| `cache_outcome` | enum | cache | `miss`, `exact_hit`, `semantic_hit`, `bypass`. A hit means near-zero provider cost — recording it is how savings become measurable (§6). |
| `pricing_version` | string | pricing store | The version of the price table applied (§4). Makes the record reproducible forever. |
| `estimated_cost` | decimal (USD) | gateway | Computed pre-call from estimated tokens and price. Used for budget checks (§7). |
| `actual_cost` | decimal (USD) | gateway | Computed post-call from actual usage and price. The authoritative gateway figure. |
| `currency` | ISO 4217 | pricing store | Records are stored in a canonical currency (USD); provider-native currency retained if it differs. |
| `attempt_number` | int | gateway | 1 for the first try; increments per retry/failover. Every attempt that hit a provider has cost. |
| `attempt_outcome` | enum | gateway | `success`, `provider_error`, `timeout`, `cancelled`. Failed attempts still cost money if tokens were generated. |
| `latency_ms` | int | gateway | End-to-end provider latency for this attempt. Correlates cost with performance. |
| `is_terminal` | bool | gateway | Whether this attempt produced the response the caller received. |

### 2.2 Why the record is per-attempt, not per-request

A single logical request can strike a provider more than once: a retry after a 500, a failover to a second provider after the first times out ([11-failover](11-failover.md), [12-circuit-breaker](12-circuit-breaker.md)). **Each of those attempts may have generated tokens, and generated tokens are billed even when the attempt is discarded.** A timeout that fires after the provider has already streamed 400 tokens costs 400 tokens for an answer the caller never saw (this is the cost face of [Scenario D](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record), the streaming cancellation leak).

If the record were per-request, that waste would be invisible — the classic under-measurement failure. So the metering unit is the **attempt**, and the logical request's total cost is the sum of its attempts:

```
request_cost(request_id) = Σ actual_cost over all records with that request_id
```

`attempt_number`, `attempt_outcome`, and `is_terminal` let any query separate *productive* spend (the terminal success) from *overhead* spend (failed and superseded attempts). Failover reliability is not free, and this schema makes its price a first-class, queryable number rather than a mystery baked into the invoice.

### 2.3 Estimated versus actual on the same record

Both `estimated_cost` and `actual_cost` are stored deliberately. The estimate is what the gateway knew *before* the call (used to admit the request against a budget, §7); the actual is what the call *turned out* to cost. Keeping both on the record makes estimation error a measurable, monitorable quantity (§3.4) rather than an invisible assumption. When they diverge systematically, that is a signal — a stale tokenizer, a pricing change not yet ingested, or a provider counting tokens differently than we modeled.

---

## 3. Token Accounting: Estimate versus Actual

The metering record has two cost columns because token accounting has two moments. Understanding the gap between them is most of the intellectual content of this document.

### 3.1 The fundamental asymmetry

An LLM request has an inherent information asymmetry about its own cost:

- **Input tokens are countable *before* the call.** The prompt exists; run it through the tokenizer and you have the input count, modulo provider-specific accounting (§3.2). This is what makes pre-call cost *estimation* — and therefore pre-call budget enforcement — possible at all.
- **Output tokens are unknowable *before* the call.** The model decides how long its answer is. You can bound it with `max_tokens`, but the actual output count is only known *after* generation completes. Pre-call, the best you have is a bound or a historical prior.

So every pre-call cost figure is an estimate whose input half can be precise and whose output half is a guess. Post-call, the provider returns actual usage, and the estimate is reconciled to truth. This is why [09-rate-limiter](09-rate-limiter.md) reserves against an *estimate* and settles against the *actual* — the two documents describe the same asymmetry from two sides.

### 3.2 Per-provider counting differences

Tokens are not a universal unit. Each provider ([06-provider-abstraction](06-provider-abstraction.md)) tokenizes and *accounts* differently, and the differences have direct cost implications:

- **Different tokenizers.** The same string is a different number of tokens under different providers' tokenizers. A prompt that is 1,000 tokens for one provider may be 1,100 for another. Since price is per-token, identical text has provider-dependent cost — a fact the router ([08-routing-engine](08-routing-engine.md)) must weigh, because the cheaper per-token provider is not automatically the cheaper *per-request* provider.
- **Different accounting rules.** Providers differ on what they charge for: system prompts, tool/function definitions, image tiles counted as token-equivalents, and — critically — whether a **prompt cache** discounts repeated prefixes. Where a provider exposes prompt-cache hits, those tokens are billed at a reduced rate and are captured in `cached_tokens` so the discount is modeled, not lost.
- **Different billing units entirely.** Some capabilities are not priced per token at all (per-image, per-second of audio, per-request). The pricing model (§4) accommodates non-token units so these do not fall through the meter.

The gateway therefore does not maintain "a tokenizer." It maintains **a tokenizer per provider**, invoked through the provider abstraction, and every estimate is computed against the tokenizer of the provider the request is *actually* routed to — not a default. Routing before estimation is the correct order **for the authoritative estimate**; estimating with the wrong tokenizer produces a wrong budget check. This is in tension with the limiter's pre-routing placement ([04 §2.3](04-system-design.md), [09 §1](09-rate-limiter.md)), which exists so that rejection is cheaper than admission. The tension is resolved by estimating twice at different precisions — a conservative pre-routing gate and an authoritative post-routing reservation — per [ADR-0016](decisions/0016-two-phase-token-estimation.md).

### 3.3 Streaming accumulates usage per chunk

For streaming responses ([10-streaming](10-streaming.md)), there is no single end-of-call usage event to wait for — tokens arrive incrementally. Cost accounting must therefore accumulate *as the stream flows*:

1. On each chunk, increment a running `output_tokens` counter for that attempt.
2. On normal completion, the provider's terminal usage message (where supplied) reconciles the running count to the authoritative figure.
3. **On cancellation** — the client disconnected, the request was superseded — finalize the record with the tokens accumulated *up to the cancellation point*. Those tokens were generated and will be billed; the record must reflect that, or cancelled-stream waste becomes invisible exactly as in Scenario D.

The running counter is what lets streaming cancellation be measured, and measurement is the precondition for the cache/router optimizations that reduce it. A streaming request that is cancelled is not a zero-cost request; it is a partial-cost request, and the metering record says so.

### 3.4 Reconciliation: estimate → actual

Every request performs a local reconciliation on completion:

```
estimated_cost  = price(model, pricing_version) · (input_tokens_est + output_tokens_bound_or_prior)
actual_cost     = price(model, pricing_version) · (input_tokens_actual + output_tokens_actual)
estimation_error = actual_cost − estimated_cost
```

`estimation_error` is not stored per record (it is derivable) but is a first-class monitored aggregate. A persistent bias — estimates consistently low, say — indicates a stale tokenizer, a drifted output-length prior, or an unmodeled accounting rule. Reconciliation against the *provider invoice* (a coarser, slower, cross-record reconciliation) is a separate mechanism described in §8; §3.4 is the fast, per-request, internal reconciliation that keeps the gateway's own numbers honest between invoices.

---

## 4. The Pricing Model

A token count is not a cost until it is multiplied by a price. The pricing model is the table of those prices, and its defining property is that **prices change over time while historical records must stay accurate forever.** This forces versioning as a first-class concept.

### 4.1 Structure

Pricing is keyed by `(provider, model, unit, effective_date)` and versioned. Input and output tokens are priced *separately* because they differ — output tokens are typically several times more expensive than input, which is the entire economic reason caching (which eliminates both) and routing (which can move output generation to a cheaper model) produce outsized savings (§6).

| provider | model | input_price (per 1M tok) | output_price (per 1M tok) | cached_input_price (per 1M tok) | unit | pricing_version | effective_from |
|---|---|---|---|---|---|---|---|
| openai | gpt-4o-2024-08-06 | $2.50 | $10.00 | $1.25 | token | 2026-06-01 | 2026-06-01 |
| openai | gpt-4o-mini | $0.15 | $0.60 | $0.075 | token | 2026-06-01 | 2026-06-01 |
| anthropic | claude-sonnet-4 | $3.00 | $15.00 | $0.30 | token | 2026-06-01 | 2026-06-01 |
| anthropic | claude-haiku-4 | $0.80 | $4.00 | $0.08 | token | 2026-06-01 | 2026-06-01 |
| google | gemini-2.5-pro | $1.25 | $10.00 | $0.31 | token | 2026-06-01 | 2026-06-01 |
| self-hosted | llama-3.3-70b | — | — | — | gpu-second | 2026-06-01 | 2026-06-01 |

*(Figures are illustrative example values for the design, not a live rate card. The live table is data, ingested and versioned, never hard-coded — see §4.4.)*

### 4.2 Versioning: why history must be immutable

When a provider changes prices on a date, every record *before* that date must continue to be priced at the old rate, and every record *after* at the new rate. If pricing were a single mutable value, re-pricing a historical record — or re-running a report over last quarter — would silently apply today's prices to yesterday's tokens, corrupting every trend and making reconciliation against past invoices impossible.

The mechanism is: each metering record stores the `pricing_version` that was in effect at `timestamp_start`. Pricing rows are append-only with `effective_from` dates; a price change is a *new row*, never an update. To price any record — now or in an audit three years later — you look up the row whose `(provider, model)` matches and whose `effective_from` is the latest date not after the record's timestamp. The record is thus **reproducible forever**: given the record and the append-only price history, its cost can be recomputed identically at any future time. This is what lets §8's invoice reconciliation actually work, and what makes the cost data defensible to finance and audit.

### 4.3 Different billing units

Not all spend is per-token. The `unit` column generalizes the model:

- **`token`** — the common case; priced via input/output split above.
- **per-request / per-image / per-second** — some capabilities (image generation, audio, embeddings on some providers) are priced per call or per media unit. These carry their own `unit` and a single price column; the token columns are null.

The cost calculator dispatches on `unit`, so a per-image request and a per-token request flow through the same record schema and the same rollups without special-casing downstream.

### 4.4 Self-hosted models: cost basis is amortized compute

Self-hosted / open-weight models ([06-provider-abstraction](06-provider-abstraction.md)) break the per-token pricing assumption entirely. There is no vendor charging per token; there is a GPU that costs money whether it serves one request or a thousand. The cost basis is **amortized compute**, and the honest way to model it is to derive a *synthetic* per-token price:

```
gpu_hourly_cost        = instance price + amortized reserved-capacity + operational overhead
effective_hourly_toks  = measured tokens/hour at the fleet's real utilization
synthetic_price/token  = gpu_hourly_cost / effective_hourly_toks
```

Two honesty requirements follow. First, the synthetic price is **utilization-dependent**: an idle GPU has an infinite per-token cost, so the denominator must be the *actual* measured throughput, and the model must state that a lightly-loaded self-hosted deployment can be more expensive per token than a hosted API despite a lower headline rate. Second, self-hosted cost has a large *fixed* component that is incurred regardless of request volume; attributing it purely per-token hides that a team using 5% of a reserved cluster is still, in a fixed-cost sense, responsible for a share of the idle capacity. The pricing model records both the synthetic per-token rate (so self-hosted records are comparable to hosted ones in the same rollups) and, separately, the fixed capacity cost (so FinOps can see the amortization assumption rather than inherit it silently). What is given up: self-hosted `actual_cost` is a *modeled* figure, not a metered one, and is only as accurate as the utilization measurement behind it. The record flags this via the `self-hosted` provider so downstream consumers never mistake a modeled cost for a billed one.

---

## 5. The Attribution Hierarchy

Metering produces per-attempt records. Attribution is the act of rolling those records up along the dimensions that answer organizational questions. This is the section that makes [Scenario C](01-problem-statement.md#5-failure-scenarios-from-the-on-call-record) answerable in near-real-time instead of never.

### 5.1 The principal hierarchy

Every record is stamped with a principal — a point in an organizational tree. Cost rolls up along it:

```
                          ┌───────────────┐
                          │      Org       │   total inference spend
                          └───────┬───────┘
                 ┌────────────────┼────────────────┐
           ┌─────┴─────┐    ┌─────┴─────┐    ┌──────┴──────┐
           │  Team A    │    │  Team B    │    │   Team C    │   who owns the spend
           └─────┬─────┘    └─────┬─────┘    └──────┬──────┘
          ┌──────┴──────┐         │           ┌─────┴─────┐
     ┌────┴────┐   ┌────┴────┐  Product   ┌───┴───┐  ┌────┴────┐  what feature spent it
     │Product 1│   │Product 2│    ...     │Prod 3 │  │ Prod 4  │
     └────┬────┘   └─────────┘            └───────┘  └─────────┘
   ┌──────┼──────┐
 ┌─┴─┐  ┌─┴─┐  ┌─┴──┐                                        which environment
 │prod│ │stg│  │dev │
 └─┬─┘  └───┘  └────┘
 ┌─┴──────────┐
 │  API key    │  ← finest grain: the individual credential that made the call
 └────────────┘
```

Reading top-down answers "where did the org's money go?"; reading bottom-up answers "who is responsible for this key's spend?". Any node's cost is the sum of its children's records — a single associative aggregation over the record table.

### 5.2 Orthogonal dimensions

The principal tree is the *primary* rollup, but two orthogonal dimensions cut across it and matter just as much:

- **By provider** (`physical_provider`): "how much are we spending with each vendor?" — the input to vendor negotiations and to reconciliation against each vendor's invoice (§8).
- **By logical model** (`logical_model`): "what does `chat-standard` cost us across all teams?" — the input to router tuning and to deciding whether a logical model's default physical binding should change.

Because every dimension lives on the record as a plain column, a rollup is a `GROUP BY`. There is no separate attribution pipeline; attribution *is* querying the metering store along whichever axis the question needs. This is deliberate — a bespoke attribution engine would be a second source of truth that could disagree with the records.

### 5.3 Why near-real-time is the point

The value of Scenario C is not that the question *can* be answered — a sufficiently heroic spreadsheet archaeology can eventually approximate it. The value is that it is answered **in near-real-time, correctly, without archaeology**, because the attribution was captured on the request rather than reconstructed from an invoice. A 5× spend spike can be traced to the team, product, environment, and key responsible within the aggregation latency of the pipeline (§10), while the spike is still happening and can still be acted on — not at the end of the month when the invoice arrives and the money is already gone.

---

## 6. Cost from Cache and Routing: Measuring Savings

Tracking spend is half the mandate. The other half is measuring what the gateway *saved*, because a platform that reduces cost but cannot prove it will be under-credited and under-funded. The gateway must be able to state, defensibly: **"$X spent, $Y saved."** Optimization is delivered elsewhere; measuring it is this document's job.

### 6.1 Savings from caching

A cache hit ([07-cache-design](07-cache-design.md)) is a request served without calling a provider — its provider cost is near-zero. But "near-zero cost" is only *savings* if you record what the call *would have* cost. So on every cache hit, the metering record captures:

- `cache_outcome` = `exact_hit` or `semantic_hit`,
- `actual_cost` ≈ 0 (the gateway's own compute/embedding cost, which is real but small),
- an `avoided_cost` figure: the cost the request *would* have incurred, computed by pricing the request's tokens against the model it *would* have hit.

```
cache_savings = Σ avoided_cost over records where cache_outcome ∈ {exact_hit, semantic_hit}
```

The distinction between exact and semantic hits is preserved because they have different confidence profiles ([07-cache-design](07-cache-design.md) owns the correctness rules), and finance may reasonably want to discount semantic-hit savings differently. Without recording cache outcome on the record, cache-hit rate — and therefore cache savings — is unmeasurable, which is precisely the omission that made a quarter of savings invisible in Scenario C.

### 6.2 Savings from routing

Cheapest-capable routing ([08-routing-engine](08-routing-engine.md)) reduces cost by serving a request on the cheapest model that can satisfy it rather than the most capable. Measuring that saving requires a **counterfactual baseline**: what would this request have cost on the default/premium model?

```
routing_savings = Σ (baseline_cost − actual_cost)
                  over records where routing_reason = cheapest_capable
```

`baseline_cost` prices the request's actual tokens against the configured baseline model. This is honest only if the baseline is defined and stable; a moving baseline makes savings unfalsifiable. The router owns *which* model is chosen and why; the metering record owns recording the choice (`routing_reason`, `physical_model`) and the counterfactual so the saving is auditable rather than asserted.

### 6.3 The unified savings statement

Combining the two, and netting out the overhead spend from failed attempts (§2.2):

```
gross_provider_spend   = Σ actual_cost (all terminal + non-terminal attempts)
cache_savings          = Σ avoided_cost   (cache hits)
routing_savings        = Σ baseline − actual   (cheapest-capable routes)
failover_overhead      = Σ actual_cost (non-terminal attempts)   ← cost of reliability
```

This lets a dashboard ([13-observability](13-observability.md)) show spend, savings, and the price paid for reliability side by side. What is given up honestly: savings figures are *counterfactual* — they depend on a defined baseline and on the assumption that the cached/routed-away request would otherwise have been made. The design records the assumptions (baseline model, pricing version) on the record so the counterfactual is reproducible, not a marketing number.

---

## 7. Budgets and the Enforcement Interplay

Cost tracking and cost *control* are adjacent but distinct, and keeping them distinct is a design principle, not an accident.

### 7.1 Observing versus enforcing

- **This document observes.** It produces the metering records and the rollups. Observation is passive: it records what was spent and attributes it. It never blocks a request.
- **[09-rate-limiter](09-rate-limiter.md) enforces.** A budget is a *ceiling* on a principal's spend over a window. Enforcement is active: it can *reject or throttle* a request that would breach the ceiling, before the request is made.

The reason to separate them: observation must be non-blocking and best-effort (§10) so it never adds latency; enforcement must be blocking and on-path so it can actually stop a request. Different latency and consistency requirements, therefore different components. Merging them would force the meter onto the critical path just to satisfy the enforcer, defeating §1's constraint.

### 7.2 The interplay: tracking feeds enforcement

They are not independent. The rate limiter cannot enforce a spend ceiling without knowing current spend — and current spend is exactly what this document produces. The data flow:

```
metering records ──(near-real-time rollup, §5)──▶ current spend per principal
                                                         │
                                                         ▼
                                          rate limiter budget check (09)
                                                         │
                                            ┌────────────┴────────────┐
                                       under ceiling              over ceiling
                                            │                          │
                                        admit request            reject / throttle
```

The rate limiter reserves against the *estimated* cost (§3.1) before the call and settles against the *actual* once the metering record lands. This is why the estimate/actual split (§2.3, §3) is not academic: the budget check happens pre-call, so it can only use the estimate, and the estimate's error (§3.4) is the reason budgets are enforced with a safety margin rather than to the last cent. [09-rate-limiter](09-rate-limiter.md) owns the reservation/settlement mechanics; this document owns providing the spend figure it reserves against.

### 7.3 Hierarchical budgets and forecasting

Because budgets attach to the same principal hierarchy as attribution (§5), they nest: an org budget bounds the sum of team budgets, which bound product budgets, which bound key budgets. A request must pass *every* ceiling on its path from key to org. The metering rollups make each level's current spend available; the enforcement of the nesting is the rate limiter's.

Forecasting is an *observation* concern and therefore lives here: given the near-real-time spend rate for a principal and the time remaining in the budget window, project end-of-window spend and flag principals trending to breach *before* they do. This is advisory — it feeds alerts and dashboards, and it can inform the rate limiter's throttling posture, but the forecast itself changes nothing. It is the difference between a fuel gauge (this document) and a governor (the rate limiter).

---

## 8. Real-Time versus Reconciled

The gateway has two sources of cost truth, and they disagree by design. Understanding why both exist, and which to trust for what, is essential.

### 8.1 The two sources

| | Near-real-time (gateway metering) | Reconciled (provider invoice) |
|---|---|---|
| **Source** | The gateway's own metering records | The provider's monthly/periodic bill |
| **Latency** | Seconds (pipeline aggregation, §10) | Days to weeks |
| **Granularity** | Per attempt, fully attributed to principal | Coarse total per API key/account |
| **Accuracy** | Estimated→actual from our tokenizer & price model | The amount actually charged — ground truth for *dollars* |
| **Attribution** | Full hierarchy (§5) | None — one number |
| **Use** | Attribution, budgets, forecasting, ops | Correctness audit; catching drift |

### 8.2 Why both matter

Neither alone is sufficient. The gateway's real-time figure is the *only* source with attribution — the invoice cannot answer "which team?" — so it is what powers Scenario C, budgets, and every rollup. But the gateway's figure is *modeled*: it depends on our tokenizers matching the provider's, our price table matching the provider's actual charges, and our capture of every billable event. The invoice is the *ground truth for total dollars* — it is what actually gets paid — but it has no attribution.

So they are used for different jobs, and reconciliation is the periodic check that they *agree in total*:

```
drift = provider_invoice_total − Σ gateway_actual_cost (same provider, same period)
```

A small drift is expected (rounding, minor accounting-rule mismatches). A large or *growing* drift is a defect signal: a stale price row (§4.2), a tokenizer that has diverged from the provider's, a billable event the gateway is not capturing, or a provider-side pricing change we have not ingested. Reconciliation localizes the drift by provider and model (using the same dimensions from §5.2), turning "the numbers are off" into "our `gpt-4o` output-token price is stale since June 1."

### 8.3 The accuracy tradeoff

This is the honest tradeoff: **the gateway's numbers are fast, attributed, and approximate; the invoice is slow, unattributed, and exact.** You cannot get fast *and* exact *and* attributed from a single source, because exactness only arrives with the provider's bill, and attribution only exists in our request-time capture. The design keeps both and reconciles between them, rather than pretending either is the sole source of truth. Which one is *the* source of truth is a genuine decision recorded in [decisions/](decisions/) (§12): the gateway's real-time metering is the source of truth for *attribution and operations*, and the invoice is the source of truth for *total dollars owed*, with reconciliation the bridge that keeps the former honest against the latter.

---

## 9. Reporting and Export

Metering data is worthless locked in a store. Three exposure surfaces make it useful, each for a different consumer:

- **Dashboards** ([13-observability](13-observability.md)). The operational view: spend and savings over time, top principals by spend, cache-hit rate and cache savings, cost-per-provider, budget burn-down and forecast (§7.3), failover overhead (§2.2). This is where an on-call engineer or a platform owner watches spend the way they watch latency. Cost is high-cardinality telemetry and shares the observability pipeline's cardinality and retention discipline.
- **Query APIs.** Programmatic access to the rollups for tooling that needs a number: a CI check that fails a deploy projected to blow a budget, a Slack bot answering "what did product X spend yesterday?", a team's own internal chargeback tooling. These are queries over the metering store along the §5 dimensions, exposed through [05-api-specification](05-api-specification.md).
- **Export to finance / FinOps systems.** Periodic, reconciled (§8) extracts pushed to the systems of record that finance actually runs on — the FinOps platform, the data warehouse, the cost-allocation tooling.

### 9.1 Export is not invoicing

This bears restating because it is the project's non-goal ([README §4](../README.md#4-non-goals)) and the boundary is easy to blur. The gateway **feeds** finance systems; it does not **be** one. It exports accurate, attributed, reconciled cost telemetry — "product X consumed $Y of inference in period Z, here is the breakdown by team/model/provider." It does **not** generate customer invoices, apply markups, handle payment, do currency settlement, or make chargebacks binding. Those are decisions and actions the finance system owns; the gateway supplies the metered facts they operate on. It is the sub-meter on the wall, not the utility's billing department — the analogy from §1, and the line the design does not cross.

---

## 10. The Data Pipeline

The hardest constraint on cost metering is the one from §1: **it must not add latency to the hot path.** The gateway is load-bearing; a synchronous metering write on the request path would tax every request with the latency of a database round-trip, and teams would eventually route around a gateway that is slow — taking the meter dark exactly where spend is highest. So the pipeline is built around emitting cost events *off* the critical path.

### 10.1 Emit asynchronously, best-effort, off-path

```
 request path (hot):
   ... ─▶ ProviderAdapter ─▶ response returned to caller ─┐
                    │                                       │  (caller is already served)
                    ▼ assemble record in-memory            │
             enqueue to local buffer ──────────────────────┘
                    │  (non-blocking; request never waits on this)
                    ▼
 metering path (off-hot):
   local buffer ─▶ async emitter ─▶ durable event log ─▶ aggregator ─▶ aggregation store
                                                                            │
                                                            rollups (§5) ◀──┘ ▶ dashboards / APIs / export (§9)
```

The record is *assembled* on-path (all its fields are known there, and only there) but *emitted* off-path: written to an in-process buffer that the request does not block on, then flushed asynchronously to a durable event log, then aggregated into the store that serves rollups. The caller is returned their response the instant it is ready; metering catches up behind them.

### 10.2 The durability-versus-latency tradeoff

This is the pipeline's central tension, stated plainly: **you must not lose cost records, and you must not block the request.** These pull against each other. The fully-durable choice — synchronously write each record to durable storage before returning — guarantees no loss but adds latency to every request, violating §1. The fully-fast choice — fire-and-forget with no buffer — adds zero latency but drops records on any crash, corrupting totals.

The design sits deliberately between them:

- **Never block the request on metering.** Latency wins at the moment of the request; a slow or failed metering write must never fail or delay a served request. Metering is best-effort *from the caller's perspective*.
- **Make loss rare and bounded, not impossible.** The in-process buffer is flushed to a durable log quickly and in batches; a crash can lose at most the un-flushed buffer (bounded by flush interval/size), not the whole stream. For deployments that cannot tolerate even bounded loss, the buffer can be backed by a local durable append (WAL-style) before acknowledgment, trading a little latency off the *metering* path — never the request path — for stronger durability.

What is given up: in exchange for never taxing the request, the cost totals are *eventually* consistent and can, under a crash, be missing a bounded tail of recent records. This is the right trade for cost telemetry — a totals figure that is seconds-stale and occasionally missing a handful of the most recent records is vastly more valuable than a perfectly complete figure that cost every request latency to produce. Where exactness is required, §8's invoice reconciliation is the backstop that catches any systematic loss.

### 10.3 The aggregation store

Raw per-attempt records are high-volume (one-plus per request, every request). The aggregation store maintains the rollups (§5) that dashboards and budget checks read, so those reads are cheap and fast rather than full scans of the raw record stream. Raw records are retained (for audit, reconciliation, and re-aggregation along new dimensions) under the retention policy shared with observability ([13-observability](13-observability.md)); the rollups are the hot, queried surface. This mirrors the observability design's split between raw high-cardinality events and pre-aggregated series, and for the same reason: the questions are asked far more often than the events occur.

---

## 11. Privacy: Attribution Metadata Is Not Prompt Content

A metering record is **attribution metadata, not conversation content.** Look back at the §2 schema: it contains identities, model names, token *counts*, costs, timestamps, outcomes. It contains **no prompt text, no completion text, no embeddings of user content.** This is a deliberate and load-bearing boundary.

The reasons:

- **Metering data has a different sensitivity class and a different lifecycle than prompt data.** Cost records must be retained long — months to years — for financial reporting, reconciliation (§8), and audit. Prompt/response content is far more sensitive and is typically retained briefly or not at all ([14-security](14-security.md)). Binding the two together would force the more permissive retention of cost data onto sensitive content, or the stricter retention of content onto cost data — either way, a mistake.
- **Metering data has a wide audience; prompt content has a narrow one.** Finance, FinOps, platform, and team leads all read cost rollups (§9). Almost none of them should be able to read the prompts behind them. Keeping the stores separate means granting access to spend does not grant access to content.
- **A token count is not a reconstruction of the prompt.** Recording that a request used 1,240 input tokens reveals its size, not its substance. This keeps the cost subsystem out of the blast radius of any prompt-privacy or data-residency concern.

The design therefore keeps metering records in a store **separate from any prompt/response logs**, correlated only by `request_id` so that an authorized investigator with the right access to *both* systems can join them, but neither system alone exposes the other's data. [14-security](14-security.md) owns the classification, access-control, and residency rules; this document's contribution is the discipline of not putting content in the cost record in the first place. The cheapest way to protect sensitive data is to never place it where it does not need to be.

---

## 12. Design Tradeoffs and Alternatives

The decisions below are the ones a reviewer should push on. Each is recorded in [decisions/](decisions/) with its full context; summarized here with what is given up.

### 12.1 Source of truth: estimated-real-time versus invoice-reconciled

- **Chosen:** the gateway's real-time metering is the source of truth for *attribution and operations*; the provider invoice is the source of truth for *total dollars*; reconciliation (§8) bridges them.
- **Alternative rejected — invoice as sole source of truth:** simpler and exact on dollars, but it has *no attribution* and arrives *weeks late*, which fails the entire mandate (Scenario C stays unanswerable). Rejected because the primary job is attribution, and only request-time capture can do it.
- **Alternative rejected — real-time as sole source of truth:** fast and attributed, but *modeled*, so it drifts from what is actually billed with no mechanism to catch the drift. Rejected because unaudited modeled costs eventually lie.
- **Given up:** the complexity of maintaining two figures and reconciling them, in exchange for being both fast/attributed and eventually-exact.

### 12.2 Synchronous versus asynchronous metering

- **Chosen:** asynchronous, best-effort emission off the hot path (§10).
- **Alternative rejected — synchronous durable write:** guarantees zero record loss but taxes every request with a storage round-trip, violating the non-negotiable latency constraint (§1) and inviting teams to route around the gateway.
- **Given up:** strict, immediate durability. Cost totals are eventually consistent and can lose a bounded tail on a crash; §8 reconciliation is the backstop, and the buffer can be WAL-backed where a deployment needs stronger durability at the cost of metering-path (not request-path) latency.

### 12.3 Per-request granularity versus sampling/aggregate-only

- **Chosen:** meter *every* request (indeed every attempt), at full granularity.
- **Alternative rejected — sample the metering:** cheaper to store and process, but a sampled cost total is a *wrong* cost total — you cannot sum a sample into an accurate invoice-reconcilable figure, and attribution of a sampled record is meaningless at the tail (the one expensive runaway you most need to catch is exactly the one sampling drops).
- **Given up:** storage and pipeline cost. Full-granularity metering is genuinely more expensive to run than sampled telemetry — this is the price of a meter you can trust, and it is the right price to pay for a COGS-scale cost. The aggregation store (§10.3) and shared observability retention keep that cost bounded.

### 12.4 Estimate-then-reconcile versus actual-only

- **Chosen:** store both estimate and actual (§2.3), reconcile per request.
- **Alternative rejected — record actual only:** simpler record, but then pre-call budget enforcement (§7) has nothing to check against, and estimation error (§3.4) becomes unmeasurable — you lose the ability to detect a drifted tokenizer or stale price before the invoice does.
- **Given up:** a slightly heavier record and the reconciliation step, in exchange for enforceable budgets and self-monitoring accuracy.

---

## 13. Summary

Inference cost is a large, variable, COGS-like expense spent through an interface that ships without a meter. The gateway installs that meter *on the request path*, because attribution — the whole point — requires capturing caller identity at the moment of the request and can never be reconstructed from a provider invoice after the fact (Scenario C). Every request (every *attempt*) produces an immutable metering record carrying principal, logical and physical model, token counts, versioned pricing, estimated and actual cost, cache and routing outcomes, and failover overhead. Those records roll up along a principal hierarchy — key → product → team → environment → org — and across provider and logical-model dimensions, making spend attributable in near-real-time. The same records measure *savings* from caching and cheapest-capable routing, so the gateway can defensibly state "$X spent, $Y saved." Cost tracking *observes*; it feeds the rate limiter, which *enforces* budgets, and it reconciles its fast, attributed, modeled figures against the slow, unattributed, exact provider invoice to stay honest. It does all of this *off* the hot path — best-effort, asynchronous, durable-enough — because a meter that adds latency is a meter teams route around. And it does it with attribution metadata only, never prompt content, kept in a store separate from sensitive logs. What the gateway is not, and must never become, is a billing system: it produces the accurate, attributable telemetry that finance and FinOps systems run on. It is the sub-meter, not the bill.

---

*Next: [16-roadmap](16-roadmap.md) sequences the delivery of these capabilities, and [09-rate-limiter](09-rate-limiter.md) specifies the budget enforcement that consumes this document's spend figures. The source-of-truth and sync-versus-async metering decisions are recorded in [decisions/](decisions/). See also [13-observability](13-observability.md) for the shared telemetry pipeline and [14-security](14-security.md) for the classification of metering versus prompt data.*
