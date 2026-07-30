// Package eval is the semantic cache's correctness evaluation harness — the
// instrument FR-CACHE-010 requires and Phase 5's exit criteria gate on.
//
// # Why it exists
//
// FR-CACHE-010: "Semantic caching MUST be evaluatable against a labeled correctness
// set so its false-positive rate can be measured against the ceiling in NFR-CORR-001.
// A SEMANTIC CACHE THAT CANNOT BE MEASURED MUST NOT BE ENABLED IN PRODUCTION."
//
// 07-cache-design §5.3 says where the threshold comes from: "`τ` is chosen from a
// labeled evaluation set (pairs judged equivalent / non-equivalent by humans or a
// strong judge model) by measuring precision at each candidate threshold and picking
// THE LOWEST `τ` THAT HOLDS PRECISION ABOVE TARGET." §10.2 lists offline evaluation
// sets among the four false-positive instruments, "run whenever `τ` or the embedding
// model changes, producing precision/recall curves that set `τ` BEFORE a change
// ships."
//
// 16-roadmap's Phase 5 exit criteria: "The semantic cache's false-positive rate is
// measured and within the NFR-6 bound owned by 02; the threshold is documented and
// tunable."
//
// # The inversion this harness enforces
//
// It sweeps τ and reports, at each one, the false-positive rate FIRST and the recall
// second, and it RECOMMENDS the lowest τ whose false-positive rate is within budget.
// Recall never enters the recommendation. That is 07 §5.3's tuning objective
// implemented as an algorithm: "keep the false-positive rate below an explicit, small
// budget, and hit rate is whatever falls out of that."
//
// A harness that recommended the τ maximizing F1, or accuracy, or hit rate, would be
// ADR-0007's rejected Alternative A wearing a lab coat.
//
// # What a zero on this dataset does and does not mean
//
// Read Report.String()'s caveats, which are printed with every run and are not
// decoration. Three limits are structural:
//
//  1. SAMPLE SIZE. With N labelled negatives, the smallest non-zero rate observable is
//     1/N. NFR-CORR-001's 0.1% ceiling cannot be DEMONSTRATED below roughly 2,700
//     negatives (Report.RequiredNegatives computes it). The seed set is far smaller,
//     so it can REFUTE a bad threshold and cannot CERTIFY a good one. Production
//     shadow sampling (07 §10.2, semantic/measure.go) is the instrument with the
//     volume to certify.
//
//  2. GEOMETRY. The default embedder is semantic.FakeEmbedder, which is deliberately
//     adversarial — it reproduces the failure modes 07 §3.2 attributes to real
//     embedding models and reproduces nothing else. A τ chosen against it does not
//     transfer to a production embedder, which is why semantic.Threshold refuses to
//     serve without a CalibrationRef naming the model it was measured on.
//
//  3. DISTRIBUTION. 16-roadmap names "a similarity threshold tuned to a benchmark that
//     does not match production distribution" as a Phase 5 key risk. This dataset is a
//     hand-built adversarial set, not a sample of anyone's traffic. Its purpose is to
//     make the known-hard cases fail loudly, not to predict a production rate.
package eval

import (
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
)

// Kind distinguishes what a positive pair is testing.
//
// It exists because the two kinds have completely different meanings for recall, and
// reporting one number over both would mislead. See Outcome.
type Kind string

// The positive-pair kinds.
const (
	// KindSurface is a pair that differs only in surface form — whitespace,
	// punctuation, filler, politeness. These are the savings the semantic tier
	// captures that the EXACT tier structurally cannot: cache/key.go deliberately
	// declines whitespace and Unicode folding, because folding them would re-introduce
	// a probabilistic claim into the tier whose whole value is that it makes none. So
	// these are genuine, and any embedder places them close.
	KindSurface Kind = "surface"

	// KindSemantic is a genuine reworded paraphrase — different words, same question.
	// These are the large savings 07 §1 describes, and they are the ones a LEXICAL
	// stand-in embedder cannot find. Recall on this kind measures the embedder, not
	// the cache, and the report says so.
	KindSemantic Kind = "semantic"
)

