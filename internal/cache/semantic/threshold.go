package semantic

import (
	"errors"
	"fmt"
	"math"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// This file is the similarity threshold — 07-cache-design §5.3, §12.2, and
// ADR-0007's central decision.
//
// # The inversion, stated first because everything here depends on it
//
// τ IS TUNED TO A FALSE-POSITIVE BUDGET, NOT TO A HIT RATE. That sentence is the
// whole file. 07 §5.3 puts it as a numbered stance:
//
//	"`τ` is set to bound false-positive rate, not to maximize hits. The tuning
//	objective is 'keep the false-positive rate below an explicit, small budget (the
//	NFR-CORR-001 ceiling, target ≤ 0.1%)', and hit rate is whatever falls out of
//	that. THIS IS THE OPPOSITE OF HOW ONE TUNES A RECOMMENDER, and it is correct
//	here because the doctrine values a miss over a wrong hit."
//
// ADR-0007 rejects the other direction by name — Alternative A, "a permissive
// threshold tuned to maximize hit-rate", rejected because "it optimizes the wrong
// objective" — and 07 §12.5 lists "no hit-rate-maximizing tuning" among the things
// deliberately not built.
//
// So this type carries the budget alongside the number, and Validate refuses a
// threshold that arrived without one. A bare float64 τ would let a future change
// tune it by watching the hit-rate dashboard, which is the exact failure ADR-0007
// forbids; a τ that cannot exist without a recorded budget and a recorded
// calibration cannot be tuned that way by accident.
//
// # Where the number comes from
//
// Not from this file. 07 §5.3 point 2: "`τ` is calibrated per embedding model and
// per workload, empirically. There is no universal good threshold; it depends on
// the embedding model's geometry and the workload's distribution." The instrument
// is eval/, which measures the false-positive rate over a labelled near-miss set at
// each candidate τ and reports the lowest τ that holds the rate under budget.
// CalibrationRef is how a Threshold records that this happened.
//
// # The direction a caller may move it
//
// Freely tighter, never looser (07 §5.3 point 3, §6.3): "A tenant may raise `τ`
// (more conservative) freely; lowering it below the platform floor is gated."
// Effective implements that asymmetry, and it is the same asymmetry the exact
// tier's TTL clamp implements — a caller cannot consent on behalf of the end user
// who would receive the wrong answer.

// Threshold is the semantic tier's risk posture in one value.
type Threshold struct {
	// MinSimilarity is τ: a candidate is a hit only if its cosine similarity to
	// the request meets or exceeds this.
	MinSimilarity float64

	// FalsePositiveBudget is the ceiling τ was calibrated against — the
	// NFR-CORR-001 number, as a fraction (0.001 == 0.1%).
	//
	// It is stored WITH the threshold, not beside it in some other config block,
	// because the two are one decision. A τ whose budget is unknown is a τ nobody
	// can defend, and Validate refuses it.
	FalsePositiveBudget float64

	// EmbeddingModel is the Embedder.Identity() this τ was measured against.
	//
	// It is checked against the live embedder at construction. 07 §5.3: "changing
	// the embedding model changes the vector geometry, which invalidates `τ`" — so
	// a τ calibrated on one model and applied to another is an uncalibrated τ
	// wearing a calibrated one's costume. The partition already makes the old
	// VECTORS unreachable (intent.go); this makes the old THRESHOLD unusable, which
	// is the other half of the same rule.
	EmbeddingModel string

	// CalibrationRef records WHERE the calibration happened — an eval run id, a
	// commit, a report URL. It is free-form because its consumer is a human
	// answering "who chose this number and against what?"
	//
	// It is REQUIRED, and that requirement is FR-CACHE-010 made enforceable: "A
	// semantic cache that cannot be measured MUST NOT be enabled in production."
	// An empty ref means unmeasured, and an unmeasured tier does not serve.
	CalibrationRef string

	// MeasuredFalsePositiveRate is what the calibration run actually observed at
	// MinSimilarity, as a fraction. It is recorded so the gap between the budget
	// and the measurement is visible — a τ measured at exactly its budget has no
	// headroom for a workload shift.
	MeasuredFalsePositiveRate float64

	// MeasuredNegatives is how many labelled non-equivalent pairs the measurement
	// was taken over.
	//
	// It is here because a false-positive rate without a sample size is not a
	// measurement. With N negatives, the smallest non-zero rate observable is 1/N,
	// so a 0.1% ceiling cannot be DEMONSTRATED below N = 1000 — a smaller set can
	// only refute a bad τ, never certify a good one. eval/ reports the confidence
	// bound; this field is what lets a reader of the config see the same limit.
	MeasuredNegatives int
}

// PlatformFloorSimilarity is the lowest τ any deployment may configure.
//
// # Where 0.90 comes from
//
// It is not a measurement — a platform floor cannot be, because it must hold across
// embedding models and workloads that have not been measured yet. It is the point
// below which a similarity claim stops being a claim about equivalence at all. At
// cosine 0.90 in a modern sentence-embedding space, two texts are reliably
// "about the same topic"; they are nowhere near reliably "demand the same answer".
// Serving a cached answer on topical agreement is the failure ADR-0007 describes in
// one line — "What is the capital of Australia?" and "What is the capital of
// Austria?" are embedding-near and answer-different.
//
// The floor's job is to stop a configuration mistake from becoming a correctness
// incident, so it sits where no defensible calibration could land beneath it. A
// deployment that believes its workload justifies less has to prove it with a
// measurement, and 07 §5.3 says lowering past the platform floor is gated — this
// constant is that gate.
const PlatformFloorSimilarity = 0.90

// DefaultMinSimilarity is the shipped τ.
//
// # It is a measurement, not a preference
//
// It is the value eval/'s harness recommends against the only geometry this
// repository can measure without a network: the seed near-miss set under
// FakeEmbedder with rules verification. At 0.985 that run measures 2 false positives
// in 70 labelled negatives (2.86%); at 0.99 it measures 0. The two survivors are the
// dataset's deliberate hard cases — a single ordinary word swapped deep inside a long
// request, which moves the vector barely and gives the rules verifier nothing to key
// on — so the threshold is the only defence that reaches them, and 0.99 is where it
// does. Reproduce with `go run ./cmd/semanticeval`.
//
// Shipping 0.97 instead would mean shipping a default this repository's own harness
// measures as missing NFR-CORR-001's budget by nearly thirtyfold. Threshold.Validate
// would reject it the moment anyone recorded that measurement honestly.
//
// # And it is still not an answer
//
// ADR-0007: "the threshold is configurable but DEFAULTS TO THE CONSERVATIVE END." The
// asymmetry that justifies the conservative end is that setting it too high costs hit
// rate on a tier that is off by default anyway, while setting it too low costs wrong
// answers in every deployment that enables the tier without recalibrating. A shipped
// default should be nearly useless before it is ever dangerous.
//
// 0.99 is nearly useless against a real dense embedder, which typically places genuine
// paraphrases between 0.85 and 0.93 — so a deployment that adopts this number
// unchanged will capture almost nothing. That is the intended outcome: 07 §5.3
// requires per-model, per-workload calibration, this number's real function is to be
// REPLACED by one, and it ships without a CalibrationRef so it cannot serve until it
// has been.
const DefaultMinSimilarity = 0.99

// DefaultFalsePositiveBudget is the NFR-CORR-001 ceiling: ≤ 0.1%, as a fraction.
//
// 02 §3.4 states it as a target rather than a law ("The specific number is a
// starting target to calibrate against real data"), but it is the number the
// product requirement names, the number 13 §10.2's correctness SLO is written
// against, and the number 07 §5.3 tells the threshold to bound. So it is the
// default budget, and a deployment that wants a different one states it explicitly
// rather than inheriting a silence.
const DefaultFalsePositiveBudget = 0.001

// ErrUncalibrated reports a Threshold that cannot be used because nobody measured
// it. See Threshold.CalibrationRef and FR-CACHE-010.
var ErrUncalibrated = errors.New("semantic: threshold has no recorded calibration")

// Validate reports whether this Threshold may be used to serve.
//
// It is called at construction, so a misconfigured deployment gets permanent misses
// and a startup complaint rather than a silently loose cache. Every rule below
// resolves toward NOT serving, because "when any signal is ambiguous... the cache
// resolves the ambiguity by missing" (07 §2).
func (t Threshold) Validate(emb Embedder) error {
	if math.IsNaN(t.MinSimilarity) {
		return errors.New("semantic: threshold is NaN; every comparison against it would be false")
	}
	if t.MinSimilarity < PlatformFloorSimilarity {
		return fmt.Errorf("semantic: threshold %.4f is below the platform floor %.2f; "+
			"lowering past the floor is gated (07 §5.3)", t.MinSimilarity, PlatformFloorSimilarity)
	}
	if t.MinSimilarity > 1.0 {
		// Cosine similarity is bounded by 1, so a τ above it can never be met.
		// That is safe but it is certainly a mistake, and a tier that can never hit
		// should say so rather than look healthy.
		return fmt.Errorf("semantic: threshold %.4f exceeds the maximum cosine similarity of 1.0", t.MinSimilarity)
	}
	if t.FalsePositiveBudget <= 0 || t.FalsePositiveBudget >= 1 {
		return fmt.Errorf("semantic: false-positive budget %.6f is not a fraction in (0,1); "+
			"τ must be tuned to a budget, not to a hit rate (07 §5.3, ADR-0007)", t.FalsePositiveBudget)
	}
	if t.CalibrationRef == "" {
		// FR-CACHE-010: "A semantic cache that cannot be measured MUST NOT be
		// enabled in production."
		return ErrUncalibrated
	}
	if t.MeasuredFalsePositiveRate > t.FalsePositiveBudget {
		// The calibration itself says this τ misses its budget. Serving anyway
		// would make the budget decorative.
		return fmt.Errorf("semantic: calibration %q measured a false-positive rate of %.4f%% at τ=%.4f, "+
			"above the budget of %.4f%%", t.CalibrationRef,
			t.MeasuredFalsePositiveRate*100, t.MinSimilarity, t.FalsePositiveBudget*100)
	}
	if emb != nil && t.EmbeddingModel != "" && t.EmbeddingModel != emb.Identity() {
		return fmt.Errorf("semantic: threshold was calibrated against embedder %q but the configured "+
			"embedder is %q; a τ from another geometry is uncalibrated (07 §5.3)",
			t.EmbeddingModel, emb.Identity())
	}
	return nil
}

// Effective returns the τ to apply to one request, honoring per-request tightening
// (07 §5.3, §6.3).
//
// # The one caller-facing knob
//
// canonical.CacheControl.MaxSimilarityDistance is a DISTANCE, while τ is a
// SIMILARITY, and the two are duals: distance = 1 − similarity, which is the cosine
// distance the vector store's own vocabulary uses. So a caller asking for a maximum
// distance of 0.01 is asking for a minimum similarity of 0.99 — tighter than the
// 0.97 default, and honored.
//
// # The asymmetry
//
// A request may only TIGHTEN. The effective τ is the MAXIMUM of the platform's and
// the request's, so:
//
//	max_similarity_distance: 0.01  →  τ = max(0.97, 0.99) = 0.99   honored
//	max_similarity_distance: 0.20  →  τ = max(0.97, 0.80) = 0.97   clamped
//
// The clamp is silent rather than an error, for the same reason the exact tier's TTL
// clamp is silent: rejecting the request over a cache hint would let a cache
// directive fail a call the cache exists only to accelerate (04 §2.5).
//
// # The degenerate case, which is useful
//
// max_similarity_distance: 0 asks for τ = 1.0 — only an identical vector matches.
// That is how a caller opts OUT of semantic matching per request without a
// dedicated directive, and it works because the direction it moves the threshold is
// the direction the platform always honors.
func (t Threshold) Effective(cc *canonical.CacheControl) (tau float64, tightened bool) {
	tau = t.MinSimilarity
	if cc == nil || cc.MaxSimilarityDistance == nil {
		return tau, false
	}
	d := *cc.MaxSimilarityDistance
	if math.IsNaN(d) {
		// A NaN distance is no signal. Ignoring it leaves the platform τ in force,
		// which is the conservative reading; converting it to a similarity would
		// produce a NaN τ and every comparison against it would be false — a tier
		// that silently never hits, for a reason no metric would name.
		return tau, false
	}
	if d < 0 {
		// A negative distance is not expressible as a similarity ≤ 1. Read as the
		// tightest possible request, which is the safe direction for a malformed
		// value.
		return 1.0, true
	}
	requested := 1.0 - d
	if requested > tau {
		return requested, true
	}
	return tau, false
}

// Admits reports whether a candidate's similarity clears the effective threshold
// for one request.
//
// The comparison is `>=`, matching 07 §5.1 step [4]'s `s ≥ τ_high`. It is written
// as a single method used by exactly one call site so that the threshold is applied
// in ONE place: a second copy of `sim >= tau` somewhere else is how a tier ends up
// with two thresholds, one of which nobody is watching.
//
// A NaN similarity returns false. That is not a formality — NaN fails every
// comparison, so an inverted implementation (`if sim < tau { miss }`) would treat a
// NaN as a HIT. Writing the predicate positively means a malformed similarity
// resolves to a miss by construction.
func (t Threshold) Admits(similarity float64, cc *canonical.CacheControl) bool {
	tau, _ := t.Effective(cc)
	if math.IsNaN(similarity) {
		return false
	}
	return similarity >= tau
}

// DefaultThreshold returns the shipped platform threshold.
//
// It has NO CalibrationRef, so it does not Validate and a deployment that adopts it
// unmodified gets a semantic tier that never serves. That is the intended behavior,
// not an oversight: 07 §5.3 says τ must be calibrated per embedding model and per
// workload, and FR-CACHE-010 says an unmeasurable semantic cache must not run. The
// only way to a servable threshold is through eval/.
func DefaultThreshold() Threshold {
	return Threshold{
		MinSimilarity:       DefaultMinSimilarity,
		FalsePositiveBudget: DefaultFalsePositiveBudget,
	}
}
