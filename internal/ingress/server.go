// Package ingress terminates HTTP, authenticates the caller, and drives the
// pipeline (04-system-design §2.2, §2.8).
//
// Ingress does NOT understand model semantics — it does not know what a token
// is. It is the boundary that turns bytes into an authenticated request context.
package ingress

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/gateway"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// Version is stamped into health responses; overridden at build time.
var Version = "dev"

// Server is the HTTP ingress.
type Server struct {
	snap     *config.Snapshot
	registry *provider.Registry
	authn    *auth.Authenticator
	log      *slog.Logger
	pipeline *gateway.Pipeline

	// ready gates /health/ready. Liveness and readiness are distinct: a live
	// process that is still warming or is draining must fail readiness without
	// being restarted (05 §4.4).
	ready func() bool
}

// NewServer builds the ingress.
func NewServer(
	snap *config.Snapshot,
	registry *provider.Registry,
	authn *auth.Authenticator,
	log *slog.Logger,
	ready func() bool,
) *Server {
	return &Server{
		snap:     snap,
		registry: registry,
		authn:    authn,
		log:      log,
		ready:    ready,
		pipeline: gateway.NewPipeline(
			gateway.NormalizeStage(),
			gateway.RoutingStage(snap, registry),
			gateway.ProviderStage(registry),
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

	return s.withRequestContext(mux)
}

// withRequestContext assigns a request id, attaches a scoped logger, and
// converts a panic into a typed internal error rather than a dropped connection.
func (s *Server) withRequestContext(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestID := obs.NewRequestID()

		log := s.log.With(
			"request_id", requestID,
			"method", r.Method,
			"path", r.URL.Path,
		)

		ctx := obs.WithRequestID(r.Context(), requestID)
		ctx = obs.WithLogger(ctx, log)
		r = r.WithContext(ctx)

		// Echo the correlation id even on failures, so a caller can always cite
		// it in a support ticket.
		w.Header().Set("X-Request-Id", requestID)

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
			writeError(w, r, err)
			return
		}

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

func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	cfg := s.snap.Load()

	resp := canonical.HealthResponse{
		Status:  "ok",
		Version: Version,
		Checks:  map[string]string{},
	}

	if len(cfg.Models) == 0 {
		resp.Checks["config"] = "no logical models configured"
		resp.Status = "unavailable"
	} else {
		resp.Checks["config"] = "ok"
	}

	if len(s.registry.All()) == 0 {
		resp.Checks["providers"] = "no provider adapters registered"
		resp.Status = "unavailable"
	} else {
		resp.Checks["providers"] = "ok"
	}

	if s.ready != nil && !s.ready() {
		resp.Checks["lifecycle"] = "draining"
		resp.Status = "unavailable"
	}

	status := http.StatusOK
	if resp.Status != "ok" {
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, r, status, resp)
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

	var req canonical.Request
	dec := json.NewDecoder(r.Body)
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

	if err := s.pipeline.Run(ctx, c); err != nil {
		s.finishWithError(ctx, w, r, c, err)
		return
	}

	if c.Stream {
		s.writeStream(ctx, w, r, c, cfg)
		return
	}
	s.writeUnary(ctx, w, r, c)
}

func (s *Server) writeUnary(ctx context.Context, w http.ResponseWriter, r *http.Request, c *gateway.Ctx) {
	if c.Response == nil {
		s.finishWithError(ctx, w, r, c,
			canonical.Newf(canonical.CodeInternal, "pipeline produced no response"))
		return
	}

	c.Response.ID = c.RequestID
	c.Response.Gateway = c.GatewayMeta(time.Now())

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

	writeJSON(w, r, http.StatusOK, c.Response)
}

func (s *Server) writeStream(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	c *gateway.Ctx,
	cfg *config.Config,
) {
	if c.StreamHandle == nil {
		s.finishWithError(ctx, w, r, c,
			canonical.Newf(canonical.CodeInternal, "pipeline produced no stream"))
		return
	}

	sw, err := newSSEWriter(w, c.RequestID)
	if err != nil {
		_ = c.StreamHandle.Close()
		s.finishWithError(ctx, w, r, c,
			canonical.Wrap(canonical.CodeInternal, err, "streaming is not supported by this server"))
		return
	}

	meta := c.GatewayMeta(time.Now())
	res := pumpStream(ctx, sw, c.StreamHandle, c, cfg.Server.StreamTimeouts, meta.ServedBy)
	logStreamOutcome(ctx, c, res)
}

// finishWithError renders a pipeline failure as the canonical error envelope.
func (s *Server) finishWithError(
	ctx context.Context,
	w http.ResponseWriter,
	r *http.Request,
	c *gateway.Ctx,
	err error,
) {
	ce := canonical.AsError(err).WithRequestID(c.RequestID)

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
