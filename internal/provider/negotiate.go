package provider

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Capability negotiation (06-provider-abstraction §3.5).
//
// When a request needs a capability a target does not have, exactly three
// responses are permitted, and the design's contribution is that the choice is
// EXPLICIT and PER-CAPABILITY rather than an accident of whichever adapter
// happened to be called:
//
//	StrategyServe    the target declares everything the request needs
//	StrategyRoute    a later candidate in the ordered plan is capable
//	StrategyDegrade  a DECLARED lesser form applies and the caller opted into it
//	StrategyReject   capability_unsupported, naming what is missing
//
// The governing rule, inherited from the correctness-vs-cost constraint in
// 01 §11: a capability gap is NEVER resolved by silently returning a worse
// result. So degradation is opt-in and bounded, and rejection is the default
// (06 §10.4) — which is why nothing here is reachable without a policy that
// names the capability being degraded.
//
// # What this file is not
//
// It does not rank candidates. Routing produces the order (08-routing-engine §2)
// and this walks it; inventing a preference here would duplicate the router and
// the two would disagree.
//
// It also does not retry, back off, or fail over. A gap in CAPABILITY is not a
// gap in HEALTH, and conflating them is how a gateway ends up failing over a
// request no provider can serve (11-failover §4).

// Strategy is how a request's capability requirements were satisfied.
type Strategy string

const (
	// StrategyServe means the target can serve the request unchanged.
	StrategyServe Strategy = "serve"

	// StrategyRoute means an earlier candidate was skipped for a capable one.
	StrategyRoute Strategy = "route"

	// StrategyDegrade means a declared lesser form was substituted.
	StrategyDegrade Strategy = "degrade"

	// StrategyReject means no permitted outcome existed.
	StrategyReject Strategy = "reject"
)

// DegradationPolicy is the caller's or operator's opt-in to lesser forms.
//
// The zero value permits NOTHING, which is the point: reject-by-default means a
// caller who says nothing about degradation never silently receives a
// weaker guarantee than they asked for (06 §10.4).
type DegradationPolicy struct {
	// Allow names the capabilities whose declared ladder may be walked. A
	// capability absent here is a hard requirement.
	Allow map[canonical.Capability]bool

	// AllowStopSequenceTruncation permits trimming a caller's stop sequences to
	// the target's supported count.
	//
	// It is a separate field rather than an entry in Allow because a stop-count
	// limit is a SCALAR bound, not a boolean capability, so it has no
	// canonical.Capability to key on.
	AllowStopSequenceTruncation bool
}

// Permits reports whether the policy opts into degrading a capability.
func (p DegradationPolicy) Permits(c canonical.Capability) bool { return p.Allow[c] }

// Plan is the outcome of negotiating one request against one target.
type Plan struct {
	// Strategy records which of the three responses applied.
	Strategy Strategy

	// Request is what should actually be sent. It is the ORIGINAL pointer when
	// nothing was degraded, and a deep-enough COPY when something was — the
	// caller's canonical request is never mutated, because it is also what
	// telemetry, metering, and the cache key are computed from.
	Request *canonical.Request

	// Degradations is the per-request observable of every lesser form applied
	// (04 §9). Surfacing it is what turns the ladder from a design concept into
	// something a caller can see in the response.
	Degradations []canonical.Degradation

	// Missing is the capabilities the target lacked, whether or not they were
	// resolved. It is populated even on a successful degrade, so telemetry can
	// answer "how often is this target short of what callers ask for?".
	Missing []canonical.Capability
}

// formatRung is one step on the declared structured-output ladder.
type formatRung struct {
	// format is the canonical response_format type this rung asks for, or the
	// sentinel promptInstructedJSON for the bottom rung, which asks the provider
	// for nothing at all.
	format string

	// requires is the capability the rung needs, empty when it needs none.
	requires canonical.Capability
}

