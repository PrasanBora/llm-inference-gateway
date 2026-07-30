package semantic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode"
)

// This file is the embedding step of 07-cache-design §5.1 step [2] — and the one
// place in the semantic tier that makes a NETWORK CALL on the request path.
//
// # The invariant, stated before anything else
//
// The embedding call can never fail a request. 04 §2.5 is explicit: "an
// unreachable cache store, AN EMBEDDING TIMEOUT, or a vector-index error is
// treated as a MISS, never as an error... The embedding call for the semantic tier
// is bounded by a tight deadline; if it does not return in budget, the request
// proceeds as a miss." So every error below is a value returned to a caller that
// converts it into a miss (semantic.go), and Embedder implementations are allowed
// to be unreliable precisely so the Cache above them can be reliable.
//
// # Why the deadline is tight, and where its budget comes from
//
// The embedding is the expensive part of the semantic lookup (03 §5.1: "within the
// overhead, the expensive stage is the semantic cache (an embedding computation
// plus a vector query)"). NFR-LAT-003 budgets it SEPARATELY from NFR-LAT-001 — the
// core added-latency budget explicitly excludes semantic-embedding compute — and
// bounds it "on the order of tens of ms". That separation is not a loophole; it is
// the reason the tier is opt-in. 07 §5.5 states the consequence plainly: "a heavy
// embedding model can cost more latency than the cache saves." The deadline is what
// keeps NFR-LAT-003's inequality — lookup cost << avoided provider cost — true even
// when the embedding service is having a bad day.
//
// # Privacy
//
// A provider-hosted embedder "sends every semantically-checked request's content to
// an external provider — a privacy consideration, not just a cost one" (07 §5.5).
// The floor (floor.go) already refuses NonPersistable content, but a deployment
// pointing HTTPEmbedder at a third party is making a data-egress decision that
// 14 §7's classification governs, and it should be recorded as such.

// Embedder turns intent text into a vector (07 §5.1 step [2], §5.5).
//
// Implementations MUST return a UNIT-LENGTH vector, because the Index compares by
// dot product and calls the result cosine similarity. A non-normalized vector
// would make similarity a magnitude-scaled number, which silently reinterprets the
// threshold — a vector twice as long clears any τ. Normalization is therefore the
// Embedder's contract, not the Index's courtesy, and HTTPEmbedder enforces it on
// every response rather than trusting the service.
//
// Implementations must be safe for concurrent use.
type Embedder interface {
	// Embed returns the unit-length vector for text. Every error is a MISS at the
	// layer above; none is a request failure.
	Embed(ctx context.Context, text string) ([]float32, error)

	// Identity names the model and revision. It is HARD SCOPE material
	// (intent.go): 07 §5.5 makes an embedding-model change "a full semantic-cache
	// rebuild", and folding this string into the partition is what turns that rule
	// into a mechanism — old vectors become unreachable rather than being compared
	// under a geometry and a threshold calibrated for a different model.
	//
	// A deployment that upgrades a model in place WITHOUT changing this string has
	// defeated that mechanism. The string must move whenever the geometry does.
	Identity() string

	// Dimensions is the vector width. A mismatch against the index's configured
	// width is a MISS, never a coerced or padded vector.
	Dimensions() int
}

// ErrEmbedderUnavailable reports that no embedder is configured. It exists so a
// deployment with the semantic tier enabled but no embedder degrades to permanent
// misses instead of panicking.
var ErrEmbedderUnavailable = errors.New("semantic: no embedder configured")

// ErrMalformedVector reports a vector that cannot be compared: wrong width, a NaN
// or infinity, or a zero norm.
//
// A malformed vector is a MISS (04 §2.5 names "a malformed vector" alongside the
// timeout). The dangerous alternative is to repair it — a zero-norm vector
// normalized by dividing by zero yields NaN components, and NaN comparisons are
// FALSE, so every threshold check would silently pass or fail depending on the
// comparison's direction. Refusing is the only reading that cannot be wrong.
var ErrMalformedVector = errors.New("semantic: malformed embedding vector")

// DefaultEmbedTimeout bounds one embedding call.
//
// 150ms is deliberately larger than the exact tier's 50ms lookup budget and
// deliberately smaller than anything a provider call would take. The reasoning:
// NFR-LAT-003 targets "tens of ms" for the whole semantic evaluation, so a healthy
// embedder returns well inside this; the ceiling exists to bound the UNHEALTHY case,
// where the question is not "how fast is the embedder" but "how much of the
// caller's latency may a lookup that is going to fail be allowed to burn." Past
// this point the lookup has already lost its economic argument (07 §9.4), so
// waiting longer taxes the request to salvage nothing.
const DefaultEmbedTimeout = 150 * time.Millisecond

