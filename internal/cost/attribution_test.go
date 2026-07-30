package cost

import (
	"testing"
	"time"
)

// spendFixture builds a small but realistic record set spanning two teams, three
// products, two environments, and two providers, including a failover overhead
// record, a cache hit, and a cheapest-capable route.
func spendFixture() []Record {
	rec := func(team, product, env, key, provider, model string, cost Money, opts ...func(*Record)) Record {
		r := Record{
			RecordID:  team + "/" + product + "/" + env + "/" + model,
			RequestID: "req_" + team + product,
			Principal: Principal{Org: "acme", Team: team, Product: product,
				Environment: env, KeyID: key},
			LogicalModel:     "chat-default",
			PhysicalProvider: provider,
			PhysicalModel:    model,
			RoutingReason:    RoutingPrimary,
			InputTokens:      100,
			OutputTokens:     50,
			ActualCost:       cost,
			EstimatedCost:    cost * 2,
			Currency:         "USD",
			CacheOutcome:     CacheMiss,
			AttemptNumber:    1,
			AttemptOutcome:   OutcomeSuccess,
			IsTerminal:       true,
			UsageSource:      SourceProviderReported,
		}
		for _, o := range opts {
			o(&r)
		}
		return r
	}

	return []Record{
		rec("support", "chatbot", "prod", "key-a", "anthropic", "claude-sonnet-5", 1000),
		rec("support", "chatbot", "prod", "key-a", "anthropic", "claude-sonnet-5", 2000),
		rec("support", "chatbot", "staging", "key-b", "anthropic", "claude-haiku-4-5", 300),
		rec("support", "triage", "prod", "key-c", "openai", "gpt-4o", 500),
		rec("data", "enrichment", "prod", "key-d", "anthropic", "claude-haiku-4-5", 4000,
			func(r *Record) {
				// A cheapest-capable route with a counterfactual baseline (§6.2).
				r.RoutingReason = RoutingCheapestCapable
				r.BaselineCost = 12000
			}),
		rec("data", "enrichment", "prod", "key-d", "anthropic", "claude-sonnet-5", 700,
			func(r *Record) {
				// A superseded attempt: the price of reliability (§2.2, §6.3).
				r.IsTerminal = false
				r.AttemptOutcome = OutcomeTimeout
				r.AttemptNumber = 1
				r.UsageSource = SourceEstimated
			}),
		rec("data", "enrichment", "prod", "key-d", "anthropic", "claude-opus-5", 0,
			func(r *Record) {
				// A cache hit: near-zero actual, priced counterfactual (§6.1).
				r.CacheOutcome = CacheExactHit
				r.AvoidedCost = 9000
				r.AttemptNumber = 0
			}),
	}
}

// TestRollupsSumAcrossTheHierarchy is §5.1: any node's cost is the sum of its
// children's records, so the tree is a single associative aggregation and the org
// total equals the sum of the leaves.
func TestRollupsSumAcrossTheHierarchy(t *testing.T) {
	records := spendFixture()
	root := Roll(records)

	var want Money
	for _, r := range records {
		want += r.ActualCost
	}
	if root.Totals.ActualCost != want {
		t.Fatalf("root total = %s, want %s", root.Totals.ActualCost, want)
	}
	if root.Totals.Records != len(records) {
		t.Errorf("root counted %d records, want %d", root.Totals.Records, len(records))
	}

	org, ok := root.Child("acme")
	if !ok {
		t.Fatal("no org node")
	}
	if org.Dimension != DimOrg {
		t.Errorf("first level is %q, want %q", org.Dimension, DimOrg)
	}
	if org.Totals.ActualCost != want {
		t.Errorf("org total = %s, want the whole %s", org.Totals.ActualCost, want)
	}

	// Every level must equal the sum of the level below it, all the way down.
	assertChildrenSumToParent(t, root)

	support, ok := org.Child("support")
	if !ok {
		t.Fatal("no support team node")
	}
	if got, wantTeam := support.Totals.ActualCost, Money(1000+2000+300+500); got != wantTeam {
		t.Errorf("team support = %s, want %s", got, wantTeam)
	}

	// The whole point of the hierarchy: drill from org to the individual
	// credential that made the call (§5.1).
	leaf, ok := root.Path("acme", "support", "chatbot", "prod", "key-a")
	if !ok {
		t.Fatal("could not walk org/team/product/environment/key")
	}
	if leaf.Dimension != DimKey {
		t.Errorf("leaf dimension = %q, want %q", leaf.Dimension, DimKey)
	}
	if got := leaf.Totals.ActualCost; got != 3000 {
		t.Errorf("key-a spend = %s, want 3000", got)
	}
	if leaf.Totals.Records != 2 {
		t.Errorf("key-a records = %d, want 2", leaf.Totals.Records)
	}

	// Children are ordered so a rendered rollup is deterministic.
	kids := org.Children()
	if len(kids) != 2 || kids[0].ID != "data" || kids[1].ID != "support" {
		t.Errorf("children = %v, want [data support] sorted", ids(kids))
	}
}

