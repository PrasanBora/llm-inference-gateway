package degrade

import (
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/gateway"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
)

// The ladder's ORDER is the thing worth testing. Every posture in it is also
// implementable as a conditional inside the stage that owns it — what a stage
// cannot express, and what these tests exist for, is that the sequence 04 §9 puts
// them in is the sequence they are actually taken in.

func TestLadderInvariants(t *testing.T) {
	if err := NewLadder().Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// TestEveryRungCarriesItsDocCells checks that each rung reproduces 04 §9.7's
// Behavior and Cost columns. An empty one means a rung was added without reading
// the row it is supposed to implement, and it also leaves the readiness surface
// unable to explain the degradation to an on-call reader.
func TestEveryRungCarriesItsDocCells(t *testing.T) {
	for _, r := range NewLadder().Rungs() {
		if r.Behavior == "" {
			t.Errorf("rung %s/%s has no Behavior (04 §9.7 column 2)", r.Dep, r.Class)
		}
		if r.Cost == "" {
			t.Errorf("rung %s/%s has no Cost (04 §9.7 column 4) — a posture whose price is unstated has not been weighed", r.Dep, r.Class)
		}
	}
}

// TestLadderIsTheSequenceIn04Section9 pins the full table. It is written out
// verbatim rather than derived, because a test that computed the expectation from
// the same slice under test would pass against any reordering.
func TestLadderIsTheSequenceIn04Section9(t *testing.T) {
	want := []struct {
		order   int
		dep     Dependency
		class   Class
		posture Posture
		section string
	}{
		{1, DepCache, ClassNone, PostureFailOpen, "04 §9.1"},
		{1, DepVectorIndex, ClassNone, PostureFailOpen, "04 §9.1"},
		{2, DepConfigStore, ClassNone, PostureLastKnownGood, "04 §9.2"},
		{3, DepTelemetry, ClassNone, PostureBestEffortDrop, "04 §9.3"},
		{4, DepMetering, ClassNone, PostureBestEffortDrop, "04 §9.3"},
		{5, DepLimiterStore, ClassRate, PostureFailOpen, "04 §9.4"},
		{6, DepLimiterStore, ClassBudget, PostureFailClosed, "04 §9.4"},
		{7, DepSecrets, ClassNone, PostureFailClosed, "04 §9.5"},
		{8, DepProvider, ClassNone, PostureFailover, "04 §9.6"},
	}

	got := NewLadder().Rungs()
	if len(got) != len(want) {
		t.Fatalf("ladder has %d rungs, want %d", len(got), len(want))
	}
	for i, w := range want {
		g := got[i]
		if g.Order != w.order || g.Dep != w.dep || g.Class != w.class {
			t.Errorf("rung %d: got %d/%s/%s, want %d/%s/%s",
				i, g.Order, g.Dep, g.Class, w.order, w.dep, w.class)
		}
		if g.Posture != w.posture {
			t.Errorf("rung %d (%s/%s): posture %q, want %q — 04 §9.7 is the source",
				i, g.Dep, g.Class, g.Posture, w.posture)
		}
		if g.Section != w.section {
			t.Errorf("rung %d (%s/%s): section %q, want %q", i, g.Dep, g.Class, g.Section, w.section)
		}
	}
}

// TestCheapestCapabilityIsShedFirst is the ordering claim stated as the property
// it buys: at every point on the ladder, everything already given up cost less
// than what is being given up now.
func TestCheapestCapabilityIsShedFirst(t *testing.T) {
	l := NewLadder()

	// The accelerators go before policy freshness, which goes before
	// observability, which goes before enforcement exactness, which goes before
	// anyone's availability.
	pairs := []struct{ a, b Dependency }{
		{DepCache, DepConfigStore},
		{DepVectorIndex, DepConfigStore},
		{DepConfigStore, DepTelemetry},
		{DepTelemetry, DepMetering},
		{DepMetering, DepLimiterStore},
		{DepLimiterStore, DepSecrets},
		{DepSecrets, DepProvider},
	}
	for _, p := range pairs {
		aClass, bClass := ClassNone, ClassNone
		if p.a == DepLimiterStore {
			aClass = ClassRate
		}
		if p.b == DepLimiterStore {
			bClass = ClassRate
		}
		if !l.Precedes(p.a, aClass, p.b, bClass) {
			t.Errorf("%s must be shed before %s (04 §9 sequence)", p.a, p.b)
		}
		if l.Precedes(p.b, bClass, p.a, aClass) {
			t.Errorf("%s must NOT be shed before %s", p.b, p.a)
		}
	}

	// The two halves of ADR-0013 are ordered against each other: relaxing a rate
	// limit is cheaper than rejecting for an unverifiable spend cap, so it happens
	// first. An implementation that rejected before relaxing would pay the larger
	// cost while the smaller one was still available.
	if !l.Precedes(DepLimiterStore, ClassRate, DepLimiterStore, ClassBudget) {
		t.Error("the fail-open rate rung must precede the fail-closed budget rung (04 §9.4)")
	}

	// Nothing on the same rung is a prerequisite of anything else on it: 04 §9.1
	// puts the exact cache and the vector index together.
	if l.Precedes(DepCache, ClassNone, DepVectorIndex, ClassNone) ||
		l.Precedes(DepVectorIndex, ClassNone, DepCache, ClassNone) {
		t.Error("cache and vector index share rung 1; neither precedes the other")
	}
}

func TestShedBeforeExcludesTheSameRung(t *testing.T) {
	l := NewLadder()

	before := l.ShedBefore(DepVectorIndex, ClassNone)
	if len(before) != 0 {
		t.Errorf("nothing is shed before rung 1, got %d rungs", len(before))
	}

	// Orders 1 through 6, and order 1 holds two rungs.
	before = l.ShedBefore(DepSecrets, ClassNone)
	if len(before) != 7 {
		t.Fatalf("7 rungs precede the secrets rung, got %d", len(before))
	}
	for _, r := range before {
		if r.Order >= l.Order(DepSecrets, ClassNone) {
			t.Errorf("rung %s/%s at order %d is not before the secrets rung", r.Dep, r.Class, r.Order)
		}
	}
}

// TestOnlyTheCheapestRungIsSilent checks 04 §9's organizing principle: automatic
// and unalarmed for degradations that cost only money and observability,
// deliberate and surfaced for anything that could cost correctness or safety.
func TestOnlyTheCheapestRungIsSilent(t *testing.T) {
	for _, r := range NewLadder().Rungs() {
		wantSilent := r.Order == 1
		if r.Silent != wantSilent {
			t.Errorf("rung %s/%s (order %d): Silent=%v, want %v — only 04 §9.1 is silent",
				r.Dep, r.Class, r.Order, r.Silent, wantSilent)
		}
	}
}

// TestNoFailClosedRungPrecedesAFailOpenOne restates 04 §9.7's closing sentence as
// a check that survives an edit to the table.
func TestNoFailClosedRungPrecedesAFailOpenOne(t *testing.T) {
	l := NewLadder()
	for _, closed := range l.Rungs() {
		if closed.Posture != PostureFailClosed {
			continue
		}
		for _, open := range l.Rungs() {
			switch open.Posture {
			case PostureFailOpen, PostureLastKnownGood, PostureBestEffortDrop:
				if closed.Order < open.Order {
					t.Errorf("fail-closed %s/%s (order %d) precedes availability-preserving %s/%s (order %d)",
						closed.Dep, closed.Class, closed.Order, open.Dep, open.Class, open.Order)
				}
			case PostureFailClosed, PostureFailover:
			}
		}
	}
}

// TestVocabularyIsSharedWithTheShippedLimiter is the test that keeps this package
// consistent with ADR-0013 rather than parallel to it. The limiter shipped first
// and its strings are already in telemetry; if these ever diverge, a dashboard
// filtering on limiter_fail_open silently stops matching half the events.
func TestVocabularyIsSharedWithTheShippedLimiter(t *testing.T) {
	if string(PostureFailOpen) != string(limiter.FailOpen) {
		t.Errorf("PostureFailOpen=%q but limiter.FailOpen=%q", PostureFailOpen, limiter.FailOpen)
	}
	if string(PostureFailClosed) != string(limiter.FailClosed) {
		t.Errorf("PostureFailClosed=%q but limiter.FailClosed=%q", PostureFailClosed, limiter.FailClosed)
	}
	if KindLimiterFailOpen != limiter.DegradeFailOpen {
		t.Errorf("KindLimiterFailOpen=%q but limiter.DegradeFailOpen=%q", KindLimiterFailOpen, limiter.DegradeFailOpen)
	}
	if KindLimiterFailClosed != limiter.DegradeFailClosed {
		t.Errorf("KindLimiterFailClosed=%q but limiter.DegradeFailClosed=%q", KindLimiterFailClosed, limiter.DegradeFailClosed)
	}

	l := NewLadder()
	for _, class := range []Class{ClassRate, ClassBudget} {
		r, ok := l.Rung(DepLimiterStore, class)
		if !ok {
			t.Fatalf("no limiter rung for class %q", class)
		}
		if r.Stage != limiter.StageName {
			t.Errorf("limiter/%s rung stage=%q but limiter.StageName=%q", class, r.Stage, limiter.StageName)
		}
	}
}

// TestStageAttributionMatchesThePipeline pins the rungs that name a real pipeline
// stage against internal/gateway's constants, so a stage rename cannot leave the
// ladder attributing degradations to a stage that no longer exists.
func TestStageAttributionMatchesThePipeline(t *testing.T) {
	want := map[Dependency]string{
		DepCache:        gateway.StageCache,
		DepVectorIndex:  gateway.StageCache,
		DepLimiterStore: gateway.StageLimiter,
		DepSecrets:      gateway.StageProvider,
		DepProvider:     gateway.StageProvider,
	}
	for _, r := range NewLadder().Rungs() {
		w, ok := want[r.Dep]
		if !ok {
			continue // ambient services (04 §2.9) have no pipeline stage
		}
		if r.Stage != w {
			t.Errorf("rung %s/%s stage=%q, want the pipeline's %q", r.Dep, r.Class, r.Stage, w)
		}
	}
}

func TestOffLadderDependencyIsNotGuessedAt(t *testing.T) {
	l := NewLadder()

	if _, ok := l.Rung("nonesuch", ClassNone); ok {
		t.Error("an unknown dependency must not resolve to a rung")
	}
	if p := l.Posture("nonesuch", ClassNone); p != "" {
		t.Errorf("Posture of an unknown dependency = %q, want empty: a default here answers a question the design was never asked", p)
	}
	if o := l.Order("nonesuch", ClassNone); o != 0 {
		t.Errorf("Order of an unknown dependency = %d, want 0", o)
	}
	// The limiter's rungs are class-qualified, so the unqualified lookup is not a
	// rung either — asking for "the limiter's posture" without saying what the
	// limit protects has no answer (ADR-0013).
	if _, ok := l.Rung(DepLimiterStore, ClassNone); ok {
		t.Error("DepLimiterStore with no class must not resolve: ADR-0013's posture depends on the class")
	}
}

// TestValidateCatchesAnInvertedLadder proves Validate is load-bearing rather than
// a tautology over a table that is correct by construction.
func TestValidateCatchesAnInvertedLadder(t *testing.T) {
	cases := map[string]func(*Ladder){
		"fail-closed rung moved ahead of a fail-open one": func(l *Ladder) {
			l.rungs[6].Order = 1 // the secrets rung, ahead of everything
			l.rungs[0].Order = 7
		},
		"rung with no posture": func(l *Ladder) { l.rungs[2].Posture = "" },
		"rung with no kind":    func(l *Ladder) { l.rungs[2].Kind = "" },
		"duplicate kind":       func(l *Ladder) { l.rungs[3].Kind = l.rungs[2].Kind },
		"slice out of order":   func(l *Ladder) { l.rungs[0].Order, l.rungs[8].Order = 8, 1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			l := NewLadder()
			mutate(l)
			if err := l.Validate(); err == nil {
				t.Error("Validate accepted a broken ladder")
			}
		})
	}
}
