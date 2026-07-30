// Package semantic implements the semantic tier of the gateway's response cache
// (07-cache-design §5, tier 2) — the gated, opt-in half of the two-tier model.
//
// # What this tier is
//
// Not a better exact cache. 07 §3.2 is emphatic: it "is a DIFFERENT KIND OF THING —
// a probabilistic classifier whose false positives are wrong answers — and it is
// designed as such: gated (§6), thresholded conservatively (§5.3), monitored for
// false positives (§10), and never applied to requests where a wrong answer is
// unacceptable (§6.2)."
//
// The exact tier (package cache) asserts an IDENTITY and its correctness is a
// property of its key. This tier asserts an EQUIVALENCE and can be wrong. Every
// design decision in this package follows from that one asymmetry.
//
// # The three invariants
//
//  1. IT ALWAYS FAILS OPEN. An embedding timeout, an unreachable index, a malformed
//     vector, a corrupt payload, a latched budget breach — every one is a MISS,
//     never an error (04 §2.5, which names the embedding timeout and the vector-index
//     error explicitly). Lookup returns no error at all, so there is nothing for a
//     caller to be tempted to propagate. The pipeline must be correct with this
//     package deleted, and a miss is what "deleted" looks like.
//
//  2. NO SEMANTIC HIT CROSSES AN ISOLATION BOUNDARY. The hard scope is a required
//     argument to the search, applied where the candidate set is FORMED and never
//     after (index.go), and re-asserted against every candidate the index returns.
//     14 §5: "a cross-tenant semantic cache would leak on merely SIMILAR prompts,
//     not just identical ones. The tenant partition must therefore be applied to the
//     semantic index itself."
//
//  3. CORRECTNESS OUTRANKS HIT RATE, EVERYWHERE. Where they conflict this package
//     chooses correctness and says so at the site. The places they conflict, each
//     argued where it lives: the threshold is tuned to a false-positive budget and
//     not to a hit rate (threshold.go); a caller's `cache: allow` does not unlock
//     sampled generations for this tier the way it does for the exact one
//     (floor.go); tool-bearing, multi-turn, and non-text requests are excluded even
//     where the exact tier admits them (floor.go, intent.go); a verification
//     rejection is a miss and the runner-up candidate is NOT tried (Lookup);
//     verification defaults ON rather than off (verify.go); and a breached
//     false-positive budget latches serving off rather than merely paging someone
//     (measure.go).
//
// # The ordering, which is structural rather than conventional
//
// 07 §6.1: "A request is checked against the exact tier first, then — only if
// eligible — the semantic tier." That ordering is a latency decision as much as a
// correctness one (07 §9.4: "cheap-and-safe exact tier first, expensive-and-risky
// semantic tier second and only when eligible").
//
// LookupRequest.Exact carries the exact tier's already-computed cache.Result, and
// Lookup returns immediately when it hit. The integration therefore CANNOT run a
// semantic lookup on an exact hit even by accident — there is no code path through
// this package that reaches an embedding call with an exact hit in hand.
//
// # How it composes with the exact tier
//
// It extends, and does not duplicate:
//
//	the gate         cache.Policy.Gate is RUN, then narrowed (floor.go). Semantic
//	                 eligibility is a strict subset of exact eligibility, expressed
//	                 as code rather than as a comment.
//	the reasons      cache.Reason* constants are reported verbatim when the exact
//	                 gate refused; semantic-only refusals add their own.
//	the outcome      cache.MetricSemanticHit — the label metrics.go reserved and
//	                 never emitted — is emitted here, so 07 §10.1's exact/semantic
//	                 split is one counter with two labels rather than two counters.
//	the savings      cache.Metrics.RecordSavings, so there is one exact-decimal
//	                 savings accumulator in the process (15 §6.1).
//	the entry        cache.Entry is the stored artifact, so cache.NewReplayStream
//	                 replays a semantic hit as a stream with no new code (07 §7.2).
//	the scope        cache.Scope and cache.ScopeOf derive the isolation boundary, so
//	                 both tiers partition on the same thing by construction.
//
// # What it does NOT share, and why
//
// The response payload. 07 §9.2 describes the semantic tier as "a vector index plus
// a payload store holding the cached response for each indexed vector", and that is
// what this package builds: the answer is stored in the index's payload, not looked
// up from the exact tier's store. The alternative — store the exact key and read it
// back — would be strictly better (one copy of the answer, and the exact tier's
// already-shipped validity checks reused verbatim), and it is not available because
// cache.Cache exposes no lookup-by-key. That seam is reported rather than cut.
//
// # Three floor inputs the canonical request cannot express
//
// The exact tier reports two (RequiresFreshness, NonPersistable). This tier adds
// HighStakes and Class, for the same reason and with the same consequence: they are
// explicit fields the integration must populate from policy, not defaults that
// quietly classify every request as safe. See the gap notes on FloorInput.
package semantic

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// payloadSchemaVersion is the shape version of a stored index payload.
//
// It is checked on read and a mismatch is a MISS. It is THIS package's version, not
// the exact tier's, because the two payloads are different artifacts written by
// different code — sharing a version number would mean an exact-tier shape change
// silently invalidated the vector index, and a semantic-side change silently did not.
const payloadSchemaVersion = 1

