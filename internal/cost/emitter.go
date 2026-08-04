package cost

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

// Sink is the durable destination for metering records (15 §10.1).
//
// It is an interface so the durable event log — a warehouse loader, a Kafka
// topic, an object-store batch writer, an in-memory sink in tests — is a
// deployment choice rather than a code dependency, the same discipline
// auth.Store applies to credential lookup.
//
// A Sink MAY block and MAY fail. Both are fine: the Emitter runs it on its own
// goroutine, off the request path, so neither can reach a caller (§10.1). A
// returned error loses that batch and is counted, not retried — see
// Emitter.flush for why.
type Sink interface {
	// Write persists a batch of records. The batch is owned by the sink for the
	// duration of the call and must not be retained afterwards.
	Write(ctx context.Context, batch []Record) error
}

// SinkFunc adapts a function to Sink.
type SinkFunc func(ctx context.Context, batch []Record) error

// Write implements Sink.
func (f SinkFunc) Write(ctx context.Context, batch []Record) error { return f(ctx, batch) }

// MemorySink retains records in memory and aggregates them as they land.
//
// It serves two purposes deliberately kept together: it is the test double, and
// it is the queryable surface a single-instance deployment can roll up from
// without an external aggregation store. Keeping the raw records AND the
// aggregate mirrors §10.3's split — the aggregate answers the questions, the raw
// stream survives for audit, reconciliation, and re-aggregation along a dimension
// nobody has asked for yet.
type MemorySink struct {
	mu      sync.RWMutex
	records []Record
	agg     *Aggregator
}

// NewMemorySink builds a sink aggregating along a hierarchy (default §5.1's).
func NewMemorySink(dims ...Dimension) *MemorySink {
	return &MemorySink{agg: NewAggregator(dims...)}
}

// Write implements Sink. It never fails: there is no failure mode for appending
// to memory, and a test double that cannot fail is what makes a test that
// asserts on drops unambiguous.
func (m *MemorySink) Write(_ context.Context, batch []Record) error {
	// The append and the aggregation happen under ONE lock, so the two views
	// this sink deliberately keeps together are never observably out of step.
	//
	// Releasing the lock between them was a real defect: it left a window in
	// which Records() reported a record that Spend() had not yet counted, so a
	// reader that polled the raw stream and then queried the aggregate could
	// see a total that was already stale. The failure is rare, silent, and
	// always an UNDERCOUNT — which is the shape of bug that gets attributed to
	// a missing record rather than to a race.
	//
	// Aggregator has its own lock and never calls back into this sink, so
	// nesting is safe; and this runs on the emitter's goroutine, off the
	// request path, so the extra hold costs nothing a caller can perceive.
	m.mu.Lock()
	defer m.mu.Unlock()
	m.records = append(m.records, batch...)
	for _, r := range batch {
		m.agg.Add(r)
	}
	return nil
}

// Records returns a copy of every record written.
func (m *MemorySink) Records() []Record {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]Record(nil), m.records...)
}

// Len is the number of records written.
func (m *MemorySink) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.records)
}

// Aggregator exposes the rollups maintained as records landed.
func (m *MemorySink) Aggregator() *Aggregator { return m.agg }

// Spend implements SpendReader, so a MemorySink can back the limiter's spend
// question directly in a single-instance deployment or a test.
func (m *MemorySink) Spend(s Subject) Totals { return m.agg.Spend(s) }

// EmitterStats is the emitter's own observability (04 §9.3).
//
// Dropped is the load-bearing counter: the design accepts bounded loss, and the
// contract that makes that acceptable is that the loss is VISIBLE. A gap in the
// cost record that nobody can see is indistinguishable from spend that never
// happened, which would silently corrupt every total built on it.
type EmitterStats struct {
	// Enqueued is records accepted into the buffer.
	Enqueued int64

	// Flushed is records successfully handed to the sink.
	Flushed int64

	// Dropped is records the emitter refused because the buffer was full or the
	// emitter had been closed. This is the number that must be alerted on.
	Dropped int64

	// FlushFailures is sink Write errors. Each one lost its whole batch: the
	// emitter does not retry (see the run loop).
	FlushFailures int64

	// Batches is successful sink writes, for deriving average batch size.
	Batches int64
}

