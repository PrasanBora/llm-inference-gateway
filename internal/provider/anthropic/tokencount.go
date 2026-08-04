package anthropic

import (
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// CountInputTokens implements provider.TokenCounter (ADR-0016 phase 2).
//
// It is NOT a tokenizer and does not claim to be one. What it does is account
// for the structure a length heuristic is blind to — per-message framing, tool
// schemas serialized into the prompt on every turn, and media that expands to a
// block of tokens bearing no relation to its URL's length. Those are the parts a
// bytes/4 estimate misses, and it misses them in the direction that UNDER-
// reserves, which is the dangerous direction for a hard ceiling.
//
// A real BPE implementation plugs into the same interface and supersedes this
// without touching a call site; that is what the seam is for.
func (a *Adapter) CountInputTokens(req *canonical.Request, model string) (int, bool) {
	if req == nil {
		return 0, false
	}
	// An unknown model is a model whose profile may not apply. Declining is
	// always legal and leaves the caller's own estimate in place; guessing
	// would produce a figure the caller could not distinguish from a measured
	// one.
	known := false
	for _, mc := range a.DeclareCapabilities() {
		if mc.Model == model {
			known = true
			break
		}
	}
	if !known {
		return 0, false
	}
	return provider.StructuralTokens(req, tokenizerProfile), true
}

// tokenizerProfile is this provider's structural accounting.
//
// The framing figures are deliberately generous. A reservation that rounds down
// systematically under-reserves, and across a long conversation that drift is
// one-directional rather than self-cancelling — so where the honest answer is a
// range, this takes the upper end.
var tokenizerProfile = provider.TokenizerProfile{
	BytesPerToken:      4,
	RequestOverhead:    8,
	PerMessageOverhead: 5,
	PerToolOverhead:    16,
	// Vision tokens scale with the image's dimensions, which are not knowable
	// from a URL without fetching it — and a fetch inside the admission decision
	// would put a network call on the path that exists to be cheap. A flat
	// figure is wrong for any specific image, right about the magnitude, and
	// never zero.
	PerImageTokens: 1400,
}
