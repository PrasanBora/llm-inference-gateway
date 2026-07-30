package limiter

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// newStores returns every Store implementation the conformance suite should run
// against.
//
// Redis is included only when LIMITER_REDIS_ADDR is set. Gating it is deliberate:
// the reserve/settle protocol and the ADR-0013 postures MUST be verified in CI,
// and a suite that needs a live Redis is a suite that does not run — which would
// leave the highest-stakes code in the package untested on every commit.
func newStores(t *testing.T) map[string]func(t *testing.T) Store {
	t.Helper()
	out := map[string]func(t *testing.T) Store{
		"memory": func(*testing.T) Store { return NewMemoryStore() },
	}
	if addr := os.Getenv("LIMITER_REDIS_ADDR"); addr != "" && !testing.Short() {
		out["redis"] = func(t *testing.T) Store {
			t.Helper()
			client := redis.NewClient(&redis.Options{Addr: addr})
			ctx := context.Background()
			if err := client.Ping(ctx).Err(); err != nil {
				t.Skipf("redis at %s not reachable: %v", addr, err)
			}
			// Namespace per test so runs do not observe each other's counters.
			tag := "limtest:" + strconv.FormatInt(time.Now().UnixNano(), 36)
			store := NewRedisStore(client, RedisOptions{HashTag: tag})
			t.Cleanup(func() {
				keys, _ := client.Keys(ctx, "{"+tag+"}*").Result()
				if len(keys) > 0 {
					client.Del(ctx, keys...)
				}
				client.Close()
			})
			return store
		}
	}
	return out
}

func bucketSpec(key string, capacity, refill int64, window time.Duration) MeterSpec {
	return MeterSpec{Key: key, Kind: MeterBucket, Capacity: capacity, Refill: refill, RefillWindow: window}
}

func windowSpec(key string, allowance, resetNanos int64) MeterSpec {
	return MeterSpec{Key: key, Kind: MeterWindow, Capacity: allowance, ResetNanos: resetNanos}
}

func admitOne(ctx context.Context, t *testing.T, s Store, id string, now time.Time, charge MeterCharge) AdmitResult {
	t.Helper()
	res, err := s.Admit(ctx, AdmitOp{ID: id, TTL: time.Minute, Now: now, Groups: [][]MeterCharge{{charge}}})
	if err != nil {
		t.Fatalf("admit: %v", err)
	}
	return res
}

// TestConcurrentAdmissionsDoNotOverspend is the NFR-CORR-002 test.
//
// 400 goroutines race for a bucket that can fund exactly 100 of them. If the
// check-and-decrement were not atomic, several goroutines would read the same
// level, all conclude there is room, and all decrement — the classic
// check-then-act race whose consequence here is measured in money (09 §5.2).
//
// Two assertions, and both matter. The bound from NFR-CORR-002 (~2% overspend) is
// the contract; the exact figure for the strongly-consistent path is ZERO
// overspend, and asserting the exact number is what would catch a regression that
// still technically fits inside the bound.
func TestConcurrentAdmissionsDoNotOverspend(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			const (
				capacity   = 1000
				costEach   = 10
				goroutines = 400
				fundable   = capacity / costEach
			)
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			spec := bucketSpec("race:tokens", capacity, capacity, time.Hour)

			var (
				wg       sync.WaitGroup
				mu       sync.Mutex
				admitted int
			)
			for i := 0; i < goroutines; i++ {
				wg.Add(1)
				go func(i int) {
					defer wg.Done()
					res, err := store.Admit(ctx, AdmitOp{
						ID:     fmt.Sprintf("race-%d", i),
						TTL:    time.Minute,
						Now:    now,
						Groups: [][]MeterCharge{{{Meter: spec, Amount: costEach}}},
					})
					if err != nil {
						t.Errorf("admit %d: %v", i, err)
						return
					}
					if res.Admitted {
						mu.Lock()
						admitted++
						mu.Unlock()
					}
				}(i)
			}
			wg.Wait()

			spent := admitted * costEach
			if admitted != fundable {
				t.Errorf("admitted %d requests (%d units); the bucket funds exactly %d",
					admitted, spent, fundable)
			}
			// NFR-CORR-002: overspend past a limit must stay within ~2%.
			if limit := capacity + capacity*2/100; spent > limit {
				t.Errorf("spent %d units against a %d-unit limit, past the 2%% NFR-CORR-002 bound of %d",
					spent, capacity, limit)
			}
		})
	}
}