// Pair is one labelled example.
type Pair struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	A        string `json:"a"`
	B        string `json:"b"`

	// Equivalent is the LABEL: true if a single correct answer serves both requests.
	// False means the pair is a near-miss — similar, and must not share an answer.
	Equivalent bool `json:"equivalent"`

	// Kind applies to equivalent pairs only. See Kind.
	Kind Kind `json:"kind,omitempty"`

	// Note records why the pair is labelled as it is. It is not decoration: a
	// labelled correctness set whose labels cannot be defended is not a correctness
	// set, and the note is where the defence lives.
	Note string `json:"note"`
}

// Dataset is a labelled correctness set.
type Dataset struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Pairs       []Pair `json:"pairs"`
}

// Negatives and Positives count the two label classes.
func (d Dataset) Negatives() int {
	n := 0
	for _, p := range d.Pairs {
		if !p.Equivalent {
			n++
		}
	}
	return n
}

// Positives counts equivalent pairs.
func (d Dataset) Positives() int { return len(d.Pairs) - d.Negatives() }

//go:embed data/nearmiss.json
var seedJSON []byte

// Seed returns the shipped near-miss dataset.
func Seed() (Dataset, error) {
	var d Dataset
	if err := json.Unmarshal(seedJSON, &d); err != nil {
		return Dataset{}, fmt.Errorf("eval: parse seed dataset: %w", err)
	}
	if err := d.Validate(); err != nil {
		return Dataset{}, err
	}
	return d, nil
}

// Load reads a dataset from a JSON file, so a deployment can calibrate against its own
// traffic rather than against this package's opinion of hard cases.
func Load(path string) (Dataset, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Dataset{}, fmt.Errorf("eval: read dataset %s: %w", path, err)
	}
	var d Dataset
	if err := json.Unmarshal(raw, &d); err != nil {
		return Dataset{}, fmt.Errorf("eval: parse dataset %s: %w", path, err)
	}
	if err := d.Validate(); err != nil {
		return Dataset{}, err
	}
	return d, nil
}

// Validate rejects a dataset that cannot support a measurement.
//
// The duplicate-id check is not pedantry: a duplicated id means a pair was probably
// pasted twice, which double-counts it in the denominator and quietly changes the
// measured rate.
func (d Dataset) Validate() error {
	if len(d.Pairs) == 0 {
		return fmt.Errorf("eval: dataset %q is empty", d.Name)
	}
	seen := make(map[string]bool, len(d.Pairs))
	for _, p := range d.Pairs {
		switch {
		case p.ID == "":
			return fmt.Errorf("eval: dataset %q has a pair with no id", d.Name)
		case seen[p.ID]:
			return fmt.Errorf("eval: dataset %q has duplicate pair id %q", d.Name, p.ID)
		case p.A == "" || p.B == "":
			return fmt.Errorf("eval: pair %q has an empty side", p.ID)
		case p.Note == "":
			return fmt.Errorf("eval: pair %q has no note; an undefended label is not a label", p.ID)
		}
		seen[p.ID] = true
	}
	if d.Negatives() == 0 {
		return fmt.Errorf("eval: dataset %q has no non-equivalent pairs; "+
			"a set with no negatives cannot measure a false-positive rate", d.Name)
	}
	return nil
}

// Options configure a run.
type Options struct {
	// Dataset is the labelled set. Zero value means Seed.
	Dataset Dataset

	// Embedder is the geometry under test. Nil means semantic.NewFakeEmbedder — the
	// adversarial stand-in, which is right for CI and wrong for choosing a production
	// threshold. See this package's doc comment.
	Embedder semantic.Embedder

	// Verifier is the verify-before-serve gate (07 §6.4). Nil means the rules
	// verifier, matching the package default.
	Verifier semantic.Verifier

	// Thresholds is the τ sweep. Empty means DefaultThresholds.
	Thresholds []float64

	// Budget is the false-positive ceiling the recommendation is made against. Zero
	// means semantic.DefaultFalsePositiveBudget (NFR-CORR-001).
	Budget float64
}

// DefaultThresholds is the τ sweep.
//
// It starts at the platform floor and never goes below it, because a τ under the floor
// is not a candidate a run may recommend (semantic.PlatformFloorSimilarity). The steps
// tighten as τ rises — 0.01 up to 0.97, then 0.005 — because that is where the
// decision lives, and a uniform sweep would spend most of its rows on thresholds
// nobody would consider.
func DefaultThresholds() []float64 {
	var out []float64
	for t := semantic.PlatformFloorSimilarity; t < 0.97-1e-9; t += 0.01 {
		out = append(out, round4(t))
	}
	for t := 0.97; t < 0.9999; t += 0.005 {
		out = append(out, round4(t))
	}
	return out
}

