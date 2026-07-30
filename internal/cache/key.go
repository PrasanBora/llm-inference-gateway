package cache

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"math"
	"slices"
	"strconv"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// This file is the most correctness-critical code in the package. The exact tier
// is only as correct as its key (07-cache-design §4): the key DEFINES what "the
// same request" means, and omitting a correctness-affecting field is not a
// smaller cache — it is a cache that returns wrong answers.
//
// # What is IN the key, and why (07 §4.2)
//
//	tenant scope         team, product, environment, policy bundle ref (§4.4)
//	cache semantics ver  the global invalidation lever (§4.2, §8.3)
//	model target         logical id, or the full capability selector
//	provider binding     the caller's routing hints (prefer/exclude/latency/optimize)
//	messages             role, content (text or ordered typed parts), tool_call_id,
//	                     assistant tool_calls — in order, including the system
//	                     prompt, which silently changes answers (§4.2)
//	generation params    max_tokens, temperature, top_p, stop, frequency_penalty,
//	                     presence_penalty, seed (§4.3)
//	response_format      type and, canonicalized, its JSON schema
//	tools                type, name, description, canonicalized parameters, IN ORDER
//	tool_choice          mode or pinned tool name
//	modality inputs      part type, media type, source kind, url, and a digest of
//	                     inline bytes (§4.2 modality_inputs)
//	provider_options     the namespaced escape hatch — it can change generation
//	                     (e.g. logit_bias), so it is keyed, with its map ordered
//
// # What is OUT of the key, and the positive argument for each
//
// 07 §4.2's asymmetry governs these: over-keying costs only hit rate, so a field
// is excluded ONLY with an argument that it cannot change the answer.
//
//   - stream. It selects the DELIVERY SHAPE, not the content. A cached unary
//     answer is replayed as a stream and vice versa (07 §7.2, 10 §8.2), so
//     folding the two together is not merely safe, it is the point: it roughly
//     doubles the reachable hit rate on workloads that mix both.
//   - cache (the directive itself). It controls cache BEHAVIOR, not generation.
//     Keying it would mean a caller who set cache.ttl_seconds could never hit
//     the entry they themselves wrote a moment earlier without the directive.
//   - metadata. 05 §5.1 defines it as free-form tags for cost attribution and
//     analytics that "refine, never replace, the principal" — it is not forwarded
//     in a way that shapes generation. It is also exactly 07 §4.2's named
//     over-keying hazard: callers put request ids and trace ids here, and keying
//     those drives the hit rate to zero. Deployments that DO bind meaning to a
//     metadata tag (a sub-tenant discriminator, say) promote the specific keys
//     into the key material via Policy.KeyedMetadataFields; the default is to
//     exclude, because sub-tenancy that matters belongs in the credential, where
//     it produces a distinct principal and therefore a distinct scope.
//   - user. 05 §5.1 defines it as an opaque end-user id for abuse tracing and
//     provider-side safety. It does not shape generation, and keying it would
//     partition the cache per end user — which eliminates precisely the
//     FAQ/support savings (07 §1) that justify the tier. Deployments where
//     provider-side personalization is in play set Policy.KeyIncludeUser.
//   - the API key id. Two credentials granting the same
//     (team, product, environment, policy) principal are the same isolation
//     scope by construction, and keying the credential would mean a routine key
//     rotation silently discards the whole warm cache.
//   - the resolved model VERSION. It is a property of the answer, not the
//     question, and it is not even known at read time (the read runs
//     pre-routing). It is enforced as a validity check on read instead
//     (07 §8.2, LookupRequest.ModelVersion).
//
// # What is deliberately NOT folded together
//
// 07 §4.1 permits folding some cosmetic differences and then immediately warns
// that "an over-eager normalizer is a semantic cache wearing an exact cache's
// costume, with none of the semantic tier's safeguards." Two foldings it names
// are declined here on that basis:
//
//   - Whitespace and Unicode NFC folding. The exact tier's entire safety
//     argument is that it asserts an IDENTITY (07 §3.1): the normalized request
//     is byte-for-byte the request already seen, so the cached answer is the
//     answer the provider would return now. Two strings differing by a trailing
//     space or by Unicode normalization form TOKENIZE DIFFERENTLY and can produce
//     genuinely different completions, so folding them re-introduces a
//     probabilistic claim into the tier whose whole value is that it makes none.
//     Declining costs hit rate; per §4.2's asymmetry, that is the cheap error.
//   - Sorting tool definitions. 07 §4.1 allows it only "if tool order provably
//     does not affect provider output — a claim that must be verified per
//     provider, not assumed." It is not verified, so tool order is keyed.

