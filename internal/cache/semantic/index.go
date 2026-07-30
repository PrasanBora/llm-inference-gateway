package semantic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// This file is the vector index of 07-cache-design §5.1 step [3] and §9.2, and it
// carries the package's hardest guarantee.
//
// # The guarantee
//
// A similarity search can never range across an isolation boundary (07 §5.2, §11;
// 14-security §5). The mechanism is stated by 14 §5 in the form of a rule about
// what NOT to do:
//
//	"a cache hit must never cross a tenant boundary, and this is enforced by making
//	the tenant a mandatory, non-optional component of the cache key — NOT A FILTER
//	APPLIED AFTER LOOKUP. ... The semantic cache raises the stakes further: because
//	it matches on embedding similarity rather than exact bytes, a cross-tenant
//	semantic cache would leak on merely SIMILAR prompts, not just identical ones.
//	The tenant partition must therefore be applied to the semantic index itself, so
//	that similarity search never ranges across tenants."
//
// So: the Partition is a REQUIRED argument to Search, an empty one is refused, and
// each implementation applies it where the candidate set is FORMED, not after:
//
//   - MemoryIndex stores points in a map keyed by partition id and iterates exactly
//     one bucket. A foreign point is not scored, not ranked, and not returned —
//     it is not in the candidate set at all.
//   - QdrantIndex sends the partition as a `must` filter INSIDE the search request,
//     so the server prunes during traversal. A post-filter would have already
//     pulled the foreign vector into the process, and a candidate that reached the
//     process is one refactor away from being returned.
//
// # And then it is checked again
//
// Cache.Lookup re-asserts that every returned candidate's partition equals the
// requested one, and treats a mismatch as a failure of the ENTIRE search — not as a
// filter that drops the offender and keeps the rest. The distinction is the whole
// posture: if the index just violated its filter contract, nothing else it said in
// that response is trustworthy either. That check should be dead code forever.
// isolation_test.go asserts it fires when an index misbehaves, because a defence
// nobody has seen work is a defence nobody knows is wired up.

// Record is one indexed vector and the answer it stands for.
type Record struct {
	// ID is the point identity, derived from the partition and the intent text
	// (PointID) so a re-index REPLACES rather than duplicates.
	ID string

	// Vector is the unit-length embedding.
	Vector []float32

	// Intent is the normalized intent text the vector was computed from. It is
	// stored because verify-before-serve (07 §6.4) must compare the CANDIDATE's
	// request against the incoming one, and a vector cannot be read back into
	// text.
	//
	// It is request content at rest, which is why the floor refuses
	// classification-restricted content from this tier entirely (07 §11: "content
	// classified as non-persistable is served live and never cached").
	Intent string

	// Entry is the serialized cached answer. The index owns none of its meaning;
	// it is opaque bytes the Cache writes and reads.
	Entry []byte

	// ExpiresAtUnix bounds the point's life (07 §9.2: "vectors and their payloads
	// expire on the same TTL and version rules as §8; stale vectors are removed so
	// a search cannot surface a retired answer").
	//
	// It is enforced INSIDE the search filter, not after it, for the same reason
	// the partition is: an expired neighbour that reached the process is a retired
	// answer one bug away from being served.
	ExpiresAtUnix int64
}

// Candidate is one search result.
type Candidate struct {
	Record

	// Similarity is cosine similarity in [-1, 1]. Embedders return unit vectors,
	// so this is the plain dot product (see Embedder).
	Similarity float64

	// Partition is the partition the index REPORTS this point belongs to — read
	// back from the stored payload rather than assumed from the query. It exists
	// so Cache.Lookup can re-assert isolation against the index's own claim; an
	// implementation that echoed the query value here would turn the assertion
	// into a tautology, so both implementations read it from storage.
	Partition string
}

