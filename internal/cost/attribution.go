package cost

import (
	"math"
	"sort"
	"sync"
	"time"
)

// Dimension is one axis a record can be rolled up along (15 §5).
//
// Every dimension is a plain scalar field on the record, so a rollup is a GROUP
// BY and nothing more. That is deliberate: §5.2 rejects a bespoke attribution
// engine precisely because it would be a second source of truth that could
// disagree with the records. Attribution here *is* aggregation over the records.
type Dimension string

const (
	DimOrg         Dimension = "org"
	DimTeam        Dimension = "team"
	DimProduct     Dimension = "product"
	DimEnvironment Dimension = "environment"
	DimKey         Dimension = "api_key_id"

	// The orthogonal dimensions of §5.2. They cut ACROSS the principal tree and
	// matter just as much: by-provider is the input to vendor negotiation and to
	// per-vendor invoice reconciliation (§8), by-logical-model is the input to
	// router tuning and to deciding whether a logical model's default binding
	// should change.
	DimProvider      Dimension = "physical_provider"
	DimPhysicalModel Dimension = "physical_model"
	DimLogicalModel  Dimension = "logical_model"
)

// PrincipalHierarchy is the principal rollup path of 15 §5.1, ordered
// top-down: reading it forwards answers "where did the org's money go?", reading
// it backwards answers "who is responsible for this key's spend?".
//
// # A contradiction between the design documents
//
// 15 §5.1 nests org → team → product → environment → key. 09 §2.2 nests
// global → provider-account → environment → product → team → api-key, which
// swaps team and product AND lifts environment above both. The two orders are
// incompatible, and a rollup built on one does not answer the other's questions.
//
// This package follows 15 §5.1, because 15 owns cost attribution and this is its
// rollup — but it does not hard-code the choice: Roll and NewAggregator take the
// path as an argument, so a limiter that needs 09 §2.2's containment order can
// roll the same records along it. The contradiction is flagged rather than
// silently resolved, because whichever order finance's chargeback actually uses
// is an organizational fact neither document has settled.
var PrincipalHierarchy = []Dimension{DimOrg, DimTeam, DimProduct, DimEnvironment, DimKey}

// LimiterHierarchy is 09 §2.2's containment order, offered so the limiter's
// budget nesting can be rolled from the same records (see PrincipalHierarchy).
// It omits `global` and `provider-account`, which are limiter subjects rather
// than attribution dimensions of a metering record.
var LimiterHierarchy = []Dimension{DimOrg, DimEnvironment, DimProduct, DimTeam, DimKey}

// Value reads a dimension off a record. An unknown dimension yields the empty
// string, which groups under a single visible bucket rather than panicking on
// the metering path.
func (r Record) Value(d Dimension) string {
	switch d {
	case DimOrg:
		return r.Principal.Org
	case DimTeam:
		return r.Principal.Team
	case DimProduct:
		return r.Principal.Product
	case DimEnvironment:
		return r.Principal.Environment
	case DimKey:
		return r.Principal.KeyID
	case DimProvider:
		return r.PhysicalProvider
	case DimPhysicalModel:
		return r.PhysicalModel
	case DimLogicalModel:
		return r.LogicalModel
	default:
		return ""
	}
}

// Subject names one node of the attribution space: a dimension and an id.
//
// It is the shape the rate limiter asks spend questions in, because a budget is
// scoped to exactly this — "team:support", "product:chatbot" (09 §2.2).
type Subject struct {
	Dimension Dimension
	ID        string
}

// Totals is the aggregate of a set of records.
//
// Money fields are only summable because Money is exact (see money.go): a rollup
// is an associative fold, and with floats the same records would total
// differently depending on grouping order.
type Totals struct {
	Records int

	InputTokens        int64
	OutputTokens       int64
	CachedTokens       int64
	WastedOutputTokens int64

	// EstimatedCost and ActualCost are summed separately so estimation bias is
	// visible at every level of the hierarchy, not just per record (§3.4).
	EstimatedCost Money
	ActualCost    Money

	// AvoidedCost and BaselineCost carry the counterfactuals of §6.
	AvoidedCost  Money
	BaselineCost Money

	// TerminalCost is spend on the attempts that actually produced answers, and
	// OverheadCost is spend on attempts that failed or were superseded. Their
	// split is what makes the price of failover reliability a first-class number
	// (§2.2, §6.3) instead of a mystery inside the invoice.
	TerminalCost Money
	OverheadCost Money

	// CheapestCapableActual and CheapestCapableBaseline are restricted to
	// cheapest-capable routes, so routing savings is a comparison over the
	// records the router actually optimized rather than over all traffic (§6.2).
	CheapestCapableActual   Money
	CheapestCapableBaseline Money

	CacheHits int

	// EstimatedRecords counts records whose figures rest on an estimate rather
	// than a provider report. It is the honesty column on every rollup: a total
	// with a large estimated share is a weaker claim than one without, and §8.2
	// is explicit that the gateway's figure is modeled.
	EstimatedRecords int
}

