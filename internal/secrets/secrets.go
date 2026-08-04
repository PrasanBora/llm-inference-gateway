// Package secrets is the gateway's custody layer for provider credentials
// (14 §6; ADR-0009).
//
// # The bet this package is the second half of
//
// ADR-0009 makes the gateway the sole holder of every provider API key, and is
// candid that this is a concentration as much as an improvement: "we are trading
// distributed, frequent, small leaks for a rare, total one. We accept it *only*
// because it is paired with a hardened dedicated secrets system, least-privilege
// access, strict no-secrets-in-telemetry rules, short-lived in-memory caching,
// and audit." Everything after the word "only" is what this package implements.
// The ADR closes by naming the way the bet loses: "if the gateway's
// secret-handling discipline lapses, the concentration becomes pure downside."
// So the discipline here is structural wherever it can be — enforced by types
// and signatures rather than by a reviewer noticing.
//
// # The one rung that fails CLOSED
//
// 04 §9.7 summarizes the whole degradation ladder as "fail-open for accelerators
// and fairness (availability wins), fail-closed only for money and credentials
// (correctness/safety wins)". This package is the credentials half of that
// sentence and therefore inverts the posture every other dependency in the
// gateway takes. The cache misses through, the config serves last-known-good,
// telemetry drops, rate limits fall back to a local bucket — and a request that
// cannot get a credential FAILS.
//
// The reason is not a policy preference, it is arithmetic: 04 §5.6's "you cannot
// invent a credential". Every other fail-open rung has a defined degraded
// behavior that is still correct (a miss is a legal cache result; an unenforced
// rate limit still serves the request). There is no degraded credential. The
// alternatives to failing closed are to send an empty Authorization header — a
// guaranteed 401 dressed up as an attempt — or to reach for some other account's
// key, which is 14 §6.3's blast-radius containment deliberately violated. Both
// are worse than an honest refusal, so Cache.Get refuses.
//
// What the fail-closed posture is NOT is fleet-wide. 04 §9.5 scopes it: "calls
// to the *affected* provider fail closed while providers with still-cached
// secrets keep working — and routing/failover naturally steers away from the
// failing provider". Failure is therefore per-Account, never global, which is
// why every entry point here takes an Account and nothing here has a global kill
// switch.
//
// # Two staleness horizons, and the doc gap they close
//
// 04 §9.5 describes a single TTL: "cached secrets serve until their short TTL;
// after expiry, calls to the affected provider fail closed", and claims that a
// longer outage "widens the blast radius slowly rather than instantly". Those
// two clauses cannot both hold with one TTL. A fleet that fetched its
// credentials at roughly the same time expires them at roughly the same time, so
// one horizon produces a synchronized cliff — the blast radius widens instantly,
// not slowly, and a custodian outage of TTL+ε takes every provider down at once.
//
// This package therefore splits the horizon in two, which is the reading that
// makes §9.5's own promise true:
//
//	Policy.TTL           the SOFT horizon. Past it the credential is STALE:
//	                     the refresher wants to replace it, and Get still
//	                     serves it. Staleness is not absence (04 §9.2's
//	                     "bounded staleness is safe; an outage is not",
//	                     applied to credentials).
//	Policy.MaxStaleness  the HARD horizon, and §9.5's "short TTL". Past it the
//	                     entry is dead, Get fails closed, and the account is
//	                     unavailable until a fetch succeeds.
//
// Policy.Jitter spreads both horizons across the fleet so expiry is a slope
// rather than a cliff.
//
// # No I/O on the request path
//
// ADR-0009 puts credential fetches "at call time (with in-memory, short-lived
// caching)". Read literally that is a synchronous secrets-store round trip
// inside NFR-LAT-001's budget, on the hottest path in the gateway, against the
// one dependency whose failure is not survivable. This package reads it the
// other way: the request path reads MEMORY and only memory, and every fetch
// happens on the background refresher (Run/Tick) or the boot path (Warm).
//
// The enforcement is the signature. Cache.Get takes NO context.Context, because
// a function that cannot be cancelled is a function that cannot block, and a
// future change that wanted to add a fetch there would have to change the
// signature of every caller first. Cache deliberately does not implement Store
// for the same reason: a Store may block and the Cache may not, and conflating
// them is exactly how I/O arrives on the request path a release later.
//
// The cost is real and is accepted: the first Get for an account this process
// has never fetched FAILS, rather than blocking to fetch it. That matches
// ADR-0017's cold-start posture — an instance that has not warmed its
// credentials is not ready, and readiness, not the request, pays for the
// network call. Get registers the account so the next refresher pass picks it
// up, so the window is one tick and self-healing rather than permanent.
//
// # Credentials are unloggable by construction
//
// 14 §6.5 states the rule and, unusually for a design doc, states how it must be
// kept: "This is enforced structurally (secrets are typed/wrapped so they do not
// serialize into log output) rather than by reviewer vigilance." Credential is
// that wrapper. Its value lives in an unexported field, every rendering path
// Go's standard library offers is implemented to redact, and the single way out
// is Reveal — named to be greppable, so `grep -rn '\.Reveal('` enumerates every
// site in the codebase where a credential becomes an ordinary string.
//
// # The vault seam
//
// Store has exactly two implementations here — EnvStore and FileStore — and
// NEITHER satisfies 14 §6.1, which requires "a purpose-built secrets store /
// KMS-backed vault". That is deliberate and is stated rather than hidden: a real
// vault client is an operational dependency with its own auth, IAM policy, and
// availability characteristics, and shipping a half-credible one would be worse
// than shipping the seam. What is built here is the shape a vault plugs into.
// See the Store interface for the contract an implementation must satisfy.
package secrets

