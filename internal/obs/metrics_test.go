package obs

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// testMetrics builds the real instrument set over an in-memory reader, so the
// assertions below run against the same registration and view configuration
// production uses — no collector, no network.
func testMetrics(t *testing.T) (*Metrics, *sdkmetric.ManualReader) {
	t.Helper()

	rdr := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(
		append([]sdkmetric.Option{sdkmetric.WithReader(rdr)}, histogramViews()...)...,
	)
	t.Cleanup(func() {
		_ = mp.Shutdown(context.Background())
	})

	m, err := newMetrics(mp)
	if err != nil {
		t.Fatalf("newMetrics: %v", err)
	}
	return m, rdr
}

func collect(t *testing.T, rdr *sdkmetric.ManualReader) metricdata.ResourceMetrics {
	t.Helper()

	var rm metricdata.ResourceMetrics
	if err := rdr.Collect(context.Background(), &rm); err != nil {
		t.Fatalf("collect: %v", err)
	}
	return rm
}

func findMetric(t *testing.T, rm metricdata.ResourceMetrics, name string) metricdata.Metrics {
	t.Helper()

	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m
			}
		}
	}
	t.Fatalf("metric %q was not emitted", name)
	return metricdata.Metrics{}
}

func metricNames(rm metricdata.ResourceMetrics) []string {
	var out []string
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			out = append(out, m.Name)
		}
	}
	return out
}

func histogram(t *testing.T, m metricdata.Metrics) metricdata.Histogram[float64] {
	t.Helper()

	h, ok := m.Data.(metricdata.Histogram[float64])
	if !ok {
		t.Fatalf("metric %q is %T, want a float64 histogram", m.Name, m.Data)
	}
	return h
}

func counter(t *testing.T, m metricdata.Metrics) metricdata.Sum[int64] {
	t.Helper()

	s, ok := m.Data.(metricdata.Sum[int64])
	if !ok {
		t.Fatalf("metric %q is %T, want an int64 sum", m.Name, m.Data)
	}
	return s
}

// ---------------------------------------------------------------------------
// Cardinality governance (13 §3.5)
// ---------------------------------------------------------------------------

// The single most expensive mistake this package can make. 13 §3.2: one leaked
// unbounded label is "the difference between a metric that costs dollars a month
// and one that costs thousands", and 13 §3.5 requires the boundary be enforced by
// the code, not by a review comment.
func TestFilterMetricAttrsDropsHighCardinalityKeys(t *testing.T) {
	barred := []attribute.KeyValue{
		attribute.String(DimRequestID, "req_7c1a"),
		attribute.String(DimUser, "user-4711@example.com"),
		attribute.String(DimAPIKeyID, "ak_9f2c"),
		attribute.String(DimRoutingReason, "failover_from:openai"),
		attribute.String("trace_id", "4bf92f3577b34da6a3ce929d0e0e4736"),
		attribute.String("prompt", "the customer's SSN is ..."),
		attribute.String("error.detail", "upstream returned 503: ..."),
	}
	allowed := []attribute.KeyValue{
		attribute.String(DimProvider, "anthropic"),
		attribute.String(DimModelLogical, "chat-default"),
		attribute.String(DimStatusCode, StatusOK),
		attribute.String(DimTeam, "payments"),
		attribute.Bool(DimStreaming, true),
	}

	got := FilterMetricAttrs(append(append([]attribute.KeyValue{}, barred...), allowed...))

	kept := map[string]bool{}
	for _, a := range got {
		kept[string(a.Key)] = true
	}
	for _, a := range barred {
		if kept[string(a.Key)] {
			t.Errorf("high-cardinality key %q survived the allowlist", a.Key)
		}
	}
	for _, a := range allowed {
		if !kept[string(a.Key)] {
			t.Errorf("allowlisted key %q was dropped", a.Key)
		}
	}
	if len(got) != len(allowed) {
		t.Errorf("FilterMetricAttrs kept %d attrs, want %d", len(got), len(allowed))
	}
}

