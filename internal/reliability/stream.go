package reliability

import (
	"context"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// The streaming failover limit (10 §7, 11 §8).
//
// # The one rule this file exists to enforce
//
// Once a delta has been handed toward the client, transparent failover is
// IMPOSSIBLE, not merely inadvisable. Providers offer no "continue from token 47 of
// someone else's generation" primitive, so the only two things a second attempt
// could do are splice a fresh, independent generation onto the delivered prefix
// ("...is Sydn—The capital of Australia is Canberra") or restart and duplicate the
// prefix the client already has. Both present corrupted content as if it were
// correct, and both are worse than a clean failure. So after first delivery this
// stream fails, clearly, with a normalized in-band error that says the partial
// answer is incomplete — and the CALLER, who has the application context the
// gateway lacks, decides whether to retry, warn, or discard.
//
// # Where the window actually is
//
// Before the first delta, a streaming request is failover-equivalent to a unary one
// (10 §7.2, 11 §8.1). Three faults land inside that window and all three are
// recoverable here:
//
//  1. The open fails — connection refused, 503 before any body.
//  2. The stream opens and then dies, or emits a terminal error, before any content.
//  3. Time-to-first-token expires. 10 §9 singles this out as the ONLY stream timeout
//     whose expiry lands in the recoverable window, which is why it is enforced here
//     rather than left to the egress pump: the pump can only terminate the stream,
//     and terminating is precisely what a recoverable fault should not do.
//
// This makes time-to-first-token not just a latency metric but a RESILIENCE
// BOUNDARY: everything before it is recoverable, everything after it is not.
//
// # Why the delivered flag flips on YIELD, not on write
//
// This wrapper marks content delivered when it hands a delta to its consumer, one
// step before the SSE write. That is deliberately conservative in the safe
// direction: it may refuse a failover that would technically still have been safe
// (because the write then failed and the client saw nothing), but it can never
// permit one that would splice. The asymmetry is the whole point — an unnecessary
// clean failure costs one request, an unnecessary splice costs the caller's trust in
// every response.
//
// # What the metadata records, and the trade taken there
//
// A streaming attempt's canonical.Attempt is recorded when the stream OPENS, with
// outcome "success", which is the same choice the pre-existing provider stage made
// and for the same reason (10 §2.5): whether the generation completes is a separate
// outcome carried by the stream's own terminal event, and conflating them would make
// every client-cancelled stream look like an upstream failure. The consequence is
// that after a pre-first-byte failover the trail shows two opens, both "success",
// with the LAST one being the target that actually served — which is exactly what
// GatewayMeta needs to report ServedBy and Failover correctly. The accurate
// per-attempt outcome, including a stream that opened and then died, is emitted on
// Hooks.OnAttempt, which is the operator channel 11 §12.2 puts it on anyway. The
// alternative — deferring the record until the outcome is known — would leave the
// `open` SSE event unable to name the model that is serving it.

// upstream is one opened provider stream plus the plumbing that makes its blocking
// reads selectable.
type upstream struct {
	stream provider.Stream
	cancel context.CancelFunc
	cand   Candidate
	gate   Gate

	// start is on the executor's clock, which a test may freeze, and is used for
	// the latency this attempt reports. wallStart is real time and is used for the
	// time-to-first-token timer, because a timer fires on the real clock no matter
	// what the executor's clock says. Keeping them separate is what stops an
	// injected clock from silently arming a TTFT deadline in the past.
	start     time.Time
	wallStart time.Time

	// events carries what the reader goroutine pulled off the upstream. It is
	// unbuffered so no event is ever held in a gateway-side queue: 10 §4 forbids a
	// ring buffer between provider and client because it converts a slow consumer
	// into unbounded gateway memory growth.
	events chan provider.Event

	// dead is closed by teardown so a reader parked on a send to an abandoned
	// upstream can exit. Without it a pre-first-byte failover would leak one
	// goroutine per failover, blocked forever writing to a channel nobody reads.
	dead chan struct{}

	// err is the upstream's terminal error, written before events is closed so the
	// channel close establishes the happens-before for the reader of this field.
	err error
}

// Stream is the reliability-wrapped upstream generation. It implements
// provider.Stream, so the egress pump drives it exactly as it drives an adapter's
// stream and needs no knowledge that failover is happening underneath.
type Stream struct {
	e    *Executor
	w    *walk
	ctx  context.Context
	open OpenFunc
	ttft time.Duration

	mu     sync.Mutex
	up     *upstream
	closed bool

	// delivered is the first-byte gate. Once true, failover is off the table for
	// the remaining life of this stream.
	delivered bool

	cur  provider.Event
	err  error
	done bool
}

// Stream opens a streaming attempt, failing over across candidates until one opens
// or the plan is exhausted.
//
// The returned Stream may STILL fail over internally — see Next. Returning as soon
// as an upstream opens, rather than waiting for its first event, is what keeps the
// `open` SSE event's latency unchanged: the caller learns the stream exists at the
// same instant it would have without this layer.
func (e *Executor) Stream(ctx context.Context, plan Plan, open OpenFunc) (*Stream, error) {
	s := &Stream{
		e:    e,
		w:    e.newWalk(plan, true),
		ctx:  ctx,
		open: open,
		ttft: plan.FirstTokenTimeout,
	}
	if !s.openNext() {
		return nil, s.w.err(ctx)
	}
	return s, nil
}

// openNext walks forward until a candidate's stream opens.
func (s *Stream) openNext() bool {
	for {
		cand, gate, ok := s.w.nextGate(s.ctx)
		if !ok {
			return false
		}

		start := s.e.now()

		// The attempt context is bounded by the request's ABSOLUTE deadline only,
		// not by BudgetConfig.PerAttempt. A unary per-attempt timeout applied to a
		// stream would cut a legitimate long generation off mid-answer; 10 §9 is
		// explicit that a stream's clocks are time-to-first-token, inter-token idle,
		// and total duration, and that a single total timeout cannot express both
		// "you may run long" and "but you may not go quiet". The cancel func is
		// retained and fired on teardown, which is what stops upstream billing when
		// this attempt is abandoned (10 §5).
		attemptCtx, cancel := context.WithDeadline(s.ctx, s.w.tr.budget.Deadline)
		up, err := s.open(attemptCtx, cand.Target())
		s.w.tr.spend()

		if err != nil {
			cancel()
			latency := s.e.now().Sub(start)
			ce := canonical.AsError(err)
			s.w.settle(s.ctx, cand, gate, Observation{Success: false, Code: ce.Code, Latency: latency})
			if !s.w.failed(s.ctx, cand, ce, latency) {
				return false
			}
			continue
		}

		u := &upstream{
			stream: up, cancel: cancel, cand: cand, gate: gate,
			start: start, wallStart: time.Now(),
			events: make(chan provider.Event),
			dead:   make(chan struct{}),
		}
		s.mu.Lock()
		if s.closed {
			// Close raced the open. Tear the fresh upstream down rather than leaking
			// a generation nobody will read.
			s.mu.Unlock()
			cancel()
			_ = up.Close()
			return false
		}
		s.up = u
		s.mu.Unlock()

		s.w.succeeded(cand, s.e.now().Sub(start))
		s.startReader(u)
		return true
	}
}

// startReader drains the upstream on its own goroutine so the blocking Next can be
// selected against the time-to-first-token clock and against cancellation.
func (s *Stream) startReader(u *upstream) {
	go func() {
		defer close(u.events)
		for u.stream.Next() {
			select {
			case u.events <- u.stream.Event():
			case <-u.dead:
				return
			case <-s.ctx.Done():
				return
			}
		}
		u.err = u.stream.Err()
	}()
}

func (s *Stream) current() *upstream {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	return s.up
}

// Delivered reports whether any content has been handed to the consumer. It is the
// authoritative answer to "is transparent failover still possible?"
func (s *Stream) Delivered() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delivered
}

