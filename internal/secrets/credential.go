package secrets

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"
)

// fingerprintHexLen is how much of the SHA-256 of a credential is rendered.
//
// 12 hex characters is 48 bits: far more than enough to tell two keys apart
// across the handful of accounts an org holds and across a fleet of instances,
// and far too little to be a useful preimage target. See Credential.Fingerprint
// for why publishing any digest at all is defensible.
const fingerprintHexLen = 12

// Credential is one provider API key, bound to the account it authenticates,
// and structurally unable to appear in output.
//
// # Why every field is unexported
//
// 14 §6.5: "no secret — provider key or client key — is ever written to logs,
// telemetry, error messages, traces, or cache… enforced structurally (secrets
// are typed/wrapped so they do not serialize into log output) rather than by
// reviewer vigilance". Unexported fields are most of that enforcement for free:
// encoding/json emits {} for a struct with no exported fields, reflection-based
// loggers find nothing, and no package outside this one can read the value at
// all. The renderings below close the remaining holes, each of which is a real
// way a secret reaches a log file and not a hypothetical one.
//
// The single exit is Reveal, which requires the caller to name the account they
// believe they are calling. Every place in the codebase where a credential
// becomes an ordinary string is therefore `grep -rn '\.Reveal('`.
//
// # Why it is a value type
//
// Every field is a value (strings, time.Time, Account), so a Credential copies
// safely and a copy is independent of the cache it came from. That is not
// incidental — it is half of 14 §6.2's overlapping validity. A request that
// obtained a credential before a rotation holds its own copy and finishes with
// it, no matter what the cache does in the meantime, so "the old key remains
// valid until no in-flight request depends on it" needs no reference counting,
// no lock held across a provider call, and no way to get it wrong.
type Credential struct {
	// account is what this credential authenticates, checked on every Reveal.
	account Account

	// value is the secret. It is never returned except through Reveal and never
	// rendered by anything in this file.
	value string

	// version is the custodian's own version identifier, when it has one — a
	// vault secret version, a KMS key id. Empty for custodians with no version
	// concept (EnvStore, FileStore), where Fingerprint is the substitute.
	//
	// It is carried because "did the rotation land on every instance?" is the
	// operational question 14 §6.2's zero-downtime rotation creates, and it is
	// unanswerable without a non-secret identity for the value in hand.
	version string

	// fetchedAt, staleAt and deadAt are stamped by the cache, not by the Store.
	// A credential a Store just built has no lifetime — see IsStale.
	fetchedAt time.Time
	staleAt   time.Time
	deadAt    time.Time
}

// NewCredential binds a fetched secret to the account it belongs to.
//
// It is the only constructor, and it is exported for exactly one reason: a vault
// Store lives in another package (see the Store seam) and must be able to
// produce a Credential without this package exporting a settable value field.
//
// The value parameter is an ordinary string, which is unavoidable — the secret
// has to arrive from somewhere — but it is the last time it is one. Callers
// should not retain it.
func NewCredential(a Account, value, version string) Credential {
	return Credential{account: a, value: value, version: version}
}

// withLifetime returns a copy stamped with the cache's staleness horizons. It is
// unexported because a lifetime is the cache's claim about a credential, not the
// custodian's, and letting a Store assert one would let a misbehaving custodian
// extend its own credentials past Policy.MaxStaleness.
func (c Credential) withLifetime(fetchedAt, staleAt, deadAt time.Time) Credential {
	c.fetchedAt = fetchedAt
	c.staleAt = staleAt
	c.deadAt = deadAt
	return c
}