// KeyPrefix namespaces every exact-tier key in the shared store, so the cache
// cannot collide with the rate limiter's counters or the breaker's health keys,
// which share the store (ADR-0005).
const KeyPrefix = "llmgw:cache:exact"

// DefaultSemanticsVersion is the initial cache_semantics_version (07 §4.2).
//
// Bumping it makes every prior key unreachable at once — the nuclear option for
// a correctness regression in the caching logic itself (07 §8.3). Any change to
// the key derivation in this file MUST bump it, because an unbumped change
// silently reinterprets existing entries.
const DefaultSemanticsVersion = "1"

// scopeDigestHexLen is how much of the scope digest appears in the plaintext key.
//
// The AUTHORITATIVE isolation is inside the request digest, whose full-width
// preimage includes the scope (see DeriveKey). The plaintext prefix is
// defense-in-depth plus the handle scope-level purge needs, so 128 bits of it is
// ample — a collision there still could not produce a cross-tenant hit, because
// the request digests would differ.
const scopeDigestHexLen = 32

// Scope is the isolation boundary the key is scoped to (07 §4.4, 14 §5).
//
// It is in the key twice over: once because it affects CORRECTNESS — two tenants
// can send byte-identical prompts and require different answers, because the
// answer depends on a system prompt, tool set, corpus, or persona bound outside
// the visible prompt — and once because omitting it is a SECURITY BREACH, since a
// cached response can contain the other tenant's private data. 14 §5 calls a
// cross-tenant cache hit "the single worst bug this system can have."
//
// The scope is part of the key MATERIAL, not a filter applied after lookup. The
// distinction is the whole guarantee: a post-lookup filter can be forgotten in
// one code path, whereas a scope-in-key structurally cannot return another
// scope's entry, because that entry lives at a different key.
type Scope struct {
	// Tenant is the owning team — the isolation key from the resolved principal
	// (14 §5). It is never taken from the request body, which the caller
	// controls (05 §3).
	Tenant string

	// Product and Environment narrow the scope below the tenant. 07 §4.4 permits
	// narrower-than-tenant "where the security model demands it", and narrower is
	// always the safe direction: it can only cost hit rate. It also stops a
	// staging experiment from serving production answers, which is a correctness
	// win independent of confidentiality.
	Product     string
	Environment string

	// Policy is the principal's policy-bundle reference (08-routing-engine §4).
	// It is keyed because 07 §4.4's correctness argument is precisely that much
	// of what changes the answer — system prompt, tool set, persona — is bound by
	// policy OUTSIDE the visible prompt. Two principals under different bundles
	// are not asking the same question even when the bytes match.
	Policy string
}

// ScopeOf derives the isolation scope from a resolved principal.
//
// It reads ONLY the principal, never the request. The principal is derived from
// the credential and cannot be spoofed by the payload (05 §3), which is what
// makes the scope trustworthy enough to be a security boundary.
func ScopeOf(p auth.Principal) Scope {
	return Scope{
		Tenant:      p.Team,
		Product:     p.Product,
		Environment: p.Environment,
		Policy:      p.PolicyRef,
	}
}

// KeyOptions are the derivation knobs an operator controls.
type KeyOptions struct {
	// SemanticsVersion is the cache_semantics_version (07 §4.2).
	SemanticsVersion string

	// MetadataFields names request metadata keys promoted into the key material.
	// Empty is the default; see the exclusion argument above.
	MetadataFields []string

	// IncludeUser folds the request's `user` field into the key.
	IncludeUser bool
}

