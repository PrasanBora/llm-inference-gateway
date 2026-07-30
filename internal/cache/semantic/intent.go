package semantic

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// This file implements 07-cache-design §5.2 — the two things it says are "easy to
// get wrong", and they are the whole safety argument of the semantic tier:
//
//  1. EMBED THE INTENT, NOT THE WHOLE PROMPT. A canonical request may carry a
//     large system prompt, tool schemas, and boilerplate that are identical
//     across many requests. Embedded, they dominate the vector and drown out the
//     part that actually varies — the user's question — so everything looks
//     similar and false positives spike. IntentText extracts only the
//     discriminating content.
//
//  2. HARD SCOPES ARE NOT NEGOTIABLE BY SIMILARITY. Every field whose mismatch is
//     a CORRECTNESS ERROR rather than a shade of meaning — tenant, model target,
//     system prompt identity, generation parameters, response format, tools — is
//     NOT embedded and softly matched. It is hashed into a Partition, and
//     similarity operates strictly WITHIN one partition. "You cannot be 95%
//     similar into another tenant's data or into a different model's cached
//     answers."
//
// Read together, the split is: the PARTITION carries everything the exact key
// (07 §4.2) carries EXCEPT the message content, and the EMBEDDING carries the
// message content and nothing else. That is not a coincidence — it is the design.
// Any field that belongs in the exact key and is neither embedded nor partitioned
// is a false-positive generator.

// Partition is the hard scope a similarity search runs inside (07 §5.2, §11,
// 14-security §5).
//
// Its fields are UNEXPORTED and it can only be produced by PartitionOf, which
// derives the tenant boundary from a resolved principal. That is deliberate: a
// hand-forged Partition would be a hand-forged isolation boundary, and the
// guarantee this type carries is precisely that you cannot search a partition you
// did not derive. 14 §5 calls a cross-tenant cache hit "the single worst bug this
// system can have", and the cheapest way to make a bug impossible is to make the
// state that would express it unconstructible.
type Partition struct {
	// id is the full partition identity — every hard scope folded into one
	// digest. It is the search filter and it is checked again against every
	// candidate the index returns (see Cache.Lookup's isolation assertion).
	id string

	// scopeID is the isolation-scope digest alone, WITHOUT the per-request hard
	// scopes. It is stored beside every point so a tenant-level purge (07 §8.3)
	// can reach every partition a tenant ever produced, which an id built from
	// per-request material cannot.
	scopeID string
}

// ID returns the full partition identity. An empty string is not a partition and
// every Index implementation must refuse it.
func (p Partition) ID() string { return p.id }

// ScopeID returns the isolation-scope digest — the purge handle of 07 §8.3.
func (p Partition) ScopeID() string { return p.scopeID }

// IsZero reports whether this is the unusable zero Partition.
func (p Partition) IsZero() bool { return p.id == "" || p.scopeID == "" }

// KeyPrefix namespaces the semantic tier's identifiers so they cannot be confused
// with the exact tier's keys in telemetry or in a shared store.
const KeyPrefix = "llmgw:cache:semantic"

// DefaultSemanticsVersion is the semantic tier's own invalidation lever.
//
// It is SEPARATE from cache.DefaultSemanticsVersion on purpose. The two tiers
// invalidate for different reasons: the exact tier's version retires entries when
// the KEY DERIVATION changes, while this one retires vectors when the intent
// extraction, the partition composition, or the threshold's meaning changes. A
// shared version would force a full semantic index rebuild every time an exact
// keying detail moved, and — far worse — would let a semantic-side change ship
// without retiring the vectors it reinterprets.
//
// Any change to IntentText or writePartition MUST bump this. An unbumped change
// silently compares new vectors against old ones under a threshold calibrated for
// neither.
const DefaultSemanticsVersion = "1"

// ErrNoIntent reports that a request carries no extractable discriminating
// content. It is a MISS, never an error at the request level.
var ErrNoIntent = errors.New("semantic: request carries no embeddable intent")

// ErrIntentTooLong reports intent text past the configured cap.
//
// The cap REFUSES rather than truncates, and that is a correctness decision, not
// an ergonomic one. Truncating two long, distinct prompts that share a prefix
// would produce IDENTICAL intent text and therefore identical vectors — the cache
// would manufacture a false positive out of its own size limit. A refused request
// costs a miss; a truncated one costs a wrong answer (07 §2).
var ErrIntentTooLong = errors.New("semantic: intent text exceeds the configured cap")

