package semantic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
)

// This file is verify-before-serve — 07-cache-design §6.4, §10.2, §12.4.
//
// # What it is for
//
// The threshold is the first confidence gate, and it is not sufficient. 07 §5.4 is
// blunt about why: "At any `τ < 1.0` there exist pairs above threshold that are not
// actually equivalent (the negation, entity, and scope cases in §3.2 are precisely
// the ones EMBEDDINGS HANDLE WORST — they change meaning while barely moving the
// vector)." A threshold cannot fix that, because the pairs it would need to separate
// are the pairs the geometry has already collapsed.
//
// Verification is the second gate, and it reads the TEXT rather than the vector:
// "run a cheap verification that the candidate request and the incoming request are
// ACTUALLY EQUIVALENT — e.g. a lightweight cross-encoder, A RULES CHECK ON
// ENTITIES/NUMBERS/NEGATION, or a small/cheap LLM asked 'do these two requests demand
// the same answer? yes/no.' Only serve if verification passes; otherwise miss."
//
// # A deliberate departure from the document, stated openly
//
// 07 §6.4 makes threshold-only "the default" and verification opt-in. This package
// defaults to VerifyRules instead, and the argument is that §6.4's reason for the
// default does not apply to a rules verifier. The doc frames verification's cost as
// "an extra (small) INFERENCE on every candidate hit" and §12.4 as "a per-candidate-hit
// LATENCY AND COST" that "partially erodes the 'call you don't make' premise". Every
// one of those costs is a property of a MODEL verifier. RuleVerifier makes no call,
// costs microseconds of string work, and attacks precisely the categories §5.4 says
// the threshold cannot reach. There is nothing to trade, so there is nothing to make
// opt-in — and where there is nothing to trade, correctness wins by default.
//
// The model verifier, which does have the cost §6.4 describes, stays opt-in exactly
// as written.
//
// # The measurement it produces for free
//
// 07 §10.2 lists verification-gate telemetry as one of the four false-positive
// instruments: "the rate at which verification REJECTS threshold-passing candidates
// is a live estimate of how many false positives the threshold alone would have
// served — A FREE MEASUREMENT OF THE THRESHOLD'S ERROR, produced as a side effect of
// guarding against it." Metrics.RecordVerification is where that lands.

// VerifyMode selects the confidence gate of 07 §6.4.
type VerifyMode string

// The verification modes.
const (
	// VerifyOff is threshold-only: 07 §6.4's stated default. It accepts a measured
	// residual false-positive rate in exchange for spending nothing beyond the
	// threshold comparison.
	VerifyOff VerifyMode = "off"

	// VerifyRules runs the local rules check — entities, numbers, negation, units,
	// and time references. No network, no inference, no measurable latency.
	VerifyRules VerifyMode = "rules"

	// VerifyRulesAndModel runs the rules check and then a model verifier. This is
	// 07 §6.4's verify-before-serve at full strength and §12.4's recommendation for
	// "higher-stakes-but-still-semantic-eligible workloads" — it is the mode that
	// drives false positives toward zero and it is the mode that costs a call.
	VerifyRulesAndModel VerifyMode = "rules+model"
)

// DefaultVerifyMode is VerifyRules. See this file's header for the departure from
// 07 §6.4 and its argument.
const DefaultVerifyMode = VerifyRules

// Verifier answers 07 §6.4's question: do these two requests demand the same answer?
//
// Implementations must be safe for concurrent use, and must treat every ambiguity as
// NOT equivalent. An error is a miss at the layer above, so a verifier is never a
// request-failure path.
type Verifier interface {
	// Verify reports whether candidate is equivalent to incoming. Both are
	// normalized intent texts (IntentText), so a verifier never has to re-derive
	// what the embedder saw.
	Verify(ctx context.Context, incoming, candidate string) (bool, error)

	// Name identifies the verifier for telemetry.
	Name() string
}

// ----------------------------------------------------------------------------
// RuleVerifier
// ----------------------------------------------------------------------------

