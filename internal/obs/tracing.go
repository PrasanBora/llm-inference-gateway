package obs

import (
	"context"
	"fmt"
	"net/http"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// tracerName is the instrumentation scope. A backend groups spans by it, so
// keeping it stable is what makes "spans produced by the gateway itself"
// distinguishable from spans produced by an instrumented library.
const tracerName = "github.com/PrasanBora/llm-inference-gateway/internal/obs"

// SpanNameRequest is the root span of one request's trace (13 §5.1).
//
// The trace is one span tree per request with a child per pipeline stage; the
// stage spans take their names from the stage constants in internal/gateway, so
// the trace reads as the pipeline diagram of 04 §2.1.
const SpanNameRequest = "gateway.request"

// newTracerProvider builds the SDK tracer provider (ADR-0010).
//
// Three properties of this construction are the whole reason telemetry cannot
// hurt a request (04 §2.9):
//
//   - The OTLP/gRPC client connects LAZILY. There is no dial here, so a dead
//     collector costs nothing at startup and nothing on the first request.
//   - Export goes through a BATCH processor, whose queue is bounded and whose
//     enqueue is non-blocking. sdktrace.WithBlocking() is the option that would
//     break this, and it is never passed.
//   - The exporter's own goroutine does the network work. A hung collector
//     stalls that goroutine and fills the queue; spans then drop, which is the
//     "buffer then drop" of 04 §9.3.
func newTracerProvider(
	ctx context.Context,
	cfg Config,
	res *resource.Resource,
) (*sdktrace.TracerProvider, error) {
	opts := []otlptracegrpc.Option{
		otlptracegrpc.WithTimeout(cfg.ExportTimeout),
	}
	if cfg.Endpoint != "" {
		opts = append(opts, otlptracegrpc.WithEndpoint(cfg.Endpoint))
	}
	if cfg.Insecure {
		opts = append(opts, otlptracegrpc.WithInsecure())
	}

	exp, err := otlptracegrpc.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("build otlp trace exporter: %w", err)
	}

	return sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithBatcher(exp,
			sdktrace.WithMaxQueueSize(cfg.MaxQueueSize),
			sdktrace.WithMaxExportBatchSize(cfg.MaxExportBatchSize),
			sdktrace.WithBatchTimeout(cfg.BatchTimeout),
			sdktrace.WithExportTimeout(cfg.ExportTimeout),
		),

		// ParentBased wrapping a ratio sampler is what makes 13 §5.2 work: when a
		// caller arrives with a sampled `traceparent`, we keep its decision, so a
		// trace started in the calling application does not lose its gateway half
		// to an independent coin flip. Only a request with no inbound decision
		// gets the head-based baseline of 13 §5.3.
		sdktrace.WithSampler(
			sdktrace.ParentBased(sdktrace.TraceIDRatioBased(cfg.TraceSampleRatio)),
		),
	), nil
}

// tracer returns the tracer from the global provider.
//
// Reading the GLOBAL provider on every call, rather than caching a tracer at
// init, is what gives the disabled path for free: with nothing installed, OTel's
// global default is a no-op provider and every span is non-recording. It also
// means Start() can be called after packages are initialized, which it is.
func tracer() trace.Tracer { return otel.Tracer(tracerName) }

// StartSpan opens a child span on ctx.
//
// The request id is attached as a span attribute automatically, and that is the
// single most operationally valuable line in this file: 13 §5.4 makes the request
// id caller-visible so "request req_7c1a… was slow" is a direct key into the
// trace and the log for that exact request. If the id is on the log but not the
// span, the chain breaks at the most useful hop.
//
// When tracing is disabled the returned span is non-recording, ctx is returned
// essentially unchanged, and the attribute work is skipped entirely.
//
// Never pass prompt or completion content as an attribute. Content in telemetry
// is opt-in and governed (13 §6.3, 14 §7), and spans are read broadly.
func StartSpan(
	ctx context.Context,
	name string,
	attrs ...attribute.KeyValue,
) (context.Context, trace.Span) {
	return startSpan(ctx, name, trace.WithAttributes(attrs...))
}

// startSpan is the one place a span is created, so the request-id attribute
// cannot be forgotten by a new entry point.
func startSpan(
	ctx context.Context,
	name string,
	opts ...trace.SpanStartOption,
) (context.Context, trace.Span) {
	requestID := RequestID(ctx)

	ctx, span := tracer().Start(ctx, name, opts...)
	if !span.IsRecording() {
		return ctx, span
	}
	if requestID != "" {
		span.SetAttributes(attribute.String(DimRequestID, requestID))
	}
	return ctx, span
}