// ErrNonTextInput reports a request whose content includes non-text parts.
//
// This is one of the sharpest exclusions in the package and it is not in the
// design doc, so the argument is stated in full. The semantic key text is TEXT.
// An image, audio clip, or file part is not embedded by the text embedder, so two
// requests asking the same question about DIFFERENT images produce the same intent
// text and therefore the same vector — a guaranteed false positive, at similarity
// 1.0, on every such pair. 07 §5.2 says fields that must match exactly are hard
// scopes; the modality digest COULD be a hard scope, but partitioning on an image
// digest makes the semantic tier exactly as selective as the exact tier for those
// requests while costing an embedding call, so there is nothing to gain. Non-text
// requests are excluded outright.
var ErrNonTextInput = errors.New("semantic: non-text input is not semantically cacheable")

// ErrMultiTurn reports a conversation with more user turns than policy permits.
var ErrMultiTurn = errors.New("semantic: conversation has more user turns than policy permits")

// IntentText extracts the discriminating content the semantic tier embeds
// (07 §5.2, "the normalized user intent (typically the query/last-turn + relevant
// context), NOT the raw full prompt blindly").
//
// # What is included
//
// User-role turns only. Their text, normalized: whitespace runs collapsed, ends
// trimmed, lowercased-nothing (case is left alone because the verifier reads case
// to find proper nouns — see verify.go).
//
// # What is excluded, and why each exclusion is safe
//
//   - System messages. 07 §5.2 names "system prompt identity" as a HARD SCOPE, not
//     something to match softly. A system prompt is usually identical across a
//     tenant's traffic, so embedding it adds a large constant vector to every
//     request and compresses the angular distance between genuinely different
//     questions — the dilution failure §5.2 describes. Its identity is hashed into
//     the Partition instead, so a changed system prompt cannot be matched across.
//   - Assistant and tool turns. They are prior OUTPUT, not the question. Under
//     Policy.MaxUserTurns == 1 (the default) there are none to consider anyway.
//   - Everything non-content: model target, parameters, tools, response format.
//     All hard scopes (writePartition).
//
// # Why whitespace normalization is safe HERE and not in the exact key
//
// cache/key.go deliberately declines whitespace and Unicode folding, because the
// exact tier's entire safety argument is that it asserts an IDENTITY: fold two
// byte-different prompts together and you have "a semantic cache wearing an exact
// cache's costume" (07 §4.1). The semantic tier makes no identity claim — it is
// already a similarity judgment guarded by a threshold, a verifier, and a floor —
// so collapsing whitespace costs nothing it was relying on. The verifier compares
// the SAME normalized text, so normalization cannot hide a difference from it.
func IntentText(req *canonical.Request, maxUserTurns, maxRunes int) (string, error) {
	if req == nil {
		return "", ErrNoIntent
	}
	if maxUserTurns <= 0 {
		maxUserTurns = DefaultMaxUserTurns
	}
	if maxRunes <= 0 {
		maxRunes = DefaultMaxIntentRunes
	}

	var turns []string
	for _, m := range req.Messages {
		if m.Role != canonical.RoleUser {
			continue
		}
		text, err := textOf(m.Content)
		if err != nil {
			return "", err
		}
		text = normalizeIntent(text)
		if text == "" {
			// An empty user turn contributes nothing to discriminate on. Dropping
			// it rather than failing is safe: a request whose user turns are ALL
			// empty falls out below as ErrNoIntent.
			continue
		}
		turns = append(turns, text)
	}

	if len(turns) == 0 {
		return "", ErrNoIntent
	}
	if len(turns) > maxUserTurns {
		// Multi-turn conversations are excluded by default, and this is a
		// correctness-over-hit-rate choice worth naming.
		//
		// A follow-up turn's MEANING lives in the prior context ("and in Canada?"
		// is unanswerable alone). Embedding the concatenation makes the
		// discriminating fragment a small fraction of the embedded text, which is
		// §5.2's dilution failure with the volume turned up: two different
		// conversations that share a long history and differ only in the last
		// question sit almost on top of each other. The savings 07 §1 actually
		// names — FAQ/support, classification, extraction, RAG questions — are
		// single-turn shapes, so the default costs little of the value and removes
		// a whole false-positive class. Deployments that measure their multi-turn
		// traffic can raise the cap; the eval harness is how they earn the right.
		return "", ErrMultiTurn
	}

	joined := strings.Join(turns, "\n")
	if len([]rune(joined)) > maxRunes {
		return "", ErrIntentTooLong
	}
	return joined, nil
}