// RuleVerifier is 07 §6.4's "rules check on entities/numbers/negation", extended to
// the two other categories 07 §3.2 names — units and temporal references.
//
// # What it checks, and which documented failure each rule kills
//
//	numbers      07 §3.2 "Refund policy for order 10023 vs. order 10024"
//	entities     07 §3.2 "flights to Portland, Oregon vs. Portland, Maine";
//	             ADR-0007 "capital of Australia vs. capital of Austria"
//	negation     07 §3.2 "Is it safe to take ibuprofen with alcohol?" vs "Is it NOT safe...?"
//	units        the unit half of the numeric-entity problem: 5 kg is not 5 lb
//	time         07 §3.2 "temporal drift" — the same question about a different period
//
// # Why it is a whitelist of rules and not a general equivalence judge
//
// Because it does not need to be one. The threshold has already established that the
// pair is close; the verifier's only job is to catch the specific ways "close" and
// "equivalent" come apart. A general judge is what the model verifier is for.
//
// # Fail-closed
//
// Every rule compares MULTISETS and requires equality. Any difference — a number on
// one side and not the other, an entity present once here and twice there — is
// non-equivalence. That direction is not arbitrary: a rule that could not decide
// must resolve toward a miss, because a miss costs money and a wrong hit costs trust
// (07 §2).
//
// # What it costs, honestly
//
// Recall. Two genuinely equivalent paraphrases that differ in a capitalized word
// ("What's Stripe's refund window?" vs "What is the refund window?") are rejected.
// That is the correct trade in the direction the doctrine points, and it is why the
// eval harness reports recall alongside the false-positive rate — so the cost is
// visible rather than discovered.
type RuleVerifier struct{}

// NewRuleVerifier builds the local rules verifier. It holds no state.
func NewRuleVerifier() RuleVerifier { return RuleVerifier{} }

// Name implements Verifier.
func (RuleVerifier) Name() string { return "rules" }

// Verify implements Verifier. It makes no network call and cannot time out, so its
// context is unused.
func (RuleVerifier) Verify(_ context.Context, incoming, candidate string) (bool, error) {
	if incoming == "" || candidate == "" {
		// Nothing to compare is not evidence of equivalence.
		return false, nil
	}
	// The identical-text case is the one certainty available. It also short-circuits
	// the common case where the semantic tier matched an exact paraphrase the exact
	// tier missed only because of whitespace (IntentText normalizes whitespace; the
	// exact key deliberately does not — see cache/key.go).
	if incoming == candidate {
		return true, nil
	}

	a := salientFeatures(incoming)
	b := salientFeatures(candidate)

	if !equalMultiset(a.numbers, b.numbers) {
		return false, nil
	}
	if !equalMultiset(a.entities, b.entities) {
		return false, nil
	}
	if !equalMultiset(a.negations, b.negations) {
		return false, nil
	}
	if !equalMultiset(a.units, b.units) {
		return false, nil
	}
	if !equalMultiset(a.times, b.times) {
		return false, nil
	}
	return true, nil
}

// features are the meaning-critical surface forms the rules compare.
type features struct {
	numbers   []string
	entities  []string
	negations []string
	units     []string
	times     []string
}

// salientFeatures extracts the five rule classes from one intent text.
//
// It reads the SAME token classification the FakeEmbedder down-weights
// (isLowSalience), which is not a coincidence and is worth naming: the embedder
// models the failure and the verifier catches it, and sharing the vocabulary means a
// class added to one is caught by the other. If they drifted apart, the harness would
// measure a false-positive class the verifier had never heard of, or credit the
// verifier with catching one the embedder never produces.
func salientFeatures(text string) features {
	var f features
	for _, t := range tokenize(text) {
		lower := strings.ToLower(t.word)
		switch {
		case containsDigit(t.word):
			// Numbers are compared as their literal surface form, not parsed. "007"
			// and "7" are the same integer and are not the same order id, and the
			// verifier's job is to distinguish requests, not to normalize them.
			f.numbers = append(f.numbers, lower)
		case negationTokens[lower]:
			f.negations = append(f.negations, lower)
		case unitTokens[lower]:
			f.units = append(f.units, lower)
		case timeTokens[lower]:
			f.times = append(f.times, lower)
		case !t.initial && lower != "i" && startsUpper(t.word):
			// The proper-noun heuristic. It is a heuristic, and its errors run in
			// the safe direction: a false ENTITY (a mid-sentence capitalized common
			// noun) costs a rejected hit, while a missed entity would cost a wrong
			// one. The first token of the text is excluded because sentence-initial
			// capitalization carries no information.
			f.entities = append(f.entities, lower)
		}
	}
	return f
}

func startsUpper(s string) bool {
	for _, r := range s {
		return unicode.IsUpper(r)
	}
	return false
}

