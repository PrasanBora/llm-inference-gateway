package cost

import (
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func canonicalUsage(in, out, cached int) canonical.Usage {
	return canonical.Usage{
		PromptTokens:     in,
		CompletionTokens: out,
		TotalTokens:      in + out,
		CachedTokens:     cached,
	}
}

func testPrincipal() Principal {
	return Principal{Org: "acme", Team: "support", Product: "chatbot",
		Environment: "prod", KeyID: "key-1"}
}

// clock advances a fixed amount on every read, so latency and ordering are
// deterministic without sleeping.
type clock struct {
	now  time.Time
	step time.Duration
}

func (c *clock) Now() time.Time {
	t := c.now
	c.now = c.now.Add(c.step)
	return t
}

func newTestLedger(t *testing.T, table *Table) (*Ledger, *clock) {
	t.Helper()
	c := &clock{now: jan.AddDate(0, 1, 0), step: 250 * time.Millisecond}
	return NewLedger(LedgerOptions{
		RequestID:     "req_1",
		Principal:     testPrincipal(),
		LogicalModel:  "chat-default",
		Table:         table,
		CacheOutcome:  CacheMiss,
		PolicyVersion: 7,
		Now:           c.Now,
	}), c
}

func TestEstimatorProducesACheapPreCallFigure(t *testing.T) {
	e := DefaultEstimator()

	// The pre-normalization entry point the limiter uses (04 §2.3): it has the
	// body's length and nothing else.
	if got := e.InputTokensForSize(4000); got != 1000 {
		t.Errorf("InputTokensForSize(4000) = %d, want 1000", got)
	}
	// An estimate of zero would admit a request against no reservation at all.
	if got := e.InputTokensForSize(0); got != 1 {
		t.Errorf("InputTokensForSize(0) = %d, want a floor of 1", got)
	}

	// max_tokens is a hard ceiling and therefore never an under-estimate, which
	// is what a hard cost cap needs (09 §3.3).
	max := 128
	req := &canonical.Request{
		Messages:  []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hello")}},
		MaxTokens: &max,
	}
	out, basis := e.OutputTokens(req)
	if out != 128 || basis != BasisMaxTokens {
		t.Errorf("OutputTokens = (%d, %s), want (128, %s)", out, basis, BasisMaxTokens)
	}

	// Without one, the configured prior applies and says so.
	req.MaxTokens = nil
	out, basis = e.OutputTokens(req)
	if out != e.OutputPriorTokens || basis != BasisPrior {
		t.Errorf("OutputTokens = (%d, %s), want (%d, %s)", out, basis, e.OutputPriorTokens, BasisPrior)
	}
}

func TestEstimatorCountsToolDeclarationsAsBillableInput(t *testing.T) {
	// Tool/function definitions are billable input on every provider this
	// gateway speaks to (§3.2); omitting them systematically under-estimates
	// every tool-calling workload.
	e := DefaultEstimator()
	msg := canonical.Message{Role: canonical.RoleUser, Content: canonical.TextContent("what is the weather")}

	plain := e.InputTokens(&canonical.Request{Messages: []canonical.Message{msg}})
	withTools := e.InputTokens(&canonical.Request{
		Messages: []canonical.Message{msg},
		Tools: []canonical.Tool{{Type: "function", Function: canonical.ToolFunction{
			Name:        "get_weather",
			Description: "Look up the current weather for a location.",
			Parameters:  []byte(`{"type":"object","properties":{"location":{"type":"string"}}}`),
		}}},
	})
	if withTools <= plain {
		t.Errorf("estimate with tools (%d) is not larger than without (%d)", withTools, plain)
	}
}

// TestReconcileYieldsTheActualNotTheEstimate is the §3.4 reconciliation: the
// record must carry what the call turned out to cost, while retaining the
// estimate so estimation error stays measurable (§2.3).
func TestReconcileYieldsTheActualNotTheEstimate(t *testing.T) {
	table := SeedTable()
	rate, ok := table.Lookup("anthropic", "claude-sonnet-5", time.Time{})
	if !ok {
		t.Fatal("no seeded sonnet rate")
	}

	max := 512
	req := &canonical.Request{
		Messages:  []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("summarize this")}},
		MaxTokens: &max,
	}
	est := DefaultEstimator().Estimate(req, rate, table.Version())
	if est.OutputTokens != 512 {
		t.Fatalf("estimate reserved %d output tokens, want the declared 512", est.OutputTokens)
	}

	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{
		Provider: "anthropic", Model: "claude-sonnet-5",
		Reason: RoutingPrimary, Estimate: est,
	})

	// The provider reports the truth, which is nothing like the estimate.
	attempt.ObserveFinalUsage(canonicalUsage(86, 24, 0))
	rec := attempt.Close(OutcomeSuccess, true)

	if rec.InputTokens != 86 || rec.OutputTokens != 24 {
		t.Errorf("record tokens = %d in / %d out, want the reported 86 / 24",
			rec.InputTokens, rec.OutputTokens)
	}
	if want := rate.TokenCost(86, 24, 0); rec.ActualCost != want {
		t.Errorf("ActualCost = %s, want the reported usage priced at %s", rec.ActualCost, want)
	}
	if rec.EstimatedCost != est.Cost {
		t.Errorf("EstimatedCost = %s, want the pre-call %s retained", rec.EstimatedCost, est.Cost)
	}
	if rec.ActualCost == rec.EstimatedCost {
		t.Fatal("actual and estimate are identical; the test cannot distinguish them")
	}
	if rec.ActualCost >= rec.EstimatedCost {
		t.Errorf("ActualCost %s >= EstimatedCost %s; the estimate over-reserved here "+
			"and the record must show the smaller actual", rec.ActualCost, rec.EstimatedCost)
	}
	// The estimate must never masquerade as provider-reported (06 §4.1).
	if rec.UsageSource != SourceProviderReported {
		t.Errorf("UsageSource = %q, want %q when every count came from the provider",
			rec.UsageSource, SourceProviderReported)
	}
	if rec.EstimationError() != rec.ActualCost-rec.EstimatedCost {
		t.Error("EstimationError does not equal actual − estimate")
	}
	if rec.PolicyVersion != 7 {
		t.Errorf("PolicyVersion = %d, want the snapshot version 7", rec.PolicyVersion)
	}

	// The limiter's settle figure derives from the same numbers, so the meter and
	// the limiter can never disagree about what the request consumed (§7.2).
	s := attempt.Settlement()
	if s.ActualTokens != 110 {
		t.Errorf("Settlement.ActualTokens = %d, want 110", s.ActualTokens)
	}
	if s.EstimatedTokens != est.InputTokens+est.OutputTokens {
		t.Errorf("Settlement.EstimatedTokens = %d, want %d",
			s.EstimatedTokens, est.InputTokens+est.OutputTokens)
	}
	if s.TokenDelta() != 110-s.EstimatedTokens {
		t.Error("Settlement.TokenDelta is not actual − estimate")
	}
	if !s.Final {
		t.Error("Settlement.Final is false after Close; the limiter would never settle")
	}
}

