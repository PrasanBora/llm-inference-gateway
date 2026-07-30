package cache

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func ptrInt(v int) *int           { return &v }
func ptrInt64(v int64) *int64     { return &v }
func ptrFloat(v float64) *float64 { return &v }
func ptrStr(v string) *string     { return &v }
func testScope() Scope {
	return Scope{Tenant: "acme", Product: "support-bot", Environment: "prod", Policy: "bundle-a"}
}

// fullRequest builds a request with EVERY correctness-affecting field populated,
// including the two maps whose Go iteration order is randomized. The determinism
// test below rebuilds this on every iteration precisely so map ordering has a
// fresh chance to differ.
func fullRequest() *canonical.Request {
	return &canonical.Request{
		Model: canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{
			{Role: canonical.RoleSystem, Content: canonical.TextContent("You are terse.")},
			{Role: canonical.RoleUser, Content: canonical.Content{Parts: []canonical.ContentPart{
				{Type: canonical.PartText, Text: "describe this"},
				{Type: canonical.PartImage, Source: &canonical.MediaSource{
					Kind: canonical.SourceBase64, MediaType: "image/png", Data: "AAAB",
				}},
				{Type: canonical.PartImage, Source: &canonical.MediaSource{
					Kind: canonical.SourceURL, MediaType: "image/jpeg", URL: "https://x/y.jpg",
				}},
			}}},
			{Role: canonical.RoleAssistant, Content: canonical.TextContent(""), ToolCalls: []canonical.ToolCall{
				{ID: "call_1", Type: toolTypeFunction, Function: canonical.ToolCallFunction{
					Name: "lookup", Arguments: `{"q":"a"}`,
				}},
			}},
			{Role: canonical.RoleTool, ToolCallID: "call_1", Content: canonical.TextContent("result")},
		},
		MaxTokens:        ptrInt(256),
		Temperature:      ptrFloat(0),
		TopP:             ptrFloat(0.9),
		Stop:             []string{"\n\n", "END"},
		FrequencyPenalty: ptrFloat(0.1),
		PresencePenalty:  ptrFloat(-0.2),
		Seed:             ptrInt64(42),
		ResponseFormat: &canonical.ResponseFormat{
			Type:   "json_schema",
			Schema: json.RawMessage(`{"type":"object","properties":{"a":{"type":"string"},"b":{"type":"number"}}}`),
		},
		Tools: []canonical.Tool{
			{Type: toolTypeFunction, Function: canonical.ToolFunction{
				Name: "lookup", Description: "look something up",
				Parameters: json.RawMessage(`{"type":"object","required":["q"]}`),
			}},
			{Type: toolTypeFunction, Function: canonical.ToolFunction{
				Name: "search", Description: "search",
				Parameters: json.RawMessage(`{"type":"object"}`),
			}},
		},
		ToolChoice: &canonical.ToolChoice{Mode: "auto"},
		Routing: &canonical.RoutingHints{
			Prefer: []string{"anthropic", "openai"}, Exclude: []string{"provider-x"},
			MaxLatencyMS: 3000, Optimize: "cost",
		},
		Metadata: map[string]string{"feature": "reply-suggestions", "tenant": "acme", "trace": "t-1"},
		User:     "end-user-77",
		ProviderOptions: map[string]json.RawMessage{
			"anthropic": json.RawMessage(`{"top_k":40}`),
			"openai":    json.RawMessage(`{"logit_bias":{"50256":-100}}`),
			"zeta":      json.RawMessage(`{"a":1,"b":2}`),
		},
	}
}

func mustKey(t *testing.T, scope Scope, req *canonical.Request, opts KeyOptions) Key {
	t.Helper()
	k, err := DeriveKey(scope, req, opts)
	if err != nil {
		t.Fatalf("DeriveKey: %v", err)
	}
	return k
}

