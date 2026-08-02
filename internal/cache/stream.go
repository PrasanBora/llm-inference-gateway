package cache

import (
	"context"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// This file is streaming × caching in both directions (07-cache-design §7,
// 10-streaming §8): capturing a live stream INTO the cache, and replaying a hit
// AS a stream.
//
// Both sides are expressed as provider.Stream implementations, which is what
// makes them drop into the existing pump (internal/ingress/sse.go) with no change
// to it. The pump drives a provider.Stream; it does not care whether the events
// come from an upstream SSE connection, from a tee wrapped around one, or from a
// stored answer. That is the seam working as intended.
//
// # The contract both sides must satisfy (10 §2.2)
//
// A well-formed stream is one `open`, then any interleaving of
// `delta` / `tool_call.delta` / `usage`, then EXACTLY ONE terminal event — `done`
// or `error`, never both, never neither. A replayed hit must be
// indistinguishable from a live generation (07 §7.2), so it satisfies the same
// contract; the pump assigns the monotonic `seq` for both, so a replay inherits
// ordering correctness rather than reimplementing it.

// StreamCapture tees a live stream into the cache while relaying it (07 §7.1,
// 10 §8.1).
//
// It wraps the upstream provider.Stream and accumulates the assembled canonical
// response alongside forwarding each event, then writes back on the terminal
// `done`. Accumulation runs ALONGSIDE forwarding, not instead of it: the client
// still gets true incremental streaming, and the cost is the memory of one
// in-flight answer the stream was going to generate anyway (10 §8.1).
//
// # The rule that makes it safe
//
// ONLY COMPLETE, CLEANLY-TERMINATED STREAMS ARE CACHED. A stream that ends in
// `error`, is cancelled by the client, or is truncated by the provider produced a
// PARTIAL answer, and "serving half an answer to a future request is a wrong hit"
// (07 §7.1). The write-back is gated on `done` and nothing else. Cancellation is
// detected structurally: the pump's deferred Close runs on every exit path
// including client disconnect, and Close without a prior `done` discards the
// buffer.
//
// # Concurrency
//
// The pump reads the stream from a producer goroutine and calls Close from the
// consumer goroutine (see pumpStream), so Next and Close genuinely race. Every
// field is therefore guarded; the race detector is the test for this, and
// stream_test.go drives capture through a two-goroutine harness shaped like the
// real pump for that reason.
type StreamCapture struct {
	// ctx is the REQUEST context, held only so the write-behind can inherit its
	// trace values (request id, scoped logger). Cache.WriteBehind strips the
	// cancellation from it, so holding a context that is about to be cancelled is
	// deliberate rather than a leak: the capture wants the values and explicitly
	// does not want the deadline.
	ctx context.Context

	inner provider.Stream
	cache *Cache
	wb    *Writeback

	// servedBy is the concrete backing routing selected. It is stored on the
	// entry so a replay's `open` can name the model that actually produced the
	// content (10 §8.2) instead of implying a provider call that never happened.
	servedBy *canonical.ServedBy

	// logicalModel is echoed on the cached response, which per 05 §6.1 carries
	// the LOGICAL model the caller asked for, not the concrete one.
	logicalModel string

	mu sync.Mutex

	// text accumulates content deltas per choice index. A map rather than a slice
	// because indices arrive in whatever order the provider emits them.
	text map[int][]byte

	// tools accumulates tool-call fragments per index, in first-seen order, so
	// the reassembled call list is deterministic.
	tools      map[int]*toolAccumulator
	toolOrder  []int
	usage      canonical.Usage
	finish     canonical.FinishReason
	sawDone    bool
	terminated bool
	settled    chan struct{}
	settleOnce sync.Once

	// assembled are the extra sinks for a cleanly completed stream — the
	// semantic tier, today.
	//
	// They exist because the two cache tiers gate INDEPENDENTLY: a response the
	// exact tier declines may still be semantically storable and vice versa
	// (07 §6). If the semantic write were chained off this capture's own write
	// it would inherit the exact tier's verdict, silently making one gate
	// govern two decisions. So observers fire on assembly, before and regardless
	// of whether this capture stores anything itself.
	assembled []func(*canonical.Response)
}

type toolAccumulator struct {
	id   string
	name string
	args []byte
}

// toolTypeFunction is the only tool type the contract defines today
// (canonical.Tool.Type: "always \"function\" today").
const toolTypeFunction = "function"

// NewStreamCapture wraps a live stream so a clean completion is written back.
//
// ctx is the request context; it must not be nil. It is used only to carry trace
// values into the write-behind, never to bound it — see StreamCapture.ctx.
//
// A nil Writeback (the gate said readonly, or deny, or the request was
// ineligible) yields a capture that forwards and never stores — the caller does
// not need to branch, which is what stops "did we check the directive here too?"
// from being a per-call-site question.
func NewStreamCapture(
	ctx context.Context,
	inner provider.Stream,
	c *Cache,
	wb *Writeback,
	servedBy *canonical.ServedBy,
	logicalModel string,
	opts ...CaptureOption,
) *StreamCapture {
	s := &StreamCapture{
		ctx:          ctx,
		inner:        inner,
		cache:        c,
		wb:           wb,
		servedBy:     servedBy,
		logicalModel: logicalModel,
		text:         make(map[int][]byte),
		tools:        make(map[int]*toolAccumulator),
		settled:      make(chan struct{}),
	}
	for _, o := range opts {
		o(s)
	}
	return s
}

// CaptureOption configures a StreamCapture.
type CaptureOption func(*StreamCapture)

// OnAssembled registers a sink for the response reassembled from a cleanly
// completed stream.
//
// It is called exactly once per stream, and only on a terminal `done` — the
// same bar this package's own write-behind holds itself to, because a partial
// answer is not an answer (07 §7.1). It is NOT called for a stream that errored,
// was cancelled, or was closed early.
//
// The callback runs on the pump's goroutine after the accumulator's lock is
// released, so it must not block: anything slow belongs in a write-behind of the
// sink's own.
func OnAssembled(fn func(*canonical.Response)) CaptureOption {
	return func(s *StreamCapture) {
		if fn != nil {
			s.assembled = append(s.assembled, fn)
		}
	}
}

// Settled closes once the capture has decided its fate: the write-behind has
// finished, or the stream terminated in a way that must not be cached.
//
// The request path ignores this. It exists so a test can assert the write
// happened without sleeping, and so a shutdown path can drain in-flight
// write-behinds rather than dropping them.
func (s *StreamCapture) Settled() <-chan struct{} { return s.settled }

// Next implements provider.Stream, accumulating as it forwards.
func (s *StreamCapture) Next() bool {
	if !s.inner.Next() {
		// The upstream ended. If it ended without a `done`, the answer is
		// truncated and must not be cached. Settling here (rather than only in
		// Close) means a consumer that drains without closing still resolves.
		s.discardUnlessDone()
		return false
	}
	ev := s.inner.Event()
	s.observe(&ev)
	return true
}

// Event implements provider.Stream.
func (s *StreamCapture) Event() provider.Event { return s.inner.Event() }

// Err implements provider.Stream.
func (s *StreamCapture) Err() error { return s.inner.Err() }

// Close implements provider.Stream.
//
// It closes the upstream — which is what stops the provider generating and
// therefore stops the caller paying for tokens nobody will read (10 §5) — and
// discards the capture if no `done` was seen. Close on a cancelled stream is
// exactly the "cancellation stops the upstream AND aborts the capture" composition
// 07 §7.1 requires.
func (s *StreamCapture) Close() error {
	s.discardUnlessDone()
	return s.inner.Close()
}

// observe folds one event into the accumulator, and on `done` starts the
// write-behind.
//
// It takes a pointer purely to avoid copying the event struct on every delta of
// every stream; it does not retain or mutate it.
func (s *StreamCapture) observe(ev *provider.Event) {
	s.mu.Lock()

	switch ev.Type {
	case canonical.EventDelta:
		if ev.Delta != nil {
			s.text[ev.Index] = append(s.text[ev.Index], ev.Delta.Text...)
		}

	case canonical.EventToolCallDelta:
		if ev.ToolCall != nil {
			acc, ok := s.tools[ev.Index]
			if !ok {
				acc = &toolAccumulator{}
				s.tools[ev.Index] = acc
				s.toolOrder = append(s.toolOrder, ev.Index)
			}
			// The id and name arrive once, on the first fragment for that call
			// (05 §7.2); later fragments carry only arguments.
			if ev.ToolCall.ID != "" {
				acc.id = ev.ToolCall.ID
			}
			if ev.ToolCall.Name != "" {
				acc.name = ev.ToolCall.Name
			}
			acc.args = append(acc.args, ev.ToolCall.ArgumentsDelta...)
		}

	case canonical.EventUsage:
		// Intermediate usage is advisory (10 §2.4). It is retained so a stream
		// whose provider reports usage only mid-flight still has counts to store,
		// but `done` overwrites it because `done` is authoritative.
		if ev.Usage != nil {
			s.usage = *ev.Usage
		}

	case canonical.EventDone:
		if ev.Usage != nil {
			s.usage = *ev.Usage
		}
		s.finish = ev.FinishReason
		s.sawDone = true
		s.terminated = true
		entry := s.assembleLocked()
		observers := s.assembled
		s.mu.Unlock()

		// Other sinks see the assembled answer first and unconditionally. They
		// are not downstream of this capture's own write decision (see the
		// assembled field).
		for _, fn := range observers {
			fn(entry)
		}

		// The write is started AFTER the lock is released and OFF this goroutine:
		// putting a store round-trip between the provider's `done` and the
		// client's terminal event would spend the store's latency on the client's
		// perceived completion, which 07 §7.1 explicitly avoids by writing "only
		// after the stream completes".
		s.startWrite(entry)
		return

	case canonical.EventError:
		// A terminal error means the answer is partial. Nothing is cached
		// (07 §7.1).
		s.terminated = true
		s.mu.Unlock()
		s.settle()
		return

	case canonical.EventOpen:
		// Nothing to accumulate; the pump emits its own authoritative `open`.
	}

	s.mu.Unlock()
}

// assembleLocked builds the canonical response from the accumulated fragments.
// The caller holds s.mu.
func (s *StreamCapture) assembleLocked() *canonical.Response {
	// Choices are emitted in ascending index order so the assembled response is
	// deterministic regardless of the order the provider interleaved them.
	maxIndex := -1
	for i := range s.text {
		if i > maxIndex {
			maxIndex = i
		}
	}
	for i := range s.tools {
		if i > maxIndex {
			maxIndex = i
		}
	}

	resp := &canonical.Response{
		Object:  "chat.completion",
		Created: time.Now().Unix(),
		Model:   s.logicalModel,
		Usage:   s.usage,
	}

	for i := 0; i <= maxIndex; i++ {
		body, hasText := s.text[i]
		choice := canonical.Choice{Index: i, FinishReason: s.finish}
		if hasText {
			content := string(body)
			choice.Message = canonical.ResponseMessage{
				Role:    canonical.RoleAssistant,
				Content: &content,
			}
		} else {
			// Content stays nil when the model called a tool instead of speaking
			// — canonical.ResponseMessage.Content is a pointer precisely to carry
			// that distinction (05 §6.2), and flattening it to "" would tell a
			// caller the model produced an empty answer.
			choice.Message = canonical.ResponseMessage{Role: canonical.RoleAssistant}
		}
		resp.Choices = append(resp.Choices, choice)
	}

	// Tool calls attach to their choice index in first-seen order.
	for _, idx := range s.toolOrder {
		acc := s.tools[idx]
		if acc == nil || idx >= len(resp.Choices) {
			continue
		}
		resp.Choices[idx].Message.ToolCalls = append(resp.Choices[idx].Message.ToolCalls,
			canonical.ToolCall{
				ID:   acc.id,
				Type: toolTypeFunction,
				Function: canonical.ToolCallFunction{
					Name:      acc.name,
					Arguments: string(acc.args),
				},
			})
	}

	if len(resp.Choices) == 0 {
		// A `done` with no content at all. There is nothing to serve a future
		// request, so there is nothing worth storing.
		return nil
	}
	return resp
}

// startWrite launches the write-behind for a captured stream.
func (s *StreamCapture) startWrite(resp *canonical.Response) {
	if resp == nil || s.cache == nil || s.wb == nil {
		s.settle()
		return
	}
	done := s.cache.WriteBehind(s.ctx, s.wb, resp, s.servedBy)
	go func() {
		<-done
		s.settle()
	}()
}

// discardUnlessDone resolves a stream that ended without a clean `done`.
func (s *StreamCapture) discardUnlessDone() {
	s.mu.Lock()
	sawDone := s.sawDone
	s.terminated = true
	s.mu.Unlock()
	if !sawDone {
		s.settle()
	}
}

func (s *StreamCapture) settle() {
	s.settleOnce.Do(func() { close(s.settled) })
}

// ReplayOptions shape the synthetic stream a cache hit is served as.
//
// Both knobs are pacing choices, not fidelity requirements (07 §7.2): the full
// answer is already in hand, so the gateway may emit it as fast as the client
// accepts or pace it to mimic live generation. Unlike a live stream there is no
// upstream backpressure, no cancellation cost, and no partial-failure concern.
type ReplayOptions struct {
	// ChunkRunes is the synthetic delta size. The stored answer has no native
	// chunk boundaries, so the replay re-chunks it (10 §8.2).
	//
	// It is measured in RUNES, not bytes. Splitting a UTF-8 sequence across two
	// deltas would put an invalid code unit in a JSON string, which the encoder
	// replaces with U+FFFD — silently corrupting the content of a cache hit while
	// the live path is unaffected. That is exactly the class of cache-only wrongness
	// 07 §2 forbids.
	ChunkRunes int

	// Pace delays between deltas to mimic natural generation for UX consistency.
	// Zero (the default) emits as fast as the client will accept.
	Pace time.Duration
}

// DefaultChunkRunes is the synthetic delta size when none is configured. It is a
// small text span rather than a token count, because the gateway does not
// tokenize on the replay path and does not need to: chunk boundaries are a pacing
// artifact and no part of the contract depends on them.
const DefaultChunkRunes = 24

// NewReplayStream serves a cached response as a stream (07 §7.2, 10 §8.2).
//
// The client's streaming code path is identical for cached and live responses; it
// need not and cannot tell which it got from the protocol shape. The event
// sequence is one `open`, the re-chunked content as `delta`s, any stored tool
// calls as `tool_call.delta`s, one `usage`, and exactly one `done` carrying the
// stored finish reason and the authoritative usage — the same six-event contract
// a live stream satisfies (10 §2.2).
//
// The returned stream holds no upstream connection, so Close is free: "if the
// client disconnects mid-replay, the gateway simply stops emitting. There is no
// upstream to cancel and no tokens being paid for" (07 §7.2).
func NewReplayStream(ctx context.Context, entry *Entry, opts ReplayOptions) provider.Stream {
	if opts.ChunkRunes <= 0 {
		opts.ChunkRunes = DefaultChunkRunes
	}
	r := &replayStream{ctx: ctx, pace: opts.Pace}
	if entry != nil {
		r.events = buildReplayEvents(entry, opts.ChunkRunes)
	}
	if len(r.events) == 0 {
		// A stream must carry exactly one terminal event even when there is
		// nothing to replay (10 §2.2). Emitting `done` with a stop reason and zero
		// usage is the honest shape: the answer, such as it is, is complete.
		r.events = []provider.Event{
			{Type: canonical.EventOpen},
			{Type: canonical.EventDone, FinishReason: canonical.FinishStop, Usage: &canonical.Usage{}},
		}
	}
	return r
}

// buildReplayEvents renders a stored entry as a canonical event sequence.
func buildReplayEvents(entry *Entry, chunkRunes int) []provider.Event {
	events := []provider.Event{{Type: canonical.EventOpen}}

	finish := canonical.FinishStop
	for _, choice := range entry.Response.Choices {
		if choice.FinishReason != "" {
			finish = choice.FinishReason
		}
		if choice.Message.Content != nil {
			for _, chunk := range chunkByRunes(*choice.Message.Content, chunkRunes) {
				events = append(events, provider.Event{
					Type:  canonical.EventDelta,
					Index: choice.Index,
					Delta: &canonical.DeltaContent{Type: "text", Text: chunk},
				})
			}
		}
		for _, tc := range choice.Message.ToolCalls {
			// Mirror the live shape: id and name on the first fragment, then the
			// arguments text (05 §7.2). A consumer that routes fragments by
			// first-delta identity behaves identically on a replay.
			events = append(events, provider.Event{
				Type:  canonical.EventToolCallDelta,
				Index: choice.Index,
				ToolCall: &canonical.ToolCallDeltaBody{
					ID:   tc.ID,
					Name: tc.Function.Name,
				},
			})
			if tc.Function.Arguments != "" {
				events = append(events, provider.Event{
					Type:  canonical.EventToolCallDelta,
					Index: choice.Index,
					ToolCall: &canonical.ToolCallDeltaBody{
						ArgumentsDelta: tc.Function.Arguments,
					},
				})
			}
		}
	}

	// The usage snapshot carries the stored token counts. Estimated is false
	// because those counts were provider-reported when the answer was generated —
	// claiming they are a local estimate would misrepresent their provenance
	// (06 §4.1: never present an estimate as provider-reported, and the converse
	// is equally dishonest).
	usage := entry.Response.Usage
	usage.EstimatedCost = zeroCost(entry.AvoidedCost)
	events = append(events,
		provider.Event{Type: canonical.EventUsage, Usage: &usage, UsageEstimated: false},
		// Exactly one terminal event. The usage on `done` is what billing settles
		// against (10 §2.4), and for a hit it settles at zero cost against
		// non-zero tokens — which is the whole savings measurement (15 §6.1).
		provider.Event{Type: canonical.EventDone, FinishReason: finish, Usage: &usage},
	)
	return events
}

// chunkByRunes splits text into chunks of at most n runes, never splitting a
// multi-byte character. See ReplayOptions.ChunkRunes for why that matters.
func chunkByRunes(s string, n int) []string {
	if s == "" {
		return nil
	}
	var out []string
	var count int
	start := 0
	for i := range s {
		// Ranging a string yields the byte index of each rune start, so `i` is
		// always a safe boundary.
		if count == n {
			out = append(out, s[start:i])
			start = i
			count = 0
		}
		count++
	}
	out = append(out, s[start:])
	return out
}

// replayStream is the provider.Stream over a pre-built event sequence.
type replayStream struct {
	ctx    context.Context
	events []provider.Event
	pace   time.Duration

	mu      sync.Mutex
	pos     int
	current provider.Event
	closed  bool
}

// Next implements provider.Stream.
func (r *replayStream) Next() bool {
	r.mu.Lock()
	if r.closed || r.pos >= len(r.events) {
		r.mu.Unlock()
		return false
	}
	ev := r.events[r.pos]
	r.pos++
	r.current = ev
	pace := r.pace
	r.mu.Unlock()

	// Cancellation is checked before every event so a client disconnect stops the
	// replay promptly. Stopping mid-replay is safe here in a way it never is
	// upstream: there is no generation to abort and no partial-answer accounting
	// to settle (07 §7.2).
	if err := r.ctx.Err(); err != nil {
		r.markClosed()
		return false
	}
	if pace > 0 && ev.Type == canonical.EventDelta {
		select {
		case <-time.After(pace):
		case <-r.ctx.Done():
			r.markClosed()
			return false
		}
	}
	return true
}

// Event implements provider.Stream.
func (r *replayStream) Event() provider.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.current
}

// Err implements provider.Stream. A replay cannot fail: the answer is complete
// and already in memory.
func (r *replayStream) Err() error { return nil }

// Close implements provider.Stream. There is no upstream, so it only stops
// emission.
func (r *replayStream) Close() error {
	r.markClosed()
	return nil
}

func (r *replayStream) markClosed() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
}
