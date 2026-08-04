package chaos_test

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/PrasanBora/llm-inference-gateway/internal/cache/semantic"
	"github.com/PrasanBora/llm-inference-gateway/internal/config/watch"
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
	"github.com/PrasanBora/llm-inference-gateway/internal/limiter"
	"github.com/PrasanBora/llm-inference-gateway/test/mockprovider"
)

// The ladder as a whole: combinations, ordering, and degraded-is-not-down.
//
// Everything above this file kills one dependency. That is the easy half, and it
// is the half that gets written — a rung is added, a test is added beside it, both
// are correct in isolation. Ladders do not break there. They break where two rungs
// INTERACT: one rung's fallback path skips the code another rung's fallback needed,
// a shared early return serves both, an error from the cheap rung is classified as
// the expensive rung's trigger. Real incidents are compound — a control-plane
// outage and a provider wobble arrive together because they share a cause — so the
// compound case is the one worth pinning and the one nobody pins.

// TestTwoRungsAtOnceStillProduceBothDocumentedBehaviours degrades the cheapest
// rung and the designed-for one simultaneously.
//
// The interaction is real, not contrived: the cache stage and the provider stage
// sit either side of routing, and a cache miss is precisely what hands the request
// to the failover walk. The failure mode this catches is a fail-open path that
// returns early enough to skip the reliability wrapper — the request would then
// die on the first candidate with the primary's error, and the failover the
// gateway exists to perform would be silently disabled whenever the cache was
// also down. Both dependencies going at once is the ordinary shape of a shared
// network partition, so this is not an exotic pairing.
func TestTwoRungsAtOnceStillProduceBothDocumentedBehaviours(t *testing.T) {
	h := serve(t, withCacheStore(brokenCacheStore{}))
	h.primary.DefaultBehavior = mockprovider.BehaviorServerError

	r := h.post(t, cacheableBody)
	resp := mustServe(t, r,
		"a dead cache AND a dead primary is two survivable rungs, not one fatal one")

	// Rung one held: miss-through, not a fabricated hit.
	if cacheOutcome(resp) == "hit" {
		t.Errorf("cache outcome = hit from an unreachable store")
	}
	// Rung eight held: the walk still ran and the secondary answered.
	if servedByProvider(resp) != secondaryProvider {
		t.Fatalf("served_by = %q, want %q — the failover walk did not run. A fail-open "+
			"cache must not short-circuit past the reliability wrapper, or losing the "+
			"cache would silently disable failover for every request",
			servedByProvider(resp), secondaryProvider)
	}
	if got := content(t, resp); got != h.secondary.Text {
		t.Errorf("content = %q, want %q", got, h.secondary.Text)
	}
	if resp.Gateway.Failover == nil || !resp.Gateway.Failover.Occurred {
		t.Error("the failover is not reported")
	}

	// And readiness is unmoved. Two degraded rungs are still two DEGRADED rungs.
	if status, _ := h.ready(t); status != http.StatusOK {
		t.Errorf("readiness = %d with two fail-open rungs engaged; degradations do not "+
			"accumulate into an outage (ADR-0017 §4)", status)
	}
}

// TestAControlPlaneOutageAndAProviderOutageTogether crosses the PLANES.
//
// The pairing is deliberate: 03 splits the system into a control plane and a data
// plane, and this is one rung from each — config last-known-good (04 §9.2) and
// provider failover (04 §9.6). They have no code in common, which is exactly why
// their interaction is unexamined, and they fail together in the most ordinary
// incident there is: a bad deploy or a regional network event takes out the
// control plane while upstream capacity wobbles.
//
// The specific trap is that failover reads its candidate plan from the config
// snapshot. An implementation that treated a stale snapshot as unusable, or that
// re-read policy on the failover path rather than from the snapshot the request
// started on, would fail over into nothing precisely when both are degraded — and
// would look perfectly correct in every single-fault test.
func TestAControlPlaneOutageAndAProviderOutageTogether(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")

	up := newUpstreams(t)
	writeConfigFile(t, path, 11, up.primaryURL, up.secondaryURL)

	health := degrade.NewHealth(degrade.NewLadder(), nil)
	src := &flakeySource{inner: watch.NewFileSource(path)}
	reloader, err := watch.New(src, watch.Options{Health: health})
	if err != nil {
		t.Fatalf("build reloader: %v", err)
	}
	snap, err := reloader.Prime(context.Background())
	if err != nil {
		t.Fatalf("prime: %v", err)
	}

	h := serve(t, withUpstreams(up), withHealth(health), withSnapshot(snap), withoutCache())

	// Both planes degrade at once.
	src.kill()
	if out := reloader.Reload(context.Background()); out != watch.OutcomeUnreachable {
		t.Fatalf("reload outcome = %q, want unreachable", out)
	}
	h.primary.DefaultBehavior = mockprovider.BehaviorServerError

	resp := mustServe(t, h.post(t, plainBody),
		"a stale snapshot must still drive failover; the plan a request fails over "+
			"through comes from the snapshot it started on (04 §6.2)")

	if servedByProvider(resp) != secondaryProvider {
		t.Fatalf("served_by = %q, want %q — the candidate plan from the last-known-good "+
			"snapshot was not usable for failover", servedByProvider(resp), secondaryProvider)
	}
	if resp.Gateway.Failover == nil || !resp.Gateway.Failover.Occurred {
		t.Error("the failover is not reported")
	}

	status, body := h.ready(t)
	if status != http.StatusOK {
		t.Errorf("readiness = %d with a control-plane rung and a provider rung both "+
			"degraded; neither is blocked, so the instance must stay in service", status)
	}
	if body.Status != degrade.StatusDegraded {
		t.Errorf("readiness status = %q, want %q", body.Status, degrade.StatusDegraded)
	}
}

