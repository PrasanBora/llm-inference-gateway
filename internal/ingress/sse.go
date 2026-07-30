package ingress

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/gateway"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// sseWriter frames canonical events onto an SSE response (10-streaming §2.1).
//
// Every data line is a complete, self-contained JSON object — never a fragment
// the client must concatenate across messages. The stream is a sequence of
// typed events, not a chunked JSON document.
type sseWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	id      string
	seq     int64

	// terminated enforces the contract's exactly-one-terminal-event rule
	// (10 §2.2). A second terminal write is a bug, and silently allowing it
	// would produce a stream the client cannot reason about.
	terminated bool
}

func newSSEWriter(w http.ResponseWriter, streamID string) (*sseWriter, error) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		return nil, fmt.Errorf("response writer does not support flushing")
	}

	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	// Defeat proxy buffering, which would otherwise hold tokens and destroy the
	// time-to-first-token property streaming exists for.
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	return &sseWriter{w: w, flusher: flusher, id: streamID}, nil
}

// send writes one framed event and flushes it.
func (s *sseWriter) send(eventType canonical.EventType, payload any) error {
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal %s event: %w", eventType, err)
	}
	if _, err := fmt.Fprintf(s.w, "event: %s\ndata: %s\n\n", eventType, body); err != nil {
		return err
	}
	s.flusher.Flush()
	return nil
}

// nextSeq returns the next monotonic sequence number. It lets a client detect a
// gap if the transport tears (10 §2.4).
func (s *sseWriter) nextSeq() int64 {
	s.seq++
	return s.seq
}

// sentinel writes the `data: [DONE]` terminator after the terminal event, so
// clients that key off the sentinel and clients that key off done/error both
// terminate cleanly (05 §7.1).
func (s *sseWriter) sentinel() {
	_, _ = fmt.Fprint(s.w, "data: [DONE]\n\n")
	s.flusher.Flush()
}

// streamResult reports how a stream ended, for metering and telemetry.
type streamResult struct {
	FinishReason     string
	Usage            canonical.Usage
	DeliveredContent bool
	Err              *canonical.Error
}

