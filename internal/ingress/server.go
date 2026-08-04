// Package ingress terminates HTTP, authenticates the caller, and drives the
// pipeline (04-system-design §2.2, §2.8).
//
// Ingress does NOT understand model semantics — it does not know what a token
// is. It is the boundary that turns bytes into an authenticated request context.
package ingress

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
	"github.com/PrasanBora/llm-inference-gateway/internal/gateway"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
	"github.com/PrasanBora/llm-inference-gateway/internal/routing"
	"github.com/PrasanBora/llm-inference-gateway/internal/shed"

	"go.opentelemetry.io/otel/trace"
)

// Version is stamped into health responses; overridden at build time.
var Version = "dev"

// Server is the HTTP ingress.
type Server struct {
	snap     *config.Snapshot
	registry *provider.Registry
	authn    *auth.Authenticator
	log      *slog.Logger
	tel      *obs.Telemetry
	cache    *cache.Cache
	semantic *semantic.Cache
	meter    *cost.Meter
	shedder  *shed.Shedder
	limiter  *limiter.Limiter
	health   *degrade.Health
	exec     *reliability.Executor
	pipeline *gateway.Pipeline

	// ready gates /health/ready. Liveness and readiness are distinct: a live
	// process that is still warming or is draining must fail readiness without
	// being restarted (05 §4.4).
	ready func() bool
}

// NewServer builds the ingress.
//
// tel may be nil, in which case telemetry is a no-op. That is deliberate: tests
// and a bare `make run` must not require a collector, and 04 §2.9 forbids
// telemetry from being a hard dependency of the request path.
// Deps are the server's collaborators.
//
// A struct rather than a parameter list, and the reason is specific rather than
// stylistic: seven of these twelve are optional nils, so a positional call site
// is a column of bare `nil`s whose meaning is positional. One transposition
// between two same-typed optional dependencies compiles cleanly and silently
// disables the wrong subsystem — a class of bug that named fields make
// unexpressible.
type Deps struct {
	// Snapshot, Registry, Auth, and Log are required.
	Snapshot *config.Snapshot
	Registry *provider.Registry
	Auth     *auth.Authenticator
	Log      *slog.Logger

	// Telemetry may be nil, in which case it is a no-op. That is deliberate:
	// tests and a bare `make run` must not require a collector, and 04 §2.9
	// forbids telemetry from being a hard dependency of the request path.
	Telemetry *obs.Telemetry

	// Cache and Semantic are the two cache tiers. Either may be nil; a nil tier
	// is a pass-through, which is the removability property 04 §2.5 requires.
	Cache    *cache.Cache
	Semantic *semantic.Cache

	// Router is the policy router (08-routing-engine). Nil falls back to the
	// capability-only walk, so the routing policy is additive rather than a
	// migration — a deployment with no `routing:` block keeps what it had.
	Router *routing.Router

	// Meter is the cost subsystem (15-cost-tracking). Nil disables metering
	// entirely, which costs visibility and nothing else: metering OBSERVES and
	// never enforces (15 §7.1), so its absence must not change a single
	// request's outcome.
	Meter *cost.Meter

	// Shedder is self-preservation overload control (internal/shed). Nil
	// disables it, which is the behaviour every deployment had before it
	// existed: the process accepts work until it falls over.
	Shedder *shed.Shedder

	// Limiter, Health, and Executor are the admission, degradation, and
	// reliability layers. Each may be nil.
	Limiter  *limiter.Limiter
	Health   *degrade.Health
	Executor *reliability.Executor

	// Ready reports whether this instance should accept traffic. Required.
	Ready func() bool
}

