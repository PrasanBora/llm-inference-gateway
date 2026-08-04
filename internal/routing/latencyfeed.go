package routing

import (
	"context"
	"math/bits"
	"sync"
	"time"
)

// The aggregator behind LatencyTable (08 §5).
//
// LatencyTable is the READ half of the latency signal and is deliberately
// push-based: "periodically pushed into an in-process table; router reads the
// snapshot, never queries a metrics store inline". This file is the WRITE half —
// the thing that watches real request durations and decides what the table says.
//
// Keeping the two halves apart is the whole discipline. Observation happens once
// per completed request, on whatever goroutine finished it; publication happens
// on a timer; the router's read is one atomic pointer load against a map nobody
// is mutating. A router that computed a percentile from raw samples would put an
// O(samples) walk inside the per-request latency budget to answer a question
// whose answer changes on a timescale of minutes.
//
// # Why a log-linear histogram and not an exact window
//
// Three estimators were genuinely available and the choice costs something
// either way:
//
//   - An EXACT SORTED WINDOW has zero estimator error and is four lines long,
//     but it retains every sample and sorts on publish. At a modest 500 rps
//     against one target, a five-minute window is 150k time.Durations held live
//     and re-sorted every publish, on the same heap that is serving requests —
//     and the retained set grows with traffic, which is precisely when the
//     gateway can least afford it.
//   - A BOUNDED RESERVOIR (P², t-digest) fixes the memory and is accurate in the
//     tail, but its error is DATA-DEPENDENT: there is no bound you can state to
//     an operator that holds for an arbitrary latency distribution, and the
//     bimodal case — a provider with a cold path and a warm path, which is the
//     normal case here — is where reservoirs are weakest.
//   - A FIXED LOG-LINEAR HISTOGRAM, chosen, is O(1) per observation with no
//     allocation, O(1) memory per target regardless of traffic, and — the
//     property that decided it — has an error that can be STATED rather than
//     measured. Every reported value is the upper edge of a bucket whose
//     relative width is at most 1/16, so the published figure p̂ and the true
//     window percentile p satisfy p ≤ p̂ < p × 1.0625, always.
//
// Being honest about what that costs: the published number is biased HIGH by up
// to 6.25% and is never exact above 32µs. It is also blind to anything past
// ~17.9 minutes, which is clamped into the top bucket — a request that slow is
// a hung request, and the difference between 18 and 40 minutes changes no
// routing decision.
//
// What the bound buys is exactly what the router needs, which is ORDER and not
// accuracy. Bucket index is monotone in value, so two targets whose true p95
// differ by more than 6.25% can NEVER be published in the wrong order; two that
// differ by less may tie, and a tie falls through to the ranker's deterministic
// tiebreaker (strategy.go) rather than to noise. An estimator accurate to the
// microsecond would not change a single decision that 6.25% does not already
// get right.
//
// The residual error no estimator escapes is sampling error: a percentile over
// a finite window estimates the population percentile whatever the machinery.
// That is what MinSamples exists to bound, and it is why a thinly-sampled target
// is published as UNKNOWN rather than as a confident number.

// Bucket layout: microsecond-valued, 32 sub-buckets per octave.
//
// The index is integer-only — no math.Log on a path that runs once per request —
// taking the value's own exponent as the octave and the bits just below it as
// the sub-bucket:
//
//	octave = bits.Len64(v >> latencySubBits)
//	index  = octave<<(latencySubBits-1) + (v >> octave)
//
// It is continuous across octave boundaries (v=31 → 31, v=32 → 32) and collapses
// to index = v below 32µs, so short durations are stored EXACTLY rather than
// merely closely. Microseconds rather than milliseconds as the unit because the
// linear region is then wide enough that no realistic latency lands in it by
// accident, which keeps the stated 1/16 bound the only error anyone has to
// reason about.
const (
	latencySubBits = 5
	latencySubHalf = 1 << (latencySubBits - 1)

	// latencyBuckets tops out at 1073741823µs ≈ 17.9 minutes. Above that,
	// values clamp into the last bucket.
	latencyBuckets = 432
)

