package cache

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// scriptedStream is a provider.Stream over a fixed event sequence, standing in for
// an adapter's live translation.
type scriptedStream struct {
	events  []provider.Event
	pos     int
	current provider.Event
	err     error
	closed  bool
}

func (s *scriptedStream) Next() bool {
	if s.closed || s.pos >= len(s.events) {
		return false
	}
	s.current = s.events[s.pos]
	s.pos++
	if s.current.Type == canonical.EventError && s.current.Err != nil {
		s.err = s.current.Err
	}
	return true
}

func (s *scriptedStream) Event() provider.Event { return s.current }
func (s *scriptedStream) Err() error            { return s.err }

func (s *scriptedStream) Close() error {
	s.closed = true
	return nil
}

func delta(index int, text string) provider.Event {
	return provider.Event{
		Type:  canonical.EventDelta,
		Index: index,
		Delta: &canonical.DeltaContent{Type: "text", Text: text},
	}
}

func doneEvent(reason canonical.FinishReason, u canonical.Usage) provider.Event {
	return provider.Event{Type: canonical.EventDone, FinishReason: reason, Usage: &u}
}

func testUsage() canonical.Usage {
	return canonical.Usage{
		PromptTokens: 11, CompletionTokens: 7, TotalTokens: 18,
		EstimatedCost: &canonical.Cost{Currency: defaultCurrency, Amount: "0.0021", IsEstimate: true},
	}
}

// drain drives a stream the way the real pump does: the blocking reads happen on a
// producer goroutine and Close runs on the consumer, so Next and Close genuinely
// race. Under -race this is the test for StreamCapture's locking.
func drain(t *testing.T, s provider.Stream) []provider.Event {
	t.Helper()
	type msg struct {
		ev provider.Event
		ok bool
	}
	ch := make(chan msg)
	go func() {
		defer close(ch)
		for s.Next() {
			ch <- msg{ev: s.Event(), ok: true}
		}
	}()

	var out []provider.Event
	for m := range ch {
		out = append(out, m.ev)
	}
	// The pump closes unconditionally on every exit path, including the happy one.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return out
}

// assertWellFormed checks the canonical stream contract (10 §2.2): one `open`, then
// any interleaving of delta / tool_call.delta / usage, then EXACTLY ONE terminal
// event — never both, never neither.
func assertWellFormed(t *testing.T, events []provider.Event) {
	t.Helper()
	var opens, terminals int
	terminalAt := -1

	for i, ev := range events {
		switch ev.Type {
		case canonical.EventOpen:
			opens++
			if i != 0 {
				t.Fatalf("event %d: open must come first", i)
			}
		case canonical.EventDone, canonical.EventError:
			terminals++
			terminalAt = i
		case canonical.EventDelta:
			if ev.Delta == nil {
				t.Fatalf("event %d: delta with no payload", i)
			}
		case canonical.EventToolCallDelta:
			if ev.ToolCall == nil {
				t.Fatalf("event %d: tool_call.delta with no payload", i)
			}
		case canonical.EventUsage:
			if ev.Usage == nil {
				t.Fatalf("event %d: usage with no payload", i)
			}
		}
	}

	if opens != 1 {
		t.Fatalf("got %d open events, want exactly 1", opens)
	}
	if terminals != 1 {
		t.Fatalf("got %d terminal events, want exactly 1", terminals)
	}
	if terminalAt != len(events)-1 {
		t.Fatalf("the terminal event is at %d of %d; nothing may follow it", terminalAt, len(events)-1)
	}
	if events[len(events)-1].Type == canonical.EventDone && events[len(events)-1].Usage == nil {
		t.Fatal("done must carry the authoritative usage (10 §2.4)")
	}
}

func concatDeltas(events []provider.Event) string {
	var b strings.Builder
	for _, ev := range events {
		if ev.Type == canonical.EventDelta && ev.Delta != nil {
			b.WriteString(ev.Delta.Text)
		}
	}
	return b.String()
}