// promptInstructedJSON is the bottom rung: the schema is described in the system
// prompt and the provider enforces nothing.
const promptInstructedJSON = "prompt_instructed_json"

// responseFormatLadder is the DECLARED degradation ladder for structured output
// (06 §3.5):
//
//	json_schema -> json_object -> prompt_instructed_json -> reject
//
// It is data, not adapter discretion. That is the whole design point: an adapter
// that decided on its own how to weaken a structured-output request would make
// the same request mean different things on different providers, which is the
// leaky trap of 06 §1 arriving through the back door.
var responseFormatLadder = []formatRung{
	{format: "json_schema", requires: canonical.CapJSONSchema},
	{format: "json_object", requires: canonical.CapJSONMode},
	{format: promptInstructedJSON},
}

// Deliberately NOT declared here: the parallel-tool-calls ladder of 06 §3.5,
// whose lesser form is "the gateway issues the calls one at a time across
// turns". That is multi-turn orchestration, which Phase 2 must not absorb, and a
// declared ladder the code cannot walk is exactly as much of a lie as an
// overstated capability. A target that cannot do parallel tool calls therefore
// declares it false and a request requiring it is rejected — honestly — until
// the rung is implemented.

// Negotiate resolves a request against ONE concrete target's declaration.
//
// It returns a Plan on success. On rejection it returns a canonical
// capability_unsupported error naming every capability that could not be
// satisfied, because "the model does not support this request" without saying
// which part is a support ticket, not an error message.
func Negotiate(mc canonical.ModelCapabilities, req *canonical.Request, policy DegradationPolicy) (*Plan, error) {
	plan := &Plan{Strategy: StrategyServe, Request: req}

	missing := canonical.Missing(mc, req)
	overStopLimit := mc.MaxStopSequences > 0 && len(req.Stop) > mc.MaxStopSequences

	if len(missing) == 0 && !overStopLimit {
		return plan, nil
	}
	plan.Missing = missing

	// Work on a copy from here: a degraded request is a different request, and
	// mutating the caller's would corrupt the cache key and the telemetry record
	// computed from it (07-cache-design §4).
	working := cloneRequest(req)

	var unresolved []canonical.Capability
	for _, need := range missing {
		switch need {
		case canonical.CapJSONSchema, canonical.CapJSONMode:
			degradation, err := degradeResponseFormat(mc, working, policy, need)
			if err != nil {
				unresolved = append(unresolved, need)
				continue
			}
			plan.Degradations = append(plan.Degradations, degradation)

		default:
			// Every other capability is all-or-nothing: there is no defined
			// lesser form of vision, of tool calling, or of accepting a
			// temperature, so there is nothing to negotiate.
			unresolved = append(unresolved, need)
		}
	}

	if overStopLimit {
		if !policy.AllowStopSequenceTruncation {
			return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
				"model %q supports at most %d stop sequences and the request has %d; "+
					"truncating them would change where generation stops, so it requires "+
					"an explicit opt-in",
				mc.Model, mc.MaxStopSequences, len(req.Stop))
		}
		dropped := len(working.Stop) - mc.MaxStopSequences
		working.Stop = working.Stop[:mc.MaxStopSequences]
		plan.Degradations = append(plan.Degradations, canonical.Degradation{
			Stage:  "negotiate",
			Kind:   "stop_sequences_truncated",
			Reason: fmt.Sprintf("dropped %d stop sequence(s) beyond the target's limit of %d", dropped, mc.MaxStopSequences),
		})
	}

	if len(unresolved) > 0 {
		return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
			"model %q does not support the required capabilities: %v", mc.Model, unresolved)
	}

	plan.Strategy = StrategyDegrade
	plan.Request = working
	return plan, nil
}

