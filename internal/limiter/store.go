package limiter

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

// ErrStoreUnavailable marks a failure to reach or use the shared store.
//
// It is a distinct sentinel because it is the trigger for the split failure mode
// of ADR-0013: this is the error that decides whether a request is admitted
// under a degraded local bucket or rejected to protect a spend ceiling. Every
// other error from a Store is a programming fault (a duplicate reservation id, a
// malformed meter) and must NOT reach that decision path, because taking a
// degradation posture over a bug hides the bug.
var ErrStoreUnavailable = errors.New("limiter: shared store unavailable")

// ErrDuplicateReservation is returned when an admission reuses a live
// reservation id. Reservation ids must be unique or settlement would credit the
// wrong hold.
var ErrDuplicateReservation = errors.New("limiter: reservation id already live")

// MeterKind selects the algorithm a meter is enforced with (09 §4.2).
type MeterKind string

const (
	// MeterBucket is a token bucket with lazy refill — every hot-path meter
	// (bucket.go).
	MeterBucket MeterKind = "bucket"

	// MeterWindow is a calendar-aligned fixed window — daily and monthly
	// budgets (window.go).
	MeterWindow MeterKind = "window"

	// MeterGauge is an in-flight count, not a flow: it does not refill and does
	// not reset, it is released when the request that took the slot finishes
	// (09 §2.1, concurrency).
	MeterGauge MeterKind = "gauge"
)

// MeterSpec is everything the store needs to enforce one meter.
//
// The spec travels WITH the operation rather than living in the store, and this
// is deliberate: policy is an in-process config snapshot (ADR-0014), so shipping
// it down means a limit change takes effect on the next request without a
// migration, a backfill, or a window where the store and the fleet disagree
// about what the ceiling is. The store holds only the mutable counter.
type MeterSpec struct {
	Key  string
	Kind MeterKind

	// Capacity is the token bucket's B, the window's allowance, or the gauge's
	// maximum in-flight count.
	Capacity int64

	// Refill and RefillWindow express the bucket's sustained rate R as an
	// integer allowance per interval, never a float rate — see bucket.go on why
	// money and floats do not mix. Unused by windows and gauges.
	Refill       int64
	RefillWindow time.Duration

	// ResetNanos is the instant the current calendar period ends, computed by
	// the caller so the store needs no calendar knowledge (window.go).
	ResetNanos int64

	// Rollover and RolloverCap carry unused allowance into the next period
	// (09 §6.3). Windows only.
	Rollover    bool
	RolloverCap int64
}

// MeterCharge is one meter's participation in an admission.
type MeterCharge struct {
	Meter MeterSpec

	// Amount is the units to reserve now — the ESTIMATE, not the truth
	// (09 §3.1).
	Amount int64

	// MinLevel is headroom this caller may not consume: the floor a
	// higher-priority class holds in a shared burst pool (09 §9.2). Zero for an
	// ordinary limit.
	MinLevel int64

	// ReleaseOnSettle marks a hold that is never converted into consumption — a
	// concurrency slot. Settling such a meter always refunds the whole hold,
	// whatever the request ended up consuming.
	ReleaseOnSettle bool

	// Overdraft admits regardless of available level, letting the meter go
	// negative and reporting the breach instead of rejecting it.
	//
	// This is how a SOFT limit is enforced (09 §6.2): it is a warning threshold,
	// not a wall, so the request is admitted and the overage is RECORDED. Making
	// that a property of the charge rather than of the caller matters, because the
	// alternative — leaving soft limits out of the atomic admission and counting
	// them afterwards — would mean the soft counter and the hard counter observe
	// different traffic and the "you are at 80%" signal drifts away from the wall
	// it is warning about.
	//
	// It is also how ActionDegrade works: the request proceeds, and the cost-tier
	// ceiling handed to routing is what actually reduces spend.
	Overdraft bool
}