func assertChildrenSumToParent(t *testing.T, n *Node) {
	t.Helper()
	kids := n.Children()
	if len(kids) == 0 {
		return
	}
	var sum Money
	var records int
	for _, c := range kids {
		sum += c.Totals.ActualCost
		records += c.Totals.Records
		assertChildrenSumToParent(t, c)
	}
	if sum != n.Totals.ActualCost {
		t.Errorf("node %s=%q holds %s but its children sum to %s",
			n.Dimension, n.ID, n.Totals.ActualCost, sum)
	}
	if records != n.Totals.Records {
		t.Errorf("node %s=%q counts %d records but its children count %d",
			n.Dimension, n.ID, n.Totals.Records, records)
	}
}

func ids(nodes []*Node) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, n.ID)
	}
	return out
}

func TestRollupHierarchyIsConfigurableBecauseTheDocsDisagree(t *testing.T) {
	// 15 §5.1 and 09 §2.2 nest team/product/environment differently. Both orders
	// must be rollable from the same records, which is how the contradiction is
	// survived rather than silently resolved.
	records := spendFixture()

	byPrincipal := Roll(records, PrincipalHierarchy...)
	byLimiter := Roll(records, LimiterHierarchy...)

	if byPrincipal.Totals.ActualCost != byLimiter.Totals.ActualCost {
		t.Errorf("the two hierarchies disagree on the total: %s vs %s",
			byPrincipal.Totals.ActualCost, byLimiter.Totals.ActualCost)
	}

	// 15 §5.1: org -> team -> product.
	if _, ok := byPrincipal.Path("acme", "support", "chatbot"); !ok {
		t.Error("PrincipalHierarchy does not nest org/team/product (15 §5.1)")
	}
	// 09 §2.2: org -> environment -> product -> team.
	if _, ok := byLimiter.Path("acme", "prod", "chatbot", "support"); !ok {
		t.Error("LimiterHierarchy does not nest org/environment/product/team (09 §2.2)")
	}
}

func TestOrthogonalDimensionsCutAcrossThePrincipalTree(t *testing.T) {
	// §5.2: by-provider answers "how much are we spending with each vendor?" and
	// is the input to per-vendor invoice reconciliation (§8).
	records := spendFixture()

	byProvider := GroupBy(records, DimProvider)
	if got := byProvider["openai"].ActualCost; got != 500 {
		t.Errorf("openai spend = %s, want 500", got)
	}
	if got := byProvider["anthropic"].ActualCost; got != 1000+2000+300+4000+700 {
		t.Errorf("anthropic spend = %s, want 8000", got)
	}

	var total Money
	for _, v := range byProvider {
		total += v.ActualCost
	}
	if want := Roll(records).Totals.ActualCost; total != want {
		t.Errorf("the by-provider cut sums to %s but the tree totals %s; the two "+
			"views must be the same records grouped differently (§5.2)", total, want)
	}

	byModel := GroupBy(records, DimPhysicalModel)
	if got := byModel["claude-haiku-4-5"].ActualCost; got != 4300 {
		t.Errorf("haiku spend = %s, want 4300", got)
	}
	if got := GroupBy(records, DimLogicalModel)["chat-default"].Records; got != len(records) {
		t.Errorf("logical-model cut covered %d records, want %d", got, len(records))
	}
}

func TestSavingsAndOverheadAreDerivedFromTheSameRecords(t *testing.T) {
	// §6.3's unified statement: gross spend, cache savings, routing savings, and
	// the cost of reliability, side by side from one record set.
	totals := Roll(spendFixture()).Totals

	if got := totals.GrossSpend(); got != 8500 {
		t.Errorf("gross spend = %s, want 8500 (terminal and non-terminal)", got)
	}
	if got := totals.CacheSavings(); got != 9000 {
		t.Errorf("cache savings = %s, want the avoided 9000 (§6.1)", got)
	}
	if got := totals.RoutingSavings(); got != 12000-4000 {
		t.Errorf("routing savings = %s, want baseline − actual over cheapest-capable "+
			"routes only (§6.2)", got)
	}
	if got := totals.FailoverOverhead(); got != 700 {
		t.Errorf("failover overhead = %s, want the 700 spent on the superseded "+
			"attempt (§6.3)", got)
	}
	if got := totals.TerminalCost; got != 8500-700 {
		t.Errorf("terminal cost = %s, want 7800", got)
	}
	if totals.CacheHits != 1 {
		t.Errorf("cache hits = %d, want 1", totals.CacheHits)
	}
	// The honesty column: how much of this total rests on an estimate (§8.2).
	if totals.EstimatedRecords != 1 {
		t.Errorf("estimated records = %d, want 1", totals.EstimatedRecords)
	}
	// Estimation error must be visible at every level, not only per record (§3.4).
	if got := totals.EstimationError(); got != totals.ActualCost-totals.EstimatedCost {
		t.Error("aggregate estimation error is not actual − estimate")
	}
}