func TestAnEstimateIsNeverPresentedAsProviderReported(t *testing.T) {
	// The provenance ladder of resolveLocked: a mixed record takes the WEAKEST
	// provenance among the dimensions it used, because over-claiming would make
	// the §3.4 estimation-error metric lie.
	table := SeedTable()

	for _, tc := range []struct {
		name    string
		observe func(*Attempt)
		want    UsageSource
	}{
		{
			name:    "nothing reported at all",
			observe: func(*Attempt) {},
			want:    SourceEstimated,
		},
		{
			name:    "input reported, output counted locally",
			observe: func(a *Attempt) { a.ObserveUsage(canonicalUsage(86, 0, 0), SourceProviderReported); a.AccrueOutput(7) },
			want:    SourceGatewayCounted,
		},
		{
			name:    "everything reported",
			observe: func(a *Attempt) { a.ObserveFinalUsage(canonicalUsage(86, 24, 0)) },
			want:    SourceProviderReported,
		},
		{
			// A gateway-counted "usage" snapshot must not be admitted into a
			// provider-reported slot.
			name:    "a gateway-estimated usage snapshot is not a report",
			observe: func(a *Attempt) { a.ObserveUsage(canonicalUsage(86, 24, 0), SourceGatewayCounted) },
			want:    SourceEstimated,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger, _ := newTestLedger(t, table)
			attempt := ledger.Attempt(AttemptSpec{
				Provider: "anthropic", Model: "claude-sonnet-5",
				Estimate: Estimate{InputTokens: 100, OutputTokens: 512},
			})
			tc.observe(attempt)
			rec := attempt.Close(OutcomeSuccess, true)
			if rec.UsageSource != tc.want {
				t.Errorf("UsageSource = %q, want %q", rec.UsageSource, tc.want)
			}
		})
	}
}

