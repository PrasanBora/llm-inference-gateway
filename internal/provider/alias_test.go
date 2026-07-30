package provider

import (
	"context"
	"strings"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// fakeAdapter is a registry entry with no upstream behind it. The alias and
// negotiation tests exercise declarations and resolution, which happen entirely
// before any provider call.
type fakeAdapter struct {
	name   string
	models []canonical.ModelCapabilities
}

func (f *fakeAdapter) Name() string { return f.name }

func (f *fakeAdapter) DeclareCapabilities() []canonical.ModelCapabilities { return f.models }

func (f *fakeAdapter) Complete(context.Context, *canonical.Request, Target) (*canonical.Response, error) {
	return nil, canonical.Newf(canonical.CodeInternal, "fake adapter does not call upstream")
}

func (f *fakeAdapter) Stream(context.Context, *canonical.Request, Target) (Stream, error) {
	return nil, canonical.Newf(canonical.CodeInternal, "fake adapter does not call upstream")
}

func testRegistry() *Registry {
	return NewRegistry(
		&fakeAdapter{name: "alpha", models: []canonical.ModelCapabilities{{
			Provider: "alpha", Model: "alpha-large",
			Capabilities: map[canonical.Capability]bool{
				canonical.CapStreaming: true, canonical.CapTools: true,
				canonical.CapVision: true, canonical.CapJSONSchema: true,
			},
			SystemPromptStyle: canonical.SystemAsTopLevelParam,
			MaxContextTokens:  200_000, MaxOutputTokens: 8192, MaxStopSequences: 4,
		}}},
		&fakeAdapter{name: "beta", models: []canonical.ModelCapabilities{{
			Provider: "beta", Model: "beta-small",
			Capabilities: map[canonical.Capability]bool{
				canonical.CapStreaming: true, canonical.CapTools: true,
				canonical.CapVision: false, canonical.CapSamplingParams: true,
			},
			SystemPromptStyle: canonical.SystemAsMessageRole,
			MaxContextTokens:  128_000, MaxOutputTokens: 4096, MaxStopSequences: 2,
		}}},
	)
}

func twoProviderAliases(t *testing.T) *Aliases {
	t.Helper()
	a, err := NewAliases(testRegistry(), LogicalModel{
		Alias:      "chat-default",
		Candidates: []Target{{Provider: "alpha", Model: "alpha-large"}, {Provider: "beta", Model: "beta-small"}},
	})
	if err != nil {
		t.Fatalf("build aliases: %v", err)
	}
	return a
}

// The whole point of the indirection (06 §6.1): the caller names an alias and gets
// back the pool, never a vendor string.
func TestResolveReturnsTheOrderedCandidatePool(t *testing.T) {
	a := twoProviderAliases(t)

	got, err := a.Resolve("chat-default")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if len(got) != 2 || got[0].Provider != "alpha" || got[1].Provider != "beta" {
		t.Fatalf("candidates = %+v, want the configured order preserved", got)
	}

	// The returned slice must be a copy: handing out the live pool would let a
	// caller reorder every future request's failover order.
	got[0] = Target{Provider: "tampered"}
	again, err := a.Resolve("chat-default")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if again[0].Provider != "alpha" {
		t.Error("Resolve handed out the live candidate slice; mutating it changed the alias")
	}
}

// A caller naming a CONCRETE model gets a specific refusal, not a generic
// unknown-model error. The generic one would send them looking for a vendor string
// that, by design, they are never supposed to know (06 §6.1).
func TestResolveRefusesAPhysicalTargetByName(t *testing.T) {
	a := twoProviderAliases(t)

	for _, name := range []string{"alpha-large", "alpha/alpha-large"} {
		_, err := a.Resolve(name)
		ce := canonical.AsError(err)
		if ce.Code != canonical.CodeInvalidRequest {
			t.Fatalf("%q -> %v, want invalid_request", name, err)
		}
		if !strings.Contains(ce.Message, "logical model") {
			t.Errorf("%q -> message %q, which does not explain that physical targets are "+
				"not addressable", name, ce.Message)
		}
	}

	// A genuinely unknown name still gets the generic error, so the two failures
	// stay distinguishable.
	_, err := a.Resolve("no-such-thing")
	ce := canonical.AsError(err)
	if ce.Code != canonical.CodeInvalidRequest || !strings.Contains(ce.Message, "unknown model") {
		t.Errorf("unknown alias -> %v, want the generic unknown-model error", err)
	}
}

func TestResolveRequiresAModel(t *testing.T) {
	a := twoProviderAliases(t)
	if _, err := a.Resolve(""); canonical.AsError(err).Code != canonical.CodeInvalidRequest {
		t.Errorf("err = %v, want invalid_request", err)
	}
}

// Construction-time validation: a dangling candidate or an unmet alias
// requirement is a policy error an operator can fix now, and a no-viable-route
// error under load is one they cannot.
func TestNewAliasesValidatesAtConstruction(t *testing.T) {
	reg := testRegistry()

	t.Run("rejects a candidate no adapter declares", func(t *testing.T) {
		_, err := NewAliases(reg, LogicalModel{
			Alias:      "chat-default",
			Candidates: []Target{{Provider: "alpha", Model: "does-not-exist"}},
		})
		if err == nil {
			t.Fatal("a dangling candidate was accepted")
		}
		if !strings.Contains(err.Error(), "does-not-exist") {
			t.Errorf("err %q should name the dangling candidate", err)
		}
	})

	t.Run("rejects a candidate that cannot meet the alias requirements", func(t *testing.T) {
		_, err := NewAliases(reg, LogicalModel{
			Alias:                "chat-vision",
			RequiredCapabilities: []canonical.Capability{canonical.CapVision},
			Candidates: []Target{
				{Provider: "alpha", Model: "alpha-large"},
				{Provider: "beta", Model: "beta-small"},
			},
		})
		if err == nil {
			t.Fatal("an alias requiring vision accepted a candidate without it")
		}
		if !strings.Contains(err.Error(), string(canonical.CapVision)) {
			t.Errorf("err %q should name the unmet capability", err)
		}
	})

	t.Run("rejects an empty pool and a nameless alias", func(t *testing.T) {
		if _, err := NewAliases(reg, LogicalModel{Alias: "empty"}); err == nil {
			t.Error("an alias with no candidates was accepted")
		}
		if _, err := NewAliases(reg, LogicalModel{
			Candidates: []Target{{Provider: "alpha", Model: "alpha-large"}},
		}); err == nil {
			t.Error("an alias with no name was accepted")
		}
	})
}

// A logical model advertises the INTERSECTION of its pool, never the union.
// Advertising the union is a promise the failover path cannot keep — and it would
// break intermittently, which is worse than breaking always.
func TestCapabilitiesIntersectTheCandidatePool(t *testing.T) {
	a := twoProviderAliases(t)
	reg := testRegistry()

	mc, ok := a.Capabilities(reg, "chat-default")
	if !ok {
		t.Fatal("no capabilities for the alias")
	}

	if !mc.Has(canonical.CapStreaming) || !mc.Has(canonical.CapTools) {
		t.Error("a capability both candidates declare must be advertised")
	}
	if mc.Has(canonical.CapVision) {
		t.Error("vision is advertised but only one candidate has it; a request relying on it " +
			"breaks the moment it lands on the other")
	}
	if mc.Has(canonical.CapSamplingParams) {
		t.Error("sampling_params is advertised but only one candidate accepts it")
	}

	// Scalar limits take the MINIMUM, for the same reason.
	if mc.MaxContextTokens != 128_000 {
		t.Errorf("max context = %d, want the smaller candidate's 128000", mc.MaxContextTokens)
	}
	if mc.MaxOutputTokens != 4096 {
		t.Errorf("max output = %d, want 4096", mc.MaxOutputTokens)
	}
	if mc.MaxStopSequences != 2 {
		t.Errorf("max stop sequences = %d, want 2", mc.MaxStopSequences)
	}

	// The system-prompt style is a per-physical-target translation detail with no
	// single answer across providers, and no caller should ever need one.
	if mc.SystemPromptStyle != "" {
		t.Errorf("system prompt style = %q, want unset for a logical model", mc.SystemPromptStyle)
	}

	if _, ok := a.Capabilities(reg, "no-such-alias"); ok {
		t.Error("capabilities were returned for an unknown alias")
	}
}

func TestListIsStablyOrdered(t *testing.T) {
	a, err := NewAliases(testRegistry(),
		LogicalModel{Alias: "chat-quality", Candidates: []Target{{Provider: "alpha", Model: "alpha-large"}}},
		LogicalModel{Alias: "chat-default", Candidates: []Target{{Provider: "beta", Model: "beta-small"}}},
		LogicalModel{Alias: "chat-fast", Candidates: []Target{{Provider: "beta", Model: "beta-small"}}},
	)
	if err != nil {
		t.Fatalf("build aliases: %v", err)
	}

	// Sorted rather than map-ordered: a varying /v1/models body would be a cache
	// invalidator and a noisy diff for consumers.
	want := []string{"chat-default", "chat-fast", "chat-quality"}
	got := a.List()
	if len(got) != len(want) {
		t.Fatalf("list = %d entries, want %d", len(got), len(want))
	}
	for i, m := range got {
		if m.Alias != want[i] {
			t.Fatalf("list = %v, want %v", aliasNames(got), want)
		}
	}
}

func aliasNames(models []LogicalModel) []string {
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.Alias)
	}
	return out
}