// New builds the gateway server.
func New(d Deps) *Server {
	if d.Telemetry == nil {
		d.Telemetry = obs.Disabled()
	}
	return &Server{
		snap:     d.Snapshot,
		registry: d.Registry,
		authn:    d.Auth,
		log:      d.Log,
		tel:      d.Telemetry,
		cache:    d.Cache,
		semantic: d.Semantic,
		meter:    d.Meter,
		shedder:  d.Shedder,
		limiter:  d.Limiter,
		health:   d.Health,
		exec:     d.Executor,
		ready:    d.Ready,

		// Stage order is the pipeline of 04 §2.1. The cache sits between
		// normalization and routing: it needs the canonical form to derive a
		// key, and it must run before routing so a hit skips the routing
		// decision and the provider call entirely.
		pipeline: gateway.NewPipeline(
			// Classification runs before the limiter, which is the first thing
			// that consumes the workload class.
			gateway.ClassifyStage(d.Snapshot),
			// The limiter is next: 09 §1 requires rejection be cheaper than
			// admission, so a shed request must not pay for cache-key
			// derivation, routing, or a provider socket.
			gateway.LimiterStage(d.Limiter),
			gateway.NormalizeStage(),
			gateway.CacheStage(d.Cache, d.Semantic, d.Snapshot),
			gateway.RoutingStage(d.Snapshot, d.Registry, d.Router),
			// ADR-0016 phase 2, immediately after routing: the first moment the
			// right tokenizer is knowable, and still before the provider call.
			gateway.RefineReservationStage(d.Registry, d.Limiter),
			gateway.ProviderStage(d.Registry, d.Executor),
		),
	}
}

// Handler returns the routed, middleware-wrapped handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Operational endpoints are deliberately unauthenticated: a readiness probe
	// that needs a credential is a readiness probe that fails for the wrong
	// reason. They expose no tenant data.
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /health/ready", s.handleReady)

	// The versioned contract surface (05 §2.2). The major version is in the
	// path and changes only on a breaking change.
	mux.Handle("GET /v1/models", s.authenticated(s.handleModels))
	mux.Handle("POST /v1/chat/completions", s.authenticated(s.handleChatCompletions))

	// ServeMux answers an unmatched path or method with a plain-text body, which
	// would be the one place in this gateway where an error is not the canonical
	// envelope. 05 §8.1 says every error on every endpoint, and a caller's
	// error handling should not need a special case for "the path was wrong".
	return s.withRequestContext(canonicalNotFound(mux))
}

// headerRequestID is the correlation header, read on the way in and written on
// the way out.
const headerRequestID = "X-Request-Id"

// maxRequestIDLen bounds an adopted correlation id.
const maxRequestIDLen = 128

// sanitizeRequestID accepts a caller-supplied correlation id, or returns empty.
//
// The charset is deliberately narrow — the id is echoed into logs, spans, and
// metering records, so anything that could be mistaken for structure in those
// formats is refused rather than escaped. Refusing is cheap here and escaping
// would have to be correct in every sink forever.
func sanitizeRequestID(v string) string {
	if v == "" || len(v) > maxRequestIDLen {
		return ""
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.' || c == ':':
		default:
			return ""
		}
	}
	return v
}

// canonicalNotFound renders an unmatched route as the canonical error envelope.
//
// It probes the mux rather than duplicating its routing table: Handler reports
// whether a pattern matched, so this cannot drift out of step with the routes
// registered above.
func canonicalNotFound(mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, pattern := mux.Handler(r); pattern != "" {
			mux.ServeHTTP(w, r)
			return
		}
		writeError(w, r, canonical.Newf(canonical.CodeInvalidRequest,
			"no route for %s %s", r.Method, r.URL.Path))
	})
}

// withRequestContext assigns a request id, attaches a scoped logger, and
// converts a panic into a typed internal error rather than a dropped connection.
func (s *Server) withRequestContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A caller-supplied correlation id is ADOPTED rather than replaced
		// (05 §2.5). A caller who already has a trace id for this operation
		// should be able to find the gateway's view of it under the same id,
		// instead of having to join two identifier spaces after the fact.
		//
		// It is bounded and character-checked before use, because it is
		// caller-controlled and it lands in every log line, every span, and
		// every metering record. An unbounded id is a log-injection vector and
		// an unbounded metric label; a rejected one silently becomes a
		// gateway-generated id rather than failing the request, since a
		// malformed correlation id is not a reason to refuse to serve.
		requestID := sanitizeRequestID(r.Header.Get(headerRequestID))
		if requestID == "" {
			requestID = obs.NewRequestID()
		}

		log := s.log.With(
			"request_id", requestID,
			"method", r.Method,
			"path", r.URL.Path,
		)

		ctx := obs.WithRequestID(r.Context(), requestID)
		ctx = obs.WithLogger(ctx, log)

		// The root span for this request. It extracts an inbound W3C
		// traceparent, so a caller that is already tracing sees the gateway as
		// part of their trace rather than as an opaque hop (13 §5.2).
		ctx, span := obs.StartRequestSpan(ctx, r.Header)
		defer span.End()

		r = r.WithContext(ctx)

		// Echo the correlation id even on failures, so a caller can always cite
		// it in a support ticket.
		w.Header().Set(headerRequestID, requestID)

		defer func() {
			if rec := recover(); rec != nil {
				log.Error("panic serving request", "panic", rec)
				writeError(w, r, canonical.Newf(canonical.CodeInternal,
					"an unexpected internal error occurred"))
			}
		}()

		next.ServeHTTP(w, r)
	})
}

