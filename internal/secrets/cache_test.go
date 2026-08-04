package secrets

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// mustWarmedCache builds a cache holding one credential for each named account.
func mustWarmedCache(t *testing.T, clk *testClock, f *fakeStore, accounts ...Account) *Cache {
	t.Helper()
	c, err := newTestCache(f, testPolicy(), clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.Warm(t.Context(), accounts...); err != nil {
		t.Fatalf("Warm: %v", err)
	}
	return c
}

func revealed(t *testing.T, c *Cache, a Account) string {
	t.Helper()
	cred, err := c.Get(a)
	if err != nil {
		t.Fatalf("Get(%s): %v", a, err)
	}
	v, err := cred.Reveal(a)
	if err != nil {
		t.Fatalf("Reveal(%s): %v", a, err)
	}
	return v
}

// TestGetFailsClosedWhenNoCredentialIsCached is the inverted rung. Every other
// dependency in the gateway degrades to a defined, still-correct behavior; this
// one has none, because 04 §5.6 is right that you cannot invent a credential.
func TestGetFailsClosedWhenNoCredentialIsCached(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.setErr(acctOpenAIProd, ErrUnavailable)

	c, err := newTestCache(f, testPolicy(), clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := c.Warm(t.Context(), acctOpenAIProd); err == nil {
		t.Fatal("Warm succeeded against an unavailable custodian; readiness would pass on an instance that cannot serve")
	}

	cred, err := c.Get(acctOpenAIProd)
	if err == nil {
		t.Fatal("Get succeeded with nothing cached; the fail-closed rung was not taken")
	}
	if !errors.Is(err, ErrNoCredential) {
		t.Errorf("Get error = %v, want it to wrap ErrNoCredential so one check decides the rung", err)
	}
	if !cred.IsZero() {
		t.Error("Get returned a non-zero credential alongside its error")
	}

	var nce *NoCredentialError
	if !errors.As(err, &nce) {
		t.Fatalf("Get error = %T, want *NoCredentialError carrying the degradation detail", err)
	}
	if nce.Account != acctOpenAIProd {
		t.Errorf("error names account %s, want %s; the rung is scoped per-provider (04 §9.5)", nce.Account, acctOpenAIProd)
	}
	if nce.Reason != ReasonCold {
		t.Errorf("reason = %q, want %q", nce.Reason, ReasonCold)
	}
	if nce.Custodian != "fake" {
		t.Errorf("custodian = %q, want the store's name so the error says where to look", nce.Custodian)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Error("the fetch cause did not survive unwrapping; an operator cannot tell an outage from a typo")
	}
}

// TestGetIsFailClosedPerAccountNotGlobally pins 04 §9.5's scoping. A secrets
// failure that takes down every provider has converted a rung the ladder
// designed to be survivable into an outage.
func TestGetIsFailClosedPerAccountNotGlobally(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctAnthropic, "anthropic-key", "v1")
	f.setErr(acctOpenAIProd, ErrUnavailable)

	c, err := newTestCache(f, testPolicy(), clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	// Warm reports the openai failure and still installs anthropic.
	if err := c.Warm(t.Context(), acctOpenAIProd, acctAnthropic); err == nil {
		t.Fatal("Warm hid a failing account")
	}

	if _, err := c.Get(acctOpenAIProd); !errors.Is(err, ErrNoCredential) {
		t.Errorf("the failing account is servable: %v", err)
	}
	if got := revealed(t, c, acctAnthropic); got != "anthropic-key" {
		t.Errorf("the healthy account returned %q; one provider's custodian failure spread to another", got)
	}
}

// TestGetServesStaleCredentialRatherThanFailing is the "staleness is not
// absence" property. It is the whole reason the horizons are split: with one
// TTL, this test's scenario — a custodian down for longer than a refresh
// interval — is an outage.
func TestGetServesStaleCredentialRatherThanFailing(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	// The custodian goes dark, and stays dark well past the soft horizon.
	f.setErr(acctOpenAIProd, ErrUnavailable)
	clk.advance(5 * time.Minute)
	c.Tick(t.Context())

	cred, err := c.Get(acctOpenAIProd)
	if err != nil {
		t.Fatalf("Get after the soft horizon = %v; a stale credential must still be served", err)
	}
	if got, _ := cred.Reveal(acctOpenAIProd); got != "key-v1" {
		t.Errorf("served %q, want the last known good value", got)
	}
	if !cred.IsStale(clk.Now()) {
		t.Error("the served credential does not report stale; the caller cannot record the 04 §9.5 degradation")
	}

	st := c.Stats()
	if st.Stale != 1 || st.Unusable != 0 {
		t.Errorf("stats = %+v, want exactly one stale and zero unusable account", st)
	}
	if st.Failures == 0 {
		t.Error("a failing custodian produced no recorded failures; the alert that precedes the outage would never fire")
	}
}

// TestGetFailsClosedPastTheHardHorizon is 04 §9.5's rung actually being taken.
// Staleness is survivable; unbounded staleness is not, because past some point
// "we are serving what the custodian may already have deleted" stops being
// defensible.
func TestGetFailsClosedPastTheHardHorizon(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	f.setErr(acctOpenAIProd, ErrUnavailable)

	cases := []struct {
		name    string
		advance time.Duration
		want    Reason // empty means servable
	}{
		{name: "inside the soft horizon", advance: 30 * time.Second},
		{name: "past the soft horizon it is stale and served", advance: 30 * time.Second},
		{name: "at the hard horizon it is still served", advance: 9 * time.Minute},
		{name: "past the hard horizon it fails closed", advance: time.Second, want: ReasonExpired},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk.advance(tc.advance)
			c.Tick(t.Context())

			_, err := c.Get(acctOpenAIProd)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("Get = %v, want the credential still served", err)
				}
				return
			}
			var nce *NoCredentialError
			if !errors.As(err, &nce) {
				t.Fatalf("Get = %v, want a fail-closed refusal", err)
			}
			if nce.Reason != tc.want {
				t.Errorf("reason = %q, want %q", nce.Reason, tc.want)
			}
		})
	}
}

