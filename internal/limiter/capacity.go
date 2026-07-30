package limiter

import "fmt"

// Per-tenant capacity reservations (09 §9).
//
// Scenario B is a FAIRNESS failure, not a limit failure. A global ceiling that
// the overnight batch job fills first still starves the chatbot, because
// "first-come, first-served against a shared pool" is exactly the dynamic that
// let the batch job win. Capping a total does not decide who gets the scarce
// remainder, and that decision is what the incident got wrong.
//
// Isolation therefore requires PARTITIONING the resource, not just bounding it.
// A partition splits a parent's capacity into guaranteed floors per workload
// class plus a shared burst pool:
//
//	provider-account quota (100%)
//	  ├── reserved: interactive  (60%)   — batch cannot touch
//	  ├── reserved: batch        (20%)   — interactive cannot touch
//	  └── shared burst pool      (20%)   — first-come, either may use
//
// The mechanism that makes the floor real is mundane and total: each floor is a
// SEPARATE METER KEY. The batch job's requests never name the interactive floor's
// key, so no volume of batch traffic can decrement it — not because a policy says
// it should not, but because there is no code path by which it could. That is
// what "structurally impossible rather than merely less likely" (01 §10) means
// operationally, and it is why partitioning is expressed as ordinary limits over
// the same atomic primitive rather than as a second enforcement path.
//
// The shared pool keeps the model from wasting capacity when a tenant is quiet:
// either class may burst into slack opportunistically. Priority then decides who
// wins the pool when it is contended, via a floor of the pool that lower-priority
// classes may not consume (Limit.Floor) — so batch is shed or queued before the
// chatbot is, the exact inversion of the Scenario B outcome.

// CapacityShare is one workload class's guaranteed slice of a partitioned
// capacity.
type CapacityShare struct {
	// Class is the workload class this share belongs to, matched against the
	// class on the request (Request.Class).
	Class string `yaml:"class"`

	// ReservedBP is the guaranteed floor as basis points of Total.
	//
	// Basis points rather than a float fraction, because this number multiplies a
	// money allowance: 60% of a MicroCents budget computed through a float64 is a
	// budget that does not reconcile.
	ReservedBP int `yaml:"reserved_bp"`

	// Priority ranks this class for the shared burst pool. Higher wins (09 §9.2).
	Priority int `yaml:"priority"`

	// PoolFloorBP is the fraction of the SHARED pool that classes of strictly
	// lower priority may not consume. It converts priority from a tiebreak into a
	// guarantee: interactive traffic finds pool headroom waiting for it even when
	// batch traffic arrived first and asked for everything.
	PoolFloorBP int `yaml:"pool_floor_bp"`

	// OnExceed overrides the partition's action for this class. The natural
	// setting is reject for interactive and queue for batch (09 §6.4): a queued
	// interactive request is just a slow rejection, and a rejected batch job
	// wastes work a short wait would have absorbed.
	OnExceed Action `yaml:"on_exceed"`
}

// CapacityPartition splits one subject's capacity into guaranteed shares plus a
// shared burst pool (09 §9.1).
//
// The partition is itself the cap on the parent: shares plus pool sum to Total
// and every request draws from exactly one of them, so the aggregate can never
// exceed Total. There is no separate parent meter to keep in agreement, which
// removes a whole class of drift between "the cap" and "the partition of the cap".
type CapacityPartition struct {
	// Subject is the parent whose capacity is partitioned — typically the
	// provider account, because that is Scenario B's contended resource.
	Subject   Subject     `yaml:"subject"`
	Dimension Dimension   `yaml:"dimension"`
	Window    LimitWindow `yaml:"window"`

	// Total is the parent's full capacity in the dimension's units.
	Total int64 `yaml:"total"`

	Enforcement Enforcement `yaml:"enforcement"`
	OnExceed    Action      `yaml:"on_exceed"`
	FailPosture FailPosture `yaml:"fail_posture"`

	Shares []CapacityShare `yaml:"shares"`
}

func (p CapacityPartition) indexKey() string {
	return p.Subject.String() + "|" + string(p.Dimension) + "|" + p.Window.key()
}

// reservedBP is the fraction of Total handed out as guaranteed floors.
func (p CapacityPartition) reservedBP() int {
	total := 0
	for _, s := range p.Shares {
		total += s.ReservedBP
	}
	return total
}

// poolSize is the unreserved remainder both classes may compete for.
func (p CapacityPartition) poolSize() int64 {
	return p.Total * int64(10_000-p.reservedBP()) / 10_000
}

