package semantic

import (
	"errors"
	"slices"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// This file is the semantic tier's correctness floor — 07-cache-design §6.1, §6.2,
// and ADR-0007's opt-in decision.
//
// # The structural relationship to the exact tier's gate
//
// 07 §6.1: "the gate is applied TWICE with different strictness: a request may be
// exact-cacheable (deterministic, no side effects) but NOT semantic-cacheable
// (because a paraphrase-level false positive would be unacceptable). SEMANTIC
// ELIGIBILITY IS A STRICT SUBSET OF EXACT ELIGIBILITY."
//
// So this file does not restate the exact tier's rules. It RUNS them —
// cache.Policy.Gate, the same function the exact tier calls — and then narrows the
// verdict. That has three consequences worth naming:
//
//   - There is no parallel vocabulary. A refusal that came from the exact gate is
//     reported with the exact tier's own cache.Reason* constant, so a dashboard
//     reading `reason` needs no per-tier translation table and a rule change in
//     gate.go propagates here for free.
//   - The rules cannot drift. A copy of "temperature > 0 is not cacheable" in this
//     package would be correct on the day it was written and wrong the day gate.go
//     changed.
//   - The gate runs twice per request. It is pure and in-memory (04 §2.5 calls
//     normalization-class work "pure and in-process"), so the cost is a handful of
//     comparisons, and the alternative — plumbing the exact tier's Decision through
//     the pipeline — buys nothing and couples two stages that are currently
//     independent.
//
// # What this file adds on top
//
// Everything in 07 §6.2 that the exact tier does not need, because the exact tier
// "cannot be wrong" (§6.2) and this one can:
//
//	high-stakes outputs      excluded (§6.2) — "may still use the exact tier ... but
//	                         are EXCLUDED FROM THE SEMANTIC TIER by default, because
//	                         the semantic tier's residual false-positive rate is
//	                         unacceptable when the cost of a wrong answer is a lawsuit
//	                         or a harmed user"
//	safe-class opt-in        ADR-0007: off by default, an affirmative operator signal
//	                         is required (§12.1's "on-by-default only within a
//	                         conservative safe class")
//	provable determinism     stricter than the exact tier's: an ASSERTION is not
//	                         enough here (see permitsSemanticSampling)
//	tool-bearing requests     excluded by default, stricter than §6.2's read-only
//	                         carve-out (see the argument at Policy.AllowToolRequests)
//	non-text inputs           excluded (see ErrNonTextInput) — not in the design doc
//	multi-turn conversations  excluded by default (see IntentText) — not in the doc

// Verdict is the semantic floor's decision for one request.
//
// It deliberately mirrors cache.Decision's shape — Read, Write, TTL, Reason — so a
// reader who knows the exact tier's gate knows this one. It is a distinct type only
// because the semantic tier needs the effective TTL to bound a VECTOR's life rather
// than a key's, and because a Verdict can be refused for reasons cache.Decision has
// no vocabulary for.
type Verdict struct {
	// Read permits serving this request from the semantic tier.
	Read bool

	// Write permits indexing this request's fresh result as a future neighbour.
	//
	// Read and Write are separate for the same reason they are in the exact tier:
	// `readonly` reads without storing and `refresh` stores without reading, and a
	// single boolean cannot express either.
	Write bool

	// TTL is the effective lifetime of an indexed vector, already reduced to the
	// minimum of every applicable bound. It comes from the EXACT tier's gate, so
	// the two tiers cannot promise different staleness bounds for the same request
	// (07 §8.4: "Semantic-tier entries are held to the same bounds").
	TTL time.Duration

	// Reason names why an ineligible request was refused, for telemetry (07 §10.1).
	// It is a cache.Reason* constant when the exact gate refused, and a semantic
	// Reason* constant otherwise. Both sets are closed and low-cardinality so the
	// value is safe as a metric label (13 §3.2), and both name a property of the
	// caller's OWN request, so neither carries cross-tenant signal (14 §5).
	Reason string
}

// Eligible reports whether the request may touch the semantic tier at all.
func (v Verdict) Eligible() bool { return v.Read || v.Write }

// Semantic-only gate reasons. The exact tier's reasons are reused verbatim
// (cache.ReasonDisabled, cache.ReasonNonDeterministic, ...) rather than mirrored;
// these are the refusals it has no vocabulary for.
const (
	// ReasonSemanticDisabled is the tier's kill switch, distinct from the exact
	// tier's. Turning semantic off must not turn exact off — 07 §12.1 makes the
	// exact tier the easy on-by-default and this one the deliberate choice.
	ReasonSemanticDisabled = "semantic_disabled"

	// ReasonNotSafeClass is the ADR-0007 default: this request's class was not
	// affirmatively declared safe for semantic matching.
	ReasonNotSafeClass = "not_safe_class"

	// ReasonHighStakes is 07 §6.2's high-stakes exclusion.
	ReasonHighStakes = "high_stakes"

	// ReasonUncalibratedThreshold is FR-CACHE-010: the threshold has no recorded
	// measurement, so the tier must not run.
	ReasonUncalibratedThreshold = "uncalibrated_threshold"

	// ReasonSampled is a temperature > 0 request whose determinism is merely
	// asserted rather than provable. See permitsSemanticSampling.
	ReasonSampled = "semantic_sampled"

	// ReasonToolsPresent is a tool-bearing request. Stricter than the exact tier,
	// which permits operator-classified read-only tools.
	ReasonToolsPresent = "tools_present"

	// ReasonNonText is a request with image/audio/file content, whose
	// discriminating input is invisible to a text embedder.
	ReasonNonText = "non_text_input"

	// ReasonMultiTurnConversation is a conversation with more user turns than
	// policy permits.
	ReasonMultiTurnConversation = "multi_turn"

	// ReasonNoIntent is a request with no extractable discriminating text, or text
	// past the size cap.
	ReasonNoIntent = "no_intent"

	// ReasonExactHit reports that the tier did not run because the exact tier
	// already answered. It is not a refusal — it is the ordering working.
	ReasonExactHit = "exact_hit"

	// ReasonNoEmbedder and ReasonNoIndex are misconfiguration: the tier is enabled
	// but has nothing to embed with or search in. Reported rather than panicked,
	// because a cache may never fail a request (04 §2.5).
	ReasonNoEmbedder = "no_embedder"
	ReasonNoIndex    = "no_index"
)

// DefaultMaxUserTurns is how many user turns a semantically-cacheable request may
// carry. See IntentText for why the default is one.
const DefaultMaxUserTurns = 1

// DefaultMaxIntentRunes caps the embeddable intent text.
//
// 2000 runes is a generous single question and well short of a pasted document. The
// cap exists for two reasons that point the same way: a long text's embedding is
// dominated by its bulk, so the discriminating fragment gets diluted exactly as
// 07 §5.2 warns; and a request whose intent is a whole document is a request whose
// exact tier will serve it just as well, since documents are re-submitted
// byte-identically far more often than they are paraphrased.
const DefaultMaxIntentRunes = 2000

// Policy is the operator-side semantic-cache policy.
//
// # Why the zero value serves nothing
//
// ADR-0007: "Semantic caching is off by default. A caller (or operator policy) must
// explicitly enable it for a request, route, or tenant. The default request path
// never risks a semantic false positive." That is enforced three times over, and the
// redundancy is deliberate — this is the tier where a configuration accident is a
// correctness incident:
//
//  1. Enabled is false in the zero value.
//  2. SafeClasses is empty, so no request's class is declared safe (§12.1's
//     "conservative safe class").
//  3. Threshold has no CalibrationRef, so it does not Validate (FR-CACHE-010).
//
// Any ONE of those three left at its default keeps the tier silent. A deployment has
// to make three affirmative statements to serve a semantic hit, and each of the
// three is a different person's job: the operator turns it on, the workload owner
// declares the class, and whoever ran the eval signs the threshold.
//
// Methods take a VALUE receiver, matching cache.Policy: a policy is a configuration
// snapshot (ADR-0014), and value semantics means a stage reads it and cannot mutate
// what other requests will read.
type Policy struct {
	// Enabled is the tier's kill switch. False — the zero value — is off.
	Enabled bool

	// SafeClasses is the allowlist of workload classes that may use the semantic
	// tier (ADR-0007's opt-in; 07 §12.1's "conservative safe class").
	//
	// A class is an operator-assigned label for a request shape — "faq",
	// "classification", "internal-dev" — supplied on LookupRequest.Class from
	// policy, NOT from the request body. It is operator-side for the reason 07 §6.3
	// gives: directives that make caching riskier are honored "only within the
	// bounds the platform sets, because the caller cannot consent on behalf of the
	// end user who would receive a wrong answer."
	//
	// Empty means nothing is eligible. That is the default and it is the point.
	SafeClasses []string

	// Threshold is τ and the budget it was calibrated to. See threshold.go.
	Threshold Threshold

	// Verification selects the confidence gate of 07 §6.4. See VerifyMode.
	Verification VerifyMode

	// MaxUserTurns caps conversation depth. Zero means DefaultMaxUserTurns.
	MaxUserTurns int

	// MaxIntentRunes caps the embeddable text. Zero means DefaultMaxIntentRunes.
	MaxIntentRunes int

	// AllowToolRequests permits tool-bearing requests into the semantic tier.
	//
	// It defaults to FALSE, which is stricter than 07 §6.2, and the extra
	// strictness is argued rather than assumed. §6.2 excludes side-effecting tool
	// use outright and permits read-only tool use "explicitly classified"; the
	// exact tier implements that via cache.Policy.ReadOnlyTools. The semantic tier
	// goes further because the failure mode is different: a paraphrase can change
	// WHICH tool the model should call and WITH WHAT ARGUMENTS. A cached read-only
	// tool call with the wrong arguments fetches the wrong document, reads the wrong
	// record, or queries the wrong customer — a wrong answer produced by a tool
	// classified as safe, because "safe" meant "does not mutate", not "cannot be
	// aimed at the wrong target".
	//
	// A deployment whose tools are genuinely argument-insensitive can set this. The
	// eval harness is how it earns the setting.
	AllowToolRequests bool

	// EmbedTimeout and SearchTimeout bound the two network legs. Zero means the
	// package defaults. Together they are NFR-LAT-003's budget, which is accounted
	// separately from NFR-LAT-001.
	EmbedTimeout  time.Duration
	SearchTimeout time.Duration

	// SemanticsVersion is the semantic tier's invalidation lever. Zero means
	// DefaultSemanticsVersion. See intent.go for why it is separate from the exact
	// tier's.
	SemanticsVersion string

	// Shadow configures the production false-positive measurement of 07 §10.
	Shadow ShadowPolicy
}

// withDefaults fills unset fields so a partially-specified Policy is safe rather
// than silently pathological.
//
// Note what it does NOT default: Enabled, SafeClasses, and Threshold.CalibrationRef
// stay exactly as configured. Defaulting any of those toward permissive would undo
// ADR-0007 in a helper function.
func (p Policy) withDefaults() Policy {
	if p.MaxUserTurns <= 0 {
		p.MaxUserTurns = DefaultMaxUserTurns
	}
	if p.MaxIntentRunes <= 0 {
		p.MaxIntentRunes = DefaultMaxIntentRunes
	}
	if p.EmbedTimeout <= 0 {
		p.EmbedTimeout = DefaultEmbedTimeout
	}
	if p.SearchTimeout <= 0 {
		p.SearchTimeout = DefaultSearchTimeout
	}
	if p.SemanticsVersion == "" {
		p.SemanticsVersion = DefaultSemanticsVersion
	}
	if p.Verification == "" {
		p.Verification = DefaultVerifyMode
	}
	if p.Threshold.MinSimilarity == 0 {
		p.Threshold.MinSimilarity = DefaultMinSimilarity
	}
	if p.Threshold.FalsePositiveBudget == 0 {
		p.Threshold.FalsePositiveBudget = DefaultFalsePositiveBudget
	}
	return p
}

// FloorInput is what the semantic floor decides over.
//
// The first three fields after Request are the same two "the canonical request
// cannot express this" inputs the exact tier reports as a gap (cache.LookupRequest),
// plus one more of the same shape. All three are explicit rather than defaulted,
// so the integration must decide them rather than inheriting a silence that
// classifies every request as safe.
type FloorInput struct {
	// Request is the canonical request.
	Request *canonical.Request

	// Exact is the exact tier's policy, run here to derive the subset relation.
	Exact cache.Policy

	// RequiresFreshness marks a request whose correct answer depends on *now*
	// (07 §6.2). Refused by the exact gate, and therefore here.
	RequiresFreshness bool

	// NonPersistable marks content 14 §7's classification forbids storing.
	NonPersistable bool

	// HighStakes marks a request whose wrong answer causes disproportionate harm —
	// medical, legal, financial, safety, security, or compliance-bearing (07 §6.2).
	//
	// It is the semantic tier's own floor input and has no exact-tier equivalent,
	// because a high-stakes request MAY use the exact tier: an exact hit cannot be
	// wrong. It is refused here and only here, which is 07 §5.4's blast-radius
	// containment implemented.
	//
	// Like the other two it is not expressible in canonical.Request today, and that
	// is a reported gap rather than an oversight.
	HighStakes bool

	// Class is the operator-assigned workload class checked against
	// Policy.SafeClasses. Empty is never eligible — an unclassified request is an
	// unreviewed request, and "when classification is uncertain, the request is
	// treated as ineligible" (07 §6.2).
	Class string
}

// Floor evaluates the semantic correctness floor (07 §6.1, §6.2).
//
// The order of the checks is the order of authority, mirroring cache.Policy.Gate:
// the platform kill switch, then the exact tier's verdict (the subset relation),
// then the semantic-only exclusions no caller can override, then the class opt-in.
//
// Nothing below the kill switch is overridable by a caller. 07 §6.3 gives the
// caller a directive to opt a request INTO semantic matching, but it is honored
// "ONLY if the request is not in a floor-excluded category ... a caller cannot opt a
// high-stakes request into semantic matching."
func (p Policy) Floor(in FloorInput) Verdict {
	p = p.withDefaults()

	if !p.Enabled {
		return Verdict{Reason: ReasonSemanticDisabled}
	}

	// --- The subset relation (07 §6.1). Run the exact tier's own gate; whatever it
	// refuses, this tier refuses, with its reason preserved.
	exact := in.Exact.Gate(cache.GateInput{
		Request:           in.Request,
		RequiresFreshness: in.RequiresFreshness,
		NonPersistable:    in.NonPersistable,
	})
	if !exact.Eligible() {
		return Verdict{Reason: exact.Reason}
	}

	// --- The semantic-only floor (07 §6.2).

	if in.HighStakes {
		return Verdict{Reason: ReasonHighStakes}
	}
	if !p.AllowToolRequests && len(in.Request.Tools) > 0 {
		// Stricter than the exact tier. See Policy.AllowToolRequests.
		return Verdict{Reason: ReasonToolsPresent}
	}
	if !permitsSemanticSampling(in.Request) {
		return Verdict{Reason: ReasonSampled}
	}
	if _, err := IntentText(in.Request, p.MaxUserTurns, p.MaxIntentRunes); err != nil {
		return Verdict{Reason: intentReason(err)}
	}

	// --- The opt-in (ADR-0007, 07 §12.1). Last, because it is the cheapest check
	// to state and the most consequential to get wrong: everything above narrows a
	// population, this decides whether the tier applies to it at all.
	if !p.isSafeClass(in.Class) {
		return Verdict{Reason: ReasonNotSafeClass}
	}

	// The semantic verdict inherits the EXACT tier's read/write split and TTL. It
	// never widens either: a request the exact tier will not read from is not one
	// this tier may read from, and a request the exact tier will not store is not
	// one this tier may index. Inheriting rather than recomputing is what keeps
	// 07 §8.4's staleness contract identical across the two tiers.
	return Verdict{
		Read:  exact.Read,
		Write: exact.Write,
		TTL:   exact.TTL,
	}
}

// isSafeClass reports whether a workload class was affirmatively declared eligible.
//
// An empty class is never eligible, and neither is an empty allowlist. Both are the
// absence of a decision, and 07 §6.2 resolves the absence of a decision as
// ineligible.
func (p Policy) isSafeClass(class string) bool {
	if class == "" || len(p.SafeClasses) == 0 {
		return false
	}
	return slices.Contains(p.SafeClasses, class)
}

// permitsSemanticSampling implements the non-determinism rule for the SEMANTIC tier,
// and it is deliberately stricter than the exact tier's.
//
// # What the exact tier does
//
// cache.Policy.permitsNonDeterministic admits a temperature > 0 request on any of
// three grounds: temperature == 0 (provable), a seed (the caller asked the provider
// for reproducibility), or `cache: allow` (the caller asserting "any reasonable
// answer is fine, I'd rather have it cheap and fast" — 07 §6.3).
//
// # Why the third ground does not carry over
//
// Because it is a different assertion. `cache: allow` says: for THIS request, any
// reasonable sample of THIS request's answer is acceptable. A semantic hit serves an
// answer to a DIFFERENT, merely-similar request. Reading the exact tier's assertion
// as consent to that is widening a caller's statement past what they said, on the
// tier where being wrong means a wrong answer. 07 §2's third consequence forbids
// exactly this move: "Correctness is not a default a caller can override into
// danger."
//
// So the semantic tier requires determinism to be PROVABLE (temperature == 0) or
// asserted TO THE PROVIDER (a seed, which is the caller declaring that the same
// input must produce the same output — a statement about the mapping, not about
// their tolerance). An assertion about tolerance is not enough.
//
// The cost is hit rate on sampled traffic that opted in. Correctness outranks hit
// rate, without exception, and this is one of the places the two conflict.
func permitsSemanticSampling(req *canonical.Request) bool {
	// The contract default when no temperature is set is 1.0, not 0 (05 §5.1).
	// Reading a nil pointer as zero is the bug cache/gate.go names explicitly: it
	// would classify the overwhelming majority of requests — which set no
	// temperature at all — as deterministic.
	temperature := 1.0
	if req.Temperature != nil {
		temperature = *req.Temperature
	}
	if temperature == 0 {
		return true
	}
	return req.Seed != nil
}

// intentReason maps an intent-extraction failure to a gate reason label.
func intentReason(err error) string {
	switch {
	case errors.Is(err, ErrNonTextInput):
		return ReasonNonText
	case errors.Is(err, ErrMultiTurn):
		return ReasonMultiTurnConversation
	default:
		// ErrNoIntent and ErrIntentTooLong collapse to one label. They are the same
		// operator question — "why is this class of traffic not reaching the tier?"
		// — and splitting them would add cardinality without adding an action.
		return ReasonNoIntent
	}
}