// TestAFailOpenRungDoesNotRescueAFailClosedOne is the interaction the SPLIT makes
// possible, and the one that inverts the ladder's whole risk posture if it is
// wrong.
//
// A dead cache (rung one, fail-open) and an unverifiable spend ceiling (rung six,
// fail-closed) at the same time. Both come from the same shared-infrastructure
// outage in practice — the counter store and the cache store are usually the same
// Redis — so this pairing is the most likely compound failure in the whole system,
// not the least.
//
// The trap: fail-open is the cheaper, earlier, more common path, and a pipeline
// that let it establish "this request is being degraded, proceed" would carry that
// verdict past the ceiling. The request would then be admitted UNMETERED during
// exactly the outage the ceiling exists for. 04 §9.7's closing sentence is the
// invariant — fail-open for accelerators and fairness, fail-closed only for money
// and credentials — and a fail-open rung that could rescue a fail-closed one
// erases the distinction.
func TestAFailOpenRungDoesNotRescueAFailClosedOne(t *testing.T) {
	store := newFlakeyLimiterStore()
	h := serve(t,
		withCacheStore(brokenCacheStore{}),
		withLimiter(limiter.Policy{Limits: []limiter.Limit{spendCeiling(1_000_000)}}, store),
	)

	mustServe(t, h.post(t, cacheableBody), "the baseline request must be admitted")
	before := h.calls()

	store.kill()

	r := h.post(t, cacheableBody)
	if r.status == http.StatusOK {
		t.Fatalf("a request was admitted with an unverifiable spend ceiling while the "+
			"cache was ALSO down; the fail-open rung rescued the fail-closed one, which "+
			"inverts 04 §9.7's posture and spends money nobody can meter. Body: %s", r.raw)
	}
	if r.status != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429 (%s)", r.status, errText(r))
	}
	if got := h.calls(); got != before {
		t.Errorf("the rejected request made %d provider calls", got-before)
	}
}

