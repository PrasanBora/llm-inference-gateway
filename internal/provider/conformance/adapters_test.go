package conformance_test

// The conformance registry: every adapter in the tree is run through the suite
// from here (06-provider-abstraction §8).
//
// One file rather than one per adapter package, because 06 §8's claim is about
// the SET: "portable requests produce equivalent canonical responses to existing
// providers". Keeping every subject side by side makes onboarding provider N+1 a
// visible, ~40-line diff in one obvious place, and makes the cross-adapter
// equivalence test at the bottom possible at all.
//
// The vendor-aware predicates in each subject are the only vendor knowledge in
// this file, and they exist because the alternative — teaching the suite three
// wire formats — would put provider knowledge outside an adapter and break
// 06 §4.2.

import (
	"context"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/anthropic"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/conformance"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/gemini"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider/openai"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// testCredential is a stand-in provider key. It is deliberately not shaped like
// any real credential so the CI credential scan does not flag it (see the note on
// providerSecret in internal/ingress/server_test.go).
const testCredential = "not-a-real-key-for-tests-only"

// anthropicSubject: the system prompt is a TOP-LEVEL field and sampling
// parameters are rejected outright.
func anthropicSubject() conformance.Subject {
	return conformance.Subject{
		New: func(baseURL string) provider.Adapter {
			return anthropic.New(anthropic.WithBaseURL(baseURL), anthropic.WithAPIKey(testCredential))
		},
		Model: "claude-sonnet-5",

		SentSystemPrompt: func(body map[string]any) bool {
			blocks, ok := body["system"].([]any)
			if !ok {
				return false
			}
			for _, b := range blocks {
				if m, ok := b.(map[string]any); ok && m["text"] == conformance.SystemPrompt {
					return true
				}
			}
			return false
		},

		// Unreachable for this provider: the capability is declared false, so the
		// suite asserts capability_unsupported instead of calling this. It is
		// still supplied, because a predicate that would return false is the
		// correct answer to "did the temperature arrive?" here.
		SentSamplingParams: func(body map[string]any) bool {
			_, ok := body["temperature"]
			return ok
		},

		SentToolDeclaration: func(body map[string]any, name string) bool {
			tools, ok := body["tools"].([]any)
			if !ok {
				return false
			}
			for _, tool := range tools {
				m, ok := tool.(map[string]any)
				if !ok || m["name"] != name {
					continue
				}
				// The schema must survive the flat input_schema translation, not
				// just the name (06 §5.2a).
				schema, ok := m["input_schema"].(map[string]any)
				if !ok {
					return false
				}
				_, hasProps := schema["properties"]
				return hasProps
			}
			return false
		},

		VendorVocabulary: []string{"input_schema", "stop_reason", "toolu_"},
	}
}

// openaiSubject: the system prompt is a MESSAGE ROLE and sampling parameters are
// accepted — the inverse of the Anthropic subject on both axes.
func openaiSubject() conformance.Subject {
	return conformance.Subject{
		New: func(baseURL string) provider.Adapter {
			return openai.New(openai.WithBaseURL(baseURL), openai.WithAPIKey(testCredential))
		},
		Model: "gpt-5-mini",

		SentSystemPrompt: func(body map[string]any) bool {
			messages, ok := body["messages"].([]any)
			if !ok {
				return false
			}
			for _, msg := range messages {
				m, ok := msg.(map[string]any)
				if ok && m["role"] == "system" && m["content"] == conformance.SystemPrompt {
					return true
				}
			}
			return false
		},

		SentSamplingParams: func(body map[string]any) bool {
			temp, ok := body["temperature"].(float64)
			return ok && temp == conformance.FixtureTemperature
		},

		SentToolDeclaration: func(body map[string]any, name string) bool {
			tools, ok := body["tools"].([]any)
			if !ok {
				return false
			}
			for _, tool := range tools {
				m, ok := tool.(map[string]any)
				if !ok || m["type"] != "function" {
					continue
				}
				fn, ok := m["function"].(map[string]any)
				if !ok || fn["name"] != name {
					continue
				}
				_, hasParams := fn["parameters"]
				return hasParams
			}
			return false
		},

		VendorVocabulary: []string{"chatcmpl_", "prompt_tokens_details", "json_schema"},
	}
}

// geminiSubject: the system prompt is a DISTINCT OBJECT, the conversation is
// contents/parts, and tool declarations nest under functionDeclarations.
func geminiSubject() conformance.Subject {
	return conformance.Subject{
		New: func(baseURL string) provider.Adapter {
			return gemini.New(gemini.WithBaseURL(baseURL), gemini.WithAPIKey(testCredential))
		},
		Model: "gemini-2.5-flash",

		SentSystemPrompt: func(body map[string]any) bool {
			instruction, ok := body["systemInstruction"].(map[string]any)
			if !ok {
				return false
			}
			parts, ok := instruction["parts"].([]any)
			if !ok {
				return false
			}
			for _, p := range parts {
				if m, ok := p.(map[string]any); ok && m["text"] == conformance.SystemPrompt {
					return true
				}
			}
			return false
		},

		SentSamplingParams: func(body map[string]any) bool {
			cfg, ok := body["generationConfig"].(map[string]any)
			if !ok {
				return false
			}
			temp, ok := cfg["temperature"].(float64)
			return ok && temp == conformance.FixtureTemperature
		},

		SentToolDeclaration: func(body map[string]any, name string) bool {
			groups, ok := body["tools"].([]any)
			if !ok {
				return false
			}
			for _, group := range groups {
				g, ok := group.(map[string]any)
				if !ok {
					continue
				}
				decls, ok := g["functionDeclarations"].([]any)
				if !ok {
					continue
				}
				for _, decl := range decls {
					d, ok := decl.(map[string]any)
					if !ok || d["name"] != name {
						continue
					}
					_, hasParams := d["parameters"]
					return hasParams
				}
			}
			return false
		},

		VendorVocabulary: []string{"inlineData", "toolConfig", "functionCallingConfig", "modelVersion"},
	}
}

func TestAnthropicAdapterConformance(t *testing.T) {
	conformance.Run(t, anthropicSubject())
}

func TestOpenAIAdapterConformance(t *testing.T) {
	conformance.Run(t, openaiSubject())
}

func TestGeminiAdapterConformance(t *testing.T) {
	conformance.Run(t, geminiSubject())
}

// TestEveryAdapterServesTheSameCanonicalRequest is the Phase 2 gate itself: "the
// same canonical request, unchanged, is served correctly by all implemented
// providers".
//
// Run separately from the per-adapter suites because it asserts something none of
// them can: that the canonical responses AGREE. An adapter can pass its own
// conformance run while producing a subtly different canonical shape — a
// different object string, a stringly-typed usage total, content wrapped
// differently — and only a side-by-side comparison catches it. Equivalence, not
// individual correctness, is what makes a provider swappable.
func TestEveryAdapterServesTheSameCanonicalRequest(t *testing.T) {
	subjects := map[string]conformance.Subject{
		"anthropic": anthropicSubject(),
		"openai":    openaiSubject(),
		"gemini":    geminiSubject(),
	}

	type outcome struct {
		object       string
		model        string
		role         canonical.Role
		content      string
		finishReason canonical.FinishReason
		promptTokens int
		outputTokens int
		totalTokens  int
		streamedText string
		streamFinish canonical.FinishReason
		toolName     string
		toolArgs     string
		toolFinish   canonical.FinishReason
	}

	results := make(map[string]outcome, len(subjects))

	for name, s := range subjects {
		t.Run(name, func(t *testing.T) {
			mock := mockprovider.New()
			server := mock.Start()
			t.Cleanup(server.Close)

			adapter := s.New(server.URL)
			target := provider.Target{Provider: adapter.Name(), Model: s.Model}

			// Unary, from the shared fixture — byte-identical across adapters.
			resp, err := adapter.Complete(context.Background(), conformance.ChatRequest(), target)
			if err != nil {
				t.Fatalf("unary: %v", err)
			}

			got := outcome{
				object:       resp.Object,
				model:        resp.Model,
				role:         resp.Choices[0].Message.Role,
				finishReason: resp.Choices[0].FinishReason,
				promptTokens: resp.Usage.PromptTokens,
				outputTokens: resp.Usage.CompletionTokens,
				totalTokens:  resp.Usage.TotalTokens,
			}
			if resp.Choices[0].Message.Content != nil {
				got.content = *resp.Choices[0].Message.Content
			}

			// Streaming, same fixture.
			streamReq := conformance.ChatRequest()
			streamReq.Stream = true
			stream, err := adapter.Stream(context.Background(), streamReq, target)
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			tr := conformance.Drain(t, stream)
			got.streamedText = tr.Text
			got.streamFinish = tr.FinishReason

			// Tool calls, same fixture.
			mock.DefaultBehavior = mockprovider.BehaviorToolCall
			toolResp, err := adapter.Complete(context.Background(), conformance.ToolRequest(), target)
			if err != nil {
				t.Fatalf("tool call: %v", err)
			}
			got.toolFinish = toolResp.Choices[0].FinishReason
			if len(toolResp.Choices[0].Message.ToolCalls) > 0 {
				tc := toolResp.Choices[0].Message.ToolCalls[0]
				got.toolName = tc.Function.Name
				got.toolArgs = tc.Function.Arguments
			}

			results[name] = got
		})
	}

	if len(results) != len(subjects) {
		t.Fatalf("only %d of %d adapters produced a result", len(results), len(subjects))
	}

	// Compare every adapter against one arbitrary reference. Which one is the
	// reference does not matter and must not: if it did, the canonical model
	// would be privileging a provider, which is the trap 06 §10.1 rejects.
	var refName string
	var ref outcome
	for name, got := range results {
		if refName == "" {
			refName, ref = name, got
			continue
		}
		if got != ref {
			t.Errorf("adapter %q and adapter %q produced DIFFERENT canonical results for "+
				"the same canonical request, so they are not swappable:\n  %s: %+v\n  %s: %+v",
				name, refName, name, got, refName, ref)
		}
	}

	// A sanity floor on the reference itself: an all-zero outcome would compare
	// equal across adapters and prove nothing.
	if ref.content == "" || ref.finishReason != canonical.FinishStop ||
		ref.streamedText == "" || ref.toolName == "" || ref.totalTokens == 0 {
		t.Fatalf("the reference outcome is degenerate, so the equality above is vacuous: %+v", ref)
	}
}
