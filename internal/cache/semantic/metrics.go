package semantic

import (
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
)

// This file is the semantic tier's telemetry — 07-cache-design §10, 13-observability
// §4.3 and §8.1.
//
// # What is NOT here, and why that is the point
//
// Hit counts and cost savings are not here. The exact tier's cache.Metrics already
// owns them, already reserves the `semantic_hit` label without emitting it
// ("the label exists so the exact/semantic split is structural"), and already sums
// money exactly in a big.Int keyed off decimal strings. The semantic Cache emits
// cache.MetricSemanticHit and calls cache.Metrics.RecordSavings — so 07 §10.1's rule
// that the two tiers' contributions are "never merged into one number" holds by
// construction, and there is exactly one savings accumulator in the process.
//
// Duplicating either here would produce two hit-rate numbers that disagree at the
// edges and two savings totals that nobody could reconcile against 15 §9's export.
//
// # What IS here
//
// Only the instruments the semantic tier needs and the exact tier has no concept of:
//
//	similarity distribution   13 §4.3's `cache_semantic_similarity` histogram, and
//	                          13 §8.1's degradation signal: "rising density near the
//	                          cutoff means the threshold is too loose"
//	embed / search latency    NFR-LAT-003's separately-budgeted leg, split so the
//	                          expensive half (07 §9.4: "dominated by the embedding")
//	                          is attributable
//	verification rejections   07 §10.2's free false-positive estimate
//	shadow disagreements      07 §10.2's gold-standard instrument, §10.3's alarm
//	isolation violations      a counter that must read zero forever (14 §5)
//	shadow spend              07 §9.3's honesty requirement: the measurement is a
//	                          cache cost and is netted against measured savings
//
// # Money
//
// The one money quantity this file holds is the shadow sampler's own spend, and it is
// a cost.Money — an int64 count of micro-cents. No float64 appears in the money path.
// The reasoning is cost/money.go's and applies verbatim: "every number this package
// produces exists to be summed", and a float sum accumulates error monotonically
// against a figure that must reconcile to an invoice. Reusing cost.Money rather than
// inventing a second exact-decimal type also means the shadow spend can be added to
// 15 §6.3's savings statement without a conversion that could round.

// SimilarityBuckets are the histogram edges for observed candidate similarity.
//
// They are dense above 0.90 and sparse below it, which is the opposite of a uniform
// histogram and is deliberate. 13 §8.1 reads this metric for "hits clustering toward
// the threshold", and every threshold anyone would ship lives in [0.90, 1.0] — so
// resolution below 0.90 answers no question, while resolution of 0.01 near the cutoff
// is what makes the drift visible before it becomes a wrong answer.
var SimilarityBuckets = []float64{
	0.50, 0.70, 0.80, 0.85, 0.90,
	0.92, 0.94, 0.95, 0.96, 0.97, 0.98, 0.99, 0.995, 1.0,
}

// Leg names one of the two network legs of a semantic lookup, so NFR-LAT-003's
// budget is attributable to the half that spent it.
type Leg string

// The legs.
const (
	LegEmbed  Leg = "embed"
	LegSearch Leg = "search"
	LegVerify Leg = "verify"

	// LegTotal is the whole semantic candidate evaluation — the quantity
	// NFR-LAT-003 actually budgets. It is recorded on misses too, because the
	// separate budget exists precisely because this latency is paid by the requests
	// the tier did not help (07 §9.4: "the lookup's latency is spent even when it
	// saves nothing").
	LegTotal Leg = "total"
)

// LegStat is a count/sum/max latency summary for one leg.
//
// It matches cache.LatencyStat's shape rather than inventing a new one, and for the
// same stated reason: the budget being monitored is a CEILING, which a mean and a max
// answer, and the bucketed histogram belongs to the OpenTelemetry exporter
// (ADR-0010) where the buckets are the exporter's concern.
type LegStat struct {
	Count int64
	Total time.Duration
	Max   time.Duration

	// Failures counts calls that returned an error or timed out. It is separate
	// from Count's latency because a leg that is failing fast has GOOD latency and
	// a broken cache, and one number cannot show both.
	Failures int64
}

// Mean returns the average observed latency, or zero when nothing was observed.
func (l LegStat) Mean() time.Duration {
	if l.Count == 0 {
		return 0
	}
	return l.Total / time.Duration(l.Count)
}