// equalMultiset reports whether two token lists are equal as multisets.
//
// Multiset rather than set: "compare order 10023 with order 10023" and "compare
// order 10023 with order 10024" reduce to the same SET if one repeats, and counting
// is what keeps them apart. Sorting a copy rather than building maps keeps the
// allocation profile flat for the small lists this sees — a rejected candidate must
// stay cheaper than the provider call it is declining to avoid.
func equalMultiset(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	if len(a) == 0 {
		return true
	}
	x := slices.Clone(a)
	y := slices.Clone(b)
	slices.Sort(x)
	slices.Sort(y)
	return slices.Equal(x, y)
}

// ----------------------------------------------------------------------------
// ModelVerifier
// ----------------------------------------------------------------------------

// DefaultVerifyTimeout bounds one model-verification call.
//
// It is tighter than the embedding budget because it is spent on a CANDIDATE HIT —
// the request is one comparison away from being answered for free, and a verifier
// that dawdles has spent the saving it was protecting. A verification that does not
// return in budget is a MISS, which means the request pays the provider call it was
// about to avoid: correct, and expensive, which is why the timeout is small.
const DefaultVerifyTimeout = 300 * time.Millisecond

// ModelVerifier asks a small, cheap model whether two requests demand the same
// answer (07 §6.4's third option).
//
// # The honest cost, from 07 §12.4
//
// "if the verifier is itself an LLM call, it partially erodes the 'call you don't
// make' premise — but a small, cheap verifier guarding a large cached completion is
// still a large net win, and it is the price of extending semantic caching safely
// into workloads that would otherwise be excluded." Both halves of that are true and
// neither is hidden: the win requires the verifier to be much cheaper than the call
// it saves, so pointing this at an expensive model inverts the economics of the
// entire tier. 07 §9.3 holds the cache to "a positive net savings standard", and a
// verifier is a cache cost like any other.
//
// # Why the parsing is strict
//
// The response must be exactly an affirmative token. A model that answers "Yes, but
// note that..." is a model that is hedging, and a hedge is not equivalence. Anything
// unparseable is non-equivalence, never a retry and never a benefit of the doubt.
type ModelVerifier struct {
	endpoint string
	model    string
	timeout  time.Duration
	client   *http.Client
	apiKey   func() string
}

// ModelVerifierConfig configures a ModelVerifier.
type ModelVerifierConfig struct {
	// Endpoint is an OpenAI-compatible chat-completions URL. The same shape the
	// HTTPEmbedder uses, and for the same reason: it lets the verifier be a small
	// self-hosted model inside the trust boundary rather than a third party seeing
	// every candidate hit's content (07 §5.5's privacy consideration applies here
	// identically).
	Endpoint string

	// Model is the verifier model. It should be the cheapest model that can answer
	// a yes/no question. See ModelVerifier's note on economics.
	Model string

	// Timeout bounds one call. Zero means DefaultVerifyTimeout.
	Timeout time.Duration

	// APIKey supplies a bearer credential at the moment of use.
	APIKey func() string

	// Client is an optional HTTP client.
	Client *http.Client
}

// NewModelVerifier builds a ModelVerifier. Construction performs no I/O.
func NewModelVerifier(cfg ModelVerifierConfig) (*ModelVerifier, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("semantic: verifier endpoint is required")
	}
	if cfg.Model == "" {
		return nil, errors.New("semantic: verifier model is required")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultVerifyTimeout
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * timeout}
	}
	return &ModelVerifier{
		endpoint: cfg.Endpoint,
		model:    cfg.Model,
		timeout:  timeout,
		client:   client,
		apiKey:   cfg.APIKey,
	}, nil
}

// Name implements Verifier.
func (v *ModelVerifier) Name() string { return "model" }

// verifyPrompt is the instruction the verifier model receives.
//
// It asks about ANSWER EQUIVALENCE, not similarity — "do these two requests demand
// the same answer?" (07 §6.4) — because similarity is what the threshold already
// measured and asking the model the same question twice would add cost without
// adding information. It names the failure classes explicitly so the model attends
// to the ones that matter, and it demands a bare token so the parse cannot be
// ambiguous.
const verifyPrompt = `You are a strict equivalence checker for a response cache.
Two requests are EQUIVALENT only if a single correct answer serves both.
They are NOT equivalent if they differ in any entity, name, place, number, unit,
quantity, date, time period, scope, or polarity (negation), or if one asks for
something more specific than the other.
When in doubt, answer NO.
Answer with exactly one word: YES or NO.`

