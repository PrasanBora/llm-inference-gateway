package cache

import (
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func usd(amount string) *canonical.Cost {
	return &canonical.Cost{Currency: defaultCurrency, Amount: amount, IsEstimate: true}
}

// TestSavingsAccumulationIsExact is the money test.
//
// The naive implementation parses the amount to float64 and adds. Summing 0.0021
// a thousand times in float64 yields 2.0999999999999783, not 2.1 — a figure that
// cannot reconcile against 15 §9's export and that drifts further with volume. The
// fixed-scale big.Int accumulator is exact.
func TestSavingsAccumulationIsExact(t *testing.T) {
	m := NewMetrics()
	for i := 0; i < 1000; i++ {
		m.RecordSavings("acme", "chat-default", usd("0.0021"))
	}
	if got := m.TotalSavings(); got != "2.1" {
		t.Fatalf("total savings = %q, want exactly 2.1", got)
	}

	// The classic float64 failure: 0.1 + 0.2 must be 0.3, not 0.30000000000000004.
	m2 := NewMetrics()
	m2.RecordSavings("acme", "m", usd("0.1"))
	m2.RecordSavings("acme", "m", usd("0.2"))
	if got := m2.TotalSavings(); got != "0.3" {
		t.Fatalf("0.1 + 0.2 = %q, want 0.3", got)
	}
}

// TestSavingsPrecision covers amounts at the scale LLM pricing actually uses:
// per-token prices run to eight or nine decimal places.
func TestSavingsPrecision(t *testing.T) {
	tests := []struct {
		name    string
		amounts []string
		want    string
	}{
		{"tiny per-token amounts", []string{"0.000000015", "0.000000015"}, "0.00000003"},
		{"nine decimal places survive", []string{"0.000000001"}, "0.000000001"},
		{"mixed magnitudes", []string{"1234.5", "0.0001"}, "1234.5001"},
		{"integers", []string{"1", "2", "3"}, "6"},
		{"leading dot", []string{".5", ".25"}, "0.75"},
		{"trailing dot", []string{"5."}, "5"},
		{"explicit plus sign", []string{"+0.5"}, "0.5"},
		{"zero contributes nothing", []string{"0", "0.00", "1"}, "1"},
		{"sums back to zero", []string{"1.5", "-1.5"}, "0"},
		{"a negative total renders with its sign", []string{"-0.25"}, "-0.25"},
		// Beyond the accumulator's scale the value truncates DOWNWARD, which
		// understates savings — the safe direction for a figure the platform uses
		// to claim credit.
		{"beyond scale truncates down", []string{"0.0000000000009"}, "0"},
		{"at the scale boundary", []string{"0.000000000001"}, "0.000000000001"},
		// A value far larger than a float64 can hold exactly.
		{"no overflow ceiling", []string{"123456789012345678901234567890.5"}, "123456789012345678901234567890.5"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := NewMetrics()
			for _, a := range tc.amounts {
				m.RecordSavings("acme", "m", usd(a))
			}
			if got := m.TotalSavings(); got != tc.want {
				t.Fatalf("total = %q, want %q", got, tc.want)
			}
			if m.Snapshot().UnparsedSavings != 0 {
				t.Fatal("a well-formed amount was rejected")
			}
		})
	}
}

// TestSavingsRejectsMalformedAmounts asserts the accumulator does not guess. A
// wrong number in a finance-facing total is worse than a counted gap, so anything
// unparseable is counted rather than coerced.
func TestSavingsRejectsMalformedAmounts(t *testing.T) {
	malformed := []string{
		"1e-4",     // exponent notation is not what the pricing table emits
		"$0.21",    // currency symbol
		"1,234.5",  // thousands separator
		" 0.21",    // whitespace
		"0.21 ",    //
		"abc",      //
		"0.2.1",    // two decimal points
		"-",        // sign with no digits
		"NaN",      //
		"Infinity", //
		"0x10",     //
	}

	m := NewMetrics()
	for _, a := range malformed {
		m.RecordSavings("acme", "m", usd(a))
	}
	if got := m.TotalSavings(); got != "0" {
		t.Fatalf("a malformed amount polluted the total: %q", got)
	}
	if got := m.Snapshot().UnparsedSavings; got != int64(len(malformed)) {
		t.Fatalf("unparsed count = %d, want %d — a silent skip would understate savings invisibly", got, len(malformed))
	}
}

// TestSavingsIgnoresAbsentCosts asserts an unpriced response contributes nothing
// and is not counted as an error: a response that was never priced simply has no
// savings to report.
func TestSavingsIgnoresAbsentCosts(t *testing.T) {
	m := NewMetrics()
	m.RecordSavings("acme", "m", nil)
	m.RecordSavings("acme", "m", &canonical.Cost{Currency: defaultCurrency, Amount: ""})
	if got := m.TotalSavings(); got != "0" {
		t.Fatalf("total = %q, want 0", got)
	}
	if got := m.Snapshot().UnparsedSavings; got != 0 {
		t.Fatalf("unparsed count = %d, want 0", got)
	}
}