// Reveal returns the secret, and requires the caller to name the account they
// intend to authenticate.
//
// This is 14 §6.3's blast-radius containment made into a type error. The
// signature means an adapter cannot obtain a credential's value without stating
// which provider account it is about to call; if the two disagree it gets
// ErrAccountMismatch and an empty string, not a key. Handing provider A's key to
// provider B is still possible — nothing can stop a caller that writes
// `cred.Reveal(cred.Account())` — but it can no longer happen by accident, and
// the deliberate version is a single grep away.
//
// The returned string is an ordinary, freely-copyable secret. It should be used
// immediately (a header value, a client constructor) and not stored, embedded in
// a struct, or put anywhere a formatter might reach it.
func (c Credential) Reveal(a Account) (string, error) {
	if c.value == "" {
		return "", fmt.Errorf("secrets: %s: %w", c.account, ErrNoCredential)
	}
	if a != c.account {
		// Deliberately does not name the credential's own account in the message:
		// the caller already knows what it asked for, and echoing the mismatch
		// pair into an error that will be logged spreads one account's name into
		// another provider's log context for no diagnostic gain.
		return "", fmt.Errorf("secrets: asked for %s: %w", a, ErrAccountMismatch)
	}
	return c.value, nil
}

// Account returns the provider account this credential is bound to.
func (c Credential) Account() Account { return c.account }

// Version returns the custodian's version identifier, or "" if it has none.
func (c Credential) Version() string { return c.version }

// FetchedAt returns when the cache obtained this credential. Zero for a
// credential a Store just built and the cache has not stamped.
func (c Credential) FetchedAt() time.Time { return c.fetchedAt }

// IsZero reports whether this is the empty Credential — no account, no value.
func (c Credential) IsZero() bool { return c.value == "" && c.account.IsZero() }

// IsStale reports whether the credential is past its soft horizon (Policy.TTL).
//
// A stale credential is STILL SERVED — that is the entire content of "staleness
// is not absence" — so this is not a usability check. It exists so the call site
// can append the 04 §9.5 degradation record and emit the staleness metric §9.7
// requires, which is the difference between a gateway that quietly survives a
// custodian outage and one that quietly survives it until it doesn't.
//
// A credential with no stamped lifetime (one a Store built, never cached) is
// never stale: nobody made a claim about its lifetime, and inventing "stale" for
// it would make the fresh result of a direct Store.Fetch report as degraded.
func (c Credential) IsStale(now time.Time) bool {
	return !c.staleAt.IsZero() && now.After(c.staleAt)
}

// IsUsable reports whether the credential may still be served: it has a value
// and has not passed its hard horizon (Policy.MaxStaleness).
func (c Credential) IsUsable(now time.Time) bool {
	if c.value == "" {
		return false
	}
	return c.deadAt.IsZero() || !now.After(c.deadAt)
}

// Age returns how long ago the credential was fetched. Zero for an unstamped
// credential.
func (c Credential) Age(now time.Time) time.Duration {
	if c.fetchedAt.IsZero() {
		return 0
	}
	return now.Sub(c.fetchedAt)
}

// Fingerprint returns a short, stable, non-reversible identity for the secret:
// "sha256:" plus the first 12 hex characters of its SHA-256.
//
// Publishing a digest of a secret deserves an argument rather than a shrug, so:
// the thing it buys is the only cheap answer to 14 §6.2's operational question —
// "has this rotation reached every instance?" — which otherwise requires either
// trusting a custodian version the shipped stores do not have, or comparing the
// keys themselves, which is the thing we are trying never to do. Two instances
// print two fingerprints and an operator can see the fleet converge.
//
// The thing it risks is a confirmation oracle: anyone who can see the
// fingerprint can test a guessed key against it offline. That risk is a function
// of the secret's entropy, and the only secrets this type ever holds are
// provider API keys, which are high-entropy random strings by construction — a
// guessing attack against one is not made meaningfully cheaper by 48 bits of
// confirmation. The calculus would invert for a low-entropy secret (a password,
// a PIN), so: this type must never hold one. That is a real constraint on future
// use of this package, stated here because it is where it is load-bearing.
//
// The "sha256:" prefix is not decoration. It makes the string unmistakably not a
// key to a human skimming a log, which matters because the fingerprint is the
// one credential-derived value that is allowed out.
func (c Credential) Fingerprint() string {
	if c.value == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(c.value))
	return "sha256:" + hex.EncodeToString(sum[:])[:fingerprintHexLen]
}

