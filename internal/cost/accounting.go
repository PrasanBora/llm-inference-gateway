package cost

import (
	"crypto/rand"
	"encoding/hex"
	"strconv"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// OutputBasis records HOW an output-token estimate was arrived at (09 §3.2).
//
// The two sources fail in opposite directions and the limiter must be able to
// tell them apart: a caller-declared max_tokens is a hard ceiling and therefore
// never an under-estimate, which is what a hard cost cap needs; a historical
// prior is far tighter for typical traffic but will sometimes under-reserve,
// which is fine for a smoothing limit and wrong for a ceiling (09 §3.3).
type OutputBasis string

const (
	// BasisMaxTokens is the caller's declared max_tokens: a worst case.
	BasisMaxTokens OutputBasis = "max_tokens"

	// BasisPrior is a configured output-length prior: tighter, and fallible.
	BasisPrior OutputBasis = "prior"
)

// Estimate is the pre-call cost figure (15 §3.1, §2.3).
//
// It exists because an LLM request has an inherent information asymmetry about
// its own cost: input tokens are countable before the call, output tokens are
// decided by the model and knowable only after. So every pre-call figure has a
// precise half and a guessed half, and it is an ESTIMATE — the type is named for
// what it is so no call site can accidentally present it as provider-reported
// (06 §4.1).
type Estimate struct {
	InputTokens  int
	OutputTokens int
	OutputBasis  OutputBasis

	// Cost is the estimate priced against the rate below. It is what the
	// limiter reserves against (§7.2).
	Cost     Money
	Currency string

	// PricingVersion and PriceSnapshot pin the rate the estimate used. On
	// failover the attempt may land on a different model with a different rate,
	// in which case the record's snapshot is the ATTEMPT's — the divergence is
	// itself the §3.4 estimation-error signal and must not be hidden by
	// retroactively re-pricing the estimate.
	PricingVersion string
	PriceSnapshot  string
}

// TokenCounter is the seam a real per-provider tokenizer plugs into (15 §3.2).
//
// Tokens are not a universal unit: the same string is a different number of
// tokens under different providers' tokenizers, so identical text has
// provider-dependent cost, and §3.2 requires an estimate be computed against the
// tokenizer of the provider the request is actually routed to. That is not yet
// possible in this pipeline — see Estimator's comment on the ordering conflict —
// so the interface exists now and the length-based fallback serves until a
// tokenizer is registered. Declaring the seam early is what keeps the eventual
// swap from being a call-site migration.
type TokenCounter interface {
	// CountInput returns the exact input-token count for a request under one
	// provider's tokenizer.
	CountInput(req *canonical.Request) (int, bool)
}

// Estimator produces the pre-call token figures the limiter admits against.
//
// # Why it is length-based
//
// 04 §2.3 places the limiter BEFORE normalization so abusive or over-budget
// traffic is shed at the cheapest possible point — the gateway must not pay
// normalization, embedding, and routing cost for a request it will reject. A
// stage that runs before normalization has no canonical form to tokenize and no
// chosen provider whose tokenizer to use, so it works from a coarse,
// length-derived figure and accepts the estimate error as the price of cheap
// rejection. That trade is 04 §2.3's, explicitly.
//
// # The ordering conflict this leaves open
//
// 15 §3.2 states the opposite requirement: "routing before estimation is the
// correct order; estimating with the wrong tokenizer produces a wrong budget
// check." Both cannot hold — the limiter cannot both precede routing (04 §2.3,
// 09 §1) and follow it (15 §3.2). This implementation follows 04/09, because
// running the limiter late would forfeit the whole reason it runs early, and
// keeps the estimate honest instead by (a) marking every estimated figure's
// provenance on the record and (b) exposing the estimate/actual divergence as
// the monitored quantity §3.4 asks for. The TokenCounter seam is where a
// post-routing refinement would attach.
type Estimator struct {
	// BytesPerToken is the length-based divisor. Four bytes per token is the
	// conventional English-text approximation across current tokenizers; the
	// figure is a tunable, and its error distribution is itself a metric
	// (09 §11).
	BytesPerToken int

	// OutputPriorTokens is the output-length prior used when the caller
	// declared no max_tokens. §3.1 permits a bound or a historical prior; a
	// static prior is the honest Phase-4 form of "historical", and 09 §3.2's
	// per-(product, model) distribution replaces it without changing this
	// signature.
	OutputPriorTokens int

	// Counter, when set, supersedes the length heuristic for input tokens.
	Counter TokenCounter
}

// DefaultEstimator returns the built-in estimator.
func DefaultEstimator() Estimator {
	return Estimator{BytesPerToken: 4, OutputPriorTokens: 512}
}

func (e Estimator) bytesPerToken() int {
	if e.BytesPerToken > 0 {
		return e.BytesPerToken
	}
	return 4
}

// InputTokensForSize estimates input tokens from a raw payload size in bytes.
//
// This is the pre-normalization entry point: the limiter has the inbound body's
// length and nothing else (04 §2.3). It rounds UP and floors at one, because an
// estimate of zero tokens would admit a request against no reservation at all,
// and a limiter that admits for free is not a limiter.
func (e Estimator) InputTokensForSize(bytes int) int {
	if bytes <= 0 {
		return 1
	}
	per := e.bytesPerToken()
	return (bytes + per - 1) / per
}

// InputTokens estimates input tokens from the canonical request.
//
// It walks message text and tool declarations because a provider charges for
// both — system prompts and tool/function definitions are billable input on
// every provider this gateway speaks to (§3.2), and omitting the tool schema
// systematically under-estimates any tool-calling workload. Content is read and
// measured; it is never retained (15 §11).
func (e Estimator) InputTokens(req *canonical.Request) int {
	if req == nil {
		return 1
	}
	if e.Counter != nil {
		if n, ok := e.Counter.CountInput(req); ok && n > 0 {
			return n
		}
	}

	size := 0
	for _, m := range req.Messages {
		// A per-message constant covers the role and framing tokens every
		// provider adds around a turn; omitting it under-counts short-message
		// conversations badly, which are exactly the interactive workloads whose
		// budget checks matter most.
		size += len(m.Role) + 4
		size += len(m.Content.String())
		for _, tc := range m.ToolCalls {
			size += len(tc.Function.Name) + len(tc.Function.Arguments)
		}
	}
	for _, t := range req.Tools {
		size += len(t.Function.Name) + len(t.Function.Description) + len(t.Function.Parameters)
	}
	return e.InputTokensForSize(size)
}

// OutputTokens estimates output tokens and reports which basis produced the
// figure (09 §3.2).
func (e Estimator) OutputTokens(req *canonical.Request) (int, OutputBasis) {
	if req != nil && req.MaxTokens != nil && *req.MaxTokens > 0 {
		return *req.MaxTokens, BasisMaxTokens
	}
	if e.OutputPriorTokens > 0 {
		return e.OutputPriorTokens, BasisPrior
	}
	return DefaultEstimator().OutputPriorTokens, BasisPrior
}

// Estimate produces the full pre-call figure for a request against a rate.
//
// Cached tokens are deliberately estimated as zero: whether a provider's prompt
// cache will hit is not knowable pre-call, and assuming a discount that may not
// materialize biases the reservation LOW, which is the wrong direction for a
// hard ceiling (09 §3.3).
func (e Estimator) Estimate(req *canonical.Request, rate Rate, version string) Estimate {
	in := e.InputTokens(req)
	out, basis := e.OutputTokens(req)
	return Estimate{
		InputTokens:    in,
		OutputTokens:   out,
		OutputBasis:    basis,
		Cost:           rate.TokenCost(in, out, 0),
		Currency:       rate.Currency,
		PricingVersion: version,
		PriceSnapshot:  rate.Snapshot(version),
	}
}

// EstimateFor is the convenience the limiter calls: resolve the rate for a
// candidate target from a pinned table, then estimate against it.
//
// A missing price row yields an unpriced estimate rather than an error, because
// this runs on the request path and metering must never fail a request
// (04 §2.9). The limiter sees a zero cost estimate and can apply its own
// fail-closed posture for hard ceilings (09 §7) — that decision is the
// limiter's, not the meter's.
func (e Estimator) EstimateFor(t *Table, provider, model string, at time.Time, req *canonical.Request) Estimate {
	rate, ok := t.Lookup(provider, model, at)
	if !ok {
		in := e.InputTokens(req)
		out, basis := e.OutputTokens(req)
		return Estimate{
			InputTokens:    in,
			OutputTokens:   out,
			OutputBasis:    basis,
			Currency:       t.Currency(),
			PricingVersion: t.Version(),
		}
	}
	return e.Estimate(req, rate, t.Version())
}

// Settlement is the post-call figure the rate limiter settles a reservation
// against (09 §3.1, 15 §7.2).
//
// It is DERIVED from the metering record rather than computed independently, so
// the number the limiter settles against, the number on the dashboard, and the
// number finance sees are the same number computed once (13 §7.1). Divergent
// cost figures across systems is itself a class of incident this forecloses.
type Settlement struct {
	RequestID string
	Principal Principal

	EstimatedTokens int
	ActualTokens    int
	EstimatedCost   Money
	ActualCost      Money
	Currency        string

	// Source lets the limiter weigh how much to trust the actual: settling a
	// hard cost ceiling against an estimated figure is a different act than
	// settling against a provider-reported one.
	Source UsageSource

	// Final is false while a stream is still accruing, which is what lets the
	// limiter settle per chunk rather than only at end-of-stream (09 §3.4).
	Final bool
}

// TokenDelta is actual − estimate: positive means the reservation under-reserved
// and the limiter must charge the difference; negative means it over-reserved
// and must refund it (09 §3.1).
func (s Settlement) TokenDelta() int { return s.ActualTokens - s.EstimatedTokens }

// CostDelta is the same difference in currency.
func (s Settlement) CostDelta() Money { return s.ActualCost - s.EstimatedCost }

// LedgerOptions configures a per-request ledger.
type LedgerOptions struct {
	RequestID    string
	Principal    Principal
	LogicalModel string

	// Table is the price table PINNED for this request's whole lifetime. Pinning
	// is what keeps a mid-request rate-card swap from pricing two attempts of
	// one request under two versions (see Store).
	Table *Table

	// CacheOutcome is the cache stage's decision, stamped on every record so
	// cache-hit rate and cache savings are queryable (§6.1).
	CacheOutcome CacheOutcome

	// PolicyVersion is the config snapshot version that governed this request.
	PolicyVersion int64

	// Now and NewRecordID are injectable so tests are deterministic.
	Now         func() time.Time
	NewRecordID func() string
}

// Ledger accumulates the metering records for ONE inbound request (15 §2.2).
//
// It is per-request in-memory state with the same lifetime as the request
// context — created at ingress, discarded at egress, never shared between
// requests and never persisted here (04 §3, ADR-0002). Emission to a durable
// sink is the Emitter's job, off the hot path.
//
// It is mutex-guarded because a streaming request accrues output tokens from the
// pump goroutine while the request goroutine may be closing the attempt
// (10 §3): the accrual and the finalization genuinely race, and losing that race
// would lose the tail of a cancelled stream's tokens — the exact leak §3.3
// exists to close.
type Ledger struct {
	mu   sync.Mutex
	opts LedgerOptions

	attempts int
	records  []Record
}

// NewLedger opens a ledger for one request.
func NewLedger(opts LedgerOptions) *Ledger {
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewRecordID == nil {
		opts.NewRecordID = newRecordID
	}
	if opts.CacheOutcome == "" {
		opts.CacheOutcome = CacheMiss
	}
	if opts.Table == nil {
		// A missing table must not panic on the request path. Substituting an
		// EMPTY table rather than the seeded one is deliberate: every record
		// then comes out BasisUnpriced with a legibly wrong pricing version, so
		// the misconfiguration is obvious in the data. Silently pricing at rates
		// nobody configured would be the worse failure — a plausible number is
		// harder to catch than an absent one.
		opts.Table = unconfiguredTable()
	}
	return &Ledger{opts: opts}
}

// unconfiguredTable is the fail-open stand-in for a ledger opened with no price
// table. Its version is chosen to be unmistakable in a record.
func unconfiguredTable() *Table {
	t, err := NewTable("unconfigured", time.Time{}, "USD", nil)
	if err != nil {
		panic("cost: malformed fallback price table: " + err.Error())
	}
	return t
}

// AttemptSpec describes the provider attempt about to be made.
type AttemptSpec struct {
	Provider string
	Model    string
	Reason   RoutingReason

	// Estimate is the pre-call figure this attempt was admitted against. It is
	// carried onto the record unchanged so estimation error stays measurable
	// (§2.3) even when failover moved the attempt to a different model.
	Estimate Estimate

	// Unit overrides the token basis for a non-token-priced call (§4.3).
	Unit Unit

	// StartedAt overrides the attempt's start instant. Leave zero to use now.
	StartedAt time.Time
}

// Attempt opens accounting for one provider attempt.
//
// It never returns an error. Metering assembles a record for whatever happened;
// it does not get to reject an attempt, and a pricing problem degrades the record
// (BasisUnpriced) rather than the request (04 §2.9).
func (l *Ledger) Attempt(spec AttemptSpec) *Attempt {
	l.mu.Lock()
	defer l.mu.Unlock()

	l.attempts++
	start := spec.StartedAt
	if start.IsZero() {
		start = l.opts.Now()
	}
	unit := spec.Unit
	if unit == "" {
		unit = UnitToken
	}

	a := &Attempt{
		ledger: l,
		number: l.attempts,
		spec:   spec,
		unit:   unit,
		start:  start,
	}

	// The rate is resolved at the attempt's START instant, not at its end: §4.2
	// prices a record by the row in effect at timestamp_start, so a rate card
	// that changes while a long stream is in flight does not re-price the stream
	// it was already generating.
	if rate, ok := l.opts.Table.Lookup(spec.Provider, spec.Model, start); ok {
		a.rate = rate
		a.priced = true
	}
	return a
}

// Records returns a copy of every record closed so far.
func (l *Ledger) Records() []Record {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Record(nil), l.records...)
}