// Defaults for a LatencyFeed.
const (
	// DefaultLatencyWindow is how far back an observation counts.
	//
	// It equals defaultLatencyFreshness on purpose: the window and the freshness
	// bound answer the same question from two sides — how old may the evidence
	// be — and giving them different values would let the router call a reading
	// fresh that was computed from samples it would itself have called stale.
	DefaultLatencyWindow = defaultLatencyFreshness

	// DefaultLatencySlots divides the window into rotating sub-windows. Aging is
	// granular to Window/Slots, so a target that goes silent disappears between
	// Window−Window/Slots and Window later; six slots bounds that ambiguity to
	// 50s for the default window, at a cost of six histograms per target.
	DefaultLatencySlots = 6

	// DefaultLatencyMinSamples is the fewest observations behind a published
	// percentile.
	//
	// Below roughly twenty samples the nearest-rank p95 IS the maximum, and
	// ranking one target's single worst sample against another's genuine tail is
	// not a comparison — it is the ranker chasing noise. Under the threshold the
	// target is published as unknown, which the router reads as "kept, unranked"
	// (route.go): the correct degradation, since absence of evidence that a
	// target is slow is not evidence that it is.
	DefaultLatencyMinSamples = 20

	// DefaultLatencyPublishInterval is a sixth of the default freshness bound,
	// so a reading is at most that far behind when the router reads it and the
	// decision's Stale list reports real aggregation outages rather than the
	// publish cadence's own lag.
	DefaultLatencyPublishInterval = 30 * time.Second
)

// latencyPercentile is the rank this feed publishes, in percent. It is fixed
// rather than configurable because LatencySource names exactly one percentile;
// a knob here would let a deployment publish a p50 through a field called P95.
const latencyPercentile = 95

// LatencyFeedOptions configures a LatencyFeed. The zero value is the documented
// default in every field.
type LatencyFeedOptions struct {
	// Window is how long an observation counts toward the published percentile.
	Window time.Duration

	// Slots is how many rotating sub-windows the window is divided into.
	Slots int

	// MinSamples is the fewest observations in the window before a target's
	// percentile is published at all.
	MinSamples int
}

// LatencyFeed observes per-target request durations and publishes p95 estimates
// into a LatencyTable (08 §5).
//
// It is safe for concurrent use: Observe is called from request goroutines and
// Publish from a background loop.
type LatencyFeed struct {
	tbl        *LatencyTable
	slot       time.Duration
	slots      int
	minSamples uint64

	// mu guards only the target→ring MAP, never the counters inside a ring. The
	// split matters: a single lock over both would make every observation
	// contend with every other target's observation and with the whole publish
	// walk, turning an O(1) counter bump into a fleet-wide serialization point.
	mu  sync.RWMutex
	per map[string]*latencyRing
}

// latencyRing is one target's sliding window: a fixed ring of sub-window
// histograms, indexed by wall-clock epoch modulo the ring length.
//
// Rotation is LAZY — a slot is zeroed when an observation first lands in it
// under a new epoch — rather than swept on a timer. A target that goes quiet
// therefore costs nothing at all until it speaks again, which is the common case
// for the long tail of a candidate pool.
type latencyRing struct {
	mu    sync.Mutex
	slots []latencySlot
}

type latencySlot struct {
	epoch int64
	n     uint64
	b     [latencyBuckets]uint32
}

// NewLatencyFeed builds an aggregator over a table.
//
// A nil table has one built for it, which is the expected wiring: the feed owns
// the table and hands it to Signals.Latency via Table(). Passing one in is for
// the case where something else already published into it.
func NewLatencyFeed(tbl *LatencyTable, opts LatencyFeedOptions) *LatencyFeed {
	if tbl == nil {
		tbl = NewLatencyTable()
	}
	if opts.Window <= 0 {
		opts.Window = DefaultLatencyWindow
	}
	if opts.Slots <= 0 {
		opts.Slots = DefaultLatencySlots
	}
	if opts.MinSamples <= 0 {
		opts.MinSamples = DefaultLatencyMinSamples
	}

	slot := opts.Window / time.Duration(opts.Slots)
	if slot <= 0 {
		// A window finer than its own slot count cannot rotate. One slot makes
		// it a tumbling window, which is degraded but coherent — better than a
		// division by zero on a config nobody validated.
		slot = opts.Window
		opts.Slots = 1
	}

	return &LatencyFeed{
		tbl:        tbl,
		slot:       slot,
		slots:      opts.Slots,
		minSamples: uint64(opts.MinSamples),
		per:        map[string]*latencyRing{},
	}
}

