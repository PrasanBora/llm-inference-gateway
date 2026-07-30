package sse

import (
	"strings"
	"testing"
)

func decode(t *testing.T, input string) ([]Frame, error) {
	t.Helper()
	d := NewDecoder(strings.NewReader(input))
	var frames []Frame
	for d.Next() {
		frames = append(frames, d.Frame())
	}
	return frames, d.Err()
}

// Both framing styles the adapters meet: one provider names every event, another
// sends bare data lines. A decoder that required a name would drop every frame of
// the second provider's stream.
func TestDecoderHandlesNamedAndUnnamedFrames(t *testing.T) {
	frames, err := decode(t, "event: message_start\ndata: {\"a\":1}\n\ndata: {\"b\":2}\n\n")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(frames) != 2 {
		t.Fatalf("frames = %d, want 2", len(frames))
	}
	if frames[0].Event != "message_start" || frames[0].Data != `{"a":1}` {
		t.Errorf("named frame = %+v", frames[0])
	}
	if frames[1].Event != "" || frames[1].Data != `{"b":2}` {
		t.Errorf("unnamed frame = %+v", frames[1])
	}
}

func TestDecoderJoinsMultipleDataLines(t *testing.T) {
	frames, err := decode(t, "data: line one\ndata: line two\n\n")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want 1", len(frames))
	}
	if frames[0].Data != "line one\nline two" {
		t.Errorf("data = %q, want the lines joined per the SSE spec", frames[0].Data)
	}
}

// Comment lines are keep-alives. Treating one as an event would inject a bogus
// canonical event into the stream.
func TestDecoderSkipsCommentsAndPadding(t *testing.T) {
	frames, err := decode(t, "\n: keep-alive\n\ndata: x\n\n\n\n: another\n")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(frames) != 1 || frames[0].Data != "x" {
		t.Errorf("frames = %+v, want exactly the one real frame", frames)
	}
}

func TestDecoderToleratesCarriageReturns(t *testing.T) {
	frames, err := decode(t, "event: done\r\ndata: {}\r\n\r\n")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(frames) != 1 || frames[0].Event != "done" || frames[0].Data != "{}" {
		t.Errorf("frames = %+v", frames)
	}
}

// A connection that dies mid-frame must not surface half a JSON payload: the
// adapter would report a decode failure where the truthful classification is "the
// upstream stream ended before completion" (10 §2.5).
func TestDecoderDropsAnUnterminatedTrailingFrame(t *testing.T) {
	frames, err := decode(t, "data: {\"complete\":true}\n\ndata: {\"partia")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(frames) != 1 {
		t.Fatalf("frames = %d, want only the complete one: %+v", len(frames), frames)
	}
	if frames[0].Data != `{"complete":true}` {
		t.Errorf("frame = %+v", frames[0])
	}
}

// Reconnection machinery is ignored on purpose: the canonical stream deliberately
// does not resume (10 §2.4), so an id field must not become a frame of its own.
func TestDecoderIgnoresReconnectionFields(t *testing.T) {
	frames, err := decode(t, "id: 7\nretry: 1000\ndata: x\n\n")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(frames) != 1 || frames[0].Data != "x" {
		t.Errorf("frames = %+v", frames)
	}
}

func TestDecoderHandlesAFieldWithNoColon(t *testing.T) {
	// The spec allows a bare field name with an empty value. It carries nothing,
	// but it must not crash or swallow the frame that follows.
	frames, err := decode(t, "data\ndata: real\n\n")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(frames) != 1 || frames[0].Data != "\nreal" {
		t.Errorf("frames = %+v", frames)
	}
}

func TestDecoderReportsAnOversizedFrame(t *testing.T) {
	huge := strings.Repeat("x", maxFrameBytes+1)
	_, err := decode(t, "data: "+huge+"\n\n")
	if err == nil {
		t.Error("an oversized frame was accepted; a peer that is not speaking SSE must fail " +
			"the stream rather than grow gateway memory without limit")
	}
}