// storedEntry is what the index holds beside each vector.
//
// It mirrors cache.Entry's fields rather than embedding the type, and the reason is
// specific: cache.Entry carries a SchemaVersion validated against a constant the
// exact tier keeps unexported, so embedding it would mean writing a version this
// package cannot name and reading one it cannot check. Mirroring keeps each tier's
// payload validated by the tier that wrote it.
type storedEntry struct {
	V int `json:"v"`

	// Response is the canonical response with its Gateway block ZEROED and its ID
	// cleared, for the reasons cache.Entry states: that block describes the request
	// that produced the answer, and replaying it would misattribute the trace and
	// leak one caller's request identifiers to another (14 §5).
	Response canonical.Response `json:"response"`

	ModelVersion string              `json:"model_version,omitempty"`
	ServedBy     *canonical.ServedBy `json:"served_by,omitempty"`
	CreatedAtMS  int64               `json:"created_at_ms"`
	AvoidedCost  *canonical.Cost     `json:"avoided_cost,omitempty"`
}

// LookupRequest is everything the semantic tier needs to gate and read for one
// request.
//
// It is passed BY VALUE despite its size, matching cache.LookupRequest and for the
// same reason: Principal is a security boundary, the isolation scope is derived from
// it, and a pointer parameter would let a caller swap the principal between the
// floor's verdict and the partition's derivation. A copy makes that class of bug
// unexpressible.
type LookupRequest struct {
	// Principal is the authenticated caller. The isolation scope comes from it and
	// NEVER from the request body, which is caller-controlled (05 §3, 14 §5).
	Principal auth.Principal

	// Request is the canonical request.
	Request *canonical.Request

	// Exact is the exact tier's result for this request.
	//
	// It is REQUIRED input, not an optimization. 07 §6.1 orders the tiers, and
	// carrying the exact result here is what makes the ordering impossible to get
	// wrong: Lookup returns immediately if it hit, so no embedding call, no search,
	// and no threshold comparison can happen on a request the exact tier already
	// answered.
	Exact cache.Result

	// ExactPolicy is the exact tier's policy. The floor runs its Gate to derive the
	// subset relation (floor.go), and the partition honors its key-promotion knobs
	// (intent.go).
	ExactPolicy cache.Policy

	// ModelVersion is the identity of the model behind the request's target,
	// resolved from the config snapshot before routing. It is checked against the
	// stored entry on read (07 §8.2) — a semantic hit is held to the same
	// model-version invalidation as an exact one, because "a stale semantic hit is a
	// wrong hit and is retired identically" (07 §8.4).
	ModelVersion string

	// MaxStaleness refuses a hit older than this (07 §6.3). Always honored: it makes
	// the cache more conservative.
	MaxStaleness time.Duration

	// RequiresFreshness, NonPersistable, and HighStakes are the correctness-floor
	// inputs the canonical request cannot express. See FloorInput.
	RequiresFreshness bool
	NonPersistable    bool
	HighStakes        bool

	// Class is the operator-assigned workload class, checked against
	// Policy.SafeClasses. It comes from policy, never from the request body — a
	// caller who could name their own class could opt themselves into the tier,
	// which is exactly what ADR-0007 makes an operator decision.
	Class string
}

