package routing

import (
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/cost"
)

// The tests in this file assert the ONE property everything else in 08 rests on:
// a preference may never overrule a constraint. Each of the strategies, hints,
// pins, stickiness, and weights is a preference; capability, health, budget,
// residency, and scope are constraints. So most of these tests take the shape
// "set up a preference that points at a filtered candidate, and prove it did not
// get it."

// --- fixtures ---------------------------------------------------------------

const (
	cheapTarget = "cheap"
	fastTarget  = "fast"
	richTarget  = "rich"
)

type fakeCaps map[string]canonical.ModelCapabilities

func (f fakeCaps) Capabilities(provider, model string) (canonical.ModelCapabilities, bool) {
	mc, ok := f[provider+":"+model]
	return mc, ok
}

func (f fakeCaps) All() []canonical.ModelCapabilities {
	out := make([]canonical.ModelCapabilities, 0, len(f))
	for _, mc := range f {
		out = append(out, mc)
	}
	return out
}

// caps builds a registry where every target streams, one of them also does
// vision, and one has a small context window.
func caps() fakeCaps {
	base := func(p, m string, extra ...canonical.Capability) canonical.ModelCapabilities {
		set := map[canonical.Capability]bool{canonical.CapStreaming: true}
		for _, c := range extra {
			set[c] = true
		}
		return canonical.ModelCapabilities{
			Provider: p, Model: m, Capabilities: set,
			MaxContextTokens: 200000, MaxOutputTokens: 8192, MaxStopSequences: 4,
		}
	}
	return fakeCaps{
		"a:" + cheapTarget: base("a", cheapTarget),
		"b:" + fastTarget:  base("b", fastTarget),
		"c:" + richTarget:  base("c", richTarget, canonical.CapVision),
	}
}

type fakeHealth map[string]Health

func (f fakeHealth) Health(t Target) Health { return f[targetKey(t)] }

type fakeLatency map[string]Latency

func (f fakeLatency) LatencyP95(t Target) Latency { return f[targetKey(t)] }

type fakePrices map[string]Price

func (f fakePrices) Price(t Target) (Price, bool) {
	p, ok := f[targetKey(t)]
	return p, ok
}

type fakeBudget map[string]Budget

func (f fakeBudget) RemainingBudget(_ string, t Target) Budget { return f[targetKey(t)] }

// perMillion builds a price row from decimal dollars-per-million-token strings.
//
// Strings rather than floats on purpose: Money is exact by construction and no
// float should reach it, not even in a fixture.
func perMillion(t *testing.T, in, out, version string) Price {
	t.Helper()
	inM, err := cost.ParseMoney(in)
	if err != nil {
		t.Fatalf("parse %q: %v", in, err)
	}
	outM, err := cost.ParseMoney(out)
	if err != nil {
		t.Fatalf("parse %q: %v", out, err)
	}
	return Price{
		Rate: cost.Rate{
			Unit:          cost.UnitToken,
			InputPerMTok:  inM,
			OutputPerMTok: outM,
		},
		Version: version,
		AsOf:    time.Now(),
	}
}

func policies(mut ...func(*Policy)) Policies {
	p := Policy{
		Strategy: StrategyCheapest,
		Candidates: []Candidate{
			{Provider: "a", Model: cheapTarget},
			{Provider: "b", Model: fastTarget},
			{Provider: "c", Model: richTarget},
		},
	}
	for _, m := range mut {
		m(&p)
	}
	return Policies{
		Version:       3,
		LogicalModels: map[string]Policy{"chat": p},
	}
}

func compiled(t *testing.T, ps Policies) *Compiled {
	t.Helper()
	c, err := Compile(ps, CompileOptions{Version: 42, Caps: caps()})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}
	return c
}

func request(mut ...func(*canonical.Request)) *canonical.Request {
	r := &canonical.Request{
		Model:    canonical.Target{Logical: "chat"},
		Messages: []canonical.Message{{Role: canonical.RoleUser, Content: canonical.TextContent("hello")}},
	}
	for _, m := range mut {
		m(r)
	}
	return r
}

func signals(mut ...func(*Signals)) Signals {
	s := Signals{Capabilities: caps()}
	for _, m := range mut {
		m(&s)
	}
	return s
}

