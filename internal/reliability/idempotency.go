package reliability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Idempotency (05 §2.4, 11 §5).
//
// # What retry-safety actually means here
//
// 11 §5 opens with the reassuring fact that a completion call is essentially
// side-effect-free TO THE PROVIDER: no row is inserted, no charge is captured,
// no mail is sent. Re-issuing one produces at most another sampled generation.
// That is what makes retry and failover possible at all for this workload, and
// this design should be honest that it is trading on it — failover over a
// payments API would be a materially harder problem.
//
// But "side-effect-free to the provider" is not "side-effect-free to the
// gateway", and the three pieces of gateway state a naive retry corrupts are
// enumerated in 11 §5: a budget reservation held twice for one logical request, a
// second copy of overlapping content written to a caller's response body, and a
// cost record attributed per attempt where the billable unit is per request. All
// three are fixed by the same thing: a single key that ties every attempt of one
// logical request together, so reserve/reconcile, metering, and cache writes
// converge on one identity instead of one-per-attempt.
//
// # What internal/canonical does not yet carry
//
// canonical.Request has no idempotency-key field. Phase 1 deferred it
// deliberately, and this package therefore holds the key BESIDE the request
// rather than on it (see Plan.Idempotency). That works for the gateway's own
// retry and failover, which is Phase 3's scope, but it does not close the outer
// loop of 05 §2.4 — recognizing a CALLER's re-send and returning the recorded
// original rather than generating a second expensive answer. Closing that loop
// needs the key to survive as far as the response record, which is a change to
// the canonical contract. The exact additions are named in CanonicalGap below so
// the request is a code artifact rather than a paragraph in a report.

// CanonicalGap documents, for whoever owns internal/canonical, exactly what the
// idempotency story needs from the canonical contract. It is a constant rather
// than a comment so that it travels with the code that is blocked on it and shows
// up in a grep for the change.
//
// Required:
//
//  1. canonical.Request gains `IdempotencyKey string` (json:"-"), populated at
//     ingress from the `Idempotency-Key` header (05 §2.5). It must be json:"-"
//     because it is a transport-level property of the *submission*, not a
//     semantic field of the request, and including it in the body would make it
//     participate in the cache key (07 §4) — where it would drive the hit rate to
//     zero, since a distinct key per submission is the entire point.
//
//  2. canonical.GatewayMeta gains `IdempotencyKey string` (json:"idempotency_key,omitempty")
//     and `Replayed bool`. 05 §2.4 requires a replay to be byte-identical to the
//     original *including* the metadata block, so the block has to be able to say
//     that it is a replay; otherwise a replayed response silently misreports its
//     own latency and attempt trail as if the work had just happened.
//
//  3. A canonical error code for a key reused with a different body. Today the
//     closest fit is CodeInvalidRequest, which is correct in effect (the caller
//     must change something) but loses the one detail that makes it actionable —
//     that the KEY, not the body, is the problem. Because Code is a CLOSED
//     enumeration (05 §8.2), adding one is a breaking change and should be
//     weighed against simply carrying the distinction in Message; this design
//     takes the non-breaking option and returns CodeInvalidRequest.
const CanonicalGap = "canonical.Request.IdempotencyKey, canonical.GatewayMeta.{IdempotencyKey,Replayed}"

// IdemConfig configures the key space (05 §2.4).
type IdemConfig struct {
	// Retention is how long a settled outcome is replayable. 05 §2.4 sets the
	// contract default at 24 hours.
	Retention time.Duration `yaml:"retention"`

	// MaxKeyLength bounds a caller-supplied key. An unbounded key is an
	// unbounded map key and therefore a memory amplification vector from an
	// authenticated but hostile caller (14 §9).
	MaxKeyLength int `yaml:"max_key_length"`
}

func (c IdemConfig) withDefaults() IdemConfig {
	if c.Retention <= 0 {
		c.Retention = 24 * time.Hour
	}
	if c.MaxKeyLength <= 0 {
		c.MaxKeyLength = 255
	}
	return c
}

// IdemKey identifies one logical request across every attempt made to serve it.
//
// It is SCOPED to a principal because 05 §2.4 guarantees replay only for "the
// same principal": an unscoped key space would let one tenant's guessed key
// return another tenant's recorded answer, which is a cross-tenant data leak
// (14 §5) dressed as a cache hit.
type IdemKey struct {
	Scope string
	Value string

	// derived records that the gateway synthesized this key rather than the
	// caller supplying one. A derived key is safe for the gateway's INTERNAL
	// convergence (one reservation, one cost record per logical request) but must
	// never drive caller-facing replay: two independent callers legitimately
	// sending the identical request would collide, and the second would receive
	// the first's answer without ever having asked for that behavior.
	derived bool
}