const capturedAnswer = "Streaming answers assemble from many small pieces, and the whole must survive the trip."

func liveStream(text string) *scriptedStream {
	events := []provider.Event{{Type: canonical.EventOpen}}
	for _, chunk := range chunkByRunes(text, 7) {
		events = append(events, delta(0, chunk))
	}
	events = append(events,
		provider.Event{Type: canonical.EventUsage, Usage: &canonical.Usage{PromptTokens: 11, CompletionTokens: 3}},
		doneEvent(canonical.FinishStop, testUsage()),
	)
	return &scriptedStream{events: events}
}

func seededCapture(t *testing.T) (*Cache, *MemoryStore, LookupRequest) {
	t.Helper()
	store := NewMemoryStore()
	c := New(store, DefaultPolicy())
	req := simpleRequest()
	req.Stream = true
	return c, store, LookupRequest{Principal: testPrincipal(), Request: req, ModelVersion: "claude-x@1"}
}

// TestStreamCaptureThenReplay is the round trip 07 §7 describes: capture a live
// stream on its terminal `done`, then serve the next request as a stream whose
// concatenated deltas equal the original answer.
func TestStreamCaptureThenReplay(t *testing.T) {
	c, store, in := seededCapture(t)

	first := c.Lookup(context.Background(), in)
	if first.Hit() {
		t.Fatal("hit an empty cache")
	}
	if first.Writeback == nil {
		t.Fatal("no writeback token for a streaming request")
	}

	live := liveStream(capturedAnswer)
	capture := NewStreamCapture(context.Background(), live, c, first.Writeback, servedBy(), "chat-default")

	forwarded := drain(t, capture)
	assertWellFormed(t, forwarded)
	if got := concatDeltas(forwarded); got != capturedAnswer {
		t.Fatalf("the tee altered the forwarded stream:\n got %q\nwant %q", got, capturedAnswer)
	}
	if !live.closed {
		t.Fatal("the capture did not close the upstream; the provider would keep generating")
	}

	<-capture.Settled()
	if store.Len() != 1 {
		t.Fatalf("a cleanly-terminated stream was not captured (%d entries)", store.Len())
	}

	// Now the read side.
	hit := c.Lookup(context.Background(), in)
	if !hit.Hit() {
		t.Fatalf("the captured stream is not readable: %q", hit.Outcome.Outcome)
	}
	if hit.Entry == nil {
		t.Fatal("a hit carried no entry; streaming replay needs it")
	}

	replay := drain(t, NewReplayStream(context.Background(), hit.Entry, ReplayOptions{ChunkRunes: 5}))
	assertWellFormed(t, replay)

	if got := concatDeltas(replay); got != capturedAnswer {
		t.Fatalf("replayed deltas do not reconstruct the answer:\n got %q\nwant %q", got, capturedAnswer)
	}

	// The terminal event carries the stored finish reason and the stored token
	// counts — the caller's usage numbers look normal (10 §8.2).
	terminal := replay[len(replay)-1]
	if terminal.FinishReason != canonical.FinishStop {
		t.Fatalf("finish_reason = %q, want %q", terminal.FinishReason, canonical.FinishStop)
	}
	if terminal.Usage.TotalTokens != 18 {
		t.Fatalf("replayed usage = %+v, want the stored counts", terminal.Usage)
	}
	// ...while the cost is zero, because no provider tokens were spent.
	if terminal.Usage.EstimatedCost == nil || terminal.Usage.EstimatedCost.Amount != "0" {
		t.Fatalf("replayed cost = %+v, want an explicit zero", terminal.Usage.EstimatedCost)
	}
	// And the savings were recorded against the avoided cost.
	if got := c.Metrics().TotalSavings(); got != "0.0021" {
		t.Fatalf("savings = %q, want 0.0021", got)
	}
}

