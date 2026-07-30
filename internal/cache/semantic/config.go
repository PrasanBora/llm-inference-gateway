package semantic

import (
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"
)

// This file is the semantic tier's configuration surface.
//
// # Why it lives here and not in internal/config
//
// internal/config/config.go owns the gateway's config schema and is not this
// package's to edit. So the tier ships its own yaml-tagged Config and one splice
// point: adding
//
//	Semantic semantic.Config `yaml:"semantic"`
//
// to config.Cache is the entire integration on the config side. That keeps the
// schema next to the code that gives it meaning — the comment explaining why
// `similarity_threshold` cannot be lowered without an eval run belongs beside the
// eval harness, not in a file about server ports — and it means a change to this
// tier's knobs does not touch a file every other subsystem also edits.
//
// # Every default is off or conservative
//
// ADR-0007's opt-in is expressed three times in the zero value (see Policy), and
// Config preserves all three: `enabled` is false, `safe_classes` is empty, and
// `calibration_ref` is empty so the threshold does not validate. A deployment that
// pastes this block in with only `enabled: true` gets a tier that still refuses to
// serve, and Cache.Ready says which of the three is missing.
//
// # FR-CACHE-007
//
// "The similarity threshold, TTL, and per-class enable/disable for semantic caching
// MUST be configurable and hot-reloadable, so the correctness/savings trade-off can
// be tuned without a deploy." Every field below is data, and Policy is a value type
// read per request from a snapshot (ADR-0014), so a reload swaps the snapshot and the
// next request reads the new policy. The one field that is NOT hot-swappable is the
// embedder identity, and deliberately: changing it changes the index partition
// (intent.go), so it is a migration, not a config edit (07 §5.5).

// Config is the YAML schema for the semantic cache.
//
// Splice it into the gateway config as `cache.semantic`.
type Config struct {
	// Enabled is the tier's kill switch. Default false (ADR-0007).
	Enabled bool `yaml:"enabled"`

	// SafeClasses lists the operator-declared workload classes eligible for
	// semantic matching. Empty — the default — means nothing is eligible.
	//
	// A class is assigned by policy from the principal and the route, NEVER read
	// from the request body: a caller who could name their own class could opt
	// themselves into the tier, which 07 §6.3 reserves to the platform.
	SafeClasses []string `yaml:"safe_classes"`

	// SimilarityThreshold is τ. It may not be set below
	// PlatformFloorSimilarity (07 §5.3: "lowering it below the platform floor is
	// gated"), and it is meaningless without CalibrationRef.
	SimilarityThreshold float64 `yaml:"similarity_threshold"`

	// FalsePositiveBudget is the ceiling τ was tuned to — NFR-CORR-001's number as a
	// fraction. It is REQUIRED alongside the threshold, because a τ without a budget
	// is a τ that was tuned to something else, and the only other thing to tune it to
	// is hit rate (ADR-0007 Alternative A, rejected).
	FalsePositiveBudget float64 `yaml:"false_positive_budget"`

	// CalibrationRef records the eval run that chose the threshold — a run id, a
	// commit, a report URL. REQUIRED: FR-CACHE-010 forbids running a semantic cache
	// that cannot be measured, and an empty ref means unmeasured.
	CalibrationRef string `yaml:"calibration_ref"`

	// MeasuredFalsePositiveRate and MeasuredNegatives are what the calibration
	// observed and over how many labelled non-equivalent pairs. Both are recorded in
	// config rather than only in a report so that the number and its sample size
	// travel with the threshold they justify — a rate without a denominator cannot
	// be read (see Metrics.FalsePositiveRate on the rule of three).
	MeasuredFalsePositiveRate float64 `yaml:"measured_false_positive_rate"`
	MeasuredNegatives         int     `yaml:"measured_negatives"`

	// Verification selects the confidence gate: off | rules | rules+model
	// (07 §6.4). Default rules; see verify.go for why that departs from the doc.
	Verification string `yaml:"verification"`

	// MaxUserTurns and MaxIntentRunes bound what may be embedded. See intent.go.
	MaxUserTurns   int `yaml:"max_user_turns"`
	MaxIntentRunes int `yaml:"max_intent_runes"`

	// AllowToolRequests admits tool-bearing requests. Default false, stricter than
	// the exact tier; see Policy.AllowToolRequests for the argument.
	AllowToolRequests bool `yaml:"allow_tool_requests"`

	// SemanticsVersion is this tier's invalidation lever, separate from the exact
	// tier's. Bumping it makes every prior vector unreachable (07 §8.3).
	SemanticsVersion string `yaml:"semantics_version"`

	// Embedder configures the embedding service.
	Embedder EmbedderConfig `yaml:"embedder"`

	// Index configures the vector index.
	Index IndexConfig `yaml:"index"`

	// Verifier configures the optional model verifier.
	Verifier VerifierConfig `yaml:"verifier"`

	// Shadow configures the production false-positive measurement (07 §10).
	Shadow ShadowConfig `yaml:"shadow"`
}

