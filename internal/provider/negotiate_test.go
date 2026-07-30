package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// model builds a capability declaration for negotiation tests.
func model(name string, caps map[canonical.Capability]bool, maxStop int) canonical.ModelCapabilities {
	return canonical.ModelCapabilities{
		Provider:          "p",
		Model:             name,
		Capabilities:      caps,
		MaxContextTokens:  100_000,
		MaxOutputTokens:   4096,
		MaxStopSequences:  maxStop,
		SystemPromptStyle: canonical.SystemAsMessageRole,
	}
}

func schemaRequest(kind string) *canonical.Request {
	return &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("extract the city")}},
		ResponseFormat: &canonical.ResponseFormat{
			Type:   kind,
			Schema: json.RawMessage(`{"type":"object","properties":{"city":{"type":"string"}}}`),
		},
	}
}

// Reject is the DEFAULT (06 §10.4). A caller who said nothing about degradation
// must never silently receive a weaker guarantee than they asked for.
func TestNegotiateRejectsByDefault(t *testing.T) {
	mc := model("m", map[canonical.Capability]bool{canonical.CapJSONMode: true}, 4)

	_, err := Negotiate(mc, schemaRequest("json_schema"), DegradationPolicy{})
	ce := canonical.AsError(err)
	if ce.Code != canonical.CodeCapabilityUnsupported {
		t.Fatalf("err = %v, want capability_unsupported", err)
	}
	if !strings.Contains(ce.Message, string(canonical.CapJSONSchema)) {
		t.Errorf("message %q must name the missing capability: \"unsupported\" without "+
			"saying what is a support ticket, not an error message", ce.Message)
	}
}

func TestNegotiateServesACapableTargetUnchanged(t *testing.T) {
	mc := model("m", map[canonical.Capability]bool{canonical.CapJSONSchema: true}, 4)
	req := schemaRequest("json_schema")

	plan, err := Negotiate(mc, req, DegradationPolicy{})
	if err != nil {
		t.Fatalf("negotiate: %v", err)
	}
	if plan.Strategy != StrategyServe {
		t.Errorf("strategy = %q, want serve", plan.Strategy)
	}
	if plan.Request != req {
		t.Error("a target that needs no degradation must be handed the ORIGINAL request " +
			"pointer; copying it would fork the value the cache key and telemetry are " +
			"computed from")
	}
	if len(plan.Degradations) != 0 {
		t.Errorf("degradations = %+v, want none", plan.Degradations)
	}
}

