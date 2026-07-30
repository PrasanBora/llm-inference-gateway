package cache

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

func TestMemoryStoreRoundTrip(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()

	if _, err := s.Get(ctx, "absent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get(absent) = %v, want ErrNotFound", err)
	}
	if err := s.Set(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	got, err := s.Get(ctx, "k")
	if err != nil || string(got) != "v" {
		t.Fatalf("Get = %q, %v", got, err)
	}

	// A returned slice must be a copy: handing out the stored bytes would let a
	// caller's mutation corrupt the entry for every future reader.
	got[0] = 'x'
	again, _ := s.Get(ctx, "k")
	if string(again) != "v" {
		t.Fatalf("stored value was mutated through the returned slice: %q", again)
	}

	if err := s.Delete(ctx, "k"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after Delete: %v", err)
	}
}

// TestMemoryStoreRefusesUnboundedEntries asserts 07 §8.1: every entry carries a
// TTL, so a non-positive TTL is refused rather than written as immortal.
func TestMemoryStoreRefusesUnboundedEntries(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	for _, ttl := range []time.Duration{0, -time.Second} {
		if err := s.Set(ctx, "k", []byte("v"), ttl); err == nil {
			t.Fatalf("Set with ttl=%v was accepted", ttl)
		}
	}
	if s.Len() != 0 {
		t.Fatal("a refused Set still wrote an entry")
	}
}

func TestMemoryStoreTTLExpiry(t *testing.T) {
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	s := NewMemoryStore()
	s.SetClock(func() time.Time { return now })

	if err := s.Set(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}

	now = now.Add(59 * time.Second)
	if _, err := s.Get(ctx, "k"); err != nil {
		t.Fatalf("entry expired early: %v", err)
	}

	now = now.Add(2 * time.Second)
	if _, err := s.Get(ctx, "k"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired entry still readable: %v", err)
	}
	// Lazy expiry must also reap, so the store does not grow without bound.
	if s.Len() != 0 {
		t.Fatalf("expired entry was not reaped: %d entries remain", s.Len())
	}
}

func TestMemoryStoreDeletePrefix(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	for _, k := range []string{"a:1", "a:2", "b:1"} {
		if err := s.Set(ctx, k, []byte("v"), time.Minute); err != nil {
			t.Fatalf("Set %s: %v", k, err)
		}
	}
	if err := s.DeletePrefix(ctx, "a:"); err != nil {
		t.Fatalf("DeletePrefix: %v", err)
	}
	if s.Len() != 1 {
		t.Fatalf("expected 1 surviving entry, got %d", s.Len())
	}
	if _, err := s.Get(ctx, "b:1"); err != nil {
		t.Fatalf("purge crossed its prefix: %v", err)
	}

	// An empty prefix would purge everything, which is never what a caller meant.
	if err := s.DeletePrefix(ctx, ""); err == nil {
		t.Fatal("an empty prefix purge was accepted")
	}
}

func TestMemoryStoreConcurrentAccess(t *testing.T) {
	ctx := context.Background()
	s := NewMemoryStore()
	const workers = 16

	done := make(chan struct{})
	for i := 0; i < workers; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			key := "k" + string(rune('a'+i%4))
			for j := 0; j < 200; j++ {
				_ = s.Set(ctx, key, []byte("v"), time.Minute)
				_, _ = s.Get(ctx, key)
				_ = s.Delete(ctx, key)
				_ = s.DeletePrefix(ctx, "k")
				_ = s.Len()
			}
		}(i)
	}
	for i := 0; i < workers; i++ {
		<-done
	}
}

// unreachableRedis builds a real go-redis client pointed at a port nothing is
// listening on.
//
// This is the strongest available form of the fail-open test: it exercises the
// PRODUCTION client and its real error paths, with no live Redis anywhere. The
// dial timeout is short and retries are disabled so the store fails fast rather
// than sitting on the test's clock.
func unreachableRedis() *RedisStore {
	return NewRedisStore(redis.NewClient(&redis.Options{
		// Port 1 is reserved and nothing listens there.
		Addr:                  "127.0.0.1:1",
		DialTimeout:           20 * time.Millisecond,
		ReadTimeout:           20 * time.Millisecond,
		WriteTimeout:          20 * time.Millisecond,
		MaxRetries:            -1,
		ContextTimeoutEnabled: true,
	}))
}