// TestTheLadderShedsInOrder is 04 §9's ordering claim, checked against the running
// gateway rather than against the table that declares it.
//
// The order is the part of the ladder most worth protecting and the part nothing
// else can catch. internal/degrade/ladder_test.go verifies the DECLARED sequence,
// but a table can be perfectly ordered while the gateway sheds in a different
// order entirely — the declaration and the behaviour are two artifacts and only
// one of them serves traffic.
//
// The observable form of "cheapest first" is severity monotonicity: as you move
// DOWN the ladder, what the caller loses may only get worse. Concretely, no rung
// may reject a request while a rung above it — a cheaper capability that was still
// available to give up — has not been shed. The failure this catches is a rung
// promoted past its neighbours: an implementation that rejected for an
// unverifiable budget while the semantic cache was still burning embedding calls
// is paying a larger cost than necessary, which is precisely the mistake the
// sequence prevents.
func TestTheLadderShedsInOrder(t *testing.T) {
	ladder := degrade.NewLadder()

	// Each entry kills ONE dependency in a gateway that is otherwise healthy, and
	// records what the caller got. The rungs are listed in the order 04 §9 declares
	// them, and the test's job is to prove that order is also the severity order.
	cases := []struct {
		dep    degrade.Dependency
		class  degrade.Class
		serve  func(t *testing.T) result
		served bool // did the caller get an answer?
	}{
		{
			dep: degrade.DepCache, class: degrade.ClassNone,
			serve: func(t *testing.T) result {
				return serve(t, withCacheStore(brokenCacheStore{})).post(t, cacheableBody)
			},
		},
		{
			dep: degrade.DepVectorIndex, class: degrade.ClassNone,
			serve: func(t *testing.T) result {
				h := serve(t, withSemantic(semantic.NewFakeEmbedder(64), &failingIndex{}))
				return h.post(t, semanticBody("How do I reset my password?"))
			},
		},
		{
			dep: degrade.DepLimiterStore, class: degrade.ClassRate,
			serve: func(t *testing.T) result {
				store := newFlakeyLimiterStore()
				h := serve(t, withLimiter(limiter.Policy{
					Limits: []limiter.Limit{rateLimit(1_000)},
				}, store))
				store.kill()
				return h.post(t, plainBody)
			},
		},
		{
			dep: degrade.DepLimiterStore, class: degrade.ClassBudget,
			serve: func(t *testing.T) result {
				store := newFlakeyLimiterStore()
				h := serve(t, withLimiter(limiter.Policy{
					Limits: []limiter.Limit{spendCeiling(1_000_000)},
				}, store))
				store.kill()
				return h.post(t, plainBody)
			},
		},
		{
			dep: degrade.DepProvider, class: degrade.ClassNone,
			serve: func(t *testing.T) result {
				h := serve(t, withoutCache())
				h.primary.DefaultBehavior = mockprovider.BehaviorServerError
				h.secondary.DefaultBehavior = mockprovider.BehaviorServerError
				return h.post(t, plainBody)
			},
		},
	}

	for i := range cases {
		c := &cases[i]
		t.Run(string(c.dep)+"/"+string(c.class), func(t *testing.T) {
			r := c.serve(t)
			c.served = r.status == http.StatusOK
			t.Logf("rung %d (%s): HTTP %d", ladder.Order(c.dep, c.class), c.dep, r.status)
		})
	}

	// The ordering property. A rung whose failure the caller SURVIVES must not sit
	// below one whose failure the caller does not: that arrangement would mean the
	// gateway gave up an expensive capability while a cheap one was still there to
	// give up instead.
	for i := range cases {
		for j := range cases {
			lower, higher := &cases[i], &cases[j]
			if !ladder.Precedes(lower.dep, lower.class, higher.dep, higher.class) {
				continue
			}
			if !lower.served && higher.served {
				t.Errorf("rung %d (%s/%s) rejected the request while the LATER rung %d "+
					"(%s/%s) still served it; 04 §9 orders the ladder cheapest-first, so a "+
					"rung that costs availability must never precede one that does not",
					ladder.Order(lower.dep, lower.class), lower.dep, lower.class,
					ladder.Order(higher.dep, higher.class), higher.dep, higher.class)
			}
		}
	}

	// And the boundary is where 04 §9.7 puts it: the accelerators and the
	// fairness limit keep serving, money and credentials do not. Without this the
	// monotonicity check above would be satisfied by a gateway that rejected on
	// EVERY rung, which is monotone and completely wrong.
	for i := range cases {
		c := &cases[i]
		wantServed := ladder.Posture(c.dep, c.class) != degrade.PostureFailClosed &&
			ladder.Posture(c.dep, c.class) != degrade.PostureFailover
		if c.dep == degrade.DepProvider {
			// The designed-for rung sits outside the open/closed split: with EVERY
			// candidate dead there is nothing left to absorb the failure, so the
			// caller correctly gets an error.
			wantServed = false
		}
		if c.served != wantServed {
			t.Errorf("rung %d (%s/%s) posture=%s: served=%v, want %v",
				ladder.Order(c.dep, c.class), c.dep, c.class,
				ladder.Posture(c.dep, c.class), c.served, wantServed)
		}
	}
}

