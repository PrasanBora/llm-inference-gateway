package routing

import (
	"context"
	"sort"
	"sync"
	"testing"
	"time"
)

// These tests assert the two properties the router actually depends on, and
// nothing about the estimator's internals beyond them:
//
//	the published ORDER of targets matches the order of their true percentiles;
//	a target nobody has called recently reports UNKNOWN, not its old number.
//
// Everything else — the bucket layout, the ring rotation — is tested only where
// getting it wrong would break one of those two.

// latencyBase is slot-aligned for every slot count these tests use, so an epoch
// boundary is never accidentally the thing under test.
var latencyBase = time.Unix(1767225600, 0).UTC() // 2026-01-01T00:00:00Z

// samples generates n deterministic durations in [lo, hi), at whole-microsecond
// resolution so nothing is lost to Duration truncation.
func samples(n int, lo, hi time.Duration, seed uint64) []time.Duration {
	span := int64(hi-lo) / int64(time.Microsecond)
	out := make([]time.Duration, n)
	s := seed
	for i := range out {
		s = s*6364136223846793005 + 1442695040888963407
		out[i] = lo + time.Duration(int64(s>>33)%span)*time.Microsecond
	}
	return out
}

// trueP95 is the nearest-rank p95 of a sample, computed the expensive exact way
// the feed deliberately does not.
func trueP95(in []time.Duration) time.Duration {
	cp := append([]time.Duration(nil), in...)
	sort.Slice(cp, func(i, j int) bool { return cp[i] < cp[j] })
	rank := (len(cp)*95 + 99) / 100
	return cp[rank-1]
}

// quantized is what an exact p95 must round to once it has been through the
// histogram: the upper edge of its own bucket.
func quantized(d time.Duration) time.Duration {
	return time.Duration(latencyBucketUpper(latencyBucket(d.Microseconds()))) * time.Microsecond
}

func feed(t *testing.T, opts LatencyFeedOptions) *LatencyFeed {
	t.Helper()
	return NewLatencyFeed(nil, opts)
}

func observeAll(f *LatencyFeed, tg Target, ds []time.Duration, at time.Time) {
	for _, d := range ds {
		f.Observe(tg, d, at)
	}
}

var (
	fastT  = Target{Provider: "b", Model: fastTarget}
	cheapT = Target{Provider: "a", Model: cheapTarget}
	richT  = Target{Provider: "c", Model: richTarget}
)

// --- the estimator ----------------------------------------------------------

func TestTheP95EstimateIsOrderCorrectAgainstAKnownDistribution(t *testing.T) {
	f := feed(t, LatencyFeedOptions{Window: time.Minute, Slots: 4, MinSamples: 10})

	// Three distributions whose tails are separated by far more than one bucket
	// width, which is the regime the router cares about: it needs to know which
	// provider is slow, not by how many microseconds.
	dists := []struct {
		target Target
		ds     []time.Duration
	}{
		{fastT, samples(400, 30*time.Millisecond, 90*time.Millisecond, 1)},
		{cheapT, samples(400, 180*time.Millisecond, 520*time.Millisecond, 2)},
		{richT, samples(400, 900*time.Millisecond, 2200*time.Millisecond, 3)},
	}
	for _, d := range dists {
		observeAll(f, d.target, d.ds, latencyBase)
	}
	f.Publish(latencyBase)

	var published []time.Duration
	for _, d := range dists {
		got := f.Table().LatencyP95(d.target)
		if !got.Known {
			t.Fatalf("%s: unknown after %d observations", d.target, len(d.ds))
		}
		want := trueP95(d.ds)

		// The histogram preserves RANK exactly — the bucket index is monotone in
		// value, so the rank-th sample always lands in its own bucket — which
		// makes the published figure exactly the quantization of the exact
		// answer. Anything else means the counting, not the estimator, is wrong.
		if got.P95 != quantized(want) {
			t.Errorf("%s: p95 = %v, want %v (exact %v quantized)",
				d.target, got.P95, quantized(want), want)
		}

		// And the error bound the comment in latencyfeed.go promises an
		// operator: never under-stated, never more than 6.25% over.
		if got.P95 < want {
			t.Errorf("%s: p95 %v under-states the true %v", d.target, got.P95, want)
		}
		if 16*got.P95 >= 17*want {
			t.Errorf("%s: p95 %v exceeds the stated 1/16 bound over %v",
				d.target, got.P95, want)
		}
		published = append(published, got.P95)
	}

	// The property everything above exists to serve.
	if !(published[0] < published[1] && published[1] < published[2]) {
		t.Errorf("published order = %v, want ascending — the ranker would invert two providers",
			published)
	}
}