// TestCrossAccountIsolationInTheCache is 14 §6.3 at the cache layer: the map is
// keyed on the Account struct, so two accounts on one provider are two entries
// that rotate, fail and revoke independently.
func TestCrossAccountIsolationInTheCache(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "prod-key", "v1")
	f.set(acctOpenAIEU, "eu-key", "v1")
	f.set(acctAnthropic, "anthropic-key", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd, acctOpenAIEU, acctAnthropic)

	t.Run("each account serves its own value", func(t *testing.T) {
		for acct, want := range map[Account]string{
			acctOpenAIProd: "prod-key",
			acctOpenAIEU:   "eu-key",
			acctAnthropic:  "anthropic-key",
		} {
			if got := revealed(t, c, acct); got != want {
				t.Errorf("Get(%s) served %q, want %q", acct, got, want)
			}
		}
	})

	t.Run("a credential will not reveal itself to a sibling account", func(t *testing.T) {
		cred, err := c.Get(acctOpenAIProd)
		if err != nil {
			t.Fatalf("Get: %v", err)
		}
		if _, err := cred.Reveal(acctOpenAIEU); !errors.Is(err, ErrAccountMismatch) {
			t.Errorf("the prod credential revealed itself to the EU-residency account: %v", err)
		}
	})

	t.Run("revoking one account leaves its siblings serving", func(t *testing.T) {
		c.Revoke(acctOpenAIProd)
		if _, err := c.Get(acctOpenAIProd); !errors.Is(err, ErrNoCredential) {
			t.Error("the revoked account is still served")
		}
		if got := revealed(t, c, acctOpenAIEU); got != "eu-key" {
			t.Errorf("the sibling account served %q after its neighbour was revoked", got)
		}
		if got := revealed(t, c, acctAnthropic); got != "anthropic-key" {
			t.Errorf("another provider served %q after an openai account was revoked", got)
		}
	})
}

// TestRevokeStopsServingImmediately is 14 §6.4's "confident revocation": not at
// the next TTL, not at the next tick — at the call.
func TestRevokeStopsServingImmediately(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "compromised", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)

	if got := revealed(t, c, acctOpenAIProd); got != "compromised" {
		t.Fatalf("precondition: served %q", got)
	}
	if !c.Revoke(acctOpenAIProd) {
		t.Fatal("Revoke reported nothing to revoke")
	}

	_, err := c.Get(acctOpenAIProd)
	var nce *NoCredentialError
	if !errors.As(err, &nce) {
		t.Fatalf("Get after Revoke = %v, want a fail-closed refusal", err)
	}
	if nce.Reason != ReasonRevoked {
		t.Errorf("reason = %q, want %q so the operator can tell a revocation from an outage", nce.Reason, ReasonRevoked)
	}
	if c.Stats().Revocations != 1 {
		t.Errorf("revocations = %d, want 1", c.Stats().Revocations)
	}
	if _, ok := c.Overlap(acctOpenAIProd); ok {
		t.Error("the revoked credential is still inspectable through Overlap; that is the one value that must not be handed back")
	}
	if c.Revoke(acctAnthropic) {
		t.Error("revoking an account this cache does not hold reported a revocation")
	}
}