// IsZero reports whether no key was established.
func (k IdemKey) IsZero() bool { return k.Value == "" }

// Derived reports whether the gateway synthesized the key.
func (k IdemKey) Derived() bool { return k.derived }

// String renders the scoped key for use as a store key.
func (k IdemKey) String() string { return k.Scope + "/" + k.Value }

// Attempt returns the per-attempt correlation id.
//
// Reservations, metering records, and telemetry for attempt N of one logical
// request need a stable, unique name (11 §5.1, 15 §2): the reservation protocol
// is reserve-then-settle per attempt while the BUDGET is reconciled once per key,
// and those two scopes need different identifiers or a failover's second
// reservation overwrites the first one's settlement.
func (k IdemKey) Attempt(n int) string { return k.String() + "#" + strconv.Itoa(n) }

// NewIdemKey validates a caller-supplied idempotency key.
func NewIdemKey(cfg IdemConfig, scope, raw string) (IdemKey, error) {
	cfg = cfg.withDefaults()
	if raw == "" {
		return IdemKey{}, fmt.Errorf("reliability: idempotency key must not be empty")
	}
	if len(raw) > cfg.MaxKeyLength {
		return IdemKey{}, fmt.Errorf("reliability: idempotency key exceeds %d bytes", cfg.MaxKeyLength)
	}
	for i := 0; i < len(raw); i++ {
		// Printable ASCII only. The key reaches log lines, store keys, and
		// telemetry dimensions; a control character or a newline in any of those
		// is a log-injection primitive (14 §7), and rejecting at the door is
		// cheaper than escaping at every sink.
		if raw[i] < 0x21 || raw[i] > 0x7e {
			return IdemKey{}, fmt.Errorf("reliability: idempotency key must be printable ASCII without spaces")
		}
	}
	return IdemKey{Scope: scope, Value: raw}, nil
}

// DeriveIdemKey synthesizes a key from the request itself, for callers that did not
// supply one.
//
// The gateway needs SOME single identity per logical request even when the caller
// declined to provide one, because reserve/reconcile and per-attempt metering are
// keyed on it (11 §5.1) and a failover with no key double-counts the budget. A
// fingerprint of the canonical request is that identity: deterministic, requires
// nothing of the caller, and identical across the attempts of one request because
// the request does not change between them.
//
// It is marked derived, and Ledger refuses to replay a derived key — see IdemKey.derived.
func DeriveIdemKey(scope string, req *canonical.Request) IdemKey {
	return IdemKey{Scope: scope, Value: Fingerprint(req), derived: true}
}