// TestDeriveKeyIsDeterministicAcrossManyRuns is the map-ordering test.
//
// A single-run comparison cannot catch unsorted map iteration: Go randomizes the
// order per range, so one derivation may happen to agree with another. Looping
// over a freshly-built request with three-key maps makes disagreement
// overwhelmingly likely if any map is iterated unsorted.
func TestDeriveKeyIsDeterministicAcrossManyRuns(t *testing.T) {
	opts := KeyOptions{
		SemanticsVersion: "1",
		// Exercise the metadata path too, since it is map-backed.
		MetadataFields: []string{"tenant", "feature"},
		IncludeUser:    true,
	}
	want := mustKey(t, testScope(), fullRequest(), opts)

	const runs = 2000
	for i := 0; i < runs; i++ {
		got := mustKey(t, testScope(), fullRequest(), opts)
		if got.Full != want.Full {
			t.Fatalf("run %d: key is not deterministic\n got %s\nwant %s", i, got.Full, want.Full)
		}
		if got.Prefix != want.Prefix {
			t.Fatalf("run %d: prefix is not deterministic: %s vs %s", i, got.Prefix, want.Prefix)
		}
	}
}

// TestDeriveKeyDeclaredFieldOrderIsIrrelevant asserts that the ORDER the operator
// lists KeyedMetadataFields in cannot change the key.
func TestDeriveKeyDeclaredFieldOrderIsIrrelevant(t *testing.T) {
	a := mustKey(t, testScope(), fullRequest(), KeyOptions{MetadataFields: []string{"tenant", "feature"}})
	b := mustKey(t, testScope(), fullRequest(), KeyOptions{MetadataFields: []string{"feature", "tenant"}})
	if a.Full != b.Full {
		t.Fatalf("config list order changed the key:\n%s\n%s", a.Full, b.Full)
	}
}

