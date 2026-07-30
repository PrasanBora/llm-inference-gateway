package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// NormalizeStage validates the canonical request (04 §2.4).
//
// This stage is PURE and in-process — it has no network dependency and
// therefore cannot be degraded by an external outage, only by a malformed
// request, which it rejects. Its failure mode is a validation failure, not an
// availability failure, which is why it sits on the fast in-memory path.
func NormalizeStage() Stage {
	return StageFunc{StageName: StageNormalize, Fn: func(_ context.Context, c *Ctx) error {
		r := c.Canonical
		if r == nil {
			return canonical.Newf(canonical.CodeInternal, "no canonical request on context")
		}
		if r.Model.IsZero() {
			return canonical.Newf(canonical.CodeInvalidRequest, "model is required")
		}
		if len(r.Messages) == 0 {
			return canonical.Newf(canonical.CodeInvalidRequest, "messages must not be empty")
		}
		for i, m := range r.Messages {
			switch m.Role {
			case canonical.RoleSystem, canonical.RoleUser, canonical.RoleAssistant, canonical.RoleTool:
			default:
				return canonical.Newf(canonical.CodeInvalidRequest,
					"messages[%d].role %q is not one of system, user, assistant, tool", i, m.Role)
			}
			if m.Role == canonical.RoleTool && m.ToolCallID == "" {
				return canonical.Newf(canonical.CodeInvalidRequest,
					"messages[%d] has role tool but no tool_call_id", i)
			}
		}
		if r.Temperature != nil && (*r.Temperature < 0 || *r.Temperature > 2) {
			return canonical.Newf(canonical.CodeInvalidRequest,
				"temperature must be within [0, 2]")
		}
		if r.TopP != nil && (*r.TopP < 0 || *r.TopP > 1) {
			return canonical.Newf(canonical.CodeInvalidRequest, "top_p must be within [0, 1]")
		}
		if r.MaxTokens != nil && *r.MaxTokens <= 0 {
			return canonical.Newf(canonical.CodeInvalidRequest, "max_tokens must be positive")
		}
		return nil
	}}
}

// RoutingStage resolves the logical target to an ORDERED candidate list
// (04 §2.6, 08-routing-engine §2).
//
// The router DECIDES; it does not CALL. Producing an ordered plan rather than a
// single pick is what makes failover a data-plane concern rather than a router
// re-entry.
//
// It is in-process and deterministic given its inputs — no network calls on the
// request path. Policy comes from the config snapshot (ADR-0014).
func RoutingStage(snap *config.Snapshot, reg *provider.Registry) Stage {
	return StageFunc{StageName: StageRouting, Fn: func(_ context.Context, c *Ctx) error {
		cfg := snap.Load()
		c.PolicySnapshotVersion = cfg.Version

		logical := c.Canonical.Model.Logical
		if logical == "" {
			// Capability-based selection resolves against the registry rather
			// than a named logical model. Full implementation is Phase 6;
			// until then an explicit rejection beats an arbitrary pick.
			return canonical.Newf(canonical.CodeCapabilityUnsupported,
				"capability-based model selection is not yet available; specify a logical model id")
		}

		m, ok := cfg.Models[logical]
		if !ok {
			return canonical.Newf(canonical.CodeInvalidRequest,
				"unknown model %q", logical)
		}

		// The candidate funnel (08 §2): all -> capable -> eligible -> ranked.
		// Phase 1 implements the capability filter; health and budget
		// eligibility arrive with the circuit breaker (Phase 3) and the
		// limiter (Phase 4).
		var capable []Candidate
		var missingAll []canonical.Capability

		for _, cand := range m.Candidates {
			mc, ok := reg.Capabilities(cand.Provider, cand.Model)
			if !ok {
				// A configured candidate whose adapter does not declare it.
				// Skipping rather than failing keeps one bad config entry from
				// taking down a logical model that has healthy alternatives.
				c.RecordDegradation(StageRouting, "unknown_candidate",
					cand.Provider+"/"+cand.Model)
				continue
			}
			if missing := canonical.Missing(mc, c.Canonical); len(missing) > 0 {
				missingAll = append(missingAll, missing...)
				continue
			}
			capable = append(capable, Candidate{
				Provider: cand.Provider,
				Model:    cand.Model,
				Region:   cand.Region,
				Reason:   "configured-order",
			})
		}

		if len(capable) == 0 {
			// Never silently downgrade past a policy constraint — an explicit,
			// typed error is the correct outcome (04 §2.6).
			if len(missingAll) > 0 {
				return canonical.Newf(canonical.CodeCapabilityUnsupported,
					"no candidate for model %q supports the required capabilities: %v",
					logical, dedupe(missingAll))
			}
			return canonical.Newf(canonical.CodeProviderUnavailable,
				"no viable route for model %q", logical)
		}

		c.Route = capable
		return nil
	}}
}