// StartRequestSpan opens the ROOT span for one request, continuing any inbound
// W3C trace context (13 §5.1, §5.2).
//
// This is the ingress entry point: extract, then start. Extracting first is what
// makes the gateway's trace a CHILD of the caller's rather than a second,
// unlinked trace — the difference between an operator seeing one end-to-end
// picture and seeing two halves they must correlate by timestamp.
//
// The caller's context is trusted for correlation only. It carries no
// authorization meaning; the principal comes from the credential (05 §3), never
// from a header a client controls.
func StartRequestSpan(
	ctx context.Context,
	header http.Header,
	attrs ...attribute.KeyValue,
) (context.Context, trace.Span) {
	ctx = ExtractTraceContext(ctx, header)
	return startSpan(ctx, SpanNameRequest,
		trace.WithSpanKind(trace.SpanKindServer),
		trace.WithAttributes(attrs...),
	)
}

// ExtractTraceContext reads W3C `traceparent`/`tracestate` from inbound headers
// (13 §5.2).
//
// There is deliberately no matching Inject helper for the provider call. 13 §5.2
// is explicit that the gateway does NOT forward its internal trace headers to
// third-party providers: they would be meaningless to them and could leak
// internal ids. Provider latency is measured by the adapter's own span, not by
// trusting provider-side tracing. Adding an Inject here would be a footgun aimed
// at exactly that rule.
func ExtractTraceContext(ctx context.Context, header http.Header) context.Context {
	if header == nil {
		return ctx
	}
	return otel.GetTextMapPropagator().Extract(ctx, propagation.HeaderCarrier(header))
}

// EndSpan closes a span, recording the outcome from a pipeline error.
//
// It records the canonical code and the CONTRACT message, and deliberately not
// err.Error(). That distinction is a security boundary, not a style choice:
// canonical.Error carries an unexported wrapped cause that may hold an upstream
// response body — which can contain provider credentials or echoed prompt
// content — and 05 §8.1 keeps that cause off the wire for exactly that reason.
// A span is read by more people than a response is. Anything already safe to
// return to the caller is safe to span; the wrapped cause is not, so it stays in
// the server-side log where 14 §6 governs access to it.
//
// Safe to call with a nil error (the success path) and on a non-recording span.
func EndSpan(span trace.Span, err error) {
	if span == nil {
		return
	}
	defer span.End()

	if !span.IsRecording() {
		return
	}
	if err == nil {
		span.SetStatus(codes.Ok, "")
		span.SetAttributes(attribute.String(DimStatusCode, StatusOK))
		return
	}

	ce := canonical.AsError(err)
	span.SetStatus(codes.Error, ce.Message)
	span.SetAttributes(
		attribute.String(DimStatusCode, string(ce.Code)),
		attribute.String(DimErrorCode, string(ce.Code)),
		attribute.Bool("error.retryable", ce.Retryable),
	)
}

// SetSpanDimensions stamps the canonical dimension set onto a span (13 §5.1).
//
// Called at egress, once the dimensions are fully known, so the root span carries
// the same vocabulary as the metric and the log line for that request.
func SetSpanDimensions(span trace.Span, d Dimensions) {
	if span == nil || !span.IsRecording() {
		return
	}
	span.SetAttributes(d.SpanAttrs()...)
}

// TraceIDs returns the trace and span ids on ctx, or empty strings when there is
// no recording span.
//
// Empty is the honest answer for an unsampled request: 13 §5.3 samples
// aggressively, so most requests have no trace to point at, and a log field
// holding an all-zero id would be worse than an absent one.
func TraceIDs(ctx context.Context) (traceID, spanID string) {
	sc := trace.SpanContextFromContext(ctx)
	if !sc.IsValid() {
		return "", ""
	}
	return sc.TraceID().String(), sc.SpanID().String()
}

// LogTraceContext returns slog attributes stitching a log line to its trace.
//
// This is the concrete form of the correlation chain in 13 §2: an alert leads to
// an exemplar trace, the trace leads to the log line, and the log line leads back
// via these ids. It returns nothing when the request is unsampled, so the
// per-request record of 13 §6.1 never carries a dangling reference.
func LogTraceContext(ctx context.Context) []any {
	traceID, spanID := TraceIDs(ctx)
	if traceID == "" {
		return nil
	}
	return []any{"trace_id", traceID, "span_id", spanID}
}
