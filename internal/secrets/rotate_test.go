package secrets

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestFailedRefreshNeverEvictsTheCachedCredential is the overlap guarantee's
// load-bearing half, and the easiest thing in this package to get wrong: the
// obvious-looking `e.cur = fetched` written before the error check turns every
// custodian blip into a fleet-wide 401 storm.
func TestFailedRefreshNeverEvictsTheCachedCredential(t *testing.T) {
	failures := []struct {
		name string
		err  error
	}{
		{name: "custodian unreachable", err: ErrUnavailable},
		{name: "custodian says the account does not exist", err: ErrNotFound},
		{name: "context deadline", err: context.DeadlineExceeded},
		{name: "an error the cache has no opinion about", err: errors.New("tls: handshake failure")},
	}

	for _, tc := range failures {
		t.Run(tc.name, func(t *testing.T) {
			clk := newTestClock()
			f := newFakeStore()
			f.set(acctOpenAIProd, "key-v1", "v1")
			c := mustWarmedCache(t, clk, f, acctOpenAIProd)

			f.setErr(acctOpenAIProd, tc.err)
			clk.advance(2 * time.Minute)
			if err := c.Refresh(t.Context(), acctOpenAIProd); err == nil {
				t.Fatal("Refresh reported success against a failing custodian")
			}

			if got := revealed(t, c, acctOpenAIProd); got != "key-v1" {
				t.Errorf("served %q after a failed refresh, want the last known good value", got)
			}
			if st := c.Stats().Unusable; st != 0 {
				t.Errorf("%d accounts unusable after a failed refresh, want 0", st)
			}
		})
	}
}

// TestNotFoundDoesNotEvictAnAlreadyCachedCredential is called out separately
// because it is the case where evicting looks defensible — the custodian says
// the secret is gone, so why keep it?
//
// The answer is the asymmetry. A vault that lost its data, an IAM policy applied
// with a typo, or a config change that renamed an account all present as
// not-found, and evicting on that signal turns any of them into an immediate
// provider outage. Meanwhile what a genuinely deleted secret costs us is a 401
// from the provider, because a key's authority is revoked AT THE PROVIDER
// (14 §6.4) and not by our cache forgetting it. The hard horizon still bounds
// the window; deliberate revocation still has its own path.
func TestNotFoundDoesNotEvictAnAlreadyCachedCredential(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	f.setErr(acctOpenAIProd, ErrNotFound)
	clk.advance(2 * time.Minute)
	c.Tick(t.Context())

	if got := revealed(t, c, acctOpenAIProd); got != "key-v1" {
		t.Errorf("served %q; a not-found from the custodian evicted a working credential", got)
	}
	if _, err := c.Get(acctOpenAIProd); err != nil {
		t.Errorf("Get = %v; the account failed closed on a signal that is usually a config typo", err)
	}
}

// TestRotationIsInvisibleToConcurrentReaders is the zero-downtime assertion.
// "Rotation must be routine and boring" (14 §6.2) has to mean that a reader on
// the request path never observes the swap: not as an error, not as an empty
// credential, not as a torn value. Run under -race, this also pins that the fetch
// happens outside the lock.
func TestRotationIsInvisibleToConcurrentReaders(t *testing.T) {
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v0", "v0")

	// A real clock here: this test is about interleaving, not about horizons, and
	// the horizons are set far enough out that they cannot fire during the run.
	p := testPolicy()
	p.TTL = time.Hour
	p.MaxStaleness = 2 * time.Hour
	c, err := New(f, p)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.Warm(t.Context(), acctOpenAIProd); err != nil {
		t.Fatalf("Warm: %v", err)
	}

	var (
		stop     atomic.Bool
		reads    atomic.Int64
		failures atomic.Int64
		empties  atomic.Int64
		seen     sync.Map // every distinct value a reader observed
		wg       sync.WaitGroup
	)

	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				cred, err := c.Get(acctOpenAIProd)
				if err != nil {
					failures.Add(1)
					continue
				}
				v, err := cred.Reveal(acctOpenAIProd)
				if err != nil || v == "" {
					empties.Add(1)
					continue
				}
				seen.Store(v, struct{}{})
				reads.Add(1)
			}
		}()
	}

	for i := 1; i <= 50; i++ {
		f.set(acctOpenAIProd, "key-v"+string(rune('0'+i%10))+"-"+strings.Repeat("x", i%3), "v")
		if err := c.Refresh(t.Context(), acctOpenAIProd); err != nil {
			t.Errorf("rotation %d failed: %v", i, err)
		}
	}
	stop.Store(true)
	wg.Wait()

	if n := failures.Load(); n != 0 {
		t.Errorf("%d reads failed during rotation; a rotation that refuses requests is an outage", n)
	}
	if n := empties.Load(); n != 0 {
		t.Errorf("%d reads observed an empty or mis-bound credential during rotation", n)
	}
	if reads.Load() == 0 {
		t.Fatal("no reads completed; the test asserted nothing")
	}
	distinct := 0
	seen.Range(func(_, _ any) bool { distinct++; return true })
	if distinct < 2 {
		t.Errorf("readers observed %d distinct values; the rotations never became visible", distinct)
	}
	if got := c.Stats().Rotations; got == 0 {
		t.Error("no rotations were counted")
	}
}

