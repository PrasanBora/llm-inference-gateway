package conformance

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// Stream well-formedness (10-streaming §2.2, §2.4).
//
// A well-formed canonical stream is: one `open`, then any interleaving of
// `delta` / `tool_call.delta` / `usage`, then EXACTLY ONE terminal event —
// `done` or `error`, never both, never neither.
//
// # Why this validator projects the events instead of just counting them
//
// provider.Event carries no `seq`; sequence numbers are assigned downstream by
// the SSE writer as events are framed (internal/ingress/sse.go). Asserting
// monotonicity of a counter this file increments itself would be a tautology.
//
// So the transcript PROJECTS the adapter's event sequence into the canonical
// typed events of 10 §2.3 — the same projection ingress performs — and asserts
// the result is a well-formed canonical stream. That makes the seq assertion
// meaningful: the terminal event must carry the HIGHEST sequence number, which is
// false exactly when an adapter emits something after its terminal event. It also
// catches the payload errors a count cannot see, like a `delta` event whose Delta
// pointer is nil.

// StreamTranscript is a drained, validated adapter stream.
type StreamTranscript struct {
	// Events is every event the adapter emitted, in order.
	Events []provider.Event

	// Canonical is the projection into 10 §2.3 typed events, in order.
	Canonical []any

	// Text is the concatenation of every content delta — the full message the
	// caller would have assembled.
	Text string

	// ToolCalls is keyed by the tool-call index the adapter reported.
	ToolCalls map[int]*ToolCallTranscript

	// Terminal is the stream's single terminal event.
	Terminal provider.Event

	// FinishReason and Usage come from a clean terminal event.
	FinishReason canonical.FinishReason
	Usage        canonical.Usage

	// Err is the terminal error, when the stream ended in one.
	Err *canonical.Error

	// DeliveredContent reports whether any content delta preceded the terminal
	// event — the flag that decides whether a whole-request retry is safe
	// (10 §2.3, §7).
	DeliveredContent bool

	// MaxSeq is the highest sequence number assigned during projection.
	MaxSeq int64
}

// ToolCallTranscript is one reassembled streamed tool call.
type ToolCallTranscript struct {
	ID        string
	Name      string
	Arguments string
	Fragments int
}

// Drain consumes an adapter stream and asserts the canonical stream contract.
//
// It always closes the stream, including on failure: a leaked stream is a leaked
// upstream generation, which is the wasted-token bug this suite exists to keep
// out (10 §5).
func Drain(t *testing.T, s provider.Stream) *StreamTranscript {
	t.Helper()
	defer func() { _ = s.Close() }()

	tr := &StreamTranscript{ToolCalls: map[int]*ToolCallTranscript{}}
	var (
		text      strings.Builder
		opens     int
		terminals int
		seq       int64
		lastSeq   int64
	)

	for s.Next() {
		ev := s.Event()
		tr.Events = append(tr.Events, ev)

		if terminals > 0 {
			t.Fatalf("event %q was emitted AFTER the terminal event; the contract permits "+
				"exactly one terminal and nothing after it (10 §2.2)", ev.Type)
		}

		switch ev.Type {
		case canonical.EventOpen:
			opens++
			if len(tr.Events) != 1 {
				t.Fatalf("open was event %d, not the first; it must precede all content "+
					"(10 §2.2)", len(tr.Events))
			}
			// open carries no seq in the canonical schema (10 §2.3): it is the
			// stream preamble, not a sequenced item.
			tr.Canonical = append(tr.Canonical, canonical.OpenEvent{Object: "stream.open"})

		case canonical.EventDelta:
			if ev.Delta == nil {
				t.Fatal("a delta event carried no delta payload")
			}
			tr.DeliveredContent = true
			text.WriteString(ev.Delta.Text)
			seq++
			tr.Canonical = append(tr.Canonical, canonical.DeltaEvent{
				Object: "stream.delta", Index: ev.Index, Delta: *ev.Delta, Seq: seq,
			})

		case canonical.EventToolCallDelta:
			if ev.ToolCall == nil {
				t.Fatal("a tool_call.delta event carried no tool_call payload")
			}
			tr.recordToolCall(t, ev)
			seq++
			tr.Canonical = append(tr.Canonical, canonical.ToolCallDeltaEvent{
				Object: "stream.tool_call.delta", Index: ev.Index,
				ToolCall: *ev.ToolCall, Seq: seq,
			})

		case canonical.EventUsage:
			if ev.Usage == nil {
				t.Fatal("a usage event carried no usage payload")
			}
			seq++
			tr.Canonical = append(tr.Canonical, canonical.UsageEvent{
				Object: "stream.usage", Usage: *ev.Usage,
				Estimated: ev.UsageEstimated, Seq: seq,
			})

		case canonical.EventDone:
			terminals++
			tr.Terminal = ev
			tr.FinishReason = ev.FinishReason
			if ev.Usage != nil {
				tr.Usage = *ev.Usage
			}
			seq++
			lastSeq = seq
			tr.Canonical = append(tr.Canonical, canonical.DoneEvent{
				Object: "stream.done", FinishReason: ev.FinishReason,
				Usage: tr.Usage, Seq: seq,
			})

		case canonical.EventError:
			terminals++
			tr.Terminal = ev
			tr.Err = ev.Err
			seq++
			lastSeq = seq
			tr.Canonical = append(tr.Canonical, canonical.ErrorEvent{
				Object: "stream.error", Seq: seq,
			})

		default:
			t.Fatalf("event type %q is not one of the six canonical types (10 §2.2)", ev.Type)
		}
	}

	tr.Text = text.String()
	tr.MaxSeq = seq

	if opens != 1 {
		t.Fatalf("open events = %d, want exactly 1 (10 §2.2)", opens)
	}
	if terminals != 1 {
		t.Fatalf("terminal events = %d, want exactly 1 — a stream must end in done OR "+
			"error, never both and never neither (10 §2.2)", terminals)
	}
	if lastSeq != seq {
		t.Fatalf("the terminal event carries seq %d but the stream reached %d, so events "+
			"were emitted after it", lastSeq, seq)
	}

	// Err() must agree with the terminal event. A stream that reports a clean
	// done while holding an error, or the reverse, gives the pump two
	// contradictory answers about whether the answer is trustworthy.
	switch {
	case tr.Err != nil && s.Err() == nil:
		t.Fatal("the stream emitted a terminal error event but Err() is nil")
	case tr.Err == nil && s.Err() != nil:
		t.Fatalf("the stream terminated cleanly but Err() returned %v", s.Err())
	}

	// Every projected event must marshal: these are the exact structs the SSE
	// writer serializes, and a payload that cannot be encoded is a stream that
	// dies at the last hop.
	for i, ce := range tr.Canonical {
		if _, err := json.Marshal(ce); err != nil {
			t.Fatalf("canonical event %d does not serialize: %v", i, err)
		}
	}

	return tr
}

