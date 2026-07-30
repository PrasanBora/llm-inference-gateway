// Package cost implements the metering half of Phase 4: it prices, attributes,
// and emits the cost of every inference attempt (15-cost-tracking).
//
// Three rules from 15-cost-tracking govern everything in this package, and every
// design choice here traces to one of them:
//
//   - Cost is a DATA-PLANE problem (15 §1). Attribution requires the caller's
//     identity at the moment of the request; no amount of after-the-fact
//     analysis recovers a dimension that was never recorded. So the record is
//     assembled on the request path, where its fields are known and nowhere
//     else.
//   - Metering NEVER fails or delays a served request (15 §10.1, 04 §2.9). The
//     record is assembled on-path but emitted off-path. Nothing in this package
//     returns an error to the request path, and the emitter drops before it
//     blocks.
//   - A metering record is attribution metadata, NOT conversation content
//     (15 §11, 14 §7). It carries identities, model names, token counts, money,
//     timestamps and outcomes — and no prompt text, no completion text, no
//     embedding of user content. Cost records live for years for financial
//     audit; prompt content does not. Binding the two would force one of those
//     retention policies onto the other, and either direction is a mistake.
//     Record is a flat set of scalars precisely so that constraint is
//     structurally checkable rather than merely intended.
//
// This package OBSERVES; it does not ENFORCE (15 §7.1). It produces the spend
// figure the rate limiter reserves and settles against (09 §3), and it never
// blocks a request. Budget enforcement is 09-rate-limiter's.
package cost

import (
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
)

// Outcome is how one attempt ended (15 §2.1).
//
// A failed attempt is still a billable attempt: a timeout that fires after the
// provider streamed 400 tokens costs 400 tokens for an answer nobody saw. That
// is why this is recorded per attempt rather than collapsed into the request's
// final status.
type Outcome string

const (
	OutcomeSuccess       Outcome = "success"
	OutcomeProviderError Outcome = "provider_error"
	OutcomeTimeout       Outcome = "timeout"
	OutcomeCancelled     Outcome = "cancelled"
)

// CacheOutcome is the cache stage's decision as the meter sees it (15 §2.1).
//
// Recording it is the entire mechanism by which cache savings become measurable:
// "near-zero cost" is only a *saving* if the record also says what the call
// would have cost (§6.1, FR-COST-005).
type CacheOutcome string

const (
	CacheMiss        CacheOutcome = "miss"
	CacheExactHit    CacheOutcome = "exact_hit"
	CacheSemanticHit CacheOutcome = "semantic_hit"
	CacheBypass      CacheOutcome = "bypass"
)

// IsHit reports whether the outcome avoided a provider call.
func (c CacheOutcome) IsHit() bool {
	return c == CacheExactHit || c == CacheSemanticHit
}

// RoutingReason links a record back to the routing decision that produced it
// (15 §2.1, 08-routing-engine §10). It is what makes routing savings auditable
// rather than asserted: `cheapest_capable` is the population §6.2 sums over.
type RoutingReason string

const (
	RoutingPrimary         RoutingReason = "primary"
	RoutingCheapestCapable RoutingReason = "cheapest_capable"
	RoutingFailover        RoutingReason = "failover"
	RoutingOverride        RoutingReason = "override"
)

// Unit is the billing basis (15 §4.3).
//
// Not all spend is per-token — image generation, audio, and some embedding
// endpoints are priced per call or per media unit. Generalizing the unit is what
// keeps those from falling through the meter, and the cost calculator dispatches
// on it so a per-image request and a per-token request flow through the same
// record schema and the same rollups with no special-casing downstream.
type Unit string

const (
	UnitToken     Unit = "token"
	UnitRequest   Unit = "request"
	UnitImage     Unit = "image"
	UnitSecond    Unit = "second"
	UnitGPUSecond Unit = "gpu_second"
)

// Basis records whether a cost figure was BILLED or MODELED (15 §4.4).
//
// Self-hosted models have no vendor charging per token; their cost basis is
// amortized compute and their per-token price is synthetic and
// utilization-dependent. 15 §4.4 asks that a record flag this so downstream
// consumers never mistake a modeled cost for a billed one. It does so via an
// explicit field rather than by having consumers pattern-match the provider name
// against "self-hosted": a load-bearing distinction should not depend on a
// string convention that a config change can quietly break.
type Basis string

const (
	// BasisMetered is a cost derived from a vendor's published per-unit price.
	BasisMetered Basis = "metered"

	// BasisModeled is a synthetic figure derived from amortized compute. It is
	// only as accurate as the utilization measurement behind it.
	BasisModeled Basis = "modeled"

	// BasisUnpriced means the tokens were metered but no price row matched.
	// Metering fails open (04 §2.9): a missing price row loses the money figure
	// for that record, never the request and never the token counts. The
	// records remain re-priceable once the missing row is ingested.
	BasisUnpriced Basis = "unpriced"
)

