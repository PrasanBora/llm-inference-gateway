package reliability

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// fakeStream replays a scripted event sequence and then a terminal error, which is
// the shape every mid-stream failure takes once the adapter has normalized it.
type fakeStream struct {
	events []provider.Event
	err    error

	// stall holds the stream open without emitting, to exercise the
	// time-to-first-token boundary.
	stall time.Duration

	mu     sync.Mutex
	i      int
	closed bool
	cur    provider.Event
}

func (f *fakeStream) Next() bool {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return false
	}
	if f.i >= len(f.events) {
		stall := f.stall
		f.mu.Unlock()
		if stall > 0 {
			time.Sleep(stall)
		}
		return false
	}
	f.cur = f.events[f.i]
	f.i++
	f.mu.Unlock()
	return true
}

func (f *fakeStream) Event() provider.Event { return f.cur }

func (f *fakeStream) Err() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.closed {
		return nil
	}
	return f.err
}

func (f *fakeStream) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	return nil
}

func (f *fakeStream) isClosed() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

func delta(text string) provider.Event {
	return provider.Event{Type: canonical.EventDelta, Delta: &canonical.DeltaContent{Text: text}}
}

func done() provider.Event {
	return provider.Event{Type: canonical.EventDone, FinishReason: canonical.FinishStop}
}

func streamExecutor(clock *testClock, b *Breaker) *Executor {
	if b == nil {
		b = NewBreaker(BreakerConfig{VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1 << 20},
			WithClock(clock.Now))
	}
	return NewExecutor(testConfig(), b, WithExecutorClock(clock.Now))
}

func drain(t *testing.T, s *Stream) (text string, events int) {
	t.Helper()
	for s.Next() {
		ev := s.Event()
		events++
		if ev.Type == canonical.EventDelta && ev.Delta != nil {
			text += ev.Delta.Text
		}
	}
	return text, events
}

// TestStreamFailsOverBeforeFirstByte is the recoverable half of 10 §7.
func TestStreamFailsOverBeforeFirstByte(t *testing.T) {
	clock := newTestClock()
	e := streamExecutor(clock, nil)

	// A fresh upstream per attempt, because the layer legitimately RETRIES a
	// candidate before advancing (11 §8.1 says the pre-first-byte window follows the
	// normal rules of §4-§6, and those include bounded retry).
	var opened []string
	var abandoned []*fakeStream
	open := func(_ context.Context, tgt provider.Target) (provider.Stream, error) {
		opened = append(opened, tgt.Provider)
		if tgt.Provider == "a" {
			f := &fakeStream{err: canonical.Newf(canonical.CodeProviderUnavailable, "died at open")}
			abandoned = append(abandoned, f)
			return f, nil
		}
		return &fakeStream{events: []provider.Event{delta("hello "), delta("world"), done()}}, nil
	}

	s, err := e.Stream(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), open)
	if err != nil {
		t.Fatalf("stream open: %v", err)
	}
	defer s.Close()

	text, _ := drain(t, s)
	if s.Err() != nil {
		t.Fatalf("stream error = %v, want a transparently recovered stream", s.Err())
	}
	if text != "hello world" {
		t.Fatalf("text = %q, want the second candidate's complete generation", text)
	}
	if opened[len(opened)-1] != "b" {
		t.Fatalf("opened = %v, want a failover to b", opened)
	}
	for i, f := range abandoned {
		if !f.isClosed() {
			t.Errorf("abandoned upstream %d is still open; closing it is what stops token billing", i)
		}
	}
	if served := s.Served(); served == nil || served.Provider != "b" {
		t.Fatalf("served = %+v, want b", served)
	}
}

// TestStreamNeverSplicesAfterDelivery is the single most important correctness rule
// in the package.
func TestStreamNeverSplicesAfterDelivery(t *testing.T) {
	clock := newTestClock()
	e := streamExecutor(clock, nil)

	first := &fakeStream{
		events: []provider.Event{delta("The capital of Australia is Sydn")},
		err:    canonical.Newf(canonical.CodeProviderUnavailable, "connection died mid-generation"),
	}
	second := &fakeStream{events: []provider.Event{delta("The capital of Australia is Canberra"), done()}}

	opens := 0
	open := func(_ context.Context, tgt provider.Target) (provider.Stream, error) {
		opens++
		if tgt.Provider == "a" {
			return first, nil
		}
		return second, nil
	}

	s, err := e.Stream(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), open)
	if err != nil {
		t.Fatalf("stream open: %v", err)
	}
	defer s.Close()

	text, _ := drain(t, s)

	if opens != 1 {
		t.Fatalf("upstream opens = %d, want 1: once a delta is on its way to the caller "+
			"a second generation can only duplicate or contradict it", opens)
	}
	if text != "The capital of Australia is Sydn" {
		t.Fatalf("text = %q, want only the delivered prefix — no splice", text)
	}
	if s.Err() == nil {
		t.Fatal("the stream must fail clearly so the caller knows the partial answer is incomplete")
	}
	mustCode(t, s.Err(), canonical.CodeProviderUnavailable)
	if !s.Delivered() {
		t.Error("Delivered must report that content reached the caller")
	}
}