func TestRoutingSavingsIgnoreRoutesTheRouterDidNotOptimize(t *testing.T) {
	// §6.2 sums over records where routing_reason = cheapest_capable. Counting a
	// primary route's baseline would credit the router for a choice it did not
	// make.
	records := []Record{
		{RoutingReason: RoutingPrimary, ActualCost: 100, BaselineCost: 900, IsTerminal: true},
		{RoutingReason: RoutingCheapestCapable, ActualCost: 100, BaselineCost: 400, IsTerminal: true},
	}
	if got := Roll(records).Totals.RoutingSavings(); got != 300 {
		t.Errorf("routing savings = %s, want 300 from the cheapest-capable route alone", got)
	}
}

func TestAggregatorAnswersTheLimitersSpendQuestion(t *testing.T) {
	// §7.2: metering supplies the spend figure; the limiter enforces against it.
	// The seam is one question with one answer and no enforcement vocabulary.
	agg := NewAggregator()
	for _, r := range spendFixture() {
		agg.Add(r)
	}

	var reader SpendReader = agg
	if got := reader.Spend(Subject{Dimension: DimTeam, ID: "support"}).ActualCost; got != 3800 {
		t.Errorf("team support spend = %s, want 3800", got)
	}
	if got := reader.Spend(Subject{Dimension: DimProduct, ID: "enrichment"}).ActualCost; got != 4700 {
		t.Errorf("product enrichment spend = %s, want 4700", got)
	}
	if got := reader.Spend(Subject{Dimension: DimKey, ID: "key-a"}).ActualCost; got != 3000 {
		t.Errorf("key-a spend = %s, want 3000", got)
	}
	// A subject that has spent nothing is a valid answer, not a failure.
	if got := reader.Spend(Subject{Dimension: DimTeam, ID: "nobody"}); got.Records != 0 || got.ActualCost != 0 {
		t.Errorf("unknown subject returned %+v, want a zero Totals", got)
	}

	if got := agg.Total().ActualCost; got != 8500 {
		t.Errorf("org-wide total = %s, want 8500", got)
	}
	if got := agg.By(DimProvider)["openai"].ActualCost; got != 500 {
		t.Errorf("aggregator by-provider openai = %s, want 500", got)
	}
	if got := agg.Hierarchy().Totals.ActualCost; got != 8500 {
		t.Errorf("aggregator hierarchy total = %s, want 8500", got)
	}
	// The map handed out is a copy: a caller must not be able to mutate the
	// aggregate it is reading.
	snapshot := agg.By(DimTeam)
	snapshot["support"] = Totals{}
	if agg.By(DimTeam)["support"].ActualCost != 3800 {
		t.Error("mutating the returned map changed the aggregator's own state")
	}
}

func TestAggregatorIsSafeUnderConcurrentAddAndRead(t *testing.T) {
	// The emitter's flush goroutine writes while dashboards and the limiter read.
	agg := NewAggregator()
	records := spendFixture()
	done := make(chan struct{})

	go func() {
		defer close(done)
		for i := 0; i < 200; i++ {
			agg.Add(records[i%len(records)])
		}
	}()
	for i := 0; i < 200; i++ {
		_ = agg.Spend(Subject{Dimension: DimTeam, ID: "support"})
		_ = agg.Total()
		_ = agg.By(DimProvider)
	}
	<-done

	if got := agg.Total().Records; got != 200 {
		t.Errorf("aggregator counted %d records, want 200", got)
	}
}

func TestForecastProjectsWithoutEnforcing(t *testing.T) {
	// §7.3: forecasting is an observation concern. It is the fuel gauge, not the
	// governor — and it stays in integer arithmetic so it is comparable against a
	// budget.
	spent := Money(25_000)
	if got := Forecast(spent, 6*time.Hour, 24*time.Hour); got != 100_000 {
		t.Errorf("Forecast = %s, want a 4× linear projection", got)
	}
	// Past the window there is nothing left to project.
	if got := Forecast(spent, 25*time.Hour, 24*time.Hour); got != spent {
		t.Errorf("Forecast past the window = %s, want the spend unchanged", got)
	}
	if got := Forecast(0, 6*time.Hour, 24*time.Hour); got != 0 {
		t.Errorf("Forecast of zero spend = %s, want 0", got)
	}
	// A sub-second elapsed window cannot support a projection.
	if got := Forecast(spent, time.Millisecond, 24*time.Hour); got != spent {
		t.Errorf("Forecast with no elapsed seconds = %s, want the spend unchanged", got)
	}
}

func TestUnknownDimensionGroupsRatherThanPanics(t *testing.T) {
	// This runs on the metering path, where a panic would be an outage.
	r := Record{Principal: Principal{Team: "support"}}
	if got := r.Value(Dimension("nonsense")); got != "" {
		t.Errorf("unknown dimension yielded %q, want the empty bucket", got)
	}
}