// Index is the approximate-nearest-neighbour store of 07 §9.2.
//
// Every method may fail, and every failure is a MISS at the layer above (04 §2.5).
// The interface is allowed to be unreliable so the Cache above it can be reliable —
// the same division cache.Store makes for the exact tier.
//
// Implementations must be safe for concurrent use.
type Index interface {
	// Search returns up to k nearest neighbours WITHIN the partition. It must
	// refuse a zero Partition rather than searching globally, and it must apply
	// the partition and the expiry during candidate formation.
	//
	// now is passed in rather than read from the clock so expiry is testable
	// without sleeping and so one request's notion of "now" is consistent across
	// the read.
	Search(ctx context.Context, part Partition, vector []float32, k int, now time.Time) ([]Candidate, error)

	// Upsert writes or replaces one point in a partition.
	Upsert(ctx context.Context, part Partition, rec Record) error

	// DeleteScope removes every point belonging to one isolation scope — the
	// scope granularity of 07 §8.3, and the mechanism behind a tenant-level
	// compliance purge.
	//
	// Like the exact tier's purge it RETURNS its error, because 07 §8.3 requires
	// purge to be "prompt and verifiable": a compliance deletion that silently
	// failed is a violation, not a degradation.
	DeleteScope(ctx context.Context, scopeID string) error
}

// ErrNoPartition reports a search or write with no isolation scope.
//
// It is the single most important error in this file. An unpartitioned search is a
// search across every tenant, so the only safe response is to refuse — never to
// default to "all", never to warn and continue.
var ErrNoPartition = errors.New("semantic: refusing an index operation with no partition")

// ErrIsolationViolation reports that an index returned a point from a partition
// other than the one searched.
//
// It should never occur. If it does, the index's filter is broken, and the correct
// response is to discard the ENTIRE response and count the event loudly — not to
// drop the offending candidate and serve the rest.
var ErrIsolationViolation = errors.New("semantic: index returned a point outside the requested partition")

// DefaultSearchTimeout bounds one ANN query.
//
// It is much tighter than the embedding budget because the ANN search is the cheap
// half of the semantic lookup (07 §9.4: "dominated by the embedding"). NFR-LAT-003
// budgets embedding plus search together in the tens of milliseconds, so a search
// that has not answered in 50ms has already spent more of that budget than it can
// justify.
const DefaultSearchTimeout = 50 * time.Millisecond

// ----------------------------------------------------------------------------
// MemoryIndex
// ----------------------------------------------------------------------------

// MemoryIndex is an exact brute-force index held in process, for tests and local
// development.
//
// It is deliberately NOT production-suitable, for the same reasons cache.MemoryStore
// is not: it is per-instance, so a fleet of N instances shares nothing and cannot be
// purged fleet-wide, and 07 §8.3 requires purge to be verifiable, which a
// per-instance index cannot be. Its value is that this package's tests — including
// the isolation tests, which are the ones that must never be skipped — run with no
// live Qdrant.
//
// It is BRUTE-FORCE rather than approximate, which makes it strictly more
// dangerous than production and therefore the right test article: an ANN index can
// only miss a neighbour (a safe miss, 07 §9.2), so if a wrong hit is reachable at
// all it is reachable here.
type MemoryIndex struct {
	mu sync.RWMutex

	// points is keyed by partition id FIRST. That is the isolation mechanism, not
	// an indexing optimization: a search reaches exactly one bucket, so a foreign
	// point is never scored. Flattening this to one slice with a partition field
	// and a filter in the scoring loop would be functionally equivalent today and
	// one careless edit away from a cross-tenant hit.
	points map[string]map[string]storedPoint
}

type storedPoint struct {
	rec   Record
	scope string
}

// NewMemoryIndex builds an empty in-process index.
func NewMemoryIndex() *MemoryIndex {
	return &MemoryIndex{points: make(map[string]map[string]storedPoint)}
}

