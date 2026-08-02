// Package latency measures the gateway's own added latency against NFR-LAT.
//
// This exists because NFR-LAT-001 is unenforceable as prose. 01-problem-statement §11
// makes gateway overhead the standing gate that keeps every other outcome
// honest — "the gateway's own overhead must stay low enough that no team has a
// latency reason to route around it" — and 02-product-requirements §3.1 puts a
// number on it: ≤~3 ms p50 and ≤~15 ms p99 on a cache miss, excluding provider
// time.
//
// The measurement is only meaningful because 05 §6.4 makes the split visible:
// the response carries both `latency_ms.total` and `latency_ms.upstream`, so
// gateway overhead is total − upstream rather than an estimate.
//
// # On asserting an SLO in CI
//
// A shared CI runner cannot certify a single-digit-millisecond latency target —
// a noisy neighbour makes any tight assertion flaky, and a flaky gate gets
// muted, which is worse than no gate. So this test always MEASURES and REPORTS,
// and by default fails only on a gross regression (the NFR bound times
// ciSafetyFactor). Set LATENCY_GATE=1 on a quiet machine to assert the real
// NFR-LAT numbers — that is the run which actually closes the Phase 1 exit
// criterion.
package latency_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/ingress"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

const (
	devKey     = "glw_local_dev_key"
	devKeyHash = "1a183c2552fb6bdf85b058dae8cd87621bcd05e63ab74349125aaa63b3e2c438"

	// The NFR-LAT-001 envelope.
	targetP50 = 3 * time.Millisecond
	targetP99 = 15 * time.Millisecond

	// ciSafetyFactor is the multiplier applied when LATENCY_GATE is unset. It is
	// deliberately loose: the goal of the default run is to catch an order-of-
	// magnitude regression (a sync call added to the hot path, an accidental
	// O(n²), a lock convoy), not to certify the SLO.
	ciSafetyFactor = 6
)

func newGateway(t testing.TB) (*httptest.Server, *mockprovider.Server) {
	t.Helper()

	mock := mockprovider.New()
	// Zero chunk delay: we are measuring the gateway, not the provider. Any
	// provider-side delay lands in `upstream` and is subtracted out, but keeping
	// it at zero also keeps the run fast.
	mock.ChunkDelay = 0
	upstream := mock.Start()
	t.Cleanup(upstream.Close)

	cfg := config.Defaults()
	cfg.Providers = map[string]config.Provider{
		"anthropic": {Type: "anthropic", BaseURL: upstream.URL},
	}
	cfg.Models = map[string]config.Model{
		"chat-default": {
			Candidates: []config.Candidate{{Provider: "anthropic", Model: "claude-sonnet-5"}},
		},
	}

	srv := ingress.NewServer(
		config.NewSnapshot(cfg),
		provider.NewRegistry(anthropic.New(anthropic.WithBaseURL(upstream.URL))),
		auth.NewAuthenticator(auth.NewStaticStore([]auth.KeyRecord{{
			KeyHash: devKeyHash,
			Principal: auth.Principal{
				Team: "platform", Product: "latency", Environment: "test", KeyID: "bench",
			},
		}})),
		// Discard logs: writing them would measure the log sink, not the gateway.
		slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		// Telemetry off: instrumenting the measurement would measure the
		// instrumentation. 04 §2.9 requires it be free when disabled; the
		// obs tests assert that separately.
		nil,
		nil, // cache disabled: measuring the gateway, not the cache
		nil, // semantic tier: off
		nil, // limiter disabled: LimiterStage is a pass-through
		nil, // degradation ladder: none wired in tests
		nil, // reliability executor: single-attempt path
		func() bool { return true },
	)

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, mock
}

const unaryBody = `{"model":"chat-default","messages":[` +
	`{"role":"system","content":"You are a terse assistant."},` +
	`{"role":"user","content":"Summarize the following in one sentence: the quick brown fox jumps over the lazy dog."}` +
	`]}`