// TestCancelledStreamStillAccountsTheTokensItConsumed is 05 §7.4 and 15 §3.3:
// cancellation does not make already-generated tokens free.
func TestCancelledStreamStillAccountsTheTokensItConsumed(t *testing.T) {
	table := SeedTable()
	rate, _ := table.Lookup("anthropic", "claude-sonnet-5", time.Time{})

	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{
		Provider: "anthropic", Model: "claude-sonnet-5", Reason: RoutingPrimary,
		Estimate: Estimate{InputTokens: 100, OutputTokens: 512,
			Cost: rate.TokenCost(100, 512, 0), Currency: "USD"},
	})

	// The provider's stream opens and reports its input count up front, before
	// any output exists (10 §6.2).
	attempt.ObserveUsage(canonicalUsage(1240, 0, 0), SourceProviderReported)

	// Tokens flow. §3.3: increment a running counter per chunk.
	for i := 0; i < 5; i++ {
		attempt.AccrueOutput(8)
	}

	// The client disconnects. Nothing is zeroed.
	attempt.MarkCancelled()

	// The provider lags before honoring the cancel, and keeps billing (10 §5.4).
	attempt.AccrueOutput(6)

	rec := attempt.Close(OutcomeCancelled, true)

	if rec.InputTokens != 1240 {
		t.Errorf("InputTokens = %d, want the 1240 the prompt actually consumed; "+
			"a cancelled stream still paid for its input (05 §7.4)", rec.InputTokens)
	}
	if rec.OutputTokens != 46 {
		t.Errorf("OutputTokens = %d, want the 46 accrued up to and past the cancel point", rec.OutputTokens)
	}
	if rec.WastedOutputTokens != 6 {
		t.Errorf("WastedOutputTokens = %d, want the 6 generated after the cancel point (10 §5.4)",
			rec.WastedOutputTokens)
	}
	if want := rate.TokenCost(1240, 46, 0); rec.ActualCost != want {
		t.Errorf("ActualCost = %s, want %s", rec.ActualCost, want)
	}
	if rec.ActualCost == 0 {
		t.Fatal("a cancelled stream was accounted as free; this is the Scenario D leak")
	}
	if rec.AttemptOutcome != OutcomeCancelled {
		t.Errorf("AttemptOutcome = %q, want %q — a cancel is not an error and must "+
			"not be reported as one", rec.AttemptOutcome, OutcomeCancelled)
	}
	// Input came from the provider, output from our own tally: gateway_counted,
	// never provider_reported.
	if rec.UsageSource != SourceGatewayCounted {
		t.Errorf("UsageSource = %q, want %q", rec.UsageSource, SourceGatewayCounted)
	}
}

func TestStreamAccrualIsSupersededByTheTerminalUsage(t *testing.T) {
	// §3.3 step 2: on normal completion the provider's terminal usage message
	// reconciles the running count to the authoritative figure.
	table := SeedTable()
	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{Provider: "anthropic", Model: "claude-sonnet-5"})

	attempt.AccrueOutput(40) // our local tally, tokenizer-approximate
	attempt.ObserveFinalUsage(canonicalUsage(86, 37, 0))
	rec := attempt.Close(OutcomeSuccess, true)

	if rec.OutputTokens != 37 {
		t.Errorf("OutputTokens = %d, want the provider's authoritative 37, not our tally of 40",
			rec.OutputTokens)
	}
	if rec.UsageSource != SourceProviderReported {
		t.Errorf("UsageSource = %q, want %q once the terminal usage landed",
			rec.UsageSource, SourceProviderReported)
	}
}