// The declared ladder, one rung at a time (06 §3.5):
// json_schema -> json_object -> prompt_instructed_json -> reject.
func TestNegotiateWalksTheDeclaredResponseFormatLadder(t *testing.T) {
	t.Run("json_schema degrades to json_object", func(t *testing.T) {
		mc := model("m", map[canonical.Capability]bool{canonical.CapJSONMode: true}, 4)
		req := schemaRequest("json_schema")

		plan, err := Negotiate(mc, req, DegradationPolicy{
			Allow: map[canonical.Capability]bool{canonical.CapJSONSchema: true},
		})
		if err != nil {
			t.Fatalf("negotiate: %v", err)
		}
		if plan.Strategy != StrategyDegrade {
			t.Errorf("strategy = %q, want degrade", plan.Strategy)
		}
		if plan.Request.ResponseFormat.Type != "json_object" {
			t.Errorf("response format = %q, want json_object", plan.Request.ResponseFormat.Type)
		}
		if len(plan.Degradations) != 1 || plan.Degradations[0].Kind != "response_format_degraded" {
			t.Fatalf("degradations = %+v, want one recorded rung — a degradation the caller "+
				"cannot see is indistinguishable from a silent one (04 §9)", plan.Degradations)
		}
		if !strings.Contains(plan.Degradations[0].Reason, "json_object") {
			t.Errorf("reason %q should name the rung landed on", plan.Degradations[0].Reason)
		}

		// The ORIGINAL request must be untouched.
		if req.ResponseFormat.Type != "json_schema" {
			t.Error("negotiation mutated the caller's request; the cache key and telemetry " +
				"record are computed from it")
		}
	})

	// One opt-in buys exactly ONE step. A caller who agreed to trade a strict
	// schema for an unenforced JSON object has NOT agreed to a model that was
	// merely asked to emit JSON, and sliding all the way down would be the
	// correctness bug 06 §3.5 names by name.
	t.Run("one opt-in does not buy two steps", func(t *testing.T) {
		mc := model("m", map[canonical.Capability]bool{}, 4)

		_, err := Negotiate(mc, schemaRequest("json_schema"), DegradationPolicy{
			Allow: map[canonical.Capability]bool{canonical.CapJSONSchema: true},
		})
		if canonical.AsError(err).Code != canonical.CodeCapabilityUnsupported {
			t.Fatalf("err = %v, want capability_unsupported: reaching the bottom rung needs "+
				"an opt-in for every rung left behind", err)
		}
	})

	t.Run("falls to the prompt-instructed bottom rung when every step is allowed", func(t *testing.T) {
		mc := model("m", map[canonical.Capability]bool{}, 4)
		req := schemaRequest("json_schema")
		before := len(req.Messages)

		plan, err := Negotiate(mc, req, DegradationPolicy{
			Allow: map[canonical.Capability]bool{
				canonical.CapJSONSchema: true,
				canonical.CapJSONMode:   true,
			},
		})
		if err != nil {
			t.Fatalf("negotiate: %v", err)
		}
		if plan.Request.ResponseFormat != nil {
			t.Errorf("response format = %+v, want it dropped: the provider is asked for "+
				"nothing on this rung", plan.Request.ResponseFormat)
		}
		if len(plan.Request.Messages) != before+1 {
			t.Fatalf("messages = %d, want the instruction prepended", len(plan.Request.Messages))
		}
		instruction := plan.Request.Messages[0]
		if instruction.Role != canonical.RoleSystem {
			t.Errorf("the instruction landed on role %q, want system", instruction.Role)
		}
		// The schema has to travel INTO the prompt, or the rung asks for JSON
		// without saying which JSON — a weaker result than the caller accepted.
		if !strings.Contains(instruction.Content.String(), `"city"`) {
			t.Errorf("the instruction does not carry the schema: %q", instruction.Content.String())
		}
		if len(req.Messages) != before {
			t.Error("negotiation mutated the caller's message list")
		}
	})

	// A caller who accepted ONE step down must not silently get two. Entering at
	// json_object with nothing below it declared reachable is a rejection.
	t.Run("json_object without an opt-in is rejected", func(t *testing.T) {
		mc := model("m", map[canonical.Capability]bool{}, 4)

		_, err := Negotiate(mc, schemaRequest("json_object"), DegradationPolicy{})
		if canonical.AsError(err).Code != canonical.CodeCapabilityUnsupported {
			t.Fatalf("err = %v, want capability_unsupported", err)
		}
	})

	t.Run("json_object degrades to the prompt when opted into", func(t *testing.T) {
		mc := model("m", map[canonical.Capability]bool{}, 4)

		plan, err := Negotiate(mc, schemaRequest("json_object"), DegradationPolicy{
			Allow: map[canonical.Capability]bool{canonical.CapJSONMode: true},
		})
		if err != nil {
			t.Fatalf("negotiate: %v", err)
		}
		if plan.Request.ResponseFormat != nil {
			t.Errorf("response format = %+v, want it dropped", plan.Request.ResponseFormat)
		}
	})
}

// There is no defined lesser form of vision or of accepting a temperature, so
// those are all-or-nothing however permissive the policy is.
func TestNegotiateHasNoLadderForAllOrNothingCapabilities(t *testing.T) {
	mc := model("m", map[canonical.Capability]bool{}, 4)
	temp := 0.5
	req := &canonical.Request{
		Model:       canonical.Target{Logical: "chat-default"},
		Messages:    []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
		Temperature: &temp,
	}

	permissive := DegradationPolicy{Allow: map[canonical.Capability]bool{
		canonical.CapSamplingParams: true,
	}}
	_, err := Negotiate(mc, req, permissive)
	ce := canonical.AsError(err)
	if ce.Code != canonical.CodeCapabilityUnsupported {
		t.Fatalf("err = %v, want capability_unsupported even with the capability allowed: "+
			"an opt-in cannot invent a ladder that does not exist", err)
	}
	if !strings.Contains(ce.Message, string(canonical.CapSamplingParams)) {
		t.Errorf("message %q must name the capability", ce.Message)
	}
}