// Total is the request's cost: the sum over its attempts (§2.2).
func (l *Ledger) Total() Money {
	l.mu.Lock()
	defer l.mu.Unlock()
	return RequestCost(l.records)
}

// CacheHitSpec describes a request served entirely from cache.
type CacheHitSpec struct {
	// Provider and Model are the target the request WOULD have hit. They are
	// required: without them there is no rate to price the counterfactual
	// against, and §6.1's avoided_cost becomes an assertion rather than a
	// measurement.
	Provider string
	Model    string

	// InputTokens and OutputTokens are the token counts of the response the
	// cache served. Pricing them against the rate above is what turns
	// "near-zero cost" into a quantified saving (FR-COST-005).
	InputTokens  int
	OutputTokens int

	// GatewayCost is the gateway's own compute/embedding cost for the hit —
	// real, but small (§6.1). Recorded rather than assumed zero so the savings
	// figure is net.
	GatewayCost Money

	LatencyMS int64
}

// CacheHit closes a record for a request the cache served without a provider
// call (§6.1).
//
// AttemptNumber is 0 because no provider attempt happened, which is the whole
// point of a hit; §2.1's numbering starts at 1 for the first *try*. A query
// separating productive from avoided spend keys on that plus CacheOutcome. The
// usage source is provider-reported because the token counts belong to the
// cached response, whose usage the provider reported when it was first generated.
func (l *Ledger) CacheHit(spec CacheHitSpec, outcome CacheOutcome) Record {
	l.mu.Lock()
	defer l.mu.Unlock()

	now := l.opts.Now()
	rec := Record{
		RecordID:         l.opts.NewRecordID(),
		RequestID:        l.opts.RequestID,
		TimestampStart:   now,
		TimestampEnd:     now,
		Principal:        l.opts.Principal,
		LogicalModel:     l.opts.LogicalModel,
		PhysicalProvider: spec.Provider,
		PhysicalModel:    spec.Model,
		RoutingReason:    RoutingPrimary,
		InputTokens:      spec.InputTokens,
		OutputTokens:     spec.OutputTokens,
		BillingUnit:      UnitToken,
		CacheOutcome:     outcome,
		PricingVersion:   l.opts.Table.Version(),
		Currency:         l.opts.Table.Currency(),
		ActualCost:       spec.GatewayCost,
		Basis:            BasisUnpriced,
		UsageSource:      SourceProviderReported,
		AttemptNumber:    0,
		AttemptOutcome:   OutcomeSuccess,
		LatencyMS:        spec.LatencyMS,
		IsTerminal:       true,
		PolicyVersion:    l.opts.PolicyVersion,
	}

	if rate, ok := l.opts.Table.Lookup(spec.Provider, spec.Model, now); ok {
		rec.Basis = rate.Basis
		rec.PriceSnapshot = rate.Snapshot(l.opts.Table.Version())
		rec.AvoidedCost = rate.TokenCost(spec.InputTokens, spec.OutputTokens, 0)
	}

	l.records = append(l.records, rec)
	return rec
}

