# Operator Guide

How to deploy, configure, and run the gateway, and what to do when it misbehaves.

This document describes **what the code does today**, not what the design set
specifies. Where the two differ, the difference is stated here rather than
smoothed over — an operator acting on an aspirational runbook at 3am is worse off
than one with no runbook at all. Design rationale lives in
[`docs/01`–`docs/16`](.); decisions live in [`decisions/`](decisions/);
vocabulary lives in [glossary.md](glossary.md).

## Contents

1. [Running the binary](#1-running-the-binary)
2. [CLI flags](#2-cli-flags)
3. [Configuration reference](#3-configuration-reference)
4. [Health and readiness](#4-health-and-readiness)
5. [Hot reload: what it covers and what it does not](#5-hot-reload-what-it-covers-and-what-it-does-not)
6. [What the gateway emits](#6-what-the-gateway-emits)
7. [Runbooks](#7-runbooks)

---

## 1. Running the binary

The gateway is a single static binary. `deploy/Dockerfile` builds it
`CGO_ENABLED=0` into a `scratch` image running as uid `65532`, with only the
CA bundle alongside it. There is no shell, no package manager, and no libc in the
runtime image — which also means **no in-container healthcheck is possible**;
`deploy/docker-compose.yaml` disables the gateway's healthcheck for exactly this
reason and relies on external probing.

```bash
make build                 # bin/gateway and bin/mockprovider
make run                   # go run ./cmd/gateway -config config/gateway.yaml
make up                    # docker-compose: gateway, mock provider, redis, qdrant, otel
```

`make up` brings up the full local environment. `redis` backs the exact cache and
limiter counters, `qdrant` backs the semantic index, and `otel` is an
OpenTelemetry collector on `4317`/`4318`. The compose file sets
`OTEL_EXPORTER_OTLP_ENDPOINT=http://otel:4317` on the gateway container, which is
why the shipped config sets no `otlp_endpoint`.

The gateway listens on `server.addr` (default `:8080`) and serves four routes,
all registered in `ingress.Server.Handler()`:

| Method | Path | Auth | Purpose |
|---|---|---|---|
| `GET` | `/health` | none | liveness |
| `GET` | `/health/ready` | none | readiness |
| `GET` | `/v1/models` | Bearer | logical-model discovery |
| `POST` | `/v1/chat/completions` | Bearer | completions, unary and streaming |

There is nothing else. The operational endpoints are deliberately
unauthenticated — a readiness probe that needs a credential is a readiness probe
that fails for the wrong reason — and they expose no tenant data.

### Startup ordering and fail-fast

`run()` in [`cmd/gateway/main.go`](../cmd/gateway/main.go) does the following, in
order, and any error aborts the process:

1. Construct the degradation ladder and health view.
2. Build the config reloader over a file source and **`Prime`** it.
3. Build the provider registry. **Startup fails** if a configured provider has
   neither a resolvable credential (`api_key_env`) nor a `base_url` override, or
   if `providers` is empty, or if a provider has an unknown `type`.
4. Build the static auth store, start telemetry, build the caches, the limiter,
   the breaker/executor, and the router.
5. Bind the listener and begin serving.

Fail-fast on a missing provider credential is intentional: the alternative is an
opaque upstream 401 on every request, surfaced at a moment when nobody is looking
at boot logs. Likewise, `config.Validate` rejects a logical model whose candidate
references an unconfigured provider, so `no_viable_route` at 3am becomes a config
load failure now.

### Shutdown

`SIGINT`/`SIGTERM` sets the draining flag (so `/health/ready` starts returning
503 and the load balancer stops sending new work), then calls
`http.Server.Shutdown` with `server.shutdown_grace` (default 30s), then flushes
telemetry. In-flight streams are given the grace window to finish. A telemetry
flush failure is logged (`telemetry did not flush cleanly`) and never fails
shutdown.

Note there is **no `WriteTimeout`** on the HTTP server, deliberately: a fixed
wall-clock write bound would cap a legitimate long generation regardless of
activity. Stream liveness is enforced by the three purpose-built stream timeouts
instead. `ReadHeaderTimeout` is 10s and `IdleTimeout` 120s; both are hardcoded.

---

## 2. CLI flags

The binary takes exactly three flags. All are defined in
[`cmd/gateway/main.go`](../cmd/gateway/main.go).

| Flag | Default | Meaning |
|---|---|---|
| `-config` | `config/gateway.yaml` | Path to the configuration file. |
| `-reload-interval` | `15s` | How often to re-read the configuration source. |
| `-lkg-path` | `""` (disabled) | Where to persist the last-known-good configuration. |

The reload cadence and the LKG path are flags rather than config fields on
purpose. A hot-reloadable `interval: 100h` would disable the very mechanism that
would fix it, and an LKG path read from the config it protects is circular.

**`-lkg-path` defaults to off, and that is a production gap.** With no LKG file,
an instance that restarts while the config source is unreachable has nothing to
fall back on and will fail to start. Set it to a path on a volume that survives a
container restart.

There is no flag or config key for the source fetch timeout; it is fixed at 5s
(clamped down to `-reload-interval` when that is smaller).

---

## 3. Configuration reference

The schema lives in [`internal/config/config.go`](../internal/config/config.go),
which composes policy types owned by the packages that give them meaning:
`limiter.Policy`, `reliability.Config`, `routing.Policies`, `classify.Policy`,
and `semantic.Config`. Every key below was verified against those types.

Configuration is layered over `config.Defaults()`, so an omitted key takes the
default rather than the Go zero value. `config.Validate()` runs on every load and
on every reload.

### `version` (int64, default `1`)

The monotonic snapshot version. It is stamped onto telemetry and onto every
`policy_version` log field, and it is what makes "was this decided under stale
policy?" answerable.

**A reload requires this to strictly increase.** An equal version is refused with
`refused non-monotonic configuration version; keeping previous snapshot`. Bumping
it is not optional bookkeeping — it is the reload's admission gate.

### `server`

| Key | Type | Default | Notes |
|---|---|---|---|
| `addr` | string | `:8080` | Listen address. |
| `max_request_bytes` | int64 | `4194304` (4 MiB) | Bounds the inbound body; over-limit is `invalid_request`. |
| `request_timeout` | duration | `60s` | The **absolute** deadline for a unary request, covering every attempt (ADR-0012). |
| `shutdown_grace` | duration | `30s` | Drain window. |
| `stream_timeouts.time_to_first_token` | duration | `30s` | Provider never starts. |
| `stream_timeouts.inter_token_idle` | duration | `30s` | Provider stalls mid-generation. |
| `stream_timeouts.total_duration` | duration | `10m` | Also the absolute deadline for a **streaming** request. |

The three stream timeouts are separate because they detect three different
failures. `total_duration` doubles as the streaming request's context timeout,
so raising it raises the ceiling on a single stream's whole lifetime.

### `providers.<name>`

| Key | Type | Notes |
|---|---|---|
| `type` | string | Selects the adapter. Must be one of `anthropic`, `openai`, `gemini`. Anything else fails startup. |
| `base_url` | string | API **root** override. Each adapter appends its own pinned version path, so one mock base URL serves all three. |
| `api_key_env` | string | Name of the environment variable holding the credential. |

The credential itself is never in config (ADR-0009): config is version-controlled
and widely readable, and a credential in it is a credential leaked. Only the
indirection lives here. Startup fails if `api_key_env` resolves to empty **and**
`base_url` is unset.

The map key (`<name>`) is what `models[].candidates[].provider` and routing
policy reference. It is matched against the adapter's own `Name()` at registry
build time, so in practice the map key and `type` should agree.

### `models.<logical-id>`

| Key | Type | Notes |
|---|---|---|
| `description` | string | Surfaced in `GET /v1/models`. |
| `candidates` | list | Ordered failover list. Each entry sets `provider`, `model`, and optionally `region`. |
| `status` | string | Surfaced as-is; empty renders as `active`. |
| `sunset_date` | string | Surfaced as-is. RFC 3339 date by convention; not validated. |

`Validate` rejects a model with no candidates, a candidate missing `provider` or
`model`, and a candidate naming a provider that is not configured. At least one
logical model must exist or the config is invalid.

`GET /v1/models` advertises the **intersection** of a logical model's candidates'
capabilities, and the **minimum** of their context and output limits.

### `auth.keys[]`

| Key | Type | Notes |
|---|---|---|
| `key_id` | string | Safe to log; identifies the credential without being it. |
| `key_hash` | string | Hex SHA-256 of the bearer token. **Required.** |
| `team`, `product`, `environment` | string | **All three required.** They are the cost-attribution and limit-scoping key. |
| `scopes` | list | Authorization grants. `provider:<name>` and `residency:<tag>` are read by the router; `require_scope` on a routing policy checks membership. |
| `policy_ref` | string | Selects a `routing.bundles` entry for this principal. |

`StaticStore` is explicitly local-development machinery: it has no rotation and
no revocation propagation. There is no other `auth.Store` implementation in the
tree, so **key rotation today means a config reload that the auth store does not
observe — i.e. a restart.** See §5.

### `cache`

| Key | Type | Default | Notes |
|---|---|---|---|
| `enabled` | bool | `true` | Kill switch. `false` makes the cache a pass-through. |
| `semantics_version` | string | `"1"` | Participates in every key; bumping invalidates the whole exact cache globally. |
| `default_ttl` | duration | `1h` | |
| `max_ttl` | duration | `24h` | A **ceiling**, not a default. A per-request `ttl_seconds` may only shorten. |
| `max_entry_bytes` | int | `1048576` | |
| `lookup_timeout` | duration | `50ms` | Exceeding it is a **miss**, never an error. |
| `write_timeout` | duration | `2s` | Write-behind bound. |
| `read_only_tools` | list | empty | Tools an operator certifies side-effect free. A request declaring any other tool is not cacheable. |
| `keyed_metadata_fields` | list | empty | Promotes metadata fields into the key. Partitions the cache. |
| `key_include_user` | bool | `false` | Promotes `user` into the key. Can drive hit rate to zero. |
| `redis.addrs` | list | empty | **Empty means an in-process store**, which is per-instance. Correct locally, wrong for a fleet. |
| `redis.password_env` | string | | Env var name; the password is never in config. |
| `redis.db` | int | `0` | |

The limiter shares `cache.redis.*` when it is set — there is no separate limiter
Redis block. Both are the "Redis-class store for hot shared state" of ADR-0005.

### `cache.semantic`

Off by default. Turning it on requires three things simultaneously, and
`Validate` enforces all of them.

| Key | Type | Default | Notes |
|---|---|---|---|
| `enabled` | bool | `false` | |
| `safe_classes` | list | empty | **Required when enabled.** Workload classes eligible for semantic matching. Every entry must be assigned by some `classification` rule, or the config is rejected. |
| `similarity_threshold` | float | `0.99` | τ. May not go below the platform floor `0.90`. |
| `false_positive_budget` | float | `0.001` | **Required**, must be in `(0,1)`. |
| `calibration_ref` | string | empty | **Required when enabled.** The eval run that chose τ. |
| `measured_false_positive_rate` | float | `0` | What calibration observed. |
| `measured_negatives` | int | `0` | Over how many labelled non-equivalent pairs. |
| `verification` | string | `rules` | One of `off`, `rules`, `rules+model`. |
| `max_user_turns` | int | `1` | |
| `max_intent_runes` | int | `2000` | |
| `allow_tool_requests` | bool | `false` | Stricter than the exact tier. |
| `semantics_version` | string | `"1"` | This tier's own invalidation lever, separate from the exact tier's. |
| `embedder.kind` | string | `http` | `http` or `fake`. `fake` is for local dev and tests. |
| `embedder.endpoint` | string | | **Required** for `http`. |
| `embedder.model` | string | | |
| `embedder.identity` | string | | Overrides the partition-material identity. Set it when a model's weights can change behind a stable name. |
| `embedder.dimensions` | int | | **Required**, must match the index. |
| `embedder.timeout` | duration | `150ms` | Exceeding it is a miss. |
| `embedder.api_key_env` | string | | |
| `index.kind` | string | `qdrant` | `qdrant` or `memory`. `memory` cannot be purged fleet-wide, so it is local-dev only. |
| `index.url` | string | | **Required** for `qdrant`. |
| `index.collection` | string | `llmgw_semantic` | |
| `index.collection_per_scope` | bool | `false` | Physical isolation boundary under the mandatory in-search partition filter. |
| `index.timeout` | duration | `50ms` | |
| `index.api_key_env` | string | | |
| `verifier.endpoint` | string | | **Required** when `verification: rules+model`. |
| `verifier.model` | string | | Should be the cheapest model that can answer a yes/no question. |
| `verifier.timeout` | duration | | |
| `verifier.api_key_env` | string | | |
| `shadow.rate` | float | `0.01` | Sampled fraction of semantic hits. **Zero leaves the production false-positive rate unmeasured**, and the tier logs a warning saying so. |
| `shadow.budget` | float | falls back to `false_positive_budget` | |
| `shadow.min_samples` | int | `200` | |
| `shadow.tolerance` | float | `0.5` | |
| `shadow.disable_on_breach` | bool | absent means **true** | |
| `shadow.disable_on_breach_set` | bool | `false` | Must be `true` for an explicit `disable_on_breach: false` to take effect. This is deliberate: the safe default is true, and a bool's zero value is false. |
| `shadow.max_concurrent` | int | `4` | |

The embedder identity is the one field that is not swappable at all: changing it
changes the index partition, so it is a migration, not a config edit.

### `classification.rules[]`

Ordered; **first match wins**. Inputs are the principal and the logical model
only — never the request body.

| Key | Type | Notes |
|---|---|---|
| `class` | string | The workload class. Checked against `cache.semantic.safe_classes` and against `limiter.limits[].class`. Leading/trailing whitespace is rejected. |
| `match.teams` / `.products` / `.environments` / `.models` | list | Every populated dimension must match. Empty or `["*"]` matches anything. `models` matches the **logical** id. |
| `requires_freshness` | bool | Refused by both cache tiers. |
| `non_persistable` | bool | Not merely "do not serve" — do not **store**. |
| `high_stakes` | bool | Gates the **semantic** tier only. |
| `max_staleness_seconds` | int | Refuses a hit older than this. Zero means the entry's own TTL is the only bound. Negative is rejected. |

`Validate` rejects a catch-all rule (all dimensions empty or `*`) that is not
last, because it would silently shadow every rule after it.

### `limiter`

An empty `limiter` block means **no limits are enforced** — `buildLimiter`
returns nil when both `limits` and `capacity` are empty, and `LimiterStage`
treats nil as a pass-through. Correct for a single-tenant local run; wrong for
anything multi-tenant.

Top-level keys:

| Key | Type | Default | Notes |
|---|---|---|---|
| `limits` | list | empty | The sparse policy matrix. |
| `capacity` | list | empty | Capacity partitions; expanded into ordinary limits at compile time. |
| `estimate.default_max_output_tokens` | int | `4096` | Worst-case reserve when the caller declared no `max_tokens`. |
| `estimate.typical_output_tokens` | int | `512` | Tight reserve for soft limits. |
| `estimate.bytes_per_token` | int | `4` | Body-size → input-token divisor for the pre-routing gate. |
| `reservation.ttl` | duration | `5m` | How long a reservation may go unsettled before the sweep refunds it. |
| `reservation.sweep_batch` | int | `128` | |
| `degraded.expected_instances` | int | | Fleet size assumed when the shared store is unavailable — expected, not observed, because discovering it needs the coordination that just failed. |
| `degraded.tighten_after` | duration | | How long a store outage runs before the local cap tightens. |
| `degraded.tighten_factor` | int | | Divides the local cap after `tighten_after`. |
| `degraded.fail_closed_after` | duration | | The final rung: past this, even fail-open limits reject. Zero disables it. |
| `degraded.gauge_window` | duration | | Window for the degraded concurrency approximation. |
| `currency` | string | `USD` | A **label** on `MicroCents` figures, never a conversion. The limiter does no FX. |
| `provider_account` | string | | Default account whose vendor quota this gateway protects. |

Each `limits[]` entry:

| Key | Type | Notes |
|---|---|---|
| `subject.type` | enum | `global`, `provider-account`, `environment`, `product`, `team`, `api-key`. |
| `subject.id` | string | **Required.** `"*"` makes the limit a per-subject **template**, not a shared meter. |
| `dimension` | enum | `requests`, `tokens`, `cost`, `concurrency`, `provider_quota`. |
| `window.interval` | duration | Rate window. Required unless `period` is set or the dimension is `concurrency`. |
| `window.period` | enum | `daily` or `monthly`. Selects calendar-aligned fixed-window accounting; `interval` is then ignored. |
| `window.rollover` | bool | Carries unused allowance forward. Default false. |
| `window.tz` | string | Timezone for the calendar boundary. Empty means UTC. Validated at load. |
| `allowance` | int64 | **Must be positive.** Units are the dimension's: requests, tokens, MicroCents, or slots. |
| `burst` | int64 | Token-bucket capacity. Zero means `burst = allowance`. Ignored for calendar windows. |
| `enforcement` | enum | `hard` or `soft`. |
| `on_exceed` | enum | `reject` (default), `degrade`, `queue`. |
| `degrade_tier` | string | **Required** when `on_exceed: degrade`. |
| `fail_posture` | enum | `open` or `closed`. Empty derives it from ADR-0013's rule. |
| `reserve` | enum | `worst-case` or `typical`. Empty derives from `enforcement`. |
| `soft_at_bp` | int | Warn threshold in basis points of allowance, `[0, 10000]`. Zero disables the near-limit signal. |
| `class` | string | Scopes the limit to one workload class. A **matcher** only. |
| `tag` | string | Distinguishes limits sharing a cell. Derived from `class` when unset. |
| `group` | string | Makes members **alternatives**, tried in order, rather than conjuncts. |
| `floor` | int64 | Headroom this limit's holder may not consume. Must be in `[0, allowance)`. |

A `concurrency` limit is a gauge and **must not set a window** — the config is
rejected if it does, because accepting one would imply refill semantics the store
does not apply.

Each `capacity[]` entry sets `subject`, `dimension`, `window`, `total`,
`enforcement`, `on_exceed`, `fail_posture`, and `shares[]`, where each share sets
`class`, `reserved_bp`, `priority`, `pool_floor_bp`, and `on_exceed`.

### `reliability`

| Key | Type | Default | Notes |
|---|---|---|---|
| `default_tier` | string | `interactive` | Used when a request selects no tier. |
| `tiers.<name>.retry.max_attempts` | int | 2 (interactive) / 3 (batch) | Per-target retries. |
| `tiers.<name>.retry.base_backoff` | duration | `100ms` / `500ms` | |
| `tiers.<name>.retry.max_backoff` | duration | `2s` / `15s` | |
| `tiers.<name>.retry.backoff_multiplier` | int | `2` | |
| `tiers.<name>.budget.max_attempts` | int | `3` / `5` | **Total** attempts across the whole plan. This caps one request's cost multiplier regardless of candidate-list length. |
| `tiers.<name>.budget.per_attempt` | duration | `30s` / `120s` | |
| `tiers.<name>.budget.min_viable` | duration | `250ms` / `1s` | Below this remaining budget, do not start another attempt. |
| `tiers.<name>.budget.request_timeout` | duration | `60s` / `10m` | |
| `tiers.<name>.budget.late_timeout_percent` | int | `80` / `90` | |
| `tiers.<name>.first_token_timeout` | duration | `15s` / `60s` | The only stream timeout whose expiry can still trigger failover rather than termination. |
| `breaker.trip_threshold_percent` | int | `50` | |
| `breaker.volume_threshold` | int | `20` | |
| `breaker.consecutive_threshold` | int | `5` | |
| `breaker.window` | duration | `30s` | |
| `breaker.window_slots` | int | `6` | |
| `breaker.reset_timeout` | duration | `10s` | |
| `breaker.reset_timeout_max` | duration | `5m` | |
| `breaker.reset_backoff_factor` | int | `2` | |
| `breaker.success_threshold` | int | `3` | |
| `breaker.trial_max_concurrent` | int | `3` | Half-open probe permits. |
| `breaker.latency_trip_threshold` | duration | `0` (**off**) | Catches the degraded-but-not-erroring provider that error rate misses. Opt in per target class. |
| `breaker.latency_quantile` | int | `95` | |
| `breaker.ramp_schedule` | list of int | `[10, 25, 50, 100]` | Recovery traffic percentages. |
| `breaker.ramp_step` | duration | `5s` | |
| `breaker_targets.<key>` | map | | Per-target overrides keyed `"provider:model"` or `"provider:model@region"`. |
| `shared.enabled` | bool | `false` | Fleet-wide health signal and probe token. |
| `shared.publish_interval` | duration | `1s` | |
| `shared.timeout` | duration | `250ms` | |
| `shared.probe_token_ttl` | duration | `10s` | |
| `shared.instance_id` | string | | |
| `shared.window` / `.window_slots` / `.volume_threshold` / `.trip_threshold_percent` / `.slow_trip_percent` / `.cooldown` / `.key_ttl` | | `30s` / `6` / `50` / `50` / — / `10s` / — | |
| `shed.max_in_flight` | int | `0` (unbounded) | |
| `shed.secondary_percent` | int | `50` | |
| `shed.retry_after` | duration | `1s` | |
| `idempotency.retention` | duration | `24h` | |
| `idempotency.max_key_length` | int | `255` | |

The `reliability.tiers` names (`interactive`, `batch`) are a **different**
vocabulary from `classification` workload classes, despite the overlapping words.
See [glossary.md](glossary.md#workload-class).

### `routing`

An empty `routing` block leaves the router unconfigured and `RoutingStage` falls
back to a capability-only walk over each logical model's candidate list. The
routing policy is **additive**: a deployment that has not written one keeps the
behavior it had.

| Key | Type | Default | Notes |
|---|---|---|---|
| `version` | int | `0` | The routing document's own revision, distinct from the snapshot `version`. |
| `default.strategy` | string | `configured-order` | The global floor. |
| `default.fallback.max_candidates` | int | `3` | |
| `default.fallback.on_exhaustion` | string | `error` | Or `serve-degraded-alias`. |
| `default.fallback.degraded_alias` | string | | **Required** when `on_exhaustion: serve-degraded-alias`. |
| `logical_models.<alias>` | map | | Per-alias policy, below. |
| `bundles.<ref>.description` | string | | |
| `bundles.<ref>.logical_models` | map | | Overlay selected by the principal's `policy_ref`. |
| `cost.default_output_tokens` | int | `512` | Output estimate when the caller set no `max_tokens`. |
| `cost.tie_tolerance_percent` | int | `5` | Costs within this band rank as equal. |
| `freshness.health` | duration | `15s` | Also drives the background health-refresh ticker, which runs at **half** this value. |
| `freshness.latency` | duration | `5m` | |
| `freshness.budget` | duration | `30s` | |
| `freshness.price` | duration | `48h` | |

Each `logical_models.<alias>`:

| Key | Type | Notes |
|---|---|---|
| `id` | string | Names the policy in telemetry. Defaults to the alias. |
| `strategy` | enum | `cheapest-capable`, `lowest-latency`, `availability-weighted`, `capability-first`, `data-residency-constrained`, `weighted`, `canary`, `pinned`, `configured-order`. An unregistered name fails config load. |
| `constraints.required_capabilities` | list | Hard gate. A policy no candidate can satisfy fails at load, not at 3am. |
| `constraints.min_context_tokens` | int | Hard gate. |
| `constraints.residency` | string | Hard gate. Empty or `any` means unconstrained. If set, at least one candidate must declare the tag or load fails. |
| `constraints.max_latency_ms` | int | Excludes candidates whose observed p95 exceeds it. A candidate with **no** reading is kept. |
| `constraints.require_scope` | string | The principal must hold this scope or the request is `permission_denied`. |
| `candidates[].provider` / `.model` / `.region` | string | Both provider and model are required. Every candidate must be declared by a registered adapter. |
| `candidates[].weight` | int | For `weighted`. Explicit `0` means "receives no traffic". Negative fails load; all-zero weights fail load. |
| `candidates[].tier` | int | Operator-asserted preference order for `capability-first`, lower first. A **configured assertion**, not measured quality. |
| `candidates[].residency` | list | Residency tags this deployment satisfies. |
| `shadow[]` | list | `provider`, `model`, `region`, `sample_rate` in `[0,1]`. Responses are discarded. |
| `fallback.*` | | As `default.fallback`. Clamped down to the candidate count. |
| `sticky.enabled` | bool | |
| `sticky.key` | string | The request **metadata** field carrying the stability key, e.g. `conversation_id`. |
| `sticky.recovering_damping_percent` | int | Damps a just-recovered target's stickiness score so a closing circuit does not instantly reclaim every sticky key. |
| `pin` | object | Forces one target to position 1. Must be in the candidate pool or load fails. It still passes every filter — a pin is a preference, not a licence to violate a correctness gate. |

### `telemetry`

| Key | Type | Default | Notes |
|---|---|---|---|
| `log_level` | string | `info` | `debug`, `warn`, `error` are recognized; **anything else, including `info`, falls through to info.** |
| `log_prompts` | bool | `false` | See the note below. |
| `enabled` | bool | `false` | Master switch for OTel traces and metrics. Structured logging is unconditional and does not depend on this. |
| `environment` | string | | Becomes the `deployment.environment.name` resource attribute. |
| `otlp_endpoint` | string | | Empty lets the SDK read `OTEL_EXPORTER_OTLP_ENDPOINT`. |
| `otlp_insecure` | bool | `false` | Fine for a sidecar; never across a trust boundary. |
| `trace_sample_ratio` | float | `0.05` | Head-based ratio. Clamped to `(0, 1]`. |
| `metric_interval` | duration | `10s` | |
| `export_timeout` | duration | `5s` | |
| `batch_timeout` | duration | `5s` | |
| `max_queue_size` | int | `2048` | Bounded queue is what makes a dead collector cost dropped spans instead of blocked requests. |
| `max_export_batch_size` | int | `512` | See the note below. |
| `cardinality_limit` | int | `2000` | SDK-enforced ceiling on distinct metric attribute sets. |

Two keys in this block do nothing today:

- **`log_prompts` gates nothing.** No code path logs prompt or completion
  content, so the flag has no reader. That is the safe direction to be wrong in,
  but do not treat setting it to `true` as enabling anything.
- **`max_export_batch_size` is parsed and then dropped.** `cmd/gateway/main.go`
  does not pass it into `obs.Start`, so the SDK always uses the package default
  of 512 regardless of what you write.

---

## 4. Health and readiness

Two endpoints, and the difference between them is load-bearing.

### `GET /health` — liveness

Always returns `200` with `{"status":"ok","version":"<build version>"}`. It
performs **no dependency checks at all**, by design: a liveness probe that fails
when Redis is down gets the process killed for a fault it could have degraded
through.

Use it as a Kubernetes `livenessProbe`. Never use it as a readiness probe.

### `GET /health/ready` — readiness

Returns `canonical.HealthResponse`: `status`, `version`, `checks` (a
string→string map), and `degradations`.

`status` is one of `ok`, `degraded`, `unavailable`. The HTTP status is `200` for
`ok` **and for `degraded`**, and `503` only for `unavailable`.

**Degraded is still ready, and inverting that inverts the whole degradation
ladder.** A handler that returned 503 whenever the status was not `ok` would turn
every cache blip — a fail-open rung whose entire purpose is to keep serving —
into an instance pulled from the load balancer, and the ladder would amplify the
faults it exists to absorb.

Three things return 503:

1. **A blocked ladder rung.** Today exactly one condition reaches this: a cold
   start with no configuration at all.
2. **A missing prerequisite.** `checks["config"] = "no logical models configured"`
   or `checks["providers"] = "no provider adapters registered"`.
3. **Draining.** `checks["lifecycle"] = "draining"` after `SIGTERM`.

On the healthy path, `checks` carries `config: ok`, `providers: ok`, and
`policy_version: <version>` — the last is the fastest way to confirm a reload
actually landed on a given instance.

`degradations` carries the ladder rungs currently not healthy, each with `stage`,
`kind`, and a `reason` of the form
`posture=<posture> <section> [class=<class>] [detail]`, e.g.
`posture=last_known_good 04 §9.2 unreachable stale_for=40s`.

### What readiness actually observes today

This matters more than the above, and is the single most important caveat in this
guide.

**Only one subsystem writes into the health view: the config reloader.** Nothing
else in the shipped binary calls `MarkDegraded` / `MarkBlocked`. The nine ladder
rungs exist and are reported, but eight of them are permanently `healthy`
regardless of what is happening:

| Rung | Reported by `/health/ready`? |
|---|---|
| cache, vector_index | **No** — always `ok` even with Redis down |
| config_store | **Yes** |
| telemetry, metering | **No** |
| limiter_store (rate and budget) | **No** — the limiter keeps its own separate outage tracker (`limiter.Guard`) that is never bridged into the health view |
| secrets | **No** — no secret manager is wired at all |
| provider | **No** |

So: a `degraded` readiness response today means "the config source is
unreachable or was at startup", and nothing else. Diagnose every other
degradation from **per-request** `gateway.degradations` and from logs, not from
readiness. See §7.

---

## 5. Hot reload: what it covers and what it does not

The reloader polls `-config` every `-reload-interval`, detects change by SHA-256
of the file bytes (not mtime or size), validates, and atomically swaps a
`config.Snapshot` pointer.

Polling rather than `fsnotify` is deliberate: a Kubernetes ConfigMap update swaps
the `..data` symlink and never fires an inode watch, and `max_user_watches`
exhaustion presents as a watch that silently never fires.

### What a reload can end in

| Outcome | Health effect | Log |
|---|---|---|
| `applied` | recovers the config rung | `configuration reloaded` (info) with `from_version`/`to_version` |
| `unchanged` | recovers the config rung | none |
| `unreachable` | **degrades** the config rung | `config source unreachable; serving last-known-good` (warn) with `stale_for` |
| `invalid` | rung untouched — stays healthy | `rejected invalid configuration; keeping previous snapshot` (error) |
| `regressed` | rung untouched | `refused non-monotonic configuration version; keeping previous snapshot` (warn) |

The `invalid` case deliberately does **not** degrade health. An operator typo is
not a staleness condition — waiting does not fix it, and the previous snapshot is
still correct — so it alarms via an error log rather than by pulling the instance
out of rotation. That is defensible, but it means **a broken config edit is
invisible to your load balancer and to `/health/ready`.** Alert on the log line.

The file source deliberately does **not** record the digest of bytes that failed
to parse, so a broken config is re-reported every interval rather than going
quiet after one alarm.

### What is actually reloaded

This is the part that most often surprises people. `cmd/gateway/main.go`
dereferences the snapshot **once** at startup (`cfg := *snap.Load()`) and builds
every subsystem from that value. The live snapshot pointer is handed to exactly
one consumer — `ingress.Server` — which forwards it to three pipeline stages.

**Takes effect on reload, with no restart:**

| Key | Where it is read |
|---|---|
| `version` | stamped on every request and on `/health/ready` `checks.policy_version` |
| `classification.*` | `ClassifyStage`, fully live |
| `server.max_request_bytes` | per request |
| `server.request_timeout` | per request |
| `models.*` | live for the **capability-only** routing path, and live as the cache-key model fingerprint |

**Requires a restart** — the config swaps, the log says `configuration reloaded`,
and nothing changes:

`providers.*` · `auth.keys.*` · all of `cache.*` including `cache.semantic.*`
and `cache.redis.*` · all of `limiter.*` · all of `reliability.*` including
`breaker_targets` · all of `routing.*` · all of `telemetry.*` including
`log_level` · `server.addr` · `server.shutdown_grace` ·
`server.stream_timeouts.*`.

Two hot-swap seams exist and are currently unreachable: `limiter.SetPolicy` and
`routing.Router.Store` are both implemented and documented as the ADR-0014 /
ADR-0008 reload path, but `main.go` registers no post-reload callback and the
reloader exposes no subscription hook. This is wiring, not design, but until it
is wired the table above is the operational truth.

Three consequences worth internalizing:

1. **`models:` edits are a trap once a `routing:` block exists.** With a router
   configured, `cfg.Models` seeds the router's pools once, at startup. After a
   reload the live `models` is read only by the cache-key fingerprint. Editing a
   candidate list therefore **invalidates the cache immediately and changes no
   routing decision** — the worst of both.
2. **Every applied reload flushes the entire exact cache.** The model-version
   fingerprint hashes `cfg.Version` first, and monotonicity requires bumping
   `version`, so a one-line `classification:` edit invalidates every exact-tier
   entry. Expect a hit-rate trough and a spend spike after every config change.
3. **`configuration reloaded` does not mean "took effect".** Nothing in the
   logs, the stats, or the readiness body distinguishes an applied-and-effective
   reload from an applied-and-inert one.

### Last-known-good

With `-lkg-path` set, the whole validated `config.Config` is written as YAML
after a successful prime-from-source and after every applied reload — never on
`unchanged`, `invalid`, `regressed`, or `unreachable`. The write is
`CreateTemp` → write → `Sync` → `Chmod 0600` → `rename`, in the same directory,
so a host crash cannot leave the name pointing at a truncated file.

The file contains routing policy, budgets, and key **hashes**. It never contains
a plaintext credential — provider keys are resolved from the environment at use.
It is still sensitive: treat it as you would the config file.

On load, the LKG is **re-validated** rather than trusted, so rolling back to a
binary with a stricter `Validate` cannot smuggle a config the old binary would
have rejected.

A failed LKG write never fails anything; it logs
`could not persist last-known-good configuration; a restart during a config
outage will have no fallback`.

### Cold start

`Prime` tries, in order: the source, then the persisted LKG. If neither yields a
valid snapshot it marks the config rung **blocked** and logs
`cold start has no valid configuration; this instance must not serve`.

ADR-0017 decides that such an instance should **start and stay unready** rather
than exit, because exiting crash-loops and never self-heals. **The code does not
do this yet** — `main.go` returns the error and the process exits. The comment
there says so explicitly and names the retry-while-unready loop as the remaining
half of the ADR. Plan for crash-loop behavior, not for unready-and-recovering.

---

## 6. What the gateway emits

### Logs

JSON lines on **stdout**, via `slog`. Keys whose lowercased name is
`authorization`, `api_key`, `apikey`, `x-api-key`, `key`, `secret`, `token`,
`password`, `credential`, or `anthropic_api_key` are replaced with
`[REDACTED]` by a handler-level `ReplaceAttr`.

Every request line carries `request_id`, `method`, `path`; after successful
authentication it also carries `team`, `product`, `environment`, `key_id`.

Messages an operator will want to grep for:

| Level | Message | Notable fields |
|---|---|---|
| info | `gateway listening` | `addr`, `version`, `policy_version`, `providers`, `logical_models` |
| info | `request completed` | `prompt_tokens`, `completion_tokens`, `finish_reason`, `upstream_ms`, `total_ms`, `gateway_overhead_ms`, `policy_version` |
| warn | `request failed` | `error_code`, `http_status`, `retryable`, `cause`, `policy_version` |
| info | `authentication rejected` | (no principal exists yet) |
| error | `panic serving request` | `panic` |
| info | `stream completed` | `finish_reason` |
| info | `stream cancelled by client` | |
| warn | `stream terminated with error` | `error_code`, `finish_reason` |
| info | `configuration reloaded` | `from_version`, `to_version` |
| warn | `config source unreachable; serving last-known-good` | `stale_for` |
| error | `rejected invalid configuration; keeping previous snapshot` | `retained_version` |
| warn | `refused non-monotonic configuration version; keeping previous snapshot` | `offered_version`, `active_version` |
| error | `cold start has no valid configuration; this instance must not serve` | `source_error`, `lkg_error` |
| warn | `telemetry export failed; telemetry is being buffered and dropped` | fires **once** per process |
| warn | `semantic cache shadow sampling is disabled; the false-positive rate is UNMEASURED in production` | |
| error | `SEMANTIC CACHE FALSE-POSITIVE BUDGET BREACHED — serving latched OFF` | `measured_rate`, `budget`, `samples` |

The last one is an incident. See §7.

The full server-side error chain — including the wrapped upstream cause, which is
deliberately absent from the response body — appears in the `cause` field of
`request failed`.

### Metrics

Six instruments, and only six. They are emitted only when
`telemetry.enabled: true`.

| Name | Type | Unit | What |
|---|---|---|---|
| `requests_total` | counter | `{request}` | Every terminal request, success and failure |
| `errors_total` | counter | `{request}` | Emitted from inside the request recorder when the status is not `ok`; never separately |
| `request_duration_seconds` | histogram | `s` | End-to-end, provider time included |
| `gateway_added_latency_seconds` | histogram | `s` | `total − upstream`; the added-latency SLI |
| `requests_in_flight` | up/down counter | `{request}` | Saturation |
| `telemetry_dropped_total` | counter | `{failure}` | Telemetry the exporter could not deliver |

Labels are fixed per instrument and callers cannot add any:

- `requests_total`: `model.logical`, `provider.name`, `status.code`,
  `principal.team`, `streaming`
- `request_duration_seconds`, `gateway_added_latency_seconds`:
  `model.logical`, `provider.name`, `cache.outcome`, `streaming`
- `errors_total`: `status.code`, `error.code`, `provider.name`
- `requests_in_flight`: `principal.team`, `principal.environment`, `streaming`
- `telemetry_dropped_total`: none

`gateway_added_latency_seconds` has explicit boundaries with 3ms and 15ms as
exact bucket edges, so the added-latency objective is readable without
interpolation.

Cardinality is defended three ways: a code-level allowlist that silently drops
`request_id`, `user`, `principal.api_key_id`, `trace_id`, `span_id`, and
`routing.decision_reason` from metric attributes; `error.code` bucketing to
`other` for anything outside the canonical taxonomy; the SDK's
`cardinality_limit`; and the collector's own drop processor in
`deploy/otel-collector.yaml`.

### Traces

Root span `gateway.request` (server kind), with one child per pipeline stage
named verbatim: `ingress`, `classify`, `limiter`, `normalize`, `cache`,
`routing`, `provider`, `egress`.

Propagation is W3C trace-context plus baggage. Inbound `traceparent` is
extracted, so a caller who is already tracing sees the gateway as part of their
trace. There is deliberately **no injection** — the gateway never forwards trace
headers to providers.

Sampling is `ParentBased(TraceIDRatioBased(trace_sample_ratio))`.

### Per-request metadata

Every response carries a `gateway` block with `request_id`, `served_by`,
`cache`, `attempts`, `failover`, `routing`, `latency_ms`, and `degradations`.
For an operator, `degradations` and `attempts` are the two most useful fields —
they are where fail-open events and the failover history actually surface, given
that `/health/ready` does not see them. See
[api-guide.md §5](api-guide.md#5-the-gateway-metadata-block).

---

## 7. Runbooks

Each section names the symptom, what the gateway does on its own, and what an
operator should check — restricted to signals the gateway genuinely emits.

### 7.1 Provider outage or degradation

**What the gateway does.** Rung 8 of the ladder. The reliability executor retries
within `reliability.tiers.<tier>.retry`, bounded by
`budget.max_attempts` across the *whole* plan, then walks to the next candidate
in the routing plan. The circuit breaker trips a target after
`trip_threshold_percent` failures over `window` with at least `volume_threshold`
requests, or after `consecutive_threshold` consecutive failures, and recovers via
`ramp_schedule`. The router reads the **same** breaker the executor writes, so a
tripped target stops being planned for.

**Streaming is different.** Failover happens only *before the first byte*. Once a
delta is on the wire, content monotonicity forbids splicing two generations, so
the stream terminates with an `error` event carrying
`delivered_content: true` and `retryable: false`.

**What to check.**

- `errors_total{error.code="provider_unavailable", provider.name=...}` — the
  primary signal.
- `request failed` logs with `error_code=provider_unavailable`; the `cause`
  field carries the upstream detail that is deliberately stripped from the
  response.
- Per-request `gateway.attempts` — more than one entry means failover ran.
  `gateway.failover.from`/`.to` names the switch.
- `request_duration_seconds` rising while `gateway_added_latency_seconds` stays
  flat means the provider is slow, not the gateway.

**What to change.** Reorder or drop the candidate in `models` (capability-only
path) or `routing.logical_models.<alias>.candidates`. **Both require a restart**
to take effect (§5). If you need an immediate effect without a restart, the only
lever that is genuinely hot is `classification` — which is not a routing lever.
Plan for a rolling restart.

If a provider is degraded but not erroring — slow, not failing — error-rate
tripping will not catch it. Set
`reliability.breaker_targets["<provider>:<model>"].latency_trip_threshold`; it is
`0` (off) by default because it carries real false-positive risk.

### 7.2 Cache store down (Redis unreachable)

**What the gateway does.** Rung 1, fail-open, and marked *silent* in the ladder:
every lookup that exceeds `cache.lookup_timeout` (default 50ms) is a **miss**.
`cache.Lookup` returns no error at all, so no stage can turn a cache outage into
a request failure. Writes are write-behind and detached from the request context,
so a failed write costs a future hit and nothing else.

**Expect:** provider spend and p50 latency to rise by roughly the previous hit
rate; correctness unaffected.

**What to check.**

- `request_duration_seconds{cache.outcome="miss"}` share climbing to 100%.
- **Not** `/health/ready` — the cache rung is never marked degraded (§4).
- Redis itself. The gateway will not tell you.

**What to do.** Nothing, urgently. If the outage will be long and the added
latency of doomed 50ms lookups matters, `cache.enabled: false` removes them —
but it is a **restart**, so weigh it against 50ms/request.

If the *semantic* index is the thing that is down, that is the same rung: a miss
that falls through to the exact tier.

### 7.3 Config store down

**What the gateway does.** Rung 2, last-known-good. Running instances keep
serving the last validated snapshot indefinitely and log
`config source unreachable; serving last-known-good` with a growing `stale_for`.
`/health/ready` reports `degraded` and **stays ready** — correctly, because the
instance is serving correct traffic on slightly old policy.

**What breaks:** new instances. Without `-lkg-path`, an instance that starts
during the outage has nothing to prime from and **exits** (§5, cold start). A
deploy, an autoscale event, or a node replacement during a config-store outage
therefore removes capacity that cannot be replaced.

**What to check.**

- `/health/ready` → `status: degraded`, `degradations[].kind =
  config_last_known_good`, and the `reason` string's `stale_for=` value.
- `checks.policy_version` across instances — divergence means some instances
  reloaded before the outage and some did not.

**What to do.** Freeze deploys and scaling until the source is back. Confirm
`-lkg-path` is set on the deployment; if it is not, that is the first thing to
fix after the incident.

**If instead you see** `rejected invalid configuration; keeping previous
snapshot`, the store is fine and the *content* is broken. Health stays `ok`.
`retained_version` tells you what is still in force. Fix the file; the source
re-reports the same failure every interval until you do.

### 7.4 Limiter store down

**What the gateway does.** Rungs 5 and 6 — the split of ADR-0013, and the one
place where two halves of the same outage behave in opposite directions.

- **Rate limits fail open** to a conservative per-instance local bucket sized
  from `limiter.degraded.expected_instances`. After
  `degraded.tighten_after` the local cap is divided by
  `degraded.tighten_factor`. If `degraded.fail_closed_after` is set, the final
  rung rejects even these.
- **Hard spend ceilings fail closed** and reject. `Limit.IsSpendCeiling()`
  decides which: any hard limit on a calendar period, on the `cost` dimension, or
  on `provider_quota`.

Callers see `rate_limited` (retryable) or `budget_exceeded` (**not** retryable).

**What to check.**

- `errors_total{error.code="budget_exceeded"}` spiking with no corresponding
  spend increase is the fail-closed rung firing.
- Per-request `gateway.degradations` with `kind: limiter_fail_open` or
  `limiter_fail_closed` — this is the **only** place the split is observable.
  The limiter's outage tracker is not connected to `/health/ready`.

**What to do.** Restore the store. If a fail-closed rejection is doing more
damage than an unverified spend would, the lever is per-limit
`fail_posture: open` — and it is a **restart**. Making that decision under
pressure is the situation ADR-0013 exists to have pre-decided; prefer restoring
the store.

Note that with `cache.redis.addrs` empty, the limiter uses in-process counters
and enforcement is **per instance**: a fleet of N instances admits up to N times
the configured allowance. That is a configuration mistake, not an outage.

### 7.5 Budget exhaustion

**Symptom.** `budget_exceeded` (HTTP 429, `retryable: false`) for one principal
while everything else is healthy. This is the limiter working, not failing.

`rate_limited` and `budget_exceeded` are separate codes on the same status
precisely because the correct response differs: back off and retry versus stop
and raise the ceiling.

**What to check.**

- `errors_total{error.code="budget_exceeded"}` by `provider.name`, and
  `requests_total` by `principal.team` to identify who.
- The binding limit's `subject`, `dimension`, and `window` in the policy. A
  `daily` or `monthly` period with `rollover: false` resets at the configured
  `tz` midnight or month boundary.

**Caveat that matters here.** The response headers that would tell a caller which
ceiling bound them — `RateLimit-Limit-Requests`, `RateLimit-Remaining-Tokens`,
`Budget-Limit`, `Budget-Remaining`, `Budget-Subject`, and the rest — are
implemented in `limiter.Signal.Apply` but **never written to the response**. The
signal is computed and stored on the request context and then dropped. Callers
therefore cannot self-pace, and you will field the support ticket instead. Until
that is wired, answer "which limit?" from the policy file and the logs.

Also note that the coarse pre-routing gate is the *only* estimate in force:
ADR-0016's precise post-routing reservation is not implemented, so a hard cost
ceiling is enforced against a body-size-derived figure with
`estimate.bytes_per_token` as its only calibration. Systematic over- or
under-estimation shows up as spurious rejections or as overshoot discovered at
settle.

### 7.6 Semantic cache false-positive budget breached

**Symptom.** `SEMANTIC CACHE FALSE-POSITIVE BUDGET BREACHED — serving latched
OFF` at error level, with `measured_rate`, `budget`, `disagreements`, and
`samples`.

This is the shadow sampler comparing served cache hits against fresh generations
and finding disagreement above `cache.semantic.shadow.budget` over at least
`min_samples`. The tier latches **off** by itself when `disable_on_breach` is in
effect (which it is unless you explicitly set both `disable_on_breach: false`
and `disable_on_breach_set: true`).

**Treat it as a correctness incident, not a cache incident.** Callers have been
served semantically-matched answers at a measured error rate above the budget the
threshold was tuned to.

**What to do.** Leave it latched off. Raise `similarity_threshold` (it may not go
below `0.90`), re-run the eval harness (`cmd/semanticeval`), update
`calibration_ref`, `measured_false_positive_rate`, and `measured_negatives`, and
restart — the semantic tier is built once at startup.

The inverse warning — `semantic cache shadow sampling is disabled; the
false-positive rate is UNMEASURED in production` — means `shadow.rate` is zero.
That is not an incident, it is the absence of the instrument that would detect
one.

### 7.7 Telemetry backend down

**What the gateway does.** Rungs 3 and 4, best-effort drop. The exporter buffers
to `telemetry.max_queue_size` and then discards. `telemetry_dropped_total`
counts the losses. `telemetry export failed; telemetry is being buffered and
dropped` is logged exactly **once** per process, with an explicit
`impact: none on request serving`.

Request serving is never affected — telemetry is forbidden from being a hard
dependency of the request path.

**What to check.** `telemetry_dropped_total` (if you can still see it), the
one-shot warn log, and the collector.

### 7.8 Quick triage table

| Symptom | Most likely rung | First thing to look at |
|---|---|---|
| Latency and spend up, no errors | cache (1) | `cache.outcome` label distribution |
| `status: degraded` on readiness | config store (2) | `stale_for` in the reason string |
| Instances failing to start, running ones fine | config store (2), cold start | is `-lkg-path` set? |
| `budget_exceeded` spike, spend flat | limiter store (6) | per-request `gateway.degradations` |
| `provider_unavailable` on one target | provider (8) | `gateway.attempts`, breaker config |
| Config edit had no effect | not a rung | §5 — is the key restart-only? |
| Cache hit rate dropped to zero after a config change | not a rung | §5 consequence 2 — every reload flushes the exact cache |