func route(t *testing.T, c *Compiled, sig Signals, in Request) *Decision {
	t.Helper()
	if in.Canonical == nil {
		in.Canonical = request()
	}
	if in.RequestID == "" {
		in.RequestID = "req_fixed"
	}
	d, err := Route(c, sig, DefaultStrategies(), in)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	return d
}

func primary(t *testing.T, d *Decision) string {
	t.Helper()
	tg, ok := d.Chosen()
	if !ok {
		t.Fatal("decision has an empty plan")
	}
	return tg.Model
}

// --- the ordering contract --------------------------------------------------

func TestCheapestCapableRanksByEstimatedCost(t *testing.T) {
	sig := signals(func(s *Signals) {
		s.Prices = fakePrices{
			"a:" + cheapTarget: perMillion(t, "0.25", "1.25", "price-v1"),
			"b:" + fastTarget:  perMillion(t, "3", "15", "price-v1"),
			"c:" + richTarget:  perMillion(t, "5", "25", "price-v1"),
		}
	})

	d := route(t, compiled(t, policies()), sig, Request{})

	if got := primary(t, d); got != cheapTarget {
		t.Errorf("primary = %q, want the cheapest", got)
	}
	// The plan IS the failover order, so the rest must be ordered too — a
	// correct primary over an arbitrary tail would fail over to the most
	// expensive target on the first upstream error.
	if len(d.Plan) != 3 || d.Plan[1].Model != fastTarget || d.Plan[2].Model != richTarget {
		t.Errorf("plan = %v, want the full pool in ascending cost order", d.Targets())
	}
	if !d.Plan[0].CostKnown || d.Plan[0].EstimatedCost <= 0 {
		t.Error("the primary carries no cost estimate, so the ranking cannot be audited")
	}
	if d.PriceVersion != "price-v1" {
		t.Errorf("price version = %q, want the table the estimates came from", d.PriceVersion)
	}
}

func TestAnUnpricedCandidateRanksLastButIsNeverDropped(t *testing.T) {
	sig := signals(func(s *Signals) {
		// fastTarget has no row at all: a price-table gap, not a verdict.
		s.Prices = fakePrices{
			"a:" + cheapTarget: perMillion(t, "3", "15", "v1"),
			"c:" + richTarget:  perMillion(t, "5", "25", "v1"),
		}
	})

	d := route(t, compiled(t, policies()), sig, Request{})

	if len(d.Plan) != 3 {
		t.Fatalf("plan has %d entries, want 3 — a missing price row silently shrank "+
			"the workload's redundancy", len(d.Plan))
	}
	if d.Plan[2].Model != fastTarget {
		t.Errorf("unpriced candidate is at position %d, want last", indexOf(d, fastTarget)+1)
	}
	if d.Plan[2].CostKnown {
		t.Error("an unpriced candidate reports a known cost")
	}
}

// --- constraints outrank preferences ---------------------------------------

func TestAnOpenCircuitRemovesACandidateTheStrategyWanted(t *testing.T) {
	sig := signals(func(s *Signals) {
		s.Prices = fakePrices{
			"a:" + cheapTarget: perMillion(t, "0.25", "1.25", "v1"),
			"b:" + fastTarget:  perMillion(t, "3", "15", "v1"),
			"c:" + richTarget:  perMillion(t, "5", "25", "v1"),
		}
		// The cheapest target is exactly the one that is down.
		s.Health = fakeHealth{"a:" + cheapTarget: {State: HealthOpen, AsOf: time.Now()}}
	})

	d := route(t, compiled(t, policies()), sig, Request{})

	if got := primary(t, d); got == cheapTarget {
		t.Fatal("routed to a target with an OPEN circuit because it was cheapest — " +
			"a preference overruled a constraint")
	}
	if got := primary(t, d); got != fastTarget {
		t.Errorf("primary = %q, want the cheapest SURVIVOR", got)
	}
	if indexOf(d, cheapTarget) >= 0 {
		t.Error("the open-circuit target is still on the failover plan")
	}

	// The exclusion has to be explainable, or "why did this cost 3x?" is an
	// investigation instead of a lookup (08 §10).
	drops := d.Funnel.DropsAt(StageEligible)
	if len(drops) != 1 || drops[0].Reason != DropCircuitOpen {
		t.Errorf("eligible drops = %+v, want one circuit_open", drops)
	}
	if d.Funnel.Capable != 3 || d.Funnel.Eligible != 2 {
		t.Errorf("funnel = %s, want 3 capable and 2 eligible", d.Funnel.Summary())
	}
}