// Result is the semantic tier's outcome for one request.
//
// It never carries an error. Every failure is already folded into a miss.
type Result struct {
	// Outcome is the caller-visible block (05 §6.4), populated ONLY on a hit. On
	// anything else it is the zero value, and the integration leaves the exact
	// tier's already-reported outcome in place — a semantic miss does not change what
	// the caller was told, because the caller was already told `miss`.
	Outcome canonical.CacheOutcome

	// Response is the answer to serve on a hit, and nil otherwise.
	Response *canonical.Response

	// Entry is the answer as a cache.Entry, so cache.NewReplayStream can serve a
	// semantic hit as a stream with no code of its own (07 §7.2).
	//
	// Its SchemaVersion is deliberately left ZERO. It is a VIEW built for replay,
	// never something the exact tier's store wrote or will read, and stamping the
	// exact tier's version onto a payload the exact tier never wrote would be a lie
	// that a future validity check could act on.
	Entry *cache.Entry

	// AvoidedCost is what this hit saved (07 §10.1).
	AvoidedCost *canonical.Cost

	// Similarity is the winning candidate's cosine similarity, for the response
	// block (canonical.CacheOutcome.Similarity) and the histogram (13 §4.3).
	Similarity float64

	// Reason names why the tier did not hit, for telemetry (07 §10.1). It is
	// operator-facing and is NOT surfaced to the caller: 14 §5 requires anything
	// crossing back to a caller to carry no cross-tenant signal, and while every
	// value here names a property of the caller's own request, keeping the field
	// one-directional means that stays true without depending on a review.
	Reason string

	// Writeback is the token the post-response write path presents to Store. It is
	// nil whenever this request must not be indexed.
	//
	// It carries the VECTOR computed on the read path, so a write does not re-embed.
	// That is not a micro-optimization: the embedding is the expensive leg (07 §9.4),
	// and embedding twice per miss would double the tier's cost on exactly the
	// requests it did not help.
	Writeback *Writeback
}

// Hit reports whether the lookup produced a servable cached response.
func (r Result) Hit() bool { return r.Outcome.Outcome == outcomeHit }

// Writeback carries the derived partition, the computed vector, and the gate's TTL
// from the read path to the write path.
//
// As in the exact tier, the READ produces the WRITE token on purpose: a partition
// derived twice is a partition that can differ once, and a vector indexed under a
// different partition than the read searched is an index that never hits and never
// reports why.
type Writeback struct {
	Partition Partition
	Vector    []float32
	Intent    string
	PointID   string

	// TTL is the effective vector lifetime, inherited from the exact tier's gate so
	// both tiers make the same staleness promise (07 §8.4).
	TTL time.Duration

	ModelVersion string
	Logical      string
	Team         string
}

// Caller-visible outcome vocabulary (05 §6.4), matching the exact tier's.
const (
	outcomeHit   = "hit"
	typeSemantic = "semantic"

	// defaultCurrency is the currency a zeroed cost renders in when the stored entry
	// carried none. It matches 05 §6.3's example and 15 §4's pricing-table unit.
	defaultCurrency = "USD"
)

// Cache is the semantic tier.
//
// Construct it with New. A Cache with a nil Embedder or nil Index is valid and always
// misses, which is the correct behavior for a deployment that has not provisioned
// them: caching off is a cost outcome, never an availability one.
type Cache struct {
	embedder Embedder
	index    Index
	policy   Policy
	verifier Verifier
	shadow   *Shadow

	metrics *Metrics

	// exact is the exact tier's metrics sink, so the semantic hit count and the
	// savings land in the SAME counters the exact tier uses (07 §10.1). A separate
	// hit counter here would produce two hit rates that disagree.
	exact *cache.Metrics

	clock func() time.Time

	// ready records why the tier cannot serve, when it cannot. It is computed once at
	// construction rather than per request, because a misconfiguration is not a
	// per-request condition and re-deciding it on the hot path would put a
	// validation in a latency budget measured in tens of milliseconds.
	ready       bool
	readyReason string
}

