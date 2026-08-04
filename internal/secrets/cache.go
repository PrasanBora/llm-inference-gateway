package secrets

import (
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Policy configures the custody cache. Every field is a knob on one of the two
// tensions this package lives inside: how long a credential may be served after
// the custodian went quiet, and how hard the refresher may push on a custodian
// that is already sick.
type Policy struct {
	// TTL is the SOFT staleness horizon: past it a credential is stale, the
	// refresher wants to replace it, and Get keeps serving it.
	//
	// It is a REFRESH interval, not a lifetime. Reading it as a lifetime is the
	// mistake that produces 04 §9.5's synchronized expiry cliff; see the package
	// doc.
	TTL time.Duration `yaml:"ttl"`

	// MaxStaleness is the HARD horizon and 04 §9.5's "short TTL": past it the
	// entry is dead and the account fails closed.
	//
	// This is the single most consequential number in the package, because it is
	// where the operator picks a side in a genuine conflict. Long favors
	// availability: a custodian outage is survived, and the argument for that is
	// 14 §6.4's — a compromised key is stopped by revoking it AT THE PROVIDER,
	// not by our cache forgetting it, so a longer window costs little security.
	// Short favors custody: it bounds how long this process can serve a
	// credential the custodian has already deleted, which is the one thing a
	// provider-side revocation does not cover (a key removed from the vault but
	// still live at the provider).
	//
	// The default leans long, toward availability, because the failure it avoids
	// (every provider down at once, self-inflicted) is worse and far more likely
	// than the failure it accepts (a deleted-but-live key served for another 25
	// minutes). Validate refuses a value below TTL: a hard horizon that precedes
	// the soft one means no credential is ever merely stale, which silently turns
	// every custodian blip into the outage the split exists to prevent.
	MaxStaleness time.Duration `yaml:"max_staleness"`

	// Overlap is how long a superseded credential stays inspectable through
	// Cache.Overlap after a rotation replaces it (14 §6.2).
	Overlap time.Duration `yaml:"overlap"`

	// FetchTimeout bounds one Store.Fetch. A custodian that hangs must not hold a
	// refresher slot open while the entry it was refreshing ages toward its hard
	// horizon.
	FetchTimeout time.Duration `yaml:"fetch_timeout"`

	// TickInterval is how often Run wakes to look for due accounts. It must be
	// well under TTL or the effective refresh interval is the tick, not the TTL.
	TickInterval time.Duration `yaml:"tick_interval"`

	// Jitter spreads refresh and expiry times as a fraction of the interval being
	// scheduled, in (0, 1).
	//
	// Without it a fleet that started together refreshes together and expires
	// together: the custodian sees a synchronized burst every TTL, which is
	// merely wasteful while it is healthy and is a retry storm precisely when it
	// is not, and every instance crosses its hard horizon within the same second,
	// which is the cliff 04 §9.5 promised would be a slope.
	//
	// Zero means the default, NOT "no jitter". A zero-value Policy is the
	// commonest way this gets configured and it must not silently ship the
	// behavior the paragraph above describes as a cliff. A deployment that
	// genuinely wants a deterministic schedule — a test, mostly — says so with
	// WithJitter, which is explicit and cannot be arrived at by omission.
	Jitter float64 `yaml:"jitter"`

	// RetryBackoff is the first delay after a failed fetch; it doubles per
	// consecutive failure up to MaxBackoff.
	//
	// Backing off a custodian that is refusing us is not politeness. The
	// refresher is the only client of the custodian in this process, and a tick
	// loop that retries every TickInterval across a fleet is a load generator
	// aimed at a system that is already failing — turning a recoverable blip into
	// a sustained outage that outlives MaxStaleness.
	RetryBackoff time.Duration `yaml:"retry_backoff"`

	// MaxBackoff caps the retry delay. It must stay well under MaxStaleness or
	// the backoff itself can carry an entry past its hard horizon while the
	// custodian is healthy again.
	MaxBackoff time.Duration `yaml:"max_backoff"`

	// Concurrency bounds parallel fetches within one Tick.
	Concurrency int `yaml:"concurrency"`

	// MaxAccounts bounds how many accounts this cache will register.
	//
	// Accounts come from operator config and never from a request body, so this
	// is not a DoS control and should not be sold as one. It is a bound on a
	// map that Get can grow: Get registers demand for accounts it has not seen,
	// and a caller looping over derived account names would otherwise grow the
	// map without limit and schedule a fetch for each. Cheap belt to a
	// config-shaped brace.
	MaxAccounts int `yaml:"max_accounts"`
}

// Defaults. TTL is short because 14 §6.1 wants keys held transiently;
// MaxStaleness is 6× TTL because 04 §9.5 wants a custodian blip survived
// entirely.
const (
	defaultTTL          = 5 * time.Minute
	defaultMaxStaleness = 30 * time.Minute
	defaultOverlap      = 5 * time.Minute
	defaultFetchTimeout = 5 * time.Second
	defaultTickInterval = 15 * time.Second
	defaultJitter       = 0.10
	defaultRetryBackoff = time.Second
	defaultMaxBackoff   = time.Minute
	defaultConcurrency  = 4
	defaultMaxAccounts  = 256
)

func (p Policy) withDefaults() Policy {
	if p.TTL <= 0 {
		p.TTL = defaultTTL
	}
	if p.MaxStaleness <= 0 {
		p.MaxStaleness = defaultMaxStaleness
	}
	if p.Overlap <= 0 {
		p.Overlap = defaultOverlap
	}
	if p.FetchTimeout <= 0 {
		p.FetchTimeout = defaultFetchTimeout
	}
	if p.TickInterval <= 0 {
		p.TickInterval = defaultTickInterval
	}
	if p.Jitter <= 0 {
		p.Jitter = defaultJitter
	}
	if p.RetryBackoff <= 0 {
		p.RetryBackoff = defaultRetryBackoff
	}
	if p.MaxBackoff <= 0 {
		p.MaxBackoff = defaultMaxBackoff
	}
	if p.Concurrency <= 0 {
		p.Concurrency = defaultConcurrency
	}
	if p.MaxAccounts <= 0 {
		p.MaxAccounts = defaultMaxAccounts
	}
	return p
}

// Validate rejects policies that would quietly invert one of this package's
// stated properties. It follows limiter.Policy.Validate's discipline: a
// configuration error an operator can fix now beats a credential outage at 3am,
// so it is strict about anything that changes the failure semantics rather than
// merely the tuning.
func (p Policy) Validate() error {
	// Checked against the RAW policy, before defaults: withDefaults reads a
	// non-positive jitter as "unset" and substitutes the default, so a negative
	// value would otherwise be silently accepted as 0.10 rather than reported as
	// the nonsense it is.
	if p.Jitter < 0 {
		return fmt.Errorf("secrets: jitter (%v) must not be negative; omit it for the default "+
			"or pass WithJitter to disable spreading entirely", p.Jitter)
	}
	q := p.withDefaults()
	if q.MaxStaleness < q.TTL {
		return fmt.Errorf("secrets: max_staleness (%s) must be >= ttl (%s); a hard horizon "+
			"before the soft one means no credential is ever merely stale, so every "+
			"custodian blip becomes a fail-closed outage", q.MaxStaleness, q.TTL)
	}
	if q.Jitter >= 1 {
		return fmt.Errorf("secrets: jitter (%v) must be < 1; at or above 1 a refresh can be "+
			"scheduled at or before the moment it was computed", q.Jitter)
	}
	if q.TickInterval > q.TTL {
		return fmt.Errorf("secrets: tick_interval (%s) exceeds ttl (%s); the effective refresh "+
			"interval would be the tick, not the ttl", q.TickInterval, q.TTL)
	}
	if q.MaxBackoff >= q.MaxStaleness {
		return fmt.Errorf("secrets: max_backoff (%s) must be < max_staleness (%s); a backoff that "+
			"long can carry an entry past its hard horizon while the custodian is "+
			"already healthy again", q.MaxBackoff, q.MaxStaleness)
	}
	if q.FetchTimeout >= q.TickInterval {
		return fmt.Errorf("secrets: fetch_timeout (%s) must be < tick_interval (%s); a fetch that "+
			"outlives the tick makes ticks overlap and multiplies load on a custodian "+
			"that is already slow", q.FetchTimeout, q.TickInterval)
	}
	return nil
}

// State is an account's serving status, for the health surface.
type State string

const (
	// StateUsable is a credential inside its soft horizon.
	StateUsable State = "usable"

	// StateStale is a credential past TTL and still served. It is a WARNING, not
	// an error: it means the refresher has not succeeded recently, which is the
	// leading indicator of the fail-closed rung and the moment to look at the
	// custodian — before it costs anything.
	StateStale State = "stale"

	// StateUnusable is the fail-closed state: cold, revoked, or aged out.
	StateUnusable State = "unusable"
)

// entry is one account's cached credential plus the scheduling and revocation
// state that governs it. All fields are guarded by Cache.mu.
type entry struct {
	account Account

	// cur is what Get serves. Zero means fail closed.
	cur Credential

	// prev is the credential cur replaced, retained until prevUntil so that
	// 14 §6.2's "retire the old key once no in-flight request depends on it" is
	// an answerable question. See Cache.Overlap.
	prev      Credential
	prevUntil time.Time

	// refreshAt is the soft horizon: when the refresher next wants to fetch.
	refreshAt time.Time

	// nextTry is the backoff gate. Refreshes are skipped until it passes,
	// independently of refreshAt.
	nextTry time.Time

	// attempt counts consecutive failures, and is reset by any success.
	attempt int

	lastErr error

	// firstErrAt is when the CURRENT failure streak began, not when the last
	// attempt failed. The streak's length is the number an operator acts on: one
	// failed fetch is noise, and forty minutes of failed fetches with a hard
	// horizon of thirty is an incident that already happened. Any success clears
	// it.
	firstErrAt time.Time

	// revokedFP is the fingerprint of a value an operator revoked. A refresh
	// that returns the same fingerprint is REFUSED rather than accepted, which is
	// what makes Revoke mean "this value must not be served again by this
	// process" instead of "drop it until the next tick puts it back". Cleared as
	// soon as a different value lands.
	revokedFP string
}

// Cache is the in-process credential cache: the only thing on the request path
// that knows a provider credential, and the reason the request path never makes
// a network call for one.
//
// # The lock discipline
//
// One RWMutex guards the entry map and every entry in it. A sharded or
// per-entry lock would be the obvious optimization and is not worth it: Get is a
// map lookup and a struct copy under a read lock, contended only by the
// refresher's brief write locks (one per account per TTL). The lock is never
// held across a Store.Fetch — fetches happen outside it and only the resulting
// swap takes it — which is what keeps a hung custodian from blocking every
// request in the process. That property is worth more than the sharding.
//
// # What is deliberately absent
//
// There is no global disable, no "serve anyway" override, and no fallback
// account. Each would be a way to convert the fail-closed posture into something
// else under pressure, and 04 §9.7 puts credentials in the column where
// correctness wins. The only knobs are the two horizons.
type Cache struct {
	store  Store
	policy Policy

	now    func() time.Time
	jitter func(time.Duration) time.Duration

	mu      sync.RWMutex
	entries map[Account]*entry

	hits        atomic.Uint64
	misses      atomic.Uint64
	refreshes   atomic.Uint64
	rotations   atomic.Uint64
	failures    atomic.Uint64
	revocations atomic.Uint64
}

// Option configures a Cache.
type Option func(*Cache)

// WithClock overrides the time source, for tests that need to age a credential
// past a horizon without sleeping through it.
func WithClock(f func() time.Time) Option {
	return func(c *Cache) {
		if f != nil {
			c.now = f
		}
	}
}

// WithJitter overrides the schedule-spreading function. Tests pass a function
// that returns the duration unchanged so a refresh schedule is exactly
// predictable; production uses the randomized default.
func WithJitter(f func(time.Duration) time.Duration) Option {
	return func(c *Cache) {
		if f != nil {
			c.jitter = f
		}
	}
}

// New builds a credential cache over a custodian.
//
// It returns an error for an invalid policy rather than silently correcting it.
// That differs from semantic.New, which records a bad config and serves misses
// forever, and the difference is the whole point of this package: the semantic
// cache may not fail a boot because its degraded mode is safe, while a secrets
// cache whose horizons are wrong has no safe degraded mode — it either serves
// credentials past their intended life or takes providers down early, and an
// operator should find out at startup which one they configured.
func New(store Store, p Policy, opts ...Option) (*Cache, error) {
	if store == nil {
		return nil, fmt.Errorf("secrets: a cache needs a custodian: %w", ErrUnavailable)
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	c := &Cache{
		store:   store,
		policy:  p.withDefaults(),
		now:     time.Now,
		entries: make(map[Account]*entry),
	}
	c.jitter = c.defaultJitter
	for _, o := range opts {
		o(c)
	}
	return c, nil
}

// Policy returns the cache's effective policy, defaults applied.
func (c *Cache) Policy() Policy { return c.policy }

// Custodian returns the backing store's name.
func (c *Cache) Custodian() string { return c.store.Name() }

// Get returns the credential to use for an account, or fails closed.
//
// # It takes no context, and that is the design
//
// A context parameter would mean "this can block", and the invariant this
// package exists to keep is that it cannot: the request path reads memory and
// nothing else (see the package doc). The absence of the parameter is the
// enforcement — adding I/O here would require changing the signature and
// therefore every call site, which is exactly the level of friction a change
// that puts a secrets round trip inside NFR-LAT-001 deserves.
//
// # Stale is served
//
// A credential past Policy.TTL is returned with a nil error. Callers that want
// to record 04 §9.5's degradation ask the returned value: cred.IsStale(now).
// Refusing a stale credential here would convert a custodian blip into a
// provider outage, which is the opposite of what the split horizons are for.
//
// # Absent is refused
//
// A credential that is missing, revoked, or past Policy.MaxStaleness produces a
// *NoCredentialError wrapping ErrNoCredential. This is the fail-closed rung
// (04 §9.5) and it is scoped to this account only — the caller's correct
// response is to treat this provider as unavailable and let routing steer
// elsewhere, never to fail the whole gateway.
func (c *Cache) Get(a Account) (Credential, error) {
	now := c.now()

	c.mu.RLock()
	e, ok := c.entries[a]
	var cred Credential
	var reason Reason
	var lastErr error
	if ok {
		cred, reason, lastErr = e.serve(now)
	} else {
		reason = ReasonCold
	}
	c.mu.RUnlock()

	if reason == "" {
		c.hits.Add(1)
		return cred, nil
	}
	c.misses.Add(1)

	if !ok {
		// An account nobody registered is recorded as WANTED so the next
		// refresher pass fetches it, then this request still fails. Blocking to
		// fetch would break the no-I/O invariant for the benefit of one request;
		// registering costs a write lock on a path that is already failing and
		// makes the outage one tick long instead of permanent. If registration is
		// refused (bad name, MaxAccounts) the reason changes, because that one
		// never self-heals and the operator needs to know the difference.
		if err := c.Register(a); err != nil {
			reason = ReasonUnregistered
			lastErr = err
		}
	}
	return Credential{}, &NoCredentialError{
		Account:   a,
		Reason:    reason,
		Custodian: c.store.Name(),
		Err:       lastErr,
	}
}

// serve decides what an entry yields now. An empty Reason means the credential
// is servable. Callers must hold at least a read lock.
func (e *entry) serve(now time.Time) (Credential, Reason, error) {
	switch {
	case e.cur.IsZero() && e.revokedFP != "":
		return Credential{}, ReasonRevoked, e.lastErr
	case e.cur.IsZero():
		return Credential{}, ReasonCold, e.lastErr
	case !e.cur.IsUsable(now):
		// Past the hard horizon. The entry is NOT cleared here — clearing would
		// need a write lock on the read path, and there is nothing to gain: the
		// dead credential is already unservable, and leaving it lets Snapshot
		// report how long the account has been down and what fingerprint it was
		// last on, which is what an operator wants during a custodian outage.
		return Credential{}, ReasonExpired, e.lastErr
	}
	return e.cur, "", nil
}

// Register declares an account without fetching it, so the refresher will.
//
// It is idempotent, and it is separate from Warm because the two answer
// different questions: Register says "this account exists", Warm says "this
// account must work before I report ready".
func (c *Cache) Register(accounts ...Account) error {
	for _, a := range accounts {
		if err := a.Validate(); err != nil {
			return err
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, a := range accounts {
		if _, ok := c.entries[a]; ok {
			continue
		}
		if len(c.entries) >= c.policy.MaxAccounts {
			return fmt.Errorf("secrets: refusing to register %s: already holding %d accounts (max_accounts)", a, len(c.entries))
		}
		c.entries[a] = &entry{account: a}
	}
	return nil
}

// Accounts returns every registered account, sorted, for a health surface or a
// startup log line.
func (c *Cache) Accounts() []Account {
	c.mu.RLock()
	out := make([]Account, 0, len(c.entries))
	for a := range c.entries {
		out = append(out, a)
	}
	c.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Provider != out[j].Provider {
			return out[i].Provider < out[j].Provider
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Revoke stops serving an account's current credential immediately, and refuses
// to serve that same value again.
//
// # Why an explicit path exists at all
//
// 14 §6.4 makes fast, confident revocation "the concrete resolution of the
// [01 §4.4] problem — the property the sprawled world could not offer at any
// price". Waiting for a TTL is not that property. An operator who has decided a
// key is compromised needs it out of every serving path now, and "now" has to
// mean a call, not a clock.
//
// # Why it also refuses the value on the way back in
//
// 14 §6.4 describes revocation as one action that revokes at the provider AND
// replaces the value in the custodian. If both halves land, a plain
// drop-and-refetch would be enough — the refresh returns the NEW key. But the
// halves are not atomic, and in the window between them a naive cache would
// refetch the compromised key and put it straight back into service, having
// reported the revocation as successful. So the fingerprint of the revoked value
// is remembered and a refresh returning it is refused (see entry.revokedFP).
//
// The cost is stated plainly: the account is DOWN until the custodian offers a
// different value. That is the intended trade — a revocation a refresh can
// silently undo is not a revocation — and it is bounded, because the moment the
// rotation lands the account recovers on its own with no further operator
// action.
//
// Revoking an account this cache does not hold is a no-op: there is nothing in
// this process to stop serving.
func (c *Cache) Revoke(a Account) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.revokeLocked(a, c.now())
}

// RevokeAll revokes every registered account, for a suspected compromise of the
// process or the custodian itself. It is the blunt instrument, and it fails the
// whole gateway closed until the custodian rotates every account — which is the
// correct response to "we think they have everything" and the wrong response to
// anything less.
func (c *Cache) RevokeAll() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	n := 0
	for a := range c.entries {
		if c.revokeLocked(a, now) {
			n++
		}
	}
	return n
}

func (c *Cache) revokeLocked(a Account, now time.Time) bool {
	e, ok := c.entries[a]
	if !ok || e.cur.IsZero() {
		return false
	}
	e.revokedFP = e.cur.Fingerprint()
	e.cur = Credential{}
	// The superseded copy goes too. Overlap exists so an operator can tell when
	// the old key is safe to retire at the provider; keeping a revoked key
	// inspectable would answer that question with the one value the operator just
	// said must never be used again.
	e.prev = Credential{}
	e.prevUntil = time.Time{}
	// Refresh at once rather than at the next TTL: the custodian probably already
	// has the replacement, and the whole point is to shorten the outage the
	// revocation just created.
	e.refreshAt = now
	e.nextTry = now
	e.attempt = 0
	c.revocations.Add(1)
	return true
}

// Overlap returns the credential this cache served immediately before the
// current one, while it is still inside Policy.Overlap.
//
// It exists because of one sentence in 14 §6.2: the old key is retired "once no
// in-flight request depends on it" — and nothing in the system can answer that
// question unless something remembers what it handed out and when. This is that
// memory, and it has two users:
//
//   - An operator or a rollout tool, deciding whether it is yet safe to
//     deactivate the old key at the provider. While any instance reports an
//     overlap, some request may still be finishing on the old key.
//   - A retry path that took a 401. "Did the credential change under me?" is a
//     different diagnosis from "this key is bad", and they lead to different
//     actions.
//
// It is NOT a fallback for Get. A caller that authenticates with the superseded
// credential because the current one failed has re-implemented the outage
// rotation was supposed to avoid, in the wrong direction.
func (c *Cache) Overlap(a Account) (Credential, bool) {
	now := c.now()
	c.mu.RLock()
	defer c.mu.RUnlock()
	e, ok := c.entries[a]
	if !ok || e.prev.IsZero() || now.After(e.prevUntil) {
		return Credential{}, false
	}
	return e.prev, true
}

// Stats is the counter set behind 04 §9.7's requirement that the secrets rung be
// surfaced.
//
// What is deliberately not here: anything derived from a credential value.
// Fingerprints appear in Snapshot, which is an operator-facing detail view, and
// not in Stats, which is a metrics surface — a per-credential fingerprint is
// unbounded label cardinality and 13 §3.1 does not spend cardinality on it.
type Stats struct {
	// Accounts is every registered account; Usable, Stale and Unusable partition
	// it. Unusable > 0 is the fail-closed rung being taken right now.
	Accounts int
	Usable   int
	Stale    int
	Unusable int

	// InOverlap counts accounts inside a rotation's overlap window — the "is the
	// old key retirable yet" gauge.
	InOverlap int

	// Hits and Misses count Get outcomes. The miss rate is the request-visible
	// cost of the fail-closed posture, and it should be zero.
	Hits   uint64
	Misses uint64

	// Refreshes counts successful fetches; Rotations counts the subset that
	// returned a DIFFERENT value. Rotations is the signal that 14 §6.2 actually
	// happens in this deployment rather than being deferred forever.
	Refreshes uint64
	Rotations uint64

	// Failures counts failed fetches. Sustained failures with Unusable still 0 is
	// the survivable case — the custodian is down and the horizons are absorbing
	// it — and is the alert worth having, because it is the one that precedes
	// the outage.
	Failures    uint64
	Revocations uint64

	// OldestAge is the age of the oldest credential being served, i.e. how far
	// into its staleness budget the worst account is.
	OldestAge time.Duration
}

// Stats snapshots the counters and recomputes the per-account gauges.
func (c *Cache) Stats() Stats {
	now := c.now()
	s := Stats{
		Hits:        c.hits.Load(),
		Misses:      c.misses.Load(),
		Refreshes:   c.refreshes.Load(),
		Rotations:   c.rotations.Load(),
		Failures:    c.failures.Load(),
		Revocations: c.revocations.Load(),
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	s.Accounts = len(c.entries)
	for _, e := range c.entries {
		switch e.state(now) {
		case StateUsable:
			s.Usable++
		case StateStale:
			s.Stale++
		default:
			s.Unusable++
		}
		if !e.prev.IsZero() && !now.After(e.prevUntil) {
			s.InOverlap++
		}
		if !e.cur.IsZero() {
			if age := e.cur.Age(now); age > s.OldestAge {
				s.OldestAge = age
			}
		}
	}
	return s
}

func (e *entry) state(now time.Time) State {
	switch {
	case e.cur.IsZero(), !e.cur.IsUsable(now):
		return StateUnusable
	case e.cur.IsStale(now):
		return StateStale
	default:
		return StateUsable
	}
}

// AccountStatus is one account's detail for a health or admin surface.
type AccountStatus struct {
	Account   Account
	State     State
	Version   string
	Reason    Reason
	InOverlap bool

	// Fingerprint identifies WHICH credential is in service, so a rollout can be
	// watched converging across the fleet. See Credential.Fingerprint for why
	// publishing it is defensible and what it assumes.
	Fingerprint string

	Age      time.Duration
	StaleFor time.Duration

	// LastError is the most recent fetch failure, and FailingFor is how long the
	// account has been failing continuously. The pair is what separates "one blip
	// three seconds ago" from "nothing has worked since the deploy", which is the
	// distinction between watching and paging and is invisible from the error text
	// alone.
	LastError  string
	FailingFor time.Duration
}

// Snapshot renders every account's status.
//
// LastError is the STORE's error text, rendered and not scrubbed. That is a
// deliberate refusal to paper over the Store contract: an implementation that
// puts a secret in an error message has broken the rule 14 §6.5 calls absolute,
// and scrubbing here would imply that rule is this package's problem to enforce
// on someone else's behalf rather than a contract every custodian client owes.
func (c *Cache) Snapshot() []AccountStatus {
	now := c.now()
	c.mu.RLock()
	out := make([]AccountStatus, 0, len(c.entries))
	for a, e := range c.entries {
		st := AccountStatus{
			Account:     a,
			State:       e.state(now),
			Version:     e.cur.Version(),
			Fingerprint: e.cur.Fingerprint(),
			Age:         e.cur.Age(now),
			InOverlap:   !e.prev.IsZero() && !now.After(e.prevUntil),
		}
		if _, reason, _ := e.serve(now); reason != "" {
			st.Reason = reason
		}
		if e.cur.IsStale(now) {
			st.StaleFor = now.Sub(e.cur.staleAt)
		}
		if e.lastErr != nil {
			st.LastError = e.lastErr.Error()
			st.FailingFor = now.Sub(e.firstErrAt)
		}
		out = append(out, st)
	}
	c.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Account.Provider != out[j].Account.Provider {
			return out[i].Account.Provider < out[j].Account.Provider
		}
		return out[i].Account.ID < out[j].Account.ID
	})
	return out
}