// Table is the read side to hand to Signals.Latency.
func (f *LatencyFeed) Table() *LatencyTable { return f.tbl }

// Observe records one completed request's duration against a target.
//
// The instant is a PARAMETER rather than a call to time.Now inside, for the same
// reason BreakerHealth.Refresh takes one: the caller already knows when the
// request ended, and a feed that reads the clock itself cannot be tested without
// sleeping. It also means an observation carries the time it describes rather
// than the time it was reported, so a delayed hand-off ages correctly.
//
// It is O(1), allocation-free, and takes only the observed target's lock.
func (f *LatencyFeed) Observe(t Target, d time.Duration, at time.Time) {
	if t.IsZero() {
		return
	}
	if d < 0 {
		// A negative duration is a clock artifact, not a fast request. Recording
		// it as zero keeps it from being the whole distribution's floor.
		d = 0
	}

	epoch := at.UnixNano() / int64(f.slot)
	r := f.ringFor(targetKey(t))

	idx := int(epoch % int64(len(r.slots)))
	if idx < 0 {
		// Only reachable for pre-1970 instants, i.e. a zero time.Time that a
		// caller forgot to fill in. Cheap insurance against an index panic on
		// the request path.
		idx += len(r.slots)
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	s := &r.slots[idx]
	if epoch < s.epoch {
		// An observation older than what this slot already holds is, by the
		// modular indexing, at least a full window old. Dropping it gives the
		// same answer aging would give it one publish later.
		return
	}
	if epoch > s.epoch {
		// The slot has come around again; everything in it predates the window.
		s.epoch = epoch
		s.n = 0
		clear(s.b[:])
	}
	s.n++
	s.b[latencyBucket(d.Microseconds())]++
}

// Publish computes every live target's percentile and replaces the table.
//
// This is the out-of-band half of 08 §5: call it from a background loop — Run is
// that loop — never from a request. It must also be the only publisher into the
// table it owns, since LatencyTable.Publish replaces the map wholesale and a
// second publisher would silently drop every target this one measures.
//
// The replacement is wholesale (LatencyTable.Publish swaps one pointer) rather
// than per-target. That is not a micro-optimization: within a single decision
// the ranker COMPARES candidates' percentiles against each other, so a table
// updated key by key could hand one candidate a new reading and its rival an old
// one and produce an order that never existed in any snapshot.
func (f *LatencyFeed) Publish(now time.Time) {
	epoch := now.UnixNano() / int64(f.slot)
	oldest := epoch - int64(f.slots) + 1

	// Snapshot the ring set under a read lock and release it before touching any
	// of them. Holding the map lock across the whole walk would block every
	// Observe for the length of a publish, which is the one place this design
	// could push aggregation cost back onto the request path.
	f.mu.RLock()
	keys := make([]string, 0, len(f.per))
	rings := make([]*latencyRing, 0, len(f.per))
	for k, r := range f.per {
		keys = append(keys, k)
		rings = append(rings, r)
	}
	f.mu.RUnlock()

	next := make(map[string]Latency, len(keys))
	var idle []string
	for i, r := range rings {
		p95, n := r.percentile(oldest)
		switch {
		case n == 0:
			// No traffic anywhere in the window. The target is dropped from the
			// table AND from the ring set: it must go UNKNOWN rather than keep
			// reporting the percentile it had when it was busy, because
			// Latency.Known == false means "kept, unranked" while a stale number
			// means "confidently wrong" — and the router has no way to tell the
			// second one from a real measurement.
			idle = append(idle, keys[i])
		case n >= f.minSamples:
			next[keys[i]] = Latency{Known: true, P95: p95, AsOf: now}
		default:
			// Live but too thinly sampled to rank on. Omitted from the table
			// (unknown) while its ring is kept, since it is still accumulating.
		}
	}

	f.tbl.Publish(next)
	f.evict(idle, oldest)
}

// Run publishes on a cadence until the context is cancelled.
//
// A non-positive interval uses DefaultLatencyPublishInterval. The cadence should
// stay well under Freshness.Latency: publishing AT the bound would leave every
// reading marginally stale by the time it was read and fill the decision's Stale
// list with the feed's own lag, which is the fastest way to teach an operator to
// ignore it.
func (f *LatencyFeed) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = DefaultLatencyPublishInterval
	}
	t := time.NewTicker(interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			f.Publish(now)
		}
	}
}

