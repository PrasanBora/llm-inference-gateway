// Package cache implements the exact-match tier of the gateway's response cache
// (07-cache-design §3, tier 1).
//
// # The one invariant that governs every line here
//
// The cache is a PURE ACCELERATOR and ALWAYS FAILS OPEN (04-system-design §2.5,
// §9.1, ADR-0005). An unreachable store, a timed-out lookup, a corrupt entry, a
// schema mismatch, an unparseable key — every one of them is a MISS, never an
// error. No exported function on the request path returns an error, because a
// cache that can fail a request has traded the reliability it was supposed to
// protect for the cost saving it was supposed to deliver. The pipeline must be
// correct with this package deleted; a miss is exactly what "deleted" looks
// like.
//
// The single exception is deliberate and is off the request path: PurgeKey,
// PurgeScope, and PurgeSemanticsVersion DO return errors, because 07 §8.3
// requires purge to be "prompt and verifiable" — a compliance deletion that
// silently failed is a compliance violation, not a degradation.
//
// # The correctness doctrine (07 §2)
//
// A cache miss costs money; a wrong cache hit costs trust. Every ambiguity in
// this package resolves toward missing:
//
//   - The key errs toward INCLUSION (07 §4.2). Over-keying costs hit rate;
//     under-keying returns wrong answers. Those errors are not symmetric, so a
//     field is excluded only with a positive argument that it cannot change the
//     answer. key.go states that argument for every exclusion.
//   - Tenant scope lives IN the key, never in a filter applied after lookup
//     (07 §4.4, 14-security §5). A cross-scope key does not exist for you.
//   - temperature > 0 is not cacheable without an explicit caller opt-in
//     (07 §4.3), because caching a sampled generation silently converts a
//     sampling call into a deterministic one.
//   - Only whole, cleanly-terminated streams are captured (07 §7.1). A partial
//     answer must never become a cache entry.
//
// # Scope
//
// Exact tier ONLY. The semantic tier (07 §5) is gated behind this one, is opt-in
// per ADR-0007, and is not implemented here: no embeddings, no vector index, no
// similarity threshold. Result.Outcome.Type is always "exact" on a hit, and the
// metrics vocabulary reserves semantic_hit without ever emitting it.
//
// # Two floor inputs the canonical request cannot express
//
// 07 §6.2's correctness floor excludes requests that require freshness and
// content that data classification forbids persisting. Neither is expressible in
// canonical.Request today, so LookupRequest carries them as explicit fields
// (RequiresFreshness, NonPersistable) for the integration to populate from
// policy. Defaulting them to false is safe only because the *other* floor rules
// (non-determinism, side-effecting tools) already exclude the common dangerous
// shapes; see gate.go and the package's design-doc gap notes.
package cache

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// entrySchemaVersion is the on-the-wire shape version of a stored Entry.
//
// It is checked on read and a mismatch is a MISS. Without it, a binary rolled
// out with a changed Entry shape would deserialize an old entry into a new
// struct and serve a subtly wrong answer — the silent failure 07 §2 exists to
// prevent. Bumping this is the cheap way to retire every entry whose *shape*
// changed, distinct from bumping the semantics version (07 §8.3), which retires
// every entry whose *meaning* changed.
const entrySchemaVersion = 1

