package cost

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// blockingSink holds every Write until released, so the buffer can be driven full
// deterministically without sleeping.
type blockingSink struct {
	entered chan struct{}
	release chan struct{}

	mu      sync.Mutex
	written int
}

func newBlockingSink() *blockingSink {
	return &blockingSink{
		entered: make(chan struct{}, 64),
		release: make(chan struct{}),
	}
}

func (s *blockingSink) Write(_ context.Context, batch []Record) error {
	s.entered <- struct{}{}
	<-s.release
	s.mu.Lock()
	s.written += len(batch)
	s.mu.Unlock()
	return nil
}

func (s *blockingSink) Written() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.written
}

// TestEmitNeverReturnsAnErrorThatCouldFailARequest is the §10.1 contract stated
// as a type property: Emit has no return value at all, so no call site on the
// request path can propagate a metering failure into a served request.
func TestEmitNeverReturnsAnErrorThatCouldFailARequest(t *testing.T) {
	m := reflect.TypeOf(&Emitter{})
	emit, ok := m.MethodByName("Emit")
	if !ok {
		t.Fatal("Emitter has no Emit method")
	}
	if n := emit.Type.NumOut(); n != 0 {
		t.Errorf("Emit returns %d values; it must return none, so a metering "+
			"failure cannot be propagated into a served request (15 §10.1, 04 §2.9)", n)
	}
	if _, ok := m.MethodByName("EmitAll"); ok {
		if n := reflect.ValueOf((&Emitter{}).EmitAll).Type().NumOut(); n != 0 {
			t.Errorf("EmitAll returns %d values, want none", n)
		}
	}
}

// TestEmitterDropsRatherThanBlocksWhenFull is the drop policy of §10.2 and
// 04 §9.3: when the buffer fills, the emitter refuses records and counts them. It
// does not wait, and the request path does not notice.
func TestEmitterDropsRatherThanBlocksWhenFull(t *testing.T) {
	sink := newBlockingSink()
	var dropped []string
	var mu sync.Mutex

	e := NewEmitter(sink, EmitterOptions{
		Buffer:        4,
		BatchSize:     1,
		FlushInterval: time.Millisecond,
		WriteTimeout:  time.Second,
		OnDrop: func(r Record) {
			mu.Lock()
			dropped = append(dropped, r.RecordID)
			mu.Unlock()
		},
	})

	// Let the flush goroutine take one record and park inside the sink, so
	// nothing drains from here on.
	e.Emit(Record{RecordID: "in-flight"})
	<-sink.entered

	// Fill the buffer, then overflow it. Every Emit must return promptly.
	const overflow = 200
	start := time.Now()
	for i := 0; i < overflow; i++ {
		e.Emit(Record{RecordID: "r"})
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("%d Emits took %s; Emit blocked, which would put metering on the "+
			"request's critical path (15 §10.1)", overflow, elapsed)
	}

	stats := e.Stats()
	if stats.Dropped == 0 {
		t.Fatal("nothing was dropped despite a full buffer and a stalled sink")
	}
	if stats.Dropped+stats.Enqueued != overflow+1 {
		t.Errorf("enqueued %d + dropped %d != %d emitted; the loss must be counted, "+
			"because a gap nobody can see is indistinguishable from spend that never "+
			"happened (04 §9.3)", stats.Enqueued, stats.Dropped, overflow+1)
	}
	// Buffer capacity plus the one record parked in the sink bounds what can be
	// held; everything beyond that is dropped, never buffered without bound.
	if stats.Enqueued > 4+1+1 {
		t.Errorf("enqueued %d records into a buffer of 4; the bound is what keeps "+
			"metering from becoming an OOM under a slow sink (§10.2)", stats.Enqueued)
	}

	mu.Lock()
	hooked := len(dropped)
	mu.Unlock()
	if hooked != int(stats.Dropped) {
		t.Errorf("OnDrop fired %d times for %d drops", hooked, stats.Dropped)
	}

	close(sink.release)
	if err := e.Close(context.Background()); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestEmitterFlushesByBatchSizeAndByInterval(t *testing.T) {
	sink := NewMemorySink()
	e := NewEmitter(sink, EmitterOptions{
		Buffer: 64, BatchSize: 4, FlushInterval: 5 * time.Millisecond,
		WriteTimeout: time.Second,
	})
	t.Cleanup(func() { _ = e.Close(context.Background()) })

	for i := 0; i < 4; i++ {
		e.Emit(Record{RecordID: "batched"})
	}
	waitFor(t, func() bool { return sink.Len() == 4 }, "a full batch to flush")

	// A single record must not wait for a batch that will never fill: without the
	// interval a quiet gateway would hold its last records until shutdown.
	e.Emit(Record{RecordID: "lonely"})
	waitFor(t, func() bool { return sink.Len() == 5 }, "the flush interval to fire")

	// Wait on the COUNTER, not just the sink. The emitter writes to the sink and
	// then increments Flushed, so those two are observably out of order for a
	// moment; asserting the counter the instant sink.Len() reaches 5 reads that
	// intermediate state and fails intermittently. The ordering is inherent —
	// you cannot count a flush before performing it — so it is the test that has
	// to wait, not the emitter that has to change.
	waitFor(t, func() bool { return e.Stats().Flushed == 5 }, "the flush counter to settle")

	if got := e.Stats().Flushed; got != 5 {
		t.Errorf("Stats.Flushed = %d, want 5", got)
	}
}

func TestEmitterSurvivesASinkThatFails(t *testing.T) {
	// 04 §9.3: a telemetry backend outage must not take down the request path. A
	// failed write loses its batch, counts it, and is not retried — retrying
	// behind a sink that cannot keep up would convert bounded loss into unbounded
	// memory growth.
	failing := SinkFunc(func(context.Context, []Record) error {
		return errors.New("ledger unreachable")
	})
	e := NewEmitter(failing, EmitterOptions{
		Buffer: 32, BatchSize: 2, FlushInterval: time.Millisecond, WriteTimeout: time.Second,
	})

	for i := 0; i < 10; i++ {
		e.Emit(Record{RecordID: "doomed"})
	}
	if err := e.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}

	stats := e.Stats()
	if stats.FlushFailures == 0 {
		t.Error("no flush failures recorded despite every write failing")
	}
	if stats.Flushed != 0 {
		t.Errorf("Stats.Flushed = %d, want 0", stats.Flushed)
	}
	if stats.Dropped != 10 {
		t.Errorf("Stats.Dropped = %d, want all 10 records accounted for as lost", stats.Dropped)
	}
}

