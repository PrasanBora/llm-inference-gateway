package semantic

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"log/slog"
	"strings"
	"sync"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
)

// This file is the production false-positive measurement — 07-cache-design §10.2 and
// §10.3, and it is the single most important instrument the semantic tier has.
//
// # Why it exists
//
// 07 §10.2 states the difficulty and then the answer:
//
//	"The metric that governs the semantic tier's SAFETY is its false-positive rate,
//	and measuring it in production is genuinely hard because A FALSE POSITIVE IS, BY
//	DEFINITION, A HIT THAT LOOKED CORRECT. ... Shadow / holdout sampling. For a small
//	sampled fraction of semantic hits, ALSO make the real provider call (in the
//	background, off the critical path) and compare the cached answer against the fresh
//	one. Divergence beyond a tolerance is a candidate false positive. This is the
//	gold-standard signal — it directly measures 'would the real answer have differed?'
//	— and its cost is bounded by the sample rate. IT IS THE SINGLE MOST IMPORTANT
//	INSTRUMENT THE SEMANTIC CACHE HAS."
//
// This is what turns NFR-CORR-001's ceiling from a hope into an observed fact. Without
// it the tier's false-positive rate is a number from an offline eval set, measured
// against a distribution that is not production's — which 16-roadmap names as a Phase 5
// key risk in as many words: "a similarity threshold tuned to a benchmark that does not
// match production distribution."
//
// # And why the breach is loud
//
// 07 §10.3: "The measured false-positive rate is not just reported; it has a BUDGET
// AND AN ALARM. If shadow-sampling shows the semantic false-positive rate crossing its
// threshold, THAT IS AN INCIDENT: the semantic tier's τ is raised (made more
// conservative) or the tier is disabled for the affected scope until diagnosed."
//
// So a breach does three things, in this order: it trips a latch that DISABLES SERVING
// immediately, it calls the alarm, and it counts. The latch is first because the doc
// prescribes a human action — raise τ or disable the tier — and a mechanism that only
// notifies is a mechanism that keeps serving wrong answers for as long as it takes
// someone to read a page.
//
// # What it costs, stated honestly
//
// The fresh call is a REAL PROVIDER CALL that the cache had just avoided. At sample
// rate r, the tier gives back r of its own savings to know whether the savings were
// honest. That is the correct trade and it is not free, so the spend is recorded
// (Metrics.RecordShadow) and nets against measured savings in 15 §6.3's statement —
// 07 §9.3 holds the cache to "a positive net savings standard", and a measurement that
// hid its own cost would make that standard unauditable.

// DefaultShadowRate is the fraction of semantic hits that are shadow-sampled.
//
// 1% is a compromise between two hard constraints pulling opposite ways, and it is
// worth being explicit that it does not satisfy both.
//
// Cost pulls down: each sample is a provider call the cache had avoided, so the
// sampler hands back 1% of the tier's savings.
//
// Statistics pull up: detecting a 0.1% rate needs on the order of a few thousand
// samples before "no violation observed" means anything (see
// Metrics.FalsePositiveRate on the rule of three). At 1% of semantic hits, a
// deployment serving a million semantic hits a month takes about a third of a month
// to accumulate three thousand samples. That is workable at scale and NOT workable at
// low volume — a tier serving a thousand semantic hits a month gets ten samples and
// learns nothing.
//
// The honest consequence: at low volume the shadow sampler cannot certify the ceiling,
// and the eval harness plus a high τ are the only real defences. A low-volume
// deployment should raise this rate — the absolute cost is small precisely because the
// volume is — which is why it is configuration and not a constant.
const DefaultShadowRate = 0.01