// TestDeriveKeyChangesOnEveryCorrectnessAffectingField is the under-keying test
// (07 §4.2): omitting a correctness-affecting field is not a smaller cache, it is
// a cache that returns wrong answers. Every mutation below can change the answer,
// so every mutation must change the key.
func TestDeriveKeyChangesOnEveryCorrectnessAffectingField(t *testing.T) {
	opts := KeyOptions{SemanticsVersion: "1", MetadataFields: []string{"tenant"}, IncludeUser: true}
	base := mustKey(t, testScope(), fullRequest(), opts)

	mutations := map[string]func(*canonical.Request){
		"model logical":            func(r *canonical.Request) { r.Model.Logical = "chat-fast" },
		"model selector present":   func(r *canonical.Request) { r.Model.Select = &canonical.Selector{Optimize: "cost"} },
		"system prompt":            func(r *canonical.Request) { r.Messages[0].Content = canonical.TextContent("Respond in French.") },
		"user message text":        func(r *canonical.Request) { r.Messages[1].Content.Parts[0].Text = "describe that" },
		"message role":             func(r *canonical.Request) { r.Messages[0].Role = canonical.RoleUser },
		"message order":            func(r *canonical.Request) { r.Messages[0], r.Messages[1] = r.Messages[1], r.Messages[0] },
		"message dropped":          func(r *canonical.Request) { r.Messages = r.Messages[:3] },
		"tool_call_id":             func(r *canonical.Request) { r.Messages[3].ToolCallID = "call_2" },
		"assistant tool call name": func(r *canonical.Request) { r.Messages[2].ToolCalls[0].Function.Name = "other" },
		"assistant tool call args": func(r *canonical.Request) { r.Messages[2].ToolCalls[0].Function.Arguments = `{"q":"b"}` },
		"max_tokens":               func(r *canonical.Request) { r.MaxTokens = ptrInt(257) },
		"max_tokens unset":         func(r *canonical.Request) { r.MaxTokens = nil },
		"temperature":              func(r *canonical.Request) { r.Temperature = ptrFloat(0.7) },
		"temperature unset":        func(r *canonical.Request) { r.Temperature = nil },
		"top_p":                    func(r *canonical.Request) { r.TopP = ptrFloat(0.95) },
		"stop content":             func(r *canonical.Request) { r.Stop = []string{"\n\n", "STOP"} },
		"stop order":               func(r *canonical.Request) { r.Stop = []string{"END", "\n\n"} },
		"frequency_penalty":        func(r *canonical.Request) { r.FrequencyPenalty = ptrFloat(0.11) },
		"presence_penalty":         func(r *canonical.Request) { r.PresencePenalty = ptrFloat(-0.21) },
		"seed":                     func(r *canonical.Request) { r.Seed = ptrInt64(43) },
		"seed unset":               func(r *canonical.Request) { r.Seed = nil },
		"response_format type":     func(r *canonical.Request) { r.ResponseFormat.Type = "json_object" },
		"response_format schema":   func(r *canonical.Request) { r.ResponseFormat.Schema = json.RawMessage(`{"type":"array"}`) },
		"response_format unset":    func(r *canonical.Request) { r.ResponseFormat = nil },
		"tool name":                func(r *canonical.Request) { r.Tools[0].Function.Name = "lookup2" },
		"tool description":         func(r *canonical.Request) { r.Tools[0].Function.Description = "look it up" },
		"tool parameters":          func(r *canonical.Request) { r.Tools[0].Function.Parameters = json.RawMessage(`{"type":"string"}`) },
		"tool order":               func(r *canonical.Request) { r.Tools[0], r.Tools[1] = r.Tools[1], r.Tools[0] },
		"tool dropped":             func(r *canonical.Request) { r.Tools = r.Tools[:1] },
		"tool_choice mode":         func(r *canonical.Request) { r.ToolChoice = &canonical.ToolChoice{Mode: "required"} },
		"tool_choice name":         func(r *canonical.Request) { r.ToolChoice = &canonical.ToolChoice{Name: "lookup"} },
		"tool_choice unset":        func(r *canonical.Request) { r.ToolChoice = nil },
		"routing prefer":           func(r *canonical.Request) { r.Routing.Prefer = []string{"openai", "anthropic"} },
		"routing exclude":          func(r *canonical.Request) { r.Routing.Exclude = nil },
		"routing max_latency":      func(r *canonical.Request) { r.Routing.MaxLatencyMS = 1000 },
		"routing optimize":         func(r *canonical.Request) { r.Routing.Optimize = "latency" },
		"routing unset":            func(r *canonical.Request) { r.Routing = nil },
		"part type":                func(r *canonical.Request) { r.Messages[1].Content.Parts[1].Type = canonical.PartFile },
		"part media type":          func(r *canonical.Request) { r.Messages[1].Content.Parts[1].Source.MediaType = "image/gif" },
		"part source kind":         func(r *canonical.Request) { r.Messages[1].Content.Parts[1].Source.Kind = canonical.SourceURL },
		"part inline data":         func(r *canonical.Request) { r.Messages[1].Content.Parts[1].Source.Data = "AAAC" },
		"part url":                 func(r *canonical.Request) { r.Messages[1].Content.Parts[2].Source.URL = "https://x/z.jpg" },
		"part dropped":             func(r *canonical.Request) { r.Messages[1].Content.Parts = r.Messages[1].Content.Parts[:2] },
		"provider_options value":   func(r *canonical.Request) { r.ProviderOptions["anthropic"] = json.RawMessage(`{"top_k":41}`) },
		"provider_options key":     func(r *canonical.Request) { delete(r.ProviderOptions, "zeta") },
		"keyed metadata value":     func(r *canonical.Request) { r.Metadata["tenant"] = "other-corp" },
		"keyed metadata absent":    func(r *canonical.Request) { delete(r.Metadata, "tenant") },
		"user":                     func(r *canonical.Request) { r.User = "end-user-78" },
	}

	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			req := fullRequest()
			mutate(req)
			got := mustKey(t, testScope(), req, opts)
			if got.Full == base.Full {
				t.Fatalf("mutating %q did not change the key — the field is not in the key material", name)
			}
		})
	}
}

// TestDeriveKeySemanticsVersionInvalidatesEverything covers the global purge lever
// (07 §4.2, §8.3): bumping the version must make every prior key unreachable.
func TestDeriveKeySemanticsVersionInvalidatesEverything(t *testing.T) {
	v1 := mustKey(t, testScope(), fullRequest(), KeyOptions{SemanticsVersion: "1"})
	v2 := mustKey(t, testScope(), fullRequest(), KeyOptions{SemanticsVersion: "2"})
	if v1.Full == v2.Full {
		t.Fatal("bumping the semantics version left the key reachable")
	}
	if v1.Prefix == v2.Prefix {
		t.Fatal("bumping the semantics version left the purge prefix unchanged")
	}
}