// textOf renders one message's content as plain text, refusing non-text parts.
func textOf(c canonical.Content) (string, error) {
	if c.IsText() {
		return c.Text, nil
	}
	var b strings.Builder
	for _, p := range c.Parts {
		if p.Type != canonical.PartText || p.Source != nil {
			// See ErrNonTextInput: an unembeddable part is invisible to the
			// vector, so two requests differing only in that part are
			// indistinguishable to the search.
			return "", ErrNonTextInput
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p.Text)
	}
	return b.String(), nil
}

// normalizeIntent collapses whitespace runs to single spaces and trims the ends.
// See IntentText for why this fold is safe in this tier and refused in the exact
// one.
func normalizeIntent(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			space = true
			continue
		}
		if space && b.Len() > 0 {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	return b.String()
}

// PartitionOf derives the hard scope a request's similarity search may run inside.
//
// It reads the isolation boundary ONLY from the resolved principal's scope, never
// from the request body, for the same reason cache.ScopeOf does: the body is
// caller-controlled and therefore spoofable (05 §3).
//
// It takes the EXACT tier's cache.Policy rather than a semantic-local copy of the
// same knobs. That is deliberate composition: Policy.KeyIncludeUser and
// Policy.KeyedMetadataFields promote normally-excluded fields into the exact key,
// and a deployment that promotes them there and not here would have tightened one
// tier while leaving the other wide — a semantic hit could cross the very boundary
// the exact key was configured to respect. One source of truth, honored by both.
func PartitionOf(
	scope cache.Scope,
	req *canonical.Request,
	exact cache.Policy,
	emb Embedder,
	semanticsVersion string,
) (Partition, error) {
	if req == nil {
		return Partition{}, cache.ErrNoRequest
	}
	if emb == nil {
		return Partition{}, errors.New("semantic: cannot derive a partition without an embedder identity")
	}
	if semanticsVersion == "" {
		semanticsVersion = DefaultSemanticsVersion
	}

	d := newDigest()
	d.str("semantics_version", semanticsVersion)
	writeScope(d, scope)
	// The embedding model is part of the partition, which is how 07 §5.5's rule
	// that "an embedding-model change is a full semantic-cache rebuild" is
	// enforced rather than merely documented: vectors from the old model land in a
	// different partition, so they are unreachable instead of being compared under
	// a geometry and a threshold that no longer describe them.
	d.str("embedding.model", emb.Identity())
	d.int("embedding.dimensions", emb.Dimensions())
	writePartition(d, req, exact)

	return Partition{
		id:      hex.EncodeToString(d.sum()),
		scopeID: ScopeIDOf(scope, semanticsVersion),
	}, nil
}

// ScopeIDOf derives the isolation-scope digest stored beside every point.
//
// PartitionOf and Cache.PurgeScope both call it, and they MUST: a purge computes the
// digest from a scope alone, while an index write computes it as part of deriving a
// partition, and if those two recipes drifted apart the purge would match nothing and
// report success — an unverifiable deletion, which is exactly what 07 §8.3 rejects.
// One function, two callers, no way to disagree.
func ScopeIDOf(scope cache.Scope, semanticsVersion string) string {
	if semanticsVersion == "" {
		semanticsVersion = DefaultSemanticsVersion
	}
	d := newDigest()
	d.str("semantics_version", semanticsVersion)
	writeScope(d, scope)
	return hex.EncodeToString(d.sum())[:scopeDigestHexLen]
}

// scopeDigestHexLen is how much of the scope digest identifies a scope for purge.
// 128 bits is ample: a collision here could not produce a cross-tenant hit,
// because the FULL partition digest — which is what the search filters on — would
// still differ. It would only cause a purge to sweep slightly more than asked,
// which is the safe direction.
const scopeDigestHexLen = 32

func writeScope(d *digest, s cache.Scope) {
	d.str("scope.tenant", s.Tenant)
	d.str("scope.product", s.Product)
	d.str("scope.environment", s.Environment)
	d.str("scope.policy", s.Policy)
}