func TestATerminalZeroOutputIsAReportNotAnAbsence(t *testing.T) {
	// ObserveUsage treats zero as "not yet"; ObserveFinalUsage must treat it as a
	// report, or a genuine empty completion would fall back to a stale tally.
	table := SeedTable()
	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{Provider: "anthropic", Model: "claude-sonnet-5"})

	attempt.AccrueOutput(3)
	attempt.ObserveFinalUsage(canonicalUsage(86, 0, 0))
	rec := attempt.Close(OutcomeSuccess, true)

	if rec.OutputTokens != 0 {
		t.Errorf("OutputTokens = %d, want the reported 0", rec.OutputTokens)
	}
}

func TestProviderCachedTokensArePricedAtTheCachedRate(t *testing.T) {
	// §3.2: where a provider exposes prompt-cache hits, those tokens bill at a
	// reduced rate, and the discount must be modeled rather than lost.
	table := SeedTable()
	rate, _ := table.Lookup("anthropic", "claude-sonnet-5", time.Time{})

	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{Provider: "anthropic", Model: "claude-sonnet-5"})
	attempt.ObserveFinalUsage(canonicalUsage(100, 50, 900))
	rec := attempt.Close(OutcomeSuccess, true)

	if rec.CachedTokens != 900 {
		t.Errorf("CachedTokens = %d, want 900", rec.CachedTokens)
	}
	// 900 cached tokens must cost a tenth of what 900 fresh input tokens would.
	discounted := rate.TokenCost(100, 50, 900)
	undiscounted := rate.TokenCost(1000, 50, 0)
	if discounted >= undiscounted {
		t.Errorf("cached tokens cost %s but fresh input costs %s; the discount was lost",
			discounted, undiscounted)
	}
	if rec.ActualCost != discounted {
		t.Errorf("ActualCost = %s, want %s", rec.ActualCost, discounted)
	}
	if rec.TotalTokens() != 1050 {
		t.Errorf("TotalTokens = %d, want 1050 (input + output + cached)", rec.TotalTokens())
	}
}