// authenticated resolves the credential to a principal before the handler runs.
//
// After this point every stage may assume authentication succeeded and never
// re-checks the credential (04 §2.2).
func (s *Server) authenticated(next func(http.ResponseWriter, *http.Request, auth.Principal)) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		principal, err := s.authn.Authenticate(r.Header.Get("Authorization"))
		if err != nil {
			// Log the rejection WITHOUT the credential. The header value never
			// reaches the logger (14 §6).
			obs.Logger(r.Context()).Info("authentication rejected")

			// Count it. A rejected request is still a request, and an auth
			// failure spike is exactly the signal an operator needs to see —
			// recording only requests that got past the door would hide it.
			// No principal exists yet, so the dimensions carry none.
			s.tel.Metrics.RecordRequest(r.Context(), obs.Dimensions{
				RequestID:  obs.RequestID(r.Context()),
				StatusCode: obs.StatusCodeFor(err),
				ErrorCode:  string(err.Code),
			}, obs.Latency{})

			writeError(w, r, err)
			return
		}

		// Overload control, as early as the principal allows.
		//
		// It sits AFTER auth and before everything else, and both halves of that
		// are deliberate. After, because an unauthenticated request must not be
		// able to consume an in-flight slot — that would make shedding a denial-
		// of-service amplifier rather than a defence. Before the body read,
		// because a shed request should cost as close to nothing as the
		// contract permits, which is 09 §1's argument applied one stage over.
		//
		// The class comes from the principal alone. Classification also keys on
		// the logical model, which is not known until the body is parsed — and
		// paying that parse to decide whether to shed would defeat the point.
		// A principal-only class is the coarser of the two and the right one
		// here: priority ordering needs interactive-vs-batch, not per-model
		// precision.
		ticket, cerr := s.admit(r, principal)
		if cerr != nil {
			writeError(w, r, cerr)
			return
		}
		// Release is nil-safe, so this one line is correct whether or not a
		// shedder is configured. An in-flight gauge whose decrement is
		// conditional is a gauge that leaks on the path nobody tested.
		defer ticket.Release()

		// The principal is safe to log — it identifies the caller without being
		// the credential.
		ctx := obs.WithLogger(r.Context(), obs.Logger(r.Context()).With(
			"team", principal.Team,
			"product", principal.Product,
			"environment", principal.Environment,
			"key_id", principal.KeyID,
		))
		next(w, r.WithContext(ctx), principal)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	// Liveness: the process is running and can serve. It must NOT check
	// dependencies — a liveness probe that fails when Redis is down gets the
	// process killed for a fault it could have degraded through (04 §9).
	writeJSON(w, r, http.StatusOK, canonical.HealthResponse{
		Status:  "ok",
		Version: Version,
	})
}

