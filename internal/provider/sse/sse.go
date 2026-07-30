// Package sse decodes Server-Sent Event frames from a provider response body.
//
// SSE is an IETF transport, not a vendor format. Two of this gateway's adapters
// stream over it and the frame-level decoding is byte-identical in both cases,
// so sharing the decoder keeps each adapter's stream file about SEMANTICS —
// which frame means which canonical event (10-streaming §2.2) — rather than
// about byte framing. Nothing vendor-specific lives here, so this package does
// not weaken the 06-provider-abstraction §4.2 boundary.
package sse

import (
	"bufio"
	"io"
	"strings"
)

// maxFrameBytes bounds a single frame. One frame is one event, not a whole
// response, so a frame this large means the peer is not speaking SSE and the
// stream should fail rather than grow gateway memory without limit.
const maxFrameBytes = 1 << 20

// Frame is one decoded SSE message.
type Frame struct {
	// Event is the frame's event name. It is empty for producers that send
	// unnamed frames — a real difference between providers: one names every
	// event, another sends a bare `data:` line per chunk.
	Event string

	// Data is the frame's data lines joined with "\n", per the SSE spec.
	Data string
}

// Decoder reads frames from a stream.
type Decoder struct {
	sc    *bufio.Scanner
	frame Frame
	err   error
}

// NewDecoder returns a decoder over an SSE byte stream.
func NewDecoder(r io.Reader) *Decoder {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), maxFrameBytes)
	return &Decoder{sc: sc}
}

// Next advances to the next complete frame, returning false at end of stream or
// on a read error. Check Err to distinguish the two.
func (d *Decoder) Next() bool {
	var (
		event    string
		data     []string
		sawField bool
	)

	for d.sc.Scan() {
		line := strings.TrimSuffix(d.sc.Text(), "\r")

		if line == "" {
			if !sawField {
				// Blank lines before any field are padding, not an empty event.
				continue
			}
			d.frame = Frame{Event: event, Data: strings.Join(data, "\n")}
			return true
		}
		if strings.HasPrefix(line, ":") {
			// A comment line. Providers use these as keep-alives, and treating
			// one as an event would inject a bogus canonical event.
			continue
		}

		name, value, ok := strings.Cut(line, ":")
		if !ok {
			name, value = line, ""
		}
		value = strings.TrimPrefix(value, " ")

		switch name {
		case "event":
			event, sawField = value, true
		case "data":
			data, sawField = append(data, value), true
		default:
			// id and retry are SSE reconnection machinery. The canonical stream
			// deliberately does not resume (10 §2.4), so they are ignored.
		}
	}

	if err := d.sc.Err(); err != nil {
		d.err = err
		return false
	}

	// A field was read but no blank line followed: the connection died
	// mid-frame. The partial frame is dropped rather than surfaced, because
	// handing an adapter half a JSON payload would produce a parse error where
	// the truthful classification is "the upstream stream ended before
	// completion" (10 §2.5). The adapter sees a clean end of frames with no
	// terminal event and classifies the truncation itself.
	return false
}

// Frame returns the frame Next just advanced to.
func (d *Decoder) Frame() Frame { return d.frame }

// Err returns the read error, if any. A nil Err after Next returns false means
// the stream ended without a transport failure.
func (d *Decoder) Err() error { return d.err }
