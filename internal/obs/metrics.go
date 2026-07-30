package obs

import (
	"context"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/exporters/otlp/otlpmetric/otlpmetricgrpc"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
)

// The metric catalog of 13-observability §4.
//
// Names are the doc's names verbatim, because 13 §9's dashboards and alert rules
// are written against them — renaming an instrument here silently breaks a
// dashboard nobody will look at until an incident.
const (
	// MetricRequests is the R in RED and the denominator of every rate derived
	// from it (13 §4.1).
	MetricRequests = "requests_total"

	// MetricRequestDuration is the D: end-to-end latency, which is dominated by
	// the provider and therefore NOT the gateway's SLI (13 §4.1, §10.1).
	MetricRequestDuration = "request_duration_seconds"

	// MetricErrors is the E, by normalized class (13 §4.1).
	MetricErrors = "errors_total"

	// MetricAddedLatency is gateway-attributable latency: total − upstream.
	//
	// This is the metric the project is judged by. 02-product-requirements
	// NFR-LAT-001 promises ≤3 ms p50 and ≤15 ms p99 of gateway overhead, and
	// 13 §10.1 calls added latency "the one unique to this system and the one
	// that keeps the whole project honest" — because the gateway's value
	// proposition collapses if the hop it adds is expensive enough that teams
	// route around it.
	//
	// 13 §10.1 models it as a SLI *derived* from request_duration_seconds and the
	// provider span. It is materialized as its own histogram here because that
	// derivation is not computable in a metrics backend: percentiles do not
	// subtract, so p99(total) − p99(upstream) is not p99(total − upstream), and
	// the subtraction has to happen per request, at the only place that holds
	// both numbers. An unmeasurable NFR is an unenforceable one.
	MetricAddedLatency = "gateway_added_latency_seconds"

	// MetricInFlight is concurrent in-flight requests — the Saturation signal for
	// the gateway's own capacity, and the number that explains a latency spike
	// that no single stage accounts for (13 §4.4's USE grouping).
	MetricInFlight = "requests_in_flight"

	// MetricTelemetryDropped counts telemetry the SDK could not export.
	//
	// 04 §9.3 requires the degradation to be observable: telemetry buffers, then
	// drops, and the drop is "surfaced as a 'telemetry dropped' counter so the gap
	// itself is visible". Without it, a collector outage looks identical to a
	// quiet period.
	MetricTelemetryDropped = "telemetry_dropped_total"
)

// UCUM units (the OTel convention). Durations are seconds, not milliseconds,
// which is why the histogram boundaries below are fractions.
const (
	unitSeconds = "s"
	unitRequest = "{request}"
	unitFailure = "{failure}"
)

// The per-metric label subsets from the "Key labels" column of 13 §4.1.
//
// Each metric names its OWN labels, and the caller cannot add to them. That is
// the type-level enforcement 13 §3.5 asks for, and it also stops the subtler
// mistake: passing the whole dimension set to every metric would multiply each
// one's series count by dimensions it has no use for, and cardinality is
// multiplicative (13 §3.2).
var (
	requestLabels  = []string{DimModelLogical, DimProvider, DimStatusCode, DimTeam, DimStreaming}
	durationLabels = []string{DimModelLogical, DimProvider, DimCacheOutcome, DimStreaming}
	errorLabels    = []string{DimStatusCode, DimErrorCode, DimProvider}

	// In-flight is deliberately the leanest set. It is incremented at ingress,
	// before routing has chosen a provider, so provider and model.logical are not
	// yet known — and a gauge whose increment and decrement carry different labels
	// does not return to zero.
	inFlightLabels = []string{DimTeam, DimEnvironment, DimStreaming}
)