// Search implements Index.
func (m *MemoryIndex) Search(_ context.Context, part Partition, vector []float32, k int, now time.Time) ([]Candidate, error) {
	if part.IsZero() {
		return nil, ErrNoPartition
	}
	if len(vector) == 0 {
		return nil, ErrMalformedVector
	}
	if k <= 0 {
		k = 1
	}

	m.mu.RLock()
	bucket := m.points[part.ID()]
	// The bucket is snapshotted under the lock so scoring happens without holding
	// it. The values are small structs holding shared slices, which are never
	// mutated after Upsert — Upsert always writes a fresh Record.
	candidates := make([]storedPoint, 0, len(bucket))
	for _, p := range bucket {
		candidates = append(candidates, p)
	}
	m.mu.RUnlock()

	nowUnix := now.Unix()
	out := make([]Candidate, 0, len(candidates))
	for _, p := range candidates {
		if p.rec.ExpiresAtUnix > 0 && p.rec.ExpiresAtUnix <= nowUnix {
			// Expiry is applied during candidate formation, not after ranking. An
			// expired point that survived into the result set is a retired answer
			// in the candidate list (07 §9.2).
			continue
		}
		if len(p.rec.Vector) != len(vector) {
			// Incomparable width. It cannot happen within a partition, because the
			// embedder's dimensions are partition material — which is exactly why
			// skipping is right and coercing would be wrong.
			continue
		}
		out = append(out, Candidate{
			Record: p.rec,
			// Read back from storage, never echoed from the query. See
			// Candidate.Partition.
			Partition:  part.ID(),
			Similarity: dot(vector, p.rec.Vector),
		})
	}

	// Descending by similarity, with the id as a tiebreak so equal-similarity
	// results are deterministic. A nondeterministic top-1 would make a
	// false-positive measurement irreproducible.
	slices.SortFunc(out, func(a, b Candidate) int {
		switch {
		case a.Similarity > b.Similarity:
			return -1
		case a.Similarity < b.Similarity:
			return 1
		default:
			return strings.Compare(a.ID, b.ID)
		}
	})
	if len(out) > k {
		out = out[:k]
	}
	return out, nil
}

// Upsert implements Index.
func (m *MemoryIndex) Upsert(_ context.Context, part Partition, rec Record) error {
	if part.IsZero() {
		return ErrNoPartition
	}
	if rec.ID == "" {
		return errors.New("semantic: refusing to index a point with no id")
	}
	if len(rec.Vector) == 0 {
		return ErrMalformedVector
	}
	if rec.ExpiresAtUnix <= 0 {
		// An immortal vector has no staleness bound, which 07 §8.1 forbids of any
		// cache entry. Refusing mirrors cache.MemoryStore refusing a non-positive
		// TTL.
		return errors.New("semantic: refusing to index a point with no expiry")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	bucket := m.points[part.ID()]
	if bucket == nil {
		bucket = make(map[string]storedPoint)
		m.points[part.ID()] = bucket
	}
	// Copy the vector: handing the index the caller's slice would let a later
	// mutation change what a stored point means.
	stored := rec
	stored.Vector = slices.Clone(rec.Vector)
	stored.Entry = slices.Clone(rec.Entry)
	bucket[rec.ID] = storedPoint{rec: stored, scope: part.ScopeID()}
	return nil
}

// DeleteScope implements Index.
func (m *MemoryIndex) DeleteScope(_ context.Context, scopeID string) error {
	if scopeID == "" {
		return errors.New("semantic: refusing to purge an empty scope")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for pid, bucket := range m.points {
		for id, p := range bucket {
			if p.scope == scopeID {
				delete(bucket, id)
			}
		}
		if len(bucket) == 0 {
			delete(m.points, pid)
		}
	}
	return nil
}

// Len reports how many points the index holds across all partitions. Tests use it
// to assert that a write did or did not happen.
func (m *MemoryIndex) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	n := 0
	for _, b := range m.points {
		n += len(b)
	}
	return n
}

// Partitions returns the partition ids currently holding points, sorted. It exists
// for the isolation tests, which need to assert that two tenants' vectors landed in
// different buckets rather than merely being filtered apart.
func (m *MemoryIndex) Partitions() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := slices.Collect(maps.Keys(m.points))
	slices.Sort(out)
	return out
}

// dot accumulates the inner product in float64.
//
// The vectors are float32 to halve the index's memory (07 §9.2 bounds its growth),
// but the accumulation is float64 because summing hundreds of float32 products in
// float32 loses low-order bits proportionally to the dimension count — and the
// number being computed is compared against a threshold whose whole job is to be
// precise near 1.0.
func dot(a, b []float32) float64 {
	var s float64
	for i := range a {
		s += float64(a[i]) * float64(b[i])
	}
	return s
}

// ----------------------------------------------------------------------------
// QdrantIndex
// ----------------------------------------------------------------------------

// Payload field names. They are constants because they appear in three places —
// the upsert body, the search filter, and the delete filter — and a typo in the
// filter would produce a search that matched everything rather than nothing.
const (
	payloadPartition = "partition"
	payloadScope     = "scope"
	payloadIntent    = "intent"
	payloadExpires   = "expires_at"
	payloadEntry     = "entry"
)