// TestRedisStoreConstructionPerformsNoIO asserts a Cache can be built while its
// store is down. A cache that refused to start because Redis was unreachable
// would have converted an accelerator's outage into an availability outage
// (04 §2.5).
func TestRedisStoreConstructionPerformsNoIO(t *testing.T) {
	store := unreachableRedis()
	if store == nil {
		t.Fatal("NewRedisStore returned nil")
	}
	c := New(store, DefaultPolicy())
	if c == nil {
		t.Fatal("New returned nil over an unreachable store")
	}
}

// TestRedisStoreSurfacesErrorsRatherThanHidingThem asserts the division of labor:
// the store reports failures and the Cache above it decides they are misses. A
// store that swallowed its own errors would make the degradation invisible
// (04 §9.1).
func TestRedisStoreSurfacesErrorsRatherThanHidingThem(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	store := unreachableRedis()

	if _, err := store.Get(ctx, "k"); err == nil {
		t.Fatal("Get against an unreachable store returned no error")
	} else if errors.Is(err, ErrNotFound) {
		t.Fatal("a transport failure was reported as a plain miss; the operator loses the signal")
	}

	if err := store.Set(ctx, "k", []byte("v"), time.Minute); err == nil {
		t.Fatal("Set against an unreachable store returned no error")
	}
	if err := store.Delete(ctx, "k"); err == nil {
		t.Fatal("Delete against an unreachable store returned no error")
	}
	if err := store.DeletePrefix(ctx, "p:"); err == nil {
		t.Fatal("DeletePrefix against an unreachable store returned no error")
	}
}

func TestRedisStoreRefusesUnboundedAndEmptyInputs(t *testing.T) {
	ctx := context.Background()
	store := unreachableRedis()

	// Refused before any I/O, so an unreachable store is irrelevant here.
	if err := store.Set(ctx, "k", []byte("v"), 0); err == nil {
		t.Fatal("Set with no TTL was accepted")
	} else if !strings.Contains(err.Error(), "TTL") {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := store.DeletePrefix(ctx, ""); err == nil {
		t.Fatal("an empty prefix purge was accepted")
	}
	if err := store.Delete(ctx); err != nil {
		t.Fatalf("Delete with no keys should be a no-op, got %v", err)
	}
}

// failingStore fails every operation. It stands in for a store that is up but
// erroring — a different failure mode from an unreachable one, and equally a miss.
type failingStore struct {
	err   error
	calls int
}

func (f *failingStore) Get(context.Context, string) ([]byte, error) {
	f.calls++
	return nil, f.err
}

func (f *failingStore) Set(context.Context, string, []byte, time.Duration) error {
	f.calls++
	return f.err
}

func (f *failingStore) Delete(context.Context, ...string) error {
	f.calls++
	return f.err
}

func (f *failingStore) DeletePrefix(context.Context, string) error {
	f.calls++
	return f.err
}

// hangingStore blocks until its context is cancelled. It stands in for a store
// that is slow rather than down — the case 04 §2.5 requires to proceed as a miss
// "if it does not return in budget".
type hangingStore struct{ started chan struct{} }

func newHangingStore() *hangingStore { return &hangingStore{started: make(chan struct{}, 8)} }

func (h *hangingStore) Get(ctx context.Context, _ string) ([]byte, error) {
	select {
	case h.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func (h *hangingStore) Set(ctx context.Context, _ string, _ []byte, _ time.Duration) error {
	<-ctx.Done()
	return ctx.Err()
}

func (h *hangingStore) Delete(ctx context.Context, _ ...string) error {
	<-ctx.Done()
	return ctx.Err()
}

func (h *hangingStore) DeletePrefix(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

// corruptStore returns bytes that are not a valid Entry.
type corruptStore struct{ payload []byte }

func (c *corruptStore) Get(context.Context, string) ([]byte, error) { return c.payload, nil }

func (c *corruptStore) Set(context.Context, string, []byte, time.Duration) error { return nil }

func (c *corruptStore) Delete(context.Context, ...string) error { return nil }

func (c *corruptStore) DeletePrefix(context.Context, string) error { return nil }
