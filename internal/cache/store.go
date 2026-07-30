package cache

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// This file holds the two Store implementations: a Redis-class shared store for
// production (ADR-0005, 07-cache-design §9.1) and an in-process store for tests
// and local development.
//
// Neither implementation is allowed to be clever about failure. Their job is to
// report what happened; the Cache above them turns every failure into a miss
// (04 §2.5). That division is deliberate — a store that retried internally would
// spend the latency budget of 07 §9.4 on a lookup whose economic case has already
// evaporated.

// RedisStore is the exact tier over a Redis-class key/value store.
//
// ADR-0005 chose this class for hot shared state: O(1) keyed lookups in
// sub-millisecond time, native TTL expiry, and mature eviction. 07 §9.1 adds the
// eviction posture — TTL expiry is primary, and an LRU/LFU policy handles memory
// pressure so hot entries survive and cold ones are reclaimed. That policy is a
// server-side configuration (`maxmemory-policy`), not something this client sets,
// and 07 §9.1's note that LFU is worth considering (cache value is heavily skewed
// toward a small set of popular prompts) is a deployment decision recorded in the
// Redis config, not here.
type RedisStore struct {
	client redis.UniversalClient

	// scanBatch bounds one SCAN iteration during a prefix purge. Purge is a
	// control-plane operation, but it still runs against a store that is serving
	// the request path, so it is deliberately iterative and batched rather than a
	// single blocking sweep.
	scanBatch int64
}

// NewRedisStore wraps a Redis client.
//
// It takes the client interface rather than a connection string so a test can
// supply a fake and so a deployment can choose standalone, sentinel, or cluster
// without this package knowing which. Construction performs NO I/O: a cache that
// refused to start because its store was down would have converted an
// accelerator's outage into an availability outage (04 §2.5).
func NewRedisStore(client redis.UniversalClient) *RedisStore {
	return &RedisStore{client: client, scanBatch: 512}
}

// Get implements Store.
func (s *RedisStore) Get(ctx context.Context, key string) ([]byte, error) {
	b, err := s.client.Get(ctx, key).Bytes()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			// An absent key is the ordinary miss, not a failure. Distinguishing
			// it lets the degradation counter separate "nothing cached" from
			// "store unhealthy" (04 §9.1) — both are misses, but only one is an
			// operational signal.
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("cache: redis get: %w", err)
	}
	return b, nil
}

// Set implements Store.
func (s *RedisStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl <= 0 {
		// Refusing rather than writing is the point: SET with no expiry produces
		// an entry with no staleness bound, which violates 07 §8.1's rule that
		// every entry carries a TTL.
		return errors.New("cache: refusing to store an entry with no TTL")
	}
	if err := s.client.Set(ctx, key, value, ttl).Err(); err != nil {
		return fmt.Errorf("cache: redis set: %w", err)
	}
	return nil
}

// Delete implements Store.
func (s *RedisStore) Delete(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	// UNLINK reclaims memory on a background thread, so a purge of large entries
	// does not stall the store that the request path is reading from.
	if err := s.client.Unlink(ctx, keys...).Err(); err != nil {
		return fmt.Errorf("cache: redis unlink: %w", err)
	}
	return nil
}

// DeletePrefix implements Store, purging a scope or a whole semantics version
// (07 §8.3).
//
// It uses SCAN rather than KEYS. KEYS is O(N) over the entire keyspace in a
// single blocking call, which on a store that is concurrently serving the request
// path is an availability incident caused by a cleanup operation — precisely the
// shape of failure the cache is supposed never to produce. SCAN is incremental
// and cursor-based, so the purge yields between batches.
//
// It returns an error on the first failed batch rather than continuing, because
// 07 §8.3 requires purge to be VERIFIABLE: a partial purge reported as success
// would let a compliance deletion be believed when it had not happened.
func (s *RedisStore) DeletePrefix(ctx context.Context, prefix string) error {
	if prefix == "" {
		return errors.New("cache: refusing to purge an empty prefix")
	}
	var cursor uint64
	for {
		keys, next, err := s.client.Scan(ctx, cursor, prefix+"*", s.scanBatch).Result()
		if err != nil {
			return fmt.Errorf("cache: redis scan: %w", err)
		}
		if len(keys) > 0 {
			if err := s.Delete(ctx, keys...); err != nil {
				return err
			}
		}
		cursor = next
		if cursor == 0 {
			return nil
		}
		// SCAN can return an empty batch with a non-zero cursor; the loop keeps
		// iterating on the cursor, never on the emptiness of a batch.
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("cache: purge cancelled mid-scan: %w", err)
		}
	}
}

// MemoryStore is an in-process Store for tests and local development.
//
// It is deliberately NOT production-suitable, for the same reason
// auth.StaticStore is not: it is per-instance, so on a fleet of N instances it
// yields at best a 1/N hit rate on the first request for a key and cannot be
// purged fleet-wide (07 §8.3 requires purge to be verifiable, which a
// per-instance store cannot be). ADR-0002 and ADR-0005 put this state in a shared
// service for exactly that reason. Its value here is that the whole package's
// tests run without a live Redis.
type MemoryStore struct {
	mu      sync.RWMutex
	entries map[string]memEntry

	// clock is injectable so a test can expire an entry without sleeping.
	clock func() time.Time
}

type memEntry struct {
	value     []byte
	expiresAt time.Time
}

// NewMemoryStore builds an empty in-process store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{entries: make(map[string]memEntry), clock: time.Now}
}

// SetClock overrides the store's time source, so a test can age entries past
// their TTL without sleeping.
func (m *MemoryStore) SetClock(f func() time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if f != nil {
		m.clock = f
	}
}

// Get implements Store.
func (m *MemoryStore) Get(_ context.Context, key string) ([]byte, error) {
	m.mu.RLock()
	e, ok := m.entries[key]
	now := m.clock()
	m.mu.RUnlock()

	if !ok {
		return nil, ErrNotFound
	}
	if now.After(e.expiresAt) {
		// Expiry is evaluated on read rather than by a sweeper. A lazily-expired
		// entry is indistinguishable from an absent one to every caller, and a
		// background sweeper would be machinery this store exists to avoid.
		m.mu.Lock()
		// Re-check under the write lock: a concurrent Set may have refreshed the
		// entry between the read unlock and here, and deleting a fresh entry
		// would be a lost write.
		if cur, still := m.entries[key]; still && !cur.expiresAt.After(e.expiresAt) {
			delete(m.entries, key)
		}
		m.mu.Unlock()
		return nil, ErrNotFound
	}
	// Copy out. Handing the caller the stored slice would let a caller's mutation
	// corrupt the entry for every future reader.
	return slices.Clone(e.value), nil
}

// Set implements Store.
func (m *MemoryStore) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	if ttl <= 0 {
		return errors.New("cache: refusing to store an entry with no TTL")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.entries[key] = memEntry{value: slices.Clone(value), expiresAt: m.clock().Add(ttl)}
	return nil
}

// Delete implements Store.
func (m *MemoryStore) Delete(_ context.Context, keys ...string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range keys {
		delete(m.entries, k)
	}
	return nil
}

// DeletePrefix implements Store.
func (m *MemoryStore) DeletePrefix(_ context.Context, prefix string) error {
	if prefix == "" {
		return errors.New("cache: refusing to purge an empty prefix")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, k := range slices.Collect(maps.Keys(m.entries)) {
		if strings.HasPrefix(k, prefix) {
			delete(m.entries, k)
		}
	}
	return nil
}

// Len reports how many entries the store holds, including any not yet reaped.
// Tests use it to assert that a write did or did not happen.
func (m *MemoryStore) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.entries)
}