// AdmitOp is a complete admission request: the entire limit-matrix column for
// one request, evaluated in one atomic operation.
//
// Batching every check into one call is the single most important fast-path
// optimization in the design (09 §10): a request touches the key, team, product,
// environment, account, and global meters across several dimensions, which is a
// dozen store operations done naively and exactly one done this way.
type AdmitOp struct {
	// ID is the reservation id. The caller generates it so that the id exists
	// before the store is contacted — a store timeout must still leave the caller
	// holding a name for what it may have created.
	ID string

	// TTL bounds how long the reservation may go unsettled before the sweep
	// presumes it orphaned (09 §3.5).
	TTL time.Duration

	// Now is the caller's clock. Time is injected rather than read inside the
	// store so that the math is deterministic and testable, at the cost of making
	// refill sensitive to fleet clock skew. That is an acceptable trade for a
	// co-located, NTP-synced fleet: skew perturbs a refill by milliseconds against
	// windows measured in seconds. It would NOT be acceptable for a
	// geographically split fleet, and that is a deployment constraint, not a
	// detail (09 §10 already requires co-location).
	Now time.Time

	// Groups is an ordered list of alternative sets. Admission requires EVERY
	// group to be satisfiable by AT LEAST ONE of its alternatives, and the first
	// alternative with room is the one charged.
	//
	// A plain limit is a group of one. The alternatives exist for per-tenant
	// capacity reservations (09 §9.1): "draw from your guaranteed floor, and only
	// if that is empty draw from the shared burst pool" is a two-alternative
	// group, and expressing it inside the same atomic operation is what keeps the
	// floor a real guarantee instead of a race between two round-trips.
	Groups [][]MeterCharge
}

// AdmitResult is the outcome of an admission.
type AdmitResult struct {
	// Admitted is all-or-nothing. On rejection NOTHING was decremented: a
	// partially-applied admission would leak reservation against meters the
	// request never got to use.
	Admitted bool

	// Binding names the meter that rejected — the most-constraining limit. It is
	// surfaced to the caller so they know WHICH ceiling they hit (09 §2.3, §8.2);
	// "something is throttling you" is not an actionable answer.
	Binding string

	// RetryAfter is how long until the binding meter could admit this request.
	// It is computed from the refill rate or the period boundary, never guessed
	// (09 §4.3).
	RetryAfter time.Duration

	// Chosen lists the meter key charged for each group, in group order, so the
	// caller can map a settlement back onto the alternative that was actually
	// taken.
	Chosen []string

	// Overdrawn names every meter admitted past its allowance under Overdraft.
	// For a soft limit this is the overage telemetry must record; for a degrade
	// action it is the trigger for the cost-tier ceiling (09 §6.2, §6.4).
	Overdrawn []string

	// States is every evaluated meter's post-operation level, for response
	// signalling (09 §8.1). Present on rejection too — a caller that was just
	// rejected is exactly the caller who needs to know how much room is left.
	States []MeterState
}

// AccrueOp converts observed consumption into charge against a LIVE
// reservation, mid-flight.
//
// This is the per-chunk settlement streams need (09 §3.4, 10 §6.1). Reconciling
// only at end-of-stream would hold a whole estimate for tens of seconds and
// would make mid-stream enforcement impossible; accruing as tokens arrive keeps
// the counters near truth during the stream and lets the limiter stop a stream
// that is overrunning its estimate.
type AccrueOp struct {
	ID  string
	Now time.Time

	// Delta is the ADDITIONAL consumption observed since the last accrual, per
	// meter key. Deltas rather than totals, because a stream reports increments
	// and asking the caller to maintain a running total duplicates state the
	// reservation already holds.
	Delta map[string]int64
}

// AccrueResult reports whether the accrual landed and whether it broke a
// ceiling.
type AccrueResult struct {
	// Live is false when the reservation is gone — already settled, or swept as
	// an orphan. The accrual is then dropped rather than charged against a hold
	// that no longer exists.
	Live bool

	// Exceeded names every meter the accrued total has pushed past its ceiling.
	// A hard ceiling appearing here is the signal to cancel the stream upstream
	// and terminate with budget_exceeded — the streaming teeth behind
	// token-aware limiting (10 §6.1).
	Exceeded []string
}

// SettleOp closes a reservation against the truth (09 §3.2, §3.3).
type SettleOp struct {
	ID  string
	Now time.Time

	// Consumed is the AUTHORITATIVE final consumption per meter key, for the
	// whole request. The store computes the delta against what it is holding and
	// refunds or charges the difference, so the caller never has to know what was
	// reserved or how much has already been accrued.
	Consumed map[string]int64
}