func TestAnExhaustedBudgetRemovesACandidate(t *testing.T) {
	sig := signals(func(s *Signals) {
		s.Budget = fakeBudget{"a:" + cheapTarget: {Known: true, Exhausted: true, AsOf: time.Now()}}
	})

	d := route(t, compiled(t, policies()), sig, Request{BudgetSubject: "team:platform"})

	if indexOf(d, cheapTarget) >= 0 {
		t.Error("an over-budget target is on the plan")
	}
	if drops := d.Funnel.DropsAt(StageEligible); len(drops) != 1 ||
		drops[0].Reason != DropBudgetExhausted {
		t.Errorf("drops = %+v, want budget_exhausted", drops)
	}
}

func TestACapabilityMismatchIsA422AndNotA503(t *testing.T) {
	// A vision request against a pool where only one target has vision.
	sig := signals()
	c := compiled(t, policies(func(p *Policy) {
		p.Candidates = []Candidate{{Provider: "a", Model: cheapTarget}, {Provider: "b", Model: fastTarget}}
	}))

	_, err := Route(c, sig, DefaultStrategies(), Request{
		RequestID: "req_1",
		Canonical: request(func(r *canonical.Request) {
			r.Messages = []canonical.Message{{
				Role: canonical.RoleUser,
				Content: canonical.Content{Parts: []canonical.ContentPart{{
					Type:   canonical.PartImage,
					Source: &canonical.MediaSource{Kind: canonical.SourceURL, URL: "https://example.test/x.png"},
				}}},
			}}
		}),
	})
	if err == nil {
		t.Fatal("a vision request routed to a pool with no vision target")
	}

	var nre *NoRouteError
	if !errors.As(err, &nre) {
		t.Fatalf("err = %T, want *NoRouteError", err)
	}
	if nre.Kind != KindNoCapable {
		t.Errorf("kind = %q, want no_capable_candidate", nre.Kind)
	}
	// The distinction is the client's action: retrying a capability mismatch is
	// futile, retrying an availability failure is correct.
	if got := nre.Canonical().Code; got != canonical.CodeCapabilityUnsupported {
		t.Errorf("code = %q, want capability_unsupported (422)", got)
	}
	if len(nre.Funnel.Drops) != 2 {
		t.Errorf("funnel carries %d drops, want one per candidate so the error "+
			"names what was missing", len(nre.Funnel.Drops))
	}
	if len(nre.Funnel.Drops[0].Missing) == 0 {
		t.Error("the drop does not name the missing capability")
	}
}

func TestEveryCandidateDownIsARetryable503(t *testing.T) {
	sig := signals(func(s *Signals) {
		s.Health = fakeHealth{
			"a:" + cheapTarget: {State: HealthOpen, AsOf: time.Now()},
			"b:" + fastTarget:  {State: HealthOpen, AsOf: time.Now()},
			"c:" + richTarget:  {State: HealthOpen, AsOf: time.Now()},
		}
	})

	_, err := Route(compiled(t, policies()), sig, DefaultStrategies(), Request{
		RequestID: "req_1", Canonical: request(),
	})
	var nre *NoRouteError
	if !errors.As(err, &nre) {
		t.Fatalf("err = %v (%T), want *NoRouteError", err, err)
	}
	if nre.Kind != KindNoEligible {
		t.Errorf("kind = %q, want no_eligible_candidate", nre.Kind)
	}
	if got := nre.Canonical().Code; got != canonical.CodeProviderUnavailable {
		t.Errorf("code = %q, want provider_unavailable (503)", got)
	}
	if !nre.Canonical().Retryable {
		t.Error("an availability failure is not marked retryable, so a client that " +
			"could have succeeded on a retry will not make one")
	}
}

// --- per-request hints (precedence rank 1) ---------------------------------

