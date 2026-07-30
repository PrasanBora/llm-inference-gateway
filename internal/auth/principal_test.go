package auth

import (
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func testStore(t *testing.T) *StaticStore {
	t.Helper()
	return NewStaticStore([]KeyRecord{
		{
			KeyHash: HashKey("good-key"),
			Principal: Principal{
				Team: "payments", Product: "checkout-copilot", Environment: "production",
				KeyID: "k1", Scopes: []string{"chat:write"},
			},
		},
		{
			KeyHash:   HashKey("revoked-key"),
			Principal: Principal{Team: "t", Product: "p", Environment: "e", KeyID: "k2"},
			Revoked:   true,
		},
		{
			KeyHash:   HashKey("expired-key"),
			Principal: Principal{Team: "t", Product: "p", Environment: "e", KeyID: "k3"},
			ExpiresAt: time.Now().Add(-time.Hour),
		},
	})
}

func TestAuthenticateResolvesPrincipal(t *testing.T) {
	a := NewAuthenticator(testStore(t))

	p, err := a.Authenticate("Bearer good-key")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.Team != "payments" || p.Product != "checkout-copilot" || p.Environment != "production" {
		t.Errorf("principal = %+v", p)
	}
	if p.Attribution() != "payments/checkout-copilot/production" {
		t.Errorf("attribution = %q", p.Attribution())
	}
	if !p.HasScope("chat:write") || p.HasScope("admin") {
		t.Errorf("scopes = %v", p.Scopes)
	}
}

// The scheme is matched case-insensitively per RFC 7235, but nothing else is
// relaxed.
func TestAuthenticateAcceptsAnyBearerCasing(t *testing.T) {
	a := NewAuthenticator(testStore(t))
	for _, header := range []string{"Bearer good-key", "bearer good-key", "BEARER good-key"} {
		if _, err := a.Authenticate(header); err != nil {
			t.Errorf("%q was rejected: %v", header, err)
		}
	}
}

// Every failure mode must be indistinguishable, so key-probing yields no
// information about which condition applied (05 §3, 14-security).
func TestAllAuthenticationFailuresAreIndistinguishable(t *testing.T) {
	a := NewAuthenticator(testStore(t))

	headers := map[string]string{
		"missing":          "",
		"wrong scheme":     "Basic abc",
		"bearer no token":  "Bearer ",
		"bearer only":      "Bearer",
		"unknown key":      "Bearer nope",
		"revoked key":      "Bearer revoked-key",
		"expired key":      "Bearer expired-key",
		"whitespace token": "Bearer    ",
	}

	var seen []*canonical.Error
	for name, h := range headers {
		p, err := a.Authenticate(h)
		if err == nil {
			t.Fatalf("%s: expected rejection, got principal %+v", name, p)
		}
		if err.Code != canonical.CodeUnauthenticated {
			t.Errorf("%s: code = %q, want unauthenticated", name, err.Code)
		}
		if err.Status != 401 {
			t.Errorf("%s: status = %d, want 401", name, err.Status)
		}
		if err.Retryable {
			t.Errorf("%s: an auth failure must not be retryable", name)
		}
		seen = append(seen, err)
	}

	// The messages must all be identical — a different message per condition
	// is exactly the information leak this rule exists to prevent.
	for i := 1; i < len(seen); i++ {
		if seen[i].Message != seen[0].Message {
			t.Errorf("rejection messages differ: %q vs %q — key-probing could "+
				"distinguish conditions", seen[i].Message, seen[0].Message)
		}
	}
}

// The store holds only a hash, so a dump of it does not yield usable
// credentials (14 §6).
func TestStoreHoldsNoPlaintextKey(t *testing.T) {
	const key = "super-secret-key"
	rec := KeyRecord{KeyHash: HashKey(key), Principal: Principal{Team: "t"}}

	if rec.KeyHash == key {
		t.Fatal("the record stores the plaintext key")
	}
	if len(rec.KeyHash) != 64 {
		t.Errorf("key hash length = %d, want 64 hex chars of SHA-256", len(rec.KeyHash))
	}
	if HashKey(key) != HashKey(key) {
		t.Error("HashKey is not deterministic")
	}
	if HashKey(key) == HashKey(key+"x") {
		t.Error("HashKey collides on distinct inputs")
	}
}

func TestExpiryIsHonoredOnlyWhenSet(t *testing.T) {
	store := NewStaticStore([]KeyRecord{
		{
			KeyHash:   HashKey("valid-future"),
			Principal: Principal{Team: "t", Product: "p", Environment: "e"},
			ExpiresAt: time.Now().Add(time.Hour),
		},
		{
			// A zero ExpiresAt means "no expiry", not "expired at the epoch".
			KeyHash:   HashKey("no-expiry"),
			Principal: Principal{Team: "t", Product: "p", Environment: "e"},
		},
	})
	a := NewAuthenticator(store)

	if _, err := a.Authenticate("Bearer valid-future"); err != nil {
		t.Errorf("a key expiring in the future was rejected: %v", err)
	}
	if _, err := a.Authenticate("Bearer no-expiry"); err != nil {
		t.Errorf("a key with no expiry was rejected: %v", err)
	}
}