// SettleResult reports what settlement moved.
type SettleResult struct {
	// Settled is false when the reservation was absent. That is the
	// exactly-once guard: a duplicate settle, or a settle racing the orphan
	// sweep, is a no-op rather than a double refund.
	Settled bool

	Refunded map[string]int64
	Charged  map[string]int64
}

// MeterState is one meter's level, for response signalling (09 §8.1).
type MeterState struct {
	Key  string
	Kind MeterKind

	// Limit is the allowance in the meter's own units.
	Limit int64

	// Remaining is what is left of it.
	Remaining int64

	// ResetIn is seconds-equivalent until the allowance is whole again: the
	// period boundary for a window, the time to refill to capacity for a bucket.
	// A gauge has no reset — a slot returns when its request finishes, not on a
	// clock.
	ResetIn time.Duration
}

// Store is the shared-state contract the limiter enforces through (ADR-0005).
//
// Every mutating method must be ATOMIC across the fleet. That is not a
// performance preference, it is the correctness requirement: the gateway is a
// stateless fleet behind a load balancer, so consecutive requests from one key
// land on different instances and no instance sees a subject's full traffic
// (09 §5.1). If two instances read the same level, both decide there is room,
// and both decrement, the limit has been exceeded — a plain check-then-act race
// whose consequence is measured in money. A limit that spans the fleet must be
// enforced from state that spans the fleet, with a read-refill-compare-decrement
// that cannot be interleaved (09 §5.2).
//
// Implementations here: MemoryStore (single-process, mutex-atomic, for tests and
// single-instance deployments) and RedisStore (Lua-script-atomic, the production
// path). Both are exercised by the same conformance suite, because two
// implementations of one contract that are not tested against the same
// expectations are two contracts.
type Store interface {
	// Admit evaluates the whole limit matrix column atomically and either
	// reserves against every group or reserves against none.
	Admit(ctx context.Context, op AdmitOp) (AdmitResult, error)

	// Accrue charges observed consumption against a live reservation.
	Accrue(ctx context.Context, op AccrueOp) (AccrueResult, error)

	// Settle closes a reservation exactly once, refunding the unused hold and
	// charging any overage.
	Settle(ctx context.Context, op SettleOp) (SettleResult, error)

	// Peek reads meter levels without reserving, for signalling on paths that
	// did not admit through this store.
	Peek(ctx context.Context, now time.Time, specs []MeterSpec) ([]MeterState, error)

	// Sweep refunds reservations past their TTL, bounded to max per pass
	// (09 §3.5). It is the mechanism that turns a lost settle from a permanent
	// quota leak into a bounded one.
	Sweep(ctx context.Context, now time.Time, max int) (int, error)

	// Close releases the store's resources.
	Close() error
}

// reservedMeter is one meter's share of a live reservation.
type reservedMeter struct {
	spec MeterSpec

	// reserved is the estimate that was decremented at admission.
	reserved int64

	// accrued is the consumption observed so far.
	accrued int64

	// release marks a hold that is refunded in full at settle (a gauge slot).
	release bool
}

// charged is how much this meter has actually been decremented on the
// reservation's behalf.
//
// The identity is charged = max(reserved, accrued): the reservation decremented
// the estimate up front, and accruals only move the meter once real consumption
// passes what was already paid for. Keeping both numbers (rather than only the
// running charge) is what lets a later accrual still be attributed correctly
// when the total is still under the estimate.
func (m reservedMeter) charged() int64 {
	if m.release {
		return m.reserved
	}
	if m.accrued > m.reserved {
		return m.accrued
	}
	return m.reserved
}

// reservation is a live hold across several meters.
type reservation struct {
	id           string
	expiresNanos int64
	meters       []reservedMeter
}

// MemoryStore is an in-process Store.
//
// It exists for two reasons. First, the test suite must be able to exercise the
// full reserve/settle protocol — including the store-outage postures of
// ADR-0013 — without a live Redis, or those tests do not run in CI and the
// highest-stakes code in the package goes unverified. Second, a single-instance
// deployment needs no shared store at all, and forcing one on it would be
// operational cost for no correctness gain.
//
// Its atomicity comes from one mutex held across the whole read-modify-write.
// That is the in-process analogue of the Lua script's atomicity, and holding it
// across the entire operation — not per meter — is what makes the all-or-nothing
// guarantee real rather than approximate.
type MemoryStore struct {
	mu      sync.Mutex
	buckets map[string]BucketState
	windows map[string]WindowState
	gauges  map[string]int64
	res     map[string]*reservation
}