// HTTPEmbedder calls an OpenAI-compatible `/embeddings` endpoint.
//
// The OpenAI request/response shape is chosen not out of preference for that
// vendor but because it is the de-facto interface every self-hostable embedding
// server speaks (text-embeddings-inference, vLLM, llama.cpp servers, Ollama's
// compatibility layer). That matters for 07 §5.5's self-hosted-vs-provider-hosted
// tradeoff: one implementation serves both sides of it, so choosing the private,
// in-trust-boundary option is a URL change rather than a code change.
type HTTPEmbedder struct {
	endpoint string
	model    string
	identity string
	dims     int
	timeout  time.Duration
	client   *http.Client

	// apiKey is a FUNCTION, not a string, so a rotated credential is picked up
	// without rebuilding the embedder and so the secret is fetched at the moment
	// of use rather than held for the process lifetime (14 §6.1). Nil means no
	// credential, which is the common case for a self-hosted endpoint.
	apiKey func() string
}

// HTTPEmbedderConfig configures an HTTPEmbedder.
type HTTPEmbedderConfig struct {
	// Endpoint is the full URL of the embeddings API.
	Endpoint string

	// Model is the embedding model name sent in the request body.
	Model string

	// Identity overrides the partition-material identity string. It defaults to
	// Model, which is correct only if the deployment never changes a model's
	// weights behind a stable name. Where it might (a self-hosted checkpoint), set
	// this to something that moves — see Embedder.Identity.
	Identity string

	// Dimensions is the expected vector width. It is REQUIRED: without it the
	// first response silently defines the geometry, and a later response of a
	// different width would be indistinguishable from a correct one until it
	// reached the index.
	Dimensions int

	// Timeout bounds one call. Zero means DefaultEmbedTimeout.
	Timeout time.Duration

	// APIKey supplies a bearer credential at the moment of use.
	APIKey func() string

	// Client is an optional HTTP client. Supplying one lets a deployment control
	// connection pooling and lets a test point at an httptest server.
	Client *http.Client
}

// NewHTTPEmbedder builds an HTTPEmbedder.
//
// Construction performs NO I/O, for the same reason cache.NewRedisStore does not:
// an embedder that refused to start because its service was down would have
// converted an accelerator's outage into an availability outage (04 §2.5).
func NewHTTPEmbedder(cfg HTTPEmbedderConfig) (*HTTPEmbedder, error) {
	if cfg.Endpoint == "" {
		return nil, errors.New("semantic: embedder endpoint is required")
	}
	if cfg.Dimensions <= 0 {
		return nil, errors.New("semantic: embedder dimensions must be declared; see HTTPEmbedderConfig.Dimensions")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultEmbedTimeout
	}
	identity := cfg.Identity
	if identity == "" {
		identity = cfg.Model
	}
	if identity == "" {
		return nil, errors.New("semantic: embedder model or identity is required; it is index partition material")
	}
	client := cfg.Client
	if client == nil {
		// The per-call context carries the deadline, so the client's own Timeout is
		// a backstop rather than the mechanism. It is set anyway: a client with no
		// timeout at all is one context bug away from an unbounded hang.
		client = &http.Client{Timeout: 2 * timeout}
	}
	return &HTTPEmbedder{
		endpoint: cfg.Endpoint,
		model:    cfg.Model,
		identity: identity,
		dims:     cfg.Dimensions,
		timeout:  timeout,
		client:   client,
		apiKey:   cfg.APIKey,
	}, nil
}

// Identity implements Embedder.
func (e *HTTPEmbedder) Identity() string { return e.identity }

// Dimensions implements Embedder.
func (e *HTTPEmbedder) Dimensions() int { return e.dims }

type embedRequest struct {
	Model          string `json:"model,omitempty"`
	Input          string `json:"input"`
	EncodingFormat string `json:"encoding_format"`
}

type embedResponse struct {
	Data []struct {
		Embedding []float64 `json:"embedding"`
		Index     int       `json:"index"`
	} `json:"data"`
}