// Attempt is the accounting state of one provider attempt.
//
// It implements §3's two moments — estimate pre-call, reconcile post-call — plus
// §3.3's per-chunk accumulation for streams, where there is no single
// end-of-call usage event to wait for.
type Attempt struct {
	ledger *Ledger
	number int
	spec   AttemptSpec
	unit   Unit
	start  time.Time

	rate   Rate
	priced bool

	// Provider-reported counts. Pointers distinguish "the provider has not told
	// us yet" from "the provider reported zero" — the same distinction the
	// canonical request makes for optional parameters, and for the same reason:
	// conflating them here would let a message-start snapshot that carries only
	// input tokens erase a locally-counted output tally.
	reportedIn     *int
	reportedOut    *int
	reportedCached *int

	// accruedOut is the gateway's own running tally over stream chunks (§3.3).
	// It is what makes a cancelled stream's cost visible.
	accruedOut int

	// wastedOut counts output tokens accrued AFTER the cancel point (10 §5.4).
	wastedOut  int
	cancelled  bool
	billedUnit int

	baseline Money
	avoided  Money

	// closed and record make Close idempotent. The close path is reached from
	// both normal completion and cancellation handling, and a double emit would
	// double-count spend.
	closed bool
	record Record
}

// Number is this attempt's 1-based position in the request (§2.1).
func (a *Attempt) Number() int { return a.number }