// handleReady reports readiness, and the DEGRADED-is-still-READY rule.
//
// This distinction is the single wiring mistake that would invert the whole
// degradation ladder (ADR-0017 §4). A handler that returns 503 whenever the
// status is not "ok" turns every cache blip — a fail-open rung whose entire
// purpose is to keep serving — into an instance pulled out of the load
// balancer. The ladder would then AMPLIFY the faults it exists to absorb.
//
// So: `degraded` returns 200 and names the affected rungs; only a BLOCKED rung,
// a missing prerequisite, or draining returns 503.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	cfg := s.snap.Load()

	resp := canonical.HealthResponse{
		Status:  degrade.StatusOK,
		Version: Version,
		Checks:  map[string]string{},
	}
	blocked := false

	// The ladder's own view first, so its checks are visible even when a
	// prerequisite below also fails.
	if s.health != nil {
		rep := s.health.Report()
		resp.Status = rep.Status
		resp.Degradations = rep.Degradations()
		for k, v := range rep.Checks() {
			resp.Checks[k] = v
		}
		if !rep.Ready {
			blocked = true
		}
	}

	// Hard prerequisites. Without these the instance cannot serve at all, which
	// is blocked rather than degraded.
	if len(cfg.Models) == 0 {
		resp.Checks["config"] = "no logical models configured"
		blocked = true
	} else {
		resp.Checks["config"] = "ok"
		resp.Checks["policy_version"] = strconv.FormatInt(cfg.Version, 10)
	}

	if len(s.registry.All()) == 0 {
		resp.Checks["providers"] = "no provider adapters registered"
		blocked = true
	} else {
		resp.Checks["providers"] = "ok"
	}

	if s.ready != nil && !s.ready() {
		resp.Checks["lifecycle"] = "draining"
		blocked = true
	}

	if blocked {
		resp.Status = degrade.StatusUnavailable
		writeJSON(w, r, http.StatusServiceUnavailable, resp)
		return
	}
	writeJSON(w, r, http.StatusOK, resp)
}

// handleModels implements capability discovery (05 §4.3).
//
// It reports LOGICAL models, not concrete ones — the whole point of the logical
// layer is that callers never learn which vendor backs a model.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request, _ auth.Principal) {
	cfg := s.snap.Load()

	out := canonical.ModelsResponse{Object: "list", Data: []canonical.ModelInfo{}}

	for name, m := range cfg.Models {
		info := canonical.ModelInfo{
			ID:          name,
			Object:      "model",
			Description: m.Description,
			Status:      m.Status,
			SunsetDate:  m.SunsetDate,
		}
		if info.Status == "" {
			info.Status = "active"
		}

		// A logical model advertises the INTERSECTION of its candidates'
		// capabilities. Advertising the union would be a promise the failover
		// path cannot keep: a request relying on a union-only capability would
		// break the moment it landed on the candidate lacking it.
		var intersect map[canonical.Capability]bool
		for _, cand := range m.Candidates {
			mc, ok := s.registry.Capabilities(cand.Provider, cand.Model)
			if !ok {
				continue
			}
			if intersect == nil {
				intersect = map[canonical.Capability]bool{}
				for k, v := range mc.Capabilities {
					intersect[k] = v
				}
				info.MaxContext = mc.MaxContextTokens
				info.MaxOutput = mc.MaxOutputTokens
			} else {
				for k := range intersect {
					if !mc.Capabilities[k] {
						intersect[k] = false
					}
				}
				if mc.MaxContextTokens < info.MaxContext {
					info.MaxContext = mc.MaxContextTokens
				}
				if mc.MaxOutputTokens < info.MaxOutput {
					info.MaxOutput = mc.MaxOutputTokens
				}
			}
		}

		info.Capabilities = canonical.ModelCapabilities{Capabilities: intersect}.List()
		out.Data = append(out.Data, info)
	}

	writeJSON(w, r, http.StatusOK, out)
}