// NewMemoryStore builds an empty in-process store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		buckets: make(map[string]BucketState),
		windows: make(map[string]WindowState),
		gauges:  make(map[string]int64),
		res:     make(map[string]*reservation),
	}
}

// Admit implements Store.
func (s *MemoryStore) Admit(_ context.Context, op AdmitOp) (AdmitResult, error) {
	if op.ID == "" {
		return AdmitResult{}, fmt.Errorf("limiter: admit requires a reservation id")
	}
	nowNanos := op.Now.UnixNano()

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, live := s.res[op.ID]; live {
		return AdmitResult{}, fmt.Errorf("%w: %s", ErrDuplicateReservation, op.ID)
	}

	// Evaluate against a scratch copy so a rejection in the last group cannot
	// leave the first group's decrement applied. All-or-nothing is a property of
	// this staging, not of the caller remembering to undo.
	staged := newStaging(s)
	res := &reservation{id: op.ID, expiresNanos: op.Now.Add(op.TTL).UnixNano()}
	result := AdmitResult{Admitted: true, Chosen: make([]string, 0, len(op.Groups))}

	seen := make(map[string]bool)
	for _, group := range op.Groups {
		var (
			ok        bool
			bestRetry = time.Duration(-1)
			binding   string
		)
		for _, charge := range group {
			admitted, overdrawn, retry := staged.admit(charge, nowNanos)
			if admitted {
				res.meters = append(res.meters, reservedMeter{
					spec:     charge.Meter,
					reserved: charge.Amount,
					release:  charge.ReleaseOnSettle,
				})
				result.Chosen = append(result.Chosen, charge.Meter.Key)
				if overdrawn {
					result.Overdrawn = append(result.Overdrawn, charge.Meter.Key)
				}
				ok = true
				break
			}
			// The binding limit reported is the alternative that comes CLOSEST to
			// admitting, because that is the ceiling the caller can most usefully
			// act on and the one whose retry hint is soonest true. A zero retry
			// means "not computable" (a gauge), so any real duration outranks it.
			if binding == "" || (retry > 0 && (bestRetry <= 0 || retry < bestRetry)) {
				bestRetry = retry
				binding = charge.Meter.Key
			}
		}
		if !ok {
			result.Admitted = false
			result.Binding = binding
			if bestRetry > 0 {
				result.RetryAfter = bestRetry
			}
			break
		}
	}

	if result.Admitted {
		staged.commit()
		s.res[op.ID] = res
	}

	// States describe every meter the request touched, whichever way it went.
	for _, group := range op.Groups {
		for _, charge := range group {
			if seen[charge.Meter.Key] {
				continue
			}
			seen[charge.Meter.Key] = true
			result.States = append(result.States, s.stateLocked(charge.Meter, nowNanos))
		}
	}
	return result, nil
}

// Accrue implements Store.
func (s *MemoryStore) Accrue(_ context.Context, op AccrueOp) (AccrueResult, error) {
	nowNanos := op.Now.UnixNano()

	s.mu.Lock()
	defer s.mu.Unlock()

	res, live := s.res[op.ID]
	if !live {
		return AccrueResult{Live: false}, nil
	}

	out := AccrueResult{Live: true}
	for i := range res.meters {
		m := &res.meters[i]
		if m.release {
			// A concurrency slot is not consumed by tokens; it is held for the
			// duration and released at settle.
			continue
		}
		delta, ok := op.Delta[m.spec.Key]
		if !ok || delta == 0 {
			continue
		}
		before := m.charged()
		m.accrued += delta
		if move := m.charged() - before; move != 0 {
			s.applyLocked(m.spec, move, nowNanos)
		}
		if s.exhaustedLocked(m.spec, nowNanos) {
			out.Exceeded = append(out.Exceeded, m.spec.Key)
		}
	}
	return out, nil
}

