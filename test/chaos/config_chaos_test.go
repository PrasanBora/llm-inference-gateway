package chaos_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/config/watch"
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
)

// Rung two: the config / policy store (04 §9.2, §6.3, ADR-0014).
//
// This rung is the one whose failure mode is a TOTAL outage if it is wrong, and
// the reason is structural rather than accidental: policy is read by the limiter,
// both cache tiers, and the router on EVERY request. Any implementation that
// treated "I could not refresh policy" as "I cannot serve" would take the entire
// fleet down for a control-plane blip — which is exactly the coupling ADR-0014
// exists to forbid and 04 §6's non-negotiable requirement: "a config-store outage
// must not stop or corrupt live traffic."
//
// The tests below drive the real watch.Reloader against a real file, because the
// property is a property of the SNAPSHOT the running server reads. Asserting it on
// a reloader in isolation would leave the interesting half — does the gateway keep
// answering off the pointer the reloader stopped updating? — untested.

// flakeySource wraps a real config source and can be made unreachable at runtime.
//
// It wraps ErrUnavailable specifically. watch draws its most load-bearing
// distinction between "could not READ the source" and "read it but it is invalid",
// because the two take opposite rungs: the first is §9.2 (serve last-known-good,
// self-heals) and the second is §6.1 (keep the prior snapshot, wake a human). A
// fault that returned a plain error would exercise the wrong one.
type flakeySource struct {
	inner watch.Source
	down  atomic.Bool
}

func (s *flakeySource) kill()   { s.down.Store(true) }
func (s *flakeySource) revive() { s.down.Store(false) }

func (s *flakeySource) Fetch(ctx context.Context) (config.Config, error) {
	if s.down.Load() {
		return config.Config{}, fmt.Errorf("%w: chaos: control plane unreachable", watch.ErrUnavailable)
	}
	return s.inner.Fetch(ctx)
}

func (s *flakeySource) Describe() string { return "chaos:" + s.inner.Describe() }

// writeConfigFile renders the harness's own policy to disk at a given version, so
// the reloader is reading the same shape of config the server was built from and a
// version bump is the only difference between two snapshots.
func writeConfigFile(t *testing.T, path string, version int64, primaryURL, secondaryURL string) {
	t.Helper()

	cfg := baseConfig(primaryURL, secondaryURL)
	cfg.Version = version
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config for version %d is invalid: %v", version, err)
	}

	// Marshalling the struct rather than templating YAML keeps this honest: if a
	// required field is added to config.Config this file gets it automatically,
	// instead of drifting into valid YAML that no longer describes a gateway.
	raw, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