// addedLatencyBuckets are the explicit bucket boundaries for gateway-added
// latency, in seconds.
//
// The OTel default boundaries are tuned for millisecond-scale values expressed in
// milliseconds; against a value in seconds they put every observation in the
// first bucket and the histogram becomes a counter. Setting them is therefore not
// tuning, it is the difference between having the metric and not.
//
// 3 ms and 15 ms are boundaries because they are the NFR-LAT-001 thresholds. A
// percentile is interpolated within a bucket, so a threshold that falls mid-bucket
// can only be answered approximately — putting the promise on a boundary is what
// makes "are we meeting p99 ≤ 15 ms?" a fact rather than an estimate. The buckets
// below 3 ms exist because 04 §8.2 budgets most stages in tenths of a
// millisecond, and the tail above 15 ms exists to show HOW badly a breach broke.
var addedLatencyBuckets = []float64{
	0.0002, 0.0005, 0.001, 0.002, 0.003, 0.005, 0.0075,
	0.01, 0.015, 0.025, 0.05, 0.1, 0.25, 0.5, 1,
}

// requestDurationBuckets cover end-to-end latency, in seconds.
//
// This distribution is dominated by generation time — 04 §8.2 notes the provider
// call is 100×–1000× the gateway's overhead — so the boundaries span hundreds of
// milliseconds to minutes, matching the streaming total-duration timeout in
// config.StreamTimeouts.
var requestDurationBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5,
	1, 2.5, 5, 10, 20, 30, 60, 120, 300,
}

// Latency is one request's timing decomposition, as recorded on the response
// metadata of 05 §6.4.
//
// Both numbers are needed together because the SLI is their difference and only
// the request itself holds both.
type Latency struct {
	// Total is wall-clock ingress to egress.
	Total time.Duration

	// Upstream is time spent inside provider calls — summed across attempts, so
	// a failover's wasted first attempt is correctly attributed upstream and not
	// charged to the gateway.
	Upstream time.Duration
}

// Added returns gateway-attributable latency (13 §10.1).
//
// It clamps at zero. Upstream is measured by the adapter and Total by ingress
// from different clock reads, and on a fast cached-ish path the two can invert by
// a microsecond; a negative observation would silently corrupt the histogram that
// the NFR is judged on.
func (l Latency) Added() time.Duration {
	if l.Upstream >= l.Total {
		return 0
	}
	return l.Total - l.Upstream
}

// Metrics records the RED signal set (13 §4.1).
//
// Every method is safe on a nil receiver and on a disabled recorder, and returns
// before doing any work in both cases. That is not defensive habit — 04 §2.9
// forbids telemetry from failing a request, and a nil-pointer panic in an
// instrumentation call is precisely the way an observability layer takes down the
// thing it observes.
//
// There is no method that accepts free-form labels. The only way to label a
// metric here is Dimensions, filtered through the 13 §3.5 allowlist, which is how
// request_id and api_key_id are structurally barred from the metrics path.
type Metrics struct {
	enabled bool

	requests metric.Int64Counter
	errors   metric.Int64Counter
	duration metric.Float64Histogram
	added    metric.Float64Histogram
	inFlight metric.Int64UpDownCounter
	dropped  metric.Int64Counter
}

// newMeterProvider builds the SDK meter provider (ADR-0010).
//
// Like the tracer provider, the OTLP/gRPC client connects lazily and the periodic
// reader exports from its own goroutine, so nothing here can block a request. The
// reader collects the in-memory aggregation and THEN exports, releasing the
// aggregation before the network call, which is why a hung collector cannot back
// pressure into an Add() on the request path.
func newMeterProvider(
	ctx context.Context,
	cfg Config,
	res *resource.Resource,
) (*sdkmetric.MeterProvider, error) {
	opts := []otlpmetricgrpc.Option{
		otlpmetricgrpc.WithTimeout(cfg.ExportTimeout),
	}
	if cfg.Endpoint != "" {
		opts = append(opts, otlpmetricgrpc.WithEndpoint(cfg.Endpoint))
	}
	if cfg.Insecure {
		opts = append(opts, otlpmetricgrpc.WithInsecure())
	}

	exp, err := otlpmetricgrpc.New(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("build otlp metric exporter: %w", err)
	}

	reader := sdkmetric.NewPeriodicReader(exp,
		sdkmetric.WithInterval(cfg.MetricInterval),
		sdkmetric.WithTimeout(cfg.ExportTimeout),
	)

	return sdkmetric.NewMeterProvider(
		append([]sdkmetric.Option{
			sdkmetric.WithResource(res),
			sdkmetric.WithReader(reader),

			// The live cardinality ceiling of 13 §3.5, enforced by the SDK. Past
			// the limit the SDK folds datapoints into an overflow series instead
			// of growing without bound, so an underestimated-but-allowlisted
			// dimension costs detail rather than money.
			sdkmetric.WithCardinalityLimit(cfg.CardinalityLimit),
		}, histogramViews()...)...,
	), nil
}

