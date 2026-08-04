package chaos_test

import (
	"context"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
)

// Rung three: telemetry (04 §9.3, §2.9, §5.7).
//
// 04 §2.9 states the rule this rung enforces as an absolute: "no ambient service
// is ever a synchronous dependency on the request's critical path." Telemetry is
// the one an implementation is most likely to violate by accident, because
// instrumenting a stage means calling INTO the telemetry system from the request
// path, and the distance between "record a datapoint on a non-blocking queue" and
// "await an export" is one line of well-intentioned code.
//
// The consequence of getting it wrong is the worst inversion in the ladder: the
// observability system, whose whole job is to describe an incident, becomes the
// cause of one. And it fails at exactly the wrong moment — a collector usually
// falls over because traffic spiked, so a gateway coupled to it would fail under
// the load it was built to survive.
//
// 04 §5.7 states the honest cost of the alternative, and it is the cost this rung
// accepts: "a telemetry outage produces a gap in the cost/usage record. That is
// preferable to that outage producing a gap in SERVICE."

// deadCollectorEndpoint returns a host:port that nothing is listening on.
//
// It binds an ephemeral port and immediately releases it, which is more reliable
// than picking a number: a hardcoded port might be in use by something else on a
// developer's machine, and a test that accidentally exported real telemetry
// somewhere would pass for the wrong reason.
func deadCollectorEndpoint(t *testing.T) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatalf("release the reserved port: %v", err)
	}
	return addr
}

// startTelemetryAgainstNothing builds a REAL OTel pipeline aimed at a dead
// collector.
//
// Real, not a stub, and that is the whole point of the test. obs.Disabled() — the
// handle every other suite in this repository uses — cannot fail, so a suite built
// on it proves only that a no-op does nothing. The properties under test here
// (lazy connect, background export, buffer-then-drop) live in the SDK
// configuration, and the only way to exercise them is to configure the SDK and
// take its collector away.
func startTelemetryAgainstNothing(t *testing.T) *obs.Telemetry {
	t.Helper()

	tel, err := obs.Start(context.Background(), obs.Config{
		Enabled:     true,
		ServiceName: "chaos",
		Endpoint:    deadCollectorEndpoint(t),
		Insecure:    true,

		// Sample everything, so no request can dodge the export path by luck.
		TraceSampleRatio: 1,

		// Aggressive intervals with a long export timeout, deliberately adversarial:
		// exports are attempted constantly and each attempt hangs for two seconds
		// against a dead endpoint. If any of that were on the request path — a
		// synchronous export, a flush under a lock, a bounded queue awaited rather
		// than dropped into — the latency assertion below would fail by a wide
		// margin rather than by a hair.
		MetricInterval: 20 * time.Millisecond,
		BatchTimeout:   20 * time.Millisecond,
		ExportTimeout:  2 * time.Second,

		// A deliberately tiny span buffer, so "buffer then drop" (04 §9.3) is
		// reached within a handful of requests instead of after thousands. The
		// design's own words: sizing this "is a choice about how long a collector
		// may be unreachable before the trace record gaps, never about whether the
		// gateway keeps serving."
		MaxQueueSize:       4,
		MaxExportBatchSize: 2,
	}, slog.New(slog.NewTextHandler(discardWriter{}, nil)))
	if err != nil {
		t.Fatalf("telemetry against a dead collector failed to START; a collector that "+
			"is down must not stop the gateway from booting (04 §2.9): %v", err)
	}

	t.Cleanup(func() {
		// A bounded shutdown, because 04 §9.3 makes the caller's deadline what
		// bounds the final flush: losing the last batch is the correct trade
		// against failing to exit. Against a dead collector the flush can only
		// fail, so the budget is short on purpose.
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		_ = tel.Shutdown(ctx)

		// obs.Start installs PROCESS globals, so a shut-down provider would
		// otherwise stay installed for every test that runs after this one. Putting
		// noop providers back is not the clobbering obs.Disabled refuses to do — it
		// is undoing this test's own side effect, so the suite has no ordering
		// dependency and a `-run` subset behaves the same as a full run.
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		otel.SetMeterProvider(metricnoop.NewMeterProvider())
	})
	return tel
}

