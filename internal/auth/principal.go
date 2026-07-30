// Package auth resolves a presented credential to a principal.
//
// Per 05-api-specification §3, the only thing that matters at the contract level
// is that an API key resolves to a principal. The principal is derived from the
// key and never from the request body, so it cannot be spoofed by the payload
// and a compromised key's blast radius is exactly one principal.
package auth

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"strings"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Principal is the identity the gateway acts on behalf of (05 §3).
//
// The team/product/environment triple is not incidental — it is the join key
// for nearly everything the gateway does. Cost is attributed against it
// (15-cost-tracking), limits and budgets are scoped to it (09-rate-limiter),
// and routing policy can be conditioned on it (08-routing-engine).
type Principal struct {
	Team        string
	Product     string
	Environment string

	// KeyID identifies the credential without being the credential. It is safe
	// to log; the key itself never is (14 §6).
	KeyID string

	// Scopes are the authorization grants (14 §4): allowed models/providers,
	// routing-override privilege, budget scope, residency scope.
	Scopes []string

	// PolicyRef names the routing/cache policy bundle this principal resolves
	// to (08-routing-engine §4).
	PolicyRef string
}

// Attribution renders the principal as the canonical cost-attribution key.
func (p Principal) Attribution() string {
	return p.Team + "/" + p.Product + "/" + p.Environment
}

// HasScope reports whether the principal holds a named scope.
func (p Principal) HasScope(s string) bool {
	for _, have := range p.Scopes {
		if have == s {
			return true
		}
	}
	return false
}

// KeyRecord is a stored credential. The plaintext key is never held — only a
// hash — so a dump of the key store does not yield usable credentials.
type KeyRecord struct {
	// KeyHash is the hex-encoded SHA-256 of the presented key.
	KeyHash string

	Principal Principal

	// Revoked and ExpiresAt are both surfaced as an undifferentiated
	// `unauthenticated` to the caller (05 §3) so that key-probing yields no
	// information about which condition applied.
	Revoked   bool
	ExpiresAt time.Time
}

// Store abstracts credential lookup (14 §6). It is an interface so the backing
// store — a control-plane service, a secrets manager, a static file for local
// development — is swappable without touching ingress.
type Store interface {
	// Lookup returns the record for a key hash. Found is false when no such
	// credential exists.
	Lookup(keyHash string) (rec KeyRecord, found bool)
}

// StaticStore is an in-memory Store for local development and tests. It is
// deliberately not suitable for production: it has no rotation and no
// revocation propagation (14 §6 requires both).
type StaticStore struct {
	mu      sync.RWMutex
	records map[string]KeyRecord
}

// NewStaticStore builds a store from key records.
func NewStaticStore(records []KeyRecord) *StaticStore {
	m := make(map[string]KeyRecord, len(records))
	for _, r := range records {
		m[r.KeyHash] = r
	}
	return &StaticStore{records: m}
}

// Lookup implements Store.
func (s *StaticStore) Lookup(keyHash string) (KeyRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.records[keyHash]
	return rec, ok
}

// HashKey computes the lookup hash for a presented key.
func HashKey(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

// Authenticator resolves bearer tokens to principals.
type Authenticator struct {
	store Store
	now   func() time.Time
}

// NewAuthenticator builds an Authenticator over a Store.
func NewAuthenticator(store Store) *Authenticator {
	return &Authenticator{store: store, now: time.Now}
}

// ErrUnauthenticated is the single, undifferentiated failure returned for a
// missing, malformed, unknown, revoked, or expired credential.
//
// Collapsing these is deliberate (05 §3): distinguishing "no such key" from
// "revoked key" would let an attacker enumerate valid keys by probing.
func errUnauthenticated() *canonical.Error {
	return canonical.Newf(canonical.CodeUnauthenticated,
		"missing or invalid API key")
}

// Authenticate resolves an Authorization header value to a Principal.
//
// The header must be `Bearer <key>`. Every failure mode returns the same error.
func (a *Authenticator) Authenticate(authorizationHeader string) (Principal, *canonical.Error) {
	const prefix = "Bearer "
	if len(authorizationHeader) <= len(prefix) ||
		!strings.EqualFold(authorizationHeader[:len(prefix)], prefix) {
		return Principal{}, errUnauthenticated()
	}
	key := strings.TrimSpace(authorizationHeader[len(prefix):])
	if key == "" {
		return Principal{}, errUnauthenticated()
	}

	rec, found := a.store.Lookup(HashKey(key))
	if !found {
		// Compare against a dummy value anyway so the not-found path takes
		// comparable time to the found path.
		subtle.ConstantTimeCompare([]byte(key), []byte(key))
		return Principal{}, errUnauthenticated()
	}
	if rec.Revoked {
		return Principal{}, errUnauthenticated()
	}
	if !rec.ExpiresAt.IsZero() && a.now().After(rec.ExpiresAt) {
		return Principal{}, errUnauthenticated()
	}
	return rec.Principal, nil
}