// TestSupersededCredentialStaysInspectableForTheOverlapWindow covers the memory
// that makes 14 §6.2's "retire the old key once no in-flight request depends on
// it" an answerable question rather than a guess.
func TestSupersededCredentialStaysInspectableForTheOverlapWindow(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	if _, ok := c.Overlap(acctOpenAIProd); ok {
		t.Fatal("an account that has never rotated reports an overlap")
	}

	f.set(acctOpenAIProd, "key-v2", "v2")
	clk.advance(time.Minute)
	c.Tick(t.Context())

	if got := revealed(t, c, acctOpenAIProd); got != "key-v2" {
		t.Fatalf("Get served %q after the rotation, want the new value", got)
	}
	prev, ok := c.Overlap(acctOpenAIProd)
	if !ok {
		t.Fatal("no overlap recorded; nothing in the system can say whether the old key is retirable")
	}
	if got, _ := prev.Reveal(acctOpenAIProd); got != "key-v1" {
		t.Errorf("overlap holds %q, want the superseded value", got)
	}
	if c.Stats().InOverlap != 1 {
		t.Error("the in-overlap gauge did not move")
	}

	// Past the window the old key is presumed retirable, and the cache stops
	// claiming otherwise.
	clk.advance(testPolicy().Overlap + time.Second)
	if _, ok := c.Overlap(acctOpenAIProd); ok {
		t.Error("the overlap window never closes; the old key would look un-retirable forever")
	}
	if c.Stats().InOverlap != 0 {
		t.Error("the in-overlap gauge never returns to zero")
	}
}

// TestRefreshWithAnUnchangedValueIsNotARotation keeps the rotation counter
// meaningful. It is the signal that 14 §6.2 actually happens in a deployment
// rather than being deferred forever, so counting every routine refresh as a
// rotation would make it say nothing.
func TestRefreshWithAnUnchangedValueIsNotARotation(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	for range 3 {
		clk.advance(time.Minute)
		c.Tick(t.Context())
	}

	st := c.Stats()
	if st.Rotations != 0 {
		t.Errorf("rotations = %d after refreshing an unchanged value, want 0", st.Rotations)
	}
	if st.Refreshes < 4 {
		t.Errorf("refreshes = %d, want the warm plus three ticks", st.Refreshes)
	}
	if _, ok := c.Overlap(acctOpenAIProd); ok {
		t.Error("an unchanged refresh recorded an overlap")
	}
}

// TestRotationResetsTheStalenessHorizons pins that a successful refresh actually
// buys life. Without it a stale credential could refresh successfully and remain
// stale, and the fail-closed rung would fire under a healthy custodian.
func TestRotationResetsTheStalenessHorizons(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	clk.advance(9 * time.Minute) // stale, one minute short of the hard horizon
	cred, err := c.Get(acctOpenAIProd)
	if err != nil || !cred.IsStale(clk.Now()) {
		t.Fatalf("precondition: err=%v stale=%v", err, cred.IsStale(clk.Now()))
	}

	f.set(acctOpenAIProd, "key-v2", "v2")
	c.Tick(t.Context())

	cred, err = c.Get(acctOpenAIProd)
	if err != nil {
		t.Fatalf("Get after a successful refresh: %v", err)
	}
	if cred.IsStale(clk.Now()) {
		t.Error("the credential is still stale after a successful refresh")
	}

	clk.advance(9 * time.Minute)
	if _, err := c.Get(acctOpenAIProd); err != nil {
		t.Errorf("Get = %v; the hard horizon was not extended by the refresh", err)
	}
}