// TestGatewayAddedLatency measures the miss-path overhead of NFR-LAT-001.
func TestGatewayAddedLatency(t *testing.T) {
	ts, _ := newGateway(t)

	const (
		warmup      = 200
		iterations  = 2000
		concurrency = 16
	)

	client := ts.Client()
	// A shared, warm connection pool. Without this we would be measuring TCP
	// and TLS handshakes, which are the client's cost, not the gateway's.
	client.Transport = &http.Transport{
		MaxIdleConns:        concurrency * 2,
		MaxIdleConnsPerHost: concurrency * 2,
	}

	do := func() (added time.Duration, ok bool) {
		req, err := http.NewRequestWithContext(context.Background(),
			http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(unaryBody))
		if err != nil {
			return 0, false
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+devKey)

		resp, err := client.Do(req)
		if err != nil {
			return 0, false
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return 0, false
		}

		var body canonical.Response
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return 0, false
		}

		// The gateway's own overhead, per 05 §6.4. Using the response's own
		// accounting rather than wall-clock at the client keeps the client's
		// scheduling and the loopback out of the number.
		delta := body.Gateway.LatencyMS.Total - body.Gateway.LatencyMS.Upstream
		if delta < 0 {
			// Millisecond truncation on a sub-millisecond request can make
			// upstream round up past total. Clamp rather than discard, so a
			// fast request counts as fast instead of vanishing from the sample.
			delta = 0
		}
		return time.Duration(delta) * time.Millisecond, true
	}

	// Warm up: first-request costs (lazy init, connection setup, JIT-like
	// effects in the runtime's inlining caches) are real but are not what the
	// steady-state SLO describes.
	for i := 0; i < warmup; i++ {
		do()
	}

	samples := make([]time.Duration, 0, iterations)
	var mu sync.Mutex
	var failures int

	var wg sync.WaitGroup
	perWorker := iterations / concurrency
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]time.Duration, 0, perWorker)
			localFail := 0
			for i := 0; i < perWorker; i++ {
				d, ok := do()
				if !ok {
					localFail++
					continue
				}
				local = append(local, d)
			}
			mu.Lock()
			samples = append(samples, local...)
			failures += localFail
			mu.Unlock()
		}()
	}
	wg.Wait()

	if failures > 0 {
		t.Fatalf("%d/%d requests failed; a latency number over a failing "+
			"gateway is meaningless", failures, iterations)
	}
	if len(samples) == 0 {
		t.Fatal("no samples collected")
	}

	s := summarize(samples)
	report(t, "NFR-LAT-001 gateway added latency (miss path, unary)", s, len(samples), concurrency)
	assertBudget(t, "p50", s.p50, targetP50)
	assertBudget(t, "p99", s.p99, targetP99)
}

// TestStreamingTimeToFirstTokenOverhead measures NFR-LAT-004.
//
// For interactive workloads time-to-first-token IS the perceived latency, so
// the gateway must be transparent to it. This also guards the second half of
// NFR-LAT-004 — that the gateway must not buffer a stream into a non-streaming
// response — because a buffering implementation would show a TTFT close to the
// full generation time rather than close to the first upstream chunk.
func TestStreamingTimeToFirstTokenOverhead(t *testing.T) {
	ts, mock := newGateway(t)

	// A deliberate per-chunk delay so a buffering gateway is unmistakable: with
	// 20 words at 5ms, buffering would put TTFT near 100ms instead of near zero.
	mock.ChunkDelay = 5 * time.Millisecond
	mock.Text = strings.TrimSpace(strings.Repeat("token ", 20))

	const iterations = 100

	client := ts.Client()
	samples := make([]time.Duration, 0, iterations)

	body := `{"model":"chat-default","messages":[{"role":"user","content":"Hello"}],"stream":true}`

	for i := 0; i < iterations; i++ {
		req, err := http.NewRequestWithContext(context.Background(),
			http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(body))
		if err != nil {
			t.Fatalf("build request: %v", err)
		}
		req.Header.Set("Authorization", "Bearer "+devKey)

		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("request: %v", err)
		}

		// Read until the first `delta` event — that is the first token a caller
		// could actually render. The `open` event precedes it and does not
		// count, since it carries no content.
		var (
			ttft time.Duration
			buf  = make([]byte, 512)
			acc  strings.Builder
		)
		for {
			n, readErr := resp.Body.Read(buf)
			if n > 0 {
				acc.Write(buf[:n])
				if strings.Contains(acc.String(), "event: delta") {
					ttft = time.Since(start)
					break
				}
			}
			if readErr != nil {
				break
			}
		}
		// Drain and close so the connection returns to the pool rather than
		// being torn down, which would contaminate the next iteration.
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()

		if ttft == 0 {
			t.Fatal("no delta event observed; the stream produced no content")
		}
		samples = append(samples, ttft)
	}

	s := summarize(samples)
	report(t, "NFR-LAT-004 streaming time-to-first-token (includes one provider chunk)", s, len(samples), 1)

	// TTFT necessarily includes the provider's first chunk (5ms here), so the
	// budget is the NFR envelope plus that unavoidable upstream cost. The
	// assertion that matters is the buffering check below.
	assertBudget(t, "p99", s.p99-mock.ChunkDelay, targetP99)

	// The anti-buffering assertion. Full generation is ~20 × 5ms = 100ms; a
	// gateway that buffered the stream would land near that.
	if s.p99 > 60*time.Millisecond {
		t.Errorf("TTFT p99 = %v against a ~100ms full generation: the gateway "+
			"appears to be buffering the stream, which NFR-LAT-004 forbids", s.p99)
	}
}

