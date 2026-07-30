package openai

import (
	"context"
	"encoding/json"
	"io"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/sse"
)

// doneSentinel terminates this provider's stream. It is a literal, not JSON, so
// a decoder that assumes every data line parses as an object fails on the last
// frame of every successful stream.
const doneSentinel = "[DONE]"

// stream implements provider.Stream over this provider's SSE chunk sequence
// (06 §4.1 translate_stream).
//
// The translation is genuinely incremental: each upstream frame produces zero or
// more canonical events as it arrives. Buffering the whole stream to fake
// incrementality is explicitly forbidden (06 §4.1) — it would destroy the
// time-to-first-token property that streaming exists to provide.
//
// Upstream shape → canonical shape:
//
//	first chunk                    -> open
//	delta.content                  -> delta
//	delta.refusal                  -> delta  (and forces content_filter at the end)
//	delta.tool_calls[i] first frag -> tool_call.delta with id + name
//	delta.tool_calls[i] arguments  -> tool_call.delta with arguments fragment
//	choices[].finish_reason         -> (retained; NOT terminal — usage may follow)
//	chunk with usage, no choices    -> usage
//	data: [DONE]                   -> done      (authoritative final usage)
//	EOF with no finish_reason       -> error     (terminal, truncation)
//	transport failure              -> error     (terminal)
//
// # Why finish_reason is not terminal
//
// This provider sends the stop reason on one chunk and the usage totals on a
// LATER one. Terminating at the stop reason would discard the only token counts
// the provider ever reports for a streamed request, and every streamed cost
// record would be zero. The terminal event waits for the sentinel.
type stream struct {
	ctx    context.Context
	cancel context.CancelFunc
	body   io.ReadCloser
	dec    *sse.Decoder

	// pending holds canonical events produced from the current upstream frame.
	// One frame can carry several tool-call fragments, so this is a queue rather
	// than a single slot.
	pending []provider.Event
	current provider.Event

	// opened guards the exactly-one-open rule (10 §2.2): the first frame emits
	// open, every later frame must not.
	opened bool

	// toolNamed records which tool-call indexes have already had their id and
	// name emitted, so the "first fragment only" contract holds even if the
	// provider repeats them (05 §7.2).
	toolNamed map[int]bool

	finishReason string
	refused      bool
	usage        canonical.Usage
	usageSeen    bool
	model        string

	// deliveredContent records whether any delta reached the consumer. It is the
	// load-bearing flag on a terminal error (10 §2.3): it tells the caller
	// whether a partial answer is already on screen, and therefore whether a
	// whole-request retry is safe.
	deliveredContent bool

	done bool
	err  error
}

func newStream(ctx context.Context, cancel context.CancelFunc, body io.ReadCloser) *stream {
	return &stream{
		ctx:       ctx,
		cancel:    cancel,
		body:      body,
		dec:       sse.NewDecoder(body),
		toolNamed: make(map[int]bool),
	}
}

// Next implements provider.Stream.
func (s *stream) Next() bool {
	if len(s.pending) > 0 {
		return s.popPending()
	}
	if s.done {
		return false
	}

	for s.dec.Next() {
		// Honor cancellation between frames as well as inside the transport, so
		// a client disconnect stops the pump promptly rather than after the next
		// token happens to arrive (10 §5).
		if err := s.ctx.Err(); err != nil {
			s.finishWithError(ClassifyError(s.ctx, err))
			return s.popPending()
		}

		s.translate(s.dec.Frame())
		if len(s.pending) > 0 {
			return s.popPending()
		}
		if s.done {
			return false
		}
	}

	// The upstream loop ended. Distinguish a transport failure from a clean end
	// of frames.
	if err := s.dec.Err(); err != nil {
		s.finishWithError(ClassifyError(s.ctx, err))
		return s.popPending()
	}

	if s.finishReason != "" {
		// The generation demonstrably completed — the provider reported why it
		// stopped — and only the sentinel is missing. Reporting an error here
		// would call a complete answer broken.
		s.finish()
		return s.popPending()
	}

	// The connection ended with no stop reason and no sentinel. That is an
	// upstream disconnect mid-generation, not a clean finish, and must be
	// reported as such — claiming `done` here would tell the caller a truncated
	// answer was complete (10 §2.5).
	s.finishWithError(canonical.Newf(canonical.CodeProviderUnavailable,
		"provider stream terminated before completion"))
	return s.popPending()
}

func (s *stream) popPending() bool {
	if len(s.pending) == 0 {
		return false
	}
	s.current, s.pending = s.pending[0], s.pending[1:]
	return true
}