// DefaultShadowMinSamples is how many samples must accumulate before a breach can be
// declared.
//
// Without a floor, the first disagreement in the first sample is a 100% rate and would
// trip the latch on n=1. Disabling the tier on one observation is not caution, it is
// noise: 07 §10.3 wants the rate treated "with the same seriousness as an error-rate
// SLO", and no error-rate SLO alarms on a single event.
//
// 200 is chosen as the smallest n at which a single disagreement (0.5%) is genuinely
// five times the 0.1% budget rather than an artifact of a small denominator. It is
// deliberately far below the ~3000 needed to CERTIFY the ceiling, because the two
// questions are different: certifying a low rate needs many samples, while detecting a
// grossly-wrong one does not, and detection is what an alarm is for.
const DefaultShadowMinSamples = 200

// DefaultDivergenceTolerance is how different two answers may be before the pair is
// counted as a disagreement.
//
// 07 §10.2 says "divergence beyond a tolerance is a CANDIDATE false positive", and the
// word candidate is doing work: two calls to the same model on the same prompt can
// differ in wording without either being wrong, so a strict equality comparison would
// report a false-positive rate dominated by ordinary generation variance. The
// tolerance is what keeps the signal about EQUIVALENCE rather than about determinism.
//
// 0.5 means the two answers must share at least half their content tokens. It is
// coarse on purpose — see Comparator on why a cheap comparator is the right default and
// what to replace it with.
const DefaultDivergenceTolerance = 0.5

// Comparator decides whether a cached answer and a fresh one agree.
//
// It is an interface because the right comparator is workload-specific and the shipped
// one is deliberately the cheapest defensible option, not the best one. 07 §10.2 leaves
// "beyond a tolerance" open, and the options run from token overlap (free, coarse) to
// an embedding-similarity comparison (cheap, better) to an LLM judge (expensive, best,
// and itself fallible). A deployment measuring against NFR-CORR-001 should use a
// comparator it trusts at the ceiling's resolution; TokenOverlapComparator is what
// makes the instrument work on day one.
type Comparator interface {
	// Agree reports whether the two answers are equivalent enough that the cached
	// one was not a false positive.
	Agree(cached, fresh string) bool

	// Name identifies the comparator in telemetry, so a change in the measured rate
	// can be attributed to a change in the measuring instrument rather than to the
	// cache.
	Name() string
}

// TokenOverlapComparator compares two answers by content-token overlap.
//
// It computes the Jaccard-style overlap of the two token sets, ignoring case and
// ordering, and agrees when the overlap meets Tolerance.
//
// # What it catches and what it misses
//
// It catches the failures that matter most: a cached answer about Austria served for a
// question about Australia shares almost no content tokens with the fresh answer, and
// nor does a "yes, it is safe" served for "is it not safe". Those are the classes
// 07 §3.2 names.
//
// It misses polarity flips expressed in near-identical vocabulary — "you should
// upgrade" versus "you should not upgrade" differ by one token and would be judged
// agreeing. That is a real gap and it is why negation is ALSO handled upstream, by the
// rules verifier, which refuses the pair before it can ever be served. Defence in
// depth: the comparator is the last instrument, not the only one.
type TokenOverlapComparator struct {
	// Tolerance is the minimum overlap for agreement, in [0, 1]. Zero means
	// DefaultDivergenceTolerance.
	Tolerance float64
}

// Name implements Comparator.
func (TokenOverlapComparator) Name() string { return "token_overlap" }

// Agree implements Comparator.
func (c TokenOverlapComparator) Agree(cached, fresh string) bool {
	tol := c.Tolerance
	if tol <= 0 {
		tol = DefaultDivergenceTolerance
	}

	a := tokenSet(cached)
	b := tokenSet(fresh)
	if len(a) == 0 && len(b) == 0 {
		// Two empty answers agree. This is not a hypothetical: a cached and a fresh
		// tool-call-only response both carry no text.
		return true
	}
	if len(a) == 0 || len(b) == 0 {
		return false
	}

	shared := 0
	for t := range a {
		if b[t] {
			shared++
		}
	}
	union := len(a) + len(b) - shared
	if union == 0 {
		return true
	}
	return float64(shared)/float64(union) >= tol
}

