package anthropic

import (
	"context"
	"errors"

	sdk "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/packages/ssestream"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// stream implements provider.Stream over Anthropic's SSE event sequence
// (06 §4.1 translate_stream).
//
// The translation is genuinely incremental: each upstream event produces zero
// or one canonical events as it arrives. Buffering the whole stream to fake
// incrementality is explicitly forbidden (06 §4.1) — it would destroy the
// time-to-first-token property that streaming exists to provide.
//
// Upstream shape → canonical shape:
//
//	message_start                    -> open      (carries the concrete model)
//	content_block_start (text)       -> (tracked; no event)
//	content_block_start (tool_use)   -> tool_call.delta with id + name
//	content_block_delta (text)       -> delta
//	content_block_delta (input_json) -> tool_call.delta with arguments fragment
//	content_block_stop               -> (tracked; no event)
//	message_delta                    -> usage     (and stop_reason is retained)
//	message_stop                     -> done      (authoritative final usage)
//	transport/API failure            -> error     (terminal)
type stream struct {
	ctx context.Context
	raw *ssestream.Stream[sdk.MessageStreamEventUnion]

	// pending holds canonical events produced from the current upstream event.
	// A single upstream event never produces more than one canonical event
	// today, but the queue keeps the mapping honest if that changes.
	pending []provider.Event
	current provider.Event

	seq int64

	// blockKind tracks what each content-block index is, so a delta can be
	// routed to `delta` or `tool_call.delta`. Anthropic identifies the block
	// type once, at content_block_start.
	blockKind map[int64]string

	// Accumulated accounting. inputTokens arrives at message_start;
	// outputTokens is refreshed on each message_delta.
	inputTokens  int
	outputTokens int
	cachedTokens int

	stopReason sdk.StopReason
	model      string

	// deliveredContent records whether any delta reached the consumer. It is
	// the load-bearing flag on a terminal error (10 §2.3): it tells the caller
	// whether a partial answer is already on screen, and therefore whether a
	// whole-request retry is safe.
	deliveredContent bool

	done bool
	err  error
}

func newStream(ctx context.Context, raw *ssestream.Stream[sdk.MessageStreamEventUnion]) *stream {
	return &stream{
		ctx:       ctx,
		raw:       raw,
		blockKind: make(map[int64]string),
	}
}

// Next implements provider.Stream.
func (s *stream) Next() bool {
	if len(s.pending) > 0 {
		s.current, s.pending = s.pending[0], s.pending[1:]
		return true
	}
	if s.done {
		return false
	}

	for s.raw.Next() {
		// Honor cancellation between events as well as inside the transport,
		// so a client disconnect stops the pump promptly rather than after the
		// next token happens to arrive (10 §5).
		if err := s.ctx.Err(); err != nil {
			s.finishWithError(ClassifyError(s.ctx, err))
			return s.popPending()
		}

		s.translate(s.raw.Current())
		if len(s.pending) > 0 {
			return s.popPending()
		}
	}

	// The upstream loop ended. Distinguish a transport failure from a clean
	// end-of-stream.
	if err := s.raw.Err(); err != nil {
		s.finishWithError(ClassifyError(s.ctx, err))
		return s.popPending()
	}

	if !s.done {
		// The connection ended without a message_stop. That is an upstream
		// disconnect mid-generation, not a clean finish, and must be reported
		// as such — claiming `done` here would tell the caller a truncated
		// answer was complete.
		s.finishWithError(canonical.Newf(canonical.CodeProviderUnavailable,
			"provider stream terminated before completion"))
		return s.popPending()
	}
	return false
}

func (s *stream) popPending() bool {
	if len(s.pending) == 0 {
		return false
	}
	s.current, s.pending = s.pending[0], s.pending[1:]
	return true
}

// translate maps one upstream event onto zero or one canonical events.
func (s *stream) translate(ev sdk.MessageStreamEventUnion) {
	switch v := ev.AsAny().(type) {
	case sdk.MessageStartEvent:
		s.model = string(v.Message.Model)
		s.inputTokens = int(v.Message.Usage.InputTokens)
		s.cachedTokens = int(v.Message.Usage.CacheReadInputTokens)
		s.emit(provider.Event{Type: canonical.EventOpen})

		// Emit the prompt-token count as soon as the provider reports it,
		// rather than waiting for the first message_delta.
		//
		// This is what makes cancellation accounting honest. A stream cancelled
		// before any message_delta has still consumed its full input, and
		// cancellation does not make already-generated tokens free (05 §7.4,
		// 15-cost-tracking §3). Without this the metering path settles a
		// cancelled stream at zero and the spend silently disappears.
		if s.inputTokens > 0 {
			usage := s.usage()
			s.emit(provider.Event{Type: canonical.EventUsage, Usage: &usage})
		}

	case sdk.ContentBlockStartEvent:
		kind := v.ContentBlock.Type
		s.blockKind[v.Index] = kind
		if kind == "tool_use" {
			// The id and name arrive once, on the first fragment for this call
			// (05 §7.2). Emitting them immediately lets a consumer route the
			// arguments fragments that follow.
			s.emit(provider.Event{
				Type:  canonical.EventToolCallDelta,
				Index: int(v.Index),
				ToolCall: &canonical.ToolCallDeltaBody{
					ID:   v.ContentBlock.ID,
					Name: v.ContentBlock.Name,
				},
			})
		}

	case sdk.ContentBlockDeltaEvent:
		switch d := v.Delta.AsAny().(type) {
		case sdk.TextDelta:
			if d.Text == "" {
				return
			}
			s.deliveredContent = true
			s.emit(provider.Event{
				Type:  canonical.EventDelta,
				Index: int(v.Index),
				Delta: &canonical.DeltaContent{Type: "text", Text: d.Text},
			})
		case sdk.InputJSONDelta:
			if d.PartialJSON == "" {
				return
			}
			s.emit(provider.Event{
				Type:  canonical.EventToolCallDelta,
				Index: int(v.Index),
				ToolCall: &canonical.ToolCallDeltaBody{
					ArgumentsDelta: d.PartialJSON,
				},
			})
		default:
			// Thinking and signature deltas are model-internal and are not part
			// of the canonical contract.
		}

	case sdk.MessageDeltaEvent:
		if v.Delta.StopReason != "" {
			s.stopReason = v.Delta.StopReason
		}
		s.outputTokens = int(v.Usage.OutputTokens)
		if v.Usage.InputTokens > 0 {
			s.inputTokens = int(v.Usage.InputTokens)
		}
		usage := s.usage()
		// Intermediate usage is advisory (10 §2.4); the authoritative totals
		// ride on `done`. It is emitted anyway so a caller can enforce a live
		// budget ceiling mid-stream rather than discovering an overrun after
		// paying for it (05 §7.3).
		s.emit(provider.Event{Type: canonical.EventUsage, Usage: &usage})

	case sdk.MessageStopEvent:
		usage := s.usage()
		s.done = true
		s.emit(provider.Event{
			Type:         canonical.EventDone,
			FinishReason: TranslateFinishReason(s.stopReason),
			Usage:        &usage,
		})
	}
}

func (s *stream) usage() canonical.Usage {
	return canonical.Usage{
		PromptTokens:     s.inputTokens,
		CompletionTokens: s.outputTokens,
		TotalTokens:      s.inputTokens + s.outputTokens,
		CachedTokens:     s.cachedTokens,
	}
}

// finishWithError queues the terminal error event. Exactly one terminal event
// closes a stream (10 §2.2), so this is a no-op once done is set.
func (s *stream) finishWithError(ce *canonical.Error) {
	if s.done {
		return
	}
	s.done = true
	s.err = ce
	s.emit(provider.Event{
		Type: canonical.EventError,
		Err:  ce,
	})
}

func (s *stream) emit(e provider.Event) {
	s.seq++
	s.pending = append(s.pending, e)
}

// Event implements provider.Stream.
func (s *stream) Event() provider.Event { return s.current }

// Err implements provider.Stream.
func (s *stream) Err() error { return s.err }

// DeliveredContent reports whether any delta reached the consumer.
func (s *stream) DeliveredContent() bool { return s.deliveredContent }

// Model reports the concrete model the provider used, known after message_start.
func (s *stream) Model() string { return s.model }

// Close implements provider.Stream. It releases the upstream connection, which
// cancels the generation and stops token billing (10 §5).
func (s *stream) Close() error { return s.raw.Close() }

// asAPIError extracts the SDK's API error from a chain.
func asAPIError(err error, target **sdk.Error) bool {
	return errors.As(err, target)
}
