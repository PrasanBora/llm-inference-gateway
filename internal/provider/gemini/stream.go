package gemini

import (
	"context"
	"encoding/json"
	"io"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/sse"
)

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
//	first chunk                   -> open, then usage (prompt tokens are known)
//	part.text                     -> delta
//	part.functionCall             -> tool_call.delta, id + name + whole arguments
//	usageMetadata (every chunk)   -> usage       (cumulative, not incremental)
//	candidate.finishReason        -> (retained)
//	promptFeedback.blockReason    -> error       (terminal, content_filtered)
//	clean EOF after a finishReason -> done       (authoritative final usage)
//	clean EOF with no finishReason -> error      (terminal, truncation)
//	transport failure             -> error      (terminal)
//
// # Three things this shape forces
//
// There is no terminal frame and no sentinel: the stream simply ends. "Did the
// generation finish?" is answerable only from whether a finishReason was ever
// seen, which is why that value is tracked rather than forwarded and forgotten.
//
// Frames are unnamed, so the event type has to be inferred from the payload's
// shape rather than read off a label.
//
// A function call arrives WHOLE — this provider does not fragment tool
// arguments. The canonical contract promises only that argument fragments
// concatenate to valid JSON by the terminal event (05 §7.2), and one fragment
// that is already the complete payload satisfies that. The adapter must NOT
// invent artificial fragmentation to look more like another provider; the
// canonical consumer already handles either.
type stream struct {
	ctx    context.Context
	cancel context.CancelFunc
	body   io.ReadCloser
	dec    *sse.Decoder

	pending []provider.Event
	current provider.Event

	// opened guards the exactly-one-open rule (10 §2.2).
	opened bool

	// toolIndex assigns each function call a position, which is what the
	// synthesized call id is derived from (see canonicalToolCall).
	toolIndex int

	finishReason string
	hasToolCall  bool
	usage        canonical.Usage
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
	return &stream{ctx: ctx, cancel: cancel, body: body, dec: sse.NewDecoder(body)}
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

	if s.finishReason != "" || s.hasToolCall {
		s.finish()
		return s.popPending()
	}

	// The connection ended with no stop reason. With no sentinel to withhold,
	// that absence is the ONLY evidence of truncation available — and claiming
	// `done` here would tell the caller a cut-off answer was complete
	// (10 §2.5, 06 §7.2 silent truncation).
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
	var chunk generateResponse
	if err := json.Unmarshal([]byte(f.Data), &chunk); err != nil {
		// A frame that is not a response means the adapter and the provider no
		// longer agree on the wire format. Failing loudly is right: silently
		// skipping it would produce a stream that quietly lost content.
		s.finishWithError(canonical.Wrap(canonical.CodeInternal, err,
			"the provider sent a stream frame the adapter could not decode"))
		return
	}

	if !s.opened {
		s.opened = true
		if chunk.ModelVersion != "" {
			s.model = chunk.ModelVersion
		}
		s.emit(provider.Event{Type: canonical.EventOpen})
	}

	// A safety block can arrive mid-stream as well as before generation.
	if chunk.PromptFeedback != nil && chunk.PromptFeedback.BlockReason != "" {
		s.finishWithError(canonical.Newf(canonical.CodeContentFiltered,
			"the provider's safety system blocked this generation"))
		return
	}

	if chunk.UsageMetadata != nil {
		usage := ReportUsage(chunk.UsageMetadata)

		// Every chunk carries cumulative usage, so prompt tokens are known from
		// the FIRST one. Emitting immediately is what makes cancellation
		// accounting honest: a stream cancelled before any output has still
		// consumed its full input, and cancellation does not make
		// already-generated tokens free (05 §7.4, 15-cost-tracking §3).
		//
		// Unchanged totals are skipped. Because usage rides on every chunk rather
		// than on its own event, forwarding each one would roughly double the
		// frames on the wire to carry no new information — and the intermediate
		// events are advisory anyway (10 §2.4).
		if usage != s.usage {
			s.usage = usage
			u := usage
			s.emit(provider.Event{Type: canonical.EventUsage, Usage: &u})
		}
	}

	for _, cand := range chunk.Candidates {
		if cand.FinishReason != "" {
			s.finishReason = cand.FinishReason
		}
		if cand.Content == nil {
			continue
		}
		for _, p := range cand.Content.Parts {
			switch {
			case p.FunctionCall != nil:
				s.hasToolCall = true
				tc := canonicalToolCall(s.toolIndex, p.FunctionCall)
				s.emit(provider.Event{
					Type:  canonical.EventToolCallDelta,
					Index: s.toolIndex,
					ToolCall: &canonical.ToolCallDeltaBody{
						ID:             tc.ID,
						Name:           tc.Function.Name,
						ArgumentsDelta: tc.Function.Arguments,
					},
				})
				s.toolIndex++

			case p.Text != "":
				s.deliveredContent = true
				s.emit(provider.Event{
					Type:  canonical.EventDelta,
					Index: cand.Index,
					Delta: &canonical.DeltaContent{Type: "text", Text: p.Text},
				})
			}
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
		FinishReason: TranslateFinishReason(s.finishReason, s.hasToolCall),
		Usage:        &u,
		// Provider-reported, never estimated: marking it estimated would claim a
		// local count that was never made (06 §4.1).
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

// Close implements provider.Stream. It cancels the request context and releases
// the connection, which stops the generation and therefore stops token billing
// (10 §5). Both halves matter: closing the body alone would leave a request
// whose context is still live, and cancelling alone would leak the connection.
func (s *stream) Close() error {
	s.cancel()
	return s.body.Close()
}