// The allowlist must beat an explicit request. Asking for request_id as a metric
// label is the exact 3 a.m. mistake 13 §3.5 exists to make impossible, so naming
// it must return nothing rather than trusting the caller.
func TestMetricAttrsRefusesBarredDimensionsEvenWhenNamed(t *testing.T) {
	d := Dimensions{
		RequestID:     "req_7c1a",
		APIKeyID:      "ak_9f2c",
		User:          "user-4711",
		RoutingReason: "failover_from:openai",
		Provider:      "anthropic",
	}

	got := d.MetricAttrs(DimRequestID, DimAPIKeyID, DimUser, DimRoutingReason, DimProvider)

	if len(got) != 1 || string(got[0].Key) != DimProvider {
		t.Fatalf("MetricAttrs = %v, want only %s", got, DimProvider)
	}
}

// Every label subset shipped in this file must be allowlisted. This is the
// invariant that survives someone adding a metric later: a new label subset that
// names a high-cardinality dimension fails here rather than on a bill.
func TestNoMetricLabelSubsetCarriesABarredDimension(t *testing.T) {
	subsets := map[string][]string{
		MetricRequests:        requestLabels,
		MetricRequestDuration: durationLabels,
		MetricAddedLatency:    durationLabels,
		MetricErrors:          errorLabels,
		MetricInFlight:        inFlightLabels,
	}
	for name, labels := range subsets {
		for _, l := range labels {
			if !IsMetricLabel(l) {
				t.Errorf("metric %q names %q, which is not an allowlisted metric label", name, l)
			}
		}
	}
}

// High-cardinality dimensions belong on spans (13 §3.1, §5.1) — that is where the
// forensic value lives once metrics have refused it.
func TestSpanAttrsKeepWhatMetricsRefuse(t *testing.T) {
	d := Dimensions{
		RequestID:     "req_7c1a",
		APIKeyID:      "ak_9f2c",
		ErrorCode:     "anthropic_overloaded_error",
		RoutingReason: "failover_from:openai",
	}

	got := map[string]string{}
	for _, a := range d.SpanAttrs() {
		got[string(a.Key)] = a.Value.AsString()
	}

	for key, want := range map[string]string{
		DimRequestID:     "req_7c1a",
		DimAPIKeyID:      "ak_9f2c",
		DimErrorCode:     "anthropic_overloaded_error",
		DimRoutingReason: "failover_from:openai",
	} {
		if got[key] != want {
			t.Errorf("span attribute %s = %q, want %q", key, got[key], want)
		}
	}
}

// 13 §3.5 reduces error.code to a bounded class at the source. An unrecognized
// provider error id must not mint a new series, because a provider that starts
// emitting novel ids does it exactly during the incident when the metric matters.
func TestBucketErrorCodeCollapsesUnknownIdsAndPreservesCanonicalOnes(t *testing.T) {
	for _, code := range []canonical.Code{
		canonical.CodeRateLimited,
		canonical.CodeProviderUnavailable,
		canonical.CodeTimeout,
		canonical.CodeInternal,
		canonical.CodeBudgetExceeded,
	} {
		if got := BucketErrorCode(string(code)); got != string(code) {
			t.Errorf("BucketErrorCode(%q) = %q, want it preserved", code, got)
		}
	}

	for _, raw := range []string{
		"anthropic_overloaded_error",
		"provider_5xx",
		"ECONNRESET",
		"429_slow_down_bucket_7",
	} {
		if got := BucketErrorCode(raw); got != ErrorCodeOther {
			t.Errorf("BucketErrorCode(%q) = %q, want %q", raw, got, ErrorCodeOther)
		}
	}

	if got := BucketErrorCode(""); got != "" {
		t.Errorf("BucketErrorCode(\"\") = %q, want an omitted label", got)
	}
}

func TestStatusCodeForMapsSuccessAndCanonicalFailures(t *testing.T) {
	if got := StatusCodeFor(nil); got != StatusOK {
		t.Errorf("StatusCodeFor(nil) = %q, want %q", got, StatusOK)
	}
	if got := StatusCodeFor(canonical.Newf(canonical.CodeRateLimited, "slow down")); got != "rate_limited" {
		t.Errorf("StatusCodeFor(rate_limited) = %q", got)
	}
	// A non-canonical error must still land in the taxonomy rather than becoming a
	// free-text label.
	if got := StatusCodeFor(errors.New("raw go error")); got != string(canonical.CodeInternal) {
		t.Errorf("StatusCodeFor(raw) = %q, want internal", got)
	}
}

