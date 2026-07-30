package reliability

import (
	"context"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func sampleRequest(text string) *canonical.Request {
	return &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent(text)}},
	}
}

func TestIdemKeyValidation(t *testing.T) {
	cfg := IdemConfig{}
	if _, err := NewIdemKey(cfg, "team-a", ""); err == nil {
		t.Error("an empty key must be rejected")
	}
	if _, err := NewIdemKey(cfg, "team-a", "abc def"); err == nil {
		t.Error("a key with a space reaches log lines and store keys unescaped")
	}
	if _, err := NewIdemKey(cfg, "team-a", "abc\ndef"); err == nil {
		t.Error("a newline in a key is a log-injection primitive (14 §7)")
	}
	k, err := NewIdemKey(cfg, "team-a", "6f9619ff-8b86-d011-b42d-00cf4fc964ff")
	if err != nil {
		t.Fatalf("a UUID must be accepted: %v", err)
	}
	if k.Derived() {
		t.Error("a caller-supplied key is not derived")
	}
}

// TestKeysAreScopedToThePrincipal guards the cross-tenant hole: 05 §2.4 promises
// replay only for the same principal, so an unscoped key space would let one tenant
// guess a key and be handed another's recorded answer.
func TestKeysAreScopedToThePrincipal(t *testing.T) {
	a, _ := NewIdemKey(IdemConfig{}, "team-a", "shared-key")
	b, _ := NewIdemKey(IdemConfig{}, "team-b", "shared-key")
	if a.String() == b.String() {
		t.Fatal("the same key string under two principals must not collide")
	}

	ledger := NewMemoryLedger(IdemConfig{})
	fp := Fingerprint(sampleRequest("hi"))
	now := time.Now()
	if _, _, err := ledger.Begin(context.Background(), a, fp, now); err != nil {
		t.Fatal(err)
	}
	_ = ledger.Settle(context.Background(), a, Record{Fingerprint: fp, StoredAt: now})

	state, _, err := ledger.Begin(context.Background(), b, fp, now)
	if err != nil {
		t.Fatal(err)
	}
	if state != LedgerFresh {
		t.Fatalf("state = %s for a different principal, want fresh", state)
	}
}

func TestLedgerReplaysASettledOutcome(t *testing.T) {
	ledger := NewMemoryLedger(IdemConfig{})
	k, _ := NewIdemKey(IdemConfig{}, "team-a", "key-1")
	req := sampleRequest("what is the capital of Australia?")
	fp := Fingerprint(req)
	now := time.Now()

	state, _, err := ledger.Begin(context.Background(), k, fp, now)
	if err != nil || state != LedgerFresh {
		t.Fatalf("first submission = %s, %v; want fresh", state, err)
	}

	// A duplicate arriving while the original is still being served must not
	// execute: two generations and two charges for one logical request is the
	// double-spend of 11 §5.
	state, _, _ = ledger.Begin(context.Background(), k, fp, now)
	if state != LedgerInFlight {
		t.Fatalf("concurrent duplicate = %s, want in_flight", state)
	}

	resp := &canonical.Response{ID: "resp-1"}
	_ = ledger.Settle(context.Background(), k, Record{Fingerprint: fp, Response: resp, StoredAt: now})

	state, rec, _ := ledger.Begin(context.Background(), k, fp, now)
	if state != LedgerReplay || rec == nil || rec.Response != resp {
		t.Fatalf("replay = %s, %v; want the recorded original", state, rec)
	}
}

// TestKeyReuseWithADifferentBodyIsAConflict: silently answering from the first
// body's result returns a confidently wrong answer, which for infrastructure is
// worse than an error.
func TestKeyReuseWithADifferentBodyIsAConflict(t *testing.T) {
	ledger := NewMemoryLedger(IdemConfig{})
	k, _ := NewIdemKey(IdemConfig{}, "team-a", "key-1")
	now := time.Now()

	first := Fingerprint(sampleRequest("question one"))
	second := Fingerprint(sampleRequest("question two"))
	if first == second {
		t.Fatal("two different requests must fingerprint differently")
	}

	_, _, _ = ledger.Begin(context.Background(), k, first, now)
	state, _, _ := ledger.Begin(context.Background(), k, second, now)
	if state != LedgerConflict {
		t.Fatalf("state = %s, want conflict", state)
	}
	mustCode(t, ConflictError(k), canonical.CodeInvalidRequest)
}

// TestDerivedKeysNeverDriveCallerFacingReplay: a synthesized key is the gateway's
// internal identity for reserve/reconcile, not a caller promise. Replaying on it
// would answer one caller's request with another's recorded result purely because
// the two requests happened to be identical.
func TestDerivedKeysNeverDriveCallerFacingReplay(t *testing.T) {
	ledger := NewMemoryLedger(IdemConfig{})
	req := sampleRequest("identical prompt")
	k := DeriveIdemKey("team-a", req)
	if !k.Derived() {
		t.Fatal("DeriveIdemKey must mark the key derived")
	}
	fp := Fingerprint(req)
	now := time.Now()

	_, _, _ = ledger.Begin(context.Background(), k, fp, now)
	_ = ledger.Settle(context.Background(), k, Record{Fingerprint: fp,
		Response: &canonical.Response{ID: "first"}, StoredAt: now})

	state, rec, _ := ledger.Begin(context.Background(), k, fp, now)
	if state != LedgerFresh || rec != nil {
		t.Fatalf("state = %s, rec = %v; a derived key must not replay", state, rec)
	}
}

func TestAbandonReleasesAnInFlightClaim(t *testing.T) {
	ledger := NewMemoryLedger(IdemConfig{})
	k, _ := NewIdemKey(IdemConfig{}, "team-a", "key-1")
	fp := Fingerprint(sampleRequest("hi"))
	now := time.Now()

	_, _, _ = ledger.Begin(context.Background(), k, fp, now)
	_ = ledger.Abandon(context.Background(), k)

	state, _, _ := ledger.Begin(context.Background(), k, fp, now)
	if state != LedgerFresh {
		t.Fatalf("state = %s, want fresh: a client disconnect must not pin the key "+
			"in-flight forever and refuse the caller's own retry", state)
	}
}

func TestSettledOutcomesExpire(t *testing.T) {
	cfg := IdemConfig{Retention: time.Hour}
	ledger := NewMemoryLedger(cfg)
	k, _ := NewIdemKey(cfg, "team-a", "key-1")
	fp := Fingerprint(sampleRequest("hi"))
	start := time.Now()

	_, _, _ = ledger.Begin(context.Background(), k, fp, start)
	_ = ledger.Settle(context.Background(), k, Record{Fingerprint: fp, StoredAt: start})

	state, _, _ := ledger.Begin(context.Background(), k, fp, start.Add(2*time.Hour))
	if state != LedgerFresh {
		t.Fatalf("state = %s past the retention window, want fresh", state)
	}
}

func TestAttemptIdsAreUniquePerAttempt(t *testing.T) {
	k, _ := NewIdemKey(IdemConfig{}, "team-a", "key-1")
	if k.Attempt(0) == k.Attempt(1) {
		t.Fatal("per-attempt reservation ids must differ, or a failover's second " +
			"reservation overwrites the first one's settlement")
	}
	if k.Attempt(0) == k.String() {
		t.Fatal("the per-attempt id must be distinguishable from the request-scoped key")
	}
}