// TestDeriveKeyExcludedFieldsDoNotChangeIt asserts the deliberate exclusions. Each
// of these fields cannot change the answer, so keying it would only cost hit rate
// (07 §4.2's over-keying error).
func TestDeriveKeyExcludedFieldsDoNotChangeIt(t *testing.T) {
	// Defaults: metadata and user are NOT keyed.
	opts := KeyOptions{SemanticsVersion: "1"}
	base := mustKey(t, testScope(), fullRequest(), opts)

	mutations := map[string]func(*canonical.Request){
		// Delivery shape, not content: a cached unary answer is replayed as a
		// stream and vice versa (07 §7.2).
		"stream flag": func(r *canonical.Request) { r.Stream = true },
		// The directive controls cache behavior, not generation.
		"cache directive mode": func(r *canonical.Request) { r.Cache = &canonical.CacheControl{Mode: "allow"} },
		"cache directive ttl":  func(r *canonical.Request) { r.Cache = &canonical.CacheControl{TTLSeconds: 30} },
		// Attribution tags: 07 §4.2's named over-keying hazard.
		"metadata value": func(r *canonical.Request) { r.Metadata["trace"] = "t-2" },
		"metadata added": func(r *canonical.Request) { r.Metadata["request_id"] = "abc" },
		// End-user id: abuse tracing, not generation.
		"user": func(r *canonical.Request) { r.User = "someone-else" },
	}

	for name, mutate := range mutations {
		t.Run(name, func(t *testing.T) {
			req := fullRequest()
			mutate(req)
			got := mustKey(t, testScope(), req, opts)
			if got.Full != base.Full {
				t.Fatalf("mutating %q changed the key; it is deliberately excluded", name)
			}
		})
	}
}

// TestDeriveKeyNoCrossTenantCollision is the hard isolation test (07 §4.4, §11,
// 14 §5). Byte-identical requests under different scopes must never collide, and
// the scope framing must be unambiguous: a scope whose fields concatenate to the
// same string as another scope's must still produce a distinct key.
func TestDeriveKeyNoCrossTenantCollision(t *testing.T) {
	scopes := []Scope{
		{Tenant: "acme", Product: "support-bot", Environment: "prod", Policy: "bundle-a"},
		{Tenant: "acme", Product: "support-bot", Environment: "staging", Policy: "bundle-a"},
		{Tenant: "acme", Product: "support-bot", Environment: "prod", Policy: "bundle-b"},
		{Tenant: "acme", Product: "other-bot", Environment: "prod", Policy: "bundle-a"},
		{Tenant: "globex", Product: "support-bot", Environment: "prod", Policy: "bundle-a"},
		{},
		{Tenant: "acme"},
		{Product: "acme"},
		{Environment: "acme"},
		{Policy: "acme"},

		// The ambiguity family. Under naive `tenant + ":" + product + ...`
		// concatenation these would all produce identical key material — which is
		// a cross-tenant hit, the single worst bug this system can have (14 §5).
		{Tenant: "a", Product: "b", Environment: "c", Policy: "d"},
		{Tenant: "a:b", Product: "c", Environment: "d"},
		{Tenant: "a", Product: "b:c", Environment: "d"},
		{Tenant: "a:b:c:d"},
		{Tenant: "a:b:c", Policy: "d"},
		{Tenant: "", Product: "a:b:c:d"},

		// Prefix-shifting family: "ab"+"c" vs "a"+"bc".
		{Tenant: "ab", Product: "c"},
		{Tenant: "a", Product: "bc"},
	}

	req := fullRequest()
	seenFull := make(map[string]Scope, len(scopes))
	seenPrefix := make(map[string]Scope, len(scopes))

	for _, s := range scopes {
		k := mustKey(t, s, req, KeyOptions{SemanticsVersion: "1"})
		if prev, dup := seenFull[k.Full]; dup {
			t.Fatalf("CROSS-TENANT COLLISION: scopes %+v and %+v produced the same key %s", prev, s, k.Full)
		}
		seenFull[k.Full] = s

		// The plaintext scope prefix is defense-in-depth (07 §4.4). It is not the
		// authoritative isolation — that lives in the request digest's preimage —
		// but a collision here would break scope-level purge, so it is asserted
		// too.
		if prev, dup := seenPrefix[k.Prefix]; dup {
			t.Fatalf("scope prefix collision: %+v and %+v both map to %s", prev, s, k.Prefix)
		}
		seenPrefix[k.Prefix] = s
	}
}