// TestStreamFailsOverOnTimeToFirstToken pins 10 §9's claim that TTFT is the only
// stream timeout whose expiry lands inside the recoverable window.
func TestStreamFailsOverOnTimeToFirstToken(t *testing.T) {
	clock := newTestClock()
	cfg := testConfig()
	tier := cfg.Tiers["test"]
	tier.FirstTokenTimeout = 30 * time.Millisecond
	cfg.Tiers["test"] = tier

	e := NewExecutor(cfg, NewBreaker(BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1 << 20,
	}, WithClock(clock.Now)), WithExecutorClock(clock.Now))

	var stalled []*fakeStream
	open := func(_ context.Context, tgt provider.Target) (provider.Stream, error) {
		if tgt.Provider == "a" {
			f := &fakeStream{stall: 200 * time.Millisecond}
			stalled = append(stalled, f)
			return f, nil
		}
		return &fakeStream{events: []provider.Event{delta("ok"), done()}}, nil
	}

	s, err := e.Stream(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), open)
	if err != nil {
		t.Fatalf("stream open: %v", err)
	}
	defer s.Close()

	text, _ := drain(t, s)
	if text != "ok" {
		t.Fatalf("text = %q, want the healthy candidate's output after a TTFT failover", text)
	}
	if len(stalled) == 0 {
		t.Fatal("expected the stalled candidate to have been tried")
	}
	for i, f := range stalled {
		if !f.isClosed() {
			t.Errorf("stalled upstream %d was left open: a TTFT failover must cancel it", i)
		}
	}
}

func TestStreamOpenErrorFailsOverAndExhaustsCleanly(t *testing.T) {
	clock := newTestClock()
	e := streamExecutor(clock, nil)

	open := func(_ context.Context, _ provider.Target) (provider.Stream, error) {
		return nil, canonical.Newf(canonical.CodeProviderUnavailable, "connection refused")
	}
	_, err := e.Stream(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a", "b")), open)

	ce := mustCode(t, err, canonical.CodeProviderUnavailable)
	if ce.ProviderContext == nil || len(ce.ProviderContext.Attempts) == 0 {
		t.Error("the exhaustion error must carry the attempt trail")
	}
}

// TestStreamReportsHealthAtTermination guards 12 §3.3: a stream that opens and then
// dies is a provider-health failure, and a stream that completes is a success. The
// open itself is not the outcome.
func TestStreamReportsHealthAtTermination(t *testing.T) {
	clock := newTestClock()
	b := NewBreaker(BreakerConfig{VolumeThreshold: 1 << 20, ConsecutiveThreshold: 2},
		WithClock(clock.Now))
	e := streamExecutor(clock, b)

	dying := func(_ context.Context, _ provider.Target) (provider.Stream, error) {
		return &fakeStream{
			events: []provider.Event{delta("partial")},
			err:    canonical.Newf(canonical.CodeProviderUnavailable, "died"),
		}, nil
	}
	for i := 0; i < 2; i++ {
		s, err := e.Stream(context.Background(),
			e.NewPlan(context.Background(), "test", candidates("a")), dying)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		drain(t, s)
		_ = s.Close()
	}

	if got := b.State(Key{Provider: "a", Model: "m"}); got != StateOpen {
		t.Fatalf("state = %s, want open: a stream that dies mid-generation is a health "+
			"failure even though its open succeeded", got)
	}
}

func TestStreamCloseIsSafeMidStreamAndYieldsNoHealthEvidence(t *testing.T) {
	clock := newTestClock()
	b := NewBreaker(BreakerConfig{VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1},
		WithClock(clock.Now))
	e := streamExecutor(clock, b)

	up := &fakeStream{events: []provider.Event{delta("a"), delta("b"), delta("c"), done()}}
	s, err := e.Stream(context.Background(),
		e.NewPlan(context.Background(), "test", candidates("a")),
		func(_ context.Context, _ provider.Target) (provider.Stream, error) { return up, nil })
	if err != nil {
		t.Fatalf("stream open: %v", err)
	}

	if !s.Next() {
		t.Fatal("expected the first delta")
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("close must be idempotent: %v", err)
	}
	if !up.isClosed() {
		t.Error("Close must tear down the upstream generation")
	}
	if s.Next() {
		t.Error("a closed stream must not keep yielding")
	}
	if got := b.State(Key{Provider: "a", Model: "m"}); got != StateClosed {
		t.Fatalf("state = %s, want closed: a caller who hung up has told us nothing "+
			"about the provider", got)
	}
}