func TestCloseDrainsWhatWasAlreadyAccepted(t *testing.T) {
	// Shutdown is the one place blocking is allowed, and it is not on a request:
	// it is where §10.2's bounded loss drops to near zero for a graceful stop.
	sink := NewMemorySink()
	e := NewEmitter(sink, EmitterOptions{
		Buffer: 128, BatchSize: 1000, FlushInterval: time.Hour, WriteTimeout: time.Second,
	})

	for i := 0; i < 50; i++ {
		e.Emit(Record{RecordID: "pending"})
	}
	if err := e.Close(context.Background()); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := sink.Len(); got != 50 {
		t.Errorf("sink holds %d records after Close, want all 50 drained", got)
	}
	if got := e.Stats().Dropped; got != 0 {
		t.Errorf("Stats.Dropped = %d after a graceful close, want 0", got)
	}
}

func TestCloseIsBoundedByItsContext(t *testing.T) {
	// A shutdown grace period must be honored even when the sink is unresponsive,
	// and records still buffered are counted as dropped rather than vanishing.
	sink := newBlockingSink()
	e := NewEmitter(sink, EmitterOptions{
		Buffer: 32, BatchSize: 1, FlushInterval: time.Millisecond, WriteTimeout: time.Minute,
	})

	e.Emit(Record{RecordID: "stuck"})
	<-sink.entered
	for i := 0; i < 5; i++ {
		e.Emit(Record{RecordID: "orphan"})
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	err := e.Close(ctx)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Close = %v, want a deadline error so shutdown stays bounded", err)
	}
	if got := e.Stats().Dropped; got == 0 {
		t.Error("records abandoned at shutdown were not counted as dropped; the gap " +
			"must be visible (§10.2)")
	}

	close(sink.release)
}

func TestEmitAfterCloseIsCountedAndDoesNotPanic(t *testing.T) {
	// Egress can race shutdown, and a panic on the request path would be an
	// outage caused by the telemetry that exists to describe it.
	e := NewEmitter(NewMemorySink(), DefaultEmitterOptions())
	if err := e.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	before := e.Stats().Dropped
	e.Emit(Record{RecordID: "too-late"})
	e.EmitAll([]Record{{RecordID: "also-too-late"}})

	if got := e.Stats().Dropped; got != before+2 {
		t.Errorf("Stats.Dropped = %d, want %d: a post-shutdown drop is still a drop",
			got, before+2)
	}
	// Close is idempotent, because shutdown paths overlap.
	if err := e.Close(context.Background()); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestEmitterIsSafeUnderConcurrentEmission(t *testing.T) {
	// Every in-flight request emits from its own goroutine.
	sink := NewMemorySink()
	e := NewEmitter(sink, EmitterOptions{
		Buffer: 4096, BatchSize: 16, FlushInterval: time.Millisecond, WriteTimeout: time.Second,
	})

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				e.Emit(Record{
					RecordID:  "concurrent",
					Principal: testPrincipal(),
					Currency:  "USD",
				})
			}
		}()
	}
	wg.Wait()
	if err := e.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	stats := e.Stats()
	if stats.Enqueued+stats.Dropped != 800 {
		t.Errorf("enqueued %d + dropped %d != 800", stats.Enqueued, stats.Dropped)
	}
	if sink.Len() != int(stats.Flushed) {
		t.Errorf("sink holds %d but Stats.Flushed = %d", sink.Len(), stats.Flushed)
	}
}