func (p CapacityPartition) validate() error {
	if _, ok := subjectDepth[p.Subject.Type]; !ok {
		return fmt.Errorf("unknown subject type %q", p.Subject.Type)
	}
	if p.Subject.ID == "" {
		return fmt.Errorf("must set subject.id (use %q for a per-subject default)", Wildcard)
	}
	switch p.Dimension {
	case DimRequests, DimTokens, DimCost, DimProviderQuota:
	case DimConcurrency:
		return fmt.Errorf("concurrency is a gauge and cannot be partitioned into refilling shares")
	default:
		return fmt.Errorf("unknown dimension %q", p.Dimension)
	}
	if p.Total <= 0 {
		return fmt.Errorf("total must be positive")
	}
	if len(p.Shares) == 0 {
		return fmt.Errorf("must declare at least one share")
	}
	if !p.Window.IsCalendar() && p.Window.Interval <= 0 {
		return fmt.Errorf("must set window.interval or window.period")
	}
	if _, err := p.Window.location(); err != nil {
		return err
	}

	seen := make(map[string]bool, len(p.Shares))
	reserved, poolFloor := 0, 0
	for i, s := range p.Shares {
		if s.Class == "" {
			return fmt.Errorf("shares[%d] must name a class", i)
		}
		if seen[s.Class] {
			return fmt.Errorf("shares[%d] duplicates class %q", i, s.Class)
		}
		seen[s.Class] = true
		if s.ReservedBP < 0 || s.ReservedBP > 10_000 {
			return fmt.Errorf("shares[%d] reserved_bp must be within [0, 10000]", i)
		}
		if s.PoolFloorBP < 0 || s.PoolFloorBP > 10_000 {
			return fmt.Errorf("shares[%d] pool_floor_bp must be within [0, 10000]", i)
		}
		reserved += s.ReservedBP
		poolFloor += s.PoolFloorBP
	}
	// Over-committing the floors would make the guarantee a lie: the shares could
	// not all be honored simultaneously, which is the one property a floor has.
	if reserved > 10_000 {
		return fmt.Errorf("reserved shares sum to %d bp, over-committing the capacity", reserved)
	}
	if poolFloor > 10_000 {
		return fmt.Errorf("pool floors sum to %d bp, over-committing the shared pool", poolFloor)
	}
	return nil
}

// expand renders the partition as ordinary limits: per class, a guaranteed floor
// and then the shared pool, grouped as alternatives so admission tries the floor
// first and falls back to the pool.
//
// Ordering inside the group is load-bearing. Drawing from the pool first would
// let opportunistic traffic burn the shared slack that another class is about to
// need, while the floor sat idle; drawing from the floor first means a class
// spends its own guarantee before competing for anything.
func (p CapacityPartition) expand() []Limit {
	pool := p.poolSize()
	group := p.indexKey()

	enforcement := p.Enforcement
	if enforcement == "" {
		enforcement = EnforceHard
	}

	out := make([]Limit, 0, len(p.Shares)*2)
	for _, s := range p.Shares {
		action := s.OnExceed
		if action == "" {
			action = p.OnExceed
		}

		// Note what is NOT copied onto the limit: the share's Priority. Priority is
		// not carried as an inert field the enforcement path would have to remember
		// to consult — it is compiled into Floor below, where it has teeth. A
		// priority that only exists as metadata is a priority that does not decide
		// anything.
		base := Limit{
			Subject:     p.Subject,
			Dimension:   p.Dimension,
			Window:      p.Window,
			Enforcement: enforcement,
			OnExceed:    action,
			FailPosture: p.FailPosture,
			Class:       s.Class,
			Group:       group,
		}

		if share := p.Total * int64(s.ReservedBP) / 10_000; share > 0 {
			floor := base
			floor.Allowance = share
			floor.Tag = "share:" + s.Class
			out = append(out, floor)
		}

		if pool > 0 {
			// Every class's pool limit names the SAME meter (Tag "pool"), which is
			// what makes it shared. What differs per class is how much of it that
			// class may not touch.
			shared := base
			shared.Allowance = pool
			shared.Tag = "pool"
			shared.Floor = p.poolFloorAbove(s.Priority, pool)
			out = append(out, shared)
		}
	}
	return out
}

// poolFloorAbove sums the pool slices held for classes of strictly higher
// priority than prio.
func (p CapacityPartition) poolFloorAbove(prio int, pool int64) int64 {
	bp := 0
	for _, s := range p.Shares {
		if s.Priority > prio {
			bp += s.PoolFloorBP
		}
	}
	if bp <= 0 {
		return 0
	}
	floor := pool * int64(bp) / 10_000
	if floor >= pool {
		// Never floor a pool out of existence; leave at least one unit claimable
		// so a lower-priority class is throttled rather than permanently excluded.
		floor = pool - 1
	}
	return floor
}