// TestStreamCaptureDiscardsIncompleteStreams is the rule that makes capture safe
// (07 §7.1, 10 §8.1): "a partial answer must never become a cache entry."
func TestStreamCaptureDiscardsIncompleteStreams(t *testing.T) {
	tests := []struct {
		name   string
		events []provider.Event
	}{
		{
			name: "terminal error mid-answer",
			events: []provider.Event{
				{Type: canonical.EventOpen}, delta(0, "half an ans"),
				{Type: canonical.EventError, Err: canonical.Newf(canonical.CodeProviderUnavailable, "upstream died")},
			},
		},
		{
			// The provider connection ended with no message_stop: a truncation, not
			// a clean finish.
			name: "upstream ended without a terminal event",
			events: []provider.Event{
				{Type: canonical.EventOpen}, delta(0, "half an ans"),
			},
		},
		{
			name: "usage arrived but the answer never finished",
			events: []provider.Event{
				{Type: canonical.EventOpen}, delta(0, "partial"),
				{Type: canonical.EventUsage, Usage: &canonical.Usage{PromptTokens: 11, CompletionTokens: 2}},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, store, in := seededCapture(t)
			first := c.Lookup(context.Background(), in)

			capture := NewStreamCapture(context.Background(), &scriptedStream{events: tc.events}, c, first.Writeback, servedBy(), "chat-default")
			drain(t, capture)
			<-capture.Settled()

			if store.Len() != 0 {
				t.Fatal("a partial answer was written to the cache")
			}
			if c.Lookup(context.Background(), in).Hit() {
				t.Fatal("a partial answer became a servable entry")
			}
		})
	}
}

// TestStreamCaptureAbortsOnClientCancellation covers the composition 07 §7.1
// requires: cancellation stops the upstream AND aborts the capture. The pump's
// deferred Close is the only signal, so Close before `done` must discard.
func TestStreamCaptureAbortsOnClientCancellation(t *testing.T) {
	c, store, in := seededCapture(t)
	first := c.Lookup(context.Background(), in)

	live := liveStream(capturedAnswer)
	capture := NewStreamCapture(context.Background(), live, c, first.Writeback, servedBy(), "chat-default")

	// Consume a couple of deltas, then abandon the stream — the client hung up.
	for i := 0; i < 3; i++ {
		if !capture.Next() {
			t.Fatal("the stream ended early")
		}
	}
	if err := capture.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	<-capture.Settled()

	if store.Len() != 0 {
		t.Fatal("a cancelled stream was captured")
	}
	if !live.closed {
		t.Fatal("cancellation did not close the upstream; tokens would keep being billed")
	}
}

// TestStreamCaptureWithNoWritebackTokenForwardsCleanly asserts the capture is a
// transparent pass-through when the gate said not to write (deny/readonly), so no
// call site has to re-check the directive.
func TestStreamCaptureWithNoWritebackTokenForwardsCleanly(t *testing.T) {
	c, store, _ := seededCapture(t)

	live := liveStream(capturedAnswer)
	capture := NewStreamCapture(context.Background(), live, c, nil, servedBy(), "chat-default")

	forwarded := drain(t, capture)
	assertWellFormed(t, forwarded)
	if got := concatDeltas(forwarded); got != capturedAnswer {
		t.Fatalf("forwarded content = %q", got)
	}
	<-capture.Settled()
	if store.Len() != 0 {
		t.Fatal("a capture with no writeback token stored an entry")
	}
}