// handleChatCompletions is the primary endpoint (05 §4.1).
func (s *Server) handleChatCompletions(w http.ResponseWriter, r *http.Request, principal auth.Principal) {
	cfg := s.snap.Load()
	now := time.Now()

	// Bound the body at the door. An oversized request is rejected before it
	// consumes any downstream budget (04 §2.2).
	r.Body = http.MaxBytesReader(w, r.Body, cfg.Server.MaxRequestBytes)

	// Read the body ourselves so its SIZE is known before the pipeline runs —
	// that length is what the limiter's coarse gate estimates from (ADR-0016
	// phase 1), since pre-routing there is no provider tokenizer to use.
	body, readErr := io.ReadAll(r.Body)
	if readErr != nil {
		var maxErr *http.MaxBytesError
		if errors.As(readErr, &maxErr) {
			writeError(w, r, canonical.Newf(canonical.CodeInvalidRequest,
				"request body exceeds the %d byte limit", cfg.Server.MaxRequestBytes))
			return
		}
		writeError(w, r, canonical.Wrap(canonical.CodeInvalidRequest, readErr,
			"could not read the request body"))
		return
	}

	var req canonical.Request
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, r, canonical.Newf(canonical.CodeInvalidRequest,
				"request body exceeds the %d byte limit", cfg.Server.MaxRequestBytes))
			return
		}
		writeError(w, r, canonical.Wrap(canonical.CodeInvalidRequest, err,
			"request body is not valid JSON for this endpoint"))
		return
	}

	// The absolute deadline is set once, here, and bounds the whole request
	// including every attempt (ADR-0012). Streaming gets its own, longer
	// budget because a legitimate generation can run for minutes.
	timeout := cfg.Server.RequestTimeout
	if req.Stream {
		timeout = cfg.Server.StreamTimeouts.TotalDuration
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	requestID := obs.RequestID(ctx)
	c := gateway.NewCtx(requestID, now, now.Add(timeout))
	c.Principal = principal
	c.Canonical = &req
	c.Stream = req.Stream
	c.RawBodyBytes = len(body)

	// The metering ledger is created here, before the pipeline, because its
	// two required inputs — the principal and the request id — are known here
	// and because a record must exist for a request that fails in the FIRST
	// stage. Creating it later would silently exclude the cheapest-to-fail
	// requests from the cost picture, which is the population most likely to be
	// anomalous (15 §2.2).
	if s.meter != nil {
		c.Ledger = s.meter.Ledger(cost.LedgerOptions{
			RequestID:     requestID,
			Principal:     cost.FromAuth(principal, s.meter.Org),
			LogicalModel:  req.Model.Logical,
			PolicyVersion: cfg.Version,
		})
	}

	// Dimensions are seeded with what is known now and enriched at egress with
	// what only the pipeline can supply (which provider served, cache outcome,
	// whether failover happened).
	dims := obs.Dimensions{
		RequestID:    requestID,
		Streaming:    req.Stream,
		User:         req.User,
		ModelLogical: req.Model.Logical,
	}.WithPrincipal(principal)

	// In-flight gauge. The deferred close is what makes it a gauge rather than
	// a leak: every path out of this handler decrements it.
	defer s.tel.Metrics.BeginRequest(ctx, dims)()

	if err := s.pipeline.Run(ctx, c); err != nil {
		s.finishWithError(ctx, w, r, c, dims, err)
		return
	}

	if c.Stream {
		s.writeStream(ctx, w, r, c, dims, cfg)
		return
	}
	s.writeUnary(ctx, w, r, c, dims)
}

// recordOutcome enriches the dimensions with what the pipeline discovered and
// emits the terminal telemetry for one request.
//
// It must be called EXACTLY ONCE per request — RecordRequest emits the error
// counter itself when the status is not OK, so a second call double-counts.
func (s *Server) recordOutcome(
	ctx context.Context,
	c *gateway.Ctx,
	dims obs.Dimensions,
	meta canonical.GatewayMeta,
	err error,
) obs.Dimensions {
	dims.StatusCode = obs.StatusCodeFor(err)
	dims.CacheOutcome = c.Cache.Outcome
	if meta.ServedBy != nil {
		dims.Provider = meta.ServedBy.Provider
		dims.ProviderModel = meta.ServedBy.Model
		dims.Region = meta.ServedBy.Region
	}
	if meta.Failover != nil {
		dims.IsFailover = meta.Failover.Occurred
	}
	if n := len(meta.Attempts); n > 0 {
		dims.AttemptNumber = n - 1
	}
	if meta.Routing != nil {
		dims.RoutingStrategy = meta.Routing.Decision
	}
	if err != nil {
		dims.ErrorCode = string(canonical.AsError(err).Code)
	}

	obs.SetSpanDimensions(trace.SpanFromContext(ctx), dims)

	// Durations come from time.Duration, not from the millisecond fields in the
	// response. The contract reports integer milliseconds, and the p50 budget is
	// 3 ms — truncating there would put roughly a third of the promise inside
	// the measurement error, per the NFR-LAT note in test/latency.
	s.tel.Metrics.RecordRequest(ctx, dims, obs.Latency{
		Total:    time.Since(c.ReceivedAt),
		Upstream: time.Duration(c.UpstreamLatency()) * time.Millisecond,
	})
	return dims
}