// TestBackoffThrottlesRepeatedFetchFailures. The refresher is the only client of
// the custodian in this process; a tick loop that retries on every tick across a
// fleet is a load generator aimed at a system that is already failing.
func TestBackoffThrottlesRepeatedFetchFailures(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	f.setErr(acctOpenAIProd, ErrUnavailable)
	clk.advance(2 * time.Minute)

	c.Tick(t.Context()) // first failure, schedules RetryBackoff (2s)
	after := f.callCount(acctOpenAIProd)

	// Ticking inside the backoff must not reach the custodian.
	clk.advance(time.Second)
	c.Tick(t.Context())
	if got := f.callCount(acctOpenAIProd); got != after {
		t.Errorf("the custodian was called %d times inside the backoff window, want %d", got, after)
	}

	// Past the backoff it tries again, and the delay doubles.
	clk.advance(2 * time.Second)
	c.Tick(t.Context())
	if got := f.callCount(acctOpenAIProd); got != after+1 {
		t.Fatalf("call count = %d after the backoff elapsed, want %d", got, after+1)
	}
	clk.advance(3 * time.Second)
	c.Tick(t.Context())
	if got := f.callCount(acctOpenAIProd); got != after+1 {
		t.Errorf("the backoff did not grow: call count = %d, want %d", got, after+1)
	}

	// Recovery clears the backoff immediately rather than waiting it out.
	clk.advance(2 * time.Second)
	f.set(acctOpenAIProd, "key-v2", "v2")
	c.Tick(t.Context())
	if got := revealed(t, c, acctOpenAIProd); got != "key-v2" {
		t.Errorf("served %q after the custodian recovered", got)
	}
	clk.advance(2 * time.Minute)
	c.Tick(t.Context())
	if got := f.callCount(acctOpenAIProd); got < after+3 {
		t.Error("the backoff survived a success; a recovered account would refresh slowly forever")
	}
}