// EmbedderConfig configures the embedding step.
type EmbedderConfig struct {
	// Kind is "http" or "fake". "fake" is for local development and tests only; it
	// is deliberately named so nobody mistakes it for a model.
	Kind string `yaml:"kind"`

	// Endpoint is the OpenAI-compatible embeddings URL. Prefer a self-hosted one:
	// 07 §5.5 notes that a provider-hosted embedder "sends every semantically-checked
	// request's content to an external provider — a privacy consideration, not just a
	// cost one", and 14 §7's data classification governs that egress.
	Endpoint string `yaml:"endpoint"`

	// Model is the embedding model name.
	Model string `yaml:"model"`

	// Identity overrides the partition-material identity. Set it when a model's
	// weights can change behind a stable name — the string must move whenever the
	// geometry does, or old vectors will be compared under a new geometry.
	Identity string `yaml:"identity"`

	// Dimensions is the vector width. Required, and it must match the index's.
	Dimensions int `yaml:"dimensions"`

	// Timeout bounds one call — NFR-LAT-003's budget. Exceeding it is a MISS.
	Timeout time.Duration `yaml:"timeout"`

	// APIKeyEnv names the environment variable holding the credential. The
	// credential itself is never in config (ADR-0009, 14 §6.1).
	APIKeyEnv string `yaml:"api_key_env"`
}

// IndexConfig configures the vector index.
type IndexConfig struct {
	// Kind is "qdrant" or "memory". "memory" is per-instance and cannot be purged
	// fleet-wide, so it is local development only (07 §8.3 requires purge to be
	// verifiable, which a per-instance index cannot be).
	Kind string `yaml:"kind"`

	// URL is the Qdrant HTTP endpoint.
	URL string `yaml:"url"`

	// Collection names the collection holding the vectors.
	Collection string `yaml:"collection"`

	// CollectionPerScope gives each isolation scope its own collection, adding a
	// physical boundary underneath the mandatory in-search partition filter. It costs
	// collection overhead and buys defence in depth against the one bug 14 §5 calls
	// "the single worst bug this system can have".
	CollectionPerScope bool `yaml:"collection_per_scope"`

	// Timeout bounds one search.
	Timeout time.Duration `yaml:"timeout"`

	// APIKeyEnv names the environment variable holding the Qdrant api-key.
	APIKeyEnv string `yaml:"api_key_env"`
}

// VerifierConfig configures the optional model verifier (07 §6.4).
type VerifierConfig struct {
	// Endpoint is an OpenAI-compatible chat-completions URL.
	Endpoint string `yaml:"endpoint"`

	// Model should be the cheapest model that can answer a yes/no question: 07 §12.4
	// warns that an expensive verifier "partially erodes the 'call you don't make'
	// premise", and 07 §9.3 holds the cache to positive net savings.
	Model string `yaml:"model"`

	Timeout   time.Duration `yaml:"timeout"`
	APIKeyEnv string        `yaml:"api_key_env"`
}

