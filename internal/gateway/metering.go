package gateway

import (
	"context"
	"errors"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// The metering seam (15-cost-tracking §2, §3).
//
// Every function here is nil-safe on the ledger, and that is the whole design
// rather than defensive habit. 15 §7.1: this subsystem OBSERVES, it does not
// ENFORCE. A deployment with no meter configured must take exactly the code
// path it took before metering existed, and a meter that fails must cost
// visibility and nothing else. So there is no error return anywhere in this
// file: there is no failure a caller could usefully handle, and offering one
// would invite a call site that fails a request because accounting hiccuped.
//
// # Why the record is assembled HERE and not from the response
//
// It would be tidier to build metering records at egress from the finished
// response. It is also impossible to do correctly. 15 §2.1 wants a record per
// ATTEMPT — including the attempts that failed, because "a timeout that fires
// after the provider streamed 400 tokens costs 400 tokens for an answer nobody
// saw." Those attempts leave no trace in the response; only the code standing
// at the provider boundary sees them. Assembling from the response would meter
// what the caller received rather than what the fleet spent, and the gap
// between those two numbers is exactly the failover cost this project exists to
// make visible.

// meteringLedger returns the request's ledger, or nil.
func meteringLedger(c *Ctx) *cost.Ledger {
	l, _ := c.Ledger.(*cost.Ledger)
	return l
}

// openCostAttempt begins metering one provider attempt.
//
// It returns nil when no meter is configured, and every method on the returned
// *cost.Attempt is safe to call on a nil receiver's behalf through the helpers
// below — so the call sites in ProviderStage stay free of nil checks.
func openCostAttempt(c *Ctx, t provider.Target, reason string) *cost.Attempt {
	l := meteringLedger(c)
	if l == nil {
		return nil
	}
	return l.Attempt(cost.AttemptSpec{
		Provider: t.Provider,
		Model:    t.Model,
		Reason:   routingReason(reason),
		// The estimate the attempt was ADMITTED against, carried unchanged onto
		// the record so estimation error stays measurable even when failover
		// moved the attempt to a different model than the one estimated for
		// (15 §2.3). It is the limiter's coarse pre-routing figure — ADR-0016
		// phase 1 — and labelling it anything stronger would be a lie the
		// §3.4 error metric would then report as truth.
		Estimate: cost.Estimate{InputTokens: c.Accounting.EstInputTokens},
	})
}

// routingReason maps the router's position reason onto the metering vocabulary.
//
// The two vocabularies are deliberately not the same type. Routing's reason is
// a free-form strategy name that grows whenever a strategy is added; metering's
// is a closed set that financial aggregation groups by, and a new value there is
// a schema change with a downstream consumer. Mapping at the boundary lets each
// evolve at its own rate; sharing the type would have coupled the FinOps schema
// to the strategy registry.
func routingReason(reason string) cost.RoutingReason {
	switch reason {
	case "", "primary":
		return cost.RoutingPrimary
	case "fallback", "failover":
		return cost.RoutingFailover
	case string(cost.RoutingOverride), "pinned":
		return cost.RoutingOverride
	case "cheapest-capable":
		return cost.RoutingCheapestCapable
	default:
		// An unrecognized strategy is the PRIMARY choice for this request —
		// that is what position 1 means. Inventing a fifth constant here, or
		// dropping the record, would both be worse than recording the position
		// truthfully under a coarser label.
		return cost.RoutingPrimary
	}
}

// closeCostAttempt finalizes a unary attempt from its outcome.
func closeCostAttempt(a *cost.Attempt, resp *canonical.Response, err error) {
	if a == nil {
		return
	}
	if err != nil {
		a.Close(outcomeFor(err), false)
		return
	}
	if resp != nil {
		// ObserveFinalUsage rather than ObserveUsage: the provider's
		// end-of-response report is authoritative, and recording it as such is
		// what keeps a gateway-side tally from being presented as
		// provider-reported (06 §4.1).
		a.ObserveFinalUsage(resp.Usage)
	}
	a.Close(cost.OutcomeSuccess, true)
}

// outcomeFor classifies a failed attempt for the metering record.
//
// The distinction that matters is CANCELLED versus everything else. A cancelled
// attempt generated tokens the caller walked away from — 15 §3.3's wasted
// output — and rolling it into a generic error would erase the one figure that
// makes abandonment visible as a cost rather than as a non-event.
func outcomeFor(err error) cost.Outcome {
	switch {
	case errors.Is(err, context.Canceled):
		return cost.OutcomeCancelled
	case errors.Is(err, context.DeadlineExceeded):
		return cost.OutcomeTimeout
	}
	var cerr *canonical.Error
	if errors.As(err, &cerr) && cerr.Code == canonical.CodeTimeout {
		return cost.OutcomeTimeout
	}
	return cost.OutcomeProviderError
}

// RecordCacheHit meters a request served entirely from cache (15 §6.1).
//
// A hit's own cost is near zero; the figure worth recording is the one it
// AVOIDED, which is why this prices the response's tokens against the target the
// request would otherwise have reached. Without that counterfactual, "the cache
// saved money" is an assertion rather than a measurement, and FR-COST-005 asks
// for a measurement.
func RecordCacheHit(c *Ctx, resp *canonical.Response, tier string, latencyMS int64) {
	l := meteringLedger(c)
	if l == nil || resp == nil {
		return
	}

	// The target the request WOULD have hit. ServedByOverride names the model
	// that originally produced the cached answer, which is the honest
	// counterfactual: pricing against some other candidate would measure a
	// saving the deployment never had.
	var served canonical.ServedBy
	if c.ServedByOverride != nil {
		served = *c.ServedByOverride
	}
	if served.Provider == "" || served.Model == "" {
		// Without a rate there is nothing to price the counterfactual against,
		// and 15 §6.1 would rather have no savings figure than a fabricated one.
		return
	}

	outcome := cost.CacheExactHit
	if tier == "semantic" {
		outcome = cost.CacheSemanticHit
	}

	l.CacheHit(cost.CacheHitSpec{
		Provider:     served.Provider,
		Model:        served.Model,
		InputTokens:  resp.Usage.PromptTokens,
		OutputTokens: resp.Usage.CompletionTokens,
		LatencyMS:    latencyMS,
	}, outcome)
}

// CostSettlement returns the figure the limiter should settle against, and
// whether metering produced one.
//
// The limiter has its own view of usage and could settle from that directly.
// Routing it through the ledger instead is deliberate: 15 §7.2 and 13 §7.1 want
// the number the limiter settles against, the number on the dashboard, and the
// number finance reconciles to be the SAME number computed once. Two
// independent computations of one request's cost is not redundancy — it is a
// guarantee that two systems will eventually disagree, at which point nobody
// can say which is right.
func CostSettlement(c *Ctx) (cost.Settlement, bool) {
	if a, ok := c.CostAttempt.(*cost.Attempt); ok && a != nil {
		return a.Settlement(), true
	}
	l := meteringLedger(c)
	if l == nil {
		return cost.Settlement{}, false
	}
	recs := l.Records()
	if len(recs) == 0 {
		return cost.Settlement{}, false
	}
	last := recs[len(recs)-1]
	return cost.Settlement{
		RequestID:       last.RequestID,
		Principal:       last.Principal,
		EstimatedTokens: c.Accounting.EstInputTokens,
		ActualTokens:    last.InputTokens + last.OutputTokens,
		EstimatedCost:   last.EstimatedCost,
		ActualCost:      last.ActualCost,
		Currency:        last.Currency,
		Source:          last.UsageSource,
		Final:           true,
	}, true
}

// CostSummary renders the request's metered spend for the response metadata.
//
// It reports the request's TOTAL across every attempt, not the winning
// attempt's cost. A failover that burned a timeout on one provider before
// succeeding on another cost the fleet both, and a caller-visible figure that
// hid the first would understate spend precisely when it was most unusual.
func CostSummary(c *Ctx) (*canonical.Cost, bool) {
	l := meteringLedger(c)
	if l == nil {
		return nil, false
	}
	recs := l.Records()
	if len(recs) == 0 {
		return nil, false
	}

	currency := recs[0].Currency
	if currency == "" {
		// An unpriced record is a price-table gap, not a free request. Reporting
		// zero would be a confident falsehood; reporting nothing is the honest
		// alternative (15 §4).
		return nil, false
	}

	total := l.Total()
	return &canonical.Cost{
		Currency: currency,
		Amount:   total.String(),
		// Never presented as metered truth unless every record that fed it was
		// (06 §4.1). One estimated attempt weakens the whole figure.
		IsEstimate: !allProviderReported(recs),
	}, true
}

func allProviderReported(recs []cost.Record) bool {
	for i := range recs {
		if recs[i].UsageSource != cost.SourceProviderReported {
			return false
		}
	}
	return true
}

// EmitCost hands the request's records to the async emitter (15 §10).
//
// Called from egress AFTER the caller has been served. The context parameter is
// accepted and unused on purpose: the emitter owns its own lifetime and flushes
// on its own goroutine, so binding it to the request's context would let a
// cancellation that arrives the instant the response is written discard the very
// records that request produced. Taking the parameter keeps the call site
// honest about where it is being called from without letting it hand over a
// cancellation.
func EmitCost(_ context.Context, m *cost.Meter, c *Ctx) {
	l := meteringLedger(c)
	if m == nil || l == nil {
		return
	}
	recs := l.Records()
	if len(recs) == 0 {
		return
	}
	m.Emitter.EmitAll(recs)
}

// StampAccounting copies the metered figures onto the request context so egress
// can report them without reaching into the ledger.
func StampAccounting(c *Ctx) {
	l := meteringLedger(c)
	if l == nil {
		return
	}
	recs := l.Records()
	if len(recs) == 0 {
		return
	}
	last := recs[len(recs)-1]

	in, out := last.InputTokens, last.OutputTokens
	c.Accounting.TrueInputTokens = &in
	c.Accounting.OutputTokens = &out
	c.Accounting.PriceSnapshot = last.PriceSnapshot
	c.Accounting.CostAmount = l.Total().String()
	c.Accounting.Currency = last.Currency
}

// meterLatency is the per-request wall clock the cache-hit record reports.
func meterLatency(c *Ctx, now time.Time) int64 {
	return now.Sub(c.ReceivedAt).Milliseconds()
}

// CloseStreamMetering finalizes the attempt a streaming request left open.
//
// This is where a stream's cost actually becomes knowable. The stage that
// opened the attempt could not close it: at that point the stream had produced
// nothing, and closing early would have recorded a zero-token call for a
// generation that went on to emit thousands (15 §3.3).
//
// The cancelled case is the one worth stating plainly. A caller who disconnects
// mid-stream still owes for what was generated before they left — those tokens
// were produced and billed by the provider whether or not anyone read them. The
// attempt is marked cancelled rather than errored so that spend is queryable as
// WASTE rather than buried in a generic failure bucket, which is what makes
// "how much are we spending on answers nobody waits for?" an answerable
// question (05 §7.4, 15 §3.3).
func CloseStreamMetering(
	c *Ctx,
	usage canonical.Usage,
	finish string,
	streamErr error,
) {
	a, ok := c.CostAttempt.(*cost.Attempt)
	if !ok || a == nil {
		return
	}
	c.CostAttempt = nil

	// The terminal usage event is authoritative and supersedes whatever the
	// per-chunk accrual arrived at (10 §2.4).
	a.ObserveFinalUsage(usage)

	switch {
	case finish == string(canonical.FinishCancelled):
		a.MarkCancelled()
		a.Close(cost.OutcomeCancelled, true)
	case streamErr != nil:
		// A stream that failed after delivering content is NOT a zero-cost
		// event, which is why the usage above is observed before this branch.
		a.Close(outcomeFor(streamErr), true)
	default:
		a.Close(cost.OutcomeSuccess, true)
	}
}