func round4(f float64) float64 { return math.Round(f*10000) / 10000 }

// Outcome is one threshold's confusion counts under one gate.
type Outcome struct {
	// FalsePositives is the count that matters: non-equivalent pairs the gate would
	// have served from cache. Each one is a confidently wrong answer.
	FalsePositives int
	Negatives      int

	// TruePositives and Positives give recall, which is reported and never optimized.
	TruePositives int
	Positives     int

	// The surface/semantic recall split. See Kind.
	SurfaceTrue  int
	SurfaceTotal int
	SemanticTrue int
	SemanticSize int
}

// FalsePositiveRate is the point estimate.
func (o Outcome) FalsePositiveRate() float64 {
	if o.Negatives == 0 {
		return 0
	}
	return float64(o.FalsePositives) / float64(o.Negatives)
}

// Recall is the fraction of genuinely-equivalent pairs the gate would have served.
func (o Outcome) Recall() float64 {
	if o.Positives == 0 {
		return 0
	}
	return float64(o.TruePositives) / float64(o.Positives)
}

// SurfaceRecall is recall over surface-variant pairs — the savings the exact tier
// structurally cannot capture.
func (o Outcome) SurfaceRecall() float64 {
	if o.SurfaceTotal == 0 {
		return 0
	}
	return float64(o.SurfaceTrue) / float64(o.SurfaceTotal)
}

// SemanticRecall is recall over genuinely reworded paraphrases.
func (o Outcome) SemanticRecall() float64 {
	if o.SemanticSize == 0 {
		return 0
	}
	return float64(o.SemanticTrue) / float64(o.SemanticSize)
}

// UpperBound95 is the one-sided 95% upper confidence bound on the false-positive rate.
//
// # Why the bound and not just the rate
//
// Because zero observed false positives in a small sample is not evidence of a small
// rate, and reporting "0.00%" without a bound is the single easiest way to make a
// semantic cache look safe. With no events in N trials the true rate could plausibly
// be as high as roughly 3/N — the rule of three — so 0 of 75 bounds the rate at about
// 4%, forty times NFR-CORR-001's ceiling.
//
// The implementation is the Wilson score interval's upper limit, which agrees with the
// rule of three at k=0 and stays well-behaved for small k where the normal
// approximation does not.
func (o Outcome) UpperBound95() float64 {
	n := float64(o.Negatives)
	if n == 0 {
		return 1
	}
	const z = 1.6449 // one-sided 95%
	k := float64(o.FalsePositives)
	p := k / n
	z2 := z * z
	denom := 1 + z2/n
	center := (p + z2/(2*n)) / denom
	half := (z / denom) * math.Sqrt(p*(1-p)/n+z2/(4*n*n))
	return math.Min(1, center+half)
}

// Row is one threshold's result under both gates.
type Row struct {
	Tau float64

	// ThresholdOnly is 07 §6.4's stated default: serve on similarity alone.
	ThresholdOnly Outcome

	// Verified adds verify-before-serve (07 §6.4). The gap between the two IS
	// 07 §10.2's "free measurement of the threshold's error" computed offline.
	Verified Outcome
}

// Failure is one pair the recommended configuration would have got wrong.
type Failure struct {
	Pair       Pair
	Similarity float64
}

// Report is a run's result.
type Report struct {
	Dataset     string
	Description string
	Embedder    string
	Verifier    string
	Budget      float64

	NegativeCount int
	PositiveCount int

	Rows []Row

	// Recommended is the lowest τ whose VERIFIED false-positive rate is within budget,
	// or nil when no swept τ meets it. Recall is not consulted. See this package's doc
	// comment on the inversion.
	Recommended *Row

	// RequiredNegatives is how many labelled negatives a dataset would need before a
	// clean run could actually certify Budget, rather than merely fail to refute it.
	RequiredNegatives int

	// Residual lists the non-equivalent pairs that still slip through at the
	// recommended τ. It is empty on a clean run and is the first thing to read when it
	// is not.
	Residual []Failure

	// Scores is every pair's measured similarity, for diagnosing a surprising row.
	Scores map[string]float64
}