type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// TestAnUnreachableTelemetryCollectorHasNoRequestPathImpact is 04 §2.9's
// prohibition, measured rather than argued.
//
// The three assertions are chosen so that no single broken implementation can
// satisfy all of them:
//
//   - Every request succeeds. A synchronous exporter that surfaced its error
//     would fail here.
//   - Every request stays FAST. A synchronous exporter that swallowed its error
//     would pass the first assertion and fail this one, because a dead endpoint
//     costs the full export timeout per attempt. This is the assertion that
//     catches the realistic bug, since nobody writes an exporter that returns its
//     error to the caller — they write one that blocks.
//   - Readiness stays 200 and never names telemetry. Telemetry is not a
//     dependency an instance may take itself out of service over; a gateway that
//     failed readiness because its collector was down would drain the fleet
//     during a monitoring outage, which is the precise moment the fleet needs to
//     stay up.
func TestAnUnreachableTelemetryCollectorHasNoRequestPathImpact(t *testing.T) {
	h := serve(t, withTelemetry(startTelemetryAgainstNothing(t)))

	// Enough requests to overrun the 4-span queue several times over, so the
	// buffer-then-drop path of 04 §9.3 is genuinely exercised rather than merely
	// configured.
	const requests = 30

	// One second is 500x the mock's own latency and still well under the
	// 2-second export timeout a synchronous exporter would pay per request. The
	// gap between those two numbers is what makes this a real discriminator
	// rather than a slow-machine tripwire.
	const ceiling = time.Second

	var slowest time.Duration
	for i := 0; i < requests; i++ {
		r := h.post(t, plainBody)
		mustServe(t, r, "an unreachable telemetry collector must never fail a request (04 §2.9)")

		if r.elapsed > slowest {
			slowest = r.elapsed
		}
		if r.elapsed > ceiling {
			t.Fatalf("request %d took %s against a dead collector; telemetry is on the "+
				"request path, which 04 §2.9 forbids — a collector outage would become a "+
				"gateway outage", i, r.elapsed.Round(time.Millisecond))
		}
	}
	t.Logf("slowest request against a dead collector: %s (ceiling %s, export timeout 2s)",
		slowest.Round(time.Millisecond), ceiling)

	if got := h.calls(); got != requests {
		t.Errorf("upstream calls = %d, want %d — requests were lost while the collector "+
			"was unreachable", got, requests)
	}

	status, body := h.ready(t)
	if status != http.StatusOK {
		t.Errorf("readiness = %d with only the telemetry collector down; a monitoring "+
			"outage must not drain the fleet", status)
	}
	if body.Status != "ok" {
		t.Errorf("readiness status = %q with only telemetry down, want ok — telemetry "+
			"describes requests, it does not decide them (04 §5.7)", body.Status)
	}
}

// TestAStreamSurvivesAnUnreachableTelemetryCollector covers the half of the
// request path with a different shape.
//
// A stream holds a connection open for the whole generation and emits telemetry at
// the END, from the pump's goroutine rather than the handler's (ingress.writeStream
// records the terminal outcome only once the pump finishes, because a stream's
// outcome is not known before then). That is a second, structurally different
// place for a blocking export to hide, and a unary-only test would not touch it.
//
// The assertion is the streaming contract itself, unchanged: exactly one terminal
// event and it is `done`. A dropped span must not become a truncated answer.
func TestAStreamSurvivesAnUnreachableTelemetryCollector(t *testing.T) {
	h := serve(t, withTelemetry(startTelemetryAgainstNothing(t)))

	const streamBody = `{"model":"chat-default","messages":[{"role":"user","content":"Hi"}],"stream":true}`

	start := time.Now()
	events := h.postStream(t, streamBody)
	elapsed := time.Since(start)

	text, terminals := assembleStream(t, events)

	if len(terminals) != 1 || terminals[0] != string(canonical.EventDone) {
		t.Fatalf("terminal events = %v, want exactly one done — a telemetry outage must "+
			"not change what the caller receives", terminals)
	}
	if text != h.primary.Text {
		t.Errorf("assembled stream = %q, want %q", text, h.primary.Text)
	}
	if elapsed > 2*time.Second {
		t.Errorf("the stream took %s against a dead collector; the terminal telemetry "+
			"emitted from the pump goroutine is blocking the response (04 §2.8, §9.3)",
			elapsed.Round(time.Millisecond))
	}
}