// Key is a derived exact-tier cache key.
type Key struct {
	// Full is the store key.
	Full string

	// Prefix is the key prefix shared by every entry in one isolation scope —
	// the handle scope-level purge uses (07 §8.3).
	Prefix string
}

// ErrNoRequest reports a derivation attempt with no canonical request. It cannot
// happen after the normalize stage, and is a typed error rather than a panic
// because the cache must degrade rather than fail (04 §2.5).
var ErrNoRequest = errors.New("cache: cannot derive a key with no canonical request")

// ScopePrefix returns the store-key prefix covering one isolation scope under one
// semantics version.
func ScopePrefix(scope Scope, semanticsVersion string) string {
	if semanticsVersion == "" {
		semanticsVersion = DefaultSemanticsVersion
	}
	d := newDigest()
	writeScope(d, scope)
	return KeyPrefix + ":" + semanticsVersion + ":" + d.hex()[:scopeDigestHexLen] + ":"
}

// DeriveKey computes the exact-tier key for a request under an isolation scope.
//
// Determinism is a hard requirement, not a nicety. Unsorted map iteration or
// unstable serialization produces a different key for the same logical request
// on every call — which manifests as a cache that silently never hits, or, with
// an ambiguous encoding, as a key collision between two different requests. Every
// map in this function is iterated in sorted order and every value is written
// length-prefixed; key_test.go asserts determinism in a loop precisely because a
// map-ordering bug is invisible in a single-run test.
func DeriveKey(scope Scope, req *canonical.Request, opts KeyOptions) (Key, error) {
	if req == nil {
		return Key{}, ErrNoRequest
	}
	version := opts.SemanticsVersion
	if version == "" {
		version = DefaultSemanticsVersion
	}

	// The scope digest is computed separately so it can also serve as the
	// plaintext prefix for scope purge — but note the scope is ALSO written into
	// the request digest below. It is not merely a prefix: if it were, a bug that
	// dropped the prefix would silently widen every lookup to every tenant.
	scopeDigest := newDigest()
	writeScope(scopeDigest, scope)

	d := newDigest()
	// The semantics version and the scope lead the preimage so that no
	// combination of later fields can reproduce another version's or another
	// scope's material.
	d.str("semantics_version", version)
	writeScope(d, scope)
	writeRequest(d, req, opts)

	prefix := KeyPrefix + ":" + version + ":" + scopeDigest.hex()[:scopeDigestHexLen] + ":"
	return Key{Full: prefix + d.hex(), Prefix: prefix}, nil
}

// writeScope writes the isolation boundary into a digest.
func writeScope(d *digest, s Scope) {
	d.str("scope.tenant", s.Tenant)
	d.str("scope.product", s.Product)
	d.str("scope.environment", s.Environment)
	d.str("scope.policy", s.Policy)
}