func TestAnExcludeHintIsAlwaysHonoredBecauseItOnlyNarrows(t *testing.T) {
	sig := signals(func(s *Signals) {
		s.Prices = fakePrices{"a:" + cheapTarget: perMillion(t, "0.25", "1.25", "v1")}
	})

	d := route(t, compiled(t, policies()), sig, Request{
		Canonical: request(func(r *canonical.Request) {
			r.Routing = &canonical.RoutingHints{Exclude: []string{"a"}}
		}),
	})

	if indexOf(d, cheapTarget) >= 0 {
		t.Error("an excluded provider is on the plan")
	}
	if len(d.Hints) == 0 || d.Hints[0].Action != HintApplied {
		t.Errorf("hints = %+v, want the exclusion recorded as applied", d.Hints)
	}
}

func TestAPreferHintCannotResurrectAFilteredCandidate(t *testing.T) {
	// The caller prefers exactly the target whose circuit is open. A preference
	// reorders the survivors; it cannot add one back.
	sig := signals(func(s *Signals) {
		s.Health = fakeHealth{"c:" + richTarget: {State: HealthOpen, AsOf: time.Now()}}
	})

	d := route(t, compiled(t, policies()), sig, Request{
		Canonical: request(func(r *canonical.Request) {
			r.Routing = &canonical.RoutingHints{Prefer: []string{"c"}}
		}),
	})

	if indexOf(d, richTarget) >= 0 {
		t.Fatal("a prefer hint resurrected a candidate the health filter removed")
	}
}

func TestAPreferHintReordersTheSurvivors(t *testing.T) {
	sig := signals(func(s *Signals) {
		s.Prices = fakePrices{
			"a:" + cheapTarget: perMillion(t, "0.25", "1.25", "v1"),
			"b:" + fastTarget:  perMillion(t, "3", "15", "v1"),
			"c:" + richTarget:  perMillion(t, "5", "25", "v1"),
		}
	})

	d := route(t, compiled(t, policies()), sig, Request{
		Canonical: request(func(r *canonical.Request) {
			r.Routing = &canonical.RoutingHints{Prefer: []string{"c"}}
		}),
	})

	if got := primary(t, d); got != richTarget {
		t.Errorf("primary = %q, want the preferred target to lead the survivors", got)
	}
	// The tail keeps the strategy's order, so failover still goes somewhere
	// defensible rather than in hint order.
	if d.Plan[1].Model != cheapTarget {
		t.Errorf("plan[1] = %q, want the strategy's own first choice", d.Plan[1].Model)
	}
}

// --- plan shaping -----------------------------------------------------------

func TestMaxCandidatesBoundsTheFailoverBreadth(t *testing.T) {
	c := compiled(t, policies(func(p *Policy) {
		p.Fallback = Fallback{MaxCandidates: 2, OnExhaustion: ExhaustionError}
	}))

	d := route(t, c, signals(), Request{})

	if len(d.Plan) != 2 {
		t.Fatalf("plan has %d entries, want 2 — an unbounded plan is how a "+
			"degrading fleet turns into a retry storm", len(d.Plan))
	}
	if d.MaxCandidates != 2 {
		t.Errorf("MaxCandidates = %d, want the bound carried to failover", d.MaxCandidates)
	}
	drops := d.Funnel.DropsAt(StagePlan)
	if len(drops) != 1 || drops[0].Reason != DropBeyondMaxCandidates {
		t.Errorf("plan drops = %+v, want one beyond_max_candidates", drops)
	}
}

func TestAZeroWeightCandidateReceivesNoTrafficAndIsNotAFallback(t *testing.T) {
	zero, hundred := 0, 100
	c := compiled(t, policies(func(p *Policy) {
		p.Strategy = StrategyWeighted
		p.Candidates = []Candidate{
			{Provider: "a", Model: cheapTarget, Weight: &zero},
			{Provider: "b", Model: fastTarget, Weight: &hundred},
		}
	}))

	d := route(t, c, signals(), Request{})

	// The point of an explicit zero: the incumbent is off the failover path too,
	// which is what makes the last step of a cutover a real cutover rather than
	// a 99/1 split that quietly keeps it alive.
	if indexOf(d, cheapTarget) >= 0 {
		t.Error("a zero-weight candidate is still on the failover plan")
	}
	if drops := d.Funnel.DropsAt(StagePlan); len(drops) != 1 || drops[0].Reason != DropZeroWeight {
		t.Errorf("plan drops = %+v, want one zero_weight", drops)
	}
}

