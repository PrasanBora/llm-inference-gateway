package classify_test

import (
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/classify"
)

func principal(team, product, env string) auth.Principal {
	return auth.Principal{Team: team, Product: product, Environment: env, KeyID: "k"}
}

// TestUnmatchedRequestIsSemanticallyIneligible is the load-bearing default.
//
// It is asserted first and on its own because everything else in the semantic
// tier is downstream of it: if silence ever came to mean "eligible", every
// unreviewed workload in every deployment would start receiving probabilistic
// answers, and no other test in this repo would notice.
func TestUnmatchedRequestIsSemanticallyIneligible(t *testing.T) {
	var empty classify.Policy

	v := empty.Classify(principal("platform", "search", "prod"), "chat-default")

	if v.Class != "" {
		t.Errorf("class = %q, want empty — an unmatched request is unclassified, "+
			"and 07 §6.2 makes an unclassified request ineligible", v.Class)
	}
	if v.Rule != -1 {
		t.Errorf("rule = %d, want -1 to mark that nothing matched", v.Rule)
	}

	// The other direction: the exact tier's behavior must be unchanged by a
	// deployment that has not written any rules yet. A wiring change that
	// silently turned off every deployment's exact cache would be a severe
	// regression dressed as a safe default.
	if v.RequiresFreshness || v.NonPersistable || v.HighStakes || v.MaxStaleness != 0 {
		t.Errorf("unmatched verdict = %+v, want the zero escalation — the exact "+
			"tier must behave exactly as it did before any rule existed", v)
	}
}

func TestFirstMatchWins(t *testing.T) {
	pol := classify.Policy{Rules: []classify.Rule{
		// The specific exception is written FIRST, which is the whole point of
		// ordered evaluation: the reader sees the exception before the rule it
		// carves out of.
		{Class: "high-stakes-billing", HighStakes: true, Match: classify.Match{
			Teams: []string{"payments"}, Models: []string{"chat-default"},
		}},
		{Class: "faq", Match: classify.Match{Teams: []string{"payments", "support"}}},
	}}

	if got := pol.Classify(principal("payments", "p", "prod"), "chat-default"); got.Class != "high-stakes-billing" {
		t.Errorf("class = %q, want the earlier and more specific rule to win", got.Class)
	}
	if got := pol.Classify(principal("payments", "p", "prod"), "chat-cheap"); got.Class != "faq" {
		t.Errorf("class = %q, want the broader rule once the exception does not match", got.Class)
	}
	if got := pol.Classify(principal("support", "p", "prod"), "chat-default"); got.Class != "faq" {
		t.Errorf("class = %q, want faq for a team the exception does not name", got.Class)
	}
}

func TestEveryPopulatedDimensionMustMatch(t *testing.T) {
	pol := classify.Policy{Rules: []classify.Rule{{
		Class: "faq",
		Match: classify.Match{
			Teams:        []string{"support"},
			Products:     []string{"helpdesk"},
			Environments: []string{"prod"},
			Models:       []string{"chat-default"},
		},
	}}}

	if got := pol.Classify(principal("support", "helpdesk", "prod"), "chat-default"); got.Class != "faq" {
		t.Fatalf("class = %q, want faq when every dimension matches", got.Class)
	}

	// One dimension off is a miss in each direction. A selector where any single
	// dimension could carry the match would be an OR, and an OR is how a rule
	// scoped to one product leaks to every other product on the same team.
	for _, tc := range []struct {
		name            string
		team, prod, env string
		model           string
	}{
		{"wrong team", "platform", "helpdesk", "prod", "chat-default"},
		{"wrong product", "support", "billing", "prod", "chat-default"},
		{"wrong environment", "support", "helpdesk", "staging", "chat-default"},
		{"wrong model", "support", "helpdesk", "prod", "chat-cheap"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := pol.Classify(principal(tc.team, tc.prod, tc.env), tc.model); got.Class != "" {
				t.Errorf("class = %q, want unclassified — the selector is an AND", got.Class)
			}
		})
	}
}