// Served names the target currently backing the stream.
func (s *Stream) Served() *canonical.ServedBy {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.up == nil {
		return nil
	}
	return &canonical.ServedBy{
		Provider: s.up.cand.Provider,
		Model:    s.up.cand.Model,
		Region:   s.up.cand.Region,
	}
}

// Attempts returns the trail so far. It is a copy, because the pump reads it from a
// different goroutine than the one that appends to it.
func (s *Stream) Attempts() []canonical.Attempt {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]canonical.Attempt, len(s.w.attempts))
	copy(out, s.w.attempts)
	return out
}

// Next advances the stream, transparently failing over on any fault that lands
// before the first delta.
func (s *Stream) Next() bool {
	for {
		if s.done {
			return false
		}
		u := s.current()
		if u == nil {
			s.done = true
			return false
		}

		ev, outcome := s.read(u)
		switch outcome {
		case readEvent:
			return s.yield(u, ev)

		case readCancelled:
			// The caller went away or the absolute deadline expired. The provider
			// learns about it through the deferred teardown, which cancels the
			// attempt context and stops token billing (10 §5).
			s.finish(u, s.delivered, nil)
			s.done = true
			return false

		case readFailed, readTimeout:
			ce := s.failureError(u, outcome)
			latency := s.e.now().Sub(u.start)

			if s.Delivered() {
				// THE RULE. Content is on its way to the caller, so this stream ends
				// here with a clear terminal error rather than a second generation
				// spliced onto the first. 10 §7.2 makes the caller the decider
				// because only the caller knows whether a partial answer is usable.
				s.finish(u, false, &Observation{Success: false, Code: ce.Code, Latency: latency})
				s.err = ce
				s.done = true
				return false
			}

			// Nothing delivered: still inside the transparently-recoverable window.
			s.finish(u, false, &Observation{Success: false, Code: ce.Code, Latency: latency})
			s.teardown(u)
			if !s.w.failed(s.ctx, u.cand, ce, latency) || !s.openNext() {
				s.err = s.w.err(s.ctx)
				s.done = true
				return false
			}
			continue

		case readClosed:
			// Clean upstream end with no terminal error. The adapter reports a
			// truncated stream as an error (10 §2.5), so reaching here means the
			// generation really did finish.
			s.finish(u, true, &Observation{Success: true, Latency: s.e.now().Sub(u.start)})
			s.done = true
			return false
		}
	}
}