// translate maps one upstream frame onto zero or more canonical events.
func (s *stream) translate(f sse.Frame) {
	if f.Data == doneSentinel {
		s.finish()
		return
	}

	var chunk streamChunk
	if err := json.Unmarshal([]byte(f.Data), &chunk); err != nil {
		// A frame that is not a chunk means the adapter and the provider no
		// longer agree on the wire format. Failing loudly is right: silently
		// skipping it would produce a stream that quietly lost content.
		s.finishWithError(canonical.Wrap(canonical.CodeInternal, err,
			"the provider sent a stream frame the adapter could not decode"))
		return
	}

	if !s.opened {
		s.opened = true
		if chunk.Model != "" {
			s.model = chunk.Model
		}
		s.emit(provider.Event{Type: canonical.EventOpen})
	}

	// Usage arrives on its own choices-empty chunk near the end.
	if chunk.Usage != nil {
		s.usage = ReportUsage(chunk.Usage)
		s.usageSeen = true
		// Intermediate usage is advisory (10 §2.4); the authoritative totals
		// ride on `done`. It is emitted anyway so a caller can enforce a live
		// budget ceiling mid-stream rather than discovering an overrun after
		// paying for it (05 §7.3).
		u := s.usage
		s.emit(provider.Event{Type: canonical.EventUsage, Usage: &u})
	}

	for _, choice := range chunk.Choices {
		if choice.FinishReason != nil && *choice.FinishReason != "" {
			s.finishReason = *choice.FinishReason
		}

		if choice.Delta.Content != nil && *choice.Delta.Content != "" {
			s.deliveredContent = true
			s.emit(provider.Event{
				Type:  canonical.EventDelta,
				Index: choice.Index,
				Delta: &canonical.DeltaContent{Type: "text", Text: *choice.Delta.Content},
			})
		}

		if choice.Delta.Refusal != nil && *choice.Delta.Refusal != "" {
			// The refusal text is the assistant's answer; withholding it would
			// leave the caller with an empty stream and no explanation. The
			// terminal finish reason is forced to content_filter below.
			s.refused = true
			s.deliveredContent = true
			s.emit(provider.Event{
				Type:  canonical.EventDelta,
				Index: choice.Index,
				Delta: &canonical.DeltaContent{Type: "text", Text: *choice.Delta.Refusal},
			})
		}

		for _, tc := range choice.Delta.ToolCalls {
			body := &canonical.ToolCallDeltaBody{ArgumentsDelta: tc.Function.Arguments}
			if !s.toolNamed[tc.Index] && (tc.ID != "" || tc.Function.Name != "") {
				s.toolNamed[tc.Index] = true
				body.ID, body.Name = tc.ID, tc.Function.Name
			}
			if body.ID == "" && body.Name == "" && body.ArgumentsDelta == "" {
				continue
			}
			s.emit(provider.Event{
				Type:     canonical.EventToolCallDelta,
				Index:    tc.Index,
				ToolCall: body,
			})
		}
	}
}

// finish queues the clean terminal event. Exactly one terminal event closes a
// stream (10 §2.2), so this is a no-op once done is set.
func (s *stream) finish() {
	if s.done {
		return
	}
	s.done = true
	u := s.usage
	s.emit(provider.Event{
		Type:         canonical.EventDone,
		FinishReason: TranslateFinishReason(s.finishReason, s.refused),
		Usage:        &u,
		// Zero usage here is not an estimate — it is the honest report that this
		// provider told us nothing. Marking it estimated would claim a local
		// count that was never made (06 §4.1).
		UsageEstimated: false,
	})
}

// finishWithError queues the terminal error event.
func (s *stream) finishWithError(ce *canonical.Error) {
	if s.done {
		return
	}
	s.done = true
	s.err = ce
	s.emit(provider.Event{Type: canonical.EventError, Err: ce})
}

func (s *stream) emit(e provider.Event) { s.pending = append(s.pending, e) }

// Event implements provider.Stream.
func (s *stream) Event() provider.Event { return s.current }

// Err implements provider.Stream.
func (s *stream) Err() error { return s.err }

// DeliveredContent reports whether any delta reached the consumer.
func (s *stream) DeliveredContent() bool { return s.deliveredContent }

// Model reports the concrete model the provider used, known after the first
// chunk.
func (s *stream) Model() string { return s.model }

// UsageReported reports whether the provider ever sent token counts.
//
// It exists because this provider withholds usage until the end of the stream:
// a stream cancelled before then has no provider-reported input count at all,
// and the metering path must be able to tell that apart from a genuine zero
// (10 §6, 15-cost-tracking §3).
func (s *stream) UsageReported() bool { return s.usageSeen }

// Close implements provider.Stream. It cancels the request context and releases
// the connection, which stops the generation and therefore stops token billing
// (10 §5). Both halves matter: closing the body alone would leave a request
// whose context is still live, and cancelling alone would leak the connection.
func (s *stream) Close() error {
	s.cancel()
	return s.body.Close()
}