// The api_key_id → high-cardinality mapping lives in one place so it cannot be
// copy-pasted onto the metrics side.
func TestWithPrincipalPutsTheKeyIDOnTheHighCardinalitySide(t *testing.T) {
	d := Dimensions{}.WithPrincipal(auth.Principal{
		Team: "payments", Product: "support-bot", Environment: "prod", KeyID: "ak_9f2c",
	})

	if d.Team != "payments" || d.Product != "support-bot" || d.Environment != "prod" {
		t.Errorf("principal dimensions not carried: %+v", d)
	}
	if d.APIKeyID != "ak_9f2c" {
		t.Errorf("APIKeyID = %q", d.APIKeyID)
	}
	if got := d.MetricAttrs(DimAPIKeyID); len(got) != 0 {
		t.Errorf("api_key_id reached the metrics path as %v", got)
	}
}

// ---------------------------------------------------------------------------
// The added-latency SLI (13 §10.1, NFR-LAT-001)
// ---------------------------------------------------------------------------

// The metric the whole project is judged by. 02 NFR-LAT-001's ≤3 ms p50 / ≤15 ms
// p99 is unenforceable unless the gateway's OWN overhead — total minus upstream,
// not end-to-end latency, which the provider dominates — is what gets recorded.
func TestAddedLatencyRecordsTotalMinusUpstream(t *testing.T) {
	m, rdr := testMetrics(t)

	lat := Latency{Total: 9240 * time.Millisecond, Upstream: 9068 * time.Millisecond}
	m.RecordRequest(context.Background(), Dimensions{
		Team: "payments", ModelLogical: "chat-default", Provider: "anthropic",
		CacheOutcome: "miss", StatusCode: StatusOK,
	}, lat)

	rm := collect(t, rdr)

	added := histogram(t, findMetric(t, rm, MetricAddedLatency))
	if len(added.DataPoints) != 1 {
		t.Fatalf("%s has %d datapoints, want 1", MetricAddedLatency, len(added.DataPoints))
	}
	const wantAdded = 0.172 // 9240ms − 9068ms, in seconds
	if got := added.DataPoints[0].Sum; math.Abs(got-wantAdded) > 1e-9 {
		t.Errorf("%s sum = %v, want %v (total − upstream)", MetricAddedLatency, got, wantAdded)
	}

	// End-to-end duration is a DIFFERENT metric and must keep the full number, so
	// the two are not confusable on a dashboard.
	duration := histogram(t, findMetric(t, rm, MetricRequestDuration))
	if got := duration.DataPoints[0].Sum; math.Abs(got-9.24) > 1e-9 {
		t.Errorf("%s sum = %v, want 9.24", MetricRequestDuration, got)
	}
}

// Upstream is timed by the adapter and Total by ingress, from separate clock
// reads. A microsecond inversion must not put a negative observation into the
// histogram the NFR is judged on.
func TestAddedLatencyClampsAtZeroWhenUpstreamExceedsTotal(t *testing.T) {
	if got := (Latency{Total: 100 * time.Millisecond, Upstream: 120 * time.Millisecond}).Added(); got != 0 {
		t.Errorf("Added() = %v, want 0", got)
	}

	m, rdr := testMetrics(t)
	m.RecordRequest(context.Background(), Dimensions{StatusCode: StatusOK},
		Latency{Total: 100 * time.Millisecond, Upstream: 120 * time.Millisecond})

	added := histogram(t, findMetric(t, collect(t, rdr), MetricAddedLatency))
	if got := added.DataPoints[0].Sum; got != 0 {
		t.Errorf("%s sum = %v, want 0", MetricAddedLatency, got)
	}
}