// Embed implements Embedder.
//
// Every failure path returns an error the caller turns into a miss. Note what is
// NOT here: no retry. A retry would double the worst-case latency of a call that
// is already the expensive part of the path, to salvage a lookup whose value is
// bounded by one avoided provider call. 07 §9.4's budget is the reason; the exact
// tier's Store makes the same choice for the same reason.
func (e *HTTPEmbedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if text == "" {
		return nil, ErrNoIntent
	}

	body, err := json.Marshal(embedRequest{
		Model:          e.model,
		Input:          text,
		EncodingFormat: "float",
	})
	if err != nil {
		return nil, fmt.Errorf("semantic: encode embedding request: %w", err)
	}

	// The deadline is applied here rather than left to the caller's context so it
	// holds however the Embedder is wired. A caller that forgot to bound it would
	// otherwise inherit the request's whole timeout for a lookup that is supposed
	// to cost tens of milliseconds.
	callCtx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, http.MethodPost, e.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("semantic: build embedding request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != nil {
		if k := e.apiKey(); k != "" {
			req.Header.Set("Authorization", "Bearer "+k)
		}
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("semantic: embedding call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		// The body is NOT read into the error. An embedding service's error text
		// can echo the submitted input, and this error is counted in telemetry and
		// may be logged; echoing another request's content into a log line is the
		// leak 14 §5 forbids of anything crossing back out. The status code is the
		// actionable part.
		return nil, fmt.Errorf("semantic: embedding call: unexpected status %d", resp.StatusCode)
	}

	var parsed embedResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, fmt.Errorf("semantic: decode embedding response: %w", err)
	}
	if len(parsed.Data) == 0 {
		return nil, ErrMalformedVector
	}

	return normalize(parsed.Data[0].Embedding, e.dims)
}

// normalize validates a raw embedding and returns it as a unit-length float32
// vector.
//
// float32 rather than float64 for storage: an embedding's own quantization error
// dwarfs the difference, both Qdrant and the wire format are float32, and halving
// the width halves the memory of the index that 07 §9.2 says must stay bounded.
// The DOT PRODUCT is still accumulated in float64 (see MemoryIndex) so the
// summation error does not grow with dimensionality.
func normalize(raw []float64, dims int) ([]float32, error) {
	if dims > 0 && len(raw) != dims {
		// A width change means the model changed under a stable name — exactly the
		// situation 07 §5.5 calls a full rebuild. Accepting it would compare
		// incomparable vectors.
		return nil, fmt.Errorf("%w: got %d dimensions, want %d", ErrMalformedVector, len(raw), dims)
	}
	if len(raw) == 0 {
		return nil, ErrMalformedVector
	}

	var norm float64
	for _, v := range raw {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return nil, ErrMalformedVector
		}
		norm += v * v
	}
	norm = math.Sqrt(norm)
	if norm == 0 || math.IsNaN(norm) || math.IsInf(norm, 0) {
		// See ErrMalformedVector: dividing by a zero norm yields NaN components,
		// and NaN comparisons are false, which would make every threshold check
		// meaningless in a way no test of the happy path would reveal.
		return nil, ErrMalformedVector
	}

	out := make([]float32, len(raw))
	for i, v := range raw {
		out[i] = float32(v / norm)
	}
	return out, nil
}

// DefaultFakeDimensions is the width of the FakeEmbedder's vectors. It is small
// because the fake's geometry is a hashed feature space, not a learned one, and a
// wider space would only spread the same features further apart.
const DefaultFakeDimensions = 256

// FakeEmbedder is a deterministic, offline, hash-based embedder — and it is
// deliberately ADVERSARIAL.
//
// # Why a fake exists at all
//
// Tests must not require a real embedding service, and the eval harness must be
// runnable in CI. That much is ordinary.
//
// # Why it is adversarial, which is the part that matters
//
// The tempting fake is a random projection of the text: deterministic, cheap, and
// completely useless as a test instrument, because two near-miss prompts hash to
// near-orthogonal vectors and every measured false-positive rate is zero. A
// harness that reports 0% because its embedder cannot make the mistake is not
// measuring the cache; it is measuring the fake, and reporting that number as the
// tier's false-positive rate would be exactly the dishonesty 07 §10.2 exists to
// prevent.
//
// So this embedder reproduces the specific weakness the design attributes to real
// embedding models. 07 §3.2 and §5.4 name it precisely: negation, named entities,
// numbers, units, and time references "change meaning while barely moving the
// vector". This embedder implements that as a rule — tokens in those classes are
// weighted at lowSalienceWeight instead of 1.0 — so:
//
//	"What is the capital of Australia?"  vs  "...of Austria?"          ≈ 0.99
//	"Is it safe to mix X and Y?"         vs  "Is it NOT safe to ...?"  ≈ 0.99
//	"Convert 5 kg to pounds"             vs  "Convert 7 kg to pounds"  ≈ 0.99
//
// Those are the pairs that must NOT share an answer, sitting above any usable
// threshold. That is the point: the harness then measures whether the tier's
// DEFENCES — the threshold, the verifier, the floor — catch them, which is the
// only question worth asking.
//
// # What this means for the numbers it produces
//
// The false-positive rate measured against this embedder is a pessimistic bound on
// the defences, NOT a prediction for any real embedding model, and the threshold
// it selects is not transferable. 07 §5.3 already requires per-model, per-workload
// calibration ("there is no universal good threshold; it depends on the embedding
// model's geometry"), and Policy.CalibrationRef enforces that the tier cannot run
// in production without a recorded calibration against the model it will actually
// use.
type FakeEmbedder struct {
	dims int
}