// degradeResponseFormat walks the declared structured-output ladder.
//
// # How far down the ladder is the CALLER's decision (06 §3.5)
//
// The walk descends one rung at a time, and LEAVING a rung requires the policy to
// permit degrading that rung's capability. So Allow[json_schema] alone buys
// exactly one step — json_schema to json_object — and if the target cannot do
// json_object either, the answer is a rejection rather than a slide to the bottom.
// Reaching prompt-instructed JSON additionally requires Allow[json_mode].
//
// That per-rung gate is the difference between two very different concessions.
// "I will take an unenforced JSON object instead of a strict schema" is a modest
// give. "I will take a model that was merely ASKED to emit JSON" is not, and a
// caller who made the first concession must not be handed the second — that is
// exactly the case 06 §3.5 calls a correctness bug: accepting a json_schema
// request, sending it to a model with no structured output, and returning
// best-effort JSON as if the guarantee held.
func degradeResponseFormat(
	mc canonical.ModelCapabilities,
	req *canonical.Request,
	policy DegradationPolicy,
	missing canonical.Capability,
) (canonical.Degradation, error) {
	if req.ResponseFormat == nil {
		return canonical.Degradation{}, errNoDegradation
	}

	start := -1
	for i, rung := range responseFormatLadder {
		if rung.format == req.ResponseFormat.Type {
			start = i
			break
		}
	}
	if start < 0 || responseFormatLadder[start].requires != missing {
		// The request is not on this ladder, or the capability it lacks is not
		// the one this rung needs. Either way there is nothing declared to walk.
		return canonical.Degradation{}, errNoDegradation
	}

	requested := req.ResponseFormat.Type
	schema := req.ResponseFormat.Schema

	for from := start; from < len(responseFormatLadder)-1; from++ {
		if !policy.Permits(responseFormatLadder[from].requires) {
			// The caller did not agree to give up this rung.
			return canonical.Degradation{}, errNoDegradation
		}

		next := responseFormatLadder[from+1]
		if next.requires != "" && !mc.Has(next.requires) {
			// The target cannot do this rung either; keep descending, which the
			// next iteration will gate on its own opt-in.
			continue
		}

		degradation := canonical.Degradation{
			Stage:  "negotiate",
			Kind:   "response_format_degraded",
			Reason: requested + " -> " + next.format,
		}

		if next.requires != "" {
			req.ResponseFormat = &canonical.ResponseFormat{Type: next.format, Schema: schema}
			return degradation, nil
		}

		// The bottom rung: the provider is asked for nothing and the schema moves
		// into the prompt. It is honest about being weak — the model is
		// INSTRUCTED to produce JSON, not constrained to — which is why reaching
		// it takes an opt-in at every step above it.
		req.ResponseFormat = nil
		req.Messages = append([]canonical.Message{{
			Role:    canonical.RoleSystem,
			Content: canonical.TextContent(promptInstruction(requested, schema)),
		}}, req.Messages...)
		return degradation, nil
	}

	return canonical.Degradation{}, errNoDegradation
}

// errNoDegradation means no permitted rung applied. It never reaches a caller —
// Negotiate converts it into a capability_unsupported naming the capability,
// because "degradation was not possible" is not actionable but "this model
// cannot do json_schema" is.
var errNoDegradation = fmt.Errorf("no permitted degradation")

// promptInstruction renders the bottom rung's system instruction.
func promptInstruction(requested string, schema json.RawMessage) string {
	var b strings.Builder
	b.WriteString("Respond with a single valid JSON value and nothing else. ")
	b.WriteString("Do not wrap it in Markdown code fences or add commentary.")
	if requested == "json_schema" && len(schema) > 0 {
		b.WriteString(" The JSON must conform to this JSON Schema:\n")
		b.Write(schema)
	}
	return b.String()
}

// RoutePlan is the outcome of negotiating against an ORDERED candidate list.
type RoutePlan struct {
	// Target is the candidate that will serve the request.
	Target Target

	// Plan is how that candidate satisfies it.
	Plan *Plan

	// Skipped names the candidates passed over for being incapable, in order.
	// It is the audit trail for "why did this land on the third choice?"
	// (08-routing-engine §10).
	Skipped []Target
}