// UsageSource is the provenance of a record's token counts.
//
// This field exists so that an estimate is NEVER presented as provider-reported
// (06 §4.1, 10 §6.2). The gateway's cost figure is *modeled* (§8.2) and its
// accuracy varies by how the counts were obtained; collapsing "the provider told
// us 86 input tokens" and "we guessed 100 from the request length" into one
// number would make the estimation-error metric of §3.4 — the gateway's only
// early warning of a stale tokenizer or a drifted price — unmeasurable.
type UsageSource string

const (
	// SourceProviderReported means every count on the record came from the
	// provider's own usage report. The strongest provenance available.
	SourceProviderReported UsageSource = "provider_reported"

	// SourceGatewayCounted means at least one count was tallied by the gateway
	// as the stream flowed (§3.3) rather than reported by the provider.
	SourceGatewayCounted UsageSource = "gateway_counted"

	// SourceEstimated means at least one count is the pre-call estimate,
	// because the attempt produced no usable usage report at all — a connection
	// error, or a provider that reports nothing. The tokens may or may not have
	// been billed; the gateway cannot tell, and says so rather than guessing.
	SourceEstimated UsageSource = "estimated"
)

// Principal is the attribution key stamped on every record (15 §2.1, §5.1).
//
// It is the join key for the whole subsystem, and its trustworthiness bounds the
// trustworthiness of every figure derived from it: cost attribution is only as
// good as the identity it is stamped with (15 §1). The triple comes from the
// authenticated credential, never from the request body (05 §3), so a payload
// cannot claim someone else's budget.
type Principal struct {
	// Org tops the hierarchy and is usually a deployment constant (15 §2.1).
	Org string `json:"org"`

	Team        string `json:"team"`
	Product     string `json:"product"`
	Environment string `json:"environment"`

	// KeyID is the credential's IDENTIFIER, never the credential. It is the
	// finest attribution grain and is safe to retain for years; the key
	// material is not (14 §6).
	KeyID string `json:"api_key_id"`
}

// FromAuth lifts an authenticated principal into its metering form.
//
// The org is supplied separately because auth.Principal deliberately carries
// only the (team, product, environment) triple the credential grants — the org
// is a property of the deployment, not of the key, and in a single-tenant
// install it is constant (15 §2.1).
func FromAuth(p auth.Principal, org string) Principal {
	return Principal{
		Org:         org,
		Team:        p.Team,
		Product:     p.Product,
		Environment: p.Environment,
		KeyID:       p.KeyID,
	}
}

