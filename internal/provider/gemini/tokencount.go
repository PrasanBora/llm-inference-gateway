package gemini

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

// tokenizerProfile is this provider's structural accounting. See the anthropic
// adapter's equivalent for why the framing figures round up.
var tokenizerProfile = provider.TokenizerProfile{
	BytesPerToken:      4,
	RequestOverhead:    4,
	PerMessageOverhead: 4,
	PerToolOverhead:    14,
	PerImageTokens:     1300,
}
