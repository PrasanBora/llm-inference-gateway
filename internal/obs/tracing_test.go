package obs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// recordingProvider installs a real SDK tracer provider that keeps spans in
// memory, and restores OTel's no-op default afterwards.
//
// The global provider is process state, so every test that touches it must put it
// back — otherwise the no-op assertions below would pass or fail depending on
// test order.
func recordingProvider(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSpanProcessor(rec),
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
	)
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(noop.NewTracerProvider())
	})
	return rec
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, nil))
}

// The join between the three pillars is the whole point of 13 §5.4: a caller who
// cites request_id must land directly on the trace. If the id is on the log line
// but not the span, that chain breaks at the hop that matters.
func TestStartSpanAttachesRequestIDAsSpanAttribute(t *testing.T) {
	rec := recordingProvider(t)

	ctx := WithRequestID(context.Background(), "req_7c1a")
	_, span := StartSpan(ctx, "normalize")
	span.End()

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(spans))
	}

	var got string
	for _, a := range spans[0].Attributes() {
		if string(a.Key) == DimRequestID {
			got = a.Value.AsString()
		}
	}
	if got != "req_7c1a" {
		t.Errorf("span attribute %s = %q, want req_7c1a", DimRequestID, got)
	}
}

func TestStartRequestSpanAttachesRequestIDAndServerKind(t *testing.T) {
	rec := recordingProvider(t)

	ctx := WithRequestID(context.Background(), "req_root")
	_, span := StartRequestSpan(ctx, http.Header{})
	span.End()

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(spans))
	}
	if spans[0].Name() != SpanNameRequest {
		t.Errorf("root span name = %q, want %q", spans[0].Name(), SpanNameRequest)
	}
	if spans[0].SpanKind() != trace.SpanKindServer {
		t.Errorf("root span kind = %v, want server", spans[0].SpanKind())
	}

	var found bool
	for _, a := range spans[0].Attributes() {
		if string(a.Key) == DimRequestID && a.Value.AsString() == "req_root" {
			found = true
		}
	}
	if !found {
		t.Errorf("root span is missing %s: %v", DimRequestID, spans[0].Attributes())
	}
}

// 13 §5.2: an inbound W3C traceparent must be honored, so a request traced in the
// calling application stitches to its gateway trace rather than starting a second,
// unlinked one.
func TestStartRequestSpanContinuesInboundW3CTraceContext(t *testing.T) {
	rec := recordingProvider(t)

	// Installing the composite propagator is part of Start(); this test exercises
	// extraction on its own, so it installs the propagator directly.
	otel.SetTextMapPropagator(defaultPropagator())

	const (
		inboundTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
		inboundSpan  = "00f067aa0ba902b7"
	)
	h := http.Header{}
	h.Set("traceparent", "00-"+inboundTrace+"-"+inboundSpan+"-01")

	_, span := StartRequestSpan(WithRequestID(context.Background(), "req_x"), h)
	span.End()

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(spans))
	}
	if got := spans[0].SpanContext().TraceID().String(); got != inboundTrace {
		t.Errorf("trace id = %q, want the inbound %q", got, inboundTrace)
	}
	if got := spans[0].Parent().SpanID().String(); got != inboundSpan {
		t.Errorf("parent span id = %q, want the inbound %q", got, inboundSpan)
	}
}

func TestTraceIDsAndLogTraceContextStitchTheLogToTheTrace(t *testing.T) {
	recordingProvider(t)

	ctx, span := StartSpan(context.Background(), "routing")
	defer span.End()

	traceID, spanID := TraceIDs(ctx)
	if len(traceID) != 32 || len(spanID) != 16 {
		t.Fatalf("TraceIDs = %q/%q, want 32/16 hex chars", traceID, spanID)
	}

	attrs := LogTraceContext(ctx)
	if len(attrs) != 4 || attrs[0] != "trace_id" || attrs[1] != traceID {
		t.Errorf("LogTraceContext = %v, want trace_id/%s pairs", attrs, traceID)
	}
}

// An unsampled request has no trace to point at (13 §5.3 samples aggressively), so
// the log line must carry no ids at all rather than an all-zero reference.
func TestLogTraceContextIsEmptyWithoutARecordingSpan(t *testing.T) {
	otel.SetTracerProvider(noop.NewTracerProvider())

	if got := LogTraceContext(context.Background()); got != nil {
		t.Errorf("LogTraceContext on a bare context = %v, want nil", got)
	}
	if traceID, spanID := TraceIDs(context.Background()); traceID != "" || spanID != "" {
		t.Errorf("TraceIDs on a bare context = %q/%q, want empty", traceID, spanID)
	}
}