// TestDeriveKeyScopeIsInsideTheDigestNotJustThePrefix guards the property that
// makes isolation structural: the scope must be part of the HASHED material, not
// only a string prefix. If it were only a prefix, a code path that assembled the
// key without it would silently widen every lookup to every tenant.
func TestDeriveKeyScopeIsInsideTheDigestNotJustThePrefix(t *testing.T) {
	req := fullRequest()
	a := mustKey(t, Scope{Tenant: "acme"}, req, KeyOptions{SemanticsVersion: "1"})
	b := mustKey(t, Scope{Tenant: "globex"}, req, KeyOptions{SemanticsVersion: "1"})

	// Strip the prefix from each and compare only the request digests.
	digestA := a.Full[len(a.Prefix):]
	digestB := b.Full[len(b.Prefix):]
	if digestA == digestB {
		t.Fatal("the request digest ignores the scope; isolation rests only on the key prefix")
	}
	if len(digestA) != 64 {
		t.Fatalf("expected a full-width SHA-256 hex digest, got %d chars", len(digestA))
	}
}

// TestScopeOfUsesOnlyThePrincipal asserts the scope is derived from the credential
// and never from the caller-controlled body (05 §3, 14 §5).
func TestScopeOfUsesOnlyThePrincipal(t *testing.T) {
	p := auth.Principal{
		Team: "acme", Product: "bot", Environment: "prod",
		KeyID: "key-1", PolicyRef: "bundle-a", Scopes: []string{"models:*"},
	}
	got := ScopeOf(p)
	want := Scope{Tenant: "acme", Product: "bot", Environment: "prod", Policy: "bundle-a"}
	if got != want {
		t.Fatalf("ScopeOf = %+v, want %+v", got, want)
	}

	// A key rotation issues a new credential for the same principal. It must not
	// discard the warm cache, so the key id is deliberately not in the scope.
	rotated := p
	rotated.KeyID = "key-2"
	if ScopeOf(rotated) != got {
		t.Fatal("rotating the credential changed the isolation scope; the warm cache would be discarded")
	}
}

// TestCanonicalJSONFoldsKeyOrder covers 07 §4.1's stable-serialization
// requirement: logically-identical objects must hash identically regardless of the
// field order the caller sent.
func TestCanonicalJSONFoldsKeyOrder(t *testing.T) {
	a := fullRequest()
	a.Tools[0].Function.Parameters = json.RawMessage(
		`{"type":"object","required":["q"],"properties":{"q":{"type":"string"}}}`)
	b := fullRequest()
	b.Tools[0].Function.Parameters = json.RawMessage(
		`{"properties":{"q":{"type":"string"}},"required":["q"],"type":"object"}`)

	ka := mustKey(t, testScope(), a, KeyOptions{})
	kb := mustKey(t, testScope(), b, KeyOptions{})
	if ka.Full != kb.Full {
		t.Fatal("schemas differing only in key order produced different keys")
	}
}

// TestCanonicalJSONDoesNotFoldMeaningfulDifferences asserts the fold is narrow: it
// reorders object keys and nothing else.
func TestCanonicalJSONDoesNotFoldMeaningfulDifferences(t *testing.T) {
	cases := [][2]string{
		// Array order is meaningful in JSON Schema.
		{`{"enum":["a","b"]}`, `{"enum":["b","a"]}`},
		// Number literals are carried through verbatim rather than re-rendered,
		// so a large integer keeps its precision.
		{`{"n":10000000000000000001}`, `{"n":10000000000000000002}`},
		// Distinct values stay distinct.
		{`{"n":1}`, `{"n":2}`},
	}
	for i, pair := range cases {
		t.Run(fmt.Sprintf("case%d", i), func(t *testing.T) {
			a, b := fullRequest(), fullRequest()
			a.Tools[0].Function.Parameters = json.RawMessage(pair[0])
			b.Tools[0].Function.Parameters = json.RawMessage(pair[1])
			if mustKey(t, testScope(), a, KeyOptions{}).Full == mustKey(t, testScope(), b, KeyOptions{}).Full {
				t.Fatalf("%s and %s folded together", pair[0], pair[1])
			}
		})
	}
}