// NewFakeEmbedder builds the deterministic offline embedder. A non-positive dims
// means DefaultFakeDimensions.
func NewFakeEmbedder(dims int) *FakeEmbedder {
	if dims <= 0 {
		dims = DefaultFakeDimensions
	}
	return &FakeEmbedder{dims: dims}
}

// Identity implements Embedder. The version suffix is part of the contract: a
// change to the feature extraction below must move this string, or the partition
// would compare vectors from two different geometries.
func (f *FakeEmbedder) Identity() string { return "fake-adversarial-v1" }

// Dimensions implements Embedder.
func (f *FakeEmbedder) Dimensions() int { return f.dims }

// lowSalienceWeight is how much a meaning-critical-but-embedding-invisible token
// contributes.
//
// It is small and non-zero on purpose. Zero would make "capital of Australia" and
// "capital of Austria" IDENTICAL vectors (similarity exactly 1.0), which is a
// stronger claim than any real embedder makes and would let a τ of 1.0 look like a
// safe answer. A small non-zero weight keeps them distinguishable in principle and
// indistinguishable in practice at any threshold anyone would ship — which is the
// real situation.
const lowSalienceWeight = 0.03

// bigramWeight down-weights adjacent-token pairs relative to single tokens. Word
// order carries real signal ("A causes B" vs "B causes A"), so it is represented;
// it is weaker than the tokens themselves because most paraphrase reorders words
// without changing meaning.
const bigramWeight = 0.35

// Embed implements Embedder. It never fails for non-empty text and makes no
// network call, so it is also the right embedder for a deployment that wants the
// index warmed offline.
func (f *FakeEmbedder) Embed(_ context.Context, text string) ([]float32, error) {
	if strings.TrimSpace(text) == "" {
		return nil, ErrNoIntent
	}

	acc := make([]float64, f.dims)
	toks := tokenize(text)

	prev := ""
	prevLow := false
	for _, t := range toks {
		low := isLowSalience(t)
		w := 1.0
		if low {
			w = lowSalienceWeight
		}
		addFeature(acc, "t:"+strings.ToLower(t.word), w)

		if prev != "" {
			bw := bigramWeight
			if low || prevLow {
				// A bigram containing a low-salience token inherits its
				// invisibility. Otherwise "of Australia" vs "of Austria" would
				// differ at full bigram weight and the pair would separate — the
				// fake would stop reproducing the failure it exists to reproduce.
				bw = lowSalienceWeight
			}
			addFeature(acc, "b:"+prev+" "+strings.ToLower(t.word), bw)
		}
		prev = strings.ToLower(t.word)
		prevLow = low
	}

	return normalize(acc, f.dims)
}

// token is one surface word plus the casing information the salience rules need.
// Casing is read before lowercasing because a capitalized mid-sentence word is the
// cheapest available proper-noun signal, and proper nouns are the entity class
// 07 §3.2 names first.
type token struct {
	word    string
	initial bool // first token of the text, where capitalization is uninformative
}

// tokenize splits text into word tokens on any non-letter, non-digit boundary.
func tokenize(text string) []token {
	var out []token
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			out = append(out, token{word: cur.String(), initial: len(out) == 0})
			cur.Reset()
		}
	}
	for _, r := range text {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			cur.WriteRune(r)
			continue
		}
		flush()
	}
	flush()
	return out
}