// ShadowConfig configures shadow/holdout sampling (07 §10.2, §10.3).
type ShadowConfig struct {
	// Rate is the sampled fraction of semantic hits. Zero disables sampling, which
	// leaves the production false-positive rate UNMEASURED — see ShadowPolicy.Rate.
	Rate float64 `yaml:"rate"`

	// Budget is the false-positive ceiling that trips the alarm. Defaults to
	// FalsePositiveBudget, so the two cannot silently disagree.
	Budget float64 `yaml:"budget"`

	// MinSamples is how many samples must accumulate before a breach can be
	// declared, so a single disagreement cannot latch the tier off.
	MinSamples int `yaml:"min_samples"`

	// Tolerance is how similar two answers must be to count as agreeing.
	Tolerance float64 `yaml:"tolerance"`

	// DisableOnBreach latches serving off when the budget is crossed (07 §10.3).
	// It has no `omitempty` counterpart in YAML, so a deployment that wants the
	// documented behavior must not set it to false by accident — hence
	// DisableOnBreachSet.
	DisableOnBreach bool `yaml:"disable_on_breach"`

	// DisableOnBreachSet distinguishes "explicitly false" from "absent".
	//
	// It exists because a bool's zero value is false and the SAFE default here is
	// TRUE. Without this field, omitting `disable_on_breach` from config would
	// silently choose the unsafe option — the tier would keep serving while its own
	// measurement said it was over budget. An absent value means true; only an
	// explicit `disable_on_breach: false` with `disable_on_breach_set: true` turns
	// the latch off, which forces the choice to be deliberate and reviewable.
	DisableOnBreachSet bool `yaml:"disable_on_breach_set"`

	// MaxConcurrent bounds in-flight shadow calls, so the measurement cannot become
	// a load generator against the provider the cache exists to protect.
	MaxConcurrent int `yaml:"max_concurrent"`
}

// DefaultConfig returns the shipped configuration: the tier OFF, with conservative
// values for every knob a deployment will have to set anyway.
func DefaultConfig() Config {
	return Config{
		Enabled:             false,
		SimilarityThreshold: DefaultMinSimilarity,
		FalsePositiveBudget: DefaultFalsePositiveBudget,
		Verification:        string(DefaultVerifyMode),
		MaxUserTurns:        DefaultMaxUserTurns,
		MaxIntentRunes:      DefaultMaxIntentRunes,
		SemanticsVersion:    DefaultSemanticsVersion,
		Embedder:            EmbedderConfig{Kind: "http", Timeout: DefaultEmbedTimeout},
		Index:               IndexConfig{Kind: "qdrant", Collection: "llmgw_semantic", Timeout: DefaultSearchTimeout},
		Shadow: ShadowConfig{
			Rate:          DefaultShadowRate,
			MinSamples:    DefaultShadowMinSamples,
			Tolerance:     DefaultDivergenceTolerance,
			MaxConcurrent: DefaultShadowConcurrency,
		},
	}
}

// Policy renders the configuration as the runtime policy.
func (c Config) Policy() Policy {
	budget := c.Shadow.Budget
	if budget <= 0 {
		budget = c.FalsePositiveBudget
	}
	return Policy{
		Enabled:     c.Enabled,
		SafeClasses: c.SafeClasses,
		Threshold: Threshold{
			MinSimilarity:             c.SimilarityThreshold,
			FalsePositiveBudget:       c.FalsePositiveBudget,
			EmbeddingModel:            c.embedderIdentity(),
			CalibrationRef:            c.CalibrationRef,
			MeasuredFalsePositiveRate: c.MeasuredFalsePositiveRate,
			MeasuredNegatives:         c.MeasuredNegatives,
		},
		Verification:      VerifyMode(c.Verification),
		MaxUserTurns:      c.MaxUserTurns,
		MaxIntentRunes:    c.MaxIntentRunes,
		AllowToolRequests: c.AllowToolRequests,
		EmbedTimeout:      c.Embedder.Timeout,
		SearchTimeout:     c.Index.Timeout,
		SemanticsVersion:  c.SemanticsVersion,
		Shadow: ShadowPolicy{
			Rate:       c.Shadow.Rate,
			Budget:     budget,
			MinSamples: c.Shadow.MinSamples,
			Tolerance:  c.Shadow.Tolerance,
			// Absent means TRUE. See ShadowConfig.DisableOnBreachSet.
			DisableOnBreach: !c.Shadow.DisableOnBreachSet || c.Shadow.DisableOnBreach,
			MaxConcurrent:   c.Shadow.MaxConcurrent,
		},
	}
}

func (c Config) embedderIdentity() string {
	if c.Embedder.Kind == "fake" {
		return (&FakeEmbedder{}).Identity()
	}
	if c.Embedder.Identity != "" {
		return c.Embedder.Identity
	}
	return c.Embedder.Model
}

// NewEmbedder builds the configured embedder.
func (c Config) NewEmbedder(client *http.Client) (Embedder, error) {
	switch c.Embedder.Kind {
	case "fake":
		return NewFakeEmbedder(c.Embedder.Dimensions), nil
	case "", "http":
		return NewHTTPEmbedder(HTTPEmbedderConfig{
			Endpoint:   c.Embedder.Endpoint,
			Model:      c.Embedder.Model,
			Identity:   c.Embedder.Identity,
			Dimensions: c.Embedder.Dimensions,
			Timeout:    c.Embedder.Timeout,
			APIKey:     envKey(c.Embedder.APIKeyEnv),
			Client:     client,
		})
	default:
		return nil, fmt.Errorf("semantic: unknown embedder kind %q", c.Embedder.Kind)
	}
}