// TestStreamCaptureAndReplayToolCalls covers tool-call fragments: the id and name
// arrive once and the arguments concatenate to valid JSON by the terminal event
// (05 §7.2), on both the capture and the replay side.
func TestStreamCaptureAndReplayToolCalls(t *testing.T) {
	_, store, in := seededCapture(t)
	// A tool-bearing request is only cacheable once an operator classifies the
	// tool read-only (07 §6.2) — assert the whole path under that classification.
	policy := DefaultPolicy()
	policy.ReadOnlyTools = []string{"lookup_docs"}
	c := New(store, policy)

	in.Request.Tools = []canonical.Tool{{
		Type: toolTypeFunction, Function: canonical.ToolFunction{Name: "lookup_docs"},
	}}
	first := c.Lookup(context.Background(), in)
	if first.Writeback == nil {
		t.Fatalf("a read-only tool request was refused: %q", first.Outcome.Outcome)
	}

	live := &scriptedStream{events: []provider.Event{
		{Type: canonical.EventOpen},
		{Type: canonical.EventToolCallDelta, Index: 0, ToolCall: &canonical.ToolCallDeltaBody{
			ID: "call_9", Name: "lookup_docs",
		}},
		{Type: canonical.EventToolCallDelta, Index: 0, ToolCall: &canonical.ToolCallDeltaBody{
			ArgumentsDelta: `{"query":`,
		}},
		{Type: canonical.EventToolCallDelta, Index: 0, ToolCall: &canonical.ToolCallDeltaBody{
			ArgumentsDelta: `"refunds"}`,
		}},
		doneEvent(canonical.FinishToolCalls, testUsage()),
	}}

	capture := NewStreamCapture(context.Background(), live, c, first.Writeback, servedBy(), "chat-default")
	drain(t, capture)
	<-capture.Settled()

	hit := c.Lookup(context.Background(), in)
	if !hit.Hit() {
		t.Fatalf("the tool-call stream was not captured: %q", hit.Outcome.Outcome)
	}

	// The assembled unary form: content stays nil because the model called a tool
	// instead of speaking (05 §6.2).
	choice := hit.Response.Choices[0]
	if choice.Message.Content != nil {
		t.Fatalf("content = %q, want nil for a tool-call turn", *choice.Message.Content)
	}
	if len(choice.Message.ToolCalls) != 1 {
		t.Fatalf("got %d tool calls, want 1", len(choice.Message.ToolCalls))
	}
	tc := choice.Message.ToolCalls[0]
	if tc.ID != "call_9" || tc.Function.Name != "lookup_docs" {
		t.Fatalf("tool call identity = %+v", tc)
	}
	if tc.Function.Arguments != `{"query":"refunds"}` {
		t.Fatalf("arguments = %q, want the concatenated fragments", tc.Function.Arguments)
	}
	if choice.FinishReason != canonical.FinishToolCalls {
		t.Fatalf("finish_reason = %q", choice.FinishReason)
	}

	// The replayed form: id and name on the first fragment, then the arguments.
	replay := drain(t, NewReplayStream(context.Background(), hit.Entry, ReplayOptions{}))
	assertWellFormed(t, replay)

	var args strings.Builder
	var sawIdentity bool
	for _, ev := range replay {
		if ev.Type != canonical.EventToolCallDelta {
			continue
		}
		if ev.ToolCall.ID != "" {
			if ev.ToolCall.ID != "call_9" || ev.ToolCall.Name != "lookup_docs" {
				t.Fatalf("replayed identity = %+v", ev.ToolCall)
			}
			sawIdentity = true
		}
		args.WriteString(ev.ToolCall.ArgumentsDelta)
	}
	if !sawIdentity {
		t.Fatal("the replay never emitted the tool call id and name")
	}
	if args.String() != `{"query":"refunds"}` {
		t.Fatalf("replayed arguments = %q", args.String())
	}
	if replay[len(replay)-1].FinishReason != canonical.FinishToolCalls {
		t.Fatalf("replayed finish_reason = %q", replay[len(replay)-1].FinishReason)
	}
}