// EmitterOptions configures the emitter's bounded buffer and flush cadence.
type EmitterOptions struct {
	// Buffer is the bounded buffer's capacity, in records. It is the explicit
	// bound on how much can be lost to a crash (§10.2) and on how much memory
	// metering may consume while a sink is slow. Unbounded buffering is not an
	// option: across thousands of concurrent requests it is an OOM, which would
	// convert a telemetry problem into an outage.
	Buffer int

	// BatchSize is how many records accumulate before a flush. Batching is what
	// makes the durable write cheap enough to be frequent, which is what keeps
	// the crash-loss window small (§10.2).
	BatchSize int

	// FlushInterval bounds how long a record waits when traffic is too light to
	// fill a batch. Without it, a quiet gateway would hold its last few records
	// indefinitely and lose them on shutdown.
	FlushInterval time.Duration

	// WriteTimeout bounds one sink call, so a hung sink cannot stall the flush
	// goroutine forever and turn "records are late" into "records stop".
	WriteTimeout time.Duration

	// OnDrop is called for each dropped record, for logging or a metric. It runs
	// ON THE CALLING GOROUTINE — the request's — so it must be non-blocking and
	// trivial. A hook that blocks here would reintroduce exactly the request-path
	// coupling the emitter exists to prevent.
	OnDrop func(Record)
}

// DefaultEmitterOptions returns the built-in tuning.
//
// The buffer holds a few seconds of a busy instance's records; the flush
// interval keeps the crash-loss window sub-second; the batch size amortizes the
// durable write. All three are the knobs §10.2 names as the bound on loss.
func DefaultEmitterOptions() EmitterOptions {
	return EmitterOptions{
		Buffer:        8192,
		BatchSize:     256,
		FlushInterval: 500 * time.Millisecond,
		WriteTimeout:  5 * time.Second,
	}
}

// Emitter moves records from the request path to a durable sink without ever
// making the request wait (15 §10.1, 04 §2.9).
//
// # The durability-versus-latency trade, as code
//
// §10.2 states the tension plainly: you must not lose cost records, and you must
// not block the request. The fully-durable choice — write each record to storage
// before returning — loses no records and taxes every request with a storage
// round-trip, violating §1. The fully-fast choice — fire and forget — adds no
// latency and drops everything on a crash. This type sits deliberately between
// them: the request's contribution is one non-blocking channel send, and loss is
// bounded by the buffer and the flush interval rather than eliminated.
//
// # The drop policy, stated explicitly
//
// When the buffer is full the emitter drops the INCOMING record and counts it.
// It does not block, it does not grow the buffer, and it does not evict the
// oldest buffered record to make room. Dropping the newest is the right choice
// here for two reasons. First, the buffered records are strictly closer to being
// durable — evicting one to admit a fresher one trades a nearly-persisted record
// for an unpersisted one and loses ground. Second, eviction would require the
// writer to race the reader on the same buffer, which is precisely the
// coordination a non-blocking send avoids; a drop policy whose implementation can
// itself block is not a drop policy.
//
// What is given up, honestly: under sustained sink unavailability the gateway
// loses the newest records first, so the gap in the ledger sits at the END of the
// outage window. §8's invoice reconciliation is the backstop that catches any
// systematic loss, and Dropped is what tells an operator to go looking.
type Emitter struct {
	sink Sink
	opts EmitterOptions

	ch   chan Record
	done chan struct{}
	wg   sync.WaitGroup

	closeOnce sync.Once

	enqueued      atomic.Int64
	flushed       atomic.Int64
	dropped       atomic.Int64
	flushFailures atomic.Int64
	batches       atomic.Int64
}

// NewEmitter starts an emitter over a sink.
func NewEmitter(sink Sink, opts EmitterOptions) *Emitter {
	d := DefaultEmitterOptions()
	if opts.Buffer <= 0 {
		opts.Buffer = d.Buffer
	}
	if opts.BatchSize <= 0 {
		opts.BatchSize = d.BatchSize
	}
	if opts.BatchSize > opts.Buffer {
		opts.BatchSize = opts.Buffer
	}
	if opts.FlushInterval <= 0 {
		opts.FlushInterval = d.FlushInterval
	}
	if opts.WriteTimeout <= 0 {
		opts.WriteTimeout = d.WriteTimeout
	}

	e := &Emitter{
		sink: sink,
		opts: opts,
		ch:   make(chan Record, opts.Buffer),
		done: make(chan struct{}),
	}
	e.wg.Add(1)
	go e.run()
	return e
}

