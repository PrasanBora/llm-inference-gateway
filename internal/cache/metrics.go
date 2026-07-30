package cache

import (
	"math/big"
	"strings"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// This file is the cache's observability (07-cache-design §10.1, 13-observability
// §4.3).
//
// Two things are measured and they are never merged into one number:
//
//   - HIT RATE, split by tier. 07 §10.1 keeps exact and semantic contributions
//     separate "because they have different risk, so they are never merged into
//     one number." Only exact_hit is ever emitted here; semantic_hit exists in
//     the vocabulary so the split is already in the dashboards when the tier
//     lands, rather than being retrofitted into a metric whose consumers have
//     already learned to read it as a single rate.
//   - COST SAVED, measured rather than estimated. On every hit the cost the
//     request WOULD have incurred is recorded (07 §10.1, 15 §6.1), so savings is
//     an attributable quantity. This directly answers 01 §5 Scenario C — "a
//     quarter of savings was invisible."
//
// 07 §10.2's semantic false-positive instrumentation (shadow sampling, offline
// eval sets, verification-gate telemetry) is deliberately absent: it measures the
// tier that is not built. The exact tier's correctness is a property of its key,
// not a rate to be sampled (07 §3.1).
//
// # Why the money is not a float64
//
// A savings counter is summed millions of times over per-call amounts around
// 1e-4. In float64, that sum accumulates representation error monotonically, and
// the resulting number is a finance-facing figure that must reconcile against
// 15 §9's export. So amounts are parsed from their decimal STRING form
// (canonical.Cost.Amount is a string for the same reason) into a fixed-scale
// big.Int and summed exactly. No float64 appears anywhere in this file's money
// path.

// MetricOutcome is the operator-facing cache outcome (07 §10.1).
//
// It is deliberately WIDER than the caller-facing vocabulary of 05 §6.4
// (hit/miss/bypass): a caller needs to know whether their answer came from cache,
// while an operator needs to know why it did not. Splitting `ineligible` out of
// `miss` is what makes "the cache is not helping" distinguishable from "the gate
// is refusing everything", which are different problems with different fixes.
type MetricOutcome string

// The outcome vocabulary of 07 §10.1.
const (
	MetricExactHit MetricOutcome = "exact_hit"

	// MetricSemanticHit is reserved. The semantic tier is out of scope
	// (ADR-0007); the label exists so the exact/semantic split is structural.
	MetricSemanticHit MetricOutcome = "semantic_hit"

	MetricMiss       MetricOutcome = "miss"
	MetricIneligible MetricOutcome = "ineligible"
)

// StoreOp names the store operation a degradation was observed on.
type StoreOp string

// The store operations that can degrade.
const (
	OpGet StoreOp = "get"
	OpSet StoreOp = "set"
)

// savingsScale is the number of fractional decimal digits the savings
// accumulator keeps.
//
// Twelve is chosen against the smallest quantity that matters: per-token prices
// run to eight or nine decimal places, and a per-request cost can be a small
// multiple of one token. Twelve digits holds those exactly with headroom, and
// because the accumulator is a big.Int there is no overflow ceiling to trade
// against the extra precision.
const savingsScale = 12

// LookupLabels are the dimensions of the lookup counter (13 §4.3).
//
// Both are low-cardinality by construction: the outcome set is closed, the
// logical model set is the configured one, and the reason set is the closed list
// in gate.go. 13 §3.2 makes cardinality the cost of a metric, so no unbounded
// value (request id, tenant-supplied tag, key) is ever a label here.
type LookupLabels struct {
	Outcome MetricOutcome
	Logical string

	// Reason is populated only for MetricIneligible and MetricMiss, where the
	// question "why?" has an actionable answer.
	Reason string
}

// SavingsLabels are the dimensions of the savings counter (13 §4.3).
type SavingsLabels struct {
	Team    string
	Logical string
}

// LatencyStat is the lookup-latency summary for one tier (07 §10.1: "lookup
// latency per tier, so the §9.4 budget is monitored, not assumed").
//
// It is a count/sum/max summary rather than a bucketed histogram because the
// budget being monitored is a ceiling — 07 §9.4 asks whether the lookup is
// negligible, which a mean and a max answer. The bucketed histogram lands with
// the OpenTelemetry exporter (ADR-0010), where the buckets are the exporter's
// concern rather than this package's.
type LatencyStat struct {
	Count int64
	Total time.Duration
	Max   time.Duration
}

// Mean returns the average observed latency, or zero when nothing was observed.
func (l LatencyStat) Mean() time.Duration {
	if l.Count == 0 {
		return 0
	}
	return l.Total / time.Duration(l.Count)
}

// Metrics is the cache's in-process telemetry sink.
//
// It is an in-process aggregate rather than a direct OpenTelemetry instrument set
// because the repository has no metrics pipeline yet; ADR-0010 makes OTel the
// destination, and Snapshot is the seam an exporter reads. The important property
// is already correct here and is the hard part: telemetry is NEVER a synchronous
// dependency on the request path (04 §2.9), so every method below is a lock and a
// few adds, and none of them can fail a request.
type Metrics struct {
	mu sync.Mutex

	lookups map[LookupLabels]int64

	// savings holds exact fixed-point sums scaled by 10^savingsScale.
	savings map[SavingsLabels]*big.Int

	// unparsedSavings counts hits whose cost string could not be parsed. It is a
	// counter rather than a silent skip because an unparseable amount means the
	// savings total is UNDERSTATED, and an understated savings figure that nobody
	// knows is understated is Scenario C repeating in a new place.
	unparsedSavings int64

	latency map[MetricOutcome]LatencyStat

	storeErrors        map[StoreOp]int64
	corruptEntries     int64
	entriesTooLarge    int64
	versionInvalidated int64
	writes             int64
	purges             int64
}

// NewMetrics builds an empty sink.
func NewMetrics() *Metrics {
	return &Metrics{
		lookups:     make(map[LookupLabels]int64),
		savings:     make(map[SavingsLabels]*big.Int),
		latency:     make(map[MetricOutcome]LatencyStat),
		storeErrors: make(map[StoreOp]int64),
	}
}

// RecordLookup counts one cache lookup and its latency.
//
// The latency is recorded for EVERY outcome, including misses, because 07 §9.4's
// budget is about what the lookup costs the requests it does not help: "the
// lookup's latency is spent even when it saves nothing."
func (m *Metrics) RecordLookup(outcome MetricOutcome, logical, reason string, took time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.lookups[LookupLabels{Outcome: outcome, Logical: logical, Reason: reason}]++

	stat := m.latency[outcome]
	stat.Count++
	stat.Total += took
	if took > stat.Max {
		stat.Max = took
	}
	m.latency[outcome] = stat
}

// RecordSavings adds one hit's avoided cost to the savings total (07 §10.1,
// 15 §6.1).
//
// A nil or empty cost is not an error — a response that was never priced simply
// contributes nothing — but a MALFORMED amount is counted, so the shortfall is
// visible.
func (m *Metrics) RecordSavings(team, logical string, cost *canonical.Cost) {
	if cost == nil || cost.Amount == "" {
		return
	}
	scaled, ok := parseDecimalScaled(cost.Amount, savingsScale)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !ok {
		m.unparsedSavings++
		return
	}
	labels := SavingsLabels{Team: team, Logical: logical}
	total, exists := m.savings[labels]
	if !exists {
		total = new(big.Int)
		m.savings[labels] = total
	}
	total.Add(total, scaled)
}

// RecordStoreError counts a fail-open degradation (04 §9.1).
//
// The request still succeeded — the cache missed through — so this is not an
// error rate. It is the instrument that keeps "silent" in "fail-open, silent"
// meaning "does not fail the request" rather than "invisible to the operator".
func (m *Metrics) RecordStoreError(op StoreOp) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.storeErrors[op]++
}