func TestTheBucketLayoutHoldsItsStatedErrorBound(t *testing.T) {
	// A sweep across every octave the feed can represent, plus the boundaries
	// where the linear region meets the logarithmic one.
	for _, us := range []int64{1, 15, 31, 32, 33, 63, 64, 1000, 50_000, 999_999,
		1_500_000, 30_000_000, 600_000_000, 1_073_741_823} {
		got := latencyBucketUpper(latencyBucket(us))
		if got < us {
			t.Errorf("%dµs reports %dµs, which under-states it", us, got)
		}
		if 16*got >= 17*us {
			t.Errorf("%dµs reports %dµs, past the 1/16 relative bound", us, got)
		}
	}

	// Below the linear region the layout is not merely close, it is exact.
	for us := int64(0); us < latencySubHalf*2; us++ {
		if got := latencyBucketUpper(latencyBucket(us)); got != us {
			t.Fatalf("%dµs is in the linear region but reports %dµs", us, got)
		}
	}

	// Monotonicity is the order guarantee itself: if index ever went backwards,
	// a slower target could publish a faster number.
	prev := -1
	for us := int64(1); us < 4_000_000_000; us = us + us/8 + 1 {
		b := latencyBucket(us)
		if b < prev {
			t.Fatalf("bucket(%dµs) = %d, below the previous %d", us, b, prev)
		}
		prev = b
	}

	// Anything past the top bucket clamps rather than panicking or wrapping.
	if b := latencyBucket(int64(48*time.Hour) / int64(time.Microsecond)); b != latencyBuckets-1 {
		t.Errorf("a 48h duration lands in bucket %d, want the clamped top %d", b, latencyBuckets-1)
	}
}

// --- aging ------------------------------------------------------------------

func TestAQuietTargetAgesToUnknownRatherThanKeepingItsPercentile(t *testing.T) {
	// slot = 15s, so the window holds four slots.
	f := feed(t, LatencyFeedOptions{Window: time.Minute, Slots: 4, MinSamples: 5})

	slow := samples(200, 2*time.Second, 3*time.Second, 7)
	fast := samples(200, 20*time.Millisecond, 40*time.Millisecond, 8)

	observeAll(f, richT, slow, latencyBase)
	observeAll(f, fastT, fast, latencyBase)
	f.Publish(latencyBase)

	if got := f.Table().LatencyP95(richT); !got.Known {
		t.Fatal("the busy target is unknown immediately after publishing")
	}

	// richT now goes silent. fastT keeps talking, so the feed is demonstrably
	// still running and the difference is the traffic, not the loop.
	for _, offset := range []time.Duration{20 * time.Second, 40 * time.Second, 75 * time.Second} {
		at := latencyBase.Add(offset)
		observeAll(f, fastT, fast, at)
		f.Publish(at)
	}

	quiet := f.Table().LatencyP95(richT)
	if quiet.Known {
		t.Errorf("a target with no traffic for 75s still reports p95 %v — a stale "+
			"number is confidently wrong, where unknown is merely unranked", quiet.P95)
	}
	if quiet.P95 != 0 || !quiet.AsOf.IsZero() {
		t.Errorf("aged-out reading = %+v, want the zero Latency", quiet)
	}

	// The still-busy target is untouched by the eviction.
	if live := f.Table().LatencyP95(fastT); !live.Known {
		t.Error("the target that never stopped receiving traffic went unknown")
	}
}