// writeRequest writes every correctness-affecting field of the canonical request.
//
// The field-by-field inventory and the argument for each exclusion are at the top
// of this file. Adding a field to canonical.Request without adding it here is a
// correctness defect: the new field changes the answer and the key does not
// notice, which is 07 §4.2's under-keying error — the dangerous one.
func writeRequest(d *digest, req *canonical.Request, opts KeyOptions) {
	// Target: the resolved model/capability intent, not "gpt-ish" (07 §4.2).
	d.str("model.logical", req.Model.Logical)
	if sel := req.Model.Select; sel != nil {
		d.present("model.select", true)
		caps := make([]string, 0, len(sel.Requires))
		for _, c := range sel.Requires {
			caps = append(caps, string(c))
		}
		// Required capabilities are a SET, not a sequence: two orderings select
		// the same models, so sorting them folds a cosmetic difference without
		// touching meaning. This is the one fold in this function, and it is safe
		// because the selector's semantics are set semantics by construction
		// (05 §5.1).
		slices.Sort(caps)
		d.strs("model.select.requires", caps)
		d.str("model.select.optimize", sel.Optimize)
		d.int("model.select.min_context", sel.MinContext)
	} else {
		d.present("model.select", false)
	}

	// Provider binding: routing hints steer WHICH model answers, so they change
	// the answer (07 §4.2 provider_binding). Prefer/Exclude are ordered lists in
	// the contract (05 §5.1) and their order expresses preference strength, so
	// they are keyed in order.
	if r := req.Routing; r != nil {
		d.present("routing", true)
		d.strs("routing.prefer", r.Prefer)
		d.strs("routing.exclude", r.Exclude)
		d.int("routing.max_latency_ms", r.MaxLatencyMS)
		d.str("routing.optimize", r.Optimize)
	} else {
		d.present("routing", false)
	}

	// Messages, in order. The system prompt is one of these (canonical models it
	// as a role) and is called out in 07 §4.2 because it silently changes
	// answers: leaving it out would let a "respond in French" request be served
	// an English cached answer.
	d.int("messages.count", len(req.Messages))
	for i, m := range req.Messages {
		d.int("message.index", i)
		d.str("message.role", string(m.Role))
		d.str("message.tool_call_id", m.ToolCallID)
		writeContent(d, m.Content)
		d.int("message.tool_calls.count", len(m.ToolCalls))
		for _, tc := range m.ToolCalls {
			// A prior assistant turn's tool calls are part of the conversation
			// state the model conditions on, so they are keyed like any other
			// message content.
			d.str("message.tool_call.id", tc.ID)
			d.str("message.tool_call.type", tc.Type)
			d.str("message.tool_call.name", tc.Function.Name)
			d.str("message.tool_call.arguments", tc.Function.Arguments)
		}
	}

	// Generation parameters (07 §4.3). Every pointer writes an explicit presence
	// byte: "unset" and "explicitly zero" MUST hash differently, because
	// temperature=0 is meaningful and is not the same request as temperature
	// absent, whose contract default is 1.0 (05 §5.1).
	d.optInt("max_tokens", req.MaxTokens)
	d.optFloat("temperature", req.Temperature)
	d.optFloat("top_p", req.TopP)
	// Stop sequences are order-significant to a decoder and are keyed in order.
	d.strs("stop", req.Stop)
	d.optFloat("frequency_penalty", req.FrequencyPenalty)
	d.optFloat("presence_penalty", req.PresencePenalty)
	// A seed is both a key field and a cacheability signal: it is the caller
	// asserting they want the same output for the same input (05 §5.1), which is
	// what makes a temperature>0 request cacheable at all (07 §4.3, gate.go).
	// Keying it is what stops seed 1 and seed 2 from sharing one entry.
	d.optInt64("seed", req.Seed)

	// Response format changes the output SHAPE, so a text answer must never be
	// served to a json_schema request (07 §4.2 response_format).
	if rf := req.ResponseFormat; rf != nil {
		d.present("response_format", true)
		d.str("response_format.type", rf.Type)
		d.field("response_format.schema", canonicalJSON(rf.Schema))
	} else {
		d.present("response_format", false)
	}

	// Tool definitions, in declaration order (see the no-sorting argument above).
	d.int("tools.count", len(req.Tools))
	for _, t := range req.Tools {
		d.str("tool.type", t.Type)
		d.str("tool.name", t.Function.Name)
		// The description is keyed because it is prompt material the model reads
		// to decide whether to call the tool — editing it changes behavior.
		d.str("tool.description", t.Function.Description)
		d.field("tool.parameters", canonicalJSON(t.Function.Parameters))
	}

	// tool_choice: forced/auto/none changes the output shape (07 §4.2).
	if tc := req.ToolChoice; tc != nil {
		d.present("tool_choice", true)
		d.str("tool_choice.mode", tc.Mode)
		d.str("tool_choice.name", tc.Name)
	} else {
		d.present("tool_choice", false)
	}

	// provider_options is the namespaced escape hatch (05 §5.1). It is applied
	// when the request lands on the named provider and can change generation
	// outright (logit_bias, for one), so it is keyed. The map is iterated in
	// sorted key order — a Go map range here would be a nondeterminism bug that
	// no single-run test would catch.
	writeStringKeyedJSON(d, "provider_options", req.ProviderOptions)

	// Promoted metadata fields, if an operator declared any (see the exclusion
	// argument above). The declared list is sorted so its own order in config
	// cannot change the key.
	if len(opts.MetadataFields) > 0 {
		fields := slices.Clone(opts.MetadataFields)
		slices.Sort(fields)
		d.int("metadata.keyed.count", len(fields))
		for _, k := range fields {
			d.str("metadata.key", k)
			// A missing tag writes a presence byte rather than an empty string,
			// so "tag absent" and "tag set to empty" stay distinct.
			v, ok := req.Metadata[k]
			d.present("metadata.value.present", ok)
			d.str("metadata.value", v)
		}
	} else {
		d.int("metadata.keyed.count", 0)
	}

	if opts.IncludeUser {
		d.present("user", true)
		d.str("user", req.User)
	} else {
		d.present("user", false)
	}
}

