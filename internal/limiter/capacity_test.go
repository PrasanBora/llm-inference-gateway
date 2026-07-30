package limiter

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// These tests are Scenario B, reproduced and contained. The overnight batch job and
// the customer-facing chatbot share one provider account; the batch job saturates
// it; the chatbot — doing nothing wrong — starts returning 429s to real customers.
//
// The bar 01 §10 sets is that this becomes STRUCTURALLY IMPOSSIBLE, not merely less
// likely, so the tests assert the structure rather than a tuning: the chatbot's
// floor is a different meter key, and there is no code path by which batch traffic
// can decrement it.

// scenarioBPolicy partitions one provider account's token quota:
//
//	1000 tokens/min total
//	  ├── reserved: interactive  600 (60%)  — batch cannot touch
//	  ├── reserved: batch        200 (20%)  — interactive cannot touch
//	  └── shared burst pool      200 (20%)  — of which 100 is held for interactive
func scenarioBPolicy() Policy {
	return Policy{
		ProviderAccount: "acct-a",
		Partitions: []CapacityPartition{{
			Subject:     Subject{Type: SubjectProviderAccount, ID: "acct-a"},
			Dimension:   DimTokens,
			Window:      LimitWindow{Interval: time.Minute},
			Total:       1000,
			Enforcement: EnforceHard,
			Shares: []CapacityShare{
				{Class: "interactive", ReservedBP: 6_000, Priority: 10, PoolFloorBP: 5_000},
				{Class: "batch", ReservedBP: 2_000, Priority: 1},
			},
		}},
	}
}

// spike fires n requests of 10 tokens each in one class and returns how many were
// admitted.
func spike(t *testing.T, l *Limiter, class string, n int) int {
	t.Helper()
	ctx := context.Background()
	admitted := 0
	for i := 0; i < n; i++ {
		r := req(fmt.Sprintf("%s-%d", class, i), 5, 5)
		r.Class = class
		if dec := l.Reserve(ctx, r); dec.Admitted {
			admitted++
		}
	}
	return admitted
}

// TestOneTenantsSpikeCannotConsumeAnothersReservedCapacity is the gate from
// TODO.md: one tenant's traffic spike must not exhaust another tenant's capacity.
func TestOneTenantsSpikeCannotConsumeAnothersReservedCapacity(t *testing.T) {
	l, _, _ := newTestLimiter(t, scenarioBPolicy())

	// 2 a.m.: the batch job asks for everything it can get.
	batch := spike(t, l, "batch", 200)

	// Its own 200-token floor plus the unreserved half of the shared pool: 30
	// requests. It cannot reach the 600 reserved for interactive traffic, and it
	// cannot drain the 100 tokens of pool held for higher-priority work.
	if batch != 30 {
		t.Errorf("the batch spike admitted %d requests (%d tokens); want 30 (200 own floor + "+
			"100 unreserved pool)", batch, batch*10)
	}

	// The chatbot now needs its share. It was never available to the batch job, so
	// it is waiting.
	interactive := spike(t, l, "interactive", 100)
	if interactive < 60 {
		t.Fatalf("the chatbot got only %d requests through after the batch spike; its guaranteed "+
			"floor is 60 requests (600 tokens). Scenario B recurred.", interactive)
	}
	if interactive != 70 {
		t.Errorf("the chatbot admitted %d requests, want 70 (600 own floor + the 100-token pool "+
			"remainder held for it)", interactive)
	}
}

// TestReservationsHoldInEitherOrder: the floor is a guarantee, not a race. Running
// the interactive workload first must not let it consume the batch floor either.
func TestReservationsHoldInEitherOrder(t *testing.T) {
	l, _, _ := newTestLimiter(t, scenarioBPolicy())

	interactive := spike(t, l, "interactive", 200)
	if interactive != 80 {
		t.Errorf("interactive admitted %d requests, want 80 (600 floor + the whole 200 pool, "+
			"since nothing outranks it)", interactive)
	}

	batch := spike(t, l, "batch", 200)
	if batch != 20 {
		t.Errorf("batch admitted %d requests after the interactive spike; its guaranteed floor "+
			"is 20 requests (200 tokens)", batch)
	}
}