func TestAPinnedTargetLeadsButStillPassesEveryFilter(t *testing.T) {
	pinned := &Candidate{Provider: "c", Model: richTarget}

	t.Run("healthy pin leads", func(t *testing.T) {
		c := compiled(t, policies(func(p *Policy) { p.Pin = pinned }))
		d := route(t, c, signals(), Request{})
		if got := primary(t, d); got != richTarget {
			t.Errorf("primary = %q, want the pinned target", got)
		}
	})

	t.Run("pin to an open circuit finds nothing to promote", func(t *testing.T) {
		c := compiled(t, policies(func(p *Policy) { p.Pin = pinned }))
		sig := signals(func(s *Signals) {
			s.Health = fakeHealth{"c:" + richTarget: {State: HealthOpen, AsOf: time.Now()}}
		})
		d := route(t, c, sig, Request{})

		if indexOf(d, richTarget) >= 0 {
			t.Fatal("a pin bypassed the health filter; a pin is a preference, not " +
				"a license to violate a correctness gate")
		}
		if len(d.Plan) != 2 {
			t.Errorf("plan = %v, want the remaining candidates rather than an empty plan",
				d.Targets())
		}
	})
}

// --- determinism ------------------------------------------------------------

func TestTheSameRequestIDAlwaysProducesTheSamePlan(t *testing.T) {
	// No price, no health, no latency: every candidate is tied, so the ONLY
	// thing ordering them is the jitter derived from the request id. That is
	// precisely the case where non-determinism would hide.
	c := compiled(t, policies())

	first := route(t, c, signals(), Request{RequestID: "req_abc"})
	for i := 0; i < 20; i++ {
		again := route(t, c, signals(), Request{RequestID: "req_abc"})
		if !sameOrder(first, again) {
			t.Fatalf("run %d produced %v, want %v — a decision that is not "+
				"reproducible from its inputs is not auditable", i, again.Targets(), first.Targets())
		}
	}
}

func TestTiedCandidatesDoNotAllPileOntoOneTarget(t *testing.T) {
	// The other half of determinism: reproducible per request, but SPREAD across
	// requests. A fleet that broke ties identically would send every tied
	// request to the same target and manufacture the hotspot 08 §9 warns about.
	c := compiled(t, policies())

	seen := map[string]int{}
	for i := 0; i < 200; i++ {
		d := route(t, c, signals(), Request{RequestID: "req_" + strconv.Itoa(i)})
		seen[primary(t, d)]++
	}

	if len(seen) < 2 {
		t.Fatalf("200 tied requests all chose %v; tie-breaking is correlated across "+
			"requests, which is how a fleet self-inflicts a hotspot", seen)
	}
	for target, n := range seen {
		if n == 0 {
			t.Errorf("%s never chosen", target)
		}
	}
}

// --- freshness --------------------------------------------------------------

func TestASignalReadPastItsBoundIsReportedButStillUsed(t *testing.T) {
	now := time.Now()
	sig := signals(func(s *Signals) {
		s.Freshness = Freshness{Health: time.Second}
		s.Health = fakeHealth{
			"a:" + cheapTarget: {State: HealthClosed, Score: 100, AsOf: now.Add(-time.Hour)},
		}
	})

	d := route(t, compiled(t, policies()), sig, Request{Now: now})

	if len(d.Stale) == 0 {
		t.Fatal("an hour-old health reading was not reported as stale")
	}
	if d.Stale[0].Signal != "health" || d.Stale[0].Bound != time.Second {
		t.Errorf("stale = %+v, want the health signal and its bound", d.Stale[0])
	}
	// A freshness bound is a REPORTING threshold, never a blocking one: there is
	// nothing to wait for on the request path.
	if len(d.Plan) != 3 {
		t.Errorf("plan = %v, want every candidate; staleness must not exclude", d.Targets())
	}
}

