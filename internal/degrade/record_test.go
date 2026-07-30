package degrade

import (
	"strings"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

func TestTakeMintsThePerRequestObservable(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	rec := NewRecorder(nil, h)

	deg, ok := rec.Take(DepConfigStore, ClassNone, "unreachable stale_for=42s")
	if !ok {
		t.Fatal("Take reported the config rung as off-ladder")
	}
	if deg.Stage != stageConfig {
		t.Errorf("stage=%q, want %q", deg.Stage, stageConfig)
	}
	if deg.Kind != KindConfigLastKnownGood {
		t.Errorf("kind=%q, want %q", deg.Kind, KindConfigLastKnownGood)
	}
	// The reason carries the posture and the doc clause, so whoever finds this in
	// a log aggregator can read the argument for it instead of guessing whether it
	// was a bug.
	for _, want := range []string{"posture=last_known_good", "04 §9.2", "unreachable stale_for=42s"} {
		if !strings.Contains(deg.Reason, want) {
			t.Errorf("reason %q is missing %q", deg.Reason, want)
		}
	}

	// The same call updated process health: a request marked degraded while
	// /health/ready reports ok is the failure mode that makes a ladder
	// untrustworthy.
	if rep := h.Report(); rep.Status != "degraded" {
		t.Errorf("Take did not mark health degraded: status=%q", rep.Status)
	}
}

func TestTakeCarriesTheLimiterClass(t *testing.T) {
	rec := NewRecorder(NewLadder(), nil)

	open, _ := rec.Take(DepLimiterStore, ClassRate, "meter=key:abc")
	closed, _ := rec.Take(DepLimiterStore, ClassBudget, "meter=team:xyz")

	if open.Kind != KindLimiterFailOpen || closed.Kind != KindLimiterFailClosed {
		t.Fatalf("limiter kinds crossed: rate=%q budget=%q", open.Kind, closed.Kind)
	}
	if !strings.Contains(open.Reason, "posture=open") || !strings.Contains(open.Reason, "class=rate") {
		t.Errorf("rate reason %q must state the fail-open posture and its class", open.Reason)
	}
	if !strings.Contains(closed.Reason, "posture=closed") || !strings.Contains(closed.Reason, "class=budget") {
		t.Errorf("budget reason %q must state the fail-closed posture and its class", closed.Reason)
	}
}

func TestTakeRefusesAnOffLadderDependency(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	rec := NewRecorder(nil, h)

	deg, ok := rec.Take("nonesuch", ClassNone, "boom")
	if ok {
		t.Error("Take accepted a dependency 04 §9 has no posture for")
	}
	if deg != (canonical.Degradation{}) {
		t.Errorf("Take returned %+v for an off-ladder dependency, want the zero value", deg)
	}
	if rep := h.Report(); rep.Status != "ok" {
		t.Errorf("an off-ladder Take changed health: status=%q", rep.Status)
	}
}

func TestBlockedAndRecovered(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	rec := NewRecorder(nil, h)

	deg, ok := rec.Blocked(DepConfigStore, ClassNone, "cold_start no_snapshot")
	if !ok {
		t.Fatal("Blocked reported the config rung as off-ladder")
	}
	if !strings.Contains(deg.Reason, "blocked cold_start no_snapshot") {
		t.Errorf("reason %q must record what was blocked; a silent refusal to start is indistinguishable from a crash", deg.Reason)
	}
	if rep := h.Report(); rep.Ready {
		t.Error("Blocked did not revoke readiness")
	}

	rec.Recovered(DepConfigStore, ClassNone)
	if rep := h.Report(); !rep.Ready || rep.Status != "ok" {
		t.Errorf("after Recovered: ready=%v status=%q, want true/ok", rep.Ready, rep.Status)
	}
}

func TestRecorderWorksWithoutHealth(t *testing.T) {
	rec := NewRecorder(NewLadder(), nil)
	if _, ok := rec.Take(DepCache, ClassNone, "timeout"); !ok {
		t.Error("a Recorder with no Health must still mint degradations")
	}
	rec.Recovered(DepCache, ClassNone)
}

func TestNewRecorderBorrowsTheHealthLadder(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	rec := NewRecorder(nil, h)
	if rec.ladder != h.Ladder() {
		t.Error("a Recorder built with a nil ladder must use the Health's, not a second copy that could drift")
	}
}