// TestFailoverProducesOneRecordPerAttempt is §2.2: the metering unit is the
// attempt, so a request that strikes two providers emits two records and the
// request's cost is their sum.
func TestFailoverProducesOneRecordPerAttempt(t *testing.T) {
	table := SeedTable()
	sonnet, _ := table.Lookup("anthropic", "claude-sonnet-5", time.Time{})
	opus, _ := table.Lookup("anthropic", "claude-opus-5", time.Time{})

	ledger, _ := newTestLedger(t, table)
	est := Estimate{InputTokens: 1000, OutputTokens: 512,
		Cost: sonnet.TokenCost(1000, 512, 0), Currency: "USD"}

	// Attempt 1: the provider streams 400 tokens and then times out. Those
	// tokens were generated and are billed for an answer nobody saw.
	first := ledger.Attempt(AttemptSpec{
		Provider: "anthropic", Model: "claude-sonnet-5",
		Reason: RoutingPrimary, Estimate: est,
	})
	first.ObserveUsage(canonicalUsage(1000, 0, 0), SourceProviderReported)
	first.AccrueOutput(400)
	rec1 := first.Close(OutcomeTimeout, false)

	// Attempt 2: failover to a different model, which succeeds.
	second := ledger.Attempt(AttemptSpec{
		Provider: "anthropic", Model: "claude-opus-5",
		Reason: RoutingFailover, Estimate: est,
	})
	second.ObserveFinalUsage(canonicalUsage(1000, 300, 0))
	rec2 := second.Close(OutcomeSuccess, true)

	records := ledger.Records()
	if len(records) != 2 {
		t.Fatalf("ledger holds %d records, want one per attempt", len(records))
	}

	if rec1.AttemptNumber != 1 || rec2.AttemptNumber != 2 {
		t.Errorf("attempt numbers = %d, %d; want 1, 2", rec1.AttemptNumber, rec2.AttemptNumber)
	}
	if rec1.IsTerminal {
		t.Error("the timed-out attempt is marked terminal; it produced nothing the caller saw")
	}
	if !rec2.IsTerminal {
		t.Error("the successful attempt is not marked terminal")
	}
	if rec1.RequestID != rec2.RequestID {
		t.Error("the two attempts do not share a request id; they cannot be summed")
	}
	if rec1.RecordID == rec2.RecordID {
		t.Error("the two records share a record id; each emitted record must be unique")
	}

	// The discarded attempt is not free.
	if want := sonnet.TokenCost(1000, 400, 0); rec1.ActualCost != want {
		t.Errorf("the timed-out attempt cost %s, want %s — generated tokens are billed "+
			"even when the attempt is discarded (§2.2)", rec1.ActualCost, want)
	}
	// Each record is priced by ITS OWN target, not the first candidate's.
	if want := opus.TokenCost(1000, 300, 0); rec2.ActualCost != want {
		t.Errorf("the failover attempt cost %s, want it priced at the opus rate %s",
			rec2.ActualCost, want)
	}
	if rec1.PriceSnapshot == rec2.PriceSnapshot {
		t.Error("both records pin the same price row despite hitting different models")
	}
	// And the estimate is carried unchanged onto both, which is what makes the
	// failover's mispricing visible as estimation error rather than hidden.
	if rec2.EstimatedCost != est.Cost {
		t.Errorf("the failover record's estimate was rewritten to %s, want the "+
			"original %s retained (§2.3)", rec2.EstimatedCost, est.Cost)
	}

	if got, want := ledger.Total(), rec1.ActualCost+rec2.ActualCost; got != want {
		t.Errorf("request cost = %s, want the sum of its attempts %s", got, want)
	}
	if got := RequestCost(records); got != ledger.Total() {
		t.Errorf("RequestCost = %s, want %s", got, ledger.Total())
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	// The close path is reached from both normal completion and cancellation
	// handling; a double emit would double-count spend.
	table := SeedTable()
	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{Provider: "anthropic", Model: "claude-sonnet-5"})
	attempt.ObserveFinalUsage(canonicalUsage(10, 10, 0))

	first := attempt.Close(OutcomeSuccess, true)
	second := attempt.Close(OutcomeCancelled, false)

	if first.RecordID != second.RecordID {
		t.Error("a second Close appended a new record instead of returning the first")
	}
	if len(ledger.Records()) != 1 {
		t.Errorf("ledger holds %d records after two Closes, want 1", len(ledger.Records()))
	}
	// Accrual after close must not mutate a record that is already immutable.
	attempt.AccrueOutput(100)
	if ledger.Records()[0].OutputTokens != 10 {
		t.Error("accrual after Close mutated the emitted record")
	}
}

func TestALedgerWithNoPriceTableDegradesRatherThanPanics(t *testing.T) {
	// A misconfiguration must not panic on the request path — that would be an
	// outage caused by the telemetry meant to describe one (04 §2.9). The empty
	// stand-in makes the mistake legible in the data instead.
	ledger := NewLedger(LedgerOptions{RequestID: "req_1", Principal: testPrincipal()})
	attempt := ledger.Attempt(AttemptSpec{Provider: "anthropic", Model: "claude-sonnet-5"})
	attempt.ObserveFinalUsage(canonicalUsage(100, 50, 0))
	rec := attempt.Close(OutcomeSuccess, true)

	if rec.InputTokens != 100 || rec.OutputTokens != 50 {
		t.Errorf("token counts were lost: %d in / %d out", rec.InputTokens, rec.OutputTokens)
	}
	if rec.Basis != BasisUnpriced {
		t.Errorf("Basis = %q, want %q", rec.Basis, BasisUnpriced)
	}
	if rec.PricingVersion != "unconfigured" {
		t.Errorf("PricingVersion = %q, want an unmistakable marker, not a plausible "+
			"version nobody configured", rec.PricingVersion)
	}
}