// TestSavingsIsAttributedPerLabelSet covers 13 §4.3's labels: savings must be
// sliceable by team and logical model so it can be credited to a workload.
func TestSavingsIsAttributedPerLabelSet(t *testing.T) {
	m := NewMetrics()
	m.RecordSavings("acme", "chat-default", usd("0.10"))
	m.RecordSavings("acme", "chat-default", usd("0.05"))
	m.RecordSavings("acme", "chat-fast", usd("0.02"))
	m.RecordSavings("globex", "chat-default", usd("1.00"))

	snap := m.Snapshot()
	want := map[SavingsLabels]string{
		{Team: "acme", Logical: "chat-default"}:   "0.15",
		{Team: "acme", Logical: "chat-fast"}:      "0.02",
		{Team: "globex", Logical: "chat-default"}: "1",
	}
	if len(snap.Savings) != len(want) {
		t.Fatalf("got %d label sets, want %d: %+v", len(snap.Savings), len(want), snap.Savings)
	}
	for labels, amount := range want {
		if snap.Savings[labels] != amount {
			t.Fatalf("%+v = %q, want %q", labels, snap.Savings[labels], amount)
		}
	}
	if got := m.TotalSavings(); got != "1.17" {
		t.Fatalf("total = %q, want 1.17", got)
	}
}

// TestHitRateIsSplitByTier covers the 07 §10.1 rule that exact and semantic
// contributions are never merged into one number, and that ineligible requests stay
// in the denominator so a gate refusing everything is visible.
func TestHitRateIsSplitByTier(t *testing.T) {
	m := NewMetrics()
	m.RecordLookup(MetricExactHit, "chat-default", "", time.Millisecond)
	m.RecordLookup(MetricExactHit, "chat-default", "", time.Millisecond)
	m.RecordLookup(MetricMiss, "chat-default", "not_found", 2*time.Millisecond)
	m.RecordLookup(MetricIneligible, "chat-default", ReasonNonDeterministic, time.Microsecond)

	snap := m.Snapshot()
	if snap.Lookups[LookupLabels{Outcome: MetricExactHit, Logical: "chat-default"}] != 2 {
		t.Fatalf("exact hits not counted: %+v", snap.Lookups)
	}
	// The two non-hit outcomes are distinguishable, which is what makes "the cache
	// is not helping" separable from "the gate is refusing everything".
	if snap.Lookups[LookupLabels{Outcome: MetricMiss, Logical: "chat-default", Reason: "not_found"}] != 1 {
		t.Fatalf("misses not counted with a reason: %+v", snap.Lookups)
	}
	if snap.Lookups[LookupLabels{Outcome: MetricIneligible, Logical: "chat-default", Reason: ReasonNonDeterministic}] != 1 {
		t.Fatalf("ineligible not counted with a reason: %+v", snap.Lookups)
	}
	// Semantic is reserved and never emitted by this tier.
	for labels := range snap.Lookups {
		if labels.Outcome == MetricSemanticHit {
			t.Fatal("the exact tier emitted a semantic_hit")
		}
	}

	rate, hits, total := m.HitRate()
	if hits != 2 || total != 4 {
		t.Fatalf("HitRate counts = %d/%d, want 2/4", hits, total)
	}
	if rate != 0.5 {
		t.Fatalf("hit rate = %v, want 0.5", rate)
	}
}

func TestHitRateOnAnEmptySink(t *testing.T) {
	rate, hits, total := NewMetrics().HitRate()
	if rate != 0 || hits != 0 || total != 0 {
		t.Fatalf("empty sink = %v, %d, %d", rate, hits, total)
	}
	if got := NewMetrics().TotalSavings(); got != "0" {
		t.Fatalf("empty savings = %q, want 0", got)
	}
}

// TestLatencyStats covers the 07 §9.4 budget instrument.
func TestLatencyStats(t *testing.T) {
	m := NewMetrics()
	m.RecordLookup(MetricMiss, "m", "not_found", time.Millisecond)
	m.RecordLookup(MetricMiss, "m", "not_found", 3*time.Millisecond)

	stat := m.Snapshot().Latency[MetricMiss]
	if stat.Count != 2 {
		t.Fatalf("count = %d, want 2", stat.Count)
	}
	if stat.Total != 4*time.Millisecond {
		t.Fatalf("total = %v, want 4ms", stat.Total)
	}
	if stat.Max != 3*time.Millisecond {
		t.Fatalf("max = %v, want 3ms", stat.Max)
	}
	if stat.Mean() != 2*time.Millisecond {
		t.Fatalf("mean = %v, want 2ms", stat.Mean())
	}
	if (LatencyStat{}).Mean() != 0 {
		t.Fatal("Mean on an empty stat should be zero, not a division by zero")
	}
}

