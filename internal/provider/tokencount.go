package provider

import (
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// TokenCounter is the OPTIONAL capability an adapter implements to count a
// request's input tokens under its own provider's tokenizer (ADR-0016 phase 2,
// 15 §3.2).
//
// # Why it is optional rather than part of Adapter
//
// Adding it to the Adapter interface would make every existing adapter fail to
// compile and would force a new provider's author to implement token counting
// before they could serve a single request. That inverts the priority: an
// adapter that serves traffic with a coarse estimate is useful, and an adapter
// that cannot be written until its tokenizer is ported is not. 06 §8's whole
// claim is that onboarding provider N+1 is bounded mechanical work, and a
// mandatory tokenizer would be the largest single thing standing against it.
//
// So this is a side interface, discovered by type assertion. An adapter that
// does not implement it gets the length-based estimate — which is exactly the
// behaviour the gateway had before phase 2 existed, so the refinement is purely
// additive.
//
// # Why the count is provider-specific at all
//
// Tokens are not a universal unit. The same string is a different number of
// tokens under different tokenizers, so identical text has provider-dependent
// cost. 15 §3.2: "estimating with the wrong tokenizer produces a wrong budget
// check." A single shared estimator cannot be right for every provider, and one
// that is systematically wrong for a provider is worst precisely for the
// workloads that use that provider most.
type TokenCounter interface {
	// CountInputTokens returns the input-token count for a request against one
	// of this adapter's models, and whether a count could be produced at all.
	//
	// Returning false is always legal and means "no better figure than the
	// caller's own estimate" — an unknown model, an unsupported content shape,
	// a tokenizer that has not been loaded. A counter that guessed rather than
	// declining would be worse than absent, because the caller cannot tell a
	// refined figure from a fabricated one.
	CountInputTokens(req *canonical.Request, model string) (int, bool)
}

// CountInputTokens refines a request's input-token estimate against the
// tokenizer of the target it is actually routed to.
//
// It returns the count and true only when the target's adapter implements
// TokenCounter AND that counter produced a figure. Every other case returns
// false, and the caller keeps whatever estimate it already had.
func (r *Registry) CountInputTokens(req *canonical.Request, t Target) (int, bool) {
	if r == nil || req == nil {
		return 0, false
	}
	a, ok := r.Adapter(t.Provider)
	if !ok {
		return 0, false
	}
	tc, ok := a.(TokenCounter)
	if !ok {
		return 0, false
	}
	return tc.CountInputTokens(req, t.Model)
}

// StructuralTokens estimates the framing overhead a chat request carries beyond
// the text a caller can see.
//
// This is the part of token counting that is knowable WITHOUT a BPE table, and
// it is also the part a naive length heuristic gets most wrong. Every message
// costs tokens for its role marker and turn delimiters; a tool declaration is
// serialized into the prompt and billed even though the caller thinks of it as
// configuration; an image expands to a block of visual tokens bearing no
// relation to its URL's length.
//
// For a short request with three tools declared, the framing and schemas can
// exceed the visible prompt. A bytes/4 estimate over the raw body misses all of
// it, and misses it in the direction that UNDER-reserves — which is the
// dangerous direction for a hard ceiling.
//
// The per-provider constants live with each adapter, because that is where the
// knowledge belongs; this function computes the shape they parameterize.
func StructuralTokens(req *canonical.Request, p TokenizerProfile) int {
	if req == nil {
		return 0
	}

	total := p.RequestOverhead

	for i := range req.Messages {
		m := &req.Messages[i]
		total += p.PerMessageOverhead

		total += approxTokens(m.Content.Text, p.BytesPerToken)
		for j := range m.Content.Parts {
			part := &m.Content.Parts[j]
			switch part.Type {
			case canonical.PartText:
				total += approxTokens(part.Text, p.BytesPerToken)
			case canonical.PartImage:
				// An image's token cost is a function of its DIMENSIONS, which
				// are not knowable from a URL without fetching it — and
				// fetching on the estimation path would put a network call
				// inside the admission decision. A flat per-image figure is the
				// honest stand-in: wrong for any specific image, right about
				// the order of magnitude, and never zero, which is what a
				// length heuristic over a short URL would have produced.
				total += p.PerImageTokens
			}
		}

		// A tool RESULT is billed as prompt on the next turn, and its payload is
		// frequently far larger than any human-written message in the thread.
		total += approxTokens(m.ToolCallID, p.BytesPerToken)
	}

	// Tool SCHEMAS are serialized into the prompt on every single turn of a
	// conversation. This is the cost callers are most surprised by, because
	// nothing in their code makes it look like prompt.
	for i := range req.Tools {
		t := &req.Tools[i]
		total += p.PerToolOverhead
		total += approxTokens(t.Function.Name, p.BytesPerToken)
		total += approxTokens(t.Function.Description, p.BytesPerToken)
		total += approxTokens(string(t.Function.Parameters), p.BytesPerToken)
	}

	return total
}

// TokenizerProfile is a provider's structural token accounting, without a
// tokenizer.
//
// It is deliberately NOT a claim to be a tokenizer. A real BPE implementation
// plugs into TokenCounter alongside this and supersedes it; until then this is a
// materially better figure than bytes-over-a-constant, and it is better in the
// direction that matters — it stops UNDER-counting the framing, tool schemas,
// and media that a hard reservation must cover.
type TokenizerProfile struct {
	// BytesPerToken is this provider's text density divisor.
	BytesPerToken int

	// RequestOverhead is the fixed per-request framing cost.
	RequestOverhead int

	// PerMessageOverhead is the role marker and turn delimiters per message.
	PerMessageOverhead int

	// PerToolOverhead is the wrapper around each serialized tool schema.
	PerToolOverhead int

	// PerImageTokens is the flat stand-in for one image's visual tokens.
	PerImageTokens int
}

func approxTokens(s string, bytesPerToken int) int {
	if s == "" {
		return 0
	}
	if bytesPerToken <= 0 {
		bytesPerToken = 4
	}
	// Round UP. A reservation that rounds down is a reservation that
	// systematically under-reserves, and across many small messages the drift is
	// one-directional rather than self-cancelling.
	return (len(s) + bytesPerToken - 1) / bytesPerToken
}