// Entry is a cached response plus the metadata needed to replay it, validate its
// freshness, and attribute the savings (07 §7.1).
//
// The stored artifact is the canonical assembled response — not a provider
// payload — which is what lets one entry serve a caller who arrives through a
// different inbound dialect (07 §4.1).
type Entry struct {
	// SchemaVersion guards against a shape change; see entrySchemaVersion.
	SchemaVersion int `json:"v"`

	// Response is the canonical response with its Gateway block DELIBERATELY
	// ZEROED. That block describes the request that produced the answer — its
	// request id, its attempts, its latencies, its degradations. Replaying
	// another request's metadata would misattribute the trace and, worse, leak
	// one caller's request identifiers to another (14 §5 forbids errors and
	// telemetry from carrying cross-request signal). Egress owns stamping THIS
	// request's metadata.
	Response canonical.Response `json:"response"`

	// ModelVersion identifies the model that produced this answer. An entry
	// whose version no longer matches the target's current resolution is retired
	// on read (07 §8.2): a cached answer must remain a plausible CURRENT answer,
	// not merely a past one.
	ModelVersion string `json:"model_version,omitempty"`

	// ServedBy is the concrete backing that produced the answer. It is stored so
	// a replayed stream's `open` event can name the model that actually
	// generated the content (10-streaming §8.2) rather than claiming a provider
	// call that did not happen.
	ServedBy *canonical.ServedBy `json:"served_by,omitempty"`

	// CreatedAtUnixMS is the write time — the basis of the response block's
	// age_seconds (05 §6.4) and of max-staleness enforcement (07 §6.3).
	CreatedAtUnixMS int64 `json:"created_at_ms"`

	// AvoidedCost is what the original provider call cost, priced at write time.
	// On every subsequent hit this is the measured avoided_cost (07 §10.1,
	// 15-cost-tracking §6.1) — savings become a recorded quantity rather than an
	// assertion. It is a DECIMAL STRING inside canonical.Cost; money never
	// touches float64 anywhere in this package.
	AvoidedCost *canonical.Cost `json:"avoided_cost,omitempty"`
}

// Age returns how long ago the entry was written.
func (e *Entry) Age(now time.Time) time.Duration {
	return now.Sub(time.UnixMilli(e.CreatedAtUnixMS))
}

// LookupRequest is everything the cache needs to gate a request and read for it.
//
// It is passed BY VALUE, not by pointer, and deliberately so despite its size.
// Principal is a security boundary: the isolation scope is derived from it, and a
// pointer parameter would let a caller swap the principal between the gate's
// verdict and the key's derivation. A copy makes that class of bug unexpressible,
// and one struct copy per request is immaterial next to the SHA-256 over the
// prompt that follows it.
type LookupRequest struct {
	// Principal is the authenticated caller. The isolation scope is derived from
	// it and NEVER from the request body, which is caller-controlled and
	// therefore spoofable (05 §3, 14 §5).
	Principal auth.Principal

	// Request is the canonical request — the spine the key is computed over
	// (07 §4.1). Keying the canonical form rather than the raw provider-shaped
	// body is what makes an entry reusable across inbound dialects.
	Request *canonical.Request

	// ModelVersion is the identity of the model currently behind the request's
	// target, resolved from the config snapshot BEFORE routing runs. It is
	// checked against the entry's version on read (07 §8.2).
	//
	// It is a validity check rather than key material on purpose: the version is
	// a property of the ANSWER, not of the QUESTION. Folding it into the key
	// would make a model-version change look like a cold cache instead of an
	// observable invalidation, and it would make PurgeScope unable to reach the
	// entries a rollback needs to retire.
	ModelVersion string

	// RequiresFreshness marks a request whose correct answer depends on *now*
	// (07 §6.2). The canonical request cannot declare this today; the
	// integration sets it from policy.
	RequiresFreshness bool

	// NonPersistable marks content that 14 §7's data classification forbids
	// storing at all (07 §6.2, §11). Storable-ness is a property of the content,
	// not a caller preference, so a caller cannot clear it.
	NonPersistable bool

	// MaxStaleness refuses a hit older than this (07 §6.3). Zero means the
	// entry's TTL is the only staleness bound. Always honored — it makes the
	// cache MORE conservative, which §6.3 honors unconditionally.
	MaxStaleness time.Duration
}