import (
	"context"
	"errors"
	"fmt"
)

// Account names one provider account: the unit a credential is bound to and the
// unit blast radius is measured in (14 §6.3).
//
// It is a STRUCT rather than a string, and that is load-bearing rather than
// tidiness. 14 §6.3 contains blast radius by "scoping keys per provider and per
// account", which means the gateway routinely holds several credentials for one
// provider — a prod account and a staging one, an EU-residency account and a US
// one. A flat identifier makes "the openai key" expressible, and "the openai
// key" is precisely the ambiguity that ends with a residency-scoped account
// serving traffic it was never authorized to see (14 §7.1, data residency).
//
// Account is comparable, so it is the map key everywhere in this package. Keying
// on a rendered string instead would let two spellings of one account own two
// entries and rotate independently — a rotation that half-lands is worse than
// one that fails.
type Account struct {
	// Provider is the adapter family the credential authenticates against:
	// "openai", "anthropic", "gemini". It matches config.Provider's key.
	Provider string

	// ID names the account within that provider: "prod", "eu-residency",
	// "batch". It is REQUIRED even when a deployment has exactly one account per
	// provider, where it costs the one word "default" and buys the ability to
	// add a second account later without silently changing what every existing
	// call site means.
	ID string
}

// String renders the account as "provider/id".
//
// It is a rendering for logs, metric labels, and error messages — never a parse
// target, and never a map key (the struct is comparable; use it directly).
func (a Account) String() string {
	if a.Provider == "" && a.ID == "" {
		return "<unset>"
	}
	return a.Provider + "/" + a.ID
}

// IsZero reports whether the account is unset.
func (a Account) IsZero() bool { return a.Provider == "" && a.ID == "" }

// Validate rejects account names that are unsafe downstream.
//
// The charset is deliberately narrow — letters, digits, '.', '_', '-' — and it
// is narrow for two independent reasons that happen to want the same rule:
//
//   - FileStore joins these components into a filesystem path. Validating the
//     charset here means path traversal is unrepresentable rather than filtered,
//     and the filter cannot be forgotten by a future store that also builds a
//     path. Account names come from operator config, which is trusted-ish; "-ish"
//     is not a basis for handing a string to filepath.Join.
//   - Account renders into metric labels and log fields (13 §3.1). An
//     unconstrained label value is a cardinality and an injection problem at the
//     telemetry backend, and 14 §9's "injection into logs" threat is exactly the
//     leak path 14 §6.5 says reviewer vigilance misses.
//
// Rejecting is right rather than sanitizing: two accounts that sanitize to one
// name would share a cache entry, which is a cross-account credential mix-up
// arrived at through a helpful-looking normalization.
func (a Account) Validate() error {
	if a.Provider == "" {
		return errors.New("secrets: account provider must be set")
	}
	if a.ID == "" {
		return fmt.Errorf("secrets: account %s: id must be set (use \"default\" for a single-account provider)", a.Provider)
	}
	if err := validName("provider", a.Provider); err != nil {
		return err
	}
	return validName("id", a.ID)
}