// TestJitterIsOnByDefaultAndOnlyLengthens covers both halves of the schedule
// spreader. It must be ON for a zero-value Policy, because a zero-value Policy is
// how this gets configured and the synchronized-expiry cliff must not be
// reachable by omission. And it must never SHORTEN, because the same function
// jitters the hard staleness horizon and a downward draw there would fail an
// account closed before the MaxStaleness the operator configured.
func TestJitterIsOnByDefaultAndOnlyLengthens(t *testing.T) {
	c, err := New(newFakeStore(), Policy{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if c.policy.Jitter <= 0 {
		t.Fatalf("a zero-value Policy has jitter %v; the fleet would expire in lockstep", c.policy.Jitter)
	}

	base := 10 * time.Minute
	upper := base + time.Duration(float64(base)*c.policy.Jitter)
	distinct := map[time.Duration]struct{}{}
	for range 200 {
		d := c.jitter(base)
		if d < base {
			t.Fatalf("jitter(%s) = %s, shorter than the configured interval", base, d)
		}
		if d > upper {
			t.Fatalf("jitter(%s) = %s, beyond the %v bound", base, d, c.policy.Jitter)
		}
		distinct[d] = struct{}{}
	}
	if len(distinct) < 2 {
		t.Error("jitter returned a constant; it spreads nothing")
	}
	if got := c.jitter(0); got != 0 {
		t.Errorf("jitter(0) = %s, want 0", got)
	}
}

// TestBackoffNeverSchedulesARetryInThePast covers the overflow that would turn
// the backoff into a hot loop for an account that has been failing for a long
// time.
func TestBackoffNeverSchedulesARetryInThePast(t *testing.T) {
	c, err := newTestCache(newFakeStore(), testPolicy(), newTestClock())
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, attempt := range []int{-1, 0, 1, 2, 10, 30, 63, 64, 1 << 20} {
		d := c.backoff(attempt)
		if d <= 0 {
			t.Errorf("backoff(%d) = %s; a non-positive delay is a retry scheduled in the past", attempt, d)
		}
		if d > c.policy.MaxBackoff {
			t.Errorf("backoff(%d) = %s, exceeds max_backoff %s", attempt, d, c.policy.MaxBackoff)
		}
	}
}

// TestSnapshotReportsHowLongAnAccountHasBeenFailing. One failed fetch is noise;
// a streak longer than the hard horizon is an outage that already happened. The
// error text cannot tell them apart, so the streak is measured from its start
// and cleared by any success.
func TestSnapshotReportsHowLongAnAccountHasBeenFailing(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	statusOf := func() AccountStatus {
		t.Helper()
		for _, s := range c.Snapshot() {
			if s.Account == acctOpenAIProd {
				return s
			}
		}
		t.Fatal("account missing from the snapshot")
		return AccountStatus{}
	}

	if got := statusOf().FailingFor; got != 0 {
		t.Errorf("a healthy account reports failing for %s", got)
	}

	f.setErr(acctOpenAIProd, ErrUnavailable)
	clk.advance(2 * time.Minute)
	c.Tick(t.Context())
	clk.advance(3 * time.Minute)
	c.Tick(t.Context())

	if got := statusOf().FailingFor; got != 3*time.Minute {
		t.Errorf("failing for %s, want 3m measured from the START of the streak, not the last attempt", got)
	}

	f.set(acctOpenAIProd, "key-v2", "v2")
	clk.advance(time.Minute)
	c.Tick(t.Context())
	if got := statusOf(); got.FailingFor != 0 || got.LastError != "" {
		t.Errorf("the streak survived a success: %+v", got)
	}
}

// TestTickRefreshesOnlyAccountsThatAreDue keeps the refresher from calling the
// custodian once per tick per account, which at the default settings is 20× more
// load than the TTL asks for.
func TestTickRefreshesOnlyAccountsThatAreDue(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "a", "v1")
	f.set(acctAnthropic, "b", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd, acctAnthropic)

	baseline := f.callCount(acctOpenAIProd)
	for range 5 {
		clk.advance(5 * time.Second) // TickInterval, well inside the one-minute TTL
		c.Tick(t.Context())
	}
	if got := f.callCount(acctOpenAIProd); got != baseline {
		t.Errorf("the custodian was called %d times inside the ttl, want %d", got, baseline)
	}

	clk.advance(time.Minute)
	c.Tick(t.Context())
	if got := f.callCount(acctOpenAIProd); got != baseline+1 {
		t.Errorf("call count = %d once the ttl elapsed, want %d", got, baseline+1)
	}
	if got := f.callCount(acctAnthropic); got != baseline+1 {
		t.Errorf("the second account was not refreshed: %d calls", got)
	}
}

// TestEmptyCredentialFromTheCustodianIsAFetchFailure. Caching an empty value is
// the worst available outcome: every gauge reads healthy while every provider
// call 401s, and the incident gets diagnosed at the provider — the one place the
// cause is not.
func TestEmptyCredentialFromTheCustodianIsAFetchFailure(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	f.setResp(acctOpenAIProd, fakeResp{value: "", version: "v2"})
	clk.advance(2 * time.Minute)
	if err := c.Refresh(t.Context(), acctOpenAIProd); err == nil {
		t.Fatal("Refresh accepted an empty credential")
	}
	if got := revealed(t, c, acctOpenAIProd); got != "key-v1" {
		t.Errorf("served %q; an empty credential displaced a working one", got)
	}
	if c.Stats().Failures == 0 {
		t.Error("the empty result was not counted as a failure")
	}
}

// TestMisboundCredentialFromTheCustodianIsRefused is cross-account isolation at
// the one boundary the rest of the package trusts. Everything above Refresh
// relies on the binding a Credential carries; this is where that binding is
// checked against what was actually asked for.
func TestMisboundCredentialFromTheCustodianIsRefused(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "prod-key", "v1")
	f.set(acctOpenAIEU, "eu-key", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd, acctOpenAIEU)

	// The custodian starts answering the EU account's query with the prod
	// account's credential.
	other := acctOpenAIProd
	f.setResp(acctOpenAIEU, fakeResp{value: "prod-key", version: "v9", bindTo: &other})
	clk.advance(2 * time.Minute)

	err := c.Refresh(t.Context(), acctOpenAIEU)
	if err == nil {
		t.Fatal("Refresh accepted a credential bound to a different account")
	}
	if !strings.Contains(err.Error(), acctOpenAIProd.String()) {
		t.Errorf("the refusal does not name the account the custodian answered with: %v", err)
	}
	if got := revealed(t, c, acctOpenAIEU); got != "eu-key" {
		t.Errorf("the EU account now serves %q; provider A's key reached provider B", got)
	}
}