// A percentile is interpolated inside a bucket, so an SLO threshold that falls
// mid-bucket can only be answered approximately. Putting NFR-LAT-001's numbers on
// bucket boundaries is what makes "are we meeting p99 ≤ 15 ms?" a fact.
func TestAddedLatencyBucketsStraddleTheLatencyNFR(t *testing.T) {
	m, rdr := testMetrics(t)
	m.RecordRequest(context.Background(), Dimensions{StatusCode: StatusOK},
		Latency{Total: 5 * time.Millisecond})

	added := histogram(t, findMetric(t, collect(t, rdr), MetricAddedLatency))
	bounds := map[float64]bool{}
	for _, b := range added.DataPoints[0].Bounds {
		bounds[b] = true
	}

	for _, nfr := range []float64{0.003, 0.015} { // NFR-LAT-001 p50 and p99
		if !bounds[nfr] {
			t.Errorf("%v s is not a bucket boundary of %s; the NFR is only approximable",
				nfr, MetricAddedLatency)
		}
	}
}

// ---------------------------------------------------------------------------
// RED (13 §4.1)
// ---------------------------------------------------------------------------

func TestRecordRequestEmitsTheFullREDSetWithItsOwnLabelSubsets(t *testing.T) {
	m, rdr := testMetrics(t)

	m.RecordRequest(context.Background(), Dimensions{
		Team: "payments", Product: "support-bot", ModelLogical: "chat-default",
		Provider: "anthropic", ProviderModel: "claude-sonnet-4", CacheOutcome: "miss",
		StatusCode: StatusOK, Streaming: true,
		RequestID: "req_7c1a", APIKeyID: "ak_9f2c",
	}, Latency{Total: time.Second, Upstream: 900 * time.Millisecond})

	rm := collect(t, rdr)

	requests := counter(t, findMetric(t, rm, MetricRequests))
	if len(requests.DataPoints) != 1 || requests.DataPoints[0].Value != 1 {
		t.Fatalf("%s = %+v, want a single count of 1", MetricRequests, requests.DataPoints)
	}

	got := map[string]bool{}
	for _, kv := range requests.DataPoints[0].Attributes.ToSlice() {
		got[string(kv.Key)] = true
	}
	for _, want := range requestLabels {
		if !got[want] {
			t.Errorf("%s is missing label %q", MetricRequests, want)
		}
	}
	// A label that is not in this metric's documented subset is a cardinality
	// multiplier nobody asked for (13 §3.2).
	for _, unwanted := range []string{DimCacheOutcome, DimProviderModel, DimProduct, DimRequestID, DimAPIKeyID} {
		if got[unwanted] {
			t.Errorf("%s carries %q, which is not in its 13 §4.1 label subset", MetricRequests, unwanted)
		}
	}
}

// R and E must agree by construction. A separate error-recording call would let a
// code path emit an error without its request, and then the error RATE that 13 §9
// alerts on would be wrong in a direction nobody notices.
func TestErrorsTotalIsEmittedOnlyForNonOKOutcomes(t *testing.T) {
	m, rdr := testMetrics(t)

	m.RecordRequest(context.Background(), Dimensions{
		Provider: "anthropic", StatusCode: StatusOK,
	}, Latency{Total: time.Second})

	for _, name := range metricNames(collect(t, rdr)) {
		if name == MetricErrors {
			t.Fatalf("%s was emitted for a successful request", MetricErrors)
		}
	}

	m.RecordRequest(context.Background(), Dimensions{
		Provider:   "anthropic",
		StatusCode: string(canonical.CodeProviderUnavailable),
		ErrorCode:  "anthropic_overloaded_error",
	}, Latency{Total: time.Second})

	errs := counter(t, findMetric(t, collect(t, rdr), MetricErrors))
	if len(errs.DataPoints) != 1 || errs.DataPoints[0].Value != 1 {
		t.Fatalf("%s = %+v, want a single count of 1", MetricErrors, errs.DataPoints)
	}

	labels := map[string]string{}
	for _, kv := range errs.DataPoints[0].Attributes.ToSlice() {
		labels[string(kv.Key)] = kv.Value.AsString()
	}
	if labels[DimStatusCode] != string(canonical.CodeProviderUnavailable) {
		t.Errorf("%s %s = %q", MetricErrors, DimStatusCode, labels[DimStatusCode])
	}
	// The raw provider id must arrive BUCKETED here and raw only on the span.
	if labels[DimErrorCode] != ErrorCodeOther {
		t.Errorf("%s %s = %q, want the %q bucket", MetricErrors, DimErrorCode,
			labels[DimErrorCode], ErrorCodeOther)
	}
}