// writeContent writes a message body: plain text or an ordered list of typed
// parts (05 §5.4).
//
// The kind tag matters: Content{Text: "hi"} and a single text part carrying "hi"
// are different requests on the wire and are kept distinct, because whether the
// adapter emits a bare string or a parts array is a real difference in what the
// provider receives.
func writeContent(d *digest, c canonical.Content) {
	if c.IsText() {
		d.str("content.kind", "text")
		d.str("content.text", c.Text)
		return
	}
	d.str("content.kind", "parts")
	d.int("content.parts.count", len(c.Parts))
	for _, p := range c.Parts {
		d.str("part.type", string(p.Type))
		d.str("part.text", p.Text)
		if p.Source == nil {
			d.present("part.source", false)
			continue
		}
		d.present("part.source", true)
		d.str("part.source.kind", string(p.Source.Kind))
		d.str("part.source.media_type", p.Source.MediaType)
		// A URL source is keyed by its URL, which is the only identity available
		// pre-fetch. Note the honest limitation: the bytes behind a URL can
		// change while the URL does not, so an entry keyed on a URL source is
		// staleness-bounded ONLY by its TTL (07 §8.1). Deployments that reference
		// mutable media should shorten the TTL or classify such requests as
		// freshness-sensitive (07 §6.2).
		d.str("part.source.url", p.Source.URL)
		// Inline bytes are DIGESTED rather than written whole: 07 §4.2 keys
		// "hashes of images/audio/other non-text inputs", and streaming a
		// multi-megabyte base64 blob through the hash on every request would put
		// real CPU on the latency budget (07 §9.4) for no additional
		// discrimination.
		if p.Source.Data == "" {
			d.present("part.source.data", false)
			continue
		}
		d.present("part.source.data", true)
		sum := sha256.Sum256([]byte(p.Source.Data))
		d.field("part.source.data.sha256", sum[:])
	}
}

// writeStringKeyedJSON writes a string-keyed map of raw JSON in sorted key order.
func writeStringKeyedJSON(d *digest, tag string, m map[string]json.RawMessage) {
	d.int(tag+".count", len(m))
	if len(m) == 0 {
		return
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		d.str(tag+".key", k)
		d.field(tag+".value", canonicalJSON(m[k]))
	}
}

// canonicalJSON re-serializes a JSON value with object keys sorted, so two
// logically-identical tool schemas hash identically regardless of the key order
// the caller happened to send (07 §4.1, "stable serialization (canonical JSON) so
// that logically-identical objects hash identically regardless of field order").
//
// It reorders object keys and changes NOTHING else, which is what keeps it a safe
// fold rather than an over-eager one:
//
//   - Numbers pass through as their ORIGINAL literal text (json.Number). Parsing
//     to float64 and re-rendering would fold `1.0` and `1` together and could
//     lose precision on a large integer — folding two literals a provider may
//     treat differently is exactly the normalization 07 §4.1 forbids.
//   - Array order is preserved. Order is meaningful in JSON Schema (`required`,
//     `enum`, `prefixItems`).
//   - Invalid or empty JSON is returned verbatim. The tier's job is to
//     distinguish requests, and bytes we cannot parse are distinguished most
//     safely by keeping them byte-for-byte.
func canonicalJSON(raw []byte) []byte {
	if len(raw) == 0 {
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return raw
	}
	// encoding/json emits map keys in sorted order and json.Number literally, so
	// this single Marshal is the canonicalization.
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}