// Add folds one record into the totals.
func (t *Totals) Add(r Record) {
	t.Records++
	t.InputTokens += int64(r.InputTokens)
	t.OutputTokens += int64(r.OutputTokens)
	t.CachedTokens += int64(r.CachedTokens)
	t.WastedOutputTokens += int64(r.WastedOutputTokens)
	t.EstimatedCost += r.EstimatedCost
	t.ActualCost += r.ActualCost
	t.AvoidedCost += r.AvoidedCost
	t.BaselineCost += r.BaselineCost

	if r.IsTerminal {
		t.TerminalCost += r.ActualCost
	} else {
		t.OverheadCost += r.ActualCost
	}
	if r.RoutingReason == RoutingCheapestCapable {
		t.CheapestCapableActual += r.ActualCost
		t.CheapestCapableBaseline += r.BaselineCost
	}
	if r.CacheOutcome.IsHit() {
		t.CacheHits++
	}
	if r.UsageSource == SourceEstimated {
		t.EstimatedRecords++
	}
}

// GrossSpend is Σ ActualCost across terminal and non-terminal attempts (§6.3).
func (t Totals) GrossSpend() Money { return t.ActualCost }

// CacheSavings is Σ AvoidedCost over cache hits (§6.1).
//
// It is a COUNTERFACTUAL: it assumes the cached request would otherwise have
// been made. The assumption is recorded on the record (the pricing version and
// the model the hit stood in for) so the figure is reproducible rather than a
// marketing number (§6.3).
func (t Totals) CacheSavings() Money { return t.AvoidedCost }

// RoutingSavings is Σ (baseline − actual) over cheapest-capable routes (§6.2).
//
// Honest only while the baseline is defined and stable; a moving baseline makes
// savings unfalsifiable, which is why the baseline is priced from the same
// versioned table as the actual.
func (t Totals) RoutingSavings() Money {
	return t.CheapestCapableBaseline - t.CheapestCapableActual
}

// FailoverOverhead is the cost of reliability: spend on attempts that did not
// produce the answer the caller received (§6.3).
func (t Totals) FailoverOverhead() Money { return t.OverheadCost }

// EstimationError is the aggregate actual − estimate (§3.4). A persistent bias
// is the signal; a single record's error is noise.
func (t Totals) EstimationError() Money { return t.ActualCost - t.EstimatedCost }

// Node is one node of a hierarchical rollup: a dimension value, its totals, and
// its children. Any node's cost is the sum of its children's, which is what
// makes §5.1's tree a single associative aggregation.
type Node struct {
	Dimension Dimension
	ID        string
	Totals    Totals

	children map[string]*Node
	order    []Dimension
	depth    int
}

func newNode(d Dimension, id string, order []Dimension, depth int) *Node {
	return &Node{Dimension: d, ID: id, order: order, depth: depth}
}

func (n *Node) add(r Record) {
	n.Totals.Add(r)
	if n.depth >= len(n.order) {
		return
	}
	d := n.order[n.depth]
	id := r.Value(d)
	if n.children == nil {
		n.children = map[string]*Node{}
	}
	child, ok := n.children[id]
	if !ok {
		child = newNode(d, id, n.order, n.depth+1)
		n.children[id] = child
	}
	child.add(r)
}

// Child returns a direct child by id.
func (n *Node) Child(id string) (*Node, bool) {
	c, ok := n.children[id]
	return c, ok
}