type stats struct {
	min, p50, p90, p99, p999, max time.Duration
	mean                          time.Duration
}

func summarize(samples []time.Duration) stats {
	sorted := make([]time.Duration, len(samples))
	copy(sorted, samples)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })

	var total time.Duration
	for _, d := range sorted {
		total += d
	}

	return stats{
		min:  sorted[0],
		p50:  quantile(sorted, 0.50),
		p90:  quantile(sorted, 0.90),
		p99:  quantile(sorted, 0.99),
		p999: quantile(sorted, 0.999),
		max:  sorted[len(sorted)-1],
		mean: total / time.Duration(len(sorted)),
	}
}

// quantile uses nearest-rank on a sorted slice. With thousands of samples the
// difference from an interpolating estimator is far below the millisecond
// resolution the gateway reports, so the simpler definition is honest here.
func quantile(sorted []time.Duration, q float64) time.Duration {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(q * float64(len(sorted)-1))
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func report(t testing.TB, label string, s stats, n, concurrency int) {
	t.Helper()
	t.Logf("\n%s\n"+
		"  samples=%d concurrency=%d\n"+
		"  min=%v  mean=%v  p50=%v  p90=%v  p99=%v  p99.9=%v  max=%v\n"+
		"  budget: p50 ≤ %v, p99 ≤ %v%s",
		label, n, concurrency,
		s.min, s.mean, s.p50, s.p90, s.p99, s.p999, s.max,
		targetP50, targetP99, gateModeNote())
}

func gateModeNote() string {
	if strictGate() {
		return "  [STRICT: asserting NFR-LAT directly]"
	}
	return fmt.Sprintf("  [CI mode: asserting %d× the budget; set LATENCY_GATE=1 to assert NFR-LAT]",
		ciSafetyFactor)
}

func strictGate() bool { return os.Getenv("LATENCY_GATE") == "1" }

func assertBudget(t testing.TB, name string, measured, budget time.Duration) {
	t.Helper()
	limit := budget
	if !strictGate() {
		limit = budget * ciSafetyFactor
	}
	if measured > limit {
		t.Errorf("%s added latency = %v, exceeds %v (NFR-LAT budget %v)",
			name, measured, limit, budget)
	}
}

// BenchmarkUnaryMissPath gives a per-operation figure for `go test -bench`, so a
// regression can be bisected with benchstat rather than by eyeballing the
// percentile report above.
func BenchmarkUnaryMissPath(b *testing.B) {
	ts, _ := newGateway(b)
	client := ts.Client()

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			req, err := http.NewRequestWithContext(context.Background(),
				http.MethodPost, ts.URL+"/v1/chat/completions", strings.NewReader(unaryBody))
			if err != nil {
				b.Fatal(err)
			}
			req.Header.Set("Authorization", "Bearer "+devKey)
			resp, err := client.Do(req)
			if err != nil {
				b.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
	})
}