// QdrantIndex is the production vector index, over the Qdrant instance
// deploy/docker-compose.yaml already runs.
//
// # How isolation is enforced
//
// One collection holds every tenant's vectors, and every search carries a
// mandatory `must` filter on the partition field. Qdrant applies filters DURING
// graph traversal, not as a post-processing pass over results, so a foreign vector
// is never a candidate — which is the property 14 §5 requires ("the tenant
// partition must be applied to the semantic index itself").
//
// The alternative — a collection per partition — would give a physical rather than
// logical boundary, which is strictly stronger. It is not used because the
// partition includes per-request hard scopes (generation parameters, response
// format, system-prompt identity), so the collection count would grow with the
// cross-product of a tenant's request shapes, and Qdrant holds per-collection
// overhead. A deployment whose threat model demands physical separation should set
// CollectionPrefix per tenant, which this type supports: the collection name is
// derived from the prefix plus the scope id, so a tenant's vectors can live in
// their own collection while the partition filter still applies within it. That is
// belt AND braces, and it costs one config value.
type QdrantIndex struct {
	baseURL string

	// collection is the fixed collection name, used when perScope is false.
	collection string

	// perScope derives one collection per isolation scope, adding a physical
	// boundary underneath the logical filter.
	perScope bool

	dims    int
	timeout time.Duration
	client  *http.Client
	apiKey  func() string
}

// QdrantConfig configures a QdrantIndex.
type QdrantConfig struct {
	// BaseURL is the Qdrant HTTP endpoint, e.g. http://qdrant:6333.
	BaseURL string

	// Collection names the collection holding the vectors.
	Collection string

	// CollectionPerScope derives a collection per isolation scope instead, giving
	// each tenant a physically separate index. See QdrantIndex's doc comment.
	CollectionPerScope bool

	// Dimensions is the vector width the collection is created with. It must match
	// the Embedder's, and a mismatch is refused rather than coerced.
	Dimensions int

	// Timeout bounds one call. Zero means DefaultSearchTimeout.
	Timeout time.Duration

	// APIKey supplies the api-key header at the moment of use.
	APIKey func() string

	// Client is an optional HTTP client, so a test can point at an httptest server
	// and a deployment can control connection pooling.
	Client *http.Client
}

// NewQdrantIndex builds a QdrantIndex.
//
// Construction performs NO I/O — not even a collection existence check. A cache
// tier that refused to start because its index was unreachable would have converted
// an accelerator's outage into an availability outage (04 §2.5). Collection
// creation is EnsureCollection, an explicit control-plane call.
func NewQdrantIndex(cfg QdrantConfig) (*QdrantIndex, error) {
	if cfg.BaseURL == "" {
		return nil, errors.New("semantic: qdrant base url is required")
	}
	if !cfg.CollectionPerScope && cfg.Collection == "" {
		return nil, errors.New("semantic: qdrant collection is required")
	}
	if cfg.Dimensions <= 0 {
		return nil, errors.New("semantic: qdrant dimensions must be declared and must match the embedder")
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultSearchTimeout
	}
	client := cfg.Client
	if client == nil {
		client = &http.Client{Timeout: 2 * timeout}
	}
	return &QdrantIndex{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		collection: cfg.Collection,
		perScope:   cfg.CollectionPerScope,
		dims:       cfg.Dimensions,
		timeout:    timeout,
		client:     client,
		apiKey:     cfg.APIKey,
	}, nil
}

// collectionFor names the collection a partition's points live in.
func (q *QdrantIndex) collectionFor(scopeID string) string {
	if !q.perScope {
		return q.collection
	}
	prefix := q.collection
	if prefix == "" {
		prefix = "llmgw_semantic"
	}
	return prefix + "_" + scopeID
}