// Metrics is the semantic tier's in-process telemetry sink.
//
// Like cache.Metrics it is an in-process aggregate with a Snapshot seam for an
// exporter, and like cache.Metrics the important property is already correct: every
// method is a lock and a few adds, so telemetry is never a synchronous dependency on
// the request path (04 §2.9) and none of it can fail a request.
type Metrics struct {
	mu sync.Mutex

	// similarity is the bucketed count of every candidate's similarity, whether or
	// not it became a hit. Recording rejected candidates is the point: 13 §8.1's
	// early warning is about the distribution's shape near the cutoff, which cannot
	// be seen from the hits alone.
	similarity []int64

	// candidates counts observed candidates, so the histogram has a denominator.
	candidates int64

	// aboveThreshold counts candidates that cleared τ. With `verifyRejected` this
	// gives the threshold's own error rate: rejected / aboveThreshold is 07 §10.2's
	// free false-positive estimate.
	aboveThreshold int64

	verifyPassed   int64
	verifyRejected int64
	verifyErrors   int64

	// misses counts semantic misses BY REASON, and it lives here rather than in the
	// exact tier's counter for one arithmetic reason: the exact tier already counted
	// this request as a miss, so adding it there again would double the hit-rate
	// denominator and halve every rate computed from it. The reason set is the closed
	// list in semantic.go, so it is safe as a metric label (13 §3.2).
	misses map[string]int64

	legs map[Leg]LegStat

	// shadowSampled and shadowDisagreed are 07 §10.2's gold-standard instrument.
	shadowSampled   int64
	shadowDisagreed int64
	shadowErrors    int64

	// shadowSpend is what the measurement cost, in micro-cents. See this file's
	// header on money.
	shadowSpend cost.Money

	// shadowBudgetBreaches counts how many times the measured rate crossed its
	// budget (07 §10.3). It is a counter rather than a boolean so a flapping rate is
	// distinguishable from a sustained breach.
	shadowBudgetBreaches int64

	// isolationViolations counts candidates returned from outside the requested
	// partition. 14 §5: "the single worst bug this system can have." A non-zero
	// value is not a degradation, it is an incident.
	isolationViolations int64

	// indexed counts successful vector writes.
	indexed int64

	// indexErrors counts failed index writes — a fail-open degradation (04 §9.1),
	// counted so "silent" means "does not fail the request" rather than "invisible".
	indexErrors int64
}

// NewMetrics builds an empty sink.
func NewMetrics() *Metrics {
	return &Metrics{
		similarity: make([]int64, len(SimilarityBuckets)+1),
		misses:     make(map[string]int64),
		legs:       make(map[Leg]LegStat),
	}
}

// RecordMiss counts one semantic miss by reason and its total evaluation latency.
func (m *Metrics) RecordMiss(reason string, took time.Duration) {
	m.mu.Lock()
	m.misses[reason]++
	m.mu.Unlock()
	m.RecordLeg(LegTotal, took, false)
}

// RecordCandidate observes one nearest-neighbour similarity (13 §4.3).
func (m *Metrics) RecordCandidate(similarity float64, aboveThreshold bool) {
	idx := len(SimilarityBuckets)
	for i, edge := range SimilarityBuckets {
		if similarity <= edge {
			idx = i
			break
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.candidates++
	m.similarity[idx]++
	if aboveThreshold {
		m.aboveThreshold++
	}
}

// RecordVerification counts one verification outcome (07 §10.2).
//
// A rejection is GOOD NEWS about the verifier and BAD NEWS about the threshold: the
// candidate cleared τ and was not equivalent, so the threshold alone would have
// served a wrong answer. That is why the rejection rate is a measurement rather than
// an error rate, and why it belongs beside the similarity histogram.
func (m *Metrics) RecordVerification(passed bool, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case err != nil:
		m.verifyErrors++
	case passed:
		m.verifyPassed++
	default:
		m.verifyRejected++
	}
}

// RecordLeg observes one network leg's latency and whether it failed (NFR-LAT-003).
func (m *Metrics) RecordLeg(leg Leg, took time.Duration, failed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.legs[leg]
	s.Count++
	s.Total += took
	if took > s.Max {
		s.Max = took
	}
	if failed {
		s.Failures++
	}
	m.legs[leg] = s
}

// RecordShadow counts one shadow/holdout sample (07 §10.2).
func (m *Metrics) RecordShadow(agreed bool, spend cost.Money) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shadowSampled++
	if !agreed {
		m.shadowDisagreed++
	}
	m.shadowSpend += spend
}

// RecordShadowError counts a shadow sample that could not be completed.
//
// It is separated from a disagreement because conflating them would move the measured
// false-positive rate whenever the provider was unhealthy — an alarm that fires on an
// unrelated outage is an alarm that gets muted, and a muted correctness alarm is worse
// than none (07 §10.3 treats this rate "with the same seriousness as an error-rate
// SLO").
func (m *Metrics) RecordShadowError() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shadowErrors++
}

