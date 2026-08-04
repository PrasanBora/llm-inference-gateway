package chaos_test

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
)

// The fault injectors.
//
// Each one stands in for a real external dependency in a state it genuinely
// reaches in production, and the set deliberately covers BOTH failure shapes a
// distributed dependency has:
//
//   - REFUSING — the store answers immediately with an error. This is the easy
//     half, and it is the half a naive implementation already survives.
//   - HANGING — the store accepts the call and never answers. This is the half
//     that kills gateways, because "unreachable" and "slow" are indistinguishable
//     from the caller's side and only a bounded wait tells them apart (04 §2.5:
//     "if it does not return in budget, the request proceeds as a miss"). A
//     fail-open path that has no deadline is not fail-open, it is a request-path
//     hang wearing a fallback's name.
//
// Every injector is flippable at runtime rather than fixed at construction, so a
// test can assert both that the rung engages and that it CLEARS — a degradation
// that never recovers is an outage on a slower clock.

var errDependencyDown = errors.New("chaos: dependency unreachable")

// --- exact cache store -------------------------------------------------------

// brokenCacheStore refuses every operation, standing in for an unreachable Redis.
type brokenCacheStore struct{}

func (brokenCacheStore) Get(context.Context, string) ([]byte, error) { return nil, errDependencyDown }
func (brokenCacheStore) Set(context.Context, string, []byte, time.Duration) error {
	return errDependencyDown
}
func (brokenCacheStore) Delete(context.Context, ...string) error    { return errDependencyDown }
func (brokenCacheStore) DeletePrefix(context.Context, string) error { return errDependencyDown }

// hangingCacheStore accepts every call and never answers, standing in for the
// store that is up, reachable, and wedged — a full connection pool, a blocked
// event loop, a network partition that swallows rather than resets.
//
// It honors ctx, which is the point: the gateway's own lookup deadline must be
// what ends the call, and if it is not, this store makes the request hang until
// the request timeout and the test fails on elapsed time rather than mysteriously
// passing.
type hangingCacheStore struct{ gets atomic.Int64 }

func (s *hangingCacheStore) Get(ctx context.Context, _ string) ([]byte, error) {
	s.gets.Add(1)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (s *hangingCacheStore) Set(ctx context.Context, _ string, _ []byte, _ time.Duration) error {
	<-ctx.Done()
	return ctx.Err()
}

func (s *hangingCacheStore) Delete(ctx context.Context, _ ...string) error {
	<-ctx.Done()
	return ctx.Err()
}

func (s *hangingCacheStore) DeletePrefix(ctx context.Context, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

var (
	_ cache.Store = brokenCacheStore{}
	_ cache.Store = (*hangingCacheStore)(nil)
)

// --- semantic tier: embedder and index --------------------------------------

// failingEmbedder is the embedding service, down.
//
// It EMBEDS a working Embedder rather than reimplementing one, so Identity and
// Dimensions still answer truthfully. That matters: the threshold is calibrated
// against a named embedder and refuses to serve under a different one (07 §5.3),
// so an injector that lied about its identity would make the tier refuse for a
// configuration reason and the injected fault would never be reached.
type failingEmbedder struct {
	semantic.Embedder
	calls atomic.Int64
}

func (e *failingEmbedder) Embed(context.Context, string) ([]float32, error) {
	e.calls.Add(1)
	return nil, errDependencyDown
}

// failingIndex is the vector index, down — on BOTH the read and the write.
//
// Both halves fail on purpose. An index that only refused searches would leave
// the write-behind succeeding, and the test could not distinguish "the tier failed
// open on lookup" from "the tier never had anything indexed to find".
type failingIndex struct {
	searches atomic.Int64
	upserts  atomic.Int64
}

func (i *failingIndex) Search(context.Context, semantic.Partition, []float32, int, time.Time) ([]semantic.Candidate, error) {
	i.searches.Add(1)
	return nil, errDependencyDown
}

func (i *failingIndex) Upsert(context.Context, semantic.Partition, semantic.Record) error {
	i.upserts.Add(1)
	return errDependencyDown
}

func (i *failingIndex) DeleteScope(context.Context, string) error { return errDependencyDown }

var _ semantic.Index = (*failingIndex)(nil)

// --- limiter shared counter store --------------------------------------------

// flakeyLimiterStore wraps a real store and can be switched to "unavailable" at
// runtime.
//
// It returns limiter.ErrStoreUnavailable specifically, because that sentinel is
// what IsStoreOutage keys the ADR-0013 split on. Returning some other error would
// exercise the internal-error path instead — a request rejected with 500 rather
// than a posture taken — and the test would pass while proving nothing about the
// split.
//
// The wrapped store stays live throughout so a test can restore the dependency
// and assert the rung clears, which is the half of a degradation contract that
// silently rots: nothing fails when a gateway stays degraded forever.
type flakeyLimiterStore struct {
	inner limiter.Store
	down  atomic.Bool
}

func newFlakeyLimiterStore() *flakeyLimiterStore {
	return &flakeyLimiterStore{inner: limiter.NewMemoryStore()}
}

func (s *flakeyLimiterStore) kill()             { s.down.Store(true) }
func (s *flakeyLimiterStore) revive()           { s.down.Store(false) }
func (s *flakeyLimiterStore) unavailable() bool { return s.down.Load() }

func (s *flakeyLimiterStore) Admit(ctx context.Context, op limiter.AdmitOp) (limiter.AdmitResult, error) {
	if s.unavailable() {
		return limiter.AdmitResult{}, limiter.ErrStoreUnavailable
	}
	return s.inner.Admit(ctx, op)
}

func (s *flakeyLimiterStore) Accrue(ctx context.Context, op limiter.AccrueOp) (limiter.AccrueResult, error) {
	if s.unavailable() {
		return limiter.AccrueResult{}, limiter.ErrStoreUnavailable
	}
	return s.inner.Accrue(ctx, op)
}

func (s *flakeyLimiterStore) Settle(ctx context.Context, op limiter.SettleOp) (limiter.SettleResult, error) {
	if s.unavailable() {
		return limiter.SettleResult{}, limiter.ErrStoreUnavailable
	}
	return s.inner.Settle(ctx, op)
}

func (s *flakeyLimiterStore) Peek(ctx context.Context, now time.Time, specs []limiter.MeterSpec) ([]limiter.MeterState, error) {
	if s.unavailable() {
		return nil, limiter.ErrStoreUnavailable
	}
	return s.inner.Peek(ctx, now, specs)
}

func (s *flakeyLimiterStore) Sweep(ctx context.Context, now time.Time, max int) (int, error) {
	if s.unavailable() {
		return 0, limiter.ErrStoreUnavailable
	}
	return s.inner.Sweep(ctx, now, max)
}

func (s *flakeyLimiterStore) Close() error { return s.inner.Close() }

var _ limiter.Store = (*flakeyLimiterStore)(nil)