type readOutcome int

const (
	readEvent readOutcome = iota
	readClosed
	readFailed
	readTimeout
	readCancelled
)

// read waits for the next upstream event, bounded by the time-to-first-token clock
// while nothing has been delivered.
//
// The clock is applied ONLY before first delivery. After it, silence is the
// inter-token-idle failure, which is not recoverable and is therefore the egress
// pump's to detect and terminate on (10 §9) — enforcing it here too would race the
// pump for the terminal event.
func (s *Stream) read(u *upstream) (provider.Event, readOutcome) {
	var deadline <-chan time.Time
	if !s.Delivered() && s.ttft > 0 {
		timer := time.NewTimer(time.Until(u.wallStart.Add(s.ttft)))
		defer timer.Stop()
		deadline = timer.C
	}

	select {
	case ev, ok := <-u.events:
		if !ok {
			if u.err != nil {
				return provider.Event{}, readFailed
			}
			return provider.Event{}, readClosed
		}
		return ev, readEvent

	case <-deadline:
		return provider.Event{}, readTimeout

	case <-s.ctx.Done():
		return provider.Event{}, readCancelled
	}
}

// failureError normalizes the fault that ended an attempt.
func (s *Stream) failureError(u *upstream, outcome readOutcome) *canonical.Error {
	if outcome == readTimeout {
		return canonical.Newf(canonical.CodeTimeout,
			"the provider produced no content within the time-to-first-token budget")
	}
	if u.err != nil {
		return canonical.AsError(u.err)
	}
	return canonical.Newf(canonical.CodeProviderUnavailable,
		"the provider stream ended without producing a response")
}