// ringFor finds or creates a target's ring.
//
// Read-locked on the hit path because that is every observation after a target's
// first: the write lock is taken once per target for the process lifetime, not
// once per request.
func (f *LatencyFeed) ringFor(key string) *latencyRing {
	f.mu.RLock()
	r := f.per[key]
	f.mu.RUnlock()
	if r != nil {
		return r
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	if r = f.per[key]; r != nil {
		return r
	}
	r = &latencyRing{slots: make([]latencySlot, f.slots)}
	f.per[key] = r
	return r
}

// evict drops rings that hold nothing inside the window, so a target removed
// from config or renamed by a deploy does not retain its histograms forever.
func (f *LatencyFeed) evict(keys []string, oldest int64) {
	if len(keys) == 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range keys {
		r := f.per[k]
		if r == nil {
			continue
		}
		// Re-checked under the map lock because an observation may have landed
		// between the walk and here. Deleting a ring that just took traffic
		// would throw those samples away for nothing.
		r.mu.Lock()
		empty := true
		for i := range r.slots {
			if r.slots[i].n > 0 && r.slots[i].epoch >= oldest {
				empty = false
				break
			}
		}
		r.mu.Unlock()
		if empty {
			delete(f.per, k)
		}
	}
}

// percentile estimates the window's p95 and reports how many samples it rests
// on, so the caller can decide whether that is enough to publish.
func (r *latencyRing) percentile(oldest int64) (time.Duration, uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var total uint64
	for i := range r.slots {
		if r.slots[i].epoch >= oldest {
			total += r.slots[i].n
		}
	}
	if total == 0 {
		return 0, 0
	}

	// Nearest-rank: the p95 is the value at position ceil(0.95·N) of the sorted
	// sample. Integer arithmetic rather than a float rank because the two round
	// differently on either side of a bucket edge, and the float buys nothing —
	// the bucket is 6.25% wide, so a half-position disagreement about which
	// sample is the 95th is noise inside noise.
	rank := (total*latencyPercentile + 99) / 100

	var cum uint64
	for b := range latencyBuckets {
		for i := range r.slots {
			if r.slots[i].epoch >= oldest {
				cum += uint64(r.slots[i].b[b])
			}
		}
		if cum >= rank {
			return time.Duration(latencyBucketUpper(b)) * time.Microsecond, total
		}
	}
	// Unreachable while cum sums to total, but a percentile function that could
	// fall off the end and return zero would report the slowest target on the
	// fleet as the fastest.
	return time.Duration(latencyBucketUpper(latencyBuckets-1)) * time.Microsecond, total
}

// latencyBucket maps a microsecond duration to its histogram index.
func latencyBucket(us int64) int {
	if us <= 0 {
		return 0
	}
	v := uint64(us)
	octave := bits.Len64(v >> latencySubBits)
	i := octave<<(latencySubBits-1) + int(v>>octave)
	if i >= latencyBuckets {
		return latencyBuckets - 1
	}
	return i
}

// latencyBucketUpper returns the largest microsecond value a bucket holds.
//
// The UPPER edge rather than the lower or the midpoint, which makes the
// published figure an upper bound on the true percentile. That choice has a
// cost and it is worth naming: a target whose true p95 sits within one bucket
// width below a policy's max_latency can be dropped by quantization alone
// (route.go's DropLatencyBound). The alternative — reporting the lower edge —
// would instead ADMIT a target measurably past the operator's bound, and a
// bound that the estimator can silently widen is not a bound. Over-stating by
// at most 6.25% costs a marginal candidate; under-stating breaks the promise
// the setting makes.
func latencyBucketUpper(i int) int64 {
	if i < latencySubHalf {
		// The linear region: one bucket per microsecond, exact.
		return int64(i)
	}
	octave := i>>(latencySubBits-1) - 1
	sub := int64(i - octave<<(latencySubBits-1))
	return ((sub + 1) << octave) - 1
}