// histogramViews install the explicit bucket boundaries.
//
// Exported instrument names are matched rather than the whole scope, so the views
// keep applying if the instrumentation scope is ever split.
func histogramViews() []sdkmetric.Option {
	return []sdkmetric.Option{
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Name: MetricAddedLatency},
			sdkmetric.Stream{
				Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
					Boundaries: addedLatencyBuckets,
				},
			},
		)),
		sdkmetric.WithView(sdkmetric.NewView(
			sdkmetric.Instrument{Name: MetricRequestDuration},
			sdkmetric.Stream{
				Aggregation: sdkmetric.AggregationExplicitBucketHistogram{
					Boundaries: requestDurationBuckets,
				},
			},
		)),
	}
}

// disabledMetrics returns a recorder whose every method is a no-op.
func disabledMetrics() *Metrics { return &Metrics{} }

// newMetrics registers the instrument set against a meter provider.
func newMetrics(mp metric.MeterProvider) (*Metrics, error) {
	meter := mp.Meter(tracerName)

	m := &Metrics{enabled: true}
	var err error

	if m.requests, err = meter.Int64Counter(MetricRequests,
		metric.WithDescription("Requests served, by outcome (13 §4.1)."),
		metric.WithUnit(unitRequest),
	); err != nil {
		return nil, fmt.Errorf("register %s: %w", MetricRequests, err)
	}

	if m.errors, err = meter.Int64Counter(MetricErrors,
		metric.WithDescription("Requests that failed, by normalized error class (13 §4.1)."),
		metric.WithUnit(unitRequest),
	); err != nil {
		return nil, fmt.Errorf("register %s: %w", MetricErrors, err)
	}

	if m.duration, err = meter.Float64Histogram(MetricRequestDuration,
		metric.WithDescription("End-to-end request latency, provider time included (13 §4.1)."),
		metric.WithUnit(unitSeconds),
		metric.WithExplicitBucketBoundaries(requestDurationBuckets...),
	); err != nil {
		return nil, fmt.Errorf("register %s: %w", MetricRequestDuration, err)
	}

	if m.added, err = meter.Float64Histogram(MetricAddedLatency,
		metric.WithDescription(
			"Gateway-attributable latency (total − upstream); the NFR-LAT-001 SLI (13 §10.1)."),
		metric.WithUnit(unitSeconds),
		metric.WithExplicitBucketBoundaries(addedLatencyBuckets...),
	); err != nil {
		return nil, fmt.Errorf("register %s: %w", MetricAddedLatency, err)
	}

	if m.inFlight, err = meter.Int64UpDownCounter(MetricInFlight,
		metric.WithDescription("Requests currently in flight; gateway saturation (13 §4.4)."),
		metric.WithUnit(unitRequest),
	); err != nil {
		return nil, fmt.Errorf("register %s: %w", MetricInFlight, err)
	}

	if m.dropped, err = meter.Int64Counter(MetricTelemetryDropped,
		metric.WithDescription("Telemetry the exporter could not deliver (04 §9.3)."),
		metric.WithUnit(unitFailure),
	); err != nil {
		return nil, fmt.Errorf("register %s: %w", MetricTelemetryDropped, err)
	}

	return m, nil
}