// TestWarmReportsEveryAccountItCouldNotFetch. Warm gates readiness, so it must
// surface all of the misconfiguration at once rather than one item per restart.
func TestWarmReportsEveryAccountItCouldNotFetch(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "ok", "v1")
	f.setErr(acctOpenAIEU, ErrNotFound)
	f.setErr(acctAnthropic, ErrUnavailable)

	c, err := newTestCache(f, testPolicy(), clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	err = c.Warm(t.Context(), acctOpenAIProd, acctOpenAIEU, acctAnthropic)
	if err == nil {
		t.Fatal("Warm reported success with two accounts unfetchable")
	}
	for _, want := range []Account{acctOpenAIEU, acctAnthropic} {
		if !strings.Contains(err.Error(), want.String()) {
			t.Errorf("the warm error omits %s: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), acctOpenAIProd.String()) {
		t.Errorf("the warm error names the account that succeeded: %v", err)
	}
	if got := revealed(t, c, acctOpenAIProd); got != "ok" {
		t.Errorf("the healthy account is not usable after a partially failed warm: %q", got)
	}
}

// TestWarmRefetchesEvenWhenAlreadyCached. Warm's question is "does this work
// right now?", and a boot that skips the check because a value happens to be in
// memory has not answered it.
func TestWarmRefetchesEvenWhenAlreadyCached(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	before := f.callCount(acctOpenAIProd)
	if err := c.Warm(t.Context(), acctOpenAIProd); err != nil {
		t.Fatalf("Warm: %v", err)
	}
	if got := f.callCount(acctOpenAIProd); got != before+1 {
		t.Errorf("call count = %d, want %d; Warm skipped a cached account", got, before+1)
	}
}

// TestRunTicksImmediatelyAndDrainsOnCancel covers the background loop's two
// obligations: do not make a cold account wait a whole interval for its first
// fetch, and leave no goroutines behind (ADR-0015's named hazard). Under -race,
// a refresh still running after Run returns is a detected data race on the fake
// store rather than a silent leak.
func TestRunTicksImmediatelyAndDrainsOnCancel(t *testing.T) {
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")

	p := testPolicy()
	p.TickInterval = 5 * time.Millisecond
	p.FetchTimeout = time.Millisecond
	p.TTL = 20 * time.Millisecond
	p.MaxBackoff = 5 * time.Millisecond
	p.RetryBackoff = time.Millisecond
	c, err := New(f, p)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.Register(acctOpenAIProd); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	f.before = func(Account) { once.Do(func() { close(entered) }) }

	go func() {
		defer close(done)
		c.Run(ctx)
	}()

	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not reach the custodian; a cold account waits a whole tick interval for no reason")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after its context was cancelled")
	}

	// Every refresh Run started has settled by the time it returns, so touching
	// the store here cannot race one.
	f.set(acctOpenAIProd, "post-shutdown", "v2")
	if got := revealed(t, c, acctOpenAIProd); got != "key-v1" {
		t.Errorf("served %q after shutdown; a refresh outlived Run", got)
	}
}

// TestTickStopsStartingWorkOnceItsContextIsCancelled keeps shutdown bounded when
// many accounts are due at once.
func TestTickStopsStartingWorkOnceItsContextIsCancelled(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	accounts := []Account{acctOpenAIProd, acctOpenAIEU, acctAnthropic}
	for _, a := range accounts {
		f.set(a, "v", "v1")
	}
	c, err := newTestCache(f, testPolicy(), clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.Register(accounts...); err != nil {
		t.Fatalf("Register: %v", err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	c.Tick(ctx) // must return promptly and must not panic

	for _, a := range accounts {
		if _, err := c.Get(a); !errors.Is(err, ErrNoCredential) {
			t.Errorf("%s became usable from a cancelled tick", a)
		}
	}
}