// Emit hands a record to the emitter.
//
// It returns nothing, and that is a contract rather than an omission: there is no
// error a caller on the request path could usefully act on, and offering one
// would invite a call site to propagate it and fail a request that was served
// correctly. §10.1's requirement is absolute — a slow or failed metering write
// must never fail or delay a served request — so this function cannot block,
// cannot fail, and cannot panic, including after Close.
func (e *Emitter) Emit(rec Record) {
	select {
	case <-e.done:
		// Past shutdown. Counted so a drain that lost records is visible rather
		// than silent.
		e.drop(rec)
		return
	default:
	}

	select {
	case e.ch <- rec:
		e.enqueued.Add(1)
	default:
		e.drop(rec)
	}
}

func (e *Emitter) drop(rec Record) {
	e.dropped.Add(1)
	if e.opts.OnDrop != nil {
		e.opts.OnDrop(rec)
	}
}

// EmitAll is the ledger's egress convenience: emit every record of one request.
func (e *Emitter) EmitAll(records []Record) {
	for _, r := range records {
		e.Emit(r)
	}
}

// Stats returns the emitter's counters.
//
// It is itself best-effort: the counters are read independently, so a snapshot
// taken under concurrent emission may not be internally consistent. That is the
// right trade for telemetry about telemetry — an atomic snapshot would require
// locking the emission path, which is the one thing this type must never do.
func (e *Emitter) Stats() EmitterStats {
	return EmitterStats{
		Enqueued:      e.enqueued.Load(),
		Flushed:       e.flushed.Load(),
		Dropped:       e.dropped.Load(),
		FlushFailures: e.flushFailures.Load(),
		Batches:       e.batches.Load(),
	}
}

// Close stops the emitter and flushes what is buffered.
//
// This is the ONE place the metering path is allowed to block, and it is not on a
// request: shutdown is where §10.2's bounded loss can be reduced to near zero for
// a graceful stop, which is worth waiting a moment for. The context bounds that
// wait, so a shutdown grace period is honored even if the sink is unresponsive —
// records still buffered when the context expires are counted as dropped, because
// a shutdown that silently discards records is the invisible gap §10.2 forbids.
func (e *Emitter) Close(ctx context.Context) error {
	var err error
	e.closeOnce.Do(func() {
		close(e.done)

		drained := make(chan struct{})
		go func() {
			e.wg.Wait()
			close(drained)
		}()

		select {
		case <-drained:
		case <-ctx.Done():
			err = ctx.Err()
		}

		// Whatever is left never reached the sink. Count it so the gap is
		// visible; a small race with a concurrent Emit remains, and Stats is
		// documented as best-effort for exactly that reason.
		for {
			select {
			case rec := <-e.ch:
				e.drop(rec)
			default:
				return
			}
		}
	})
	return err
}

// run is the flush loop. It owns the sink entirely: no other goroutine calls it,
// so a Sink implementation need not be safe for concurrent use.
func (e *Emitter) run() {
	defer e.wg.Done()

	ticker := time.NewTicker(e.opts.FlushInterval)
	defer ticker.Stop()

	batch := make([]Record, 0, e.opts.BatchSize)

	for {
		select {
		case rec := <-e.ch:
			batch = append(batch, rec)
			if len(batch) >= e.opts.BatchSize {
				batch = e.flush(batch)
			}

		case <-ticker.C:
			batch = e.flush(batch)

		case <-e.done:
			// Drain what is buffered before returning, so a graceful shutdown
			// loses nothing that had already been accepted.
		drain:
			for {
				select {
				case rec := <-e.ch:
					batch = append(batch, rec)
					if len(batch) >= e.opts.BatchSize {
						batch = e.flush(batch)
					}
				default:
					break drain
				}
			}
			e.flush(batch)
			return
		}
	}
}

// flush writes one batch and returns the emptied slice for reuse.
//
// A failed write loses its batch and is NOT retried. That is the best-effort
// posture of §10.2 and 04 §9.3 taken seriously: retrying would grow the buffer
// behind a sink that is already unable to keep up, converting a bounded loss into
// unbounded memory growth and eventually into an outage. The failure is counted
// instead, and §8's invoice reconciliation is the backstop.
func (e *Emitter) flush(batch []Record) []Record {
	if len(batch) == 0 {
		return batch
	}

	ctx, cancel := context.WithTimeout(context.Background(), e.opts.WriteTimeout)
	err := e.sink.Write(ctx, batch)
	cancel()

	if err != nil {
		e.flushFailures.Add(1)
		e.dropped.Add(int64(len(batch)))
	} else {
		e.flushed.Add(int64(len(batch)))
		e.batches.Add(1)
	}
	return batch[:0]
}