func tokenSet(s string) map[string]bool {
	out := make(map[string]bool)
	for _, t := range tokenize(s) {
		out[strings.ToLower(t.word)] = true
	}
	return out
}

// FreshFunc produces the answer the provider WOULD have given, for comparison.
//
// It is a function rather than a dependency on the provider or routing packages, and
// that is a boundary decision worth naming: the cache must not import the router, or
// the "pipeline is correct with the cache stage deleted" property (04 §2.5) becomes a
// dependency cycle rather than a design. The integration supplies a closure over the
// routing and provider stages it already has.
//
// The context it receives is DETACHED from the request's (see Shadow.Observe), so it
// must not assume the caller is still connected.
type FreshFunc func(ctx context.Context, req *canonical.Request) (*canonical.Response, error)

// Breach is the payload of a false-positive budget alarm (07 §10.3).
type Breach struct {
	// Rate is the measured false-positive rate as a fraction.
	Rate float64

	// Budget is the ceiling it crossed — NFR-CORR-001's number.
	Budget float64

	// Disagreed and Sampled are the counts behind Rate, so the alarm carries its own
	// denominator. An alarm that says "1%" without saying "2 of 200" invites the
	// first responder to guess at its significance.
	Disagreed int64
	Sampled   int64

	// Comparator names the instrument that produced the judgment, so a suspiciously
	// high rate can be blamed on the comparator before the cache is disabled for a
	// week.
	Comparator string
}

// ShadowPolicy configures the sampler.
type ShadowPolicy struct {
	// Rate is the sampled fraction of semantic hits, in [0, 1]. Zero DISABLES
	// sampling entirely.
	//
	// Zero is a valid and dangerous configuration, and it is not the default the
	// package hands out: FR-CACHE-010 says a semantic cache that cannot be measured
	// must not be enabled in production, and a tier with sampling off in production
	// is measured only by an offline eval set against a distribution that is not its
	// own. NewShadow logs a warning rather than refusing, because refusing would
	// make the measurement able to fail a deployment — but the warning says so
	// plainly.
	Rate float64

	// Budget is the false-positive ceiling. Zero means DefaultFalsePositiveBudget.
	Budget float64

	// MinSamples is the floor before a breach can be declared. Zero means
	// DefaultShadowMinSamples.
	MinSamples int

	// Tolerance is passed to the default comparator. Ignored if Comparator is set.
	Tolerance float64

	// DisableOnBreach latches the tier off when the budget is crossed (07 §10.3's
	// "the tier is disabled for the affected scope until diagnosed").
	//
	// It defaults TRUE in NewShadow. A breach means the tier is, by its own
	// measurement, serving wrong answers above the rate anyone agreed to; continuing
	// to serve while waiting for a human is choosing savings over correctness at the
	// exact moment the design says not to.
	DisableOnBreach bool

	// MaxConcurrent bounds in-flight shadow calls, so a burst of semantic hits
	// cannot turn the measurement into a load generator against the provider the
	// cache exists to protect. Zero means DefaultShadowConcurrency.
	MaxConcurrent int
}

// DefaultShadowConcurrency bounds simultaneous shadow calls.
//
// The sampler runs off the request path, so nothing back-pressures it: at 1% of a
// hit-heavy workload's traffic it could open thousands of provider connections with no
// caller waiting on any of them. A bound is what keeps the instrument from becoming
// the incident — the shape of 01 §5 Scenario B (a background job exhausting a shared
// quota), arriving from inside the gateway.
const DefaultShadowConcurrency = 4

// DefaultShadowPolicy returns the shipped sampler configuration.
func DefaultShadowPolicy() ShadowPolicy {
	return ShadowPolicy{
		Rate:            DefaultShadowRate,
		Budget:          DefaultFalsePositiveBudget,
		MinSamples:      DefaultShadowMinSamples,
		Tolerance:       DefaultDivergenceTolerance,
		DisableOnBreach: true,
		MaxConcurrent:   DefaultShadowConcurrency,
	}
}