// TestCanonicalJSONHandlesInvalidInput asserts that unparseable schema bytes do
// not panic and stay distinguished byte-for-byte.
func TestCanonicalJSONHandlesInvalidInput(t *testing.T) {
	a, b := fullRequest(), fullRequest()
	a.Tools[0].Function.Parameters = json.RawMessage(`{not json`)
	b.Tools[0].Function.Parameters = json.RawMessage(`{also not json`)

	ka := mustKey(t, testScope(), a, KeyOptions{})
	kb := mustKey(t, testScope(), b, KeyOptions{})
	if ka.Full == kb.Full {
		t.Fatal("two different invalid schemas produced the same key")
	}
	// And the same invalid bytes must still be deterministic.
	if mustKey(t, testScope(), a, KeyOptions{}).Full != ka.Full {
		t.Fatal("invalid schema bytes derived non-deterministically")
	}
}

// TestDeriveKeyDistinguishesTextFromSingleTextPart asserts the content-kind tag:
// a bare string body and a one-element parts array are different requests on the
// wire and are kept distinct.
func TestDeriveKeyDistinguishesTextFromSingleTextPart(t *testing.T) {
	a := &canonical.Request{
		Model:    canonical.Target{Logical: "m"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
	}
	b := &canonical.Request{
		Model: canonical.Target{Logical: "m"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.Content{
			Parts: []canonical.ContentPart{{Type: canonical.PartText, Text: "hi"}},
		}}},
	}
	if mustKey(t, testScope(), a, KeyOptions{}).Full == mustKey(t, testScope(), b, KeyOptions{}).Full {
		t.Fatal("a text body and a single text part folded together")
	}
}

// TestDeriveKeyNoWhitespaceOrCaseFolding documents the deliberate decision NOT to
// fold cosmetic string differences (07 §4.1's conservatism clause). Two strings
// that tokenize differently must not share an entry.
func TestDeriveKeyNoWhitespaceOrCaseFolding(t *testing.T) {
	variants := []string{"How do I reset my password?", "how do i reset my password?",
		"How do I reset my password? ", " How do I reset my password?", "How do I reset my password?\n"}

	seen := make(map[string]string, len(variants))
	for _, text := range variants {
		req := &canonical.Request{
			Model:    canonical.Target{Logical: "m"},
			Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent(text)}},
		}
		k := mustKey(t, testScope(), req, KeyOptions{})
		if prev, dup := seen[k.Full]; dup {
			t.Fatalf("%q and %q folded together; the exact tier must assert byte identity", prev, text)
		}
		seen[k.Full] = text
	}
}

// TestDeriveKeySelectorRequiresIsOrderInsensitive covers the one deliberate fold:
// required capabilities are set semantics by construction (05 §5.1), so two
// orderings select the same models and may share an entry.
func TestDeriveKeySelectorRequiresIsOrderInsensitive(t *testing.T) {
	mk := func(caps ...canonical.Capability) Key {
		req := &canonical.Request{
			Model:    canonical.Target{Select: &canonical.Selector{Requires: caps, Optimize: "cost"}},
			Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
		}
		return mustKey(t, testScope(), req, KeyOptions{})
	}
	a := mk(canonical.CapTools, canonical.CapStreaming)
	b := mk(canonical.CapStreaming, canonical.CapTools)
	if a.Full != b.Full {
		t.Fatal("reordering a capability set changed the key; the set semantics were not folded")
	}
}

// TestDeriveKeyRejectsNilRequest asserts a typed error rather than a panic: the
// cache must degrade, never fault (04 §2.5).
func TestDeriveKeyRejectsNilRequest(t *testing.T) {
	if _, err := DeriveKey(testScope(), nil, KeyOptions{}); err == nil {
		t.Fatal("expected an error for a nil request")
	}
}

// TestKeyPrefixIsThePurgeHandle asserts the key's structural relationship to its
// scope prefix, which scope-level purge depends on (07 §8.3).
func TestKeyPrefixIsThePurgeHandle(t *testing.T) {
	scope := testScope()
	k := mustKey(t, scope, fullRequest(), KeyOptions{SemanticsVersion: "7"})
	want := ScopePrefix(scope, "7")
	if k.Prefix != want {
		t.Fatalf("Key.Prefix = %q, ScopePrefix = %q", k.Prefix, want)
	}
	if len(k.Full) <= len(k.Prefix) || k.Full[:len(k.Prefix)] != k.Prefix {
		t.Fatalf("key %q is not under its own prefix %q", k.Full, k.Prefix)
	}
	if want[:len(KeyPrefix)] != KeyPrefix {
		t.Fatalf("prefix %q is not namespaced under %q", want, KeyPrefix)
	}
}