// writePartition writes every hard scope of 07 §5.2 — that is, every field of the
// exact key (07 §4.2) EXCEPT the message content, which is what gets embedded.
//
// The inventory is deliberately a superset of "tenant and model target at
// minimum": §5.2 says "plus any field where a mismatch is a correctness error
// rather than a shade of meaning", and every field below qualifies. Getting this
// wrong is the quiet way to build a false-positive generator — a request at
// max_tokens=64 and the same request at max_tokens=4000 are 100% similar and have
// different correct answers, because one of them is truncated.
func writePartition(d *digest, req *canonical.Request, exact cache.Policy) {
	// Model target. A cached answer from a different model is a different answer.
	d.str("model.logical", req.Model.Logical)
	if sel := req.Model.Select; sel != nil {
		d.present("model.select", true)
		caps := make([]string, 0, len(sel.Requires))
		for _, c := range sel.Requires {
			caps = append(caps, string(c))
		}
		// Required capabilities are set-semantics in the contract (05 §5.1), so
		// sorting folds a cosmetic difference without touching meaning.
		slices.Sort(caps)
		d.strs("model.select.requires", caps)
		d.str("model.select.optimize", sel.Optimize)
		d.int("model.select.min_context", sel.MinContext)
	} else {
		d.present("model.select", false)
	}

	// Provider binding. Routing hints steer WHICH model answers.
	if r := req.Routing; r != nil {
		d.present("routing", true)
		d.strs("routing.prefer", r.Prefer)
		d.strs("routing.exclude", r.Exclude)
		d.int("routing.max_latency_ms", r.MaxLatencyMS)
		d.str("routing.optimize", r.Optimize)
	} else {
		d.present("routing", false)
	}

	// System-prompt identity (07 §5.2, named explicitly as a hard scope). The
	// system prompt "silently changes answers" (07 §4.2): a "respond in French"
	// instruction must not be matched against an English cached answer. Its
	// content is hashed, not embedded, so a tenant's constant preamble cannot
	// dilute the vector.
	//
	// Non-system, non-user turns are folded in here too — under the default
	// single-user-turn policy there are none, and if a deployment raises the turn
	// cap, prior assistant/tool content becomes conversation state the answer
	// depends on, which makes it a hard scope rather than something to match
	// softly.
	sys := newDigest()
	nonUser := 0
	for _, m := range req.Messages {
		if m.Role == canonical.RoleUser {
			continue
		}
		nonUser++
		sys.str("message.role", string(m.Role))
		sys.str("message.tool_call_id", m.ToolCallID)
		if m.Content.IsText() {
			sys.str("message.text", m.Content.Text)
		} else {
			sys.int("message.parts", len(m.Content.Parts))
			for _, p := range m.Content.Parts {
				sys.str("part.type", string(p.Type))
				sys.str("part.text", p.Text)
				if p.Source != nil {
					sys.str("part.source.kind", string(p.Source.Kind))
					sys.str("part.source.media_type", p.Source.MediaType)
					sys.str("part.source.url", p.Source.URL)
					sum := sha256.Sum256([]byte(p.Source.Data))
					sys.field("part.source.data.sha256", sum[:])
				}
			}
		}
		for _, tc := range m.ToolCalls {
			sys.str("tool_call.id", tc.ID)
			sys.str("tool_call.name", tc.Function.Name)
			sys.str("tool_call.arguments", tc.Function.Arguments)
		}
	}
	d.int("context.non_user_turns", nonUser)
	d.field("context.digest", sys.sum())

	// Generation parameters (07 §4.3). Every one of these changes the answer, and
	// max_tokens changes whether the answer is COMPLETE — a truncated cached
	// completion served to a request that allowed room for a full one is a wrong
	// answer that looks like a right one.
	d.optInt("max_tokens", req.MaxTokens)
	d.optFloat("temperature", req.Temperature)
	d.optFloat("top_p", req.TopP)
	d.strs("stop", req.Stop)
	d.optFloat("frequency_penalty", req.FrequencyPenalty)
	d.optFloat("presence_penalty", req.PresencePenalty)
	d.optInt64("seed", req.Seed)

	// Response format changes the output SHAPE.
	//
	// The schema bytes are hashed VERBATIM rather than canonicalized by key order.
	// cache/key.go canonicalizes because a differing key order there costs a hit
	// on an exact duplicate, which is the tier's whole job. Here, a differing key
	// order costs a partition split — a miss — and a miss is always safe (07 §2).
	// Not reaching into the exact tier for its canonicalizer keeps this package
	// from depending on an unexported implementation detail of a shipped one.
	if rf := req.ResponseFormat; rf != nil {
		d.present("response_format", true)
		d.str("response_format.type", rf.Type)
		d.field("response_format.schema", rf.Schema)
	} else {
		d.present("response_format", false)
	}

	// Tools and tool_choice. The default floor excludes tool-bearing requests from
	// this tier entirely (floor.go), so this is normally empty — but it is hashed
	// anyway, because Policy.AllowToolRequests exists and a partition that ignored
	// the tool set would let a deployment that flipped that knob match across two
	// different tool inventories.
	d.int("tools.count", len(req.Tools))
	for _, t := range req.Tools {
		d.str("tool.type", t.Type)
		d.str("tool.name", t.Function.Name)
		d.str("tool.description", t.Function.Description)
		d.field("tool.parameters", t.Function.Parameters)
	}
	if tc := req.ToolChoice; tc != nil {
		d.present("tool_choice", true)
		d.str("tool_choice.mode", tc.Mode)
		d.str("tool_choice.name", tc.Name)
	} else {
		d.present("tool_choice", false)
	}

	// provider_options can change generation outright (logit_bias, for one), so it
	// is a hard scope. Sorted keys: a Go map range here would be a nondeterminism
	// bug that no single-run test catches.
	keys := make([]string, 0, len(req.ProviderOptions))
	for k := range req.ProviderOptions {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	d.int("provider_options.count", len(keys))
	for _, k := range keys {
		d.str("provider_options.key", k)
		d.field("provider_options.value", req.ProviderOptions[k])
	}

	// The exact tier's key-promotion knobs, honored here so the two tiers cannot
	// disagree about what a distinct request is. See PartitionOf's doc comment.
	if len(exact.KeyedMetadataFields) > 0 {
		fields := slices.Clone(exact.KeyedMetadataFields)
		slices.Sort(fields)
		d.int("metadata.keyed.count", len(fields))
		for _, k := range fields {
			d.str("metadata.key", k)
			v, ok := req.Metadata[k]
			d.present("metadata.value.present", ok)
			d.str("metadata.value", v)
		}
	} else {
		d.int("metadata.keyed.count", 0)
	}
	d.present("user.keyed", exact.KeyIncludeUser)
	if exact.KeyIncludeUser {
		d.str("user", req.User)
	}
}

// PointID derives the index identifier for one request's vector.
//
// It is a UUID because that is one of the two identifier forms a Qdrant point may
// carry, and it is DERIVED rather than random so that re-indexing the same request
// in the same partition REPLACES the point instead of adding a duplicate. A
// duplicated point is not merely waste: two copies of the same neighbour at
// slightly different ages let the older one keep surfacing after the newer one was
// refreshed, which quietly widens the staleness bound 07 §8.1 promises.
func PointID(part Partition, intent string) string {
	d := newDigest()
	d.str("partition", part.ID())
	d.str("intent", intent)
	b := d.sum()

	// RFC 4122 version 4 / variant 10 bits, so the value is a well-formed UUID
	// that Qdrant accepts. The bits are set on a DIGEST, not on randomness, which
	// is what keeps the id deterministic.
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// digest accumulates partition material into a SHA-256 over a self-delimiting,
// length-prefixed encoding.
//
// It duplicates the framing discipline of cache/key.go's digest, which is
// unexported and therefore unreachable. The duplication is accepted because the
// alternative is worse in both directions: exporting the exact tier's digest would
// widen the API of a shipped, tested package for one caller's convenience, and
// concatenating fields without framing would be a COLLISION. Under
// `tenant + ":" + product`, tenant "acme:prod" with an empty product and tenant
// "acme" with product "prod" produce identical material — a cross-tenant hit
// (07 §4.4, 14 §5). So every value is written as
// len(tag) ‖ tag ‖ len(value) ‖ value, the tag is length-prefixed too so a value
// cannot forge the next tag's boundary, and every list writes its element count.
type digest struct{ h hash.Hash }

func newDigest() *digest { return &digest{h: sha256.New()} }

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

// present writes an explicit presence byte, so "unset" and "explicitly zero"
// cannot hash identically (05 §5.1: temperature=0 is meaningful and is not the
// same as absent, whose contract default is 1.0).
func (d *digest) present(tag string, ok bool) {
	var b [1]byte
	if ok {
		b[0] = 1
	}
	d.field(tag, b[:])
}

func (d *digest) int(tag string, v int) {
	d.field(tag, strconv.AppendInt(nil, int64(v), 10))
}

func (d *digest) int64(tag string, v int64) {
	d.field(tag, strconv.AppendInt(nil, v, 10))
}

// float writes the IEEE-754 bit pattern: exactly canonical, no precision loss, no
// platform-dependent formatting.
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

func (d *digest) strs(tag string, ss []string) {
	d.int(tag+".count", len(ss))
	for _, s := range ss {
		d.str(tag+".item", s)
	}
}

func (d *digest) sum() []byte { return d.h.Sum(nil) }