// RecordCorruptEntry counts an entry that could not be deserialized or whose
// schema version did not match. A rising count means a rollout is reading a shape
// it does not understand — a signal that the entry schema needs a bump, not that
// requests are failing.
func (m *Metrics) RecordCorruptEntry() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.corruptEntries++
}

// RecordEntryTooLarge counts a response declined by the size cap (07 §9.1).
func (m *Metrics) RecordEntryTooLarge() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entriesTooLarge++
}

// RecordVersionInvalidation counts an entry retired at a model-version boundary
// (07 §8.2). A spike is the expected, correct signature of a model rollout; a
// steady trickle means the version signal is unstable and the cache is churning.
func (m *Metrics) RecordVersionInvalidation() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.versionInvalidated++
}

// RecordWrite counts a successful write-back.
func (m *Metrics) RecordWrite() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.writes++
}

// RecordPurge counts an executed purge operation (07 §8.3).
func (m *Metrics) RecordPurge(n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.purges += n
}

// Snapshot is a point-in-time copy of every counter — the seam an exporter or a
// test reads.
type Snapshot struct {
	Lookups map[LookupLabels]int64

	// Savings holds decimal STRINGS, not floats, so the exported figure is the
	// exact sum and reconciles against 15 §9's export byte for byte.
	Savings map[SavingsLabels]string

	UnparsedSavings int64

	Latency map[MetricOutcome]LatencyStat

	StoreErrors        map[StoreOp]int64
	CorruptEntries     int64
	EntriesTooLarge    int64
	VersionInvalidated int64
	Writes             int64
	Purges             int64
}