// RecordShadowBudgetBreach counts a crossing of the false-positive budget (07 §10.3).
func (m *Metrics) RecordShadowBudgetBreach() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.shadowBudgetBreaches++
}

// RecordIsolationViolation counts a candidate from outside the requested partition.
func (m *Metrics) RecordIsolationViolation() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.isolationViolations++
}

// RecordIndexWrite counts a vector write and whether it failed.
func (m *Metrics) RecordIndexWrite(failed bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if failed {
		m.indexErrors++
		return
	}
	m.indexed++
}

// FalsePositiveRate returns the shadow-measured false-positive rate and the counts it
// came from (07 §10.2).
//
// # Why the counts are returned alongside the rate
//
// Because a rate without a denominator is not a measurement. One disagreement in
// three samples is a 33% rate and means nothing; zero in fifty means only that the
// rate is probably under about 6% (the rule of three: with no events observed in N
// trials, the one-sided 95% upper bound is ≈ 3/N). NFR-CORR-001's 0.1% ceiling
// therefore needs roughly three thousand samples before "we did not observe a
// violation" becomes "the rate is under the ceiling", and no caller of this function
// can reason correctly about the number without knowing which regime it is in.
//
// A ratio is not money, so float64 is correct here and is nowhere near the shadow
// spend accumulator.
func (m *Metrics) FalsePositiveRate() (rate float64, disagreed, sampled int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.shadowSampled == 0 {
		return 0, 0, 0
	}
	return float64(m.shadowDisagreed) / float64(m.shadowSampled), m.shadowDisagreed, m.shadowSampled
}

// ThresholdErrorRate returns the fraction of threshold-passing candidates that
// verification rejected — 07 §10.2's "free measurement of the threshold's error".
func (m *Metrics) ThresholdErrorRate() (rate float64, rejected, aboveThreshold int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.aboveThreshold == 0 {
		return 0, 0, 0
	}
	return float64(m.verifyRejected) / float64(m.aboveThreshold), m.verifyRejected, m.aboveThreshold
}

// Snapshot is a point-in-time copy of every counter — the seam an exporter or a test
// reads.
type Snapshot struct {
	// SimilarityBuckets is the histogram, one more entry than SimilarityBuckets has
	// edges: the final slot is the overflow above the last edge.
	SimilarityBuckets []int64
	Candidates        int64
	AboveThreshold    int64

	VerifyPassed   int64
	VerifyRejected int64
	VerifyErrors   int64

	// Misses counts semantic misses by reason.
	Misses map[string]int64

	Legs map[Leg]LegStat

	ShadowSampled        int64
	ShadowDisagreed      int64
	ShadowErrors         int64
	ShadowBudgetBreaches int64

	// ShadowSpend is a decimal STRING, like cache.Snapshot.Savings, so the exported
	// figure is exact and reconciles against 15 §9's export byte for byte.
	ShadowSpend string

	IsolationViolations int64
	Indexed             int64
	IndexErrors         int64
}

// Snapshot copies the current counters.
func (m *Metrics) Snapshot() Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()

	out := Snapshot{
		SimilarityBuckets:    make([]int64, len(m.similarity)),
		Candidates:           m.candidates,
		AboveThreshold:       m.aboveThreshold,
		VerifyPassed:         m.verifyPassed,
		VerifyRejected:       m.verifyRejected,
		VerifyErrors:         m.verifyErrors,
		Misses:               make(map[string]int64, len(m.misses)),
		Legs:                 make(map[Leg]LegStat, len(m.legs)),
		ShadowSampled:        m.shadowSampled,
		ShadowDisagreed:      m.shadowDisagreed,
		ShadowErrors:         m.shadowErrors,
		ShadowBudgetBreaches: m.shadowBudgetBreaches,
		ShadowSpend:          m.shadowSpend.String(),
		IsolationViolations:  m.isolationViolations,
		Indexed:              m.indexed,
		IndexErrors:          m.indexErrors,
	}
	copy(out.SimilarityBuckets, m.similarity)
	for k, v := range m.misses {
		out.Misses[k] = v
	}
	for k, v := range m.legs {
		out.Legs[k] = v
	}
	return out
}

// spendOf converts a canonical cost to exact money, reporting whether it parsed.
//
// An unparseable amount contributes NOTHING rather than a guess. cache/metrics.go
// makes the same call for the same reason: canonical.Cost.Amount is produced by the
// gateway's own pricing table, so anything else is a defect upstream, and guessing at
// a malformed amount risks a wrong number in a finance-facing total.
func spendOf(c *canonical.Cost) (cost.Money, bool) {
	if c == nil || c.Amount == "" {
		return 0, false
	}
	m, err := cost.ParseMoney(c.Amount)
	if err != nil {
		return 0, false
	}
	return m, true
}