func TestSamplesOlderThanTheWindowStopCounting(t *testing.T) {
	f := feed(t, LatencyFeedOptions{Window: time.Minute, Slots: 4, MinSamples: 5})

	// A burst of slow requests, then nothing but fast ones for a full window.
	observeAll(f, cheapT, samples(200, 4*time.Second, 5*time.Second, 11), latencyBase)
	f.Publish(latencyBase)
	slow := f.Table().LatencyP95(cheapT)
	if !slow.Known || slow.P95 < 4*time.Second {
		t.Fatalf("initial p95 = %+v, want the slow burst", slow)
	}

	fast := samples(200, 10*time.Millisecond, 20*time.Millisecond, 12)
	for i := 1; i <= 5; i++ {
		at := latencyBase.Add(time.Duration(i) * 15 * time.Second)
		observeAll(f, cheapT, fast, at)
		f.Publish(at)
	}

	got := f.Table().LatencyP95(cheapT)
	if !got.Known {
		t.Fatal("a continuously busy target went unknown")
	}
	if got.P95 > 50*time.Millisecond {
		t.Errorf("p95 = %v after a full window of fast requests — the old burst is "+
			"still in the window", got.P95)
	}
}

func TestAThinlySampledTargetIsUnknownRatherThanConfident(t *testing.T) {
	f := feed(t, LatencyFeedOptions{Window: time.Minute, Slots: 4, MinSamples: 20})

	// Three requests. The nearest-rank p95 of three samples is the maximum,
	// which is a statistic about one request, not about a provider.
	observeAll(f, cheapT, samples(3, time.Second, 2*time.Second, 13), latencyBase)
	f.Publish(latencyBase)

	if got := f.Table().LatencyP95(cheapT); got.Known {
		t.Errorf("published p95 %v from 3 samples", got.P95)
	}

	// It becomes known once there is enough to measure, without losing the
	// samples it was already holding.
	observeAll(f, cheapT, samples(30, time.Second, 2*time.Second, 14), latencyBase)
	f.Publish(latencyBase)
	if got := f.Table().LatencyP95(cheapT); !got.Known {
		t.Error("still unknown at 33 samples with MinSamples=20")
	}
}

// --- freshness --------------------------------------------------------------

func TestLatencyAsOfDrivesTheRoutersStalenessReport(t *testing.T) {
	f := feed(t, LatencyFeedOptions{Window: time.Minute, Slots: 4, MinSamples: 10})
	for _, tg := range []Target{cheapT, fastT, richT} {
		observeAll(f, tg, samples(50, 100*time.Millisecond, 200*time.Millisecond, 21), latencyBase)
	}
	f.Publish(latencyBase)

	sig := signals(func(s *Signals) {
		s.Latency = f.Table()
		s.Freshness = Freshness{Latency: time.Minute}
	})
	c := compiled(t, policies())

	fresh := route(t, c, sig, Request{Now: latencyBase.Add(30 * time.Second)})
	for _, st := range fresh.Stale {
		if st.Signal == "latency" {
			t.Fatalf("a 30s-old reading is reported stale against a 1m bound: %+v", st)
		}
	}

	stale := route(t, c, sig, Request{Now: latencyBase.Add(5 * time.Minute)})
	var found *Staleness
	for i := range stale.Stale {
		if stale.Stale[i].Signal == "latency" {
			found = &stale.Stale[i]
			break
		}
	}
	if found == nil {
		t.Fatal("a 5m-old reading against a 1m bound is not reported stale — the " +
			"AsOf stamp is not reaching the router")
	}
	if found.Age != 5*time.Minute || found.Bound != time.Minute {
		t.Errorf("staleness = %+v, want age 5m against bound 1m", *found)
	}

	// An aged-out target reports NO staleness rather than infinite staleness:
	// a zero AsOf is an absent claim, and reporting it would bury the real ones.
	f.Publish(latencyBase.Add(10 * time.Minute))
	empty := route(t, c, sig, Request{Now: latencyBase.Add(10 * time.Minute)})
	for _, st := range empty.Stale {
		if st.Signal == "latency" {
			t.Errorf("an evicted target is reported stale: %+v", st)
		}
	}
}