type chatRequest struct {
	Model       string        `json:"model"`
	Messages    []chatMessage `json:"messages"`
	Temperature float64       `json:"temperature"`
	MaxTokens   int           `json:"max_tokens"`
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type chatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

// Verify implements Verifier.
func (v *ModelVerifier) Verify(ctx context.Context, incoming, candidate string) (bool, error) {
	if incoming == "" || candidate == "" {
		return false, nil
	}
	if incoming == candidate {
		// Free and certain. Spending a call to confirm two identical strings are
		// equivalent is spending the savings on a tautology.
		return true, nil
	}

	body, err := json.Marshal(chatRequest{
		Model: v.model,
		Messages: []chatMessage{
			{Role: "system", Content: verifyPrompt},
			{Role: "user", Content: "REQUEST A:\n" + incoming + "\n\nREQUEST B:\n" + candidate},
		},
		// temperature 0 and max_tokens 4: the verifier is a classifier, not a
		// writer. Sampling here would make the same candidate pair verify
		// differently on two requests, which would make the gate's own
		// false-positive rate unmeasurable.
		Temperature: 0,
		MaxTokens:   4,
	})
	if err != nil {
		return false, fmt.Errorf("semantic: encode verification request: %w", err)
	}

	callCtx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, v.endpoint, bytes.NewReader(body))
	if err != nil {
		return false, fmt.Errorf("semantic: build verification request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if v.apiKey != nil {
		if k := v.apiKey(); k != "" {
			req.Header.Set("Authorization", "Bearer "+k)
		}
	}

	resp, err := v.client.Do(req)
	if err != nil {
		return false, fmt.Errorf("semantic: verification call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("semantic: verification call: unexpected status %d", resp.StatusCode)
	}
	var parsed chatResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return false, fmt.Errorf("semantic: decode verification response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return false, nil
	}

	answer := strings.ToUpper(strings.TrimSpace(parsed.Choices[0].Message.Content))
	answer = strings.Trim(answer, ".!\"'")
	// Only a bare YES passes. See ModelVerifier's note on strict parsing.
	return answer == "YES", nil
}

// ----------------------------------------------------------------------------
// Composition
// ----------------------------------------------------------------------------

// Verifiers runs several verifiers as a CONJUNCTION: every one must pass.
//
// Conjunction, not disjunction, and the choice is the doctrine again. An OR would let
// the weaker verifier overrule the stronger one, so adding a verifier could LOWER
// correctness — a property no safety mechanism should have. With AND, adding a
// verifier can only reduce false positives and reduce hit rate, which is the trade
// the tier is allowed to make.
//
// Order matters for cost: the cheap local rules run first, so a candidate the rules
// reject never reaches the model verifier. Roughly speaking the rules are free and
// the model is not, so every rejection the rules make is a call not made.
type Verifiers []Verifier

// Name implements Verifier.
func (vs Verifiers) Name() string {
	names := make([]string, 0, len(vs))
	for _, v := range vs {
		names = append(names, v.Name())
	}
	return strings.Join(names, "+")
}

// Verify implements Verifier, short-circuiting on the first rejection or error.
func (vs Verifiers) Verify(ctx context.Context, incoming, candidate string) (bool, error) {
	for _, v := range vs {
		ok, err := v.Verify(ctx, incoming, candidate)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

// alwaysEquivalent is the VerifyOff verifier — 07 §6.4's threshold-only default.
//
// It exists so the Cache's hit path has no branch on whether verification is
// configured. A nil-check at the call site is one refactor away from being inverted;
// a verifier that always passes cannot be.
type alwaysEquivalent struct{}

func (alwaysEquivalent) Name() string { return "none" }

func (alwaysEquivalent) Verify(_ context.Context, _, _ string) (bool, error) { return true, nil }

// VerifierFor builds the verifier a mode selects.
//
// An unrecognized mode resolves to the strictest LOCAL option rather than to off.
// That is the same reasoning cache/gate.go applies to an unknown directive — "a typo
// must not become caching" — pointed at the verification knob: a typo in
// `verification: rulez` must not silently disable the gate. It resolves to rules
// rather than to rules+model because the latter needs an endpoint this function has
// no way to obtain, and because rules costs nothing.
func VerifierFor(mode VerifyMode, model Verifier) Verifier {
	switch mode {
	case VerifyOff:
		return alwaysEquivalent{}
	case VerifyRulesAndModel:
		if model == nil {
			// The mode asked for a model verifier and none is configured. Falling
			// back to rules-only is the safe reading; falling back to off would
			// silently weaken the gate a deployment explicitly strengthened.
			return NewRuleVerifier()
		}
		return Verifiers{NewRuleVerifier(), model}
	case VerifyRules:
		return NewRuleVerifier()
	default:
		return NewRuleVerifier()
	}
}