// Settle implements Store.
func (s *MemoryStore) Settle(_ context.Context, op SettleOp) (SettleResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settleLocked(op.ID, op.Consumed, op.Now.UnixNano()), nil
}

func (s *MemoryStore) settleLocked(id string, consumed map[string]int64, nowNanos int64) SettleResult {
	res, live := s.res[id]
	if !live {
		// Exactly-once: a second settle, or one racing the orphan sweep, moves
		// nothing.
		return SettleResult{Settled: false}
	}
	delete(s.res, id)

	out := SettleResult{
		Settled:  true,
		Refunded: make(map[string]int64),
		Charged:  make(map[string]int64),
	}
	for _, m := range res.meters {
		final := int64(0)
		if !m.release {
			final = consumed[m.spec.Key]
			if final < 0 {
				final = 0
			}
		}
		delta := final - m.charged()
		switch {
		case delta == 0:
		case delta < 0:
			s.applyLocked(m.spec, delta, nowNanos)
			out.Refunded[m.spec.Key] = -delta
		default:
			s.applyLocked(m.spec, delta, nowNanos)
			out.Charged[m.spec.Key] = delta
		}
	}
	return out
}

// Peek implements Store.
func (s *MemoryStore) Peek(_ context.Context, now time.Time, specs []MeterSpec) ([]MeterState, error) {
	nowNanos := now.UnixNano()
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]MeterState, 0, len(specs))
	for _, spec := range specs {
		out = append(out, s.stateLocked(spec, nowNanos))
	}
	return out, nil
}

// Sweep implements Store.
//
// Reservations are swept in expiry order so the oldest leak is reclaimed first,
// and each is settled at whatever it had ACCRUED — not at zero. Settling an
// orphan at zero would refund tokens the provider really did generate, turning a
// reliability problem into an accounting one.
func (s *MemoryStore) Sweep(_ context.Context, now time.Time, max int) (int, error) {
	nowNanos := now.UnixNano()

	s.mu.Lock()
	defer s.mu.Unlock()

	type expired struct {
		id      string
		expires int64
	}
	var due []expired
	for id, res := range s.res {
		if res.expiresNanos <= nowNanos {
			due = append(due, expired{id: id, expires: res.expiresNanos})
		}
	}
	sort.Slice(due, func(i, j int) bool { return due[i].expires < due[j].expires })

	n := 0
	for _, e := range due {
		if max > 0 && n >= max {
			break
		}
		res := s.res[e.id]
		consumed := make(map[string]int64, len(res.meters))
		for _, m := range res.meters {
			consumed[m.spec.Key] = m.accrued
		}
		s.settleLocked(e.id, consumed, nowNanos)
		n++
	}
	return n, nil
}

// Close implements Store.
func (s *MemoryStore) Close() error { return nil }

// applyLocked charges (delta > 0) or refunds (delta < 0) one meter.
func (s *MemoryStore) applyLocked(spec MeterSpec, delta, nowNanos int64) {
	switch spec.Kind {
	case MeterWindow:
		s.windows[spec.Key] = windowApply(s.windows[spec.Key],
			spec.Capacity, spec.RolloverCap, spec.ResetNanos, spec.Rollover, delta)
	case MeterGauge:
		v := s.gauges[spec.Key] + delta
		if v < 0 {
			v = 0
		}
		s.gauges[spec.Key] = v
	default:
		s.buckets[spec.Key] = bucketApply(s.buckets[spec.Key],
			spec.Capacity, spec.Refill, spec.RefillWindow, delta, nowNanos)
	}
}

// exhaustedLocked reports whether a meter has been driven to or past its ceiling
// — the mid-stream signal of AccrueResult.Exceeded.
func (s *MemoryStore) exhaustedLocked(spec MeterSpec, nowNanos int64) bool {
	return s.stateLocked(spec, nowNanos).Remaining <= 0
}

