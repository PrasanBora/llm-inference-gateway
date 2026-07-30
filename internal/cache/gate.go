package cache

import (
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// This file is the cacheability gate — the enforcement of the correctness
// doctrine (07-cache-design §6).
//
// The gate runs FIRST, before any key derivation or store access, because
// "the cheapest and safest way to avoid a wrong hit is to never look one up"
// (07 §6.1). It answers two independent questions — may this request be SERVED
// from cache, and may its result be STORED — because the four directive modes
// need all four combinations of those answers.
//
// The gate's asymmetry is load-bearing (07 §2 consequence 3, §6.3): a directive
// that makes caching SAFER is honored unconditionally; a directive that makes it
// RISKIER is honored only within the platform's bounds, because a caller cannot
// consent on behalf of the end user who would receive a wrong answer.

// Mode is the per-request cache directive vocabulary (05 §5.1, 07 §6.3).
//
// Note the naming difference from 07 §6.3's table, which is worth stating rather
// than papering over: the API contract (05 §5.1) and canonical.CacheControl use
// `refresh` for what 07 §6.3 calls `bypass` (skip the read, store the fresh
// result), and add `readonly` (serve from cache, never store) which 07 §6.3 does
// not enumerate. The API vocabulary is authoritative here because it is what
// callers actually send; the semantics are 07's.
type Mode string

// The four modes, plus the unset default.
const (
	// ModeDefault is an absent directive: platform policy decides.
	ModeDefault Mode = ""

	// ModeAllow reads and writes, AND is the explicit opt-in that permits
	// caching a non-deterministic request (07 §4.3, §6.3). It cannot override
	// the correctness floor's hard exclusions.
	ModeAllow Mode = "allow"

	// ModeDeny neither serves from cache nor stores — it forces a fresh
	// generation (05 §5.1). Always honored: making the cache more conservative
	// is always allowed (07 §6.3).
	ModeDeny Mode = "deny"

	// ModeReadOnly serves from cache but never stores. Always honored, for the
	// same reason: it can only shrink what the cache holds.
	ModeReadOnly Mode = "readonly"

	// ModeRefresh skips the read but stores the fresh result (05 §5.1) — 07
	// §6.3's `bypass`. It is how a caller who suspects an entry is wrong gets a
	// fresh answer AND repairs the entry in one call.
	ModeRefresh Mode = "refresh"
)

// Policy is the operator-side cache policy (07 §6.2, §8.1).
//
// Everything a caller can influence is a per-request directive; everything here
// is the platform's, which is what makes the §6.3 asymmetry enforceable — the
// caller can tighten within these bounds and cannot loosen past them.
//
// Its methods take a VALUE receiver despite the struct's size. A Policy is a
// configuration snapshot, and value semantics is the same discipline ADR-0014
// applies to the config snapshot generally: a stage reads policy and cannot
// mutate what other requests will read. A copy per request is immaterial against
// the hash of a prompt.
type Policy struct {
	// Enabled turns the exact tier off entirely. 07 §12.1 makes the exact tier
	// the easy on-by-default (it has no wrong-hit failure mode), but a kill
	// switch is required: 07 §8.3's global purge and any suspected regression in
	// the caching logic itself need a way to stop serving hits immediately.
	Enabled bool

	// DefaultTTL is the platform default entry lifetime (07 §8.1).
	DefaultTTL time.Duration

	// MaxTTL is the platform ceiling. The effective TTL is the MINIMUM of the
	// default, this ceiling, and the per-request directive — a caller can only
	// ever SHORTEN an entry's life (07 §8.1).
	MaxTTL time.Duration

	// ReadOnlyTools names tools an operator has EXPLICITLY classified as
	// side-effect-free.
	//
	// 07 §6.2 excludes side-effecting tool use outright — "a cached 'yes, charge
	// the card' is a financial incident" — and permits read-only tool use only
	// where it "must be classified explicitly, not assumed." canonical.Tool
	// carries no side-effect annotation, so there is nothing in the request to
	// classify from, and the conservative reading is that ANY declared tool is
	// potentially side-effecting until an operator says otherwise. This list is
	// how they say otherwise. It is deliberately operator-side: 07 §6.3 states
	// that `cache: allow` "cannot override the correctness floor's hard
	// exclusions (side effects, residency)", so a caller can never unlock this.
	ReadOnlyTools []string

	// MaxEntryBytes caps a stored entry (07 §9.1): a very large response may be
	// not-worth-caching, because it consumes the memory that would otherwise
	// hold many hot entries. Zero means no cap.
	MaxEntryBytes int

	// SemanticsVersion is the cache_semantics_version in the key (07 §4.2).
	SemanticsVersion string

	// KeyedMetadataFields promotes named request metadata tags into the key
	// material. See key.go's exclusion argument for metadata.
	KeyedMetadataFields []string

	// KeyIncludeUser folds the request's `user` field into the key. See key.go's
	// exclusion argument for user.
	KeyIncludeUser bool
}

// Platform defaults.
//
// The TTL default is an hour and the ceiling a day, which is the "stable FAQ
// answer can live for days, a current-status answer lives for seconds" range of
// 07 §8.1 with the conservative end as the default. Freshness-sensitive
// workloads shorten it per request or per policy; nothing can lengthen past the
// ceiling.
const (
	DefaultTTL = time.Hour
	MaxTTL     = 24 * time.Hour

	// DefaultMaxEntryBytes bounds one stored response. A megabyte holds a very
	// long completion; past that the entry is buying less hit rate per byte than
	// the entries it evicts (07 §9.1).
	DefaultMaxEntryBytes = 1 << 20
)

// DefaultPolicy returns the platform's default cache policy.
func DefaultPolicy() Policy {
	return Policy{
		Enabled:          true,
		DefaultTTL:       DefaultTTL,
		MaxTTL:           MaxTTL,
		MaxEntryBytes:    DefaultMaxEntryBytes,
		SemanticsVersion: DefaultSemanticsVersion,
	}
}

// withDefaults fills unset fields so a zero-valued Policy is safe rather than
// silently pathological (a zero TTL would write entries with no staleness bound).
func (p Policy) withDefaults() Policy {
	if p.DefaultTTL <= 0 {
		p.DefaultTTL = DefaultTTL
	}
	if p.MaxTTL <= 0 {
		p.MaxTTL = MaxTTL
	}
	if p.SemanticsVersion == "" {
		p.SemanticsVersion = DefaultSemanticsVersion
	}
	return p
}

func (p Policy) keyOptions() KeyOptions {
	return KeyOptions{
		SemanticsVersion: p.SemanticsVersion,
		MetadataFields:   p.KeyedMetadataFields,
		IncludeUser:      p.KeyIncludeUser,
	}
}

// GateInput is what the gate decides over.
//
// Two of its three fields are not on canonical.Request, and that is a reported
// gap rather than an oversight: 07 §6.2's floor excludes requests that require
// freshness and content that classification forbids persisting, and neither is
// expressible in the canonical schema today. They are explicit inputs so the
// integration must decide them, rather than implicit defaults that quietly
// classify every request as safe.
type GateInput struct {
	Request *canonical.Request

	// RequiresFreshness marks a request whose correct answer depends on *now*
	// (07 §6.2): current prices, live inventory, "latest" anything. "A cached
	// answer to 'what's the current status?' is stale by construction."
	RequiresFreshness bool

	// NonPersistable marks content 14 §7's classification forbids storing
	// (07 §6.2, §11). "The cache never expands the set of places sensitive data
	// lives beyond what the classification permits."
	NonPersistable bool
}

// Decision is the gate's verdict.
type Decision struct {
	// Read permits serving this request from cache.
	Read bool

	// Write permits storing this request's fresh result.
	Write bool

	// TTL is the effective entry lifetime, already reduced to the minimum of
	// every applicable bound (07 §8.1).
	TTL time.Duration

	// Reason names WHY an ineligible request was refused, for telemetry
	// (07 §10.1) and the degradation record (04 §9). It names a property of the
	// caller's own request and therefore carries no cross-tenant signal, which
	// 14 §5 requires of anything crossing back to a caller.
	Reason string
}

// Eligible reports whether the request may touch the cache at all.
func (d Decision) Eligible() bool { return d.Read || d.Write }

// Gate reasons. They are a closed, low-cardinality set so they can be a metric
// label (13 §3.2).
const (
	ReasonDisabled         = "disabled"
	ReasonNoRequest        = "no_request"
	ReasonNoMessages       = "no_messages"
	ReasonDirectiveDeny    = "directive_deny"
	ReasonNonDeterministic = "non_deterministic"
	ReasonSideEffecting    = "side_effecting_tools"
	ReasonNeedsFreshness   = "requires_freshness"
	ReasonNonPersistable   = "non_persistable"
)

// contractDefaultTemperature is the temperature a request gets when it does not
// set one (05 §5.1: default 1.0).
//
// This constant exists to make an easy and dangerous bug explicit. The tempting
// implementation reads a nil *float64 as zero and concludes "temperature 0,
// deterministic, cacheable" — which would cache SAMPLED generations for the
// overwhelming majority of requests, since most callers set no temperature at
// all. An absent temperature is not a request for determinism; it is no signal,
// and the effective decoding is sampling at 1.0.
const contractDefaultTemperature = 1.0

// Gate evaluates the cacheability gate for one request (07 §6.1, §6.2, §6.3).
//
// The order of the checks is the order of authority: the platform kill switch,
// then the floor's hard exclusions that no caller can override, then the
// caller's directive, then the determinism rule the directive CAN override.
func (p Policy) Gate(in GateInput) Decision {
	p = p.withDefaults()

	if !p.Enabled {
		return Decision{Reason: ReasonDisabled}
	}
	if in.Request == nil {
		return Decision{Reason: ReasonNoRequest}
	}
	if len(in.Request.Messages) == 0 {
		// Nothing to key over. Normalization rejects this anyway; refusing here
		// keeps the gate correct if it is ever called out of order.
		return Decision{Reason: ReasonNoMessages}
	}

	directive := directiveOf(in.Request.Cache)

	// --- The correctness floor (07 §6.2). Nothing below this line is
	// overridable by a caller, because these are the categories where a wrong or
	// stored answer is a harm the caller cannot consent to on the end user's
	// behalf (07 §2, consequence 3).

	if in.NonPersistable {
		// Not merely "do not serve" — do not STORE. Classification forbids the
		// content existing in the cache at all (07 §11).
		return Decision{Reason: ReasonNonPersistable}
	}
	if in.RequiresFreshness {
		// 07 §6.2 permits a short-TTL compromise for freshness-sensitive
		// requests, but a TTL short enough to bound staleness "within tolerance"
		// requires knowing the tolerance, and nothing declares it. Refusing is
		// the honest reading until the canonical request can express one.
		return Decision{Reason: ReasonNeedsFreshness}
	}
	if p.sideEffectingTools(in.Request) {
		return Decision{Reason: ReasonSideEffecting}
	}

	// --- The caller's directive (07 §6.3).

	switch directive {
	case ModeDeny:
		// Always honored, unconditionally. `deny` forces a fresh generation and
		// stores nothing (05 §5.1).
		return Decision{Reason: ReasonDirectiveDeny}

	case ModeReadOnly:
		// Serve from cache, never store. A caller who cannot let this
		// request/response pair persist but is happy to be served an existing
		// entry. Determinism is irrelevant to a read-only request: it is not
		// converting a future sampling call into a cached one, because it writes
		// nothing. But it IS being served a possibly-sampled prior output, so the
		// determinism rule still applies to the read — see below.
		if !p.permitsNonDeterministic(in.Request, directive) {
			return Decision{Reason: ReasonNonDeterministic}
		}
		return Decision{Read: true, TTL: p.effectiveTTL(in.Request.Cache)}

	case ModeRefresh:
		// Skip the read, store the fresh result (07 §6.3's `bypass`). The read
		// is skipped by explicit request, so no determinism question arises on
		// the read path — but writing a sampled generation would seed a future
		// hit that defeats a future caller's intent, so the determinism rule
		// still gates the write.
		if !p.permitsNonDeterministic(in.Request, directive) {
			return Decision{Reason: ReasonNonDeterministic}
		}
		return Decision{Write: true, TTL: p.effectiveTTL(in.Request.Cache)}

	case ModeAllow, ModeDefault:
		if !p.permitsNonDeterministic(in.Request, directive) {
			return Decision{Reason: ReasonNonDeterministic}
		}
		return Decision{Read: true, Write: true, TTL: p.effectiveTTL(in.Request.Cache)}

	default:
		// An unrecognized mode is not a request to guess. Treating an unknown
		// directive as the permissive default would let a typo ("nocache") turn
		// into caching, so it resolves as deny — "when classification is
		// uncertain, the request is treated as ineligible" (07 §6.2).
		return Decision{Reason: ReasonDirectiveDeny}
	}
}

// directiveOf normalizes the per-request cache control block.
func directiveOf(cc *canonical.CacheControl) Mode {
	if cc == nil {
		return ModeDefault
	}
	return Mode(cc.Mode)
}

// permitsNonDeterministic implements the non-determinism rule of 07 §4.3.
//
// # The conflict
//
// At temperature 0 — or with a seed, where the caller has asked the provider for
// determinism — generation is INTENDED to be deterministic, so the cached answer
// is the answer the provider would return. That is the exact tier's sweet spot.
//
// At temperature > 0 the caller asked for SAMPLING: variety, multiple distinct
// completions across calls. Caching the first sample and serving it forever
// "defeats the caller's stated intent" (07 §4.3) — they wanted N different
// outputs and got the same one N times. That is not a factually wrong answer but
// it is a wrong BEHAVIOR, and it is silent: the cache has converted a sampling
// call into a deterministic one and told nobody.
//
// # The resolution
//
// temperature > 0 is not exact-cacheable by DEFAULT, and becomes cacheable on an
// explicit `cache: allow` — a caller asserting "any reasonable answer is fine,
// I'd rather have it cheap and fast" (07 §6.3). Determinism is never assumed: it
// is either PROVABLE from the parameters (temperature 0) or ASSERTED, by a seed
// or by the directive.
//
// # Why a seed is enough on its own
//
// A seed is the caller asking the provider for reproducible output (05 §5.1,
// best-effort determinism). A caller who supplies one has already declared that
// the same input should produce the same output, which is the same assertion
// `cache: allow` makes — so serving them a cached answer honors their intent
// rather than defeating it. And because the seed is IN the key, seed 1 and seed 2
// never share an entry: changing the seed changes the request, which is exactly
// how a caller who wants a different sample gets one.
func (p Policy) permitsNonDeterministic(req *canonical.Request, directive Mode) bool {
	temperature := contractDefaultTemperature
	if req.Temperature != nil {
		temperature = *req.Temperature
	}

	// Provably deterministic from the parameters.
	if temperature == 0 {
		return true
	}
	// Asserted by the caller, either by asking the provider for reproducibility
	// or by opting in explicitly.
	if req.Seed != nil {
		return true
	}
	if directive == ModeAllow {
		return true
	}
	// No signal. The safe reading of temperature > 0 is "the caller wants a
	// fresh sample", so the cache misses (07 §4.3).
	return false
}

// sideEffectingTools reports whether the request puts the model in front of tools
// that could mutate state (07 §6.2).
//
// The conservative default is that a declared tool IS side-effecting: canonical
// carries no annotation to say otherwise, and 07 §6.2 requires read-only tool use
// to "be classified explicitly, not assumed." An operator classifies via
// Policy.ReadOnlyTools; a caller cannot, because §6.3 puts side effects among the
// hard exclusions `cache: allow` may not cross.
//
// The one exception is a positive argument, not a loophole: with
// `tool_choice: "none"` the model is forbidden to call a tool, so the output
// cannot BE a tool call and no side effect can be triggered by serving it. The
// tool definitions still shape the answer, and they are still in the key
// (key.go), so the cached answer remains the answer to the same question.
func (p Policy) sideEffectingTools(req *canonical.Request) bool {
	if len(req.Tools) == 0 {
		return false
	}
	if req.ToolChoice != nil && req.ToolChoice.Mode == "none" {
		return false
	}
	if len(p.ReadOnlyTools) == 0 {
		return true
	}
	allowed := make(map[string]struct{}, len(p.ReadOnlyTools))
	for _, n := range p.ReadOnlyTools {
		allowed[n] = struct{}{}
	}
	for _, t := range req.Tools {
		if _, ok := allowed[t.Function.Name]; !ok {
			// One unclassified tool taints the request. A partial classification
			// is not a partial risk: the model can call the unclassified one.
			return true
		}
	}
	return false
}

// effectiveTTL is the minimum of the platform default, the platform ceiling, and
// the per-request cache.ttl_seconds directive (07 §8.1).
//
// TTL "only ever shortens from the platform maximum": a caller cannot extend an
// entry's life past the platform's ceiling, because the ceiling is the platform's
// staleness promise (07 §8.4) and a caller cannot weaken a promise made to
// someone else.
func (p Policy) effectiveTTL(cc *canonical.CacheControl) time.Duration {
	ttl := p.DefaultTTL
	if ttl > p.MaxTTL {
		ttl = p.MaxTTL
	}
	if cc == nil || cc.TTLSeconds <= 0 {
		return ttl
	}
	requested := time.Duration(cc.TTLSeconds) * time.Second
	if requested < ttl {
		return requested
	}
	// A request for MORE than the effective ceiling is not an error and is not
	// honored — it is silently clamped, because rejecting the request over a
	// cache hint would let a cache directive fail a call the cache exists only to
	// accelerate (04 §2.5).
	return ttl
}