// Rate returns the rate this attempt is priced at, and whether a row matched.
func (a *Attempt) Rate() (Rate, bool) { return a.rate, a.priced }

// AccrueOutput adds locally-counted output tokens as a stream flows (§3.3).
//
// Streaming has no single end-of-call usage event, so cost must accumulate as
// the stream flows or a cancelled stream looks free. This is the counter that
// makes streaming cancellation measurable, and measurement is the precondition
// for reducing it. Tokens accrued after MarkCancelled are additionally counted
// as wasted (10 §5.4): the provider generated and billed them after we asked it
// to stop.
func (a *Attempt) AccrueOutput(delta int) {
	if delta <= 0 {
		return
	}
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	if a.closed {
		return
	}
	a.accruedOut += delta
	if a.cancelled {
		a.wastedOut += delta
	}
}

// AccrueUnits adds non-token billable units for a per-request/per-image/
// per-second basis (§4.3).
func (a *Attempt) AccrueUnits(delta int) {
	if delta <= 0 {
		return
	}
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	if !a.closed {
		a.billedUnit += delta
	}
}

// ObserveUsage folds in a CUMULATIVE usage snapshot that is not yet terminal —
// a provider's incremental usage event, or a message-start frame carrying input
// tokens before any output exists (10 §6.2).
//
// A zero dimension here means "not reported yet", NOT "reported zero", because
// providers reveal input and output on different schedules and an early snapshot
// that carries input alone must not wipe out a locally-counted output tally.
// ObserveFinalUsage is the call for a terminal snapshot, where zero IS a report.
func (a *Attempt) ObserveUsage(u canonical.Usage, source UsageSource) {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	if a.closed || source != SourceProviderReported {
		// A gateway-counted "usage" snapshot adds nothing AccrueOutput has not
		// already recorded, and admitting it here would let an estimate be
		// stored in a provider-reported slot (06 §4.1).
		return
	}
	if u.PromptTokens > 0 {
		a.reportedIn = intPtr(u.PromptTokens)
	}
	if u.CompletionTokens > 0 {
		a.reportedOut = intPtr(u.CompletionTokens)
	}
	if u.CachedTokens > 0 {
		a.reportedCached = intPtr(u.CachedTokens)
	}
}