// yield hands one event to the consumer, flipping the first-byte gate on content.
func (s *Stream) yield(u *upstream, ev provider.Event) bool {
	switch ev.Type {
	case canonical.EventDelta, canonical.EventToolCallDelta:
		s.mu.Lock()
		s.delivered = true
		s.mu.Unlock()

	case canonical.EventError:
		ce := ev.Err
		if ce == nil {
			ce = canonical.Newf(canonical.CodeProviderUnavailable, "the provider stream failed")
		}
		latency := s.e.now().Sub(u.start)
		if s.Delivered() {
			s.finish(u, false, &Observation{Success: false, Code: ce.Code, Latency: latency})
			s.cur = ev
			s.done = true
			return true
		}
		s.finish(u, false, &Observation{Success: false, Code: ce.Code, Latency: latency})
		s.teardown(u)
		if !s.w.failed(s.ctx, u.cand, ce, latency) || !s.openNext() {
			s.err = s.w.err(s.ctx)
			s.done = true
			return false
		}
		// The replacement upstream will emit its own events, including its own
		// `open`, which the egress pump already suppresses as a duplicate (10 §2.2).
		return s.Next()

	case canonical.EventDone:
		s.finish(u, true, &Observation{Success: true, Latency: s.e.now().Sub(u.start)})
		s.done = true
	}

	s.cur = ev
	return true
}

// finish closes the loop for one upstream attempt: exactly one breaker Observation,
// and one accurate telemetry record.
//
// obs is nil when the outcome is not evidence about the provider's health — a
// client disconnect, or the gateway's own deadline expiring mid-stream. 12 §3
// requires a failure count only if it is evidence about the provider, and during an
// incident client disconnects are exactly what you get.
func (s *Stream) finish(u *upstream, success bool, obs *Observation) {
	s.mu.Lock()
	if u.gate.Admit && obs == nil {
		s.mu.Unlock()
		s.e.breaker.Abandon(u.cand.Key(), u.gate)
	} else {
		s.mu.Unlock()
		if obs != nil {
			s.w.settle(s.ctx, u.cand, u.gate, *obs)
		}
	}

	outcome := "failed"
	code := canonical.Code("")
	if obs != nil {
		code = obs.Code
	}
	if success {
		outcome, code = "success", ""
	}
	s.e.hooks.attempt(AttemptEvent{
		RequestID: s.w.plan.RequestID, Key: u.cand.Key(),
		CandidateIndex: s.w.ci, AttemptIndex: s.w.tr.used - 1, Retry: s.w.retry,
		Outcome: outcome, Code: code, Latency: s.e.now().Sub(u.start),
		State: u.gate.State, Probe: u.gate.Probe, Streaming: true,
		RemainingBudget: s.w.tr.remaining(s.e.now()),
	})
}

// teardown abandons one upstream: cancel its context so the provider stops
// generating, close it, and release its reader goroutine.
func (s *Stream) teardown(u *upstream) {
	s.mu.Lock()
	if s.up == u {
		s.up = nil
	}
	s.mu.Unlock()

	select {
	case <-u.dead:
	default:
		close(u.dead)
	}
	u.cancel()
	_ = u.stream.Close()
}

// Event returns the event Next advanced to.
func (s *Stream) Event() provider.Event { return s.cur }

// Err returns the terminal error, if any.
func (s *Stream) Err() error {
	if s.err == nil {
		return nil
	}
	return s.err
}

// Close releases the upstream and cancels the generation. It is safe to call at any
// time, including concurrently with Next, which is what the provider.Stream
// contract requires and what the egress pump's unconditional deferred Close relies
// on.
func (s *Stream) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	u := s.up
	s.up = nil
	s.mu.Unlock()

	if u == nil {
		return nil
	}
	// A Close that arrives before any terminal event is the client hanging up. It
	// yields no health evidence — Abandon rather than a failure Report — because a
	// caller who went away has told us nothing about the provider.
	s.finish(u, s.Delivered(), nil)
	s.teardown(u)
	return nil
}

// StopReasonOf exposes why a stream that failed over ran out of options, for the
// caller's degradation ledger.
func (s *Stream) StopReasonOf() StopReason { return s.w.stop }