func TestAMissingPriceRowLosesTheMoneyNotTheTokens(t *testing.T) {
	// Metering fails open (04 §2.9): an un-ingested price row must not cost the
	// gateway its token counts, and the record must say the figure is unpriced
	// rather than silently claim zero spend.
	table := SeedTable()
	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{Provider: "openai", Model: "gpt-4o"})
	attempt.ObserveFinalUsage(canonicalUsage(500, 200, 0))
	rec := attempt.Close(OutcomeSuccess, true)

	if rec.InputTokens != 500 || rec.OutputTokens != 200 {
		t.Errorf("token counts were lost: %d in / %d out", rec.InputTokens, rec.OutputTokens)
	}
	if rec.Basis != BasisUnpriced {
		t.Errorf("Basis = %q, want %q so a consumer never reads the zero as real spend",
			rec.Basis, BasisUnpriced)
	}
	if rec.ActualCost != 0 {
		t.Errorf("ActualCost = %s, want 0 when no price row matched", rec.ActualCost)
	}
	if rec.Currency != table.Currency() {
		t.Errorf("Currency = %q, want the table's %q", rec.Currency, table.Currency())
	}
}

func TestCacheHitRecordsTheAvoidedCost(t *testing.T) {
	// §6.1 / FR-COST-005: "near-zero cost" is only a saving if the record says
	// what the call would have cost.
	table := SeedTable()
	rate, _ := table.Lookup("anthropic", "claude-opus-5", time.Time{})

	ledger, _ := newTestLedger(t, table)
	rec := ledger.CacheHit(CacheHitSpec{
		Provider: "anthropic", Model: "claude-opus-5",
		InputTokens: 2000, OutputTokens: 800,
		GatewayCost: 5, LatencyMS: 4,
	}, CacheExactHit)

	if want := rate.TokenCost(2000, 800, 0); rec.AvoidedCost != want {
		t.Errorf("AvoidedCost = %s, want the counterfactual %s", rec.AvoidedCost, want)
	}
	if rec.ActualCost != 5 {
		t.Errorf("ActualCost = %s, want the gateway's own small cost, not zero", rec.ActualCost)
	}
	if rec.AttemptNumber != 0 {
		t.Errorf("AttemptNumber = %d, want 0: no provider attempt was made", rec.AttemptNumber)
	}
	if rec.CacheOutcome != CacheExactHit {
		t.Errorf("CacheOutcome = %q, want %q", rec.CacheOutcome, CacheExactHit)
	}
	if rec.PriceSnapshot == "" {
		t.Error("the hit did not pin the price row its counterfactual was computed " +
			"from; the saving would not be reproducible (§6.3)")
	}
}

func TestConcurrentAccrualAndCloseDoNotRace(t *testing.T) {
	// A streaming request accrues from the pump goroutine while the request
	// goroutine finalizes (10 §3). Losing that race would lose the tail of a
	// cancelled stream's tokens.
	table := SeedTable()
	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{Provider: "anthropic", Model: "claude-sonnet-5"})

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				attempt.AccrueOutput(1)
				_ = attempt.Progress()
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		attempt.MarkCancelled()
		attempt.Close(OutcomeCancelled, true)
	}()
	wg.Wait()

	if n := len(ledger.Records()); n != 1 {
		t.Errorf("ledger holds %d records, want exactly 1", n)
	}
}

func TestProgressIsMarkedNonFinal(t *testing.T) {
	// The intermediate usage events of 05 §7.3 and the limiter's per-chunk
	// settlement (09 §3.4) both need running figures that do not claim to be
	// truth.
	table := SeedTable()
	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{
		Provider: "anthropic", Model: "claude-sonnet-5",
		Estimate: Estimate{InputTokens: 100, OutputTokens: 200},
	})
	attempt.ObserveUsage(canonicalUsage(96, 0, 0), SourceProviderReported)
	attempt.AccrueOutput(12)

	p := attempt.Progress()
	if p.Final {
		t.Error("Progress reported Final; mid-stream figures are progress, not truth")
	}
	if p.ActualTokens != 108 {
		t.Errorf("Progress.ActualTokens = %d, want 96 + 12", p.ActualTokens)
	}
	if p.Source != SourceGatewayCounted {
		t.Errorf("Progress.Source = %q, want %q", p.Source, SourceGatewayCounted)
	}
}