// Record is one immutable metering record: the load-bearing schema of the whole
// cost subsystem (15 §2).
//
// # One record per ATTEMPT, not per request (15 §2.2)
//
// A single logical request can strike a provider more than once — a retry after
// a 500, a failover after a timeout (11-failover, 12-circuit-breaker) — and
// every attempt that reached a provider may have generated tokens, which are
// billed even when the attempt is discarded. A per-request record would make
// that waste invisible, which is the classic under-measurement failure. So the
// metering unit is the attempt, and a request's cost is the sum of its records:
//
//	request_cost(request_id) = Σ ActualCost over records with that RequestID
//
// AttemptNumber, AttemptOutcome, and IsTerminal let any query separate
// *productive* spend (the terminal success) from *overhead* spend (failed and
// superseded attempts), which turns the price of failover reliability into a
// first-class queryable number instead of a mystery baked into the invoice.
//
// # Both the estimate and the actual, deliberately (15 §2.3)
//
// The estimate is what the gateway knew *before* the call and is what the
// limiter admitted against; the actual is what the call turned out to cost.
// Keeping both makes estimation error a monitorable quantity rather than an
// invisible assumption. A systematic divergence is a signal: a stale tokenizer,
// an un-ingested price change, or a provider counting tokens differently than we
// modeled.
//
// # What is NOT here
//
// No prompt text, no completion text, no embeddings, no message list — see the
// package comment. The only bridge to prompt data is RequestID, so an authorized
// investigator holding access to *both* stores can join them while neither store
// alone exposes the other's data (15 §11).
type Record struct {
	// RecordID is unique per emitted record. One request emits several.
	RecordID string `json:"record_id"`

	// RequestID correlates every attempt of one logical request, and is the
	// join key to the observability trace (13-observability) and — for an
	// investigator authorized to both — to any prompt log (15 §11).
	RequestID string `json:"request_id"`

	// TimestampStart is when this attempt entered the provider-adapter stage.
	// It is also the instant the price table is resolved at (§4.2), which is
	// what makes the record reproducible forever.
	TimestampStart time.Time `json:"timestamp_start"`

	// TimestampEnd is when the response, or the terminal error, completed.
	TimestampEnd time.Time `json:"timestamp_end"`

	Principal Principal `json:"principal"`

	// LogicalModel is what the caller asked for — the stable contract
	// (06-provider-abstraction). Rolling up by it answers "what does
	// chat-default cost us across all teams?" (§5.2).
	LogicalModel string `json:"logical_model"`

	// PhysicalProvider and PhysicalModel are who actually served the attempt.
	// Rolling up by provider is the input to vendor negotiation and to
	// per-vendor invoice reconciliation (§5.2, §8).
	PhysicalProvider string `json:"physical_provider"`
	PhysicalModel    string `json:"physical_model"`

	RoutingReason RoutingReason `json:"routing_reason"`

	// InputTokens is estimated pre-call and reconciled to the provider's actual
	// post-call (§3). OutputTokens is knowable only post-call.
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`

	// CachedTokens is the provider-side prompt-cache count, where the provider
	// reports it — distinct from a gateway cache hit (§6). It is counted IN
	// ADDITION to InputTokens and priced at the cached rate, matching what the
	// adapters report: the providers this gateway speaks to exclude cache reads
	// from their input-token figure rather than discounting them inside it.
	CachedTokens int `json:"cached_tokens"`

	// WastedOutputTokens is completion tokens generated (and billed) AFTER the
	// gateway's internal cancel point (10 §5.4). Zero when the provider stopped
	// immediately; positive when it lagged or ignored cancellation. Recording it
	// makes a provider's cancellation behavior a measured, comparable cost — the
	// number Scenario D never had.
	WastedOutputTokens int `json:"wasted_output_tokens"`

	// BillingUnit and BilledUnits carry the non-token bases of §4.3. For
	// UnitToken, BilledUnits is zero and the token counts above are the basis.
	BillingUnit Unit `json:"billing_unit"`
	BilledUnits int  `json:"billed_units"`

	CacheOutcome CacheOutcome `json:"cache_outcome"`

	// PricingVersion is the price table in effect at TimestampStart, and
	// PriceSnapshot additionally pins the exact ROW that priced this record
	// (§4.2). Together they make the figure reproducible: given the record and
	// the append-only price history, the cost recomputes identically in an audit
	// three years from now. PriceSnapshot carries a digest of the row's priced
	// fields, so a row mutated in place under a reused version is detectable
	// rather than silently re-pricing history.
	PricingVersion string `json:"pricing_version"`
	PriceSnapshot  string `json:"price_snapshot"`

	// EstimatedCost was computed pre-call and is what the limiter admitted
	// against (§7). ActualCost was computed post-call and is the authoritative
	// gateway figure. Neither is the vendor invoice (§8.1).
	EstimatedCost Money `json:"estimated_cost"`
	ActualCost    Money `json:"actual_cost"`

	// AvoidedCost is what this request WOULD have cost had the cache not served
	// it (§6.1). Non-zero only on a hit; summing it is cache savings.
	AvoidedCost Money `json:"avoided_cost"`

	// BaselineCost prices this attempt's actual tokens against the configured
	// baseline model (§6.2). Summing (BaselineCost − ActualCost) over
	// cheapest-capable routes is routing savings. It is honest only while the
	// baseline is defined and stable; a moving baseline makes savings
	// unfalsifiable, which is why the baseline is priced from the same versioned
	// table and pinned by PriceSnapshot rather than recomputed at report time.
	BaselineCost Money `json:"baseline_cost"`

	// Currency is the canonical currency the amounts above are denominated in
	// (§2.1). Records are stored in one canonical currency so a rollup is a
	// plain sum.
	Currency string `json:"currency"`

	Basis       Basis       `json:"basis"`
	UsageSource UsageSource `json:"usage_source"`

	// AttemptNumber is 1 for the first try and increments per retry/failover.
	// It is 0 for a record that made no provider attempt at all — a cache hit,
	// whose whole point is that no attempt happened.
	AttemptNumber  int     `json:"attempt_number"`
	AttemptOutcome Outcome `json:"attempt_outcome"`

	// LatencyMS is this attempt's end-to-end provider latency, which is what
	// lets cost be correlated with performance.
	LatencyMS int64 `json:"latency_ms"`

	// IsTerminal marks the attempt that produced the response the caller
	// received. Exactly one record per request should carry it on success.
	IsTerminal bool `json:"is_terminal"`

	// PolicyVersion records the config snapshot that governed this attempt
	// (04 §6, ADR-0014), so "was this priced under stale policy?" is answerable
	// with the same rigor as "was this routed under stale policy?".
	PolicyVersion int64 `json:"policy_version"`
}

// TotalTokens is the billable token count for this record: input, output, and
// provider-cached prompt tokens, which the adapters report as three disjoint
// figures.
func (r Record) TotalTokens() int {
	return r.InputTokens + r.OutputTokens + r.CachedTokens
}

// EstimationError is ActualCost − EstimatedCost (§3.4).
//
// It is derived rather than stored, because storing a value that is always the
// difference of two other stored values invites the three to disagree. A
// persistent bias in its aggregate — estimates consistently low, say —
// indicates a stale tokenizer, a drifted output-length prior, or an unmodeled
// accounting rule, and is a first-class monitored quantity.
func (r Record) EstimationError() Money { return r.ActualCost - r.EstimatedCost }

// RequestCost sums a request's attempts (15 §2.2).
func RequestCost(records []Record) Money {
	var total Money
	for _, r := range records {
		total += r.ActualCost
	}
	return total
}