// Result is the cache stage's outcome for one request.
//
// It never carries an error. Every failure is already folded into a miss.
type Result struct {
	// Outcome is the caller-visible block (05 §6.4). Its vocabulary is
	// hit | miss | bypass; "bypass" is what an ineligible request reports.
	Outcome canonical.CacheOutcome

	// Response is the answer to serve on a hit, and nil otherwise. Its Gateway
	// block is zero and its Usage.EstimatedCost is an explicit zero — the caller
	// spent nothing (10 §8.2). The token counts are the stored ones so the
	// caller's usage numbers look normal.
	Response *canonical.Response

	// Entry is the raw stored entry on a hit. Streaming replay needs it
	// (ServedBy, finish reason, usage); unary egress needs only Response.
	Entry *Entry

	// AvoidedCost is what this hit saved — the cost the request WOULD have
	// incurred (07 §10.1). Nil when the original entry carried no priced cost.
	AvoidedCost *canonical.Cost

	// Degradations records every fail-open event this lookup took (04 §9.1).
	//
	// A store outage is rung one of the ladder: fail open, silently,
	// automatically. But 04 §9's preamble is unambiguous that "every degradation
	// appends to ctx.degradations", and the ladder's own Rung.Silent comment
	// says silent means UNALARMED, not unrecorded — "reading silent as do-not-
	// record would make the cheapest rung the only invisible one." Counting it
	// in metrics and stopping there was exactly that mistake: the cache rung
	// could never appear on a request or on /health/ready.
	//
	// Returned rather than appended, because internal/gateway owns the
	// request-context seam and a cache that reached into it would create a
	// dependency in the direction that makes a cycle.
	Degradations []canonical.Degradation

	// Writeback is the token the post-response write path presents to Store. It
	// is nil whenever this request must not be written (deny, readonly, or an
	// ineligible request).
	//
	// The READ produces the WRITE token on purpose: a key derived twice is a key
	// that can differ once, and a write that lands under a different key than
	// the read looked up is a cache that never hits and never reports why.
	Writeback *Writeback
}

// Hit reports whether the lookup produced a servable cached response.
func (r Result) Hit() bool { return r.Outcome.Outcome == outcomeHit }

// Writeback carries the derived key and the gate's TTL from the read path to the
// write path (07 §8.1).
type Writeback struct {
	// Key is the exact key the read used.
	Key Key

	// TTL is the effective lifetime: the MINIMUM of the platform default, the
	// platform maximum, and the per-request cache.ttl_seconds directive
	// (07 §8.1). It only ever shortens.
	TTL time.Duration

	// ModelVersion is stamped onto the entry so a future read can retire it at
	// the version boundary (07 §8.2).
	ModelVersion string

	// Logical is the logical model label for the savings metric. It is carried
	// here rather than re-derived so the write path cannot mislabel it.
	Logical string

	// Team is the attribution label for the savings metric (13 §4.3).
	Team string
}

// Store is the exact tier's backing key/value store (07 §9.1, ADR-0005).
//
// Every method may fail, and every failure is a MISS at the layer above
// (04 §2.5). The interface is allowed to be unreliable precisely so the Cache
// above it can be reliable: there is no error path here that the Cache turns
// into a request failure.
//
// Implementations must be safe for concurrent use.
type Store interface {
	// Get returns the stored bytes. It returns ErrNotFound when no entry exists,
	// which the Cache treats identically to any other failure — a miss.
	Get(ctx context.Context, key string) ([]byte, error)

	// Set writes an entry with a TTL. A non-positive TTL is a defect at the
	// caller; implementations must refuse it rather than write an immortal
	// entry, because an entry with no staleness bound violates 07 §8.1.
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error

	// Delete removes specific entries — the single-entry granularity of
	// 07 §8.3.
	Delete(ctx context.Context, keys ...string) error

	// DeletePrefix removes every entry under a key prefix — the scope and
	// semantics-version granularities of 07 §8.3.
	//
	// It is a CONTROL-PLANE operation, never a request-path one: on a large
	// keyspace it is an iterative scan, which is far too expensive for the
	// latency budget of 07 §9.4.
	DeletePrefix(ctx context.Context, prefix string) error
}

// ErrNotFound reports that a key holds no entry. It is the ordinary miss, not a
// failure, and is separated from transport errors only so the degradation
// counter can distinguish "nothing cached" from "store is unhealthy" (04 §9.1).
var ErrNotFound = errors.New("cache: no entry for key")

// Cache is the exact-match tier.
//
// Construct it with New. A Cache with a nil Store is valid and always misses,
// which is the correct behavior for a deployment that has not provisioned a
// store: caching off is a cost outcome, never an availability one.
type Cache struct {
	store   Store
	policy  Policy
	metrics *Metrics

	// recorder marks the ladder's cache rung when the store fails open. Nil in
	// a test; required in the running gateway (see WithRecorder).
	recorder DegradeRecorder

	// lookupTimeout bounds the read so a slow store cannot spend the request's
	// latency budget (07 §9.4, 04 §2.5: "if it does not return in budget, the
	// request proceeds as a miss"). The lookup is on the critical path of EVERY
	// request including the ones that miss, so its cost must be negligible.
	lookupTimeout time.Duration

	// writeTimeout bounds the write-behind. It is larger than lookupTimeout
	// because the write is off the response path (04 §5.3) — nobody is waiting.
	writeTimeout time.Duration

	clock func() time.Time
}