// TestReplayPreservesMultiByteCharacters is the chunking test. Splitting a UTF-8
// sequence across two deltas would put an invalid code unit in a JSON string,
// silently corrupting the content of a cache hit while the live path is unaffected.
func TestReplayPreservesMultiByteCharacters(t *testing.T) {
	// Deliberately mixes 1-, 2-, 3-, and 4-byte runes.
	const text = "café → 日本語 🎉 ünïcödé"

	entry := &Entry{
		SchemaVersion: entrySchemaVersion,
		Response: canonical.Response{
			Choices: []canonical.Choice{{
				Index:        0,
				Message:      canonical.ResponseMessage{Role: canonical.RoleAssistant, Content: ptrStr(text)},
				FinishReason: canonical.FinishStop,
			}},
		},
	}

	// Every chunk size, so no boundary is untested.
	for size := 1; size <= len([]rune(text))+3; size++ {
		events := drain(t, NewReplayStream(context.Background(), entry, ReplayOptions{ChunkRunes: size}))
		assertWellFormed(t, events)
		if got := concatDeltas(events); got != text {
			t.Fatalf("chunk size %d corrupted the content:\n got %q\nwant %q", size, got, text)
		}
		for _, ev := range events {
			if ev.Type != canonical.EventDelta {
				continue
			}
			// Each delta must be independently valid UTF-8, because each is
			// serialized as its own JSON string on the wire. An invalid one would
			// be silently replaced with U+FFFD by the encoder.
			if !utf8.ValidString(ev.Delta.Text) {
				t.Fatalf("chunk size %d produced an invalid UTF-8 delta %q", size, ev.Delta.Text)
			}
		}
	}
}

// TestReplayCancellationIsCheap covers 07 §7.2: "if the client disconnects
// mid-replay, the gateway simply stops emitting. There is no upstream to cancel
// and no tokens being paid for."
func TestReplayCancellationIsCheap(t *testing.T) {
	long := strings.Repeat("word ", 500)
	entry := &Entry{
		SchemaVersion: entrySchemaVersion,
		Response: canonical.Response{Choices: []canonical.Choice{{
			Message:      canonical.ResponseMessage{Role: canonical.RoleAssistant, Content: &long},
			FinishReason: canonical.FinishStop,
		}}},
	}

	t.Run("context cancellation stops emission", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		s := NewReplayStream(ctx, entry, ReplayOptions{ChunkRunes: 4})

		var n int
		for s.Next() {
			n++
			if n == 5 {
				cancel()
			}
			if n > 20 {
				t.Fatal("cancellation did not stop the replay")
			}
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if s.Err() != nil {
			t.Fatalf("a replay reported an error: %v", s.Err())
		}
	})

	t.Run("Close stops emission", func(t *testing.T) {
		s := NewReplayStream(context.Background(), entry, ReplayOptions{ChunkRunes: 4})
		if !s.Next() {
			t.Fatal("the replay produced nothing")
		}
		if err := s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if s.Next() {
			t.Fatal("the replay kept emitting after Close")
		}
		// Close must be safe to call repeatedly, as the pump's defer may double up
		// with an explicit close.
		if err := s.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	})

	t.Run("pacing is bounded by cancellation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		s := NewReplayStream(ctx, entry, ReplayOptions{ChunkRunes: 1, Pace: 10 * time.Millisecond})

		start := time.Now()
		for s.Next() {
		}
		_ = s.Close()
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("a paced replay ignored cancellation for %v", elapsed)
		}
	})
}

// TestReplayOfDegenerateEntryStillTerminates asserts the contract holds even with
// nothing to replay: a stream must carry exactly one terminal event (10 §2.2).
func TestReplayOfDegenerateEntryStillTerminates(t *testing.T) {
	for name, entry := range map[string]*Entry{
		"nil entry":     nil,
		"no choices":    {SchemaVersion: entrySchemaVersion},
		"empty content": {SchemaVersion: entrySchemaVersion, Response: canonical.Response{Choices: []canonical.Choice{{Message: canonical.ResponseMessage{Content: ptrStr("")}, FinishReason: canonical.FinishStop}}}},
		"nil content":   {SchemaVersion: entrySchemaVersion, Response: canonical.Response{Choices: []canonical.Choice{{FinishReason: canonical.FinishLength}}}},
	} {
		t.Run(name, func(t *testing.T) {
			events := drain(t, NewReplayStream(context.Background(), entry, ReplayOptions{}))
			assertWellFormed(t, events)
		})
	}
}