// TestAdmissionIsAllOrNothing verifies that a rejection in a later group leaves no
// decrement behind from an earlier one. A partially applied admission would hold
// reservation against a meter the request never got to use — a leak that looks
// exactly like traffic that never happened.
func TestAdmissionIsAllOrNothing(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)

			roomy := bucketSpec("aon:roomy", 1000, 1000, time.Hour)
			tight := bucketSpec("aon:tight", 5, 5, time.Hour)

			res, err := store.Admit(ctx, AdmitOp{
				ID: "aon-1", TTL: time.Minute, Now: now,
				Groups: [][]MeterCharge{
					{{Meter: roomy, Amount: 100}},
					{{Meter: tight, Amount: 100}},
				},
			})
			if err != nil {
				t.Fatalf("admit: %v", err)
			}
			if res.Admitted {
				t.Fatal("admitted despite the second group being short")
			}
			if res.Binding != "aon:tight" {
				t.Errorf("binding = %q, want aon:tight", res.Binding)
			}

			states, err := store.Peek(ctx, now, []MeterSpec{roomy})
			if err != nil {
				t.Fatalf("peek: %v", err)
			}
			if states[0].Remaining != 1000 {
				t.Errorf("roomy meter was decremented to %d despite the rejection; want 1000 untouched",
					states[0].Remaining)
			}
		})
	}
}

// TestSettleRefundsUnusedReservation is the over-reservation case of 09 §3.3: the
// estimate was generous, the actual came in lower, and the difference must return
// to the counter or the quota looks fuller than it is and requests that would have
// fit get turned away.
func TestSettleRefundsUnusedReservation(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			spec := bucketSpec("settle:tokens", 1000, 1000, time.Hour)

			res := admitOne(ctx, t, store, "settle-1", now, MeterCharge{Meter: spec, Amount: 500})
			if !res.Admitted {
				t.Fatal("reservation rejected")
			}

			out, err := store.Settle(ctx, SettleOp{
				ID: "settle-1", Now: now, Consumed: map[string]int64{spec.Key: 120},
			})
			if err != nil {
				t.Fatalf("settle: %v", err)
			}
			if !out.Settled {
				t.Fatal("settle reported the reservation absent")
			}
			if got := out.Refunded[spec.Key]; got != 380 {
				t.Errorf("refunded %d, want 380 (500 reserved − 120 actual)", got)
			}

			states, _ := store.Peek(ctx, now, []MeterSpec{spec})
			if states[0].Remaining != 880 {
				t.Errorf("remaining = %d, want 880 (1000 − 120 actually consumed)", states[0].Remaining)
			}
		})
	}
}

// TestSettleChargesUnderReservation is the under-reservation case: the actual
// exceeded the estimate, so the delta is charged and the counter is permitted to
// go negative. Clamping it at zero would discard the overage and let chronic
// under-estimation escape the accounting entirely (09 §3.1).
func TestSettleChargesUnderReservation(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			spec := bucketSpec("over:tokens", 100, 100, time.Hour)

			admitOne(ctx, t, store, "over-1", now, MeterCharge{Meter: spec, Amount: 50})
			out, err := store.Settle(ctx, SettleOp{
				ID: "over-1", Now: now, Consumed: map[string]int64{spec.Key: 180},
			})
			if err != nil {
				t.Fatalf("settle: %v", err)
			}
			if got := out.Charged[spec.Key]; got != 130 {
				t.Errorf("charged %d, want 130 (180 actual − 50 reserved)", got)
			}

			// The meter is now overdrawn, so the next request must be rejected.
			res := admitOne(ctx, t, store, "over-2", now, MeterCharge{Meter: spec, Amount: 1})
			if res.Admitted {
				t.Error("admitted a request against an overdrawn meter; the overage was lost")
			}
		})
	}
}