// TestRevokedValueIsRefusedUntilTheCustodianOffersAnother covers the window
// 14 §6.4's "one action" glosses over: revoking at the provider and replacing in
// the custodian are not atomic, and a cache that simply re-fetches puts the
// compromised key straight back into service.
func TestRevokedValueIsRefusedUntilTheCustodianOffersAnother(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "compromised", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)
	c.Revoke(acctOpenAIProd)

	// The custodian has not caught up yet: it still holds the compromised value.
	for i := range 3 {
		clk.advance(time.Minute)
		c.Tick(t.Context())
		_, err := c.Get(acctOpenAIProd)
		var nce *NoCredentialError
		if !errors.As(err, &nce) || nce.Reason != ReasonRevoked {
			t.Fatalf("refresh %d put the revoked value back into service: %v", i, err)
		}
	}
	if f.callCount(acctOpenAIProd) < 2 {
		t.Error("the cache stopped trying to recover; the account would stay down after the rotation lands")
	}

	// The rotation lands. The account recovers on its own.
	f.set(acctOpenAIProd, "rotated", "v2")
	clk.advance(time.Minute)
	c.Tick(t.Context())

	if got := revealed(t, c, acctOpenAIProd); got != "rotated" {
		t.Errorf("served %q after the rotation landed, want the new value", got)
	}
	if _, err := c.Get(acctOpenAIProd); err != nil {
		t.Errorf("the account did not recover without operator action: %v", err)
	}
}

// TestRevokeAllClosesEveryAccount covers the blunt instrument.
func TestRevokeAllClosesEveryAccount(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "a", "v1")
	f.set(acctAnthropic, "b", "v1")
	c := mustWarmedCache(t, clk, f, acctOpenAIProd, acctAnthropic)

	if n := c.RevokeAll(); n != 2 {
		t.Errorf("RevokeAll revoked %d accounts, want 2", n)
	}
	for _, a := range []Account{acctOpenAIProd, acctAnthropic} {
		if _, err := c.Get(a); !errors.Is(err, ErrNoCredential) {
			t.Errorf("%s is still served after RevokeAll", a)
		}
	}
	if got := c.Stats().Unusable; got != 2 {
		t.Errorf("unusable = %d, want 2", got)
	}
}

// TestGetRegistersAnUnknownAccountSoTheNextTickFetchesIt covers the deliberate
// cost of the no-I/O-on-the-request-path invariant: the first request for an
// account this process never warmed fails, and only the first.
func TestGetRegistersAnUnknownAccountSoTheNextTickFetchesIt(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, "key-v1", "v1")

	c, err := newTestCache(f, testPolicy(), clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if _, err := c.Get(acctOpenAIProd); !errors.Is(err, ErrNoCredential) {
		t.Fatalf("the first Get for an unwarmed account = %v, want a fail-closed refusal", err)
	}
	if f.callCount(acctOpenAIProd) != 0 {
		t.Fatal("Get fetched from the custodian; the request path must never make a network call for a secret")
	}
	if got := c.Accounts(); len(got) != 1 || got[0] != acctOpenAIProd {
		t.Fatalf("accounts after a miss = %v, want the demanded account registered", got)
	}

	c.Tick(t.Context())
	if got := revealed(t, c, acctOpenAIProd); got != "key-v1" {
		t.Errorf("served %q after one tick, want the account to have self-healed", got)
	}
}

// TestGetReportsUnregisteredForAccountsItCannotRegister separates the condition
// that self-heals in one tick from the one that never does.
func TestGetReportsUnregisteredForAccountsItCannotRegister(t *testing.T) {
	clk := newTestClock()
	p := testPolicy()
	p.MaxAccounts = 1
	c, err := newTestCache(newFakeStore(), p, clk)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	cases := []struct {
		name string
		acct Account
		want Reason
	}{
		{name: "an invalid name can never be registered", acct: Account{Provider: "openai", ID: "../escape"}, want: ReasonUnregistered},
		{name: "the first valid account registers and is merely cold", acct: acctOpenAIProd, want: ReasonCold},
		{name: "the account past max_accounts cannot be registered", acct: acctAnthropic, want: ReasonUnregistered},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.Get(tc.acct)
			var nce *NoCredentialError
			if !errors.As(err, &nce) {
				t.Fatalf("Get = %v, want a fail-closed refusal", err)
			}
			if nce.Reason != tc.want {
				t.Errorf("reason = %q, want %q", nce.Reason, tc.want)
			}
		})
	}
}