// TestReplayCarriesTheOriginalFinishReason asserts `length` and `content_filter`
// survive a round trip. They are complete, honest outcomes rather than errors
// (10 §2.5), so replaying them as `stop` would tell a caller a truncated answer
// was whole.
func TestReplayCarriesTheOriginalFinishReason(t *testing.T) {
	for _, reason := range []canonical.FinishReason{
		canonical.FinishStop, canonical.FinishLength,
		canonical.FinishToolCalls, canonical.FinishContentFilter,
	} {
		t.Run(string(reason), func(t *testing.T) {
			c, store, in := seededCapture(t)
			first := c.Lookup(context.Background(), in)

			live := &scriptedStream{events: []provider.Event{
				{Type: canonical.EventOpen}, delta(0, "answer"),
				doneEvent(reason, testUsage()),
			}}
			capture := NewStreamCapture(context.Background(), live, c, first.Writeback, servedBy(), "chat-default")
			drain(t, capture)
			<-capture.Settled()
			if store.Len() != 1 {
				t.Fatal("the stream was not captured")
			}

			hit := c.Lookup(context.Background(), in)
			if !hit.Hit() {
				t.Fatal("not readable")
			}
			if hit.Response.Choices[0].FinishReason != reason {
				t.Fatalf("stored finish_reason = %q, want %q", hit.Response.Choices[0].FinishReason, reason)
			}
			events := drain(t, NewReplayStream(context.Background(), hit.Entry, ReplayOptions{}))
			if got := events[len(events)-1].FinishReason; got != reason {
				t.Fatalf("replayed finish_reason = %q, want %q", got, reason)
			}
		})
	}
}

// TestCapturedEntryRecordsTheServingModel asserts the entry carries the concrete
// backing, so a replayed `open` can name the model that actually produced the
// content (10 §8.2) rather than implying a provider call that never happened.
func TestCapturedEntryRecordsTheServingModel(t *testing.T) {
	c, _, in := seededCapture(t)
	first := c.Lookup(context.Background(), in)

	capture := NewStreamCapture(context.Background(), liveStream("hello"), c, first.Writeback, servedBy(), "chat-default")
	drain(t, capture)
	<-capture.Settled()

	hit := c.Lookup(context.Background(), in)
	if hit.Entry == nil || hit.Entry.ServedBy == nil {
		t.Fatal("the entry did not record its serving backing")
	}
	if hit.Entry.ServedBy.Model != "claude-x" || hit.Entry.ServedBy.Provider != "anthropic" {
		t.Fatalf("served_by = %+v", hit.Entry.ServedBy)
	}
	// The caller-visible response still echoes the LOGICAL model (05 §6.1).
	if hit.Response.Model != "chat-default" {
		t.Fatalf("response model = %q, want the logical id", hit.Response.Model)
	}
}

// TestChunkByRunes covers the chunker directly, including the boundary cases the
// replay depends on.
func TestChunkByRunes(t *testing.T) {
	if got := chunkByRunes("", 4); got != nil {
		t.Fatalf("empty input produced %v, want nil", got)
	}
	if got := chunkByRunes("abc", 10); len(got) != 1 || got[0] != "abc" {
		t.Fatalf("short input produced %v", got)
	}
	got := chunkByRunes("abcdefg", 3)
	want := []string{"abc", "def", "g"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
	// Exact multiples must not emit a trailing empty chunk that would forward as a
	// content-free delta.
	for _, chunk := range chunkByRunes("abcdef", 3) {
		if chunk == "" {
			t.Fatal("the chunker emitted an empty chunk")
		}
	}
}