// pumpStream drives the upstream stream to the client (04 §2.8, 10 §3).
//
// # Cancellation (10 §5) — the correctness requirement
//
// ctx is derived from the inbound request, so a client disconnect cancels it.
// The deferred Close tears down the upstream connection, which stops the
// provider generating and therefore stops the caller paying for tokens nobody
// will read. This is the mechanism that closes the wasted-token leak
// (Scenario D) — and it is why Close is deferred unconditionally rather than
// only on the happy path.
//
// # Backpressure (10 §4)
//
// There is no unbounded buffer here by construction. Writes go straight to the
// connection, so a slow consumer blocks the pump, which stops draining the
// upstream, which applies backpressure to the provider. A ring buffer between
// them would convert a slow client into unbounded gateway memory growth.
func pumpStream(
	ctx context.Context,
	sw *sseWriter,
	stream provider.Stream,
	c *gateway.Ctx,
	timeouts config.StreamTimeouts,
	servedBy *canonical.ServedBy,
) streamResult {
	// Close unconditionally: on success, on error, on panic, and — the case
	// that matters — on client disconnect.
	defer func() { _ = stream.Close() }()

	result := streamResult{}

	// The open event carries the concrete model routing selected (10 §2.3).
	openPayload := canonical.OpenEvent{
		ID:      sw.id,
		Object:  "stream.open",
		Created: time.Now().Unix(),
	}
	if servedBy != nil {
		openPayload.Model = servedBy.Model
		openPayload.Provider = servedBy.Provider
	}
	if err := sw.send(canonical.EventOpen, openPayload); err != nil {
		// The client is already gone. Nothing to report to them; the deferred
		// Close still stops upstream billing.
		result.Err = canonical.Newf(canonical.CodeInternal, "client disconnected")
		return result
	}

	// Stream timeouts (10 §9). Three distinct deadlines detecting three
	// distinct failures: a provider that never starts, one that stalls
	// mid-generation, and a generation that runs unboundedly long.
	var (
		firstTokenSeen bool
		lastEvent      = time.Now()
	)
	totalDeadline := time.Now().Add(timeouts.TotalDuration)

	// events runs the blocking upstream read on its own goroutine so the pump
	// can select on it against the idle timers and ctx. It is closed by the
	// producer and always drained by the consumer path below, so it cannot
	// leak: Close() on the deferred path unblocks a producer parked in Next().
	type upstreamEvent struct {
		ev provider.Event
		ok bool
	}
	events := make(chan upstreamEvent)
	go func() {
		defer close(events)
		for stream.Next() {
			select {
			case events <- upstreamEvent{ev: stream.Event(), ok: true}:
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		idle := timeouts.InterTokenIdle
		if !firstTokenSeen {
			idle = timeouts.TimeToFirstToken
		}
		idleTimer := time.NewTimer(time.Until(lastEvent.Add(idle)))

		select {
		case <-ctx.Done():
			idleTimer.Stop()
			// The client went away, or the request deadline expired. Emitting
			// further events is pointless — nobody is listening — but the
			// accounting must still settle, because cancellation does not make
			// already-generated tokens free (05 §7.4, 15-cost-tracking §3).
			result.FinishReason = canonical.FinishCancelled
			c.RecordDegradation("egress", "stream_cancelled", ctx.Err().Error())
			return result

		case <-idleTimer.C:
			reason := "inter-token idle timeout"
			if !firstTokenSeen {
				reason = "time-to-first-token timeout"
			}
			ce := canonical.Newf(canonical.CodeTimeout, "%s", reason)
			result.Err = ce
			sw.writeTerminalError(ce, result)
			return result

		case msg, open := <-events:
			idleTimer.Stop()
			if !open {
				// Producer finished. Surface whatever terminal state the
				// adapter recorded.
				if err := stream.Err(); err != nil {
					ce := canonical.AsError(err)
					result.Err = ce
					sw.writeTerminalError(ce, result)
				}
				return result
			}
			lastEvent = time.Now()

			if time.Now().After(totalDeadline) {
				ce := canonical.Newf(canonical.CodeTimeout, "stream exceeded its total duration budget")
				result.Err = ce
				sw.writeTerminalError(ce, result)
				return result
			}

			if done := sw.forward(msg.ev, &result, &firstTokenSeen, c); done {
				return result
			}
		}
	}
}

// forward writes one canonical event and reports whether it was terminal.
func (s *sseWriter) forward(
	ev provider.Event,
	result *streamResult,
	firstTokenSeen *bool,
	c *gateway.Ctx,
) bool {
	var err error

	switch ev.Type {
	case canonical.EventOpen:
		// The adapter also reports open; the pump already emitted the
		// authoritative one carrying routing's choice. Suppress the duplicate —
		// the contract says exactly one open (10 §2.2).
		return false

	case canonical.EventDelta:
		*firstTokenSeen = true
		result.DeliveredContent = true
		err = s.send(canonical.EventDelta, canonical.DeltaEvent{
			ID: s.id, Object: "stream.delta", Index: ev.Index,
			Delta: *ev.Delta, Seq: s.nextSeq(),
		})

	case canonical.EventToolCallDelta:
		*firstTokenSeen = true
		err = s.send(canonical.EventToolCallDelta, canonical.ToolCallDeltaEvent{
			ID: s.id, Object: "stream.tool_call.delta", Index: ev.Index,
			ToolCall: *ev.ToolCall, Seq: s.nextSeq(),
		})

	case canonical.EventUsage:
		result.Usage = *ev.Usage
		err = s.send(canonical.EventUsage, canonical.UsageEvent{
			ID: s.id, Object: "stream.usage", Usage: *ev.Usage,
			Estimated: ev.UsageEstimated, Seq: s.nextSeq(),
		})

	case canonical.EventDone:
		if ev.Usage != nil {
			result.Usage = *ev.Usage
		}
		result.FinishReason = string(ev.FinishReason)
		s.writeTerminalDone(ev, result, c)
		return true

	case canonical.EventError:
		result.Err = ev.Err
		s.writeTerminalError(ev.Err, *result)
		return true
	}

	if err != nil {
		// Write failure means the client is gone. Stop pumping; the caller's
		// deferred Close stops upstream billing.
		result.Err = canonical.Newf(canonical.CodeInternal, "client disconnected")
		return true
	}
	return false
}

func (s *sseWriter) writeTerminalDone(ev provider.Event, result *streamResult, c *gateway.Ctx) {
	if s.terminated {
		return
	}
	s.terminated = true

	meta := c.GatewayMeta(time.Now())
	payload := canonical.DoneEvent{
		ID:           s.id,
		Object:       "stream.done",
		FinishReason: ev.FinishReason,
		Usage:        result.Usage,
		Gateway:      &meta,
		Seq:          s.nextSeq(),
	}
	_ = s.send(canonical.EventDone, payload)
	s.sentinel()
}

func (s *sseWriter) writeTerminalError(ce *canonical.Error, result streamResult) {
	if s.terminated {
		return
	}
	s.terminated = true

	if ce == nil {
		ce = canonical.Newf(canonical.CodeInternal, "stream failed")
	}

	// Retryability collapses to false once content has been delivered (10 §7):
	// a transparent retry would duplicate or splice two different generations
	// into one incoherent answer, and correctness outranks smoothness.
	retryable := ce.Retryable && !result.DeliveredContent

	payload := canonical.ErrorEvent{
		ID:     s.id,
		Object: "stream.error",
		Error: canonical.StreamErrorBody{
			Type:             ce.Code,
			Message:          ce.Message,
			Retryable:        retryable,
			DeliveredContent: result.DeliveredContent,
			Usage:            result.Usage,
		},
		Seq: s.nextSeq(),
	}
	_ = s.send(canonical.EventError, payload)
	s.sentinel()
}

// logStreamOutcome emits the terminal telemetry for a stream.
func logStreamOutcome(ctx context.Context, c *gateway.Ctx, res streamResult) {
	log := obs.Logger(ctx).With(
		"request_id", c.RequestID,
		"stream", true,
		"prompt_tokens", res.Usage.PromptTokens,
		"completion_tokens", res.Usage.CompletionTokens,
		"delivered_content", res.DeliveredContent,
		"duration_ms", time.Since(c.ReceivedAt).Milliseconds(),
	)
	switch {
	case res.Err != nil:
		log.Warn("stream terminated with error",
			"error_code", string(res.Err.Code),
			"finish_reason", res.FinishReason)
	case res.FinishReason == canonical.FinishCancelled:
		// Not an error: the caller went away. Recorded distinctly so cancelled
		// spend is attributable and does not look like a completed request.
		log.Info("stream cancelled by client")
	default:
		log.Info("stream completed", "finish_reason", res.FinishReason)
	}
}