// The security boundary in EndSpan. canonical.Error hides its wrapped cause from
// the wire (05 §8.1) because that cause can hold an upstream response body — a
// provider credential, echoed prompt content. A span is read by more people than a
// response is, so the cause must not reach it either (13 §6.3, 14 §7).
func TestEndSpanNeverPutsTheWrappedCauseOnTheSpan(t *testing.T) {
	rec := recordingProvider(t)

	const leaked = "sk-ant-SUPERSECRET-VALUE"
	err := canonical.Wrap(canonical.CodeProviderUnavailable,
		errors.New("upstream 401: {\"api_key\":\""+leaked+"\"}"),
		"the upstream provider is unavailable")

	_, span := StartSpan(context.Background(), "provider")
	EndSpan(span, err)

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(spans))
	}
	got := spans[0]

	rendered := got.Status().Description
	for _, a := range got.Attributes() {
		rendered += "|" + a.Value.Emit()
	}
	for _, e := range got.Events() {
		rendered += "|" + e.Name
		for _, a := range e.Attributes {
			rendered += "|" + a.Value.Emit()
		}
	}

	if strings.Contains(rendered, leaked) {
		t.Fatalf("the wrapped cause leaked onto the span: %s", rendered)
	}
	if got.Status().Description != "the upstream provider is unavailable" {
		t.Errorf("status description = %q, want the contract message",
			got.Status().Description)
	}

	var statusCode string
	for _, a := range got.Attributes() {
		if string(a.Key) == DimStatusCode {
			statusCode = a.Value.AsString()
		}
	}
	if statusCode != string(canonical.CodeProviderUnavailable) {
		t.Errorf("%s = %q, want %q", DimStatusCode, statusCode,
			canonical.CodeProviderUnavailable)
	}
}

func TestEndSpanMarksSuccessWithStatusOK(t *testing.T) {
	rec := recordingProvider(t)

	_, span := StartSpan(context.Background(), "normalize")
	EndSpan(span, nil)

	spans := rec.Ended()
	if len(spans) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(spans))
	}
	var status string
	for _, a := range spans[0].Attributes() {
		if string(a.Key) == DimStatusCode {
			status = a.Value.AsString()
		}
	}
	if status != StatusOK {
		t.Errorf("%s = %q, want %q", DimStatusCode, status, StatusOK)
	}
}

// The disabled path must be a GENUINE no-op, not a cheap one: no recording span,
// no panic, and nothing that needs a collector. This is what lets every other test
// in the repository run without infrastructure.
func TestDisabledTelemetryIsAGenuineNoOp(t *testing.T) {
	sentinel := noop.NewTracerProvider()
	otel.SetTracerProvider(sentinel)

	tel, err := Start(context.Background(), Config{Enabled: false}, discardLogger())
	if err != nil {
		t.Fatalf("Start with telemetry disabled returned %v", err)
	}
	if tel == nil || tel.Metrics == nil {
		t.Fatal("Start returned a handle a caller would nil-panic on")
	}
	if tel.Metrics.Enabled() {
		t.Error("a disabled telemetry handle reports enabled metrics")
	}

	// Start must not clobber a provider somebody else installed on the way to
	// doing nothing.
	if otel.GetTracerProvider() != trace.TracerProvider(sentinel) {
		t.Error("Start replaced the global tracer provider while disabled")
	}

	ctx, span := StartSpan(WithRequestID(context.Background(), "req_noop"), "normalize")
	if span.IsRecording() {
		t.Error("a span from the disabled path is recording")
	}
	if got := LogTraceContext(ctx); got != nil {
		t.Errorf("LogTraceContext on the disabled path = %v, want nil", got)
	}

	// Every terminal call must be safe on the no-op path.
	SetSpanDimensions(span, Dimensions{RequestID: "req_noop"})
	EndSpan(span, canonical.Newf(canonical.CodeInternal, "boom"))
	tel.Metrics.RecordRequest(ctx, Dimensions{StatusCode: StatusOK}, Latency{Total: time.Second})
	tel.Metrics.BeginRequest(ctx, Dimensions{})()

	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown on the disabled path returned %v", err)
	}
}

// Nothing in this package may nil-panic. 04 §2.9 makes telemetry an ambient
// service that can never fail a request, and a nil-pointer dereference inside an
// instrumentation call is exactly how an observability layer takes down the thing
// it observes.
func TestNilHandlesAreSafe(t *testing.T) {
	var tel *Telemetry
	if err := tel.Shutdown(context.Background()); err != nil {
		t.Errorf("Shutdown on a nil handle returned %v", err)
	}

	var m *Metrics
	if m.Enabled() {
		t.Error("a nil Metrics reports enabled")
	}
	m.RecordRequest(context.Background(), Dimensions{}, Latency{})
	done := m.BeginRequest(context.Background(), Dimensions{})
	if done == nil {
		t.Fatal("BeginRequest on a nil Metrics returned a nil func; `defer done()` would panic")
	}
	done()

	EndSpan(nil, errors.New("boom"))
	SetSpanDimensions(nil, Dimensions{})
}

