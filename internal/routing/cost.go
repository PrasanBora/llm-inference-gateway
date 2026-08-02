package routing

import (
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
)

// Cost-aware routing (08-routing-engine §7).
//
// This is the router's contribution to the cost-optimization outcome, and 08 §7
// warns it is "the strategy most likely to be wrong if implemented naively". The
// two ways to get it wrong are both structural rather than arithmetic:
//
//  1. Letting cost pull an incapable model into consideration. THE CORRECTNESS
//     CAVEAT: cost ranking operates only on the CAPABLE ∧ ELIGIBLE set. A cheaper
//     model that cannot do tool-calling, lacks the context window, or cannot
//     produce the required structured output is not a cheaper OPTION — it is not
//     an option. Routing a task to an incapable model to save money is not a
//     saving; it is paying for a wrong answer, the most expensive possible
//     outcome. The funnel's ordering (filter, THEN rank) is how this design
//     ENFORCES that rather than hoping for it: nothing in this file can see a
//     candidate the filter dropped, because it is only ever handed the survivors.
//
//  2. Chasing precision the estimate cannot support. `output_tokens_est` is a
//     genuine estimate, and 08 §7 requires cost ranking be ROBUST to its error.
//     Hence the tolerance band in cmpCost: two candidates within a few percent
//     compare EQUAL and ranking falls through to a tiebreaker, rather than
//     producing a confident order over noise.
//
// The estimation itself is a handful of multiplications against an in-memory
// table (§5) — not a query. That is what makes it affordable to do per candidate
// on every cheapest-capable request.

// tokenFootprint is the request's estimated token shape, computed once per
// request and reused for every candidate.
type tokenFootprint struct {
	input int

	// output is the ceiling the caller asked for, or the configured default. It
	// is clamped per candidate against that model's own max output, because a
	// model that cannot emit 8k tokens will not bill for 8k tokens and pricing
	// it as though it would would systematically favour whichever candidate has
	// the largest output window.
	output int
}

// estimateFootprint derives the request's token shape (08 §7).
//
// The input figure is REUSED from upstream rather than recomputed: 08 §5 lists
// the token estimate as "already computed" by normalization, and re-tokenizing
// the prompt inside the router would be the single most expensive thing on the
// routing path.
//
// The fallback when no estimate was supplied is a character-count heuristic. It
// is deliberately crude and deliberately allocation-free — it walks the message
// bodies without copying them. ADR-0016 phase 1 already establishes that a
// pre-routing token figure is coarse by necessity (there is no provider
// tokenizer to use until a provider has been chosen), and cost RANKING tolerates
// that: a proportional error applied to every candidate's estimate alike leaves
// their ORDER intact, which is the only thing ranking reads.
func estimateFootprint(req *canonical.Request, estInput int, pol CostPolicy) tokenFootprint {
	f := tokenFootprint{input: estInput}
	if f.input <= 0 {
		f.input = approxInputTokens(req)
	}

	switch {
	case req.MaxTokens != nil && *req.MaxTokens > 0:
		f.output = *req.MaxTokens
	default:
		f.output = pol.DefaultOutputTokens
	}
	return f
}

// charsPerTokenApprox is the coarse characters-per-token ratio used only when
// normalization supplied no estimate. It is not a tokenizer and does not pretend
// to be one; see estimateFootprint on why an order-preserving error is enough.
const charsPerTokenApprox = 4

func approxInputTokens(req *canonical.Request) int {
	chars := 0
	for i := range req.Messages {
		c := &req.Messages[i].Content
		chars += len(c.Text)
		for j := range c.Parts {
			if c.Parts[j].Type == canonical.PartText {
				chars += len(c.Parts[j].Text)
			}
		}
	}
	return chars / charsPerTokenApprox
}

// estimateCost prices one candidate for this request (08 §7):
//
//	estimated_cost ≈ input_tokens_est × price_in + output_tokens_est × price_out
//
// It delegates to cost.Rate.Cost so a non-token-priced target (per request, per
// image, per second of audio — 15 §4.3) is priced on its own basis rather than
// silently costed at zero because its per-token fields are empty. One billed
// unit is the honest assumption for a single request on such a basis.
func estimateCost(p Price, f tokenFootprint, maxOutput int) cost.Money {
	out := f.output
	if maxOutput > 0 && out > maxOutput {
		out = maxOutput
	}
	return p.Rate.Cost(f.input, out, 0, 1)
}