func (s *Server) writeUnary(ctx context.Context, w http.ResponseWriter, r *http.Request, c *gateway.Ctx, dims obs.Dimensions) {
	if c.Response == nil {
		s.finishWithError(ctx, w, r, c, dims,
			canonical.Newf(canonical.CodeInternal, "pipeline produced no response"))
		return
	}

	c.Response.ID = c.RequestID
	c.Response.Gateway = c.GatewayMeta(time.Now())

	// The caller's own spend, on the caller's own response (05 §6.4). A cost
	// figure only FinOps can see answers the org's question and leaves the team
	// that incurred it none the wiser.
	if m, ok := gateway.CostSummary(c); ok {
		c.Response.Usage.EstimatedCost = m
	}
	s.recordOutcome(ctx, c, dims, c.Response.Gateway, nil)

	obs.Logger(ctx).Info("request completed",
		"stream", false,
		"prompt_tokens", c.Response.Usage.PromptTokens,
		"completion_tokens", c.Response.Usage.CompletionTokens,
		"finish_reason", string(c.Response.Choices[0].FinishReason),
		"upstream_ms", c.Response.Gateway.LatencyMS.Upstream,
		"total_ms", c.Response.Gateway.LatencyMS.Total,
		"gateway_overhead_ms", c.Response.Gateway.LatencyMS.Total-c.Response.Gateway.LatencyMS.Upstream,
		"policy_version", c.PolicySnapshotVersion,
	)

	applyLimitHeaders(w, c)
	writeJSON(w, r, http.StatusOK, c.Response)

	// Write-behind, strictly AFTER the caller is served: 04 §2.8 keeps the
	// cache write off the client's critical path, and WriteBehind detaches from
	// the request context so the write survives the request completing.
	if wb, ok := c.CacheWriteback.(*cache.Writeback); ok && wb != nil && s.cache != nil {
		s.cache.WriteBehind(context.WithoutCancel(ctx), wb, c.Response, c.Response.Gateway.ServedBy)
	}

	// Metering, strictly after the caller is served. Emission is async by
	// construction (15 §10.1) but even assembling the batch belongs here: the
	// response is already on the wire, so nothing below can add latency to it.
	s.finishMetering(ctx, c)

	// The semantic index is written from its OWN token, never inferred from the
	// exact one. The two gates disagree by design — the semantic floor is a
	// strict subset (07 §6) — so a response can be legitimately storable exactly
	// and ineligible semantically. Deriving one write from the other would index
	// requests the semantic gate refused.
	if wb, ok := c.SemanticWriteback.(*semantic.Writeback); ok && wb != nil && s.semantic != nil {
		s.semantic.WriteBehind(context.WithoutCancel(ctx), wb, c.Response, c.Response.Gateway.ServedBy)
	}

	// Settle the reservation against the provider-reported actual. Detached from
	// ctx because the caller has been served and the request context is about to
	// be cancelled — a reservation left unsettled would linger until its TTL
	// sweep and make this tenant look busier than it is.
	gateway.SettleLimiter(context.WithoutCancel(ctx), s.limiter, c, c.Response.Usage)
}