// NewIndex builds the configured index.
func (c Config) NewIndex(client *http.Client) (Index, error) {
	switch c.Index.Kind {
	case "memory":
		return NewMemoryIndex(), nil
	case "", "qdrant":
		return NewQdrantIndex(QdrantConfig{
			BaseURL:            c.Index.URL,
			Collection:         c.Index.Collection,
			CollectionPerScope: c.Index.CollectionPerScope,
			Dimensions:         c.Embedder.Dimensions,
			Timeout:            c.Index.Timeout,
			APIKey:             envKey(c.Index.APIKeyEnv),
			Client:             client,
		})
	default:
		return nil, fmt.Errorf("semantic: unknown index kind %q", c.Index.Kind)
	}
}

// NewVerifier builds the model verifier, if one is configured.
//
// It returns (nil, nil) when no endpoint is set, which VerifierFor reads as "fall
// back to rules" rather than "fall back to off" — a mode that asked for a model
// verifier and did not get one must not end up weaker than the default.
func (c Config) NewVerifier(client *http.Client) (Verifier, error) {
	if c.Verifier.Endpoint == "" {
		return nil, nil
	}
	return NewModelVerifier(ModelVerifierConfig{
		Endpoint: c.Verifier.Endpoint,
		Model:    c.Verifier.Model,
		Timeout:  c.Verifier.Timeout,
		APIKey:   envKey(c.Verifier.APIKeyEnv),
		Client:   client,
	})
}

// Validate checks the configuration for the mistakes that would otherwise surface as
// a silently-loose cache.
//
// It is separate from Cache.Ready: Ready reports whether the tier will serve, while
// Validate reports whether the configuration is COHERENT. A deployment with the tier
// off has a valid config and an unready tier, and those are different facts.
func (c Config) Validate() error {
	if !c.Enabled {
		// A disabled tier's other fields do not matter. Validating them would make a
		// deployment that turned the tier off unable to start over a typo in a block
		// nothing reads.
		return nil
	}
	if len(c.SafeClasses) == 0 {
		return errors.New("semantic: enabled with no safe_classes; nothing would be eligible (ADR-0007)")
	}
	if c.SimilarityThreshold < PlatformFloorSimilarity {
		return fmt.Errorf("semantic: similarity_threshold %.4f is below the platform floor %.2f (07 §5.3)",
			c.SimilarityThreshold, PlatformFloorSimilarity)
	}
	if c.CalibrationRef == "" {
		return errors.New("semantic: enabled with no calibration_ref; " +
			"a semantic cache that cannot be measured MUST NOT be enabled (FR-CACHE-010)")
	}
	if c.FalsePositiveBudget <= 0 || c.FalsePositiveBudget >= 1 {
		return fmt.Errorf("semantic: false_positive_budget %.6f is not a fraction in (0,1)", c.FalsePositiveBudget)
	}
	if c.Embedder.Dimensions <= 0 {
		return errors.New("semantic: embedder.dimensions must be declared and must match the index")
	}
	if c.Embedder.Kind == "http" && c.Embedder.Endpoint == "" {
		return errors.New("semantic: embedder.endpoint is required for the http embedder")
	}
	if (c.Index.Kind == "" || c.Index.Kind == "qdrant") && c.Index.URL == "" {
		return errors.New("semantic: index.url is required for the qdrant index")
	}
	switch VerifyMode(c.Verification) {
	case VerifyOff, VerifyRules, VerifyRulesAndModel, "":
	default:
		return fmt.Errorf("semantic: unknown verification mode %q (off | rules | rules+model)", c.Verification)
	}
	if VerifyMode(c.Verification) == VerifyRulesAndModel && c.Verifier.Endpoint == "" {
		return errors.New("semantic: verification is rules+model but verifier.endpoint is unset")
	}
	return nil
}

// envKey returns a credential accessor reading a named environment variable at the
// moment of use, so a rotated secret is picked up without a restart and the secret is
// never held for the process lifetime (14 §6.1, §6.2).
func envKey(name string) func() string {
	if name == "" {
		return nil
	}
	return func() string { return os.Getenv(name) }
}