// TestDegradationCountersAreDistinct asserts each fail-open path has its own
// counter, so "the store is down" is separable from "the entries are stale" and
// from "the responses are too big" (04 §9.1).
func TestDegradationCountersAreDistinct(t *testing.T) {
	m := NewMetrics()
	m.RecordStoreError(OpGet)
	m.RecordStoreError(OpGet)
	m.RecordStoreError(OpSet)
	m.RecordCorruptEntry()
	m.RecordEntryTooLarge()
	m.RecordVersionInvalidation()
	m.RecordWrite()
	m.RecordPurge(3)

	snap := m.Snapshot()
	if snap.StoreErrors[OpGet] != 2 || snap.StoreErrors[OpSet] != 1 {
		t.Fatalf("store errors = %+v", snap.StoreErrors)
	}
	if snap.CorruptEntries != 1 || snap.EntriesTooLarge != 1 ||
		snap.VersionInvalidated != 1 || snap.Writes != 1 || snap.Purges != 3 {
		t.Fatalf("counters = %+v", snap)
	}
}

// TestSnapshotIsACopy asserts a snapshot cannot be mutated back into the live sink,
// which an exporter holding one across a scrape would otherwise do.
func TestSnapshotIsACopy(t *testing.T) {
	m := NewMetrics()
	m.RecordLookup(MetricExactHit, "m", "", time.Millisecond)
	m.RecordSavings("acme", "m", usd("1.00"))
	m.RecordStoreError(OpGet)

	snap := m.Snapshot()
	snap.Lookups[LookupLabels{Outcome: MetricExactHit, Logical: "m"}] = 999
	snap.Savings[SavingsLabels{Team: "acme", Logical: "m"}] = "999"
	snap.StoreErrors[OpGet] = 999

	fresh := m.Snapshot()
	if fresh.Lookups[LookupLabels{Outcome: MetricExactHit, Logical: "m"}] != 1 {
		t.Fatal("mutating a snapshot changed the live lookup counter")
	}
	if fresh.Savings[SavingsLabels{Team: "acme", Logical: "m"}] != "1" {
		t.Fatal("mutating a snapshot changed the live savings counter")
	}
	if fresh.StoreErrors[OpGet] != 1 {
		t.Fatal("mutating a snapshot changed the live store-error counter")
	}
}

// TestMetricsConcurrentRecording drives the sink from many goroutines. Telemetry is
// touched from the request path and from stream pumps simultaneously, so it must be
// race-clean.
func TestMetricsConcurrentRecording(t *testing.T) {
	m := NewMetrics()
	const workers = 16
	const each = 200
	done := make(chan struct{})

	for i := 0; i < workers; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < each; j++ {
				m.RecordLookup(MetricExactHit, "m", "", time.Microsecond)
				m.RecordSavings("acme", "m", usd("0.001"))
				m.RecordStoreError(OpGet)
				m.RecordWrite()
				_ = m.Snapshot()
				_, _, _ = m.HitRate()
				_ = m.TotalSavings()
			}
		}()
	}
	for i := 0; i < workers; i++ {
		<-done
	}

	// Exactness must survive concurrency: 3200 × 0.001 is exactly 3.2.
	if got := m.TotalSavings(); got != "3.2" {
		t.Fatalf("total savings = %q, want exactly 3.2", got)
	}
	if _, hits, total := m.HitRate(); hits != workers*each || total != workers*each {
		t.Fatalf("counts = %d/%d, want %d", hits, total, workers*each)
	}
}

func TestParseDecimalScaledDirectly(t *testing.T) {
	if _, ok := parseDecimalScaled("", savingsScale); ok {
		t.Fatal("an empty string parsed")
	}
	if _, ok := parseDecimalScaled(".", savingsScale); ok {
		t.Fatal("a bare dot parsed")
	}
	v, ok := parseDecimalScaled("0.0021", savingsScale)
	if !ok {
		t.Fatal("0.0021 did not parse")
	}
	// 0.0021 at scale 12 is 2_100_000_000.
	if v.String() != "2100000000" {
		t.Fatalf("scaled value = %s, want 2100000000", v.String())
	}
}

func TestFormatDecimalScaledDirectly(t *testing.T) {
	if got := formatDecimalScaled(nil, savingsScale); got != "0" {
		t.Fatalf("nil = %q, want 0", got)
	}
	v, _ := parseDecimalScaled("12.340000", savingsScale)
	if got := formatDecimalScaled(v, savingsScale); got != "12.34" {
		t.Fatalf("round trip = %q, want 12.34 with trailing zeros trimmed", got)
	}
}