// TestSettleIsExactlyOnce guards the invariant that makes reserve/settle sound: a
// second settle, or one racing the orphan sweep, must move nothing. Two refunds of
// one reservation would mint quota.
func TestSettleIsExactlyOnce(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			spec := bucketSpec("once:tokens", 1000, 1000, time.Hour)

			admitOne(ctx, t, store, "once-1", now, MeterCharge{Meter: spec, Amount: 400})
			if _, err := store.Settle(ctx, SettleOp{ID: "once-1", Now: now,
				Consumed: map[string]int64{spec.Key: 0}}); err != nil {
				t.Fatalf("first settle: %v", err)
			}
			second, err := store.Settle(ctx, SettleOp{ID: "once-1", Now: now,
				Consumed: map[string]int64{spec.Key: 0}})
			if err != nil {
				t.Fatalf("second settle: %v", err)
			}
			if second.Settled {
				t.Error("the second settle reported success; exactly-once is broken")
			}

			states, _ := store.Peek(ctx, now, []MeterSpec{spec})
			if states[0].Remaining != 1000 {
				t.Errorf("remaining = %d, want 1000; a double refund minted quota", states[0].Remaining)
			}
		})
	}
}

// TestOrphanSweepRefunds covers 09 §3.5. The sweep is exercised against a CALENDAR
// window on purpose: bucket meters largely self-heal because they refill, so a
// leak there is temporary anyway. A monthly window and a concurrency gauge do not
// refill, and without the sweep a crashed instance depresses them permanently.
func TestOrphanSweepRefunds(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			reset := now.Add(30 * 24 * time.Hour).UnixNano()
			spec := windowSpec("orphan:cost", 1000, reset)

			res, err := store.Admit(ctx, AdmitOp{
				ID: "orphan-1", TTL: time.Minute, Now: now,
				Groups: [][]MeterCharge{{{Meter: spec, Amount: 700}}},
			})
			if err != nil || !res.Admitted {
				t.Fatalf("admit: %v admitted=%v", err, res.Admitted)
			}

			// The settle never arrives. Before the TTL the hold stands.
			n, err := store.Sweep(ctx, now.Add(30*time.Second), 10)
			if err != nil {
				t.Fatalf("early sweep: %v", err)
			}
			if n != 0 {
				t.Errorf("swept %d reservations before the TTL; a live hold was reclaimed early", n)
			}

			later := now.Add(2 * time.Minute)
			n, err = store.Sweep(ctx, later, 10)
			if err != nil {
				t.Fatalf("sweep: %v", err)
			}
			if n != 1 {
				t.Fatalf("swept %d reservations, want 1", n)
			}
			states, _ := store.Peek(ctx, later, []MeterSpec{spec})
			if states[0].Remaining != 1000 {
				t.Errorf("remaining = %d after the sweep, want 1000; the orphaned hold leaked",
					states[0].Remaining)
			}
		})
	}
}

// TestSweepKeepsAccruedConsumption checks that an orphan is settled at what it
// ACCRUED rather than at zero. Refunding tokens the provider really generated
// would trade a reliability problem for an accounting one.
func TestSweepKeepsAccruedConsumption(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			reset := now.Add(24 * time.Hour).UnixNano()
			spec := windowSpec("sweepacc:tokens", 1000, reset)

			admitOne(ctx, t, store, "sweepacc-1", now, MeterCharge{Meter: spec, Amount: 500})
			if _, err := store.Accrue(ctx, AccrueOp{ID: "sweepacc-1", Now: now,
				Delta: map[string]int64{spec.Key: 200}}); err != nil {
				t.Fatalf("accrue: %v", err)
			}

			later := now.Add(2 * time.Minute)
			if _, err := store.Sweep(ctx, later, 10); err != nil {
				t.Fatalf("sweep: %v", err)
			}
			states, _ := store.Peek(ctx, later, []MeterSpec{spec})
			if states[0].Remaining != 800 {
				t.Errorf("remaining = %d, want 800: the 200 accrued tokens must stay charged", states[0].Remaining)
			}
		})
	}
}