// A scalar bound, not a boolean capability — which is why it has its own opt-in
// (06 §3.5). Truncating stop sequences changes where generation stops, so the
// default is to refuse.
func TestNegotiateStopSequenceTruncation(t *testing.T) {
	mc := model("m", map[canonical.Capability]bool{}, 2)
	req := &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
		Stop:     []string{"a", "b", "c", "d"},
	}

	t.Run("rejected by default", func(t *testing.T) {
		_, err := Negotiate(mc, req, DegradationPolicy{})
		ce := canonical.AsError(err)
		if ce.Code != canonical.CodeCapabilityUnsupported {
			t.Fatalf("err = %v, want capability_unsupported", err)
		}
		if !strings.Contains(ce.Message, "2") {
			t.Errorf("message %q should state the supported count", ce.Message)
		}
	})

	t.Run("truncated with a warning when opted into", func(t *testing.T) {
		plan, err := Negotiate(mc, req, DegradationPolicy{AllowStopSequenceTruncation: true})
		if err != nil {
			t.Fatalf("negotiate: %v", err)
		}
		if len(plan.Request.Stop) != 2 {
			t.Errorf("stop = %v, want it truncated to 2", plan.Request.Stop)
		}
		if len(plan.Degradations) != 1 || plan.Degradations[0].Kind != "stop_sequences_truncated" {
			t.Fatalf("degradations = %+v, want the truncation recorded", plan.Degradations)
		}
		if len(req.Stop) != 4 {
			t.Error("negotiation mutated the caller's stop list")
		}
	})
}

// Routing to a capable target is the PREFERRED outcome (06 §3.5): a gap on one
// candidate is not a failure while another candidate has the capability.
func TestNegotiateRoutePrefersACapableTarget(t *testing.T) {
	reg := NewRegistry(
		&fakeAdapter{name: "weak", models: []canonical.ModelCapabilities{
			{Provider: "weak", Model: "m", Capabilities: map[canonical.Capability]bool{}, MaxStopSequences: 4},
		}},
		&fakeAdapter{name: "strong", models: []canonical.ModelCapabilities{
			{Provider: "strong", Model: "m", Capabilities: map[canonical.Capability]bool{
				canonical.CapJSONSchema: true,
			}, MaxStopSequences: 4},
		}},
	)

	candidates := []Target{{Provider: "weak", Model: "m"}, {Provider: "strong", Model: "m"}}

	plan, err := NegotiateRoute(reg, candidates, schemaRequest("json_schema"), DegradationPolicy{})
	if err != nil {
		t.Fatalf("negotiate route: %v", err)
	}
	if plan.Target.Provider != "strong" {
		t.Errorf("target = %q, want the capable one", plan.Target.Provider)
	}
	if plan.Plan.Strategy != StrategyRoute {
		t.Errorf("strategy = %q, want route — skipping an incapable candidate for a capable "+
			"one is its own outcome, distinct from serving the first choice", plan.Plan.Strategy)
	}
	if len(plan.Skipped) != 1 || plan.Skipped[0].Provider != "weak" {
		t.Errorf("skipped = %+v, want the incapable candidate recorded for audit", plan.Skipped)
	}
}