// Shadow is the shadow/holdout sampler.
//
// # Concurrency
//
// Observe is called from the request path and returns immediately; all work happens on
// a detached goroutine. The latch is read on the request path (Tripped) and written by
// a sampler goroutine, so it is mutex-guarded — a plain bool would be a data race the
// race detector would find and a correctness hole it would not describe.
type Shadow struct {
	policy     ShadowPolicy
	comparator Comparator
	fresh      FreshFunc
	metrics    *Metrics
	alarm      func(Breach)
	logger     *slog.Logger

	// sem bounds in-flight shadow calls. See DefaultShadowConcurrency.
	sem chan struct{}

	mu        sync.Mutex
	sampled   int64
	disagreed int64
	tripped   bool
	breach    Breach

	// inflight lets tests and shutdown wait for outstanding samples rather than
	// sleeping. The request path never touches it.
	inflight sync.WaitGroup
}

// ShadowOption configures a Shadow.
type ShadowOption func(*Shadow)

// WithComparator replaces the default token-overlap comparator.
func WithComparator(c Comparator) ShadowOption {
	return func(s *Shadow) {
		if c != nil {
			s.comparator = c
		}
	}
}

// WithAlarm sets the breach callback (07 §10.3).
//
// The default alarm logs at ERROR with an explicit incident marker. A callback is
// offered because a log line is not a page, and 07 §10.3 says a breach IS an incident
// — the deployment's paging integration goes here.
func WithAlarm(f func(Breach)) ShadowOption {
	return func(s *Shadow) {
		if f != nil {
			s.alarm = f
		}
	}
}

// WithShadowLogger sets the logger the default alarm writes to.
func WithShadowLogger(l *slog.Logger) ShadowOption {
	return func(s *Shadow) {
		if l != nil {
			s.logger = l
		}
	}
}

// NewShadow builds a sampler.
//
// A nil FreshFunc yields a sampler that never samples. That is deliberate rather than
// an error: an integration that has not yet wired the counterfactual call still gets a
// working cache, and Enabled reports the truth so a readiness check can refuse to call
// the deployment production-ready.
func NewShadow(policy ShadowPolicy, fresh FreshFunc, metrics *Metrics, opts ...ShadowOption) *Shadow {
	if policy.Budget <= 0 {
		policy.Budget = DefaultFalsePositiveBudget
	}
	if policy.MinSamples <= 0 {
		policy.MinSamples = DefaultShadowMinSamples
	}
	if policy.MaxConcurrent <= 0 {
		policy.MaxConcurrent = DefaultShadowConcurrency
	}
	if metrics == nil {
		metrics = NewMetrics()
	}

	s := &Shadow{
		policy:     policy,
		comparator: TokenOverlapComparator{Tolerance: policy.Tolerance},
		fresh:      fresh,
		metrics:    metrics,
		logger:     slog.Default(),
		sem:        make(chan struct{}, policy.MaxConcurrent),
	}
	for _, o := range opts {
		o(s)
	}
	if s.alarm == nil {
		s.alarm = s.logBreach
	}
	if s.Enabled() {
		return s
	}
	// Say it out loud. A production semantic tier with no shadow sampling has an
	// unmeasured false-positive rate, which FR-CACHE-010 forbids.
	s.logger.Warn("semantic cache shadow sampling is disabled; the false-positive rate is UNMEASURED in production",
		slog.Float64("rate", policy.Rate),
		slog.Bool("fresh_func_configured", fresh != nil),
		slog.String("requirement", "FR-CACHE-010"))
	return s
}

// Enabled reports whether sampling can actually happen.
func (s *Shadow) Enabled() bool {
	return s != nil && s.fresh != nil && s.policy.Rate > 0
}

