package secrets

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"
)

// errRevokedValue is what a refresh records when the custodian hands back the
// exact value an operator revoked. It is not exported: callers branch on
// ReasonRevoked, and this text exists for the human reading Snapshot during the
// window between "revoked at the provider" and "replaced in the custodian".
var errRevokedValue = errors.New("custodian returned the revoked value; " +
	"the account stays closed until it offers a different one")

// errEmptyCredential is a custodian bug, treated as a fetch failure rather than
// as a successful empty result.
//
// Caching an empty credential would be the worst available outcome: the account
// would look healthy in every gauge while every provider call returned 401, and
// the resulting incident would be diagnosed at the provider — the one place the
// cause is not.
var errEmptyCredential = errors.New("custodian returned an empty credential")

// Warm fetches the named accounts now, and is the boot path.
//
// It is the ONLY place a credential fetch is allowed to gate anything, and it is
// meant to gate readiness. ADR-0017 has a cold instance stay unready rather than
// serve on a state it does not have; credentials are the sharpest instance of
// that, because Get does no I/O and an unwarmed account therefore fails every
// request until a tick rescues it. An instance that reports ready before Warm
// succeeds is an instance that will 5xx its first traffic.
//
// It fetches unconditionally, even for accounts already cached, because its
// question is not "do I have something?" but "does this work right now?" — and
// a boot that skips the check because a value happens to be in memory has not
// answered it.
//
// The returned error joins every account that failed, so an operator sees all of
// the misconfiguration at once rather than one item per restart.
func (c *Cache) Warm(ctx context.Context, accounts ...Account) error {
	if err := c.Register(accounts...); err != nil {
		return err
	}
	var (
		mu   sync.Mutex
		errs []error
		wg   sync.WaitGroup
	)
	sem := make(chan struct{}, c.policy.Concurrency)
	for _, a := range accounts {
		select {
		case <-ctx.Done():
			mu.Lock()
			errs = append(errs, fmt.Errorf("secrets: warming %s: %w", a, ctx.Err()))
			mu.Unlock()
			continue
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if err := c.Refresh(ctx, a); err != nil {
				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return errors.Join(errs...)
}

// Refresh fetches one account from the custodian and installs the result.
//
// # The overlap guarantee
//
// 14 §6.2 requires rotation to be "routine and boring, because a rotation that
// risks an outage is a rotation that gets deferred, and deferred rotation is how
// the pre-gateway world ended up unable to rotate at all." The structural half of
// that promise lives in this function's shape:
//
//   - The fetch happens OUTSIDE the lock, and only a confirmed-good result takes
//     the lock to swap. There is no window in which the entry is empty because a
//     fetch is in progress, so a concurrent Get during a rotation returns the old
//     credential or the new one and never an error. That is what "zero downtime"
//     has to mean for a package whose failure mode is a refused request.
//   - A FAILED fetch changes only the schedule. It never clears, shortens, or
//     otherwise touches the cached credential. This is the rule that keeps a
//     custodian outage from being a credential outage, and it is the single
//     easiest thing to get wrong here — the natural-looking `e.cur = fetched`
//     before the error check turns every blip into a fleet-wide 401 storm.
//
// Refresh is safe to call concurrently with itself and with Tick. Two overlapping
// fetches for one account are permitted rather than deduplicated: a single-flight
// gate would make a stuck fetch block every later one for the duration of the
// custodian's hang, trading a duplicated request for a stalled account. The
// commit is ordered by fetch time so the older result cannot overwrite the newer.
//
// It is NOT for the request path. Get is.
func (c *Cache) Refresh(ctx context.Context, a Account) error {
	if err := c.Register(a); err != nil {
		return err
	}

	fetchCtx, cancel := context.WithTimeout(ctx, c.policy.FetchTimeout)
	defer cancel()
	fetched, err := c.store.Fetch(fetchCtx, a)

	now := c.now()
	switch {
	case err != nil:
		return c.fail(a, now, err)
	case fetched.value == "":
		return c.fail(a, now, errEmptyCredential)
	case fetched.Account() != a:
		// A custodian that answers for the wrong account is a cross-account leak
		// at its source, and this is the only place it can be caught: everything
		// above this line trusts the binding on the Credential. Refusing rather
		// than rebinding is the point — silently stamping the requested account
		// onto someone else's key is how provider A's credential reaches provider
		// B, which is precisely what 14 §6.3 partitions accounts to prevent.
		return c.fail(a, now, fmt.Errorf("custodian returned a credential bound to %s", fetched.Account()))
	}
	return c.commit(a, fetched, now)
}

// commit installs a confirmed-good credential.
func (c *Cache) commit(a Account, fresh Credential, now time.Time) error {
	fp := fresh.Fingerprint()

	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[a]
	if !ok {
		return fmt.Errorf("secrets: %s is not registered", a)
	}

	if e.revokedFP != "" && fp == e.revokedFP {
		// The revocation has not been honored upstream yet. Staying closed is the
		// whole value of Revoke; see Cache.Revoke.
		return c.failLocked(e, now, errRevokedValue)
	}

	// Ordering guard for overlapping refreshes: an older fetch must not overwrite
	// a newer one. Without it, a slow fetch that started before a rotation could
	// land after it and reinstate the superseded credential — a rotation that
	// un-rotates itself some seconds later, which is far harder to diagnose than
	// one that simply failed.
	if !e.cur.IsZero() && e.cur.FetchedAt().After(now) {
		return nil
	}

	soft := c.jitter(c.policy.TTL)
	hard := c.jitter(c.policy.MaxStaleness)
	if hard < soft {
		hard = soft
	}
	stamped := fresh.withLifetime(now, now.Add(soft), now.Add(hard))

	if !e.cur.IsZero() && e.cur.Fingerprint() != fp {
		// A rotation. The superseded credential is retained for Policy.Overlap so
		// 14 §6.2's "retire the old key once no in-flight request depends on it"
		// is an answerable question rather than a guess. See Cache.Overlap.
		e.prev = e.cur
		e.prevUntil = now.Add(c.policy.Overlap)
		c.rotations.Add(1)
	}

	e.cur = stamped
	// A DIFFERENT value landing satisfies the revocation: what the operator asked
	// for — that this specific value stop being served — is now true, and holding
	// the account closed any longer would just be an outage with no security
	// content.
	e.revokedFP = ""
	e.attempt = 0
	e.lastErr = nil
	e.refreshAt = now.Add(soft)
	e.nextTry = now
	c.refreshes.Add(1)
	return nil
}

// fail records a fetch failure and schedules the retry. It does not touch the
// cached credential — see Refresh.
func (c *Cache) fail(a Account, now time.Time, cause error) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[a]
	if !ok {
		return fmt.Errorf("secrets: fetching %s: %w", a, cause)
	}
	return c.failLocked(e, now, cause)
}

func (c *Cache) failLocked(e *entry, now time.Time, cause error) error {
	c.failures.Add(1)
	if e.lastErr == nil {
		e.firstErrAt = now
	}
	e.lastErr = cause
	e.attempt++
	e.nextTry = now.Add(c.backoff(e.attempt))
	return fmt.Errorf("secrets: fetching %s from %s: %w", e.account, c.store.Name(), cause)
}

// Tick performs one pass of the rotation loop: it refreshes every account whose
// soft horizon has elapsed and whose backoff has cleared.
//
// It is exported so a deployment can drive rotation from its own scheduler
// instead of Run, and so tests can advance rotation deterministically without a
// real clock. It returns only when every refresh it started has finished, which
// is what lets Run promise it leaves no goroutines behind — ADR-0015 names
// goroutine leaks as the characteristic bug of this execution model, and a
// background refresher is exactly the shape that leaks them.
func (c *Cache) Tick(ctx context.Context) {
	due := c.due(c.now())
	if len(due) == 0 {
		return
	}

	sem := make(chan struct{}, c.policy.Concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()

	for _, a := range due {
		select {
		case <-ctx.Done():
			return
		case sem <- struct{}{}:
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			// The error is dropped rather than propagated: it has already been
			// recorded on the entry, where Snapshot and Stats can see it, and a
			// background loop has nobody to return it to. Failing loudly here would
			// mean logging from a library, which this package leaves to its caller.
			_ = c.Refresh(ctx, a)
		}()
	}
}

// due lists the accounts a tick should fetch.
func (c *Cache) due(now time.Time) []Account {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Account, 0, len(c.entries))
	for a, e := range c.entries {
		if now.Before(e.nextTry) || now.Before(e.refreshAt) {
			continue
		}
		out = append(out, a)
	}
	return out
}

// Run drives rotation until ctx is cancelled, then returns once every in-flight
// refresh has settled.
//
// It ticks IMMEDIATELY before entering the loop. A cold account otherwise waits a
// full TickInterval for its first fetch, which for the account added to config
// five seconds ago is a stretch of fail-closed requests with no explanation
// beyond "not yet".
//
// Run does not log, retry differently, or report health; it moves the schedule
// forward. Everything an operator needs is on Stats and Snapshot, so the caller
// decides how it is surfaced (04 §9.7 wants it surfaced; it does not want a
// library picking the logger).
func (c *Cache) Run(ctx context.Context) {
	c.Tick(ctx)
	t := time.NewTicker(c.policy.TickInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.Tick(ctx)
		}
	}
}

// backoff returns the delay before the nth consecutive retry: RetryBackoff
// doubled per attempt, capped at MaxBackoff, then jittered.
//
// The shift is bounded before it is applied rather than after. An unbounded
// `1 << attempt` on an account that has been failing for a day overflows into a
// negative duration, and a negative delay is a retry scheduled in the past —
// converting the backoff into a hot loop against a custodian at the exact moment
// the backoff existed to protect it.
func (c *Cache) backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	const maxShift = 20
	shift := attempt - 1
	if shift > maxShift {
		shift = maxShift
	}
	d := c.policy.RetryBackoff << shift
	if d <= 0 || d > c.policy.MaxBackoff {
		d = c.policy.MaxBackoff
	}
	return c.jitter(d)
}

// defaultJitter spreads a schedule by lengthening it by up to Policy.Jitter of
// itself.
//
// It only ever lengthens, never shortens, and the asymmetry is deliberate: this
// same function jitters the HARD staleness horizon, and a downward draw there
// would fail an account closed before the MaxStaleness the operator configured.
// A horizon that can fire early is a horizon nobody can reason about, so the
// configured value is a floor and the jitter is headroom above it.
func (c *Cache) defaultJitter(d time.Duration) time.Duration {
	if d <= 0 || c.policy.Jitter <= 0 {
		return d
	}
	span := time.Duration(float64(d) * c.policy.Jitter)
	if span <= 0 {
		return d
	}
	// #nosec G404 -- schedule spreading is a load-distribution device, not a
	// security control; a predictable refresh time reveals nothing about a
	// credential and costs nothing if guessed.
	return d + rand.N(span)
}
