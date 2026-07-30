package degrade

import (
	"strings"
	"sync"
	"testing"
	"time"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *testClock {
	return &testClock{t: time.Date(2026, 7, 30, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func condFor(t *testing.T, rep Report, dep Dependency, class Class) Condition {
	t.Helper()
	for _, c := range rep.Conditions {
		if c.Rung.Dep == dep && c.Rung.Class == class {
			return c
		}
	}
	t.Fatalf("no condition for %s/%s in report", dep, class)
	return Condition{}
}

func TestHealthStartsCleanAndCoversEveryRung(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	rep := h.Report()

	if rep.Status != "ok" || !rep.Ready {
		t.Fatalf("fresh health: status=%q ready=%v, want ok/true", rep.Status, rep.Ready)
	}
	if len(rep.Conditions) != len(NewLadder().Rungs()) {
		t.Errorf("report covers %d rungs, want all %d", len(rep.Conditions), len(NewLadder().Rungs()))
	}
	if d := rep.Degraded(); len(d) != 0 {
		t.Errorf("fresh health has %d degraded rungs, want 0", len(d))
	}
	if degs := rep.Degradations(); len(degs) != 0 {
		t.Errorf("fresh health emits %d degradations, want 0", len(degs))
	}
	for key, v := range rep.Checks() {
		if v != "ok" {
			t.Errorf("check %q = %q on a fresh health, want ok", key, v)
		}
	}
}

// TestDegradedDoesNotFailReadiness is the most important assertion in this file.
// A gateway that removes itself from the load balancer because its cache is down
// has converted a cost regression into an outage — the exact inversion the
// degradation ladder exists to prevent.
func TestDegradedDoesNotFailReadiness(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	h.MarkDegraded(DepCache, ClassNone, "dial tcp: connection refused")

	rep := h.Report()
	if !rep.Ready {
		t.Error("a degraded cache must not fail readiness")
	}
	if rep.Status != "degraded" {
		t.Errorf("status=%q, want degraded", rep.Status)
	}
}

// TestFailClosedRungsAreScopedNotFleetWide checks the subtler half: even the
// fail-closed rungs keep the instance ready. 04 §9.5 scopes a secrets outage to
// the affected provider and §9.4 scopes a budget rejection to the capped
// principal; taking the instance out of service for either would widen a
// deliberately narrow blast radius to everything.
func TestFailClosedRungsAreScopedNotFleetWide(t *testing.T) {
	for _, tc := range []struct {
		dep   Dependency
		class Class
	}{
		{DepSecrets, ClassNone},
		{DepLimiterStore, ClassBudget},
	} {
		h := NewHealth(NewLadder(), newClock().Now)
		h.MarkDegraded(tc.dep, tc.class, "store unreachable")

		rep := h.Report()
		if !rep.Ready {
			t.Errorf("%s/%s fail-closed must stay READY: the rejection is scoped, not fleet-wide", tc.dep, tc.class)
		}
		if rep.Status != "degraded" {
			t.Errorf("%s/%s: status=%q, want degraded", tc.dep, tc.class, rep.Status)
		}
	}
}

// TestBlockedFailsReadiness covers the one condition 04 §6.3 puts there: a cold
// instance with no policy to serve under.
func TestBlockedFailsReadiness(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	h.MarkBlocked(DepConfigStore, ClassNone, "cold_start no_snapshot")

	rep := h.Report()
	if rep.Ready {
		t.Error("a blocked rung must fail readiness")
	}
	if rep.Status != "unavailable" {
		t.Errorf("status=%q, want unavailable", rep.Status)
	}
	if c := condFor(t, rep, DepConfigStore, ClassNone); c.State != StateBlocked {
		t.Errorf("config rung state=%q, want %q", c.State, StateBlocked)
	}
	// Blocked outranks degraded: a report where anything is blocked is
	// unavailable, not merely degraded.
	h.MarkDegraded(DepCache, ClassNone, "down")
	if rep := h.Report(); rep.Status != "unavailable" || rep.Ready {
		t.Errorf("blocked + degraded: status=%q ready=%v, want unavailable/false", rep.Status, rep.Ready)
	}
}

// TestSinceSurvivesRepeatedReports is 04 §9.2's staleness metric working. The
// reloader re-reports the same unreachable source every interval; if each report
// reset the clock, a config store dark for an hour would permanently look like it
// just broke and would never cross an alert threshold.
func TestSinceSurvivesRepeatedReports(t *testing.T) {
	clock := newClock()
	h := NewHealth(NewLadder(), clock.Now)

	h.MarkDegraded(DepConfigStore, ClassNone, "unreachable")
	start := condFor(t, h.Report(), DepConfigStore, ClassNone).Since

	for range 5 {
		clock.advance(15 * time.Second)
		h.MarkDegraded(DepConfigStore, ClassNone, "unreachable")
	}

	c := condFor(t, h.Report(), DepConfigStore, ClassNone)
	if !c.Since.Equal(start) {
		t.Errorf("Since moved from %v to %v across repeated reports", start, c.Since)
	}
	if c.Count != 1 {
		t.Errorf("Count=%d after one sustained outage, want 1: Count distinguishes flapping from sustained", c.Count)
	}
	if got := clock.Now().Sub(c.Since); got != 75*time.Second {
		t.Errorf("outage duration = %v, want 75s", got)
	}
}

func TestRecoveryClearsARungAndFlappingIsCounted(t *testing.T) {
	clock := newClock()
	h := NewHealth(NewLadder(), clock.Now)

	for range 3 {
		h.MarkDegraded(DepCache, ClassNone, "down")
		clock.advance(time.Second)
		h.MarkHealthy(DepCache, ClassNone)
		clock.advance(time.Second)
	}

	rep := h.Report()
	if rep.Status != "ok" || !rep.Ready {
		t.Errorf("after recovery: status=%q ready=%v, want ok/true", rep.Status, rep.Ready)
	}
	c := condFor(t, rep, DepCache, ClassNone)
	if c.State != StateHealthy {
		t.Errorf("state=%q, want %q", c.State, StateHealthy)
	}
	if !c.Since.IsZero() {
		t.Errorf("Since=%v on a healthy rung, want zero", c.Since)
	}
	if c.Count != 3 {
		t.Errorf("Count=%d after 3 flaps, want 3", c.Count)
	}
}

func TestReportRendersForTheReadinessEndpoint(t *testing.T) {
	clock := newClock()
	h := NewHealth(NewLadder(), clock.Now)
	h.MarkDegraded(DepConfigStore, ClassNone, "unreachable")
	clock.advance(90 * time.Second)

	rep := h.Report()

	checks := rep.Checks()
	if len(checks) != len(rep.Conditions) {
		t.Errorf("Checks has %d entries for %d conditions", len(checks), len(rep.Conditions))
	}
	// ADR-0013's split must be visible in the body rather than collapsed into one
	// line that could only report half of it.
	for _, key := range []string{"limiter_store/rate", "limiter_store/budget", "config_store", "cache"} {
		if _, ok := checks[key]; !ok {
			t.Errorf("Checks is missing %q", key)
		}
	}

	line := checks["config_store"]
	for _, want := range []string{"degraded", "posture=last_known_good", "for=1m30s", "reason=unreachable"} {
		if !strings.Contains(line, want) {
			t.Errorf("config_store check %q is missing %q", line, want)
		}
	}

	degs := rep.Degradations()
	if len(degs) != 1 {
		t.Fatalf("%d degradations, want 1", len(degs))
	}
	if degs[0].Kind != KindConfigLastKnownGood || degs[0].Stage != stageConfig {
		t.Errorf("degradation = %+v, want kind=%s stage=%s", degs[0], KindConfigLastKnownGood, stageConfig)
	}
}

func TestReportOrderIsStable(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	h.MarkDegraded(DepSecrets, ClassNone, "x")
	h.MarkDegraded(DepCache, ClassNone, "y")

	first := h.Report()
	for range 20 {
		next := h.Report()
		for i := range first.Conditions {
			if first.Conditions[i].Rung.Dep != next.Conditions[i].Rung.Dep ||
				first.Conditions[i].Rung.Class != next.Conditions[i].Rung.Class {
				t.Fatalf("report order is unstable at index %d", i)
			}
		}
	}
	// Ladder order, so an on-call reader sees the cheapest rung first.
	for i := 1; i < len(first.Conditions); i++ {
		if first.Conditions[i-1].Rung.Order > first.Conditions[i].Rung.Order {
			t.Fatalf("report is not in ladder order at index %d", i)
		}
	}
}

func TestUnknownDependencyIsNotRecorded(t *testing.T) {
	h := NewHealth(NewLadder(), newClock().Now)
	h.MarkDegraded("nonesuch", ClassNone, "boom")
	h.MarkBlocked("nonesuch", ClassNone, "boom")

	rep := h.Report()
	if rep.Status != "ok" || !rep.Ready {
		t.Errorf("an off-ladder dependency changed health: status=%q ready=%v", rep.Status, rep.Ready)
	}
	for _, c := range rep.Conditions {
		if c.Rung.Dep == "nonesuch" {
			t.Error("an off-ladder dependency appeared in the report under a synthetic rung")
		}
	}
}

// TestHealthIsConcurrencySafe matters because the reporters are independent
// goroutines — the reloader's poll loop, per-request stages, the readiness handler
// — and none of them coordinate.
func TestHealthIsConcurrencySafe(t *testing.T) {
	h := NewHealth(NewLadder(), time.Now)
	deps := []Dependency{DepCache, DepVectorIndex, DepConfigStore, DepTelemetry, DepMetering, DepSecrets, DepProvider}

	var wg sync.WaitGroup
	for _, dep := range deps {
		wg.Add(1)
		go func(d Dependency) {
			defer wg.Done()
			for i := range 200 {
				if i%2 == 0 {
					h.MarkDegraded(d, ClassNone, "flap")
				} else {
					h.MarkHealthy(d, ClassNone)
				}
			}
		}(dep)
	}
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 200 {
				rep := h.Report()
				_ = rep.Checks()
				_ = rep.Degradations()
			}
		}()
	}
	wg.Wait()
}