// TestAnUnreachableConfigStoreServesLastKnownGoodAndStaysReady is 04 §9.2 end to
// end.
//
// Three things have to hold at once and the test asserts all three, because any
// one of them alone is satisfiable by a broken implementation:
//
//  1. Traffic keeps flowing on the snapshot the instance already had. Bounded
//     staleness is safe; an outage is not.
//  2. Readiness stays 200. The instance is DEGRADED, not down — pulling it from
//     the load balancer would convert "policy changes stop propagating" into "the
//     fleet stops serving", which is the ladder amplifying the fault it absorbs.
//  3. The staleness is SURFACED. 04 §9.7 gives this rung a staleness metric
//     precisely because serving stale policy silently is how an instance ends up
//     routing to a provider that was withdrawn an hour ago.
func TestAnUnreachableConfigStoreServesLastKnownGoodAndStaysReady(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")

	// The providers, then the policy file naming them, then the reloader, then the
	// server built on the snapshot the reloader owns. That order mirrors
	// cmd/gateway, where Prime runs before ingress and the snapshot it returns is
	// what every request reads for the process's life.
	up := newUpstreams(t)
	writeConfigFile(t, path, 7, up.primaryURL, up.secondaryURL)

	health := degrade.NewHealth(degrade.NewLadder(), nil)
	src := &flakeySource{inner: watch.NewFileSource(path)}
	reloader, err := watch.New(src, watch.Options{
		Health:   health,
		Settings: watch.Settings{LKGPath: filepath.Join(dir, "lkg.yaml")},
	})
	if err != nil {
		t.Fatalf("build reloader: %v", err)
	}
	snap, err := reloader.Prime(context.Background())
	if err != nil {
		t.Fatalf("prime: %v", err)
	}

	h := serve(t, withUpstreams(up), withHealth(health), withSnapshot(snap))

	// Healthy baseline. Without it the assertions below could pass on a gateway
	// that was broken before the fault was injected.
	if status, body := h.ready(t); status != http.StatusOK || body.Status != degrade.StatusOK {
		t.Fatalf("baseline readiness = %d/%q, want 200/ok", status, body.Status)
	}
	mustServe(t, h.post(t, plainBody), "the baseline request must succeed")

	// --- the control plane goes away, and a new policy version lands behind it
	src.kill()
	writeConfigFile(t, path, 8, up.primaryURL, up.secondaryURL)

	if out := reloader.Reload(context.Background()); out != watch.OutcomeUnreachable {
		t.Fatalf("reload outcome = %q, want %q", out, watch.OutcomeUnreachable)
	}

	// (1) Traffic keeps flowing.
	before := h.calls()
	resp := mustServe(t, h.post(t, plainBody),
		"an unreachable config store must not stop live traffic (04 §6, ADR-0014)")
	if servedByProvider(resp) != primaryProvider {
		t.Errorf("served_by = %q, want %q — the last-known-good ROUTING policy must "+
			"still be in force, not some default", servedByProvider(resp), primaryProvider)
	}
	if h.calls() != before+1 {
		t.Errorf("the request did not reach a provider while config was stale")
	}

	// (2) Degraded is not down.
	status, body := h.ready(t)
	if status != http.StatusOK {
		t.Errorf("readiness = %d with the config store unreachable; only a BLOCKED rung "+
			"may fail readiness, and last-known-good is not blocked (04 §9.2, ADR-0017 §4)", status)
	}
	if body.Status != degrade.StatusDegraded {
		t.Errorf("readiness status = %q, want %q — the instance is serving under a "+
			"degraded rung and must say so", body.Status, degrade.StatusDegraded)
	}

	// (3) The staleness is surfaced, and it names THIS rung rather than a generic
	// "something is wrong".
	if got := body.Checks[string(degrade.DepConfigStore)]; got == degrade.StatusOK || got == "" {
		t.Errorf("checks[%s] = %q while the source is unreachable; the staleness has to "+
			"be visible or nobody learns policy stopped propagating (04 §9.7)",
			degrade.DepConfigStore, got)
	}
	if !hasHealthDegradation(body, degrade.KindConfigLastKnownGood) {
		t.Errorf("health degradations = %+v, want one of kind %q",
			body.Degradations, degrade.KindConfigLastKnownGood)
	}

	// The point of last-known-good is CONTINUITY, so the version must not have
	// moved: policy changes stopping is the documented cost of this rung, and a
	// version that advanced while the source was dark would mean the gateway
	// invented one.
	if got := body.Checks["policy_version"]; got != "7" {
		t.Errorf("policy_version = %q, want 7 — the snapshot must be the last-known-good "+
			"one, not the version sitting unread in the store", got)
	}
	if stats := reloader.Stats(); !stats.Stale || stats.Version != 7 {
		t.Errorf("stats = {stale:%v version:%d}, want {true 7}", stats.Stale, stats.Version)
	}

	// --- the control plane returns
	//
	// This half is the one that quietly rots. Nothing in production fails when an
	// instance stays degraded forever after its dependency recovers, so the
	// recovery path is the one that is never exercised — and a rung that latches
	// is an outage on a slower clock.
	src.revive()
	if out := reloader.Reload(context.Background()); out != watch.OutcomeApplied {
		t.Fatalf("reload outcome after recovery = %q, want %q", out, watch.OutcomeApplied)
	}

	status, body = h.ready(t)
	if status != http.StatusOK || body.Status != degrade.StatusOK {
		t.Errorf("readiness after recovery = %d/%q, want 200/ok — the rung must CLEAR "+
			"when its dependency returns", status, body.Status)
	}
	if got := body.Checks["policy_version"]; got != "8" {
		t.Errorf("policy_version after recovery = %q, want 8 — the version withheld "+
			"during the outage must now be in force", got)
	}
	mustServe(t, h.post(t, plainBody), "requests must keep succeeding after recovery")
}