// Meets reports whether any swept threshold met the budget.
func (r Report) Meets() bool { return r.Recommended != nil }

// Run measures the false-positive rate across the threshold sweep.
func Run(ctx context.Context, opts Options) (Report, error) {
	ds := opts.Dataset
	if len(ds.Pairs) == 0 {
		var err error
		ds, err = Seed()
		if err != nil {
			return Report{}, err
		}
	}
	if err := ds.Validate(); err != nil {
		return Report{}, err
	}

	emb := opts.Embedder
	if emb == nil {
		emb = semantic.NewFakeEmbedder(0)
	}
	ver := opts.Verifier
	if ver == nil {
		ver = semantic.VerifierFor(semantic.DefaultVerifyMode, nil)
	}
	taus := opts.Thresholds
	if len(taus) == 0 {
		taus = DefaultThresholds()
	}
	budget := opts.Budget
	if budget <= 0 {
		budget = semantic.DefaultFalsePositiveBudget
	}

	// Similarity and verification are computed ONCE per pair and reused across the
	// sweep. That is not only faster: it guarantees every row is scored against the
	// same numbers, so a difference between two rows is the threshold and nothing
	// else.
	type scored struct {
		pair       Pair
		similarity float64
		verified   bool
	}
	scoredPairs := make([]scored, 0, len(ds.Pairs))
	scores := make(map[string]float64, len(ds.Pairs))

	for _, p := range ds.Pairs {
		va, err := emb.Embed(ctx, normalize(p.A))
		if err != nil {
			return Report{}, fmt.Errorf("eval: embed pair %q side A: %w", p.ID, err)
		}
		vb, err := emb.Embed(ctx, normalize(p.B))
		if err != nil {
			return Report{}, fmt.Errorf("eval: embed pair %q side B: %w", p.ID, err)
		}
		sim := cosine(va, vb)

		// The verifier sees the SAME normalized text the embedder saw, exactly as it
		// does on the request path (semantic.IntentText normalizes once and both the
		// embedding and the verification read the result). A harness that fed the
		// verifier raw text would be measuring a verifier the gateway does not run.
		ok, err := ver.Verify(ctx, normalize(p.A), normalize(p.B))
		if err != nil {
			return Report{}, fmt.Errorf("eval: verify pair %q: %w", p.ID, err)
		}

		scoredPairs = append(scoredPairs, scored{pair: p, similarity: sim, verified: ok})
		scores[p.ID] = sim
	}

	rep := Report{
		Dataset:           ds.Name,
		Description:       ds.Description,
		Embedder:          emb.Identity(),
		Verifier:          ver.Name(),
		Budget:            budget,
		NegativeCount:     ds.Negatives(),
		PositiveCount:     ds.Positives(),
		RequiredNegatives: RequiredNegatives(budget),
		Scores:            scores,
	}

	for _, tau := range taus {
		row := Row{Tau: tau}
		for _, s := range scoredPairs {
			above := s.similarity >= tau
			served := above && s.verified

			if !s.pair.Equivalent {
				row.ThresholdOnly.Negatives++
				row.Verified.Negatives++
				if above {
					row.ThresholdOnly.FalsePositives++
				}
				if served {
					row.Verified.FalsePositives++
				}
				continue
			}

			row.ThresholdOnly.Positives++
			row.Verified.Positives++
			if above {
				row.ThresholdOnly.TruePositives++
			}
			if served {
				row.Verified.TruePositives++
			}
			switch s.pair.Kind {
			case KindSurface:
				row.ThresholdOnly.SurfaceTotal++
				row.Verified.SurfaceTotal++
				if above {
					row.ThresholdOnly.SurfaceTrue++
				}
				if served {
					row.Verified.SurfaceTrue++
				}
			case KindSemantic:
				row.ThresholdOnly.SemanticSize++
				row.Verified.SemanticSize++
				if above {
					row.ThresholdOnly.SemanticTrue++
				}
				if served {
					row.Verified.SemanticTrue++
				}
			}
		}
		rep.Rows = append(rep.Rows, row)
	}

	// The recommendation: the LOWEST τ whose verified false-positive rate is within
	// budget. Lowest, because among thresholds that meet the correctness bar the one
	// that captures the most savings is preferred — that is the only place in this
	// harness where hit rate is consulted at all, and it is consulted strictly AFTER
	// the correctness constraint has already selected the feasible set (07 §5.3:
	// "picking the lowest `τ` that holds precision above target").
	for i := range rep.Rows {
		if rep.Rows[i].Verified.FalsePositiveRate() <= budget {
			rep.Recommended = &rep.Rows[i]
			break
		}
	}

	if rep.Recommended != nil {
		tau := rep.Recommended.Tau
		for _, s := range scoredPairs {
			if !s.pair.Equivalent && s.similarity >= tau && s.verified {
				rep.Residual = append(rep.Residual, Failure{Pair: s.pair, Similarity: s.similarity})
			}
		}
	}
	return rep, nil
}