func (s *MemoryStore) stateLocked(spec MeterSpec, nowNanos int64) MeterState {
	switch spec.Kind {
	case MeterWindow:
		st := windowRoll(s.windows[spec.Key], spec.Capacity, spec.RolloverCap, spec.ResetNanos, spec.Rollover)
		s.windows[spec.Key] = st
		reset := time.Duration(st.ResetNanos - nowNanos)
		if reset < 0 {
			reset = 0
		}
		return MeterState{
			Key: spec.Key, Kind: spec.Kind,
			Limit:     spec.Capacity + st.Carry,
			Remaining: windowRemaining(st, spec.Capacity),
			ResetIn:   reset,
		}
	case MeterGauge:
		inflight := s.gauges[spec.Key]
		rem := spec.Capacity - inflight
		if rem < 0 {
			rem = 0
		}
		return MeterState{Key: spec.Key, Kind: spec.Kind, Limit: spec.Capacity, Remaining: rem}
	default:
		st := bucketRefill(s.buckets[spec.Key], spec.Capacity, spec.Refill, spec.RefillWindow, nowNanos)
		s.buckets[spec.Key] = st
		rem := st.Level
		if rem < 0 {
			rem = 0
		}
		var reset time.Duration
		if missing := spec.Capacity - st.Level; missing > 0 && spec.Refill > 0 {
			reset = time.Duration(mulDiv(missing, int64(spec.RefillWindow), spec.Refill))
		}
		return MeterState{Key: spec.Key, Kind: spec.Kind, Limit: spec.Capacity, Remaining: rem, ResetIn: reset}
	}
}

// staging holds the pending mutations of one admission so they can be applied
// all-or-nothing.
type staging struct {
	store   *MemoryStore
	buckets map[string]BucketState
	windows map[string]WindowState
	gauges  map[string]int64
}

func newStaging(s *MemoryStore) *staging {
	return &staging{
		store:   s,
		buckets: make(map[string]BucketState, 4),
		windows: make(map[string]WindowState, 2),
		gauges:  make(map[string]int64, 1),
	}
}

// admit stages one meter's decrement, returning whether it was admitted, whether
// admission required an overdraft, and the computed retry hint on rejection.
func (g *staging) admit(charge MeterCharge, nowNanos int64) (admitted, overdrawn bool, retry time.Duration) {
	spec := charge.Meter
	switch spec.Kind {
	case MeterWindow:
		st, ok := g.windows[spec.Key]
		if !ok {
			st = g.store.windows[spec.Key]
		}
		next, got, wait := windowAdmit(st, spec.Capacity, spec.RolloverCap, spec.ResetNanos,
			spec.Rollover, charge.Amount, charge.MinLevel, nowNanos)
		if !got && charge.Overdraft {
			next = windowApply(st, spec.Capacity, spec.RolloverCap, spec.ResetNanos,
				spec.Rollover, charge.Amount)
			g.windows[spec.Key] = next
			return true, true, 0
		}
		g.windows[spec.Key] = next
		return got, false, wait
	case MeterGauge:
		v, ok := g.gauges[spec.Key]
		if !ok {
			v = g.store.gauges[spec.Key]
		}
		if v+charge.Amount+charge.MinLevel > spec.Capacity {
			if charge.Overdraft {
				g.gauges[spec.Key] = v + charge.Amount
				return true, true, 0
			}
			// A gauge has no refill, so there is no computable retry time: the
			// slot frees when some other request finishes, which is not a clock
			// event. Reporting zero rather than inventing a number keeps the
			// retry hint honest (09 §4.3).
			return false, false, 0
		}
		g.gauges[spec.Key] = v + charge.Amount
		return true, false, 0
	default:
		st, ok := g.buckets[spec.Key]
		if !ok {
			st = g.store.buckets[spec.Key]
		}
		next, got, wait := bucketAdmit(st, spec.Capacity, spec.Refill, spec.RefillWindow,
			charge.Amount, charge.MinLevel, nowNanos)
		if !got && charge.Overdraft {
			next = bucketApply(st, spec.Capacity, spec.Refill, spec.RefillWindow,
				charge.Amount, nowNanos)
			g.buckets[spec.Key] = next
			return true, true, 0
		}
		g.buckets[spec.Key] = next
		return got, false, wait
	}
}

func (g *staging) commit() {
	for k, v := range g.buckets {
		g.store.buckets[k] = v
	}
	for k, v := range g.windows {
		g.store.windows[k] = v
	}
	for k, v := range g.gauges {
		g.store.gauges[k] = v
	}
}