// Option configures a Cache.
type Option func(*Cache)

// WithMetrics attaches the semantic metrics sink. A nil sink is valid; the Cache
// allocates its own so telemetry is never a nil-check on the request path.
func WithMetrics(m *Metrics) Option {
	return func(c *Cache) {
		if m != nil {
			c.metrics = m
		}
	}
}

// WithExactMetrics attaches the exact tier's sink, where the semantic_hit outcome and
// the avoided cost are recorded. Passing the same *cache.Metrics the exact Cache holds
// is the intended wiring; omitting it means semantic hits are invisible in the
// tier-split hit rate.
func WithExactMetrics(m *cache.Metrics) Option {
	return func(c *Cache) {
		if m != nil {
			c.exact = m
		}
	}
}

// WithVerifier overrides the verifier selected by Policy.Verification. It exists for
// the model verifier, which needs an endpoint the policy cannot construct.
func WithVerifier(v Verifier) Option {
	return func(c *Cache) {
		if v != nil {
			c.verifier = v
		}
	}
}

// WithShadow attaches the false-positive sampler (07 §10.2).
func WithShadow(s *Shadow) Option {
	return func(c *Cache) { c.shadow = s }
}

// WithClock overrides the time source, for tests that need to age a vector without
// sleeping.
func WithClock(f func() time.Time) Option {
	return func(c *Cache) {
		if f != nil {
			c.clock = f
		}
	}
}