// isLowSalience reports whether a token is in one of the classes 07 §3.2 says
// embeddings handle worst.
func isLowSalience(t token) bool {
	lower := strings.ToLower(t.word)
	if containsDigit(t.word) {
		return true
	}
	if negationTokens[lower] || unitTokens[lower] || timeTokens[lower] {
		return true
	}
	// A capitalized token that is not the first word of the text: the proper-noun
	// signal. "I" is excluded because it is always capitalized and never an entity.
	if !t.initial && lower != "i" {
		r := []rune(t.word)
		if unicode.IsUpper(r[0]) {
			return true
		}
	}
	return false
}

func containsDigit(s string) bool {
	for _, r := range s {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

// addFeature hashes one weighted feature into the accumulator.
//
// The sign bit of the hash decides whether the feature adds or subtracts, which is
// the standard hashing-trick debiasing: without it, two colliding features always
// reinforce and the space's effective dimensionality collapses faster than the
// collision rate suggests.
func addFeature(acc []float64, feature string, weight float64) {
	h := fnv.New64a()
	_, _ = h.Write([]byte(feature))
	sum := h.Sum64()
	idx := int(sum % uint64(len(acc)))
	if sum&(1<<63) != 0 {
		weight = -weight
	}
	acc[idx] += weight
}

// negationTokens is the polarity vocabulary. It is closed and small by design: a
// wide list would make ordinary words low-salience and flatten the whole space,
// and this set is also what verify.go's polarity rule keys on, so the two stay
// consistent by sharing it.
var negationTokens = map[string]bool{
	"no": true, "not": true, "never": true, "none": true, "nobody": true,
	"nothing": true, "neither": true, "nor": true, "without": true,
	"cannot": true, "cant": true, "dont": true, "doesnt": true, "didnt": true,
	"isnt": true, "arent": true, "wasnt": true, "werent": true,
	"shouldnt": true, "wouldnt": true, "couldnt": true, "wont": true,
	"unsafe": true, "illegal": true, "invalid": true, "unable": true,
	"except": true, "excluding": true, "unless": true,
}

// unitTokens is the measurement vocabulary. A unit swap changes the correct answer
// while barely moving a vector ("5 kg" vs "5 lb"), and it is one of the four
// near-miss categories the eval dataset is built around.
var unitTokens = map[string]bool{
	"kg": true, "kgs": true, "kilogram": true, "kilograms": true,
	"lb": true, "lbs": true, "pound": true, "pounds": true,
	"g": true, "gram": true, "grams": true, "oz": true, "ounce": true, "ounces": true,
	"km": true, "kilometer": true, "kilometers": true, "kilometre": true, "kilometres": true,
	"mi": true, "mile": true, "miles": true, "m": true, "meter": true, "meters": true,
	"ft": true, "foot": true, "feet": true, "in": true, "inch": true, "inches": true,
	"cm": true, "centimeter": true, "centimeters": true, "mm": true,
	"celsius": true, "centigrade": true, "fahrenheit": true, "kelvin": true,
	"usd": true, "eur": true, "gbp": true, "jpy": true, "inr": true, "cad": true, "aud": true,
	"dollars": true, "euros": true, "pounds_sterling": true, "yen": true, "rupees": true,
	"l": true, "liter": true, "liters": true, "litre": true, "litres": true,
	"ml": true, "gal": true, "gallon": true, "gallons": true,
	"mg": true, "mcg": true, "ms": true, "sec": true, "seconds": true,
	"min": true, "minutes": true, "hr": true, "hours": true,
	"gb": true, "mb": true, "kb": true, "tb": true, "gib": true, "mib": true,
	"bps": true, "mbps": true, "gbps": true,
}

// timeTokens is the temporal-reference vocabulary. 07 §3.2's "temporal drift" case:
// the same question asked about a different period has a different answer, and the
// vectors barely move. Four-digit years are already caught by containsDigit.
var timeTokens = map[string]bool{
	"today": true, "yesterday": true, "tomorrow": true, "now": true,
	"current": true, "currently": true, "latest": true, "recent": true,
	"recently": true, "upcoming": true, "past": true, "previous": true,
	"last": true, "next": true, "this": true, "ytd": true, "mtd": true, "qtd": true,
	"january": true, "february": true, "march": true, "april": true, "may": true,
	"june": true, "july": true, "august": true, "september": true, "october": true,
	"november": true, "december": true,
	"monday": true, "tuesday": true, "wednesday": true, "thursday": true,
	"friday": true, "saturday": true, "sunday": true,
	"week": true, "month": true, "quarter": true, "year": true,
	"weekly": true, "monthly": true, "quarterly": true, "annual": true, "annually": true,
}
