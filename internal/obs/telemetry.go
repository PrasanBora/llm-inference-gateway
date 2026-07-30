package obs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	semconv "go.opentelemetry.io/otel/semconv/v1.41.0"
)

// Config configures the OTel pipeline (ADR-0010).
//
// Every knob here exists because it protects the request path or the telemetry
// bill, the two things 13-observability spends its length on. There is no knob to
// make export synchronous, and there must never be: 04 §2.9 makes telemetry a
// non-blocking ambient service, and an option to change that would be an option
// to make a collector outage into a gateway outage.
type Config struct {
	// Enabled is the master switch. When false, Start returns a genuine no-op:
	// no exporter, no background goroutine, no attribute sets built. The gateway
	// runs fully without a collector and tests need no infrastructure.
	Enabled bool

	// ServiceName and ServiceVersion become resource attributes, which is how a
	// backend separates this deployment's signals from everything else.
	ServiceName    string
	ServiceVersion string

	// Environment maps to deployment.environment.name. It is a RESOURCE
	// attribute rather than a per-signal label because it is constant for the
	// process — paying for it on every data point would be waste.
	Environment string

	// Endpoint is the collector's OTLP/gRPC address (host:port).
	//
	// Empty means "let the SDK read OTEL_EXPORTER_OTLP_ENDPOINT", which is what
	// deploy/docker-compose.yaml already sets. Honoring the standard variable is
	// the point of ADR-0010: the backend is a deployment choice, and an operator
	// should not need a gateway config change to redirect telemetry.
	Endpoint string

	// Insecure disables TLS to the collector. True is right for a sidecar or a
	// compose network and wrong across a trust boundary.
	Insecure bool

	// TraceSampleRatio is the HEAD-based baseline of the hybrid sampling
	// strategy in 13 §5.3 — a low fraction of successful, fast requests, enough
	// for latency-distribution sanity and for exemplars. The always-sample rules
	// for errors, slow requests, and failovers are TAIL decisions and belong to
	// the collector, which is the only place that can see a completed request.
	TraceSampleRatio float64

	// MetricInterval is the periodic reader's export period. It bounds how stale
	// a dashboard can be, and it is also the granularity of the "hot tier" in
	// 13 §11.2.
	MetricInterval time.Duration

	// ExportTimeout bounds one export attempt. It never bounds a request —
	// export runs on the SDK's own goroutines — but an unbounded export against
	// a hung collector would pin a batch forever and stall the queue behind it.
	ExportTimeout time.Duration

	// BatchTimeout is how long the span processor accumulates before flushing.
	BatchTimeout time.Duration

	// MaxQueueSize is the span buffer. It IS the "buffer then drop" of 04 §9.3:
	// when it fills, spans are discarded and the request is served regardless.
	// Sizing it is a choice about how long a collector may be unreachable before
	// the trace record gaps, never about whether the gateway keeps serving.
	MaxQueueSize int

	// MaxExportBatchSize caps one OTLP payload.
	MaxExportBatchSize int

	// CardinalityLimit is the hard per-instrument series ceiling enforced inside
	// the metrics SDK — the third layer under the 13 §3.5 allowlist and the
	// collector's drop rules. The allowlist stops a label that should never
	// exist; this stops an ALLOWED label whose value set turns out to be wider
	// than estimated (a provider adding thirty model versions, say). Past the
	// ceiling the SDK folds datapoints into an overflow series rather than
	// growing without bound, so the failure mode is lost detail, not a bill.
	CardinalityLimit int
}

// DefaultConfig returns a configuration that is safe to run unattended.
//
// Telemetry defaults to DISABLED. That is deliberate: a default-on exporter
// pointed at nothing would have every test and every `go run` spawning
// background goroutines that retry a connection forever, and the first thing a
// contributor would learn about observability is how to turn it off.
func DefaultConfig() Config {
	return Config{
		Enabled:        false,
		ServiceName:    "llm-inference-gateway",
		ServiceVersion: "dev",

		// 13 §5.3 puts the head-based baseline at 1–5%. The top of that range is
		// the right default for a system whose trace value is concentrated in
		// tail-sampled outliers the collector keeps anyway.
		TraceSampleRatio: 0.05,

		// Matches the collector's own 5s batch timeout in
		// deploy/otel-collector.yaml, so neither side is the bottleneck.
		MetricInterval:     10 * time.Second,
		ExportTimeout:      5 * time.Second,
		BatchTimeout:       5 * time.Second,
		MaxQueueSize:       2048,
		MaxExportBatchSize: 512,
		CardinalityLimit:   2000,
	}
}