// Children returns direct children sorted by id, so a rendered rollup is
// deterministic and diffable.
func (n *Node) Children() []*Node {
	out := make([]*Node, 0, len(n.children))
	for _, c := range n.children {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Path walks the tree by successive ids, so a caller can ask for
// org/team/product without chaining Child calls.
func (n *Node) Path(ids ...string) (*Node, bool) {
	cur := n
	for _, id := range ids {
		next, ok := cur.Child(id)
		if !ok {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// Roll aggregates records into a hierarchy. With no dimensions it defaults to
// PrincipalHierarchy, the tree of §5.1.
func Roll(records []Record, dims ...Dimension) *Node {
	if len(dims) == 0 {
		dims = PrincipalHierarchy
	}
	root := newNode("", "", dims, 0)
	for _, r := range records {
		root.add(r)
	}
	return root
}

// GroupBy aggregates records along a single dimension — the orthogonal cuts of
// §5.2, and the shape of every "spend by provider / by model" question.
func GroupBy(records []Record, d Dimension) map[string]Totals {
	out := map[string]Totals{}
	for _, r := range records {
		t := out[r.Value(d)]
		t.Add(r)
		out[r.Value(d)] = t
	}
	return out
}

// SpendReader is the read seam the rate limiter consumes (15 §7.2).
//
// The division of labor it encodes: metering OBSERVES and supplies the spend
// figure; the limiter ENFORCES against it (§7.1). Keeping them apart is why
// observation can be non-blocking and best-effort while enforcement is blocking
// and on-path — merging them would force the meter onto the critical path just
// to satisfy the enforcer, defeating the constraint of §1.
//
// The limiter owns its own windowed counters and its reservation state (09 §4,
// §5); what it cannot compute for itself is settled actual spend per subject,
// because that requires the pricing and reconciliation this package performs.
// So this interface is deliberately narrow: one question, one answer, no
// enforcement vocabulary.
type SpendReader interface {
	// Spend returns the settled totals for a subject. A subject with no records
	// yields a zero Totals rather than an error, because "this team has spent
	// nothing" is a valid answer and not a failure.
	Spend(s Subject) Totals
}

// Aggregator maintains rollups incrementally so the queries of §5 are cheap
// reads rather than full scans of the raw record stream (§10.3).
//
// Raw per-attempt records are high-volume — one or more per request, on every
// request, with no sampling (§12.3) — and the questions are asked far more often
// than the events occur. So the aggregate is maintained on write and the raw
// stream is retained separately for audit, reconciliation, and re-aggregation
// along dimensions nobody has thought of yet. This mirrors the observability
// design's split between raw high-cardinality events and pre-aggregated series,
// for the same reason.
//
// It is the in-process form of §10.3's aggregation store: correct, queryable,
// and explicitly not durable. A production deployment aggregates in the store
// behind the emitter's Sink; this is what makes the same rollups available to
// tests and to a single-instance deployment without one.
type Aggregator struct {
	mu   sync.RWMutex
	root *Node
	flat map[Dimension]map[string]Totals
	all  Totals
}

// flatDimensions are the axes an Aggregator indexes independently of the
// hierarchy: every principal dimension (so a Subject query at any level is a map
// lookup rather than a tree walk) plus the orthogonal cuts of §5.2.
var flatDimensions = []Dimension{
	DimOrg, DimTeam, DimProduct, DimEnvironment, DimKey,
	DimProvider, DimPhysicalModel, DimLogicalModel,
}

// NewAggregator builds an aggregator over a hierarchy, defaulting to §5.1's.
func NewAggregator(dims ...Dimension) *Aggregator {
	if len(dims) == 0 {
		dims = PrincipalHierarchy
	}
	a := &Aggregator{
		root: newNode("", "", dims, 0),
		flat: make(map[Dimension]map[string]Totals, len(flatDimensions)),
	}
	for _, d := range flatDimensions {
		a.flat[d] = map[string]Totals{}
	}
	return a
}

// Add folds a record in. It is safe for concurrent use because the emitter's
// flush goroutine writes while dashboards and the limiter read.
func (a *Aggregator) Add(r Record) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.root.add(r)
	a.all.Add(r)
	for _, d := range flatDimensions {
		id := r.Value(d)
		t := a.flat[d][id]
		t.Add(r)
		a.flat[d][id] = t
	}
}

// Spend implements SpendReader.
func (a *Aggregator) Spend(s Subject) Totals {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.flat[s.Dimension][s.ID]
}

// Total is the org-wide aggregate: the top of §5.1's tree.
func (a *Aggregator) Total() Totals {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.all
}

// By returns the totals for every value of one dimension (§5.2).
func (a *Aggregator) By(d Dimension) map[string]Totals {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make(map[string]Totals, len(a.flat[d]))
	for k, v := range a.flat[d] {
		out[k] = v
	}
	return out
}

// Hierarchy returns the live rollup tree.
//
// The returned nodes share structure with the aggregator, so a caller must treat
// them as read-only; copying the whole tree on every dashboard read would make
// the cheap-read property this type exists for untrue.
func (a *Aggregator) Hierarchy() *Node {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.root
}

// Forecast projects a subject's end-of-window spend from its current rate
// (§7.3).
//
// Forecasting is an OBSERVATION concern and therefore lives here rather than in
// the limiter: it flags principals trending to breach before they do, and it
// changes nothing by itself. It is the fuel gauge; the limiter is the governor.
//
// The projection is deliberately the simplest defensible one — linear
// extrapolation of the observed rate over the remaining window — because a more
// elaborate model would imply a confidence the input does not support, and the
// figure is advisory input to an alert, not an enforcement decision. It stays in
// integer arithmetic for the same reason every other figure here does: a
// forecast that feeds a budget alert is compared against a budget, and the two
// must be commensurable.
func Forecast(spent Money, elapsed, window time.Duration) Money {
	e := int64(elapsed / time.Second)
	w := int64(window / time.Second)
	if spent <= 0 || e <= 0 || w <= e {
		return spent
	}
	if int64(spent) > math.MaxInt64/w {
		// Divide first to stay in range. The precision lost is far below one
		// micro-cent relative to a figure this large.
		return Money(int64(spent) / e * w)
	}
	return Money(int64(spent) * w / e)
}