// NegotiateRoute walks an ordered candidate plan and returns the first candidate
// that can serve the request.
//
// This is the "route to a capable target" strategy of 06 §3.5, and it is the
// PREFERRED outcome: a capability gap on one target is not a failure while
// another target has the capability. Serving unchanged is preferred over
// degrading, so the walk makes two passes — every candidate is offered the
// request as-is before any candidate is allowed to weaken it. Degrading on the
// first candidate when the second could have served the request intact would
// hand the caller a worse answer than the system was capable of.
func NegotiateRoute(
	reg *Registry,
	candidates []Target,
	req *canonical.Request,
	policy DegradationPolicy,
) (*RoutePlan, error) {
	if len(candidates) == 0 {
		return nil, canonical.Newf(canonical.CodeProviderUnavailable,
			"no candidate targets were supplied for this request")
	}

	var (
		skipped    []Target
		lastErr    error
		anyKnown   bool
		allMissing []canonical.Capability
	)

	// Pass one: an unmodified request, in routing order.
	for _, cand := range candidates {
		mc, ok := reg.Capabilities(cand.Provider, cand.Model)
		if !ok {
			// A configured candidate no adapter declares. Skipping rather than
			// failing keeps one bad config entry from taking down a logical
			// model that has healthy alternatives.
			skipped = append(skipped, cand)
			continue
		}
		anyKnown = true

		missing := canonical.Missing(mc, req)
		overStopLimit := mc.MaxStopSequences > 0 && len(req.Stop) > mc.MaxStopSequences

		if len(missing) == 0 && !overStopLimit {
			strategy := StrategyServe
			if len(skipped) > 0 {
				strategy = StrategyRoute
			}
			return &RoutePlan{
				Target:  cand,
				Plan:    &Plan{Strategy: strategy, Request: req},
				Skipped: skipped,
			}, nil
		}
		allMissing = append(allMissing, missing...)
		skipped = append(skipped, cand)
	}

	if !anyKnown {
		return nil, canonical.Newf(canonical.CodeProviderUnavailable,
			"no candidate target for this request is served by a registered adapter")
	}

	// Pass two: the declared ladders, still in routing order.
	skipped = nil
	for _, cand := range candidates {
		mc, ok := reg.Capabilities(cand.Provider, cand.Model)
		if !ok {
			skipped = append(skipped, cand)
			continue
		}
		plan, err := Negotiate(mc, req, policy)
		if err != nil {
			lastErr = err
			skipped = append(skipped, cand)
			continue
		}
		return &RoutePlan{Target: cand, Plan: plan, Skipped: skipped}, nil
	}

	if lastErr != nil {
		// The last candidate's rejection is returned rather than a synthesized
		// one so the message still names concrete missing capabilities.
		return nil, lastErr
	}
	return nil, canonical.Newf(canonical.CodeCapabilityUnsupported,
		"no candidate target supports the required capabilities: %v", dedupeCaps(allMissing))
}

func dedupeCaps(in []canonical.Capability) []canonical.Capability {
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

// cloneRequest copies a request deeply enough that negotiation can rewrite it
// without touching the original.
//
// "Deeply enough" is precise, not lazy: only the fields a declared ladder may
// rewrite — the message list, the stop sequences, and the response format — are
// copied. Cloning tool schemas or message CONTENT would be wasted allocation on
// the request path, because no rung modifies them, and a full deep copy of every
// prompt would be a real per-request cost for no benefit.
func cloneRequest(r *canonical.Request) *canonical.Request {
	out := *r

	out.Messages = make([]canonical.Message, len(r.Messages))
	copy(out.Messages, r.Messages)

	if r.Stop != nil {
		out.Stop = make([]string, len(r.Stop))
		copy(out.Stop, r.Stop)
	}
	if r.ResponseFormat != nil {
		rf := *r.ResponseFormat
		out.ResponseFormat = &rf
	}
	return &out
}