// redacted is the single rendering every output path funnels through, so there
// is exactly one string in this package that a formatting change could get
// wrong.
func (c Credential) redacted() string {
	if c.IsZero() {
		return "Credential(<unset>)"
	}
	s := "Credential(" + c.account.String()
	if c.version != "" {
		s += " v=" + c.version
	}
	if fp := c.Fingerprint(); fp != "" {
		s += " " + fp
	}
	return s + " REDACTED)"
}

// String renders the credential without its value.
func (c Credential) String() string { return c.redacted() }

// GoString renders the credential without its value under %#v.
//
// This one is easy to omit and is a genuine leak: Go's default %#v prints
// unexported fields, so a struct-with-a-secret-field that implements String but
// not GoString leaks the moment somebody debugs with %#v. Format below already
// intercepts %#v, so this method is redundant for fmt — it is kept because it is
// the method a reader looks for, and because a future removal of Format should
// not silently reopen the hole.
func (c Credential) GoString() string { return c.redacted() }

// Format renders the credential identically under EVERY verb.
//
// Implementing fmt.Formatter rather than only fmt.Stringer is the difference
// between covering %v/%s and covering everything: %q, %x, %X, %#v and %+v all
// bypass Stringer and would otherwise reach the struct's fields directly. The
// verb is ignored on purpose — "there is no verb that prints this value" is a
// stronger and much more auditable guarantee than a switch listing the verbs
// somebody remembered, and the failure mode of the switch is a leak.
//
// The write error is discarded because a formatter has nowhere to report one,
// and because failing to write a redaction placeholder cannot leak anything.
func (c Credential) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, c.redacted())
}

// LogValue is the slog rendering: the account, the version and the fingerprint,
// never the value.
//
// It is a group rather than a bare string so the fields are queryable — 13 §2's
// per-request log is only useful if you can filter on it, and "which instances
// are still on the old fingerprint" is a query, not a substring search.
//
// obs.NewLogger's ReplaceAttr already redacts attributes named "api_key",
// "secret" and friends. This is not redundant with it: that backstop keys off the
// ATTRIBUTE NAME and so misses `slog.Any("provider_auth", cred)`, while this one
// keys off the VALUE'S TYPE and cannot be routed around by naming the field
// something innocuous. 14 §6.5 asks for the structural one; the name-based filter
// is the second layer.
func (c Credential) LogValue() slog.Value {
	if c.IsZero() {
		return slog.StringValue("<unset>")
	}
	return slog.GroupValue(
		slog.String("account", c.account.String()),
		slog.String("version", c.version),
		slog.String("fingerprint", c.Fingerprint()),
	)
}

// MarshalJSON renders the redacted string, so a Credential reached through
// json.Marshal — a response body, a debug dump, an error payload — emits a
// visible placeholder.
//
// The alternative was to return an error, which is superficially safer and is
// wrong: it converts somebody's logging mistake into a failed request or a
// dropped telemetry batch, and a leak-prevention control that causes outages is
// a control that gets removed. Redacting keeps the caller working while putting
// the mistake in plain sight in the output, which is the outcome that actually
// gets the code fixed.
//
// It marshals through encoding/json rather than wrapping the rendering in quotes
// by hand: Account.Validate constrains account names to a quote-free charset,
// but NewCredential does not run it, and a hand-built JSON string is one
// unvalidated account name away from emitting malformed output.
func (c Credential) MarshalJSON() ([]byte, error) {
	b, err := json.Marshal(c.redacted())
	if err != nil {
		return nil, fmt.Errorf("secrets: marshalling redacted credential: %w", err)
	}
	return b, nil
}

// MarshalText covers the encoders that prefer encoding.TextMarshaler — YAML,
// url.Values, and slog's handlers when a value is not a LogValuer. Same
// redaction, same reasoning as MarshalJSON.
func (c Credential) MarshalText() ([]byte, error) {
	return []byte(c.redacted()), nil
}