// TestDegradedIsNotDown locks in the wiring mistake that would invert the entire
// ladder.
//
// ADR-0017 §4 names it exactly: a readiness handler that returns 503 whenever the
// status is not "ok" turns every fail-open rung — whose entire purpose is to keep
// serving — into an instance pulled out of the load balancer. The ladder would
// then AMPLIFY the faults it exists to absorb, and it would do so fleet-wide and
// simultaneously, because every instance sees the same shared dependency fail at
// the same moment. A cache outage would become a total outage.
//
// The code already gets this right. This test exists so that it keeps getting it
// right, and it checks the property at its extreme: every rung the ladder has,
// degraded at once, must still be READY — and then one BLOCKED rung, alone, must
// not be.
func TestDegradedIsNotDown(t *testing.T) {
	health := degrade.NewHealth(degrade.NewLadder(), nil)
	rec := degrade.NewRecorder(degrade.NewLadder(), health)

	// Marking the rungs directly is the honest way to reach this state today, and
	// the reason is itself a finding: internal/config/watch is the only package in
	// the repository that wires a degrade.Recorder, so no combination of real
	// faults can currently light up more than the config rung (see the Skip in
	// TestCacheOutageIsRecordedAsADegradation). The property under test belongs to
	// degrade.Health and ingress.handleReady, and marking every rung through the
	// public Recorder exercises exactly that pair.
	for _, r := range degrade.NewLadder().Rungs() {
		if _, ok := rec.Take(r.Dep, r.Class, "chaos: dependency unreachable"); !ok {
			t.Fatalf("rung %s/%s is not on the ladder it came from", r.Dep, r.Class)
		}
	}

	h := serve(t, withHealth(health))

	status, body := h.ready(t)
	if status != http.StatusOK {
		t.Fatalf("readiness = %d with EVERY rung degraded and none blocked; a degraded "+
			"gateway must stay in the load balancer, or the ladder amplifies the fault "+
			"it exists to absorb (ADR-0017 §4)", status)
	}
	if body.Status != degrade.StatusDegraded {
		t.Errorf("readiness status = %q, want %q — 200 must not mean the surface pretends "+
			"nothing is wrong", body.Status, degrade.StatusDegraded)
	}
	if len(body.Degradations) != len(degrade.NewLadder().Rungs()) {
		t.Errorf("readiness names %d degraded rungs, want all %d — an on-call reader has "+
			"to be able to rule each dependency in or out",
			len(body.Degradations), len(degrade.NewLadder().Rungs()))
	}

	// Traffic keeps flowing. Readiness saying 200 while requests fail would be the
	// same lie told the other way round.
	mustServe(t, h.post(t, plainBody),
		"a fully degraded gateway must still answer; that is what 'degraded' means")

	// Now one blocked rung, which is the single condition 04 §9 puts in
	// StateBlocked: a cold instance with no policy to serve under (§6.3).
	rec.Blocked(degrade.DepConfigStore, degrade.ClassNone, "cold_start no_snapshot")

	status, body = h.ready(t)
	if status != http.StatusServiceUnavailable {
		t.Errorf("readiness = %d with a BLOCKED rung, want 503 — the asymmetry is the "+
			"whole contract: degraded serves, blocked does not", status)
	}
	if body.Status != degrade.StatusUnavailable {
		t.Errorf("readiness status = %q, want %q", body.Status, degrade.StatusUnavailable)
	}

	// Liveness must NOT follow readiness down. A liveness probe that failed here
	// would get the process KILLED for a condition it is designed to wait out —
	// and the restart would land it in the same state, forever.
	resp, err := h.server.Client().Get(h.server.URL + "/health")
	if err != nil {
		t.Fatalf("liveness probe: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("liveness = %d with a blocked rung, want 200: a process waiting for "+
			"config is alive, and killing it does not make config arrive sooner", resp.StatusCode)
	}
}

// TestARecoveredDependencyClearsItsRung guards the half of a degradation contract
// that nothing in production complains about.
//
// A rung that engages correctly and never releases is invisible: traffic flows,
// nobody is paged, and the only symptom is a health surface that has said
// "degraded" since some incident months ago and that everyone has learned to
// ignore. By the time it matters — the next real outage — the signal is worthless.
// One success clears a rung by design, and that choice has to be pinned or the
// natural "require a streak of successes before trusting it again" instinct
// silently extends every dependency's outage with one of the gateway's own making.
func TestARecoveredDependencyClearsItsRung(t *testing.T) {
	health := degrade.NewHealth(degrade.NewLadder(), nil)
	rec := degrade.NewRecorder(degrade.NewLadder(), health)
	h := serve(t, withHealth(health))

	for _, r := range degrade.NewLadder().Rungs() {
		rec.Take(r.Dep, r.Class, "chaos: dependency unreachable")
	}
	if _, body := h.ready(t); body.Status != degrade.StatusDegraded {
		t.Fatalf("status = %q before recovery, want degraded", body.Status)
	}

	for _, r := range degrade.NewLadder().Rungs() {
		rec.Recovered(r.Dep, r.Class)
	}

	status, body := h.ready(t)
	if status != http.StatusOK || body.Status != degrade.StatusOK {
		t.Fatalf("readiness = %d/%q after every dependency recovered, want 200/ok — a "+
			"rung that latches is an outage on a slower clock", status, body.Status)
	}
	if len(body.Degradations) != 0 {
		t.Errorf("readiness still names %d degraded rungs after recovery: %+v",
			len(body.Degradations), body.Degradations)
	}
	for name, check := range body.Checks {
		if name == "policy_version" {
			continue
		}
		if check != degrade.StatusOK {
			t.Errorf("checks[%s] = %q after recovery, want ok", name, check)
		}
	}
}