// RequiredNegatives returns how many labelled negatives are needed before a run with
// ZERO observed false positives can bound the true rate at budget.
//
// It solves Outcome.UpperBound95 for k = 0. For NFR-CORR-001's 0.1% it lands near
// 2,700 — which is the honest reason the seed dataset is a refutation instrument and
// production shadow sampling is the certification instrument.
func RequiredNegatives(budget float64) int {
	if budget <= 0 || budget >= 1 {
		return 0
	}
	for n := 1; n <= 1_000_000; n *= 2 {
		if (Outcome{Negatives: n}).UpperBound95() <= budget {
			// Binary-search back down for the smallest n, so the reported number is
			// the requirement rather than a power of two above it.
			lo, hi := n/2, n
			for lo < hi {
				mid := (lo + hi) / 2
				if (Outcome{Negatives: mid}).UpperBound95() <= budget {
					hi = mid
				} else {
					lo = mid + 1
				}
			}
			return lo
		}
	}
	return 0
}

// normalize mirrors what the request path embeds, so the harness measures the same
// text the gateway would.
func normalize(s string) string { return strings.Join(strings.Fields(s), " ") }

// cosine is the similarity the index computes. Both vectors are unit length by the
// Embedder contract, so this is the dot product, accumulated in float64 for the reason
// semantic/index.go gives.
func cosine(a, b []float32) float64 {
	if len(a) != len(b) {
		return 0
	}
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

// String renders the report, caveats included.
//
// The caveats are printed with EVERY run, not tucked into documentation, because the
// number above them is the one a reader will quote and the caveats are what stop it
// from being quoted as something it is not.
func (r Report) String() string {
	var b strings.Builder

	fmt.Fprintf(&b, "semantic cache false-positive evaluation\n")
	fmt.Fprintf(&b, "  dataset    %s (%d negatives, %d positives)\n", r.Dataset, r.NegativeCount, r.PositiveCount)
	fmt.Fprintf(&b, "  embedder   %s\n", r.Embedder)
	fmt.Fprintf(&b, "  verifier   %s\n", r.Verifier)
	fmt.Fprintf(&b, "  budget     %.4f%%  (NFR-CORR-001)\n\n", r.Budget*100)

	fmt.Fprintf(&b, "  %-8s | %-28s | %-28s | %s\n", "tau", "threshold-only", "threshold+verify", "recall (surface/semantic)")
	fmt.Fprintf(&b, "  %-8s | %-28s | %-28s | %s\n", "", "fp    rate     ub95", "fp    rate     ub95", "")
	fmt.Fprintf(&b, "  %s\n", strings.Repeat("-", 108))
	for i := range r.Rows {
		row := r.Rows[i]
		marker := " "
		if r.Recommended != nil && r.Recommended.Tau == row.Tau {
			marker = "*"
		}
		fmt.Fprintf(&b, "%s %-8.4f | %-4d %6.2f%% %7.2f%% | %-4d %6.2f%% %7.2f%% | %5.1f%% (%.0f%%/%.0f%%)\n",
			marker, row.Tau,
			row.ThresholdOnly.FalsePositives, row.ThresholdOnly.FalsePositiveRate()*100, row.ThresholdOnly.UpperBound95()*100,
			row.Verified.FalsePositives, row.Verified.FalsePositiveRate()*100, row.Verified.UpperBound95()*100,
			row.Verified.Recall()*100, row.Verified.SurfaceRecall()*100, row.Verified.SemanticRecall()*100)
	}

	b.WriteString("\n")
	if r.Recommended == nil {
		fmt.Fprintf(&b, "  RESULT: NO threshold in the sweep meets the %.4f%% budget.\n", r.Budget*100)
		b.WriteString("  The tier must not be enabled against this embedder and this workload\n")
		b.WriteString("  (FR-CACHE-010). Tighten the floor, strengthen verification, or narrow\n")
		b.WriteString("  the eligible request classes — do NOT relax the budget (ADR-0007).\n")
	} else {
		rec := *r.Recommended
		fmt.Fprintf(&b, "  RECOMMENDED tau = %.4f\n", rec.Tau)
		fmt.Fprintf(&b, "    measured false-positive rate  %d/%d = %.4f%%  (95%% upper bound %.2f%%)\n",
			rec.Verified.FalsePositives, rec.Verified.Negatives,
			rec.Verified.FalsePositiveRate()*100, rec.Verified.UpperBound95()*100)
		fmt.Fprintf(&b, "    threshold alone would have served %d of %d (%.2f%%) — the verifier's contribution\n",
			rec.ThresholdOnly.FalsePositives, rec.ThresholdOnly.Negatives, rec.ThresholdOnly.FalsePositiveRate()*100)
		fmt.Fprintf(&b, "    recall %.1f%% overall, %.1f%% surface-variant, %.1f%% reworded\n",
			rec.Verified.Recall()*100, rec.Verified.SurfaceRecall()*100, rec.Verified.SemanticRecall()*100)
		b.WriteString("    tau was chosen as the LOWEST threshold meeting the false-positive budget.\n")
		b.WriteString("    Recall did not enter the choice (07 §5.3, ADR-0007).\n")
	}

	if len(r.Residual) > 0 {
		b.WriteString("\n  RESIDUAL FALSE POSITIVES at the recommended threshold:\n")
		for _, f := range r.Residual {
			fmt.Fprintf(&b, "    %-10s sim=%.4f  %s\n", f.Pair.ID, f.Similarity, f.Pair.Note)
		}
	}

	b.WriteString("\n  READ THIS BEFORE QUOTING THE NUMBER ABOVE\n")
	fmt.Fprintf(&b, "  1. SAMPLE SIZE. %d negatives cannot demonstrate a %.4f%% rate. Zero observed\n",
		r.NegativeCount, r.Budget*100)
	fmt.Fprintf(&b, "     failures here bounds the true rate at %.2f%%, not at the budget. Certifying\n",
		(Outcome{Negatives: r.NegativeCount}).UpperBound95()*100)
	fmt.Fprintf(&b, "     the budget needs about %d negatives, or production shadow sampling\n", r.RequiredNegatives)
	b.WriteString("     (07 §10.2), which is the only instrument with that volume.\n")
	fmt.Fprintf(&b, "  2. GEOMETRY. This tau is calibrated for embedder %q ONLY. A different\n", r.Embedder)
	b.WriteString("     embedding model has a different geometry and invalidates it (07 §5.3, §5.5).\n")
	b.WriteString("  3. DISTRIBUTION. This is a hand-built adversarial set, not a sample of production\n")
	b.WriteString("     traffic. A threshold tuned to a benchmark that does not match the production\n")
	b.WriteString("     distribution is a named Phase 5 risk (16-roadmap §9).\n")

	return b.String()
}

// CalibrationRef renders a config-ready calibration reference for the recommended row,
// so the number that goes into `calibration_ref` names the run that produced it rather
// than being invented at config-writing time.
func (r Report) CalibrationRef() string {
	if r.Recommended == nil {
		return ""
	}
	return fmt.Sprintf("%s@%s:tau=%.4f:fp=%d/%d",
		r.Dataset, r.Embedder, r.Recommended.Tau,
		r.Recommended.Verified.FalsePositives, r.Recommended.Verified.Negatives)
}

// SortedScores returns every pair's similarity, ascending. It exists for a human
// staring at a surprising row.
func (r Report) SortedScores() []struct {
	ID         string
	Similarity float64
} {
	out := make([]struct {
		ID         string
		Similarity float64
	}, 0, len(r.Scores))
	for id, s := range r.Scores {
		out = append(out, struct {
			ID         string
			Similarity float64
		}{id, s})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Similarity < out[j].Similarity })
	return out
}