// recordToolCall reassembles a streamed tool call from its fragments.
func (tr *StreamTranscript) recordToolCall(t *testing.T, ev provider.Event) {
	t.Helper()

	tc, ok := tr.ToolCalls[ev.Index]
	if !ok {
		tc = &ToolCallTranscript{}
		tr.ToolCalls[ev.Index] = tc
		// The id and name arrive once, on the FIRST fragment for this call
		// (05 §7.2). A consumer routes later fragments by index, so a first
		// fragment with neither leaves it nothing to route to.
		if ev.ToolCall.ID == "" && ev.ToolCall.Name == "" {
			t.Fatalf("the first tool_call.delta for index %d carried neither an id nor a "+
				"name, so a consumer cannot tell which call the fragments belong to "+
				"(05 §7.2)", ev.Index)
		}
	}

	if ev.ToolCall.ID != "" {
		if tc.ID != "" && tc.ID != ev.ToolCall.ID {
			t.Fatalf("tool call %d changed id from %q to %q mid-stream", ev.Index, tc.ID, ev.ToolCall.ID)
		}
		tc.ID = ev.ToolCall.ID
	}
	if ev.ToolCall.Name != "" {
		if tc.Name != "" && tc.Name != ev.ToolCall.Name {
			t.Fatalf("tool call %d changed name from %q to %q mid-stream", ev.Index, tc.Name, ev.ToolCall.Name)
		}
		tc.Name = ev.ToolCall.Name
	}
	if ev.ToolCall.ArgumentsDelta != "" {
		tc.Arguments += ev.ToolCall.ArgumentsDelta
		tc.Fragments++
	}
}

// AssertToolArgumentsAreValidJSON checks the contract that matters most about
// streamed tool calls: however the provider fragmented them, the fragments
// concatenate to valid JSON by the terminal event (05 §7.2).
//
// The number of fragments is deliberately NOT asserted. One provider splits
// arguments mid-key across several frames; another delivers the whole object in
// one. Both satisfy the contract, and requiring fragmentation would force an
// adapter to invent artificial splits to look like a competitor.
func (tr *StreamTranscript) AssertToolArgumentsAreValidJSON(t *testing.T) {
	t.Helper()
	if len(tr.ToolCalls) == 0 {
		t.Fatal("no tool calls were streamed")
	}
	for index, tc := range tr.ToolCalls {
		if tc.Arguments == "" {
			t.Errorf("tool call %d streamed no arguments", index)
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(tc.Arguments), &parsed); err != nil {
			t.Errorf("tool call %d arguments do not concatenate to valid JSON: %q: %v",
				index, tc.Arguments, err)
		}
	}
}