func (s *Server) writeStream(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	c *gateway.Ctx,
	dims obs.Dimensions,
	cfg *config.Config,
) {
	if c.StreamHandle == nil {
		s.finishWithError(ctx, w, r, c, dims,
			canonical.Newf(canonical.CodeInternal, "pipeline produced no stream"))
		return
	}

	applyLimitHeaders(w, c)

	sw, err := newSSEWriter(w, c.RequestID)
	if err != nil {
		_ = c.StreamHandle.Close()
		s.finishWithError(ctx, w, r, c, dims,
			canonical.Wrap(canonical.CodeInternal, err, "streaming is not supported by this server"))
		return
	}

	meta := c.GatewayMeta(time.Now())

	// Tee the stream into the cache on the way past. The capture IS a
	// provider.Stream, so the pump is unchanged: it accumulates as the pump
	// drives it, writes back only on a terminal `done`, and discards on error
	// or on a Close that arrives first — which is exactly the cancellation
	// signal, since the pump's Close is unconditional and deferred.
	//
	// One capture serves both tiers, and each tier's write is gated on its OWN
	// token. Two captures would accumulate the same stream twice; one capture
	// whose semantic write hung off the exact write-behind would let one verdict
	// govern two tiers that gate independently — and they do disagree, in the
	// direction "exact yes, semantic no" (a high-stakes request is the everyday
	// case).
	//
	// The condition admits the reverse case too, which today cannot happen: the
	// semantic floor runs the exact gate and narrows it, so a semantic token
	// without an exact one is unreachable. Encoding that subset relation here
	// would make this call site depend on a property that lives in floor.go and
	// could be relaxed there without anyone thinking to look here.
	stream := c.StreamHandle
	exactWB, _ := c.CacheWriteback.(*cache.Writeback)
	semWB, _ := c.SemanticWriteback.(*semantic.Writeback)
	if s.cache == nil {
		exactWB = nil
	}
	if s.semantic == nil {
		semWB = nil
	}
	if exactWB != nil || semWB != nil {
		var opts []cache.CaptureOption
		if semWB != nil {
			sem, servedBy := s.semantic, meta.ServedBy
			writeCtx := context.WithoutCancel(ctx)
			opts = append(opts, cache.OnAssembled(func(resp *canonical.Response) {
				sem.WriteBehind(writeCtx, semWB, resp, servedBy)
			}))
		}
		stream = cache.NewStreamCapture(
			context.WithoutCancel(ctx), stream, s.cache, exactWB, meta.ServedBy,
			c.Canonical.Model.Logical, opts...)
	}

	res := pumpStream(ctx, sw, stream, c, cfg.Server.StreamTimeouts, meta.ServedBy)

	// The history may have grown during the pump — failover before the first
	// byte happens inside the reliability stream — so it is re-read before any
	// terminal metadata is computed from it.
	gateway.RefreshStreamAttempts(c)

	// A stream's outcome is only known once the pump finishes, so its terminal
	// telemetry is recorded here rather than before the first byte.
	var streamErr error
	if res.Err != nil {
		streamErr = res.Err
	}
	s.recordOutcome(ctx, c, dims, c.GatewayMeta(time.Now()), streamErr)

	// The stream's metering attempt closes HERE, not in the stage that opened
	// it: only now is the true output count known, and only now is it known
	// whether the caller stayed to receive it (15 §3.3).
	gateway.CloseStreamMetering(c, res.Usage, res.FinishReason, res.Err)

	// A cancelled stream refunds the tail it never generated but keeps what it
	// did (05 §7.4); any other ending settles against the final usage.
	settleCtx := context.WithoutCancel(ctx)
	if res.FinishReason == canonical.FinishCancelled {
		gateway.CancelLimiter(settleCtx, s.limiter, c)
	} else {
		gateway.SettleLimiter(settleCtx, s.limiter, c, res.Usage)
	}

	s.finishMetering(ctx, c)

	logStreamOutcome(ctx, c, res)
}

// finishMetering stamps the request's metered figures and hands its records to
// the async emitter.
//
// Idempotent, because the paths that call it are not mutually exclusive in
// every failure mode: a stream that errors mid-flight runs the streaming egress
// AND may reach finishWithError. Emitting twice would double-count spend, which
// is a worse failure than emitting zero times — an undercount looks like a bug,
// an overcount looks like an invoice.
func (s *Server) finishMetering(ctx context.Context, c *gateway.Ctx) {
	if s.meter == nil || c.MeteringEmitted {
		return
	}
	c.MeteringEmitted = true
	gateway.StampAccounting(c)
	gateway.EmitCost(context.WithoutCancel(ctx), s.meter, c)
}