func TestMemorySinkAggregatesAsRecordsLand(t *testing.T) {
	// §10.3: the aggregate answers the questions, the raw stream survives for
	// audit and re-aggregation along a dimension nobody has asked for yet.
	sink := NewMemorySink()
	e := NewEmitter(sink, EmitterOptions{
		Buffer: 256, BatchSize: 8, FlushInterval: time.Millisecond, WriteTimeout: time.Second,
	})

	records := spendFixture()
	e.EmitAll(records)
	if err := e.Close(context.Background()); err != nil {
		t.Fatal(err)
	}

	if got := sink.Len(); got != len(records) {
		t.Fatalf("sink holds %d raw records, want %d", got, len(records))
	}
	if got := len(sink.Records()); got != len(records) {
		t.Errorf("Records() returned %d, want %d", got, len(records))
	}

	var reader SpendReader = sink
	if got := reader.Spend(Subject{Dimension: DimTeam, ID: "support"}).ActualCost; got != 3800 {
		t.Errorf("team support spend through the sink = %s, want 3800", got)
	}
	if got := sink.Aggregator().Total().ActualCost; got != 8500 {
		t.Errorf("sink aggregate = %s, want 8500", got)
	}
}

// TestMeterWiresTheSubsystemFromOneConfig exercises the assembled seam the
// gateway integrates: config -> price store -> ledger -> emitter -> sink.
func TestMeterWiresTheSubsystemFromOneConfig(t *testing.T) {
	cfg := Defaults()
	cfg.Org = "acme"
	cfg.BaselineModel = "anthropic/claude-opus-5"
	cfg.Emitter.BatchSize = 1
	cfg.Emitter.FlushInterval = time.Millisecond

	if err := cfg.Validate(); err != nil {
		t.Fatalf("Defaults did not validate: %v", err)
	}

	sink := NewMemorySink()
	meter, err := NewMeter(cfg, sink)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = meter.Close(context.Background()) })

	ledger := meter.Ledger(LedgerOptions{
		RequestID: "req_1",
		Principal: Principal{Org: meter.Org, Team: "support",
			Product: "chatbot", Environment: "prod", KeyID: "key-a"},
		LogicalModel:  "chat-default",
		PolicyVersion: 3,
	})
	attempt := ledger.Attempt(AttemptSpec{
		Provider: "anthropic", Model: "claude-haiku-4-5", Reason: RoutingCheapestCapable,
	})
	attempt.ObserveFinalUsage(canonicalUsage(1_000_000, 100_000, 0))
	rec := attempt.Close(OutcomeSuccess, true)

	// The counterfactual is priced from the SAME table version the record pinned,
	// so the saving is reproducible rather than recomputed at report time (§6.2).
	baseline, ok := meter.BaselineCost(rec)
	if !ok {
		t.Fatal("no baseline cost for the configured baseline model")
	}
	if baseline <= rec.ActualCost {
		t.Errorf("baseline %s is not above the cheaper actual %s", baseline, rec.ActualCost)
	}
	attempt.SetBaselineCost(baseline)

	meter.Emitter.EmitAll(ledger.Records())
	waitFor(t, func() bool { return sink.Len() == 1 }, "the record to reach the sink")

	stored := sink.Records()[0]
	if stored.Principal.Org != "acme" {
		t.Errorf("record org = %q, want the configured acme", stored.Principal.Org)
	}
	if stored.PricingVersion != SeedTableVersion {
		t.Errorf("record pricing version = %q, want %q", stored.PricingVersion, SeedTableVersion)
	}
}