func TestOmittedAndWildcardDimensionsMatchAnything(t *testing.T) {
	pol := classify.Policy{Rules: []classify.Rule{{
		Class: "internal-dev",
		Match: classify.Match{Environments: []string{"development"}, Teams: []string{"*"}},
	}}}

	for _, team := range []string{"platform", "support", "payments"} {
		if got := pol.Classify(principal(team, "anything", "development"), "any-model"); got.Class != "internal-dev" {
			t.Errorf("team %q: class = %q, want internal-dev — an omitted dimension "+
				"and an explicit \"*\" both mean any", team, got.Class)
		}
	}
	if got := pol.Classify(principal("platform", "anything", "prod"), "any-model"); got.Class != "" {
		t.Errorf("class = %q, want unclassified — environment is still constrained", got.Class)
	}
}

func TestFlagsAndStalenessTravelWithTheClass(t *testing.T) {
	pol := classify.Policy{Rules: []classify.Rule{{
		Class:               "account-status",
		Match:               classify.Match{Products: []string{"dashboard"}},
		RequiresFreshness:   true,
		NonPersistable:      true,
		HighStakes:          true,
		MaxStalenessSeconds: 30,
	}}}

	v := pol.Classify(principal("t", "dashboard", "prod"), "chat-default")
	if !v.RequiresFreshness || !v.NonPersistable || !v.HighStakes {
		t.Errorf("verdict = %+v, want all three escalations set", v)
	}
	if v.MaxStaleness != 30*time.Second {
		t.Errorf("max staleness = %v, want 30s — seconds in config, a Duration at runtime", v.MaxStaleness)
	}
	if v.Rule != 0 {
		t.Errorf("rule = %d, want 0 so an operator can trace the verdict to a line", v.Rule)
	}
}

// TestClassifyCannotSeeTheRequestBody is a compile-time argument made explicit.
//
// There is no assertion to make at runtime, because the protection is structural:
// Classify takes a principal and a model name, so there is no request body in
// scope to read even by mistake. This test exists to fail COMPILATION if someone
// widens the signature, at which point the reviewer has to justify handing
// caller-controlled bytes to the thing that decides whether the caller may be
// answered probabilistically (07 §6.3).
func TestClassifyCannotSeeTheRequestBody(t *testing.T) {
	var fn func(classify.Policy, auth.Principal, string) classify.Verdict = classify.Policy.Classify
	if fn == nil {
		t.Fatal("unreachable")
	}
}

func TestValidateRejectsUnreachableRules(t *testing.T) {
	tests := []struct {
		name string
		pol  classify.Policy
		ok   bool
	}{
		{
			name: "catch-all last is the documented way to write a default",
			ok:   true,
			pol: classify.Policy{Rules: []classify.Rule{
				{Class: "faq", Match: classify.Match{Teams: []string{"support"}}},
				{Class: "general", NonPersistable: true},
			}},
		},
		{
			name: "catch-all first shadows everything after it",
			ok:   false,
			pol: classify.Policy{Rules: []classify.Rule{
				{Class: "general"},
				{Class: "faq", Match: classify.Match{Teams: []string{"support"}}},
			}},
		},
		{
			name: "a wildcard-only selector is a catch-all too",
			ok:   false,
			pol: classify.Policy{Rules: []classify.Rule{
				{Class: "general", Match: classify.Match{Teams: []string{"*"}, Models: []string{"*"}}},
				{Class: "faq", Match: classify.Match{Teams: []string{"support"}}},
			}},
		},
		{
			name: "padded class would never match a safe_classes entry",
			ok:   false,
			pol:  classify.Policy{Rules: []classify.Rule{{Class: "faq "}}},
		},
		{
			name: "negative staleness would refuse every hit",
			ok:   false,
			pol:  classify.Policy{Rules: []classify.Rule{{Class: "faq", MaxStalenessSeconds: -1}}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.pol.Validate()
			if tc.ok && err != nil {
				t.Fatalf("Validate() = %v, want nil", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("Validate() = nil, want an error — a rule that can never " +
					"fire asserts a policy that is not in force")
			}
		})
	}
}