// New builds a semantic Cache.
//
// It VALIDATES the threshold at construction and records the failure rather than
// returning an error, so a misconfigured deployment gets permanent misses instead of a
// refused startup. That is 04 §2.5 applied to configuration: the cache may not fail a
// request, and it may not fail a boot either — a deployment whose semantic policy is
// wrong should serve traffic with the tier silent.
//
// The failure is not silent to an operator, though: Ready reports it, so a startup
// hook can log it and a readiness probe can refuse to call the deployment
// production-ready.
func New(embedder Embedder, index Index, policy Policy, opts ...Option) *Cache {
	c := &Cache{
		embedder: embedder,
		index:    index,
		policy:   policy.withDefaults(),
		metrics:  NewMetrics(),
		clock:    time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	if c.verifier == nil {
		c.verifier = VerifierFor(c.policy.Verification, nil)
	}
	c.ready, c.readyReason = c.checkReady()
	return c
}

// checkReady decides once whether the tier can serve.
func (c *Cache) checkReady() (bool, string) {
	switch {
	case !c.policy.Enabled:
		return false, ReasonSemanticDisabled
	case c.embedder == nil:
		return false, ReasonNoEmbedder
	case c.index == nil:
		return false, ReasonNoIndex
	case len(c.policy.SafeClasses) == 0:
		// ADR-0007's opt-in: with no class declared safe, nothing is eligible. It is
		// reported as a readiness reason rather than discovered per request, so an
		// operator who enabled the tier and forgot the allowlist finds out at boot.
		return false, ReasonNotSafeClass
	}
	if err := c.policy.Threshold.Validate(c.embedder); err != nil {
		return false, ReasonUncalibratedThreshold
	}
	return true, ""
}

// Ready reports whether the tier can serve, and why not when it cannot.
//
// The error is informational: nothing on the request path consults it, because every
// not-ready condition already resolves to a miss. Its consumers are a startup log line
// and a readiness endpoint.
func (c *Cache) Ready() (bool, error) {
	if c.ready {
		return true, nil
	}
	if err := c.policy.Threshold.Validate(c.embedder); err != nil {
		return false, err
	}
	return false, errors.New("semantic: tier not ready: " + c.readyReason)
}

// Metrics returns the semantic tier's telemetry sink.
func (c *Cache) Metrics() *Metrics { return c.metrics }

// Policy returns the active semantic policy.
func (c *Cache) Policy() Policy { return c.policy }

// Lookup runs the semantic tier for one request (07 §5.1).
//
// It NEVER returns an error. Every failure — an exact hit that makes this tier moot, an
// ineligible request, an uncalibrated threshold, an embedding timeout, an unreachable
// index, a malformed vector, a corrupt payload, a stale entry, a failed verification, a
// latched budget breach — resolves to a miss. Assert this: the cache can never fail a
// request (04 §2.5).
//
// The pipeline order it implements, from 07 §5.1:
//
//	[0] exact tier already hit?          → do not run at all
//	[1] build the semantic key text      → intent.go
//	[2] embed → vector v                 → bounded by NFR-LAT-003's budget
//	[3] ANN search in the SCOPED index   → index.go, partition applied in-search
//	[4] threshold: s ≥ τ ?               → threshold.go
//	[5] verify confidence gate           → verify.go
//	    pass → HIT; fail → MISS
func (c *Cache) Lookup(ctx context.Context, in LookupRequest) Result {
	start := c.clock()

	// [0] The ordering (07 §6.1). This is first, before the kill switch and before
	// the gate, because a request the exact tier answered is not a request this tier
	// has an opinion about — reporting it as `disabled` or `ineligible` would put a
	// misleading reason on a request that was served perfectly.
	if in.Exact.Hit() {
		return Result{Reason: ReasonExactHit}
	}

	logical := logicalLabel(in.Request)

	if !c.ready {
		return c.ineligible(logical, c.readyReason, start)
	}

	// A breached false-positive budget latches serving off (07 §10.3). It is checked
	// before any work: the tier has measured itself serving wrong answers above the
	// agreed rate, so the correct action is to stop, not to try once more.
	if tripped, _ := c.shadow.Tripped(); tripped {
		return c.ineligible(logical, "fp_budget_breached", start)
	}

	verdict := c.policy.Floor(FloorInput{
		Request:           in.Request,
		Exact:             in.ExactPolicy,
		RequiresFreshness: in.RequiresFreshness,
		NonPersistable:    in.NonPersistable,
		HighStakes:        in.HighStakes,
		Class:             in.Class,
	})
	if !verdict.Eligible() {
		return c.ineligible(logical, verdict.Reason, start)
	}

	// [1] The semantic key text (07 §5.2). The floor already validated it, so an
	// error here cannot happen — but it is handled rather than ignored, because "it
	// cannot happen" is how a package acquires a panic on the request path.
	intent, err := IntentText(in.Request, c.policy.MaxUserTurns, c.policy.MaxIntentRunes)
	if err != nil {
		return c.ineligible(logical, intentReason(err), start)
	}

	part, err := PartitionOf(cache.ScopeOf(in.Principal), in.Request, in.ExactPolicy, c.embedder, c.policy.SemanticsVersion)
	if err != nil || part.IsZero() {
		// A partition we cannot derive is a search we must not run: an unpartitioned
		// search is a search across every tenant. Missing is the only safe reading.
		return c.ineligible(logical, "partition_derivation", start)
	}

	// [2] Embed. This is the network call on the request path and the expensive leg
	// (03 §5.1, 07 §9.4). Its budget is NFR-LAT-003's, accounted separately from
	// NFR-LAT-001, and exceeding it is a MISS (04 §2.5: "if it does not return in
	// budget, the request proceeds as a miss").
	embedStart := c.clock()
	vector, err := c.embedder.Embed(ctx, intent)
	c.metrics.RecordLeg(LegEmbed, c.clock().Sub(embedStart), err != nil)
	if err != nil {
		// No vector means nothing to search AND nothing to index. The Writeback is
		// nil, so the write path does not have to know why.
		return c.miss("embed_failed", start, nil)
	}

	// The write token is minted here, from the read's own partition and vector. See
	// Writeback.
	var wb *Writeback
	if verdict.Write {
		wb = &Writeback{
			Partition:    part,
			Vector:       vector,
			Intent:       intent,
			PointID:      PointID(part, intent),
			TTL:          verdict.TTL,
			ModelVersion: in.ModelVersion,
			Logical:      logical,
			Team:         in.Principal.Team,
		}
	}

	if !verdict.Read {
		// `refresh` skips the read and indexes the fresh result (07 §6.3). It is a
		// miss, not a bypass: a provider call happens and its result is captured.
		return c.miss("directive_refresh", start, wb)
	}

	// [3] Search — inside the partition, never across it (index.go).
	searchStart := c.clock()
	// k = 1. The runner-up is deliberately not fetched: see the rejection handling
	// below for why trying it would be the wrong thing to do with it.
	candidates, err := c.index.Search(ctx, part, vector, 1, c.clock())
	c.metrics.RecordLeg(LegSearch, c.clock().Sub(searchStart), err != nil)
	if err != nil {
		return c.miss("search_failed", start, wb)
	}
	if len(candidates) == 0 {
		return c.miss("no_neighbour", start, wb)
	}
	best := candidates[0]

	// The isolation re-assertion (14 §5). The index already filtered inside the
	// search; this checks its claim.
	//
	// A mismatch discards the ENTIRE response rather than dropping the offender and
	// keeping the rest, and that distinction is the whole posture: an index that just
	// violated its filter contract has told us nothing we can trust in that response.
	// Note the direction — the correct result is a MISS, not a filtered-out hit,
	// because a filtered-out hit means the foreign vector was already a candidate.
	if best.Partition != part.ID() {
		c.metrics.RecordIsolationViolation()
		return c.miss("isolation_violation", start, wb)
	}

	// [4] Threshold (07 §5.3). Applied in exactly one place — Threshold.Admits — so
	// there is one code path that can be wrong about it.
	admitted := c.policy.Threshold.Admits(best.Similarity, in.Request.Cache)
	c.metrics.RecordCandidate(best.Similarity, admitted)
	if !admitted {
		// Below threshold is an ordinary miss and the commonest outcome by design.
		// 13 §8.1 reads the similarity histogram's density near τ as the warning
		// that τ is too loose, which is why the rejected candidate was recorded
		// above rather than only the accepted ones.
		return c.miss("below_threshold", start, wb)
	}

	// Decode the payload before verification, so a corrupt entry costs no
	// verification call.
	var stored storedEntry
	if err := json.Unmarshal(best.Entry, &stored); err != nil {
		return c.miss("corrupt_entry", start, wb)
	}
	if stored.V != payloadSchemaVersion {
		return c.miss("schema_mismatch", start, wb)
	}

	// Model-version invalidation and staleness, held to the same rules as the exact
	// tier (07 §8.2, §8.4: "Semantic-tier entries are held to the same bounds; a
	// stale semantic hit is a wrong hit and is retired identically"). An empty
	// requested version means the integration has no version signal, and the check is
	// skipped rather than guessed, matching cache.Cache.Lookup.
	if in.ModelVersion != "" && stored.ModelVersion != in.ModelVersion {
		return c.miss("model_version", start, wb)
	}
	now := c.clock()
	age := now.Sub(time.UnixMilli(stored.CreatedAtMS))
	if age < 0 {
		// A future-dated entry means clock skew between writers. Treating it as fresh
		// would let a skewed writer defeat max-staleness entirely.
		return c.miss("clock_skew", start, wb)
	}
	if in.MaxStaleness > 0 && age > in.MaxStaleness {
		return c.miss("max_staleness", start, wb)
	}

	// [5] Verify-before-serve (07 §6.4). The second confidence gate, reading the TEXT
	// rather than the vector, because the pairs the threshold cannot separate are the
	// pairs the geometry has already collapsed (07 §5.4).
	verifyStart := c.clock()
	equivalent, verr := c.verifier.Verify(ctx, intent, best.Intent)
	c.metrics.RecordLeg(LegVerify, c.clock().Sub(verifyStart), verr != nil)
	c.metrics.RecordVerification(equivalent, verr)
	if verr != nil || !equivalent {
		// A rejection is a MISS, and the runner-up candidate is NOT tried.
		//
		// Trying it would convert a rejection into a retry — shopping down the
		// candidate list for something that passes, which raises the hit rate by
		// relaxing the very check that produced the rejection. Correctness outranks
		// hit rate; a request whose nearest neighbour is not equivalent is a request
		// that should go to the provider.
		reason := "verification_rejected"
		if verr != nil {
			reason = "verification_failed"
		}
		return c.miss(reason, start, wb)
	}

	// A HIT. Build the caller-facing response from the stored one.
	resp := stored.Response
	resp.Gateway = canonical.GatewayMeta{}
	resp.Usage.EstimatedCost = zeroCost(stored.AvoidedCost)

	ageSeconds := int(age.Seconds())
	kind := typeSemantic
	similarity := best.Similarity

	entry := &cache.Entry{
		// SchemaVersion deliberately unset — see Result.Entry.
		Response:        stored.Response,
		ModelVersion:    stored.ModelVersion,
		ServedBy:        stored.ServedBy,
		CreatedAtUnixMS: stored.CreatedAtMS,
		AvoidedCost:     stored.AvoidedCost,
	}

	// The outcome and the savings land in the EXACT tier's counters, under the
	// semantic label metrics.go reserved. One counter, two labels, never merged
	// (07 §10.1).
	if c.exact != nil {
		c.exact.RecordLookup(cache.MetricSemanticHit, logical, "", now.Sub(start))
		c.exact.RecordSavings(in.Principal.Team, logical, stored.AvoidedCost)
	}

	// Shadow-sample this hit (07 §10.2). It returns immediately; the counterfactual
	// runs on a detached goroutine, off the critical path.
	c.shadow.Observe(ctx, in.Request, &resp)

	return Result{
		Outcome: canonical.CacheOutcome{
			Outcome:    outcomeHit,
			Type:       &kind,
			Similarity: &similarity,
			AgeSeconds: &ageSeconds,
		},
		Response:    &resp,
		Entry:       entry,
		AvoidedCost: stored.AvoidedCost,
		Similarity:  best.Similarity,
		// A hit is not re-indexed. Refreshing a vector's expiry on read would let a
		// popular neighbour outlive its staleness bound indefinitely (07 §8.1: a
		// bound that renews itself is not a bound).
		Writeback: nil,
	}
}

// ineligible records a request that never reached the search.
//
// It emits cache.MetricIneligible with the semantic reason, which is safe to add to
// the exact tier's counter for one reason: the exact tier reported this request as a
// MISS (it did not hit and it was not exact-ineligible, or this code would not be
// running), so an `ineligible` here labels a distinct fact — the request was eligible
// for the cheap tier and not for the risky one. 07 §10.1 wants exactly that
// distinguishable, since "the cache is not helping" and "the gate is refusing
// everything" are different problems with different fixes.
func (c *Cache) ineligible(logical, reason string, start time.Time) Result {
	took := c.clock().Sub(start)
	c.metrics.RecordLeg(LegTotal, took, false)
	if c.exact != nil {
		c.exact.RecordLookup(cache.MetricIneligible, logical, reason, took)
	}
	return Result{Reason: reason}
}

// miss records a semantic miss.
//
// It does NOT emit a cache.MetricMiss to the exact tier's counter, and that omission
// is deliberate: the exact tier already counted this request as a miss, and counting it
// again would double the denominator of the hit rate and halve every rate computed from
// it. The reason lands in this tier's own by-reason counter instead, and the total
// latency lands in LegTotal — because NFR-LAT-003's budget is spent on misses too,
// which is the whole point of budgeting the embedding separately: it is paid by the
// requests the tier did not help.
func (c *Cache) miss(reason string, start time.Time, wb *Writeback) Result {
	c.metrics.RecordMiss(reason, c.clock().Sub(start))
	return Result{Reason: reason, Writeback: wb}
}

// Store indexes a fresh response as a future neighbour.
//
// It NEVER returns an error, for the same reason Lookup does not: a failed index write
// costs a future hit, and nothing else. Callers on the request path should prefer
// WriteBehind, which detaches the write from the response.
func (c *Cache) Store(ctx context.Context, wb *Writeback, resp *canonical.Response, servedBy *canonical.ServedBy) {
	if wb == nil || resp == nil || c.index == nil || !c.ready {
		return
	}
	if wb.TTL <= 0 {
		// A vector with no positive TTL has no staleness bound (07 §8.1). Not
		// writing is the only safe reading of a zero TTL.
		return
	}
	if wb.Partition.IsZero() || len(wb.Vector) == 0 || wb.Intent == "" {
		return
	}

	entry := storedEntry{
		V:            payloadSchemaVersion,
		Response:     *resp,
		ModelVersion: wb.ModelVersion,
		ServedBy:     servedBy,
		CreatedAtMS:  c.clock().UnixMilli(),
		AvoidedCost:  resp.Usage.EstimatedCost,
	}
	// Strip this request's identity before storing. See storedEntry.Response.
	entry.Response.Gateway = canonical.GatewayMeta{}
	entry.Response.ID = ""

	raw, err := json.Marshal(entry)
	if err != nil {
		c.metrics.RecordIndexWrite(true)
		return
	}

	rec := Record{
		ID:            wb.PointID,
		Vector:        wb.Vector,
		Intent:        wb.Intent,
		Entry:         raw,
		ExpiresAtUnix: c.clock().Add(wb.TTL).Unix(),
	}
	if err := c.index.Upsert(ctx, wb.Partition, rec); err != nil {
		c.metrics.RecordIndexWrite(true)
		return
	}
	c.metrics.RecordIndexWrite(false)
}

// WriteBehind performs Store off the request path (04 §5.3).
//
// The write runs on a context DETACHED from the request's, matching
// cache.Cache.WriteBehind: the request context is cancelled the instant the response is
// written, and a write-behind that inherited it would be cancelled before it ran — an
// index that never populates and never says why. Cancellation-carrying values (request
// id, logger) survive via context.WithoutCancel so the write is still traceable.
//
// The returned channel closes once the write has settled. The request path ignores it;
// tests and shutdown paths wait on it.
func (c *Cache) WriteBehind(ctx context.Context, wb *Writeback, resp *canonical.Response, servedBy *canonical.ServedBy) <-chan struct{} {
	done := make(chan struct{})
	if wb == nil || resp == nil || c.index == nil {
		close(done)
		return done
	}

	// Copy the response so a concurrent egress mutation (stamping the gateway block)
	// cannot race the marshal on this goroutine.
	snapshot := *resp
	detached := context.WithoutCancel(ctx)

	go func() {
		defer close(done)
		c.Store(detached, wb, &snapshot, servedBy)
	}()
	return done
}

// PurgeScope removes every vector belonging to one isolation scope (07 §8.3).
//
// Unlike everything on the request path, purge RETURNS its error: 07 §8.3 requires
// purge to be "prompt and verifiable", and "the entry will expire eventually via TTL"
// is not an acceptable answer to a data-subject deletion. A silent failure here is a
// compliance violation, not a degradation.
//
// It takes a cache.Scope rather than a Partition, and that is the point: a compliance
// purge knows the tenant, not the cross-product of request shapes that tenant sent.
// The scope digest is stored beside every point precisely so this call can exist.
func (c *Cache) PurgeScope(ctx context.Context, scope cache.Scope) error {
	if c.index == nil {
		return errors.New("semantic: no index configured; nothing to purge")
	}
	if err := c.index.DeleteScope(ctx, ScopeIDOf(scope, c.policy.SemanticsVersion)); err != nil {
		return err
	}
	return nil
}

// zeroCost renders the caller-visible cost of a cache hit.
//
// A hit spent nothing upstream (10 §8.2). Returning an explicit zero rather than
// dropping the field distinguishes "this cost nothing" from "cost is unknown", and it
// preserves the currency so a caller summing costs across responses does not have to
// special-case the hit. It mirrors the exact tier's zeroCost, which is unexported.
func zeroCost(original *canonical.Cost) *canonical.Cost {
	currency := defaultCurrency
	if original != nil && original.Currency != "" {
		currency = original.Currency
	}
	return &canonical.Cost{Currency: currency, Amount: "0", IsEstimate: true}
}

// logicalLabel is the low-cardinality model label for telemetry (13 §3.1). A
// capability selector has no logical id, so it collapses to one constant bucket rather
// than exploding cardinality with a rendering of the selector. It matches the exact
// tier's label vocabulary exactly, so the two tiers' counters join.
func logicalLabel(req *canonical.Request) string {
	if req == nil {
		return "unknown"
	}
	if req.Model.Logical != "" {
		return req.Model.Logical
	}
	return "capability-selector"
}