// The hard constraint of 04 §2.9 and §9.3, asserted rather than asserted-in-prose:
// a collector that is UP BUT WEDGED — accepting connections and never answering,
// the nastiest case, worse than one that is simply down — must not fail, block, or
// slow the request path. Telemetry buffers, then drops, and the request is served
// regardless.
func TestWedgedCollectorNeverBlocksOrFailsTheRequestPath(t *testing.T) {
	endpoint := blackholeCollector(t)

	cfg := Config{
		Enabled:  true,
		Endpoint: endpoint,
		Insecure: true,

		// Deliberately tiny so the buffer overflows within the test and the DROP
		// half of "buffer then drop" is what is actually exercised.
		MaxQueueSize:       4,
		MaxExportBatchSize: 2,
		BatchTimeout:       10 * time.Millisecond,
		ExportTimeout:      50 * time.Millisecond,
		MetricInterval:     10 * time.Millisecond,
		TraceSampleRatio:   1,
	}

	// Startup must not dial. A gateway that cannot boot without its collector has
	// made telemetry a synchronous dependency at the worst possible moment.
	startBegan := time.Now()
	tel, err := Start(context.Background(), cfg, discardLogger())
	if err != nil {
		t.Fatalf("Start against a wedged collector returned %v", err)
	}
	if elapsed := time.Since(startBegan); elapsed > time.Second {
		t.Errorf("Start took %v against a wedged collector; it dialed instead of connecting lazily", elapsed)
	}
	t.Cleanup(func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_ = tel.Shutdown(shutdownCtx)
		otel.SetTracerProvider(noop.NewTracerProvider())
	})

	const requests = 2000
	var worst time.Duration

	loopBegan := time.Now()
	for i := 0; i < requests; i++ {
		began := time.Now()

		ctx := WithRequestID(context.Background(), "req_load")
		ctx, span := StartRequestSpan(ctx, http.Header{})
		SetSpanDimensions(span, Dimensions{
			Team: "payments", ModelLogical: "chat-default",
			Provider: "anthropic", StatusCode: StatusOK, RequestID: "req_load",
		})
		done := tel.Metrics.BeginRequest(ctx, Dimensions{Team: "payments"})
		tel.Metrics.RecordRequest(ctx, Dimensions{
			Team: "payments", ModelLogical: "chat-default",
			Provider: "anthropic", StatusCode: StatusOK,
		}, Latency{Total: 900 * time.Millisecond, Upstream: 890 * time.Millisecond})
		done()
		EndSpan(span, nil)

		if d := time.Since(began); d > worst {
			worst = d
		}
	}
	total := time.Since(loopBegan)

	// These bounds have teeth: swapping the batch processor for a blocking one
	// (sdktrace.WithBlocking) takes this loop from ~0.2s to ~60s, because every
	// batch waits out the export timeout against the wedged collector. They are
	// still loose enough not to flake on a loaded CI box.
	if worst > 100*time.Millisecond {
		t.Errorf("slowest instrumented request spent %v in telemetry; export is on the request path", worst)
	}
	if total > 5*time.Second {
		t.Errorf("%d instrumented requests took %v against a wedged collector", requests, total)
	}

	// Shutdown must respect the caller's deadline. A hung collector must not hold
	// the process past cmd/gateway's shutdown grace; losing the last batch is the
	// correct trade against failing to exit.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	shutdownBegan := time.Now()
	_ = tel.Shutdown(shutdownCtx)
	if elapsed := time.Since(shutdownBegan); elapsed > 3*time.Second {
		t.Errorf("Shutdown took %v despite a 100ms deadline", elapsed)
	}
}

// blackholeCollector is a listener that accepts TCP connections and then does
// nothing with them, which is what a wedged collector looks like from the client
// side: the dial succeeds, the gRPC handshake never completes.
func blackholeCollector(t *testing.T) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	var mu sync.Mutex
	var conns []net.Conn
	closed := false

	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		closed = true
		for _, c := range conns {
			_ = c.Close()
		}
	})

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			if closed {
				mu.Unlock()
				_ = c.Close()
				return
			}
			conns = append(conns, c)
			mu.Unlock()
		}
	}()

	return ln.Addr().String()
}