// digest accumulates key material into a SHA-256 over a self-delimiting,
// length-prefixed encoding.
//
// The framing is a correctness mechanism, not decoration. Plain concatenation is
// AMBIGUOUS, and an ambiguous encoding is a collision: under
// `tenant + ":" + product`, tenant "acme:prod" with an empty product and tenant
// "acme" with product "prod" produce identical key material — a cross-tenant hit
// (07 §4.4, 14 §5). So every value is written as
// len(tag) ‖ tag ‖ len(value) ‖ value, the tag is length-prefixed too so a value
// cannot forge the next tag's boundary, and every list writes its element count
// so a two-element list cannot encode like a one-element list containing a
// separator.
//
// SHA-256 is the "strong hash" of 07 §4.2: at 256 bits, a collision is
// cryptographically negligible, which is what lets 07 §3.1 dismiss collisions as
// the tier's only theoretical failure mode.
type digest struct{ h hash.Hash }

func newDigest() *digest { return &digest{h: sha256.New()} }

// field writes one tagged, length-prefixed value.
func (d *digest) field(tag string, b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(tag)))
	_, _ = d.h.Write(n[:])
	_, _ = d.h.Write([]byte(tag))
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	_, _ = d.h.Write(n[:])
	_, _ = d.h.Write(b)
}

func (d *digest) str(tag, s string) { d.field(tag, []byte(s)) }

// present writes an explicit presence byte. It is what keeps "unset" and
// "explicitly zero" from hashing identically (05 §5.1: temperature=0 is
// meaningful and must not be confused with absent).
func (d *digest) present(tag string, ok bool) {
	var b [1]byte
	if ok {
		b[0] = 1
	}
	d.field(tag, b[:])
}

// int and int64 write the value's canonical decimal text.
//
// Decimal text rather than a reinterpreted bit pattern: strconv.FormatInt has
// exactly one output per value, including for negatives, so the encoding is
// canonical without depending on a signed-to-unsigned cast whose intent a reader
// (or a security linter) has to take on faith.
func (d *digest) int(tag string, v int) {
	d.field(tag, strconv.AppendInt(nil, int64(v), 10))
}

func (d *digest) int64(tag string, v int64) {
	d.field(tag, strconv.AppendInt(nil, v, 10))
}

// float writes the IEEE-754 bit pattern rather than a formatted string.
//
// The bit pattern is exactly canonical: no precision loss, no locale, no
// "0.1 formats differently on another platform" class of bug. It also keeps
// distinct values distinct (0.0 and -0.0 hash differently), which is the safe
// direction — at worst it costs a hit.
func (d *digest) float(tag string, v float64) {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], math.Float64bits(v))
	d.field(tag, b[:])
}

func (d *digest) optInt(tag string, v *int) {
	d.present(tag+".present", v != nil)
	if v != nil {
		d.int(tag, *v)
	}
}

func (d *digest) optInt64(tag string, v *int64) {
	d.present(tag+".present", v != nil)
	if v != nil {
		d.int64(tag, *v)
	}
}

func (d *digest) optFloat(tag string, v *float64) {
	d.present(tag+".present", v != nil)
	if v != nil {
		d.float(tag, *v)
	}
}

// strs writes an ordered string list, count-prefixed.
func (d *digest) strs(tag string, ss []string) {
	d.int(tag+".count", len(ss))
	for _, s := range ss {
		d.str(tag+".item", s)
	}
}

func (d *digest) hex() string {
	return hex.EncodeToString(d.h.Sum(nil))
}