// TestStatsAndSnapshotNeverCarryTheSecret extends 14 §6.5 to the observability
// surface, which is the one designed to be read, copied into tickets and shipped
// to a third-party backend.
func TestStatsAndSnapshotNeverCarryTheSecret(t *testing.T) {
	clk := newTestClock()
	f := newFakeStore()
	f.set(acctOpenAIProd, theSecret, "v7")
	f.setErr(acctAnthropic, fmt.Errorf("dial tcp 10.0.0.1:8200: connection refused: %w", ErrUnavailable))
	c := mustWarmedCache(t, clk, f, acctOpenAIProd)
	_ = c.Warm(t.Context(), acctAnthropic)

	rendered := fmt.Sprintf("%+v %+v", c.Stats(), c.Snapshot())
	if strings.Contains(rendered, theSecret) {
		t.Fatalf("the observability surface leaked the secret: %s", rendered)
	}

	snap := c.Snapshot()
	if len(snap) != 2 {
		t.Fatalf("snapshot covers %d accounts, want 2", len(snap))
	}
	byAccount := map[Account]AccountStatus{}
	for _, s := range snap {
		byAccount[s.Account] = s
	}

	good := byAccount[acctOpenAIProd]
	if good.State != StateUsable {
		t.Errorf("healthy account state = %q, want %q", good.State, StateUsable)
	}
	if good.Fingerprint == "" || good.Version != "v7" {
		t.Errorf("healthy account lost its non-secret identity: %+v; fleet convergence becomes unobservable", good)
	}

	bad := byAccount[acctAnthropic]
	if bad.State != StateUnusable || bad.Reason != ReasonCold {
		t.Errorf("failed account = %+v, want unusable/cold", bad)
	}
	if !strings.Contains(bad.LastError, "connection refused") {
		t.Errorf("failed account lost the custodian's error text: %q", bad.LastError)
	}
	if bad.Fingerprint != "" {
		t.Errorf("an account with nothing cached reports fingerprint %q", bad.Fingerprint)
	}
}

// TestPolicyValidateRejectsSemanticInversions covers the configurations that
// would silently turn one of this package's stated properties into its opposite.
func TestPolicyValidateRejectsSemanticInversions(t *testing.T) {
	base := testPolicy()
	with := func(f func(*Policy)) Policy {
		p := base
		f(&p)
		return p
	}

	cases := []struct {
		name string
		p    Policy
		ok   bool
	}{
		{name: "the fixture policy", p: base, ok: true},
		{name: "the zero policy takes defaults", p: Policy{}, ok: true},
		{name: "equal horizons are legal", p: with(func(p *Policy) { p.MaxStaleness = p.TTL }), ok: true},
		{name: "a hard horizon before the soft one makes every blip an outage",
			p: with(func(p *Policy) { p.MaxStaleness = 30 * time.Second })},
		{name: "jitter at or above 1 can schedule a refresh in the past",
			p: with(func(p *Policy) { p.Jitter = 1 })},
		{name: "negative jitter is nonsense rather than an omission",
			p: with(func(p *Policy) { p.Jitter = -0.5 })},
		{name: "a tick slower than the ttl makes the tick the real refresh interval",
			p: with(func(p *Policy) { p.TickInterval = 2 * time.Minute })},
		{name: "a backoff longer than the hard horizon can age an entry out while the custodian is healthy",
			p: with(func(p *Policy) { p.MaxBackoff = 20 * time.Minute })},
		{name: "a fetch timeout past the tick makes ticks overlap",
			p: with(func(p *Policy) { p.FetchTimeout = 10 * time.Second })},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.p.Validate()
			if tc.ok && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("Validate() = nil, want an error")
			}
			if _, nerr := New(newFakeStore(), tc.p); (nerr == nil) != tc.ok {
				t.Errorf("New() disagreed with Validate(): %v", nerr)
			}
		})
	}
}

// TestNewRefusesACacheWithNoCustodian keeps a nil store from producing a cache
// that fails every account closed forever with no obvious cause.
func TestNewRefusesACacheWithNoCustodian(t *testing.T) {
	if _, err := New(nil, Policy{}); err == nil {
		t.Fatal("New(nil) succeeded")
	}
}

// TestRegisterBoundsTheAccountMap covers the belt on Get's ability to grow the
// map from a caller-derived account name.
func TestRegisterBoundsTheAccountMap(t *testing.T) {
	p := testPolicy()
	p.MaxAccounts = 2
	c, err := newTestCache(newFakeStore(), p, newTestClock())
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := c.Register(acctOpenAIProd, acctOpenAIEU); err != nil {
		t.Fatalf("Register within the bound: %v", err)
	}
	if err := c.Register(acctOpenAIProd); err != nil {
		t.Fatalf("re-registering an existing account must be idempotent: %v", err)
	}
	if err := c.Register(acctAnthropic); err == nil {
		t.Fatal("Register past max_accounts succeeded")
	}
	if got := len(c.Accounts()); got != 2 {
		t.Errorf("holding %d accounts, want 2", got)
	}
	if err := c.Register(Account{Provider: "openai"}); err == nil {
		t.Fatal("Register accepted an account with no id")
	}
}