// A gauge whose decrement carries labels its increment did not never returns to
// zero — it leaves a phantom series pinned above zero forever, and "requests in
// flight" becomes a number that only grows.
func TestInFlightGaugeBalancesEvenAsDimensionsGrow(t *testing.T) {
	m, rdr := testMetrics(t)

	begin := Dimensions{Team: "payments", Environment: "prod", Streaming: false}
	done := m.BeginRequest(context.Background(), begin)

	inFlight := counter(t, findMetric(t, collect(t, rdr), MetricInFlight))
	if len(inFlight.DataPoints) != 1 || inFlight.DataPoints[0].Value != 1 {
		t.Fatalf("%s = %+v, want 1 in flight", MetricInFlight, inFlight.DataPoints)
	}

	done()

	inFlight = counter(t, findMetric(t, collect(t, rdr), MetricInFlight))
	if len(inFlight.DataPoints) != 1 || inFlight.DataPoints[0].Value != 0 {
		t.Fatalf("%s = %+v, want 0 in flight", MetricInFlight, inFlight.DataPoints)
	}
}

// The decrement must land even when the request was cancelled or timed out;
// otherwise every cancelled stream leaks a unit of saturation.
func TestInFlightDecrementSurvivesAContextCancellation(t *testing.T) {
	m, rdr := testMetrics(t)

	ctx, cancel := context.WithCancel(context.Background())
	done := m.BeginRequest(ctx, Dimensions{Team: "payments"})
	cancel()
	done()

	inFlight := counter(t, findMetric(t, collect(t, rdr), MetricInFlight))
	if inFlight.DataPoints[0].Value != 0 {
		t.Errorf("%s = %d after a cancelled request, want 0",
			MetricInFlight, inFlight.DataPoints[0].Value)
	}
}

// 04 §9.3: telemetry buffers then drops, and the gap must itself be visible —
// otherwise a collector outage is indistinguishable from a quiet period.
func TestExportFailuresIncrementTheTelemetryDroppedCounter(t *testing.T) {
	m, rdr := testMetrics(t)

	handler := newErrorHandler(discardLogger(), m)
	handler.Handle(errors.New("rpc error: code = Unavailable"))
	handler.Handle(errors.New("rpc error: code = DeadlineExceeded"))

	dropped := counter(t, findMetric(t, collect(t, rdr), MetricTelemetryDropped))
	if dropped.DataPoints[0].Value != 2 {
		t.Errorf("%s = %d, want 2", MetricTelemetryDropped, dropped.DataPoints[0].Value)
	}
}

// A disabled recorder must do LITERALLY nothing — not "record into a discarded
// provider". The guard has to short-circuit before the instrument is touched, or a
// gateway with telemetry off still pays to build attribute sets on every request.
func TestDisabledMetricsRecordNothingAtAll(t *testing.T) {
	m, rdr := testMetrics(t)
	m.enabled = false

	m.RecordRequest(context.Background(), Dimensions{
		Team: "payments", StatusCode: string(canonical.CodeTimeout),
	}, Latency{Total: time.Second, Upstream: 100 * time.Millisecond})
	m.BeginRequest(context.Background(), Dimensions{Team: "payments"})()
	m.recordExportFailure(context.Background())

	if names := metricNames(collect(t, rdr)); len(names) != 0 {
		t.Errorf("a disabled recorder emitted %v", names)
	}
}

func TestRecordCustomFiltersItsAttributesThroughTheAllowlist(t *testing.T) {
	m, rdr := testMetrics(t)

	m.RecordCustom(context.Background(), m.requests, 1, []attribute.KeyValue{
		attribute.String(DimProvider, "anthropic"),
		attribute.String(DimRequestID, "req_7c1a"),
	})

	requests := counter(t, findMetric(t, collect(t, rdr), MetricRequests))
	for _, kv := range requests.DataPoints[0].Attributes.ToSlice() {
		if string(kv.Key) == DimRequestID {
			t.Errorf("RecordCustom let %s through to a metric label", DimRequestID)
		}
	}

	// A nil instrument must be tolerated rather than panic on the request path.
	m.RecordCustom(context.Background(), nil, 1, nil)
}