func TestConfigRejectsMalformedPricing(t *testing.T) {
	cfg := Defaults()
	cfg.Pricing.Rates = []RateConfig{{
		Provider: "anthropic", Model: "claude-sonnet-5",
		InputPerMTok: "3.00", OutputPerMTok: "15.00",
		// A row with no effective date cannot be ordered against its
		// predecessors, so pricing history would not be resolvable by date.
	}}
	if err := cfg.Validate(); err == nil {
		t.Error("a rate row with no effective_from was accepted")
	}

	cfg.Pricing.Rates[0].EffectiveFrom = "2026-01-01"
	if err := cfg.Validate(); err != nil {
		t.Errorf("a well-formed rate row was rejected: %v", err)
	}

	// A price typed with more precision than Money can hold must be refused, not
	// rounded.
	cfg.Pricing.Rates[0].InputPerMTok = "3.0000000001"
	if err := cfg.Validate(); err == nil {
		t.Error("an over-precise price was accepted")
	}
}

func TestConfigDerivesSelfHostedRatesFromMeasuredThroughput(t *testing.T) {
	// §4.4: supplying the amortization inputs makes the utilization assumption
	// visible in configuration instead of pre-baked into a number nobody can
	// audit, and the resulting row is flagged modeled.
	cfg := Defaults()
	cfg.Pricing.Version = "local-1"
	cfg.Pricing.Rates = []RateConfig{{
		Provider: "self-hosted", Model: "llama-3.3-70b",
		GPUHourlyCost: "12.00", TokensPerHour: 4_000_000,
		FixedCapacityPerHour: "12.00",
		EffectiveFrom:        "2026-01-01",
	}}

	table, err := cfg.Pricing.Table()
	if err != nil {
		t.Fatal(err)
	}
	rate, ok := table.Lookup("self-hosted", "llama-3.3-70b", jan)
	if !ok {
		t.Fatal("no self-hosted row")
	}
	if want := usd(t, "3.00"); rate.InputPerMTok != want || rate.OutputPerMTok != want {
		t.Errorf("derived rate = %s in / %s out per MTok, want %s for both",
			rate.InputPerMTok, rate.OutputPerMTok, want)
	}
	if rate.Basis != BasisModeled {
		t.Errorf("basis = %q, want modeled so no consumer mistakes it for billed", rate.Basis)
	}
	if rate.TokensPerHourAssumed != 4_000_000 {
		t.Error("the throughput denominator was not retained; the synthetic price is " +
			"meaningless without it (§4.4)")
	}

	// An idle deployment is refused rather than defaulted.
	cfg.Pricing.Rates[0].TokensPerHour = 0
	if _, err := cfg.Pricing.Table(); err == nil {
		t.Error("a self-hosted row with zero measured throughput was accepted")
	}
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// TestMemorySinkRecordsAndAggregateAreConsistent is a regression test for a
// window in which the raw record stream ran ahead of the aggregate.
//
// The sink keeps both views on purpose (§10.3: the aggregate answers the
// questions, the raw stream survives for audit and re-aggregation). That is only
// useful if the two agree. They previously did not: Write appended under the
// lock, released it, and aggregated afterwards, so a reader polling Records()
// and then asking Spend() could observe a total missing the record it had just
// seen — a silent, rare undercount that reads like a lost record rather than a
// race.
func TestMemorySinkRecordsAndAggregateAreConsistent(t *testing.T) {
	sink := NewMemorySink(PrincipalHierarchy...)

	const writers, perWriter = 8, 50
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				_ = sink.Write(context.Background(), []Record{{
					RecordID:  fmt.Sprintf("r-%d-%d", w, i),
					RequestID: fmt.Sprintf("req-%d-%d", w, i),
					Principal: Principal{
						Org: "acme", Team: "platform", Product: "search",
						Environment: "prod", KeyID: "k",
					},
					InputTokens: 1, OutputTokens: 1,
					ActualCost: 100, Currency: "USD",
				}})
			}
		}(w)
	}

	// A concurrent reader doing exactly what a consumer would: read the raw
	// stream, then ask the aggregate about it. The aggregate must never be
	// behind what the stream already showed.
	done := make(chan struct{})
	var mismatch atomic.Int64
	go func() {
		defer close(done)
		for {
			select {
			case <-done:
				return
			default:
			}
			n := len(sink.Records())
			if got := sink.Spend(Subject{Dimension: DimTeam, ID: "platform"}).Records; got < n {
				mismatch.Add(1)
			}
			if n >= writers*perWriter {
				return
			}
		}
	}()

	wg.Wait()
	<-done

	if got := mismatch.Load(); got != 0 {
		t.Errorf("observed the aggregate trailing the raw stream %d time(s); the two "+
			"views of this sink must not be readable in an inconsistent state", got)
	}

	total := sink.Spend(Subject{Dimension: DimTeam, ID: "platform"})
	if total.Records != writers*perWriter {
		t.Errorf("aggregate records = %d, want %d", total.Records, writers*perWriter)
	}
	if len(sink.Records()) != writers*perWriter {
		t.Errorf("raw records = %d, want %d", len(sink.Records()), writers*perWriter)
	}
}