// Snapshot copies the current counters.
func (m *Metrics) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := Snapshot{
		Lookups:            make(map[LookupLabels]int64, len(m.lookups)),
		Savings:            make(map[SavingsLabels]string, len(m.savings)),
		UnparsedSavings:    m.unparsedSavings,
		Latency:            make(map[MetricOutcome]LatencyStat, len(m.latency)),
		StoreErrors:        make(map[StoreOp]int64, len(m.storeErrors)),
		CorruptEntries:     m.corruptEntries,
		EntriesTooLarge:    m.entriesTooLarge,
		VersionInvalidated: m.versionInvalidated,
		Writes:             m.writes,
		Purges:             m.purges,
	}
	for k, v := range m.lookups {
		out.Lookups[k] = v
	}
	for k, v := range m.savings {
		out.Savings[k] = formatDecimalScaled(v, savingsScale)
	}
	for k, v := range m.latency {
		out.Latency[k] = v
	}
	for k, v := range m.storeErrors {
		out.StoreErrors[k] = v
	}
	return out
}

// HitRate returns the exact-tier hit rate over all recorded lookups, and the
// counts it was computed from.
//
// It is a convenience for dashboards and tests. Note what it does NOT do: it does
// not fold ineligible requests out of the denominator. 07 §10.1 decomposes the
// outcome into exact_hit | semantic_hit | miss | ineligible, and a hit rate
// computed only over eligible requests would flatter a gate that is refusing most
// traffic — the operator needs to see that.
func (m *Metrics) HitRate() (rate float64, hits, total int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for labels, n := range m.lookups {
		total += n
		if labels.Outcome == MetricExactHit || labels.Outcome == MetricSemanticHit {
			hits += n
		}
	}
	if total == 0 {
		return 0, 0, 0
	}
	// A ratio is not money. float64 is correct here and nowhere near the savings
	// accumulator.
	return float64(hits) / float64(total), hits, total
}

// TotalSavings returns the exact sum of every recorded avoided cost, as a decimal
// string.
func (m *Metrics) TotalSavings() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	total := new(big.Int)
	for _, v := range m.savings {
		total.Add(total, v)
	}
	return formatDecimalScaled(total, savingsScale)
}

// parseDecimalScaled parses a plain decimal money string into an integer scaled
// by 10^scale.
//
// It accepts an optional sign, digits, and at most one fractional part. It
// deliberately REJECTS exponent notation, whitespace, currency symbols, and
// thousands separators rather than trying to interpret them: canonical.Cost.Amount
// is produced by the gateway's own pricing table, so anything else is a defect
// upstream, and guessing at a malformed amount risks a wrong number in a
// finance-facing total. A rejected amount is counted (Metrics.unparsedSavings),
// never silently coerced.
//
// Fractional digits beyond `scale` are TRUNCATED, not rounded. Truncation biases
// the recorded savings DOWNWARD, which is the safe direction for a figure the
// platform uses to claim credit: understating savings is embarrassing, overstating
// them is dishonest.
func parseDecimalScaled(s string, scale int) (*big.Int, bool) {
	if s == "" {
		return nil, false
	}
	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg = true
		s = s[1:]
	}
	if s == "" {
		return nil, false
	}

	intPart, fracPart := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		intPart, fracPart = s[:i], s[i+1:]
		if strings.IndexByte(fracPart, '.') >= 0 {
			return nil, false
		}
	}
	if intPart == "" && fracPart == "" {
		return nil, false
	}
	if !allDigits(intPart) || !allDigits(fracPart) {
		return nil, false
	}

	// Pad or truncate the fraction to exactly `scale` digits, then the whole
	// thing is one base-10 integer literal.
	if len(fracPart) > scale {
		fracPart = fracPart[:scale]
	}
	digits := intPart + fracPart + strings.Repeat("0", scale-len(fracPart))
	if digits == "" {
		return nil, false
	}

	out, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return nil, false
	}
	if neg {
		out.Neg(out)
	}
	return out, true
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// formatDecimalScaled renders a scaled integer back to a plain decimal string,
// with trailing fractional zeros trimmed so "2.100000000000" reads as "2.1".
func formatDecimalScaled(v *big.Int, scale int) string {
	if v == nil {
		return "0"
	}
	neg := v.Sign() < 0
	abs := new(big.Int).Abs(v)

	digits := abs.String()
	if len(digits) <= scale {
		digits = strings.Repeat("0", scale-len(digits)+1) + digits
	}
	intPart := digits[:len(digits)-scale]
	fracPart := strings.TrimRight(digits[len(digits)-scale:], "0")

	out := intPart
	if fracPart != "" {
		out += "." + fracPart
	}
	if neg && (intPart != "0" || fracPart != "") {
		out = "-" + out
	}
	return out
}
