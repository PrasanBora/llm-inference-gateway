package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache"
	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/reliability"
	"github.com/PrasanBora/llm-inference-gateway/internal/routing"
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
func RoutingStage(snap *config.Snapshot, reg *provider.Registry, router *routing.Router) Stage {
	return StageFunc{StageName: StageRouting, Fn: func(_ context.Context, c *Ctx) error {
		cfg := snap.Load()
		c.PolicySnapshotVersion = cfg.Version

		// The intelligent router (08-routing-engine) when one is configured;
		// otherwise the capability-only walk below, which needs no policy
		// document and no live signal.
		//
		// Both paths produce the same thing — an ordered plan — so nothing
		// downstream branches on which one ran. That is what makes the routing
		// policy ADDITIVE rather than a migration: a deployment with no
		// `routing:` block keeps the behavior it had.
		if router != nil {
			return routeWithPolicy(c, router)
		}

		logical := c.Canonical.Model.Logical
		if logical == "" {
			// Capability-based selection resolves against the registry rather
			// than a named logical model. It needs the policy router above; an
			// explicit rejection beats an arbitrary pick.
			return canonical.Newf(canonical.CodeCapabilityUnsupported,
				"capability-based model selection requires a routing policy; "+
					"specify a logical model id")
		}

		m, ok := cfg.Models[logical]
		if !ok {
			return canonical.Newf(canonical.CodeInvalidRequest,
				"unknown model %q", logical)
		}

		// The candidate funnel (08 §2): all -> capable -> eligible -> ranked.
		// This path implements the capability filter and nothing else — no
		// health, no budget, no cost. It is the floor a deployment gets before
		// it writes a routing policy.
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

// routeWithPolicy runs the policy router and folds its decision onto the
// request context.
//
// The decision is carried WHOLE rather than reduced to a target list. The plan
// is what failover walks, but the funnel is what an operator reads when the
// answer is surprising, and 08 §10 is explicit that the funnel belongs on the
// success path too: "which capabilities cause the most exclusions" and "is this
// canary weight actually being honored" are questions about requests that
// SUCCEEDED, and a funnel emitted only on failure cannot answer either.
func routeWithPolicy(c *Ctx, router *routing.Router) error {
	d, err := router.Route(routing.Request{
		Canonical:      c.Canonical,
		Principal:      c.Principal,
		EstInputTokens: c.Accounting.EstInputTokens,
		BudgetSubject:  c.Principal.Team,
		RequestID:      c.RequestID,
	})
	if err != nil {
		return err
	}

	c.Decision = d
	c.Route = make([]Candidate, 0, len(d.Plan))
	for i := range d.Plan {
		p := &d.Plan[i]
		c.Route = append(c.Route, Candidate{
			Provider: p.Provider,
			Model:    p.Model,
			Region:   p.Region,
			Reason:   p.Reason,
		})
	}

	// A plan whose primary is reachable only through a degradation ladder means
	// no target could serve the request intact. That is a per-request
	// degradation event, not a silent downgrade (04 §9).
	if len(d.Plan) > 0 && d.Plan[0].Degraded {
		c.RecordDegradation(StageRouting, "degraded_route",
			"no candidate can serve this request unchanged")
	}
	for _, s := range d.Stale {
		c.RecordDegradation(StageRouting, "stale_signal", s.Signal)
	}
	return nil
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

// LimiterStage admits or sheds the request (04 §2.3, 09-rate-limiter).
//
// # Position, and one honest gap
//
// 09 §1 argues the limiter must precede normalization, cache, and routing
// because "rejection is only a defense if it happens before the thing being
// defended". This stage is therefore FIRST in the chain, and a shed request
// costs one identity resolution plus one store round trip — no cache key, no
// routing decision, no provider socket.
//
// The gap worth stating plainly: ingress decodes the JSON body before the
// pipeline runs, so a shed request has already paid that decode. Closing it
// means moving admission ahead of the body read, which is the ingress
// admission-control work in Phase 7 — not something to fake here. The bound
// that limits the damage today is the MaxRequestBytes reader in ingress.
//
// # What it reserves against
//
// A coarse, provider-agnostic estimate derived from body size — ADR-0016
// phase 1. That ADR exists because two design docs contradicted each other on
// whether estimation precedes or follows routing; the resolution is that this
// gate is CONSERVATIVE (it may decline to reject, but never admits what the
// authoritative post-routing check would refuse), and the precise reservation
// against the target's own tokenizer is phase 2. Phase 2 is not yet
// implemented, so today a hard cost ceiling is enforced against the coarse
// figure alone — recorded here because it is a real limitation, not a detail.
// ClassifyStage assigns the operator-declared properties of the request that the
// request itself cannot express (see package classify).
//
// It runs FIRST — ahead of the limiter — because the limiter is the first thing
// that consumes the class, to select a partitioned capacity share. A class
// computed later would be a class the admission decision could not use.
//
// It makes no network call and touches no shared state: it is a table walk over
// the config snapshot. It is a stage anyway rather than a line in the handler
// because that puts its verdict in the span ledger, where "why did this request
// get this class?" is answerable from a trace rather than by re-deriving the
// table by hand.
func ClassifyStage(snap *config.Snapshot) Stage {
	return StageFunc{StageName: StageClassify, Fn: func(_ context.Context, c *Ctx) error {
		var logical string
		if c.Canonical != nil {
			logical = c.Canonical.Model.Logical
		}
		c.Classification = snap.Load().Classification.Classify(c.Principal, logical)
		return nil
	}}
}

func LimiterStage(lim *limiter.Limiter) Stage {
	return StageFunc{StageName: StageLimiter, Fn: func(ctx context.Context, c *Ctx) error {
		if lim == nil {
			return nil
		}

		req := limiter.Request{
			RequestID: c.RequestID,
			Principal: c.Principal,
			Stream:    c.Stream,
			// The workload class selects among class-scoped bounds (09 §9.1).
			// It comes from ClassifyStage rather than from the body, so a caller
			// cannot name the capacity share they draw on.
			Class:          c.Classification.Class,
			EstInputTokens: lim.Policy().EstimateInputTokens(c.RawBodyBytes),
		}
		// The model hint and max_tokens are read from the canonical form when it
		// is available. They are hints: per ADR-0016 the gate must not depend on
		// them, because pre-routing there is no guarantee of which concrete
		// model answers.
		if c.Canonical != nil {
			req.ModelHint = c.Canonical.Model.Logical
			if c.Canonical.MaxTokens != nil {
				req.MaxTokens = *c.Canonical.MaxTokens
			}
		}

		dec := lim.Reserve(ctx, req)

		// Every fail-open / fail-closed choice the limiter made is recorded on
		// the request, so ADR-0013's posture is observable after the fact rather
		// than inferred from a log (04 §3, §9).
		for _, d := range dec.Degradations {
			c.RecordDegradation(StageLimiter, d.Kind, d.Reason)
		}
		c.LimitSignal = dec.Signal

		if !dec.Admitted {
			if dec.Err != nil {
				return dec.Err
			}
			return canonical.Newf(canonical.CodeRateLimited, "request was not admitted")
		}

		c.Reservation = dec.Reservation
		if dec.Reservation != nil {
			c.Accounting.ReservationID = dec.Reservation.ID
		}
		c.Accounting.EstInputTokens = req.EstInputTokens
		return nil
	}}
}

// SettleLimiter reconciles the reservation against the provider-reported actual
// (ADR-0006's settle step, ADR-0016 phase 3).
//
// Called from egress on every path that consumed a reservation. Failing to call
// it leaks the reservation until its TTL sweep, which would make a tenant look
// busier than it is and shed traffic it should have admitted.
func SettleLimiter(ctx context.Context, lim *limiter.Limiter, c *Ctx, usage canonical.Usage) {
	res, ok := c.Reservation.(*limiter.Reservation)
	if !ok || res == nil || lim == nil {
		return
	}

	// Tokens come from the usage the provider reported. The COST, when metering
	// produced one, comes from the ledger rather than from a second computation
	// here — 15 §7.2 and 13 §7.1 want the figure the limiter settles against,
	// the figure on the dashboard, and the figure finance reconciles to be one
	// number computed once. Two independent computations of a request's cost is
	// not redundancy; it is a guarantee that two systems eventually disagree
	// and nobody can say which is right.
	u := limiter.Usage{
		InputTokens:  usage.PromptTokens,
		OutputTokens: usage.CompletionTokens,
	}
	if st, ok := CostSettlement(c); ok {
		// Both types count 10^-8 of one currency unit, so this is a change of
		// name and not of scale. Asserting that here rather than dividing by a
		// magic factor is deliberate: a scale mismatch between the meter and
		// the budget enforcer would be a silent 100x over- or under-charge, and
		// the compiler is a better place to catch it than an invoice.
		mc := limiter.MicroCents(st.ActualCost)
		u.Cost = &mc
	}
	_, _ = lim.Settle(ctx, res, u)
}

// CancelLimiter refunds the untouched tail of a reservation when a stream is
// abandoned.
//
// It charges what was generated and refunds what was not — cancellation stops
// further spend but does not make already-generated tokens free (05 §7.4).
func CancelLimiter(ctx context.Context, lim *limiter.Limiter, c *Ctx) {
	res, ok := c.Reservation.(*limiter.Reservation)
	if !ok || res == nil || lim == nil {
		return
	}
	_, _ = lim.Cancel(ctx, res)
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
func CacheStage(c *cache.Cache, sem *semantic.Cache, snap *config.Snapshot) Stage {
	return StageFunc{StageName: StageCache, Fn: func(ctx context.Context, gc *Ctx) error {
		if c == nil {
			return nil
		}

		cfg := snap.Load()

		// The model version fingerprints the candidate set behind the logical
		// model at this config version. A candidate change must invalidate
		// entries, or a rollback would serve answers from the model it rolled
		// back from (07 §8.2).
		modelVersion := modelVersionFingerprint(cfg, gc.Canonical.Model.Logical)

		// The floor inputs come from policy, not from the request: they are
		// properties of the CONTENT and of the workload, which a caller may
		// neither assert nor clear on their end user's behalf (07 §6.3).
		res := c.Lookup(ctx, cache.LookupRequest{
			Principal:         gc.Principal,
			Request:           gc.Canonical,
			ModelVersion:      modelVersion,
			RequiresFreshness: gc.Classification.RequiresFreshness,
			NonPersistable:    gc.Classification.NonPersistable,
			MaxStaleness:      gc.Classification.MaxStaleness,
		})

		gc.Cache = res.Outcome
		gc.CacheWriteback = res.Writeback

		// A fail-open store outage is rung one, and 04 §9 requires every
		// degradation to reach the request record — silent means unalarmed, not
		// unrecorded.
		for _, d := range res.Degradations {
			gc.RecordDegradation(StageCache, d.Kind, d.Reason)
		}

		if res.Hit() {
			return serveFromCache(ctx, gc, res.Entry, res.Response, "exact")
		}

		// EXACT FIRST, SEMANTIC SECOND — never the reverse, and never in
		// parallel. The exact tier asserts an IDENTITY and is free; the semantic
		// tier asserts a SIMILARITY and costs an embedding round trip. Consulting
		// the expensive, probabilistic tier for a question the free, exact tier
		// can answer would pay latency to be less certain (07 §5, ADR-0007).
		if sem == nil {
			return nil
		}

		sres := sem.Lookup(ctx, semantic.LookupRequest{
			Principal:    gc.Principal,
			Request:      gc.Canonical,
			Exact:        res,
			ExactPolicy:  c.Policy(),
			ModelVersion: modelVersion,

			RequiresFreshness: gc.Classification.RequiresFreshness,
			NonPersistable:    gc.Classification.NonPersistable,
			MaxStaleness:      gc.Classification.MaxStaleness,

			// HighStakes and Class gate this tier and only this tier. An
			// unclassified request is refused here by the tier's own rule —
			// which is why an unwired ClassifyStage leaves the semantic cache
			// inert rather than leaving it permissive.
			HighStakes: gc.Classification.HighStakes,
			Class:      gc.Classification.Class,
		})

		// The semantic outcome supersedes the exact miss only when it has
		// something to say; an ineligible or missed semantic lookup must leave
		// the exact tier's recorded outcome intact.
		if sres.Outcome.Outcome != "" {
			gc.Cache = sres.Outcome
		}
		if sres.Writeback != nil {
			gc.SemanticWriteback = sres.Writeback
		}

		if !sres.Hit() {
			return nil
		}
		return serveFromCache(ctx, gc, sres.Entry, sres.Response, "semantic")
	}}
}

// serveFromCache short-circuits the pipeline with a cached answer.
//
// Skipping routing and the provider call entirely is the whole point of the
// tier; a hit that still consulted the router would have paid for the decision
// it did not use.
func serveFromCache(
	ctx context.Context,
	gc *Ctx,
	entry *cache.Entry,
	resp *canonical.Response,
	tier string,
) error {
	// A hit is indistinguishable to the caller except for lower latency and the
	// cache telemetry attribute. The originating model is carried explicitly
	// because there is no attempt to derive it from (10 §8.2).
	if entry != nil {
		gc.ServedByOverride = entry.ServedBy
	}

	// The saving is metered from the CACHED response's own token counts,
	// priced against the target that originally produced it. Doing it here
	// rather than at egress is what keeps it correct for a streamed replay
	// too: the response object exists at this moment on both paths, whereas
	// after the replay stream is built only the stream does.
	RecordCacheHit(gc, resp, tier, meterLatency(gc, time.Now()))

	if gc.Stream {
		// Replay as a STREAM. A caller that asked for a stream gets one, even
		// though the cached artifact is a complete response — 07 §7 and 10 §8
		// make that the difference between a transparent cache and one the
		// caller can detect.
		gc.StreamHandle = cache.NewReplayStream(ctx, entry, cache.ReplayOptions{})
	} else {
		gc.Response = resp
	}
	return ShortCircuit(tier + " cache hit")
}

// modelVersionFingerprint derives a stable identity for the candidate set behind
// a logical model, so a routing-config change invalidates cached answers that
// the new configuration would not have produced.
func modelVersionFingerprint(cfg *config.Config, logical string) string {
	m, ok := cfg.Models[logical]
	if !ok {
		return ""
	}
	// The config VERSION is deliberately NOT hashed in.
	//
	// It used to be, and the effect was that every applied reload — including a
	// one-line edit to an unrelated block — changed every logical model's
	// fingerprint and invalidated the entire exact cache. Since 04 §6 requires
	// a monotonic version bump on every change, that made a cold cache the
	// standing cost of any config edit at all, which is a strong disincentive to
	// the frequent small changes this design otherwise encourages.
	//
	// 07 §8.2 asks for invalidation when the ANSWER could change, and the answer
	// is a function of the candidate set, not of the epoch that happened to
	// carry it. Two configs with identical candidates produce identical answers
	// and should share cache entries.
	h := sha256.New()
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
func ProviderStage(reg *provider.Registry, exec *reliability.Executor) Stage {
	return StageFunc{StageName: StageProvider, Fn: func(ctx context.Context, c *Ctx) error {
		if len(c.Route) == 0 {
			return canonical.Newf(canonical.CodeInternal, "routing produced no candidates")
		}

		// adapterFor resolves a candidate to its adapter. A missing adapter is
		// a configuration fault, not a provider fault — it must not be recorded
		// as upstream evidence or it would trip the breaker for a target that
		// was never called.
		adapterFor := func(cand Candidate) (provider.Adapter, provider.Target, error) {
			a, ok := reg.Adapter(cand.Provider)
			if !ok {
				return nil, provider.Target{}, canonical.Newf(canonical.CodeInternal,
					"no adapter registered for provider %q", cand.Provider)
			}
			return a, provider.Target{
				Provider: cand.Provider,
				Model:    cand.Model,
				Region:   cand.Region,
			}, nil
		}

		if exec == nil {
			return singleAttempt(ctx, c, adapterFor)
		}

		candidates := make([]reliability.Candidate, 0, len(c.Route))
		for _, cand := range c.Route {
			candidates = append(candidates, reliability.Candidate{
				Provider: cand.Provider,
				Model:    cand.Model,
				Region:   cand.Region,
				Reason:   cand.Reason,
			})
		}

		// The plan's budget resolves against the INBOUND context deadline, which
		// is how ADR-0012's single absolute deadline reaches every attempt: the
		// walk can narrow it but never extend it, so retry x failover cannot turn
		// a 2-second timeout into a 20-second one.
		plan := exec.NewPlan(ctx, "", candidates)

		if c.Stream {
			s, err := exec.Stream(ctx, plan, func(ctx context.Context, t provider.Target) (provider.Stream, error) {
				a, ok := reg.Adapter(t.Provider)
				if !ok {
					return nil, canonical.Newf(canonical.CodeInternal,
						"no adapter registered for provider %q", t.Provider)
				}
				st, err := a.Stream(ctx, c.Canonical, t)
				if err != nil {
					// The attempt never produced a stream, so it ends here and
					// is metered here. Only a stream that OPENS survives the
					// stage (see below).
					closeCostAttempt(openCostAttempt(c, t, reasonFor(c, t)), nil, err)
					return nil, err
				}
				// A stream's cost is not knowable yet: output accrues chunk by
				// chunk and the true count arrives with the terminal event
				// (15 §3.3). So the attempt is handed to egress, which closes it
				// once the pump finishes — including when the pump finishes
				// because the caller hung up, which is the case that makes
				// wasted output visible at all.
				c.CostAttempt = openCostAttempt(c, t, reasonFor(c, t))
				return st, nil
			})
			if err != nil {
				recordAttempts(c, attemptsOf(err))
				return err
			}
			// reliability.Stream satisfies provider.Stream, so the pump is
			// unchanged. Failover before the first byte happens inside it; after
			// a delta is on the wire it terminates cleanly instead (10 §7).
			c.StreamHandle = s
			c.ReliabilityStream = s

			// Record what OPENING the stream cost, and which target answered.
			//
			// This was missing, and the effect was that every successful stream
			// through the executor reported no served_by, no attempts, and an
			// empty model in its `open` event — violating 10 §2.2, which
			// requires `open` to name the model routing actually selected, and
			// erasing the attempt trail that 04 §9.7 makes the provider rung's
			// ONLY surfacing mechanism. A fleet could have failed over on every
			// single request with nothing anywhere recording it.
			//
			// It is not the final history: failover before the first byte adds
			// attempts after this point, so egress re-reads it once the pump
			// ends (see RefreshStreamAttempts).
			c.SetAttempts(s.Attempts())
			if served := s.Served(); served != nil {
				c.ServedByOverride = served
			}
			return nil
		}

		res, err := exec.Do(ctx, plan, func(ctx context.Context, t provider.Target) (*canonical.Response, error) {
			a, ok := reg.Adapter(t.Provider)
			if !ok {
				return nil, canonical.Newf(canonical.CodeInternal,
					"no adapter registered for provider %q", t.Provider)
			}
			// Metering opens INSIDE the walk, so every attempt the executor
			// makes gets its own record — including the ones that failed. A
			// meter that only saw the winning attempt would report the cost of
			// what the caller received rather than what the fleet spent, and
			// the difference between those is the failover cost (15 §2.1).
			meter := openCostAttempt(c, t, reasonFor(c, t))
			resp, err := a.Complete(ctx, c.Canonical, t)
			closeCostAttempt(meter, resp, err)
			return resp, err
		})

		// The attempt history is recorded whether the walk succeeded or not —
		// 11 §10 requires the full account of everything tried, and a failed
		// walk is exactly when a caller needs it.
		recordAttempts(c, res.Attempts)
		if err != nil {
			return err
		}
		c.Response = res.Response
		return nil
	}}
}

func recordAttempts(c *Ctx, attempts []canonical.Attempt) {
	for _, a := range attempts {
		c.RecordAttempt(a)
	}
}

// attemptsOf recovers the attempt history from a failed walk.
func attemptsOf(err error) []canonical.Attempt {
	var withAttempts interface{ AttemptHistory() []canonical.Attempt }
	if errors.As(err, &withAttempts) {
		return withAttempts.AttemptHistory()
	}
	return nil
}

// singleAttempt is the no-reliability-layer path: exactly one try against the
// first candidate. It keeps the gateway runnable with the executor disabled,
// which is what makes the reliability layer removable rather than load-bearing
// for basic operation.
func singleAttempt(
	ctx context.Context,
	c *Ctx,
	adapterFor func(Candidate) (provider.Adapter, provider.Target, error),
) error {
	cand := c.Route[0]
	adapter, target, err := adapterFor(cand)
	if err != nil {
		return err
	}

	start := time.Now()

	meter := openCostAttempt(c, target, cand.Reason)

	if c.Stream {
		s, err := adapter.Stream(ctx, c.Canonical, target)
		if err != nil {
			closeCostAttempt(meter, nil, err)
			c.RecordAttempt(failedAttempt(cand, start, err))
			return err
		}
		// Handed to egress, which closes it when the pump ends — see the same
		// handoff on the executor path above.
		c.CostAttempt = meter
		// The attempt is recorded as successful once the stream OPENS. Whether
		// the generation completes is a separate outcome carried by the stream's
		// own terminal event (10 §2.5) — conflating the two would make every
		// cancelled stream look like an upstream failure.
		c.RecordAttempt(canonical.Attempt{
			Provider: cand.Provider, Model: cand.Model, Region: cand.Region,
			Outcome: "success", LatencyMS: time.Since(start).Milliseconds(),
		})
		c.StreamHandle = s
		return nil
	}

	resp, err := adapter.Complete(ctx, c.Canonical, target)
	closeCostAttempt(meter, resp, err)
	if err != nil {
		c.RecordAttempt(failedAttempt(cand, start, err))
		return err
	}
	c.RecordAttempt(canonical.Attempt{
		Provider: cand.Provider, Model: cand.Model, Region: cand.Region,
		Outcome: "success", LatencyMS: time.Since(start).Milliseconds(),
	})
	c.Response = resp
	return nil
}

// reasonFor recovers the routing reason for a target mid-walk.
//
// The executor hands the attempt function a provider.Target and nothing else,
// which is correct — it should not have to carry routing's vocabulary. But the
// metering record wants to know whether this attempt was the primary choice or
// a failover, so the reason is looked back up from the plan the router built.
//
// Not found means the executor is trying something the plan did not contain,
// which should be impossible; recording it as primary rather than dropping the
// record keeps a routing bug from also becoming a metering hole.
func reasonFor(c *Ctx, t provider.Target) string {
	for i := range c.Route {
		r := &c.Route[i]
		if r.Provider == t.Provider && r.Model == t.Model && r.Region == t.Region {
			return r.Reason
		}
	}
	return ""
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

// RefreshStreamAttempts re-reads a reliability stream's history after the pump.
//
// Called from egress, because a stream's attempt history is not final when the
// provider stage returns — the stream has only opened, and transparent failover
// before the first byte appends to it afterwards (11 §8). Reading it once at
// open time would report the walk that got the stream started and silently omit
// the one that actually delivered.
func RefreshStreamAttempts(c *Ctx) {
	s, ok := c.ReliabilityStream.(interface {
		Attempts() []canonical.Attempt
		Served() *canonical.ServedBy
	})
	if !ok || s == nil {
		return
	}
	if attempts := s.Attempts(); len(attempts) > 0 {
		c.SetAttempts(attempts)
	}
	if served := s.Served(); served != nil {
		c.ServedByOverride = served
	}
}

// RefineReservationStage is ADR-0016 phase 2: the authoritative reservation,
// taken against the tokenizer of the target the request is actually routed to.
//
// # Why a second estimate exists at all
//
// The limiter runs FIRST, before normalization and before routing, because
// 09 §1 requires rejection to be cheaper than admission — a shed request must
// not pay for a cache key, a routing decision, or a provider socket. But a stage
// that runs before routing has no chosen provider, and 15 §3.2 is equally clear
// that "estimating with the wrong tokenizer produces a wrong budget check."
//
// Both cannot be satisfied by one estimate, so ADR-0016 takes two: a coarse,
// deliberately conservative GATE that only ever declines to reject early, and
// this — the precise reservation, taken at the first moment the right tokenizer
// is knowable.
//
// # Why it accrues rather than re-reserves
//
// The reservation already exists; what changes is the number behind it. Accrue
// is the limiter's own verb for "consumption is larger than we thought"
// (09 §3.4), and it is the same call a stream makes per chunk. Cancelling and
// re-reserving would open a window in which this request holds nothing and a
// concurrent one could take the capacity it was already admitted against.
//
// # Why exceeding a HARD ceiling here refuses the request
//
// A soft threshold warns. A hard ceiling is a promise about real money, and
// ADR-0013 goes as far as failing CLOSED when it cannot be evaluated at all —
// so a ceiling that can now be evaluated precisely, and is exceeded, must
// refuse. Discovering it at settle instead would mean the spend has already
// happened.
func RefineReservationStage(reg *provider.Registry, lim *limiter.Limiter) Stage {
	return StageFunc{StageName: StageRefine, Fn: func(ctx context.Context, c *Ctx) error {
		res, ok := c.Reservation.(*limiter.Reservation)
		if !ok || res == nil || lim == nil || reg == nil || len(c.Route) == 0 {
			return nil
		}

		// The PRIMARY target. Failover re-derives against whichever candidate
		// actually serves — a different tokenizer is a different number, which
		// is precisely why the estimate cannot be computed once and carried.
		primary := c.Route[0]
		exact, ok := reg.CountInputTokens(c.Canonical, provider.Target{
			Provider: primary.Provider,
			Model:    primary.Model,
			Region:   primary.Region,
		})
		if !ok {
			// No counter for this target. The coarse gate's figure stands, which
			// is exactly the behaviour that existed before phase 2 — the
			// refinement is additive and its absence is not a failure.
			return nil
		}

		delta := exact - c.Accounting.EstInputTokens
		c.Accounting.EstInputTokens = exact
		if delta <= 0 {
			// The precise count came in at or below the coarse gate's. Nothing
			// to accrue: the gate is required to be conservative, so this is the
			// expected direction and not an anomaly. Refunding the difference
			// would be wrong — the reservation is a CEILING held for this
			// request, and shrinking it mid-flight would let a concurrent
			// request take capacity this one may still need for its output.
			return nil
		}

		out, err := lim.Accrue(ctx, res, limiter.Usage{InputTokens: delta})
		if err != nil {
			// Accrual is best-effort against the store; a failure here must not
			// fail a request that was already admitted (ADR-0013's fail-open
			// half). The divergence is recorded so it is not silent.
			c.RecordDegradation(StageRefine, "limiter_accrue_failed", err.Error())
			return nil
		}
		for _, d := range out.Degradations {
			c.RecordDegradation(StageRefine, d.Kind, d.Reason)
		}
		if len(out.ExceededHard) > 0 {
			return canonical.Newf(canonical.CodeBudgetExceeded,
				"the precise token count for this request exceeds a hard ceiling (%s)",
				strings.Join(out.ExceededHard, ", "))
		}
		return nil
	}}
}