// ObserveFinalUsage folds in the provider's terminal, authoritative usage
// snapshot: the reconciliation of §3.4, where the running estimate is replaced
// by truth.
//
// Unlike ObserveUsage, a zero here is a report of zero — the terminal usage of
// 10 §2.4 is authoritative and is what billing settles against, so a genuine
// zero-output completion must be recorded as such rather than falling back to a
// locally-counted tally.
func (a *Attempt) ObserveFinalUsage(u canonical.Usage) {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	if a.closed {
		return
	}
	a.reportedIn = intPtr(u.PromptTokens)
	a.reportedOut = intPtr(u.CompletionTokens)
	a.reportedCached = intPtr(u.CachedTokens)
}

// MarkCancelled records the instant the gateway asked the upstream to stop
// (10 §5.2).
//
// It does not zero anything. Cancellation does not make already-generated tokens
// free (05 §7.4): the tokens were produced and will be billed, and the record
// must say so or cancelled-stream waste becomes invisible exactly as in
// Scenario D. What it changes is that further accrual is additionally counted as
// wasted, which is what turns a provider's cancellation lag into a comparable
// number (10 §5.4).
func (a *Attempt) MarkCancelled() {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	a.cancelled = true
}

// SetBaselineCost records the counterfactual for routing savings (§6.2): what
// this attempt's actual tokens would have cost on the configured baseline model.
func (a *Attempt) SetBaselineCost(m Money) {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	a.baseline = m
}