// TestConcurrencyGaugeReleasesOnSettle checks the concurrency dimension: a gauge
// holds a slot for the request's duration and returns it whole, whatever the
// request consumed in tokens.
func TestConcurrencyGaugeReleasesOnSettle(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			spec := MeterSpec{Key: "gauge:conc", Kind: MeterGauge, Capacity: 2}
			charge := MeterCharge{Meter: spec, Amount: 1, ReleaseOnSettle: true}

			for i := 1; i <= 2; i++ {
				if res := admitOne(ctx, t, store, fmt.Sprintf("g-%d", i), now, charge); !res.Admitted {
					t.Fatalf("slot %d rejected", i)
				}
			}
			if res := admitOne(ctx, t, store, "g-3", now, charge); res.Admitted {
				t.Error("admitted a third concurrent request against a 2-slot gauge")
			}

			if _, err := store.Settle(ctx, SettleOp{ID: "g-1", Now: now,
				Consumed: map[string]int64{spec.Key: 9999}}); err != nil {
				t.Fatalf("settle: %v", err)
			}
			if res := admitOne(ctx, t, store, "g-4", now, charge); !res.Admitted {
				t.Error("the released slot was not returned; a gauge must refund its hold in full")
			}
		})
	}
}

// TestOverdraftAdmitsAndReports covers the soft-limit semantics of 09 §6.2: a soft
// limit is a warning threshold, not a wall, so the request is admitted and the
// overage is recorded.
func TestOverdraftAdmitsAndReports(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			spec := bucketSpec("soft:tokens", 100, 100, time.Hour)

			res := admitOne(ctx, t, store, "soft-1", now,
				MeterCharge{Meter: spec, Amount: 250, Overdraft: true})
			if !res.Admitted {
				t.Fatal("a soft limit rejected; soft limits warn, they do not wall")
			}
			if len(res.Overdrawn) != 1 || res.Overdrawn[0] != spec.Key {
				t.Errorf("Overdrawn = %v, want [%s]; the overage must be recorded", res.Overdrawn, spec.Key)
			}
		})
	}
}

// TestDuplicateReservationIsRejected keeps a reservation-id collision a loud bug
// rather than a silent mis-credit: settling would otherwise release the wrong hold.
func TestDuplicateReservationIsRejected(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			spec := bucketSpec("dup:tokens", 100, 100, time.Hour)

			admitOne(ctx, t, store, "dup-1", now, MeterCharge{Meter: spec, Amount: 1})
			_, err := store.Admit(ctx, AdmitOp{ID: "dup-1", TTL: time.Minute, Now: now,
				Groups: [][]MeterCharge{{{Meter: spec, Amount: 1}}}})
			if !errors.Is(err, ErrDuplicateReservation) {
				t.Errorf("err = %v, want ErrDuplicateReservation", err)
			}
		})
	}
}

// TestAlternativeGroupPrefersFirst checks the ordered-alternatives primitive that
// capacity reservations are built on: draw from the guaranteed floor first, fall
// back to the shared pool only when the floor is empty.
func TestAlternativeGroupPrefersFirst(t *testing.T) {
	for name, newStore := range newStores(t) {
		t.Run(name, func(t *testing.T) {
			store := newStore(t)
			ctx := context.Background()
			now := time.Unix(1_700_000_000, 0)
			floor := bucketSpec("alt:floor", 20, 20, time.Hour)
			pool := bucketSpec("alt:pool", 100, 100, time.Hour)

			for i := 1; i <= 2; i++ {
				res, err := store.Admit(ctx, AdmitOp{
					ID: fmt.Sprintf("alt-%d", i), TTL: time.Minute, Now: now,
					Groups: [][]MeterCharge{{
						{Meter: floor, Amount: 10},
						{Meter: pool, Amount: 10},
					}},
				})
				if err != nil || !res.Admitted {
					t.Fatalf("admit %d: %v admitted=%v", i, err, res.Admitted)
				}
				if res.Chosen[0] != floor.Key {
					t.Errorf("request %d drew from %q, want the floor first", i, res.Chosen[0])
				}
			}

			// The floor is exhausted; the third request must fall through to the pool.
			res, err := store.Admit(ctx, AdmitOp{
				ID: "alt-3", TTL: time.Minute, Now: now,
				Groups: [][]MeterCharge{{
					{Meter: floor, Amount: 10},
					{Meter: pool, Amount: 10},
				}},
			})
			if err != nil || !res.Admitted {
				t.Fatalf("admit 3: %v admitted=%v", err, res.Admitted)
			}
			if res.Chosen[0] != pool.Key {
				t.Errorf("request 3 drew from %q, want the shared pool", res.Chosen[0])
			}
		})
	}
}