// withDefaults fills unset fields so a partially-populated Config cannot produce
// a pathological pipeline (a zero export interval, an unbounded queue).
func (c Config) withDefaults() Config {
	d := DefaultConfig()
	if c.ServiceName == "" {
		c.ServiceName = d.ServiceName
	}
	if c.ServiceVersion == "" {
		c.ServiceVersion = d.ServiceVersion
	}
	if c.TraceSampleRatio <= 0 {
		c.TraceSampleRatio = d.TraceSampleRatio
	}
	if c.TraceSampleRatio > 1 {
		c.TraceSampleRatio = 1
	}
	if c.MetricInterval <= 0 {
		c.MetricInterval = d.MetricInterval
	}
	if c.ExportTimeout <= 0 {
		c.ExportTimeout = d.ExportTimeout
	}
	if c.BatchTimeout <= 0 {
		c.BatchTimeout = d.BatchTimeout
	}
	if c.MaxQueueSize <= 0 {
		c.MaxQueueSize = d.MaxQueueSize
	}
	if c.MaxExportBatchSize <= 0 {
		c.MaxExportBatchSize = d.MaxExportBatchSize
	}
	if c.CardinalityLimit == 0 {
		c.CardinalityLimit = d.CardinalityLimit
	}
	return c
}

// Telemetry is the process-wide telemetry handle: one thing to construct at
// startup and one thing to shut down at exit.
//
// It is NOT passed down the request path. Traces ride the context via the OTel
// global propagator and provider; metrics are recorded through Metrics, which the
// ingress layer holds. That keeps the stage signature in 04 §2.1 free of a
// telemetry parameter — the envelope instruments stages, stages do not
// instrument themselves.
type Telemetry struct {
	// Metrics is the RED recorder (13 §4.1). Never nil, and every method on it
	// is safe on a disabled or nil handle.
	Metrics *Metrics

	shutdown []namedShutdown
}

// namedShutdown pairs a provider's Shutdown with a label, so a failure to drain
// at exit says WHICH signal was lost rather than just that something failed.
type namedShutdown struct {
	name string
	fn   func(context.Context) error
}

// Start builds the tracer and meter providers and installs them globally.
//
// It returns quickly and it does not fail when the collector is unreachable. Both
// properties are load-bearing (04 §2.9): the OTLP gRPC clients connect lazily, so
// there is no dial on this path, and a dead collector must not be able to stop
// the gateway from booting. The only errors Start returns are configuration
// faults an operator can fix — a malformed endpoint, an unbuildable resource.
//
// When cfg.Enabled is false this is Disabled(): no exporter, no goroutine, no
// globals touched.
func Start(ctx context.Context, cfg Config, log *slog.Logger) (*Telemetry, error) {
	if !cfg.Enabled {
		return Disabled(), nil
	}
	cfg = cfg.withDefaults()
	if log == nil {
		log = slog.Default()
	}

	res, err := newResource(cfg)
	if err != nil {
		return nil, err
	}

	t := &Telemetry{Metrics: disabledMetrics()}

	mp, err := newMeterProvider(ctx, cfg, res)
	if err != nil {
		return nil, err
	}
	t.shutdown = append(t.shutdown, namedShutdown{"meter provider", mp.Shutdown})

	metrics, err := newMetrics(mp)
	if err != nil {
		// A failed instrument registration is a programming error in this
		// package, not an operator's problem, but it must still not take the
		// process down over telemetry. Unwind what we built and run blind.
		_ = mp.Shutdown(ctx)
		log.Warn("metric instruments could not be registered; metrics are disabled",
			"error", err.Error())
		return Disabled(), nil
	}
	t.Metrics = metrics

	tp, err := newTracerProvider(ctx, cfg, res)
	if err != nil {
		_ = mp.Shutdown(ctx)
		return nil, err
	}
	t.shutdown = append(t.shutdown, namedShutdown{"tracer provider", tp.Shutdown})

	// Order matters: the error handler counts drops on t.Metrics, so it is
	// installed only once t.Metrics is real.
	otel.SetErrorHandler(newErrorHandler(log, t.Metrics))

	otel.SetTextMapPropagator(defaultPropagator())
	otel.SetMeterProvider(mp)
	otel.SetTracerProvider(tp)

	log.Info("telemetry started",
		"endpoint", endpointForLog(cfg),
		"trace_sample_ratio", cfg.TraceSampleRatio,
		"metric_interval", cfg.MetricInterval.String(),
		"cardinality_limit", cfg.CardinalityLimit,
	)
	return t, nil
}