// Serving unchanged beats degrading, even when the degradable candidate comes
// first: degrading on candidate one when candidate two could have served the
// request intact hands the caller a worse answer than the system was capable of.
func TestNegotiateRoutePrefersIntactServiceOverDegradation(t *testing.T) {
	reg := NewRegistry(
		&fakeAdapter{name: "degradable", models: []canonical.ModelCapabilities{
			{Provider: "degradable", Model: "m", Capabilities: map[canonical.Capability]bool{
				canonical.CapJSONMode: true,
			}, MaxStopSequences: 4},
		}},
		&fakeAdapter{name: "capable", models: []canonical.ModelCapabilities{
			{Provider: "capable", Model: "m", Capabilities: map[canonical.Capability]bool{
				canonical.CapJSONSchema: true,
			}, MaxStopSequences: 4},
		}},
	)

	candidates := []Target{{Provider: "degradable", Model: "m"}, {Provider: "capable", Model: "m"}}
	policy := DegradationPolicy{Allow: map[canonical.Capability]bool{canonical.CapJSONSchema: true}}

	plan, err := NegotiateRoute(reg, candidates, schemaRequest("json_schema"), policy)
	if err != nil {
		t.Fatalf("negotiate route: %v", err)
	}
	if plan.Target.Provider != "capable" {
		t.Errorf("target = %q, want the intact-service candidate even though it is second",
			plan.Target.Provider)
	}
	if len(plan.Plan.Degradations) != 0 {
		t.Errorf("degradations = %+v, want none", plan.Plan.Degradations)
	}
}

func TestNegotiateRouteDegradesOnlyWhenNoCandidateCanServe(t *testing.T) {
	reg := NewRegistry(&fakeAdapter{name: "weak", models: []canonical.ModelCapabilities{
		{Provider: "weak", Model: "m", Capabilities: map[canonical.Capability]bool{
			canonical.CapJSONMode: true,
		}, MaxStopSequences: 4},
	}})

	plan, err := NegotiateRoute(reg, []Target{{Provider: "weak", Model: "m"}},
		schemaRequest("json_schema"),
		DegradationPolicy{Allow: map[canonical.Capability]bool{canonical.CapJSONSchema: true}})
	if err != nil {
		t.Fatalf("negotiate route: %v", err)
	}
	if plan.Plan.Strategy != StrategyDegrade {
		t.Errorf("strategy = %q, want degrade", plan.Plan.Strategy)
	}
}

func TestNegotiateRouteRejectsWhenNothingSatisfies(t *testing.T) {
	reg := NewRegistry(&fakeAdapter{name: "weak", models: []canonical.ModelCapabilities{
		{Provider: "weak", Model: "m", Capabilities: map[canonical.Capability]bool{}, MaxStopSequences: 4},
	}})

	_, err := NegotiateRoute(reg, []Target{{Provider: "weak", Model: "m"}},
		schemaRequest("json_schema"), DegradationPolicy{})
	if canonical.AsError(err).Code != canonical.CodeCapabilityUnsupported {
		t.Fatalf("err = %v, want capability_unsupported", err)
	}
}

// A candidate no adapter declares is skipped, not fatal: one bad config entry
// must not take down a logical model that has healthy alternatives.
func TestNegotiateRouteSkipsUndeclaredCandidates(t *testing.T) {
	reg := NewRegistry(&fakeAdapter{name: "real", models: []canonical.ModelCapabilities{
		{Provider: "real", Model: "m", Capabilities: map[canonical.Capability]bool{}, MaxStopSequences: 4},
	}})

	req := &canonical.Request{
		Model:    canonical.Target{Logical: "chat-default"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hi")}},
	}

	plan, err := NegotiateRoute(reg,
		[]Target{{Provider: "typo", Model: "m"}, {Provider: "real", Model: "m"}},
		req, DegradationPolicy{})
	if err != nil {
		t.Fatalf("negotiate route: %v", err)
	}
	if plan.Target.Provider != "real" {
		t.Errorf("target = %q", plan.Target.Provider)
	}

	// But if NOTHING is declared, that is a configuration failure, not a
	// capability one — and the codes must differ so an operator reads the right
	// story.
	_, err = NegotiateRoute(reg, []Target{{Provider: "typo", Model: "m"}}, req, DegradationPolicy{})
	if canonical.AsError(err).Code != canonical.CodeProviderUnavailable {
		t.Errorf("err = %v, want provider_unavailable", err)
	}
}

func TestNegotiateRouteRequiresCandidates(t *testing.T) {
	reg := NewRegistry()
	_, err := NegotiateRoute(reg, nil, schemaRequest("json_schema"), DegradationPolicy{})
	if canonical.AsError(err).Code != canonical.CodeProviderUnavailable {
		t.Errorf("err = %v, want provider_unavailable", err)
	}
}