// TestAColdInstanceWithNoSnapshotIsTheOneRungThatBlocksReadiness is the other half
// of 04 §6.3's asymmetry, and it is the single place in the whole ladder where the
// correct answer is "refuse to serve".
//
// A RUNNING instance serves stale policy happily because it already proved it had
// valid policy and staleness is safer than an outage. A COLD instance has no such
// proof, and a default policy nobody authored could over-spend or breach a
// residency constraint — so it must stay out of the load balancer until it can
// fetch one. StateBlocked exists for exactly this condition and for nothing else.
//
// The contrast with the persisted last-known-good file is the interesting part: a
// snapshot written by a previous instance of this same deployment IS the missing
// proof, so the same cold start survives when the file is there and refuses when
// it is not. Getting that backwards in either direction is severe — a fleet that
// cannot restart during a control-plane outage, or one that boots serving
// defaults.
func TestAColdInstanceWithNoSnapshotIsTheOneRungThatBlocksReadiness(t *testing.T) {
	t.Run("no persisted snapshot: blocked, and readiness fails", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "gateway.yaml")
		up := newUpstreams(t)
		writeConfigFile(t, path, 3, up.primaryURL, up.secondaryURL)

		src := &flakeySource{inner: watch.NewFileSource(path)}
		src.kill()

		health := degrade.NewHealth(degrade.NewLadder(), nil)
		reloader, err := watch.New(src, watch.Options{Health: health})
		if err != nil {
			t.Fatalf("build reloader: %v", err)
		}

		if _, err := reloader.Prime(context.Background()); err == nil {
			t.Fatal("a cold start with an unreachable source and no last-known-good " +
				"produced a snapshot; the instance would serve under a policy nobody authored")
		}

		rep := health.Report()
		if rep.Ready {
			t.Error("the ladder reports ready after a cold start with no snapshot")
		}
		if rep.Status != degrade.StatusUnavailable {
			t.Errorf("ladder status = %q, want %q", rep.Status, degrade.StatusUnavailable)
		}

		// And the blocked rung must reach the HTTP surface as a 503. The server is
		// stood up on its own valid snapshot deliberately: the point under test is
		// that a BLOCKED rung on the shared health object fails readiness even when
		// every other prerequisite is satisfied, which is what distinguishes
		// "blocked" from "degraded" at the probe.
		h := serve(t, withUpstreams(up), withHealth(health))
		status, body := h.ready(t)
		if status != http.StatusServiceUnavailable {
			t.Errorf("readiness = %d with a BLOCKED rung, want 503 — a blocked rung is "+
				"the only condition in 04 §9 that may take an instance out of service", status)
		}
		if body.Status != degrade.StatusUnavailable {
			t.Errorf("readiness status = %q, want %q", body.Status, degrade.StatusUnavailable)
		}
	})

	t.Run("persisted snapshot: degraded, and readiness holds", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "gateway.yaml")
		lkg := filepath.Join(dir, "lkg.yaml")
		up := newUpstreams(t)
		writeConfigFile(t, path, 3, up.primaryURL, up.secondaryURL)

		// A previous instance's successful boot, which is what writes the file.
		src := &flakeySource{inner: watch.NewFileSource(path)}
		health := degrade.NewHealth(degrade.NewLadder(), nil)
		first, err := watch.New(src, watch.Options{Health: health, Settings: watch.Settings{LKGPath: lkg}})
		if err != nil {
			t.Fatalf("build first reloader: %v", err)
		}
		if _, err := first.Prime(context.Background()); err != nil {
			t.Fatalf("prime the first instance: %v", err)
		}

		// Now this instance restarts into a control-plane outage.
		coldHealth := degrade.NewHealth(degrade.NewLadder(), nil)
		coldSrc := &flakeySource{inner: watch.NewFileSource(path)}
		coldSrc.kill()
		cold, err := watch.New(coldSrc, watch.Options{Health: coldHealth, Settings: watch.Settings{LKGPath: lkg}})
		if err != nil {
			t.Fatalf("build cold reloader: %v", err)
		}
		snap, err := cold.Prime(context.Background())
		if err != nil {
			t.Fatalf("a cold start with a persisted last-known-good must succeed: %v", err)
		}

		h := serve(t, withUpstreams(up), withHealth(coldHealth), withSnapshot(snap))
		status, body := h.ready(t)
		if status != http.StatusOK {
			t.Errorf("readiness = %d after a cold start from last-known-good; the "+
				"instance HAS valid policy and must serve", status)
		}
		if body.Status != degrade.StatusDegraded {
			t.Errorf("readiness status = %q, want %q — it is serving unconfirmed policy "+
				"and an operator must be able to see that", body.Status, degrade.StatusDegraded)
		}
		if got := body.Checks["policy_version"]; got != strconv.Itoa(3) {
			t.Errorf("policy_version = %q, want 3 (the persisted snapshot)", got)
		}
		mustServe(t, h.post(t, plainBody),
			"an instance booted from last-known-good must serve real traffic")
	})
}

// hasHealthDegradation reports whether the readiness body names a rung by kind.
//
// It is the process-wide counterpart of hasDegradation: ctx.degradations answers
// "what happened to THIS request" and the readiness body answers "what is wrong
// right now". A ladder that could only answer one of those is untrustworthy —
// a degraded request with a green health surface, or a red surface with no request
// that can show what it cost.
func hasHealthDegradation(body canonical.HealthResponse, kind string) bool {
	for _, d := range body.Degradations {
		if d.Kind == kind {
			return true
		}
	}
	return false
}