// SetAvoidedCost records a cost this attempt did not incur (§6.1) — used when a
// provider-side prompt cache or a partial gateway hit avoided billable work that
// an attempt nonetheless made.
func (a *Attempt) SetAvoidedCost(m Money) {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	a.avoided = m
}

// Progress reports the running figures mid-attempt, for the intermediate `usage`
// events of 05 §7.3 and for the limiter's per-chunk settlement (09 §3.4).
//
// Final is false: these numbers are progress, not truth.
func (a *Attempt) Progress() Settlement {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	in, out, cached, source := a.resolveLocked()
	return Settlement{
		RequestID:       a.ledger.opts.RequestID,
		Principal:       a.ledger.opts.Principal,
		EstimatedTokens: a.spec.Estimate.InputTokens + a.spec.Estimate.OutputTokens,
		ActualTokens:    in + out + cached,
		EstimatedCost:   a.spec.Estimate.Cost,
		ActualCost:      a.costLocked(in, out, cached),
		Currency:        a.currencyLocked(),
		Source:          source,
		Final:           false,
	}
}

// Close finalizes the attempt and appends its immutable record (§2). A second
// call returns the same record rather than appending a duplicate.
func (a *Attempt) Close(outcome Outcome, isTerminal bool) Record {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()

	if a.closed {
		return a.record
	}
	a.closed = true

	in, out, cached, source := a.resolveLocked()
	end := a.ledger.opts.Now()

	rec := Record{
		RecordID:           a.ledger.opts.NewRecordID(),
		RequestID:          a.ledger.opts.RequestID,
		TimestampStart:     a.start,
		TimestampEnd:       end,
		Principal:          a.ledger.opts.Principal,
		LogicalModel:       a.ledger.opts.LogicalModel,
		PhysicalProvider:   a.spec.Provider,
		PhysicalModel:      a.spec.Model,
		RoutingReason:      a.spec.Reason,
		InputTokens:        in,
		OutputTokens:       out,
		CachedTokens:       cached,
		WastedOutputTokens: a.wastedOut,
		BillingUnit:        a.unit,
		BilledUnits:        a.billedUnit,
		CacheOutcome:       a.ledger.opts.CacheOutcome,
		PricingVersion:     a.ledger.opts.Table.Version(),
		EstimatedCost:      a.spec.Estimate.Cost,
		ActualCost:         a.costLocked(in, out, cached),
		AvoidedCost:        a.avoided,
		BaselineCost:       a.baseline,
		Currency:           a.currencyLocked(),
		Basis:              BasisUnpriced,
		UsageSource:        source,
		AttemptNumber:      a.number,
		AttemptOutcome:     outcome,
		LatencyMS:          end.Sub(a.start).Milliseconds(),
		IsTerminal:         isTerminal,
		PolicyVersion:      a.ledger.opts.PolicyVersion,
	}
	if a.priced {
		rec.Basis = a.rate.Basis
		rec.PriceSnapshot = a.rate.Snapshot(a.ledger.opts.Table.Version())
	}

	a.record = rec
	a.ledger.records = append(a.ledger.records, rec)
	return rec
}