func TestASourceThatDoesNotTimestampIsNotReportedAsStale(t *testing.T) {
	sig := signals(func(s *Signals) {
		s.Freshness = Freshness{Health: time.Second}
		// Zero AsOf: an absent claim, not an old one.
		s.Health = fakeHealth{"a:" + cheapTarget: {State: HealthClosed, Score: 100}}
	})

	d := route(t, compiled(t, policies()), sig, Request{})

	if len(d.Stale) != 0 {
		t.Errorf("stale = %+v, want none — reporting untimestamped sources on every "+
			"request would bury the real staleness", d.Stale)
	}
}

// --- absent signals ---------------------------------------------------------

func TestAbsentSignalsDegradeTowardKeepingTrafficFlowing(t *testing.T) {
	// Everything nil but capabilities: a cold instance with no health feed, no
	// price table, and no latency history must still route.
	d := route(t, compiled(t, policies()), Signals{Capabilities: caps()}, Request{})

	if len(d.Plan) != 3 {
		t.Fatalf("plan = %v, want every candidate — an absent signal excluded "+
			"something, which would make removing a feed a way to shrink capacity",
			d.Targets())
	}
	if d.Plan[0].CostKnown {
		t.Error("a cost estimate appeared with no price source")
	}
}

// --- helpers ----------------------------------------------------------------

func indexOf(d *Decision, model string) int {
	for i, p := range d.Plan {
		if p.Model == model {
			return i
		}
	}
	return -1
}

func sameOrder(a, b *Decision) bool {
	if len(a.Plan) != len(b.Plan) {
		return false
	}
	for i := range a.Plan {
		if a.Plan[i].Target != b.Plan[i].Target {
			return false
		}
	}
	return true
}

// --- the principal's own constraints (precedence rank 2) --------------------

// TestAScopeConstraintIsCheckedAgainstThePrincipalNotTheBody is the reason these
// constraints are read from the credential: the request body is caller-supplied,
// so a constraint restated there could be contradicted there too (05 §3).
func TestAScopeConstraintIsCheckedAgainstThePrincipalNotTheBody(t *testing.T) {
	c := compiled(t, policies(func(p *Policy) {
		p.Constraints = Constraints{RequireScope: "models:premium"}
	}))

	t.Run("without the scope, routing refuses", func(t *testing.T) {
		_, err := Route(c, signals(), DefaultStrategies(), Request{
			RequestID: "req_1", Canonical: request(),
			Principal: auth.Principal{Team: "t", Product: "p", Environment: "prod"},
		})
		if err == nil {
			t.Fatal("a principal without the required scope was routed")
		}
		var cerr *canonical.Error
		if !errors.As(err, &cerr) || cerr.Code != canonical.CodePermissionDenied {
			t.Errorf("err = %v, want permission_denied", err)
		}
	})

	t.Run("with the scope, routing proceeds", func(t *testing.T) {
		d := route(t, c, signals(), Request{
			Principal: auth.Principal{
				Team: "t", Product: "p", Environment: "prod",
				Scopes: []string{"models:premium"},
			},
		})
		if len(d.Plan) == 0 {
			t.Error("a properly scoped principal got an empty plan")
		}
	})
}

// TestAProviderScopeNarrowsTheEligibleSet covers the other half of rank 2: a
// credential that names permitted providers may only reach those, regardless of
// what the policy's pool offers.
func TestAProviderScopeNarrowsTheEligibleSet(t *testing.T) {
	d := route(t, compiled(t, policies()), signals(), Request{
		Principal: auth.Principal{
			Team: "t", Product: "p", Environment: "prod",
			Scopes: []string{ScopeProviderPrefix + "b"},
		},
	})

	if len(d.Plan) != 1 || d.Plan[0].Provider != "b" {
		t.Fatalf("plan = %v, want only the provider the credential permits", d.Targets())
	}
	drops := d.Funnel.DropsAt(StageEligible)
	if len(drops) != 2 {
		t.Fatalf("eligible drops = %d, want 2", len(drops))
	}
	for _, dr := range drops {
		if dr.Reason != DropProviderNotPermitted {
			t.Errorf("drop reason = %q, want provider_not_permitted", dr.Reason)
		}
	}
}
