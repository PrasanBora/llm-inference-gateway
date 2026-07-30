// Command semanticeval measures the semantic cache's false-positive rate against a
// labelled correctness set and recommends a similarity threshold.
//
// It is the Phase 5 gate instrument. FR-CACHE-010 requires that semantic caching be
// evaluatable against a labelled set "so its false-positive rate can be measured
// against the ceiling in NFR-CORR-001", and states that "a semantic cache that cannot
// be measured MUST NOT be enabled in production". This is the thing that measures it.
//
// # Use
//
//	go run ./cmd/semanticeval                      # seed dataset, offline, adversarial embedder
//	go run ./cmd/semanticeval -dataset my.json     # calibrate against your own traffic
//	go run ./cmd/semanticeval -embedder http -endpoint http://embed:8080/v1/embeddings \
//	    -model bge-small-en -dims 384              # calibrate against the model you will ship
//	go run ./cmd/semanticeval -verification off    # what the threshold alone is worth
//
// The exit code is the gate: 0 when some swept threshold meets the budget, 1 when none
// does. That makes it usable directly in CI, which is the point — a threshold change
// that raises the false-positive rate should fail a build, not a postmortem.
//
// # What it prints
//
// A precision/recall sweep with the false-positive rate FIRST, its 95% upper confidence
// bound beside it, and recall reported but never optimized. Then the recommended τ,
// chosen as the LOWEST threshold meeting the false-positive budget — 07-cache-design
// §5.3's tuning objective, which is the inverse of how one tunes a recommender.
//
// Then three caveats that are printed every time and are not decoration: the sample
// size a small labelled set can actually support, the fact that a threshold is valid
// only for the embedding geometry it was measured against, and the distribution risk
// 16-roadmap names for this phase.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic/eval"
)

func main() {
	var (
		datasetPath  = flag.String("dataset", "", "path to a labelled dataset JSON file (default: the embedded seed set)")
		embedderKind = flag.String("embedder", "fake", "embedder: fake | http")
		endpoint     = flag.String("endpoint", "", "embeddings endpoint for -embedder http")
		model        = flag.String("model", "", "embedding model name for -embedder http")
		dims         = flag.Int("dims", 0, "embedding dimensions (required for -embedder http)")
		apiKeyEnv    = flag.String("api-key-env", "", "environment variable holding the embedder credential")
		verification = flag.String("verification", string(semantic.DefaultVerifyMode), "verification gate: off | rules")
		budget       = flag.Float64("budget", semantic.DefaultFalsePositiveBudget, "false-positive budget as a fraction (NFR-CORR-001)")
		timeout      = flag.Duration("timeout", 5*time.Minute, "overall run timeout")
		asJSON       = flag.Bool("json", false, "emit the report as JSON instead of a table")
		showScores   = flag.Bool("scores", false, "list every pair's measured similarity, ascending")
	)
	flag.Parse()

	if err := run(*datasetPath, *embedderKind, *endpoint, *model, *apiKeyEnv, *verification,
		*dims, *budget, *timeout, *asJSON, *showScores); err != nil {
		fmt.Fprintf(os.Stderr, "semanticeval: %v\n", err)
		os.Exit(2)
	}
}

func run(datasetPath, embedderKind, endpoint, model, apiKeyEnv, verification string,
	dims int, budget float64, timeout time.Duration, asJSON, showScores bool) error {

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ds := eval.Dataset{}
	if datasetPath != "" {
		var err error
		ds, err = eval.Load(datasetPath)
		if err != nil {
			return err
		}
	}

	var embedder semantic.Embedder
	switch embedderKind {
	case "fake":
		embedder = semantic.NewFakeEmbedder(dims)
	case "http":
		var err error
		embedder, err = semantic.NewHTTPEmbedder(semantic.HTTPEmbedderConfig{
			Endpoint:   endpoint,
			Model:      model,
			Dimensions: dims,
			// The calibration run is not on anyone's request path, so the tight
			// request-path budget would only make the run flaky. The deadline that
			// matters here is the overall -timeout.
			Timeout: 30 * time.Second,
			APIKey:  envKey(apiKeyEnv),
		})
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown embedder %q (fake | http)", embedderKind)
	}

	// The model verifier is deliberately not offered here. A calibration run that
	// depended on a live model would produce a threshold nobody could reproduce, and
	// 07 §10.2 wants the offline set run "whenever τ or the embedding model changes" —
	// which has to be cheap and deterministic to actually happen.
	verifier := semantic.VerifierFor(semantic.VerifyMode(verification), nil)

	report, err := eval.Run(ctx, eval.Options{
		Dataset:  ds,
		Embedder: embedder,
		Verifier: verifier,
		Budget:   budget,
	})
	if err != nil {
		return err
	}

	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(report); err != nil {
			return fmt.Errorf("encode report: %w", err)
		}
	} else {
		fmt.Print(report.String())
		if ref := report.CalibrationRef(); ref != "" {
			fmt.Printf("\n  config:\n    similarity_threshold: %.4f\n    false_positive_budget: %g\n"+
				"    calibration_ref: %q\n    measured_false_positive_rate: %g\n    measured_negatives: %d\n",
				report.Recommended.Tau, budget, ref,
				report.Recommended.Verified.FalsePositiveRate(), report.Recommended.Verified.Negatives)
		}
		if showScores {
			fmt.Printf("\n  per-pair similarity:\n")
			for _, s := range report.SortedScores() {
				fmt.Printf("    %-10s %.4f\n", s.ID, s.Similarity)
			}
		}
	}

	if !report.Meets() {
		// The gate. A run that cannot find a threshold within budget must fail loudly:
		// FR-CACHE-010 forbids enabling a semantic cache whose false-positive rate is
		// not measured to be within the ceiling.
		os.Exit(1)
	}
	return nil
}

func envKey(name string) func() string {
	if name == "" {
		return nil
	}
	return func() string { return os.Getenv(name) }
}