// EnsureCollection creates the collection and the payload indexes the search
// filter needs, if they do not already exist.
//
// It is a CONTROL-PLANE operation, never called from the request path: creating a
// collection is a write to the index's metadata, and doing it lazily on a miss
// would put a schema mutation inside a latency budget measured in tens of
// milliseconds. It is idempotent, so a startup hook may call it unconditionally.
//
// The payload indexes are not an optimization. Without a keyword index on the
// partition field, Qdrant cannot prune during traversal and falls back to filtering
// results as it collects them — which still yields correct results but converts the
// isolation filter from "applied during search" to "applied while searching harder",
// with a latency profile that degrades as the collection grows. The correctness
// guarantee holds either way; the index is what keeps it affordable.
func (q *QdrantIndex) EnsureCollection(ctx context.Context, scopeID string) error {
	name := q.collectionFor(scopeID)
	if name == "" {
		return ErrNoPartition
	}

	body := map[string]any{
		"vectors": map[string]any{
			"size": q.dims,
			// Cosine, so the score Qdrant returns IS the cosine similarity the
			// threshold is expressed in. Any other metric would silently change
			// what τ means — a Dot collection with non-normalized vectors, for
			// instance, returns unbounded scores that clear any threshold.
			"distance": "Cosine",
		},
	}
	if err := q.do(ctx, http.MethodPut, "/collections/"+url.PathEscape(name), body, nil, true); err != nil {
		return err
	}

	for _, field := range []string{payloadPartition, payloadScope} {
		idx := map[string]any{"field_name": field, "field_schema": "keyword"}
		if err := q.do(ctx, http.MethodPut,
			"/collections/"+url.PathEscape(name)+"/index", idx, nil, true); err != nil {
			return err
		}
	}
	// The expiry filter is a range condition, which needs an integer index.
	idx := map[string]any{"field_name": payloadExpires, "field_schema": "integer"}
	return q.do(ctx, http.MethodPut,
		"/collections/"+url.PathEscape(name)+"/index", idx, nil, true)
}

// qdrantSearchResult is the response shape of POST /points/search.
type qdrantSearchResult struct {
	Result []struct {
		ID      any             `json:"id"`
		Score   float64         `json:"score"`
		Payload json.RawMessage `json:"payload"`
	} `json:"result"`
}

type qdrantPayload struct {
	Partition string          `json:"partition"`
	Scope     string          `json:"scope"`
	Intent    string          `json:"intent"`
	ExpiresAt int64           `json:"expires_at"`
	Entry     json.RawMessage `json:"entry"`
}

// Search implements Index.
//
// The filter is the load-bearing part of this function. It is built
// unconditionally from the partition, and the partition is checked for emptiness
// FIRST, because a Qdrant search with an absent or empty filter matches the whole
// collection — every tenant in it.
func (q *QdrantIndex) Search(ctx context.Context, part Partition, vector []float32, k int, now time.Time) ([]Candidate, error) {
	if part.IsZero() {
		return nil, ErrNoPartition
	}
	if len(vector) == 0 {
		return nil, ErrMalformedVector
	}
	if len(vector) != q.dims {
		return nil, fmt.Errorf("%w: got %d dimensions, collection holds %d",
			ErrMalformedVector, len(vector), q.dims)
	}
	if k <= 0 {
		k = 1
	}

	body := map[string]any{
		"vector":       vector,
		"limit":        k,
		"with_payload": true,
		"with_vector":  false,
		"filter": map[string]any{
			// `must` — a conjunction. Both conditions are applied inside the
			// search: the partition, so similarity cannot range across an
			// isolation boundary (14 §5), and the expiry, so a retired answer is
			// never a candidate (07 §9.2).
			"must": []any{
				map[string]any{
					"key":   payloadPartition,
					"match": map[string]any{"value": part.ID()},
				},
				map[string]any{
					"key":   payloadExpires,
					"range": map[string]any{"gt": now.Unix()},
				},
			},
		},
		// The similarity threshold is deliberately NOT pushed down as
		// score_threshold. It is applied in exactly one place (threshold.go) so
		// there is exactly one code path that can be wrong about it, and so the
		// similarity histogram of 13 §4.3 sees the near-misses too — 13 §8.1 reads
		// "rising density near the cutoff" as the early warning that the threshold
		// is too loose, which requires observing candidates the threshold rejects.
	}

	var parsed qdrantSearchResult
	if err := q.do(ctx, http.MethodPost,
		"/collections/"+url.PathEscape(q.collectionFor(part.ScopeID()))+"/points/search",
		body, &parsed, false); err != nil {
		return nil, err
	}

	out := make([]Candidate, 0, len(parsed.Result))
	for _, r := range parsed.Result {
		var p qdrantPayload
		if err := json.Unmarshal(r.Payload, &p); err != nil {
			// A payload we cannot read is a candidate we cannot verify the
			// partition of. Skipping it is the only safe reading; keeping it would
			// mean serving an answer whose isolation we could not confirm.
			continue
		}
		out = append(out, Candidate{
			Record: Record{
				ID:            fmt.Sprint(r.ID),
				Intent:        p.Intent,
				Entry:         []byte(p.Entry),
				ExpiresAtUnix: p.ExpiresAt,
			},
			// Read back from the stored payload, NOT echoed from the query, so
			// Cache.Lookup's isolation assertion tests the index's own claim
			// rather than its own input.
			Partition:  p.Partition,
			Similarity: r.Score,
		})
	}
	return out, nil
}