// finishWithError renders a pipeline failure as the canonical error envelope.
func (s *Server) finishWithError(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	c *gateway.Ctx,
	dims obs.Dimensions,
	err error,
) {
	ce := canonical.AsError(err).WithRequestID(c.RequestID)
	s.recordOutcome(ctx, c, dims, c.GatewayMeta(time.Now()), ce)
	applyLimitHeaders(w, c)

	// A failed request consumed no output tokens, but its reservation is real
	// and must be released — otherwise a provider outage would progressively
	// shed a tenant's own healthy traffic as unsettled reservations accumulate.
	gateway.CancelLimiter(context.WithoutCancel(ctx), s.limiter, c)

	// A failed request is still a metered request. An attempt that burned 400
	// tokens before timing out cost exactly that, and dropping its record here
	// would make outage spend invisible in the one period it matters most
	// (15 §2.1).
	s.finishMetering(ctx, c)

	// Log the full chain server-side — including the wrapped upstream cause,
	// which is deliberately absent from the response body (14 §6, §7).
	obs.Logger(ctx).Warn("request failed",
		"error_code", string(ce.Code),
		"http_status", ce.Status,
		"retryable", ce.Retryable,
		"cause", err.Error(),
		"policy_version", c.PolicySnapshotVersion,
	)

	writeError(w, r, ce)
}

// applyLimitHeaders writes the quota and budget headers onto a response.
//
// 05 §10 says "every response", and it means every one: a caller can only
// self-pace if the numbers arrive on the successes too. Headers that appeared
// only on a 429 would tell a caller they had hit the wall at the exact moment
// it stopped being useful to know — the whole point is to let them slow down
// BEFORE that.
//
// This must run before the first byte of the body, which on the streaming path
// means before the SSE writer flushes its own headers.
func applyLimitHeaders(w http.ResponseWriter, c *gateway.Ctx) {
	sig, ok := c.LimitSignal.(limiter.Signal)
	if !ok {
		return
	}
	sig.Apply(w.Header())
}

func writeJSON(w http.ResponseWriter, r *http.Request, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if r.Method == http.MethodHead {
		return
	}
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		obs.Logger(r.Context()).Debug("failed writing response body", "error", err.Error())
	}
}

func writeError(w http.ResponseWriter, r *http.Request, err *canonical.Error) {
	if err.RequestID == "" {
		err.RequestID = obs.RequestID(r.Context())
	}
	if err.Retryable && err.RetryAfterMS > 0 {
		w.Header().Set("Retry-After", retryAfterSeconds(err.RetryAfterMS))
	}
	writeJSON(w, r, err.Status, err.Envelope())
}

func retryAfterSeconds(ms int) string {
	secs := ms / 1000
	if secs < 1 {
		secs = 1
	}
	return itoa(secs)
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var buf [20]byte
	pos := len(buf)
	for i > 0 {
		pos--
		buf[pos] = byte('0' + i%10)
		i /= 10
	}
	return string(buf[pos:])
}

// admit asks the shedder whether this process can take another request.
//
// Returns a nil ticket and a nil error when no shedder is configured — the
// caller's deferred Release is nil-safe, so there is no branch at the call site.
func (s *Server) admit(r *http.Request, principal auth.Principal) (*shed.Ticket, *canonical.Error) {
	if s.shedder == nil {
		return nil, nil
	}

	class := s.snap.Load().Classification.Classify(principal, "").Class

	// A continuation — a request already receiving bytes — is never shed. There
	// is no such request at THIS point in the pipeline, since nothing has been
	// sent yet; the distinction exists so the shedder's priority ordering is
	// stated where it is read rather than implied by which call site is missing.
	attempt := shed.AttemptFirst

	dec := s.shedder.Admit(shed.Request{
		Class:      class,
		Attempt:    attempt,
		EnqueuedAt: time.Now(),
	})
	if dec.Admitted {
		return dec.Ticket, nil
	}

	obs.Logger(r.Context()).Warn("request shed",
		"reason", string(dec.Reason),
		"class", class,
		"in_flight", dec.Load.InFlight,
		"standing_delay_ms", dec.Load.StandingDelay.Milliseconds(),
	)
	return nil, dec.Err
}