func validName(field, s string) error {
	if len(s) > maxNameLen {
		return fmt.Errorf("secrets: account %s %q exceeds %d characters", field, s, maxNameLen)
	}
	// "." and ".." pass the charset check and are exactly the two names that
	// would let an account escape FileStore's base directory, so they are
	// rejected as whole strings rather than by banning '.' outright — provider
	// account ids legitimately contain dots.
	if s == "." || s == ".." {
		return fmt.Errorf("secrets: account %s %q is a path traversal component", field, s)
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '.', r == '_', r == '-':
		default:
			return fmt.Errorf("secrets: account %s %q contains %q; only letters, digits, '.', '_' and '-' are allowed", field, s, r)
		}
	}
	return nil
}

// maxNameLen bounds an account component. It is a metric label and a path
// segment; both have limits, and neither has a limit an operator would enjoy
// discovering at runtime.
const maxNameLen = 64

// Store is a custodian of provider credentials: the thing 14 §6.1 calls "a
// dedicated secrets management system".
//
// # The seam
//
// This interface exists so a KMS-backed vault can be added without touching the
// cache, the rotation loop, or any adapter. Neither shipped implementation
// (EnvStore, FileStore) satisfies 14 §6.1; both are documented as what they are.
// A real implementation — AWS Secrets Manager, GCP Secret Manager, Vault — is a
// separate package that implements this interface and nothing else, and it must
// honor four things the cache above it cannot check:
//
//  1. DISTINGUISH ErrNotFound FROM ErrUnavailable. This is the one contract the
//     cache genuinely cannot recover from getting wrong. The two mean opposite
//     things about the world — "the custodian is healthy and this account has no
//     credential" versus "the custodian did not answer" — and a client that
//     collapses them into one error robs the operator of the ability to tell a
//     config typo from an outage at the moment they most need to.
//  2. HONOUR THE CONTEXT DEADLINE. Fetch is called with Policy.FetchTimeout
//     already applied. A client that ignores it converts a slow custodian into a
//     stuck refresher goroutine, and the entry it was refreshing ages toward its
//     hard horizon while nothing reports why.
//  3. BE SAFE FOR CONCURRENT USE. Tick fetches up to Policy.Concurrency accounts
//     in parallel.
//  4. NEVER PUT THE SECRET IN AN ERROR, A LOG, OR A SPAN. Errors from Fetch are
//     rendered into Snapshot and into operator-facing text; this package does not
//     scrub them, because scrubbing would imply the contract is optional. It is
//     not (14 §6.5).
//
// Implementations should build their result with NewCredential, which is the
// only constructor and which binds the value to the account it was fetched for.
type Store interface {
	// Fetch returns the credential the custodian currently holds for an account.
	//
	// It returns ErrNotFound when the custodian is reachable and has no
	// credential for the account, and ErrUnavailable (or any other error) when it
	// could not tell. Callers use errors.Is on both.
	Fetch(ctx context.Context, a Account) (Credential, error)

	// Name identifies the custodian in errors and telemetry — "env",
	// "file:/etc/gateway/creds". It must not contain a credential and must be
	// low-cardinality: it becomes a metric label.
	Name() string
}

// The custodian-facing sentinels. A Store returns these; the cache reads them
// with errors.Is and reacts differently to each.
var (
	// ErrNotFound means the custodian answered and holds nothing for the
	// account. It is a CONFIGURATION fault, not an availability one, and it is
	// worth telling apart: an account that has never resolved is almost always a
	// typo in api_key_env or a secret nobody created, and reporting it as an
	// outage sends the operator to the wrong dashboard.
	//
	// It notably does NOT invalidate an already-cached credential. See
	// Cache.Refresh for that argument.
	ErrNotFound = errors.New("secrets: custodian holds no credential for this account")

	// ErrUnavailable means the custodian could not be reached or did not answer
	// in time. This is 04 §9.5's trigger, and it is the case the two staleness
	// horizons exist to survive.
	ErrUnavailable = errors.New("secrets: credential custodian unavailable")
)