// Disabled returns a telemetry handle that does nothing at all.
//
// "Nothing" is literal: recording a metric returns before it builds an attribute
// set, and StartSpan yields a non-recording span from OTel's global default
// provider, which is already a no-op when nothing has been installed. This is the
// path tests take, and it is why no test in this repository needs a collector.
//
// It deliberately does NOT install noop providers globally. A library that
// clobbers process globals on the way to doing nothing is a library that breaks
// whoever configured them first.
func Disabled() *Telemetry {
	return &Telemetry{Metrics: disabledMetrics()}
}

// Shutdown flushes and stops every provider, in reverse construction order so
// spans drain before the exporter under them closes.
//
// It respects ctx. A hung collector must not hold the process open past its
// shutdown grace (04 §9.3, and cmd/gateway's ShutdownGrace), so the caller's
// deadline is what bounds the final flush — losing the last batch of telemetry is
// the correct trade against failing to exit.
func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil {
		return nil
	}
	var errs []error
	for i := len(t.shutdown) - 1; i >= 0; i-- {
		s := t.shutdown[i]
		if err := s.fn(ctx); err != nil {
			errs = append(errs, fmt.Errorf("shut down %s: %w", s.name, err))
		}
	}
	return errors.Join(errs...)
}

// defaultPropagator is the W3C trace-context support of 13 §5.2.
//
// TraceContext lets an inbound `traceparent` from a calling application continue
// into the gateway's trace, so a client-side trace and a gateway trace are ONE
// trace rather than two halves an operator has to correlate by timestamp. Baggage
// rides along because it is the standard way a caller labels a whole trace, and
// silently dropping a propagation the caller deliberately set up is worse than not
// supporting it.
func defaultPropagator() propagation.TextMapPropagator {
	return propagation.NewCompositeTextMapPropagator(
		propagation.TraceContext{},
		propagation.Baggage{},
	)
}

// newResource describes this process to the backend.
//
// Resource attributes are stated once per export rather than once per data
// point, which is why constant facts (service, version, environment, host) belong
// here and not in Dimensions.
func newResource(cfg Config) (*resource.Resource, error) {
	base := resource.NewWithAttributes(
		semconv.SchemaURL,
		semconv.ServiceName(cfg.ServiceName),
		semconv.ServiceVersion(cfg.ServiceVersion),
		semconv.DeploymentEnvironmentNameKey.String(cfg.Environment),
	)

	// Merge rather than replace: resource.Default() carries telemetry.sdk.* and
	// the process's host name, which is how an operator tells two replicas apart.
	merged, err := resource.Merge(resource.Default(), base)
	if err != nil {
		return nil, fmt.Errorf("build telemetry resource: %w", err)
	}
	return merged, nil
}

// endpointForLog names where telemetry is going, so a startup line answers "why
// is my backend empty?" without reading config and environment side by side.
func endpointForLog(cfg Config) string {
	if cfg.Endpoint != "" {
		return cfg.Endpoint
	}
	return "(from $OTEL_EXPORTER_OTLP_ENDPOINT)"
}

// newErrorHandler routes SDK-internal failures — failed exports, dropped
// batches — somewhere visible without letting them touch a request.
//
// 04 §9.3 requires the gap itself to be observable: "surfaced as a 'telemetry
// dropped' counter so the gap itself is visible". The counter is that surface.
// The log line is the backup, because when the telemetry pipeline is the thing
// that is broken, the counter describing it cannot be exported either — logs are
// the only channel that still works.
//
// It logs LOUDLY once and quietly thereafter. A dead collector produces an error
// every export interval, forever; at WARN that is a log flood that would bury the
// per-request records of 13 §6.1 under noise about the telemetry system.
func newErrorHandler(log *slog.Logger, m *Metrics) otel.ErrorHandler {
	var once sync.Once
	return otel.ErrorHandlerFunc(func(err error) {
		m.recordExportFailure(context.Background())
		once.Do(func() {
			log.Warn("telemetry export failed; telemetry is being buffered and dropped",
				"error", err.Error(),
				"impact", "none on request serving (04 §2.9); telemetry records will gap")
		})
		log.Debug("telemetry export failed", "error", err.Error())
	})
}