func dedupe(in []canonical.Capability) []canonical.Capability {
	seen := make(map[canonical.Capability]bool, len(in))
	out := make([]canonical.Capability, 0, len(in))
	for _, c := range in {
		if !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// CacheStage looks the request up before routing (04 §2.5, 07-cache-design).
//
// # Why it can never fail a request
//
// The cache is a PURE ACCELERATOR and always fails open. An unreachable store,
// a timeout, or a corrupt entry is a MISS, never an error — which is why
// cache.Lookup returns no error at all rather than one this stage might be
// tempted to propagate. A cache subsystem that could take down traffic would
// trade away the reliability it exists to buy cost reduction with.
//
// On a miss this stage leaves ctx untouched except for the recorded outcome, so
// routing sees exactly what it would see with the stage deleted. That is the
// removability property 04 §2.5 requires.
func CacheStage(c *cache.Cache, snap *config.Snapshot) Stage {
	return StageFunc{StageName: StageCache, Fn: func(ctx context.Context, gc *Ctx) error {
		if c == nil {
			return nil
		}

		cfg := snap.Load()

		res := c.Lookup(ctx, cache.LookupRequest{
			Principal: gc.Principal,
			Request:   gc.Canonical,
			// The model version fingerprints the candidate set behind the
			// logical model at this config version. A candidate change must
			// invalidate entries, or a rollback would serve answers from the
			// model it rolled back from (07 §8.2).
			ModelVersion: modelVersionFingerprint(cfg, gc.Canonical.Model.Logical),
		})

		gc.Cache = res.Outcome
		gc.CacheWriteback = res.Writeback

		if !res.Hit() {
			return nil
		}

		// A hit is indistinguishable to the caller except for lower latency and
		// the cache telemetry attribute. The originating model is carried
		// explicitly because there is no attempt to derive it from.
		if res.Entry != nil {
			gc.ServedByOverride = res.Entry.ServedBy
		}

		if gc.Stream {
			// Replay as a STREAM. A caller that asked for a stream gets one,
			// even though the cached artifact is a complete response — 07 §7
			// and 10 §8 make that the difference between a transparent cache
			// and one the caller can detect.
			gc.StreamHandle = cache.NewReplayStream(ctx, res.Entry, cache.ReplayOptions{})
		} else {
			gc.Response = res.Response
		}

		// Short-circuit straight to egress, skipping routing and the provider
		// call entirely — the whole point of the tier.
		return ShortCircuit("cache hit")
	}}
}

// modelVersionFingerprint derives a stable identity for the candidate set behind
// a logical model, so a routing-config change invalidates cached answers that
// the new configuration would not have produced.
func modelVersionFingerprint(cfg *config.Config, logical string) string {
	m, ok := cfg.Models[logical]
	if !ok {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "%d\x00", cfg.Version)
	for _, cand := range m.Candidates {
		// Length-framed, so that provider "a" + model "b" cannot collide with
		// provider "ab" + empty model.
		fmt.Fprintf(h, "%d:%s\x00%d:%s\x00%d:%s\x00",
			len(cand.Provider), cand.Provider,
			len(cand.Model), cand.Model,
			len(cand.Region), cand.Region)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

// ProviderStage executes the routing plan (04 §2.7).
//
// # Phase scope
//
// This is the attempt loop, and in Phase 1 it makes exactly ONE attempt against
// the first candidate. That is deliberate roadmap discipline, not an oversight:
// bounded retry with jittered backoff, circuit-breaker consultation, and the
// failover walk across candidates are Phase 3 (11-failover, 12-circuit-breaker),
// and the TODO is explicit that a phase must not absorb the next one's scope.
//
// The shape is built for that extension — the plan is already an ordered list,
// every attempt is already recorded on ctx.Attempts, and errors are already
// classified into the taxonomy the failover decision table keys on. Phase 3
// adds the loop around this body; nothing here has to change.
func ProviderStage(reg *provider.Registry) Stage {
	return StageFunc{StageName: StageProvider, Fn: func(ctx context.Context, c *Ctx) error {
		if len(c.Route) == 0 {
			return canonical.Newf(canonical.CodeInternal, "routing produced no candidates")
		}
		cand := c.Route[0]

		adapter, ok := reg.Adapter(cand.Provider)
		if !ok {
			return canonical.Newf(canonical.CodeInternal,
				"no adapter registered for provider %q", cand.Provider)
		}

		target := provider.Target{
			Provider: cand.Provider,
			Model:    cand.Model,
			Region:   cand.Region,
		}

		start := time.Now()

		if c.Stream {
			s, err := adapter.Stream(ctx, c.Canonical, target)
			if err != nil {
				c.RecordAttempt(failedAttempt(cand, start, err))
				return err
			}
			// The attempt is recorded as successful once the stream OPENS.
			// Whether the generation completes is a separate outcome carried by
			// the stream's own terminal event (10 §2.5) — conflating the two
			// would make every cancelled stream look like an upstream failure.
			c.RecordAttempt(canonical.Attempt{
				Provider:  cand.Provider,
				Model:     cand.Model,
				Region:    cand.Region,
				Outcome:   "success",
				LatencyMS: time.Since(start).Milliseconds(),
			})
			c.StreamHandle = s
			return nil
		}

		resp, err := adapter.Complete(ctx, c.Canonical, target)
		if err != nil {
			c.RecordAttempt(failedAttempt(cand, start, err))
			return err
		}

		c.RecordAttempt(canonical.Attempt{
			Provider:  cand.Provider,
			Model:     cand.Model,
			Region:    cand.Region,
			Outcome:   "success",
			LatencyMS: time.Since(start).Milliseconds(),
		})
		c.Response = resp
		return nil
	}}
}

func failedAttempt(cand Candidate, start time.Time, err error) canonical.Attempt {
	ce := canonical.AsError(err)
	return canonical.Attempt{
		Provider:   cand.Provider,
		Model:      cand.Model,
		Region:     cand.Region,
		Outcome:    "failed",
		ErrorClass: string(ce.Code),
		LatencyMS:  time.Since(start).Milliseconds(),
	}
}
