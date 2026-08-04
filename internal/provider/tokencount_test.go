package provider_test

import (
	"encoding/json"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

func profile() provider.TokenizerProfile {
	return provider.TokenizerProfile{
		BytesPerToken:      4,
		RequestOverhead:    8,
		PerMessageOverhead: 5,
		PerToolOverhead:    16,
		PerImageTokens:     1400,
	}
}

func textRequest(text string) *canonical.Request {
	return &canonical.Request{
		Model:    canonical.Target{Logical: "chat"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent(text)}},
	}
}

// TestStructuralTokensCountsWhatALengthHeuristicCannotSee is the whole reason
// ADR-0016 phase 2 buys anything.
//
// bytes/4 over the raw body is blind to per-message framing, to tool schemas
// that are serialized into the prompt on every turn, and to media that expands
// to a block of visual tokens unrelated to its URL's length. It is blind in the
// direction that UNDER-reserves, which is the dangerous direction for a hard
// ceiling: the request is admitted, the spend happens, and the overage is
// discovered at settle when it is too late to refuse.
func TestStructuralTokensCountsWhatALengthHeuristicCannotSee(t *testing.T) {
	p := profile()
	const prompt = "What is the capital of France?"

	plain := provider.StructuralTokens(textRequest(prompt), p)
	naive := len(prompt) / p.BytesPerToken

	if plain <= naive {
		t.Errorf("structural = %d, naive = %d; framing overhead was not counted, "+
			"so the estimate is at best equal to the one it replaces", plain, naive)
	}

	// A tool schema is the cost callers are most surprised by, because nothing
	// in their code makes it look like prompt.
	withTool := textRequest(prompt)
	withTool.Tools = []canonical.Tool{{
		Type: "function",
		Function: canonical.ToolFunction{
			Name:        "get_weather",
			Description: "Return the current weather for a city.",
			Parameters: json.RawMessage(`{"type":"object","properties":` +
				`{"city":{"type":"string","description":"The city name"},` +
				`"unit":{"type":"string","enum":["c","f"]}},"required":["city"]}`),
		},
	}}

	tooled := provider.StructuralTokens(withTool, p)
	if tooled <= plain {
		t.Errorf("declaring a tool did not raise the estimate (%d -> %d); a schema "+
			"billed on every turn would be invisible to the reservation", plain, tooled)
	}

	// An image is a block of visual tokens, not a short URL.
	withImage := textRequest(prompt)
	withImage.Messages[0].Content.Parts = []canonical.ContentPart{{
		Type:   canonical.PartImage,
		Source: &canonical.MediaSource{Kind: canonical.SourceURL, URL: "https://x.test/a.png"},
	}}

	imaged := provider.StructuralTokens(withImage, p)
	if imaged-plain < p.PerImageTokens {
		t.Errorf("an image added %d tokens, want at least %d; costing it by URL "+
			"length is how a vision request gets admitted against a text-sized "+
			"reservation", imaged-plain, p.PerImageTokens)
	}
}

// TestStructuralTokensRoundsUp guards the direction of the error. Across a long
// conversation the drift from rounding down is one-directional rather than
// self-cancelling, so it accumulates into a real under-reservation.
func TestStructuralTokensRoundsUp(t *testing.T) {
	p := provider.TokenizerProfile{BytesPerToken: 4}

	// 5 bytes is 1.25 tokens. Rounding down loses the remainder every time.
	got := provider.StructuralTokens(textRequest("abcde"), p)
	if got != 2 {
		t.Errorf("5 bytes at 4 bytes/token = %d, want 2 (rounded up)", got)
	}
}

// TestACounterMayAlwaysDecline asserts the contract that keeps the refinement
// safe to add: returning false is legal everywhere and leaves the caller's own
// estimate in place. A counter that guessed rather than declining would produce
// a figure the caller could not tell apart from a measured one.
func TestACounterMayAlwaysDecline(t *testing.T) {
	reg := provider.NewRegistry()
	if _, ok := reg.CountInputTokens(textRequest("hi"), provider.Target{
		Provider: "nobody", Model: "nothing",
	}); ok {
		t.Error("an unregistered target produced a count")
	}
	if _, ok := reg.CountInputTokens(nil, provider.Target{Provider: "p", Model: "m"}); ok {
		t.Error("a nil request produced a count")
	}
}
