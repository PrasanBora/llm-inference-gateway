package secrets

import (
	"context"
	"sync"
	"time"
)

// Test accounts. Two providers and two accounts within one provider, because
// 14 §6.3's containment claim is about both axes and a fixture with only one
// would let a cross-provider bug hide behind a cross-account pass.
var (
	acctOpenAIProd = Account{Provider: "openai", ID: "prod"}
	acctOpenAIEU   = Account{Provider: "openai", ID: "eu-residency"}
	acctAnthropic  = Account{Provider: "anthropic", ID: "prod"}
)

// fakeResp is one programmed answer from the fake custodian.
type fakeResp struct {
	value   string
	version string
	err     error

	// bindTo overrides the account the returned Credential is bound to, so the
	// cross-account leak Refresh guards against can actually be staged.
	bindTo *Account
}

// fakeStore is a programmable custodian. Every method is safe for concurrent
// use because Tick fetches Policy.Concurrency accounts at once and the race
// detector is the point of most of these tests.
type fakeStore struct {
	mu    sync.Mutex
	resp  map[Account]fakeResp
	calls map[Account]int

	// before runs inside Fetch, before the programmed answer is read. It is how
	// a test interleaves a rotation with concurrent readers.
	before func(Account)
}

func newFakeStore() *fakeStore {
	return &fakeStore{resp: map[Account]fakeResp{}, calls: map[Account]int{}}
}

func (f *fakeStore) Name() string { return "fake" }

func (f *fakeStore) Fetch(ctx context.Context, a Account) (Credential, error) {
	if f.before != nil {
		f.before(a)
	}
	f.mu.Lock()
	f.calls[a]++
	r, ok := f.resp[a]
	f.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return Credential{}, err
	}
	if !ok {
		return Credential{}, ErrNotFound
	}
	if r.err != nil {
		return Credential{}, r.err
	}
	bound := a
	if r.bindTo != nil {
		bound = *r.bindTo
	}
	return NewCredential(bound, r.value, r.version), nil
}

func (f *fakeStore) set(a Account, value, version string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resp[a] = fakeResp{value: value, version: version}
}

func (f *fakeStore) setResp(a Account, r fakeResp) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resp[a] = r
}

func (f *fakeStore) setErr(a Account, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resp[a] = fakeResp{err: err}
}

func (f *fakeStore) callCount(a Account) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[a]
}

// testClock is a manually advanced clock. Every horizon in this package is a
// duration, so testing them against the wall clock would mean either sleeping
// through a TTL or setting the TTL so short that the test measures scheduling
// noise instead of the property.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 8, 4, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// noJitter makes the refresh schedule exactly predictable. Production jitter is
// a load-spreading device with no correctness content, so removing it removes
// noise rather than coverage.
func noJitter(d time.Duration) time.Duration { return d }

// testPolicy is the shared fixture: horizons far enough apart that a test can
// sit unambiguously inside the stale band.
func testPolicy() Policy {
	return Policy{
		TTL:          time.Minute,
		MaxStaleness: 10 * time.Minute,
		Overlap:      2 * time.Minute,
		FetchTimeout: time.Second,
		TickInterval: 5 * time.Second,
		Jitter:       0,
		RetryBackoff: 2 * time.Second,
		MaxBackoff:   30 * time.Second,
		Concurrency:  4,
	}
}

// newTestCache wires a cache onto a manual clock with jitter disabled.
func newTestCache(store Store, p Policy, clk *testClock) (*Cache, error) {
	return New(store, p, WithClock(clk.Now), WithJitter(noJitter))
}