// Tripped reports whether the budget has been breached and the tier is latched off.
//
// It is read on the request path, before a hit is served, which is what makes the
// latch a control rather than a notification.
func (s *Shadow) Tripped() (bool, Breach) {
	if s == nil {
		return false, Breach{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tripped, s.breach
}

// Reset clears the latch after a human has diagnosed the breach (07 §10.3's "until
// diagnosed").
//
// It is exported so an operator endpoint can re-arm the tier without a redeploy, and it
// clears the running counts as well as the latch — leaving them would let the same
// historical disagreements re-trip the latch on the next sample.
func (s *Shadow) Reset() {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tripped = false
	s.breach = Breach{}
	s.sampled = 0
	s.disagreed = 0
}

// Wait blocks until every in-flight shadow sample has settled. Tests and shutdown use
// it; the request path never does.
func (s *Shadow) Wait() {
	if s == nil {
		return
	}
	s.inflight.Wait()
}

// Observe decides whether to shadow-sample one semantic hit, and if so runs the
// comparison OFF THE CRITICAL PATH.
//
// It returns immediately in every case. 07 §10.2 requires the fresh call to be "in the
// background, off the critical path", and the reason is stronger than latency: the
// caller has ALREADY been served the cached answer by the time this runs, so a shadow
// call that blocked would be delaying a response that is already complete.
//
// The context is detached with context.WithoutCancel, exactly as the exact tier's
// write-behind is: the request context is cancelled the instant the response is
// written, and a sample that inherited it would be cancelled before it ran — an
// instrument that reports nothing and never says why. The trace values (request id,
// scoped logger) survive the detach, so a sampled comparison is still correlatable to
// the request that produced it.
func (s *Shadow) Observe(ctx context.Context, req *canonical.Request, cached *canonical.Response) {
	if !s.Enabled() || req == nil || cached == nil {
		return
	}
	if !sampleHit(s.policy.Rate) {
		return
	}

	detached := context.WithoutCancel(ctx)
	// Snapshot the cached text now. The response may be mutated by egress (stamping
	// the gateway block) after this returns, and comparing against a mutated copy
	// would make the measurement depend on a race.
	cachedText := answerText(cached)
	cachedCost := cached.Usage.EstimatedCost

	s.inflight.Add(1)
	go func() {
		defer s.inflight.Done()
		s.sample(detached, req, cachedText, cachedCost)
	}()
}

// sample runs one counterfactual comparison.
func (s *Shadow) sample(ctx context.Context, req *canonical.Request, cachedText string, cachedCost *canonical.Cost) {
	select {
	case s.sem <- struct{}{}:
		defer func() { <-s.sem }()
	case <-ctx.Done():
		return
	}

	fresh, err := s.fresh(ctx, req)
	if err != nil || fresh == nil {
		// A failed counterfactual is NOT a disagreement. See
		// Metrics.RecordShadowError: folding provider unhealthiness into the
		// false-positive rate would make the correctness alarm fire on unrelated
		// outages, and an alarm that cries wolf gets muted.
		s.metrics.RecordShadowError()
		return
	}

	// The shadow call cost real money — it is the provider call the cache had just
	// avoided. Recording it is 07 §9.3's honesty requirement: the measurement is a
	// cache cost, and it nets against measured savings.
	spend, _ := spendOf(fresh.Usage.EstimatedCost)
	agreed := s.comparator.Agree(cachedText, answerText(fresh))
	s.metrics.RecordShadow(agreed, spend)

	s.mu.Lock()
	s.sampled++
	if !agreed {
		s.disagreed++
	}
	sampled, disagreed := s.sampled, s.disagreed
	alreadyTripped := s.tripped
	s.mu.Unlock()

	if alreadyTripped || sampled < int64(s.policy.MinSamples) {
		return
	}
	rate := float64(disagreed) / float64(sampled)
	if rate <= s.policy.Budget {
		return
	}

	breach := Breach{
		Rate:       rate,
		Budget:     s.policy.Budget,
		Disagreed:  disagreed,
		Sampled:    sampled,
		Comparator: s.comparator.Name(),
	}

	s.mu.Lock()
	if s.tripped {
		// Another sampler goroutine got here first. One breach, one alarm.
		s.mu.Unlock()
		return
	}
	if s.policy.DisableOnBreach {
		s.tripped = true
	}
	s.breach = breach
	s.mu.Unlock()

	s.metrics.RecordShadowBudgetBreach()
	// The alarm runs LAST, after the latch is set. If the alarm panics or blocks on a
	// paging integration, the tier is already off — the protection must not depend on
	// the notification succeeding.
	s.alarm(breach)

	// The cached cost is not used in the breach payload, but it is deliberately
	// carried this far: a future revision that wants to report "savings taken while
	// the tier was over budget" has the number at hand rather than needing to plumb
	// it again.
	_ = cachedCost
}

// logBreach is the default alarm (07 §10.3).
//
// It logs at ERROR with an explicit incident marker, because 07 §10.3 says a breach IS
// an incident and a warning-level line about correctness would be triaged as noise. The
// message names the action the doc prescribes, so the first responder does not have to
// go and find it.
func (s *Shadow) logBreach(b Breach) {
	s.logger.Error("SEMANTIC CACHE FALSE-POSITIVE BUDGET BREACHED — serving latched OFF",
		slog.Float64("measured_rate", b.Rate),
		slog.Float64("budget", b.Budget),
		slog.Int64("disagreements", b.Disagreed),
		slog.Int64("samples", b.Sampled),
		slog.String("comparator", b.Comparator),
		slog.String("requirement", "NFR-CORR-001"),
		slog.String("action", "raise the similarity threshold or keep the tier disabled for this scope until diagnosed (07 §10.3)"),
		slog.Bool("incident", true))
}

// answerText flattens a canonical response's content for comparison.
//
// Tool calls are included as name plus arguments, because for a tool-bearing response
// the CALL is the answer, and comparing only the prose would judge two responses
// agreeing while they invoked different tools with different arguments. Tool-bearing
// requests are excluded from this tier by default (floor.go), so this is defence for
// the deployment that enables them.
func answerText(resp *canonical.Response) string {
	if resp == nil {
		return ""
	}
	var b strings.Builder
	for _, ch := range resp.Choices {
		if ch.Message.Content != nil {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(*ch.Message.Content)
		}
		for _, tc := range ch.Message.ToolCalls {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(tc.Function.Name)
			b.WriteByte(' ')
			b.WriteString(tc.Function.Arguments)
		}
	}
	return b.String()
}

// sampleHit decides whether one hit is sampled.
//
// It draws from crypto/rand rather than math/rand, and the reason is not paranoia about
// randomness quality. A shared math/rand source is a lock on the request path, and a
// per-goroutine one needs seeding machinery; crypto/rand needs neither and its cost is
// paid on roughly one request in a hundred, which is unmeasurable next to the network
// call it is deciding whether to make. A draw failure returns false — an unsampled hit
// is a lost measurement, while treating a failure as "sample" would let an entropy
// problem turn into a provider-call storm.
func sampleHit(rate float64) bool {
	switch {
	case rate <= 0:
		return false
	case rate >= 1:
		return true
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return false
	}
	// 53 bits, the mantissa width, so the quotient is a uniform float64 in [0, 1).
	const mantissa = 1 << 53
	v := binary.BigEndian.Uint64(b[:]) >> 11
	return float64(v)/float64(mantissa) < rate
}

// LoggerFrom returns the request-scoped logger if one is attached, so a shadow sample's
// log lines correlate with the request that produced it (13 §3.4).
func LoggerFrom(ctx context.Context) *slog.Logger { return obs.Logger(ctx) }