// Enabled reports whether this recorder emits anything. Useful to skip building
// a Dimensions value on a hot path when telemetry is off.
func (m *Metrics) Enabled() bool { return m != nil && m.enabled }

// RecordRequest emits every terminal RED signal for one request.
//
// It is ONE call rather than three because R and E must agree by construction: a
// separate RecordError would let a code path emit an error without its request,
// and then the error RATE — which is what 13 §9 alerts on and what the
// availability SLI of 13 §10.1 is computed from — would be wrong in a direction
// nobody notices. errors_total is emitted here, and only here, whenever
// d.StatusCode is not StatusOK.
//
// Call it exactly once per request, at egress, on both the success and the failure
// path. Pass it a Dimensions with StatusCode set from StatusCodeFor(err).
//
// If ctx carries a sampled span, the recorded points get exemplars pointing at
// that trace — the 13 §3.4 bridge that lets an operator jump from a p99 bucket to
// a real slow request. The SDK's default exemplar filter is trace-based, so that
// happens by passing the request's ctx and requires nothing else.
func (m *Metrics) RecordRequest(ctx context.Context, d Dimensions, lat Latency) {
	if !m.Enabled() {
		return
	}

	m.requests.Add(ctx, 1, metric.WithAttributes(d.MetricAttrs(requestLabels...)...))

	durationAttrs := metric.WithAttributes(d.MetricAttrs(durationLabels...)...)
	m.duration.Record(ctx, lat.Total.Seconds(), durationAttrs)
	m.added.Record(ctx, lat.Added().Seconds(), durationAttrs)

	if d.StatusCode != StatusOK {
		m.errors.Add(ctx, 1, metric.WithAttributes(d.MetricAttrs(errorLabels...)...))
	}
}

// BeginRequest increments the in-flight gauge and returns its decrement.
//
// The returned function is never nil, so `defer done()` is safe even when
// telemetry is disabled. It closes over the attribute set captured HERE rather
// than re-deriving it at the end, which is what guarantees the gauge returns to
// zero: by egress the dimensions have grown a provider and a status code, and a
// decrement carrying labels the increment did not would leave a phantom series
// pinned above zero forever.
func (m *Metrics) BeginRequest(ctx context.Context, d Dimensions) (done func()) {
	if !m.Enabled() {
		return func() {}
	}

	attrs := metric.WithAttributes(d.MetricAttrs(inFlightLabels...)...)
	m.inFlight.Add(ctx, 1, attrs)

	// The decrement must happen even for a cancelled or timed-out request, so it
	// uses a context detached from cancellation. A sync instrument does not do I/O
	// and ignores cancellation today, but relying on that would make gauge
	// correctness depend on an SDK implementation detail.
	decCtx := context.WithoutCancel(ctx)
	return func() { m.inFlight.Add(decCtx, -1, attrs) }
}

// RecordCustom emits an arbitrary counter observation with allowlist-filtered
// attributes.
//
// It exists for instrumentation that arrives as data rather than as fields — a
// future config-driven counter, say — and it runs FilterMetricAttrs so that path
// is governed by the same 13 §3.5 boundary as everything else. Prefer the typed
// methods above; this one cannot check at compile time that a caller passed a
// sensible label set, only that the labels it passed are legal.
func (m *Metrics) RecordCustom(
	ctx context.Context,
	counter metric.Int64Counter,
	value int64,
	attrs []attribute.KeyValue,
) {
	if !m.Enabled() || counter == nil {
		return
	}
	counter.Add(ctx, value, metric.WithAttributes(FilterMetricAttrs(attrs)...))
}

// recordExportFailure counts telemetry the SDK could not deliver (04 §9.3).
//
// It is called from the OTel error handler, which can fire from the exporter's own
// goroutine while an export is in flight. Incrementing a counter there is safe:
// the add lands in the in-memory aggregation and does no I/O, so it cannot recurse
// into another export.
func (m *Metrics) recordExportFailure(ctx context.Context) {
	if !m.Enabled() {
		return
	}
	m.dropped.Add(ctx, 1)
}