func TestTheFeedMakesLowestLatencyRankable(t *testing.T) {
	f := feed(t, LatencyFeedOptions{Window: time.Minute, Slots: 4, MinSamples: 10})
	observeAll(f, fastT, samples(100, 20*time.Millisecond, 40*time.Millisecond, 31), latencyBase)
	observeAll(f, cheapT, samples(100, 300*time.Millisecond, 500*time.Millisecond, 32), latencyBase)
	observeAll(f, richT, samples(100, 2*time.Second, 3*time.Second, 33), latencyBase)
	f.Publish(latencyBase)

	sig := signals(func(s *Signals) { s.Latency = f.Table() })
	c := compiled(t, policies(func(p *Policy) { p.Strategy = StrategyLowestLatency }))

	d := route(t, c, sig, Request{Now: latencyBase})
	if got := primary(t, d); got != fastTarget {
		t.Errorf("primary = %q, want the measurably fastest target", got)
	}
	if len(d.Plan) != 3 || d.Plan[1].Model != cheapTarget || d.Plan[2].Model != richTarget {
		t.Errorf("plan = %v, want ascending p95 — the failover order is ranked too", d.Targets())
	}
}

// --- publication ------------------------------------------------------------

func TestPublishingIsAtomicForAConcurrentReader(t *testing.T) {
	// One slot, so each epoch's observations fully replace the last: the two
	// targets swap which of them is slow on every publish, and any reading that
	// is not one of the two published values is a torn one.
	f := feed(t, LatencyFeedOptions{Window: 10 * time.Millisecond, Slots: 1, MinSamples: 1})

	const (
		quick = 50 * time.Millisecond
		slow  = 500 * time.Millisecond
	)
	wantQuick, wantSlow := quantized(quick), quantized(slow)

	stop := make(chan struct{})
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		for gen := range 400 {
			at := latencyBase.Add(time.Duration(gen) * 10 * time.Millisecond)
			a, b := quick, slow
			if gen%2 == 1 {
				a, b = slow, quick
			}
			for range 20 {
				f.Observe(fastT, a, at)
				f.Observe(richT, b, at)
			}
			f.Publish(at)
		}
		close(stop)
	}()

	// Two readers, because the failure this guards against — a reader walking a
	// map another goroutine is writing — needs concurrent readers to surface
	// under -race at all.
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, tg := range []Target{fastT, richT} {
					l := f.Table().LatencyP95(tg)
					if !l.Known {
						// Only legal before the first publish.
						if l.P95 != 0 || !l.AsOf.IsZero() {
							t.Errorf("unknown reading carries data: %+v", l)
							return
						}
						continue
					}
					if l.AsOf.IsZero() {
						t.Errorf("%s: known reading with no AsOf: %+v", tg, l)
						return
					}
					if l.P95 != wantQuick && l.P95 != wantSlow {
						t.Errorf("%s: p95 %v is neither published value (%v/%v) — the "+
							"reader observed a partially built table", tg, l.P95, wantQuick, wantSlow)
						return
					}
				}
			}
		}()
	}

	wg.Wait()
}

func TestRunPublishesUntilCancelled(t *testing.T) {
	f := feed(t, LatencyFeedOptions{Window: time.Minute, Slots: 4, MinSamples: 1})
	observeAll(f, cheapT, samples(50, 10*time.Millisecond, 20*time.Millisecond, 41), time.Now())

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.Run(ctx, time.Millisecond)
	}()

	deadline := time.After(5 * time.Second)
	for {
		if f.Table().LatencyP95(cheapT).Known {
			break
		}
		select {
		case <-deadline:
			t.Fatal("Run never published")
		default:
		}
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return on cancellation — the loop leaks (ADR-0015)")
	}
}