// Option configures a Cache.
// DegradeRecorder is the ladder seam, declared HERE as an interface rather than
// imported as degrade.Recorder.
//
// The direction matters: internal/degrade's own tests exercise the cache, so a
// concrete import in this direction is an import cycle. Declaring the two
// methods this package actually calls also keeps the dependency honest — the
// cache needs to say "the store failed open" and "the store is back", and
// nothing else about the ladder.
//
// *degrade.Recorder satisfies it as written.
type DegradeRecorder interface {
	// CacheDegraded reports that the store failed open, and returns the record
	// to attach to the request. False means the rung was already taken and this
	// is not a new event.
	CacheDegraded(detail string) (canonical.Degradation, bool)

	// CacheRecovered reports that the store answered again.
	CacheRecovered()
}

// WithRecorder wires the degradation ladder, so a store outage marks process
// health as well as producing a per-request record.
//
// Optional, because a unit test wants the cache's behaviour without a health
// surface. In the running gateway it must be set: an outage nobody is paged for
// is an outage that lasts until a human notices the hit rate.
func WithRecorder(r DegradeRecorder) Option {
	return func(c *Cache) { c.recorder = r }
}

type Option func(*Cache)

// WithLookupTimeout bounds the read. See Cache.lookupTimeout.
func WithLookupTimeout(d time.Duration) Option {
	return func(c *Cache) { c.lookupTimeout = d }
}

// WithWriteTimeout bounds the write-behind.
func WithWriteTimeout(d time.Duration) Option {
	return func(c *Cache) { c.writeTimeout = d }
}

// WithMetrics attaches a metrics sink. A nil sink is valid; the Cache allocates
// its own so telemetry is never a nil-check on the request path.
func WithMetrics(m *Metrics) Option {
	return func(c *Cache) {
		if m != nil {
			c.metrics = m
		}
	}
}

// WithClock overrides the time source, for tests that need to age an entry
// without sleeping.
func WithClock(f func() time.Time) Option {
	return func(c *Cache) {
		if f != nil {
			c.clock = f
		}
	}
}

// Default lookup and write budgets.
//
// The lookup budget is deliberately tight: 07 §9.4 requires that adding the
// lookup to a MISS be negligible, and an exact read is one keyed GET —
// sub-millisecond typical. A store that cannot answer in 50ms is unhealthy, and
// waiting longer taxes every request to salvage a lookup that has already lost
// its economic argument.
const (
	DefaultLookupTimeout = 50 * time.Millisecond
	DefaultWriteTimeout  = 2 * time.Second
)