// Fingerprint is a stable content hash of a canonical request.
//
// It is used for two different jobs and both need the same value: as the derived
// key above, and as the conflict guard below. A caller that reuses a key with a
// different body has made a mistake that must be reported, not silently answered
// from the first body's result — that failure mode returns a confidently wrong
// answer, which for infrastructure is worse than an error.
func Fingerprint(req *canonical.Request) string {
	if req == nil {
		return ""
	}
	h := sha256.New()
	// Marshaling the canonical form rather than hashing selected fields is
	// deliberate: a hand-picked field list silently stops covering a field the
	// moment canonical.Request grows one, and the failure mode of that omission is
	// two materially different requests fingerprinting identically.
	if body, err := json.Marshal(req); err == nil {
		h.Write(body)
	} else {
		// A request that cannot be marshaled cannot be fingerprinted either.
		// Returning a unique-per-call value would be worse than returning a
		// constant: it would make every attempt of one request a different logical
		// request. The constant makes the failure loud instead of subtle.
		return "unfingerprintable"
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// LedgerState is the verdict on one submission.
type LedgerState string

const (
	// LedgerFresh means this is the first submission of the key; proceed.
	LedgerFresh LedgerState = "fresh"

	// LedgerInFlight means another submission of the same key is being served
	// right now. Executing concurrently would produce two generations and two
	// charges for one logical request — the exact double-spend 11 §5 forbids.
	LedgerInFlight LedgerState = "in_flight"

	// LedgerReplay means the key has a recorded terminal outcome; return it.
	LedgerReplay LedgerState = "replay"

	// LedgerConflict means the key was reused with a different request body.
	LedgerConflict LedgerState = "conflict"
)

// Record is the terminal outcome stored against a key.
type Record struct {
	Fingerprint string
	Response    *canonical.Response
	Err         *canonical.Error
	Attempts    []canonical.Attempt
	StoredAt    time.Time
}

// Ledger records which logical requests are in flight and which have settled.
//
// It is an interface for the same reason limiter.Store is: a single-instance
// deployment and the test suite need a working implementation with no external
// dependency, and a fleet needs a shared one. The shared implementation is
// deliberately NOT in this package — 05 §2.4's 24-hour replay of a full canonical
// response is a durable-record concern that belongs with the exact-match cache
// tier (07-cache-design, Phase 5), which already owns "store a canonical response
// under a derived key in the Redis-class store". Building a second such store
// here would be two stores with one job.
type Ledger interface {
	// Begin claims the key for this submission.
	Begin(ctx context.Context, k IdemKey, fingerprint string, now time.Time) (LedgerState, *Record, error)

	// Settle records the terminal outcome, releasing the in-flight claim.
	Settle(ctx context.Context, k IdemKey, rec Record) error

	// Abandon releases the in-flight claim without recording an outcome, for a
	// request that was cancelled before producing one. Without it a client
	// disconnect would pin the key as permanently in-flight and the caller's own
	// retry — the case 05 §2.4 exists for — would be refused.
	Abandon(ctx context.Context, k IdemKey) error
}

// MemoryLedger is an in-process Ledger.
type MemoryLedger struct {
	cfg IdemConfig

	mu       sync.Mutex
	inFlight map[string]string // scoped key -> fingerprint
	settled  map[string]Record
}

// NewMemoryLedger builds an in-process ledger.
func NewMemoryLedger(cfg IdemConfig) *MemoryLedger {
	return &MemoryLedger{
		cfg:      cfg.withDefaults(),
		inFlight: make(map[string]string),
		settled:  make(map[string]Record),
	}
}

// Begin implements Ledger.
func (l *MemoryLedger) Begin(_ context.Context, k IdemKey, fingerprint string, now time.Time) (LedgerState, *Record, error) {
	if k.IsZero() {
		return LedgerFresh, nil, nil
	}
	id := k.String()

	l.mu.Lock()
	defer l.mu.Unlock()
	l.expireLocked(now)

	if rec, ok := l.settled[id]; ok {
		if rec.Fingerprint != fingerprint {
			return LedgerConflict, nil, nil
		}
		if k.derived {
			// A derived key is the gateway's internal identity, not a caller
			// promise (IdemKey.derived). Replaying on it would answer an independent
			// caller's identical request with someone else's recorded result.
			return LedgerFresh, nil, nil
		}
		return LedgerReplay, &rec, nil
	}
	if fp, ok := l.inFlight[id]; ok {
		if fp != fingerprint {
			return LedgerConflict, nil, nil
		}
		if k.derived {
			// Two identical requests in flight at once is ordinary concurrency,
			// not a duplicate submission. Serializing them on a synthesized key
			// would convert legitimate parallel traffic into a queue.
			return LedgerFresh, nil, nil
		}
		return LedgerInFlight, nil, nil
	}

	l.inFlight[id] = fingerprint
	return LedgerFresh, nil, nil
}

// Settle implements Ledger.
func (l *MemoryLedger) Settle(_ context.Context, k IdemKey, rec Record) error {
	if k.IsZero() {
		return nil
	}
	if rec.StoredAt.IsZero() {
		rec.StoredAt = time.Now()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inFlight, k.String())
	l.settled[k.String()] = rec
	return nil
}

// Abandon implements Ledger.
func (l *MemoryLedger) Abandon(_ context.Context, k IdemKey) error {
	if k.IsZero() {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.inFlight, k.String())
	return nil
}

// expireLocked drops records past the retention window.
//
// It runs on the read path rather than on a timer because the map is only ever
// consulted here: a sweeper goroutine would add a lifecycle to manage in exchange
// for reclaiming memory a few milliseconds sooner.
func (l *MemoryLedger) expireLocked(now time.Time) {
	for id, rec := range l.settled {
		if now.Sub(rec.StoredAt) > l.cfg.Retention {
			delete(l.settled, id)
		}
	}
}

// ConflictError is the normalized error for a key reused with a different body.
//
// It is CodeInvalidRequest and not a new code by deliberate choice — see
// CanonicalGap item 3: Code is a closed enumeration and growing it is a breaking
// change, so the distinction rides in the message where it costs nothing.
func ConflictError(k IdemKey) *canonical.Error {
	return canonical.Newf(canonical.CodeInvalidRequest,
		"idempotency key %q was already used for a different request body", k.Value)
}

// InFlightError is the normalized error for a duplicate submission racing the
// original.
//
// It is retryable with a hint, because the correct caller action is precisely to
// come back: the original submission is being served and its recorded outcome
// will be replayable in moments. Returning a non-retryable error here would push
// the caller into re-submitting under a NEW key, which is the double-spend the
// key existed to prevent.
func InFlightError(k IdemKey) *canonical.Error {
	return canonical.Newf(canonical.CodeRateLimited,
		"a request with idempotency key %q is already in flight", k.Value).WithRetryAfter(1000)
}