// resolveLocked applies the provenance precedence that keeps an estimate from
// ever being presented as provider-reported (06 §4.1).
//
// Per dimension: a provider report wins; else the gateway's own tally; else the
// pre-call estimate. The record's single UsageSource is the WEAKEST provenance
// among the dimensions actually used, so a record whose input came from the
// provider and whose output was counted locally is labelled gateway_counted —
// never provider_reported. Over-claiming provenance on a mixed record is exactly
// the error that would make the §3.4 estimation-error metric lie.
func (a *Attempt) resolveLocked() (in, out, cached int, source UsageSource) {
	source = SourceProviderReported

	weaken := func(s UsageSource) {
		switch {
		case source == SourceEstimated || s == SourceEstimated:
			source = SourceEstimated
		case s == SourceGatewayCounted:
			source = SourceGatewayCounted
		}
	}

	switch {
	case a.reportedIn != nil:
		in = *a.reportedIn
	default:
		// The prompt was transmitted, so its tokens were plausibly billed even
		// on a failed attempt — but the gateway cannot know whether the provider
		// got far enough to charge. It records the estimate and labels the
		// record `estimated` so a downstream consumer can discount it, rather
		// than choosing between silently over-counting and silently dropping a
		// real cost.
		in = a.spec.Estimate.InputTokens
		weaken(SourceEstimated)
	}

	switch {
	case a.reportedOut != nil:
		out = *a.reportedOut
	default:
		// The locally-accrued tally, which is zero when nothing streamed. Zero
		// here is a real measurement — no output was observed — not a guess,
		// which is why this is `gateway_counted` and not `estimated`.
		out = a.accruedOut
		weaken(SourceGatewayCounted)
	}

	if a.reportedCached != nil {
		cached = *a.reportedCached
	}
	return in, out, cached, source
}

func (a *Attempt) costLocked(in, out, cached int) Money {
	if !a.priced {
		return 0
	}
	return a.rate.Cost(in, out, cached, a.billedUnit)
}

func (a *Attempt) currencyLocked() string {
	if a.priced && a.rate.Currency != "" {
		return a.rate.Currency
	}
	return a.ledger.opts.Table.Currency()
}

// Settlement is the attempt's final figure for the limiter, carrying the
// estimate the reservation was taken against so the delta of 09 §3.1 is
// computable from one value.
func (a *Attempt) Settlement() Settlement {
	a.ledger.mu.Lock()
	defer a.ledger.mu.Unlock()
	in, out, cached, source := a.resolveLocked()
	return Settlement{
		RequestID:       a.ledger.opts.RequestID,
		Principal:       a.ledger.opts.Principal,
		EstimatedTokens: a.spec.Estimate.InputTokens + a.spec.Estimate.OutputTokens,
		ActualTokens:    in + out + cached,
		EstimatedCost:   a.spec.Estimate.Cost,
		ActualCost:      a.costLocked(in, out, cached),
		Currency:        a.currencyLocked(),
		Source:          source,
		Final:           a.closed,
	}
}

func intPtr(v int) *int { return &v }

// newRecordID generates a record identifier.
//
// A failure of the entropy source must not fail a request (metering is
// best-effort, 04 §2.9), so it degrades to a value that is still unique enough
// to correlate within a process — the same posture obs.NewRequestID takes for
// the same reason.
func newRecordID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "rec_fallback_" + strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return "rec_" + hex.EncodeToString(b[:])
}