func TestNonTokenUnitsAccrueOntoTheRecord(t *testing.T) {
	table, err := NewTable("v1", jan, "USD", []Rate{
		{Provider: "vendor", Model: "img-1", Unit: UnitImage,
			PerUnit: usd(t, "0.04"), EffectiveFrom: jan, Currency: "USD"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ledger, _ := newTestLedger(t, table)
	attempt := ledger.Attempt(AttemptSpec{Provider: "vendor", Model: "img-1", Unit: UnitImage})
	attempt.AccrueUnits(3)
	rec := attempt.Close(OutcomeSuccess, true)

	if rec.BillingUnit != UnitImage || rec.BilledUnits != 3 {
		t.Errorf("record = %s × %d, want image × 3", rec.BillingUnit, rec.BilledUnits)
	}
	if want := usd(t, "0.12"); rec.ActualCost != want {
		t.Errorf("ActualCost = %s, want %s", rec.ActualCost, want)
	}
}

func TestAttemptExposesWhatTheIntegratorNeedsToStampElsewhere(t *testing.T) {
	// The pipeline needs the attempt number for canonical.Attempt and the resolved
	// rate to price a counterfactual, without reaching into the record after the
	// fact.
	table := SeedTable()
	ledger, _ := newTestLedger(t, table)

	first := ledger.Attempt(AttemptSpec{Provider: "anthropic", Model: "claude-sonnet-5"})
	if first.Number() != 1 {
		t.Errorf("first attempt Number = %d, want 1", first.Number())
	}
	rate, priced := first.Rate()
	if !priced || rate.Model != "claude-sonnet-5" {
		t.Errorf("Rate = (%+v, %v), want the resolved sonnet row", rate, priced)
	}

	// A provider-side prompt cache avoided billable work on an attempt that was
	// nonetheless made (§6.1).
	first.SetAvoidedCost(1234)
	first.ObserveFinalUsage(canonicalUsage(10, 10, 0))
	rec := first.Close(OutcomeSuccess, true)
	if rec.AvoidedCost != 1234 {
		t.Errorf("AvoidedCost = %s, want 1234", rec.AvoidedCost)
	}

	second := ledger.Attempt(AttemptSpec{Provider: "openai", Model: "gpt-4o"})
	if second.Number() != 2 {
		t.Errorf("second attempt Number = %d, want 2", second.Number())
	}
	if _, priced := second.Rate(); priced {
		t.Error("an unpriced target reported a resolved rate")
	}

	// The limiter settles in currency as well as tokens (09 §3.1).
	s := second.Settlement()
	s.EstimatedCost, s.ActualCost = 500, 800
	if s.CostDelta() != 300 {
		t.Errorf("CostDelta = %s, want 300", s.CostDelta())
	}
}

func TestEstimateForFallsBackWithoutAPriceRow(t *testing.T) {
	// This runs on the request path, so a missing row yields an unpriced estimate
	// rather than an error; the fail-closed decision for a hard ceiling is the
	// limiter's (09 §7), not the meter's.
	table := SeedTable()
	req := &canonical.Request{
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
	}
	est := DefaultEstimator().EstimateFor(table, "openai", "gpt-4o", jan, req)

	if est.InputTokens <= 0 || est.OutputTokens <= 0 {
		t.Errorf("estimate lost its token figures: %+v", est)
	}
	if est.Cost != 0 {
		t.Errorf("Cost = %s, want 0 when no price row matched", est.Cost)
	}
	if est.PriceSnapshot != "" {
		t.Error("an unpriced estimate pinned a price row")
	}
	if est.PricingVersion != table.Version() {
		t.Errorf("PricingVersion = %q, want %q", est.PricingVersion, table.Version())
	}
}