// The caller-facing sentinels, returned by Cache.
var (
	// ErrNoCredential is the fail-closed error. Every path that refuses to serve
	// a request wraps it, so a caller asks one question — errors.Is(err,
	// secrets.ErrNoCredential) — to decide "this provider is unusable, take the
	// 04 §9.5 rung and let routing steer elsewhere".
	//
	// The specific reason (cold, revoked, aged out) rides along in
	// NoCredentialError for the degradation record and the operator, without
	// forcing every caller to switch on it.
	ErrNoCredential = errors.New("secrets: no usable credential (fail closed)")

	// ErrAccountMismatch is returned by Credential.Reveal when the caller names
	// an account other than the one the credential is bound to. It is the type
	// system's answer to 14 §6.3: handing provider A's key to provider B
	// requires explicitly asserting, at the call site, that B's account is the
	// one in hand.
	ErrAccountMismatch = errors.New("secrets: credential is bound to a different provider account")
)

// Reason names why a credential is unavailable. The set is closed because each
// value implies a different operator action, and a reason nobody can act on is
// a reason not worth carrying.
type Reason string

const (
	// ReasonCold means this process has never successfully fetched the account.
	// Expected for exactly one tick after an account is added to config, and a
	// standing condition otherwise — the action is to look at why Warm failed
	// at boot.
	ReasonCold Reason = "cold"

	// ReasonRevoked means an operator called Revoke and the custodian has not
	// yet offered a different value. The account is down BY DESIGN until the
	// rotation lands; see Cache.Revoke.
	ReasonRevoked Reason = "revoked"

	// ReasonExpired means a credential was cached and has aged past
	// Policy.MaxStaleness without a successful refresh. This is 04 §9.5's rung
	// actually being taken: the custodian has been unreachable long enough that
	// serving what we hold is no longer defensible.
	ReasonExpired Reason = "expired"

	// ReasonUnregistered means the account was never registered and could not be
	// (Policy.MaxAccounts, or an invalid name). Unlike the others this one never
	// self-heals, so it is separated from ReasonCold.
	ReasonUnregistered Reason = "unregistered"
)

// NoCredentialError is the fail-closed refusal, carrying everything the caller
// needs to build a degradation record without a second call into this package.
//
// It exists rather than a bare sentinel because 04 §9's preamble requires every
// degradation to be observable per request, and "secrets unavailable" without
// the reason and the age is not enough to tell a cold instance from a custodian
// outage from a deliberate revocation — three conditions with three different
// responses.
//
// It carries no credential value, and it never will: the only credential-derived
// data on it is the account name.
type NoCredentialError struct {
	// Account is the provider account that could not be served. Scoping matters:
	// 04 §9.5's blast radius is per-provider, and a caller that treats this as a
	// global failure has turned a scoped rung into an outage.
	Account Account

	// Reason is the machine-readable cause.
	Reason Reason

	// Custodian is Store.Name(), so the error says which system to go look at.
	Custodian string

	// Err is the last fetch error, when there was one. Nil for a revocation and
	// for an account nobody has tried to fetch yet.
	Err error
}

func (e *NoCredentialError) Error() string {
	s := "secrets: " + e.Account.String() + ": no usable credential (" + string(e.Reason) + ")"
	if e.Custodian != "" {
		s += " from custodian " + e.Custodian
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

// Unwrap exposes both the fail-closed sentinel and the underlying fetch error,
// so errors.Is finds ErrNoCredential (what a caller branches on) and
// ErrUnavailable or ErrNotFound (what an operator triages on) from the same
// error value.
func (e *NoCredentialError) Unwrap() []error {
	if e.Err == nil {
		return []error{ErrNoCredential}
	}
	return []error{ErrNoCredential, e.Err}
}