// New builds a Cache over a Store and a Policy.
func New(store Store, policy Policy, opts ...Option) *Cache {
	c := &Cache{
		store:         store,
		policy:        policy.withDefaults(),
		metrics:       NewMetrics(),
		lookupTimeout: DefaultLookupTimeout,
		writeTimeout:  DefaultWriteTimeout,
		clock:         time.Now,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// Metrics returns the cache's telemetry sink (07 §10.1).
func (c *Cache) Metrics() *Metrics { return c.metrics }

// Policy returns the active cache policy.
func (c *Cache) Policy() Policy { return c.policy }

// Caller-visible outcome vocabulary (05 §6.4). It is intentionally NARROWER
// than the metrics vocabulary in metrics.go: the caller needs to know whether
// their answer came from cache, while the operator needs to know why it did not.
const (
	outcomeHit    = "hit"
	outcomeMiss   = "miss"
	outcomeBypass = "bypass"

	typeExact = "exact"
)

// defaultCurrency is the currency a zeroed cost is rendered in when the original
// entry carried none. It matches 05 §6.3's example and 15 §4's pricing table unit.
const defaultCurrency = "USD"

// Lookup runs the cacheability gate and, if the request is eligible to read,
// performs the exact-tier read (07 §6.1).
//
// It NEVER returns an error. Every failure — an ineligible request, a derivation
// failure, an unreachable store, a timeout, a corrupt entry, a stale model
// version, an over-age entry — resolves to a miss or a bypass. Assert this: the
// cache can never fail a request (04 §2.5).
func (c *Cache) Lookup(ctx context.Context, in LookupRequest) Result {
	start := c.clock()

	decision := c.policy.Gate(GateInput{
		Request:           in.Request,
		RequiresFreshness: in.RequiresFreshness,
		NonPersistable:    in.NonPersistable,
	})

	logical := logicalLabel(in.Request)

	if !decision.Eligible() {
		// Ineligible is reported as `bypass` to the caller (05 §6.4) and as
		// `ineligible` to the operator (07 §10.1), with the gate's reason. The
		// reason names a property of the caller's OWN request and therefore
		// carries no cross-tenant signal (14 §5).
		c.metrics.RecordLookup(MetricIneligible, logical, decision.Reason, c.clock().Sub(start))
		return Result{Outcome: canonical.CacheOutcome{Outcome: outcomeBypass}}
	}

	key, err := DeriveKey(ScopeOf(in.Principal), in.Request, c.policy.keyOptions())
	if err != nil {
		// A key we cannot derive is a request we cannot cache. Falling through
		// to a provider call is always correct.
		c.metrics.RecordLookup(MetricIneligible, logical, "key_derivation", c.clock().Sub(start))
		return Result{Outcome: canonical.CacheOutcome{Outcome: outcomeBypass}}
	}

	wb := &Writeback{
		Key:          key,
		TTL:          decision.TTL,
		ModelVersion: in.ModelVersion,
		Logical:      logical,
		Team:         in.Principal.Team,
	}
	if !decision.Write {
		// `readonly` reads but does not store (07 §6.3).
		wb = nil
	}

	miss := func(reason string) Result {
		c.metrics.RecordLookup(MetricMiss, logical, reason, c.clock().Sub(start))
		return Result{
			Outcome:   canonical.CacheOutcome{Outcome: outcomeMiss},
			Writeback: wb,
		}
	}

	if !decision.Read {
		// `refresh` skips the read and writes the fresh result (07 §6.3). It is
		// a miss, not a bypass: a provider call happens and its result is
		// captured.
		return miss("directive_refresh")
	}
	if c.store == nil {
		return miss("no_store")
	}

	// Bound the read. A store that is slow is indistinguishable from a store
	// that is down, and both must cost the request no more than the budget.
	readCtx, cancel := context.WithTimeout(ctx, c.lookupTimeout)
	defer cancel()

	raw, err := c.store.Get(readCtx, key.Full)
	switch {
	case errors.Is(err, ErrNotFound):
		return miss("not_found")
	case err != nil:
		// The store is unreachable, slow, or erroring. This is rung one of the
		// degradation ladder — fail open, silently, automatically (04 §9.1) —
		// but it is counted, so "silent" means "does not fail the request", not
		// "invisible to the operator".
		c.metrics.RecordStoreError(OpGet)
		return c.degraded(miss("store_error"), err)
	}

	var entry Entry
	if err := json.Unmarshal(raw, &entry); err != nil {
		// A corrupt entry is a miss. Deserializing partially and serving what
		// parsed would be the worst available outcome.
		c.metrics.RecordCorruptEntry()
		return miss("corrupt_entry")
	}
	if entry.SchemaVersion != entrySchemaVersion {
		c.metrics.RecordCorruptEntry()
		return miss("schema_mismatch")
	}

	// Model-version invalidation (07 §8.2). An entry produced under version X is
	// not served once the target resolves to version Y — the cache never claims
	// an answer from an old model is a current answer. An empty requested
	// version means the integration has no version signal, and in that case the
	// check is skipped rather than guessed: guessing would either retire every
	// entry (no cache) or accept every entry (the check does nothing), and the
	// honest behavior is to let TTL bound staleness until the signal exists.
	if in.ModelVersion != "" && entry.ModelVersion != in.ModelVersion {
		c.metrics.RecordVersionInvalidation()
		return miss("model_version")
	}

	now := c.clock()
	age := entry.Age(now)
	if age < 0 {
		// A future-dated entry means clock skew between writers. Treating it as
		// fresh would let a skewed writer defeat max-staleness entirely.
		return miss("clock_skew")
	}
	if in.MaxStaleness > 0 && age > in.MaxStaleness {
		return miss("max_staleness")
	}

	// A hit. Build the caller-facing response from the stored one.
	resp := entry.Response
	resp.Gateway = canonical.GatewayMeta{}
	resp.Usage.EstimatedCost = zeroCost(entry.AvoidedCost)

	ageSeconds := int(age.Seconds())
	exact := typeExact

	c.metrics.RecordLookup(MetricExactHit, logical, "", now.Sub(start))
	c.metrics.RecordSavings(in.Principal.Team, logical, entry.AvoidedCost)

	return Result{
		Outcome: canonical.CacheOutcome{
			Outcome:    outcomeHit,
			Type:       &exact,
			AgeSeconds: &ageSeconds,
		},
		Response:    &resp,
		Entry:       &entry,
		AvoidedCost: entry.AvoidedCost,
		// A hit is not re-written. Refreshing the TTL on read would let a
		// popular entry outlive its staleness bound indefinitely (07 §8.1: TTL
		// is a bound on how old an answer the cache will serve, and a bound that
		// renews itself is not a bound).
		Writeback: nil,
	}
}

// zeroCost renders the caller-visible cost of a cache hit.
//
// A hit spent nothing upstream (10 §8.2: "the caller's usage numbers look
// normal; the cost is zero"). Returning an explicit zero rather than dropping
// the field is more informative — it distinguishes "this cost nothing" from
// "cost is unknown" — and it preserves the currency so a caller summing costs
// across responses does not have to special-case the hit.
func zeroCost(original *canonical.Cost) *canonical.Cost {
	currency := defaultCurrency
	if original != nil && original.Currency != "" {
		currency = original.Currency
	}
	return &canonical.Cost{Currency: currency, Amount: "0", IsEstimate: true}
}

// Store writes a response back into the cache under a Writeback token.
//
// It NEVER returns an error, for the same reason Lookup does not: a failed write
// costs a future hit, and nothing else. Callers on the request path should
// prefer WriteBehind, which detaches the write from the response.
func (c *Cache) Store(ctx context.Context, wb *Writeback, resp *canonical.Response, servedBy *canonical.ServedBy) {
	if wb == nil || resp == nil || c.store == nil {
		return
	}
	if wb.TTL <= 0 {
		// An entry with no positive TTL has no staleness bound (07 §8.1). Not
		// writing is the only safe reading of a zero TTL.
		return
	}

	entry := Entry{
		SchemaVersion:   entrySchemaVersion,
		Response:        *resp,
		ModelVersion:    wb.ModelVersion,
		ServedBy:        servedBy,
		CreatedAtUnixMS: c.clock().UnixMilli(),
		AvoidedCost:     resp.Usage.EstimatedCost,
	}
	// Strip this request's gateway metadata before storing. See Entry.Response.
	entry.Response.Gateway = canonical.GatewayMeta{}
	// The response id is this request's correlation id (05 §6.1). Storing it
	// would replay one caller's request id to another.
	entry.Response.ID = ""

	raw, err := json.Marshal(entry)
	if err != nil {
		c.metrics.RecordStoreError(OpSet)
		return
	}
	if c.policy.MaxEntryBytes > 0 && len(raw) > c.policy.MaxEntryBytes {
		// Very large responses may be not-worth-caching (07 §9.1): they consume
		// the memory that would otherwise hold many hot entries, and the hot set
		// is what the store is sized for.
		c.metrics.RecordEntryTooLarge()
		return
	}

	writeCtx, cancel := context.WithTimeout(ctx, c.writeTimeout)
	defer cancel()

	if err := c.store.Set(writeCtx, wb.Key.Full, raw, wb.TTL); err != nil {
		c.metrics.RecordStoreError(OpSet)
		return
	}
	c.metrics.RecordWrite()
}

// WriteBehind performs Store off the request path (04 §5.3: "writes are
// write-behind from egress").
//
// The write runs on a context DETACHED from the request's, because the request
// context is cancelled the instant the response is written and a write-behind
// that inherited it would be cancelled before it ran — a cache that never
// populates and never says why. Cancellation-carrying values (request id,
// logger) are preserved via context.WithoutCancel so the write is still
// traceable.
//
// The returned channel closes once the write has settled. The request path
// ignores it; tests and shutdown paths wait on it.
func (c *Cache) WriteBehind(ctx context.Context, wb *Writeback, resp *canonical.Response, servedBy *canonical.ServedBy) <-chan struct{} {
	done := make(chan struct{})
	if wb == nil || resp == nil || c.store == nil {
		close(done)
		return done
	}

	// Copy the response so a concurrent egress mutation (stamping the gateway
	// block, for instance) cannot race the marshal on this goroutine.
	snapshot := *resp
	detached := context.WithoutCancel(ctx)

	go func() {
		defer close(done)
		c.Store(detached, wb, &snapshot, servedBy)
	}()
	return done
}

// PurgeKey removes one known-bad entry (07 §8.3, single-entry granularity).
//
// Unlike everything on the request path, purge returns its error: 07 §8.3
// requires purge to be "prompt and verifiable", and "the entry will expire
// eventually via TTL" is not an acceptable answer to a data-subject deletion.
// A silent failure here is a compliance violation, not a degradation.
func (c *Cache) PurgeKey(ctx context.Context, key Key) error {
	if c.store == nil {
		return errors.New("cache: no store configured; nothing to purge")
	}
	if err := c.store.Delete(ctx, key.Full); err != nil {
		return err
	}
	c.metrics.RecordPurge(1)
	return nil
}

// PurgeScope removes every entry belonging to one isolation scope (07 §8.3,
// scope granularity) — the mechanism behind "a system-prompt change should
// invalidate everything under it" and behind a tenant-level compliance purge.
func (c *Cache) PurgeScope(ctx context.Context, scope Scope) error {
	if c.store == nil {
		return errors.New("cache: no store configured; nothing to purge")
	}
	prefix := ScopePrefix(scope, c.policy.SemanticsVersion)
	if err := c.store.DeletePrefix(ctx, prefix); err != nil {
		return err
	}
	c.metrics.RecordPurge(1)
	return nil
}

// PurgeSemanticsVersion removes every entry written under a cache-semantics
// version (07 §8.3, global granularity).
//
// Note what this is FOR. The cheap global invalidation is to bump
// Policy.SemanticsVersion, which makes every prior key unreachable at once with
// no store work at all — that is the nuclear option 07 §8.3 describes. This
// method is the follow-up sweep that reclaims the memory afterwards, and it is
// the only way to make an old version's entries provably gone rather than merely
// unreachable, which is what a compliance deletion requires.
func (c *Cache) PurgeSemanticsVersion(ctx context.Context, version string) error {
	if c.store == nil {
		return errors.New("cache: no store configured; nothing to purge")
	}
	if version == "" {
		return errors.New("cache: refusing to purge an empty semantics version")
	}
	if err := c.store.DeletePrefix(ctx, KeyPrefix+":"+version+":"); err != nil {
		return err
	}
	c.metrics.RecordPurge(1)
	return nil
}

// logicalLabel is the low-cardinality model label for telemetry (13 §3.1).
//
// A capability selector has no logical id, so it collapses to one constant
// bucket rather than exploding cardinality with a rendering of the selector.
func logicalLabel(req *canonical.Request) string {
	if req == nil {
		return "unknown"
	}
	if req.Model.Logical != "" {
		return req.Model.Logical
	}
	return "capability-selector"
}

// degraded stamps a fail-open lookup with its ladder record.
//
// The detail is the error's CLASS rather than its text: this string reaches a
// health surface and a metric label, and an error string from a store client can
// carry an address, a key, or an unbounded message. A rung's detail is meant to
// be groupable.
func (c *Cache) degraded(res Result, err error) Result {
	if c.recorder == nil {
		return res
	}
	detail := "store unreachable"
	if errors.Is(err, context.DeadlineExceeded) {
		detail = "store exceeded the lookup budget"
	}
	if d, ok := c.recorder.CacheDegraded(detail); ok {
		res.Degradations = append(res.Degradations, d)
	}
	return res
}

// Recovered clears the cache rung after a successful store interaction.
//
// Called by the write path rather than the read path: a read that succeeds
// proves the store answered, but the read path is the hot path and a health
// update per request would be a shared-state write on it. The write-behind runs
// off the response path and proves the same thing.
func (c *Cache) Recovered() {
	if c.recorder != nil {
		c.recorder.CacheRecovered()
	}
}