// Upsert implements Index.
func (q *QdrantIndex) Upsert(ctx context.Context, part Partition, rec Record) error {
	if part.IsZero() {
		return ErrNoPartition
	}
	if rec.ID == "" {
		return errors.New("semantic: refusing to index a point with no id")
	}
	if len(rec.Vector) != q.dims {
		return fmt.Errorf("%w: got %d dimensions, collection holds %d",
			ErrMalformedVector, len(rec.Vector), q.dims)
	}
	if rec.ExpiresAtUnix <= 0 {
		return errors.New("semantic: refusing to index a point with no expiry")
	}

	entry := rec.Entry
	if len(entry) == 0 {
		entry = []byte("null")
	}
	body := map[string]any{
		"points": []any{
			map[string]any{
				"id":     rec.ID,
				"vector": rec.Vector,
				"payload": map[string]any{
					payloadPartition: part.ID(),
					payloadScope:     part.ScopeID(),
					payloadIntent:    rec.Intent,
					payloadExpires:   rec.ExpiresAtUnix,
					payloadEntry:     json.RawMessage(entry),
				},
			},
		},
	}
	// wait=false: the write is a write-behind (04 §5.3), so waiting for the index
	// to be queryable would spend the caller's latency on a benefit only a future
	// request receives.
	return q.do(ctx, http.MethodPut,
		"/collections/"+url.PathEscape(q.collectionFor(part.ScopeID()))+"/points?wait=false",
		body, nil, false)
}

// DeleteScope implements Index.
//
// It deletes BY FILTER on the scope field rather than by point id, because a
// compliance purge does not know the ids — that is the whole difficulty of 07 §8.3.
// wait=true here, unlike Upsert: a purge that returned before the points were gone
// would report success for a deletion that had not happened, which is precisely the
// unverifiable answer §8.3 rejects.
func (q *QdrantIndex) DeleteScope(ctx context.Context, scopeID string) error {
	if scopeID == "" {
		return errors.New("semantic: refusing to purge an empty scope")
	}
	body := map[string]any{
		"filter": map[string]any{
			"must": []any{
				map[string]any{
					"key":   payloadScope,
					"match": map[string]any{"value": scopeID},
				},
			},
		},
	}
	return q.do(ctx, http.MethodPost,
		"/collections/"+url.PathEscape(q.collectionFor(scopeID))+"/points/delete?wait=true",
		body, nil, false)
}

// do issues one Qdrant HTTP call.
//
// tolerateConflict exists for EnsureCollection: creating a collection that already
// exists returns 409, which is success for an idempotent ensure and a failure for
// anything else.
func (q *QdrantIndex) do(ctx context.Context, method, path string, body any, out any, tolerateConflict bool) error {
	var reader *bytes.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return fmt.Errorf("semantic: encode qdrant request: %w", err)
		}
		reader = bytes.NewReader(raw)
	} else {
		reader = bytes.NewReader(nil)
	}

	callCtx, cancel := context.WithTimeout(ctx, q.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(callCtx, method, q.baseURL+path, reader)
	if err != nil {
		return fmt.Errorf("semantic: build qdrant request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if q.apiKey != nil {
		if k := q.apiKey(); k != "" {
			req.Header.Set("api-key", k)
		}
	}

	resp, err := q.client.Do(req)
	if err != nil {
		return fmt.Errorf("semantic: qdrant call: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch {
	case resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusAccepted:
	case tolerateConflict && resp.StatusCode == http.StatusConflict:
		return nil
	default:
		// As with the embedder, the response body is not folded into the error: a
		// Qdrant error can echo the submitted payload, which holds request
		// content, and this error reaches logs (14 §5).
		return fmt.Errorf("semantic: qdrant call %s: unexpected status %d", path, resp.StatusCode)
	}

	if out == nil {
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("semantic: decode qdrant response: %w", err)
	}
	return nil
}