// TestWithoutPartitioningTheSpikeStarvesTheOtherTenant is the control. It shows
// what a plain shared ceiling does with the same traffic, which is why 09 §9 exists:
// limits bound totals but do not decide who gets the scarce remainder, and
// first-come-first-served against a shared pool is exactly the dynamic that let the
// batch job win.
func TestWithoutPartitioningTheSpikeStarvesTheOtherTenant(t *testing.T) {
	l, _, _ := newTestLimiter(t, Policy{
		ProviderAccount: "acct-a",
		Limits: []Limit{{
			Subject:     Subject{Type: SubjectProviderAccount, ID: "acct-a"},
			Dimension:   DimTokens,
			Window:      LimitWindow{Interval: time.Minute},
			Allowance:   1000,
			Enforcement: EnforceHard,
		}},
	})

	if batch := spike(t, l, "batch", 200); batch != 100 {
		t.Fatalf("batch admitted %d requests, want the whole 1000-token ceiling (100)", batch)
	}
	if interactive := spike(t, l, "interactive", 100); interactive != 0 {
		t.Fatalf("interactive admitted %d requests; the control case must show total starvation "+
			"so the partitioned case is measuring something real", interactive)
	}
}

// TestPriorityFloorProtectsTheSharedPool isolates the second isolation mechanism:
// priority converted from a tiebreak into a guarantee. Without the pool floor the
// batch job would drain the shared slack the chatbot is about to need.
func TestPriorityFloorProtectsTheSharedPool(t *testing.T) {
	// No reserved floors at all: the entire 1000 is shared pool, of which 400 is
	// held for the higher-priority class.
	l, _, _ := newTestLimiter(t, Policy{
		ProviderAccount: "acct-a",
		Partitions: []CapacityPartition{{
			Subject:     Subject{Type: SubjectProviderAccount, ID: "acct-a"},
			Dimension:   DimTokens,
			Window:      LimitWindow{Interval: time.Minute},
			Total:       1000,
			Enforcement: EnforceHard,
			Shares: []CapacityShare{
				{Class: "interactive", Priority: 10, PoolFloorBP: 4_000},
				{Class: "batch", Priority: 1},
			},
		}},
	})

	if batch := spike(t, l, "batch", 200); batch != 60 {
		t.Errorf("batch admitted %d requests, want 60: it may take the pool down to the "+
			"400-token floor held for interactive traffic, and no further", batch)
	}
	if interactive := spike(t, l, "interactive", 100); interactive != 40 {
		t.Errorf("interactive admitted %d requests, want 40 (the 400 tokens reserved for it "+
			"inside the shared pool)", interactive)
	}
}

// TestPartitionSharesAreDistinctMeters is the structural assertion. The guarantee
// does not rest on a policy check that could be bypassed; it rests on the two
// classes naming different keys.
func TestPartitionSharesAreDistinctMeters(t *testing.T) {
	compiled, err := scenarioBPolicy().Compile()
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	lineage := Lineage(testPrincipal(), "acct-a")

	keys := func(class string) []string {
		var out []string
		for _, b := range compiled.resolve(lineage, class) {
			out = append(out, b.meterKey())
		}
		return out
	}

	interactive, batch := keys("interactive"), keys("batch")
	if len(interactive) != 2 || len(batch) != 2 {
		t.Fatalf("resolved %d interactive and %d batch meters, want 2 each (floor + pool)",
			len(interactive), len(batch))
	}
	if interactive[0] == batch[0] {
		t.Errorf("both classes resolve to the same floor meter %q; the reservation is not a "+
			"structural guarantee", interactive[0])
	}
	if interactive[1] != batch[1] {
		t.Errorf("the classes resolve to different pool meters (%q vs %q); the burst pool must "+
			"be shared or the reservation model wastes idle capacity",
			interactive[1], batch[1])
	}
}

// TestUnclassedRequestDrawsOnNoPartition documents the boundary: a partition is
// per-class, so a request that declares no class is not silently granted somebody
// else's floor.
func TestUnclassedRequestDrawsOnNoPartition(t *testing.T) {
	l, _, _ := newTestLimiter(t, scenarioBPolicy())
	if admitted := spike(t, l, "", 5); admitted != 5 {
		t.Errorf("unclassed requests admitted %d of 5; with no applicable limits they should "+
			"pass, and they must not consume a class's floor", admitted)
	}
	// The floors are untouched.
	if batch := spike(t, l, "batch", 30); batch != 30 {
		t.Errorf("batch admitted %d of 30 after unclassed traffic; a floor was consumed by a "+
			"request that does not belong to any class", batch)
	}
}