func TestLookupExposesTheDeprecationSignal(t *testing.T) {
	a, err := NewAliases(testRegistry(), LogicalModel{
		Alias:      "chat-legacy",
		Status:     "deprecated",
		SunsetDate: "2027-01-01",
		Candidates: []Target{{Provider: "alpha", Model: "alpha-large"}},
	})
	if err != nil {
		t.Fatalf("build aliases: %v", err)
	}

	m, ok := a.Lookup("chat-legacy")
	if !ok {
		t.Fatal("lookup failed")
	}
	if m.Status != "deprecated" || m.SunsetDate != "2027-01-01" {
		t.Errorf("lookup = %+v, want the deprecation signal carried in band (05 §9.3)", m)
	}
	if _, ok := a.Lookup("nope"); ok {
		t.Error("lookup succeeded for an unknown alias")
	}
}

// ResolveFor is the whole pre-provider path a request takes: alias resolution
// (06 §6) then capability negotiation (06 §3.5).
func TestResolveForCombinesAliasingAndNegotiation(t *testing.T) {
	a := twoProviderAliases(t)
	reg := testRegistry()

	t.Run("routes past the candidate that cannot serve", func(t *testing.T) {
		temp := 0.3
		req := &canonical.Request{
			Model:       canonical.Target{Logical: "chat-default"},
			Messages:    []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
			Temperature: &temp,
		}

		plan, err := a.ResolveFor(reg, req, DegradationPolicy{})
		if err != nil {
			t.Fatalf("resolve for: %v", err)
		}
		// Only the second candidate accepts sampling parameters.
		if plan.Target.Provider != "beta" {
			t.Errorf("target = %q, want the candidate that accepts temperature", plan.Target.Provider)
		}
	})

	t.Run("propagates an unknown alias unchanged", func(t *testing.T) {
		req := &canonical.Request{
			Model:    canonical.Target{Logical: "nope"},
			Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
		}
		if _, err := a.ResolveFor(reg, req, DegradationPolicy{}); canonical.AsError(err).Code != canonical.CodeInvalidRequest {
			t.Errorf("err = %v, want invalid_request", err)
		}
	})

	t.Run("rejects when no candidate can serve", func(t *testing.T) {
		// Neither candidate declares audio input, and there is no lesser form of
		// "listen to this" — so the whole alias is legitimately unusable for it.
		req := &canonical.Request{
			Model: canonical.Target{Logical: "chat-default"},
			Messages: []canonical.Message{{
				Role: canonical.RoleUser,
				Content: canonical.Content{Parts: []canonical.ContentPart{{
					Type:   canonical.PartAudio,
					Source: &canonical.MediaSource{Kind: canonical.SourceBase64, MediaType: "audio/wav", Data: "AAAA"},
				}}},
			}},
		}

		_, err := a.ResolveFor(reg, req, DegradationPolicy{})
		ce := canonical.AsError(err)
		if ce.Code != canonical.CodeCapabilityUnsupported {
			t.Fatalf("err = %v, want capability_unsupported", err)
		}
		if !strings.Contains(ce.Message, string(canonical.CapAudioInput)) {
			t.Errorf("message %q must name the missing capability", ce.Message)
		}
	})
}
