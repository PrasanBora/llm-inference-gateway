package watch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
)

// Every test here is hermetic: a t.TempDir, a stub source, an injected clock. The
// package is a poll loop over a filesystem, so a test that used the wall clock or
// a shared path would be the flakiest thing in the suite.

const configTemplate = `version: %d
providers:
  p1:
    type: anthropic
    base_url: http://127.0.0.1:1
models:
  chat-default:
    description: %q
    candidates:
      - provider: p1
        model: model-a
`

func validYAML(version int64, note string) []byte {
	return []byte(fmt.Sprintf(configTemplate, version, note))
}

// invalidYAML parses but fails config.Validate: the candidate names a provider
// that is not configured. This is the realistic operator typo — a syntactically
// perfect file that would produce no_viable_route at request time.
const invalidYAML = `version: 99
providers:
  p1:
    type: anthropic
    base_url: http://127.0.0.1:1
models:
  chat-default:
    candidates:
      - provider: typo-provider
        model: model-a
`

func writeFile(t *testing.T, path string, body []byte) {
	t.Helper()
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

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

// stubSource stands in for a control-plane source so the reloader's own gates can
// be tested independently of any file-format concern — including the case a
// FileSource cannot produce, a source that hands over a Config that does not
// validate.
type stubSource struct {
	mu   sync.Mutex
	cfg  config.Config
	err  error
	call int
}

func (s *stubSource) Fetch(_ context.Context) (config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.call++
	if s.err != nil {
		return config.Config{}, s.err
	}
	return s.cfg, nil
}

func (s *stubSource) Describe() string { return "stub" }

func (s *stubSource) set(cfg config.Config, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cfg, s.err = cfg, err
}

func (s *stubSource) calls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.call
}

func goodConfig(version int64) config.Config {
	cfg := config.Defaults()
	cfg.Version = version
	cfg.Providers["p1"] = config.Provider{Type: "anthropic", BaseURL: "http://127.0.0.1:1"}
	cfg.Models["chat-default"] = config.Model{
		Candidates: []config.Candidate{{Provider: "p1", Model: "model-a"}},
	}
	return cfg
}

// badConfig validates false. Only a stub source can produce it, which is the
// point: it exercises the reloader's own validate-before-swap gate rather than
// the source's.
func badConfig(version int64) config.Config {
	cfg := goodConfig(version)
	cfg.Models["chat-default"] = config.Model{
		Candidates: []config.Candidate{{Provider: "not-configured", Model: "model-a"}},
	}
	return cfg
}

type capturedLog struct {
	mu      sync.Mutex
	entries []string
}

func (l *capturedLog) record(level, msg string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.entries = append(l.entries, fmt.Sprintf("%s %s %v", level, msg, args))
}

func (l *capturedLog) Info(msg string, args ...any)  { l.record("INFO", msg, args...) }
func (l *capturedLog) Warn(msg string, args ...any)  { l.record("WARN", msg, args...) }
func (l *capturedLog) Error(msg string, args ...any) { l.record("ERROR", msg, args...) }

func (l *capturedLog) countAt(level string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, e := range l.entries {
		if strings.HasPrefix(e, level) {
			n++
		}
	}
	return n
}

func newTestReloader(t *testing.T, src Source, lkgPath string, clock *testClock) (*Reloader, *degrade.Health, *capturedLog) {
	t.Helper()
	health := degrade.NewHealth(degrade.NewLadder(), clock.Now)
	log := &capturedLog{}
	r, err := New(src, Options{
		Settings: Settings{Interval: 10 * time.Millisecond, FetchTimeout: 5 * time.Millisecond, LKGPath: lkgPath},
		Health:   health,
		Log:      log,
		Now:      clock.Now,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r, health, log
}

// ExampleReloader is the wiring, compile-checked. The order matters: Prime
// establishes a snapshot or refuses, everything that reads config is built from
// that snapshot, and only then does the refresh loop start — a Run that overlapped
// construction could swap a version out from under a half-built server.
func ExampleReloader() {
	ctx := context.Background()
	health := degrade.NewHealth(degrade.NewLadder(), nil)

	reloader, err := New(NewFileSource("config/gateway.yaml"), Options{
		Settings: Settings{Interval: 15 * time.Second, LKGPath: "/var/lib/gateway/lkg.yaml"},
		Health:   health,
	})
	if err != nil {
		return
	}

	// Fail-closed cold start: no snapshot means no serving (04 §6.3).
	snap, err := reloader.Prime(ctx)
	if err != nil {
		return
	}

	// Build everything that reads policy from `snap`, then refresh out of band.
	cfg := snap.Load()
	_ = cfg.Server.Addr
	go reloader.Run(ctx)

	// /health/ready renders the ladder.
	rep := health.Report()
	_, _, _ = rep.Status, rep.Ready, rep.Checks()
}

// --- Cold start (04 §6.3, ADR-0014) ---------------------------------------

func TestPrimeFromSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	writeFile(t, path, validYAML(3, "first"))

	clock := newClock()
	r, health, _ := newTestReloader(t, NewFileSource(path), filepath.Join(dir, "lkg", "config.yaml"), clock)

	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}
	if got := snap.Load().Version; got != 3 {
		t.Errorf("primed version=%d, want 3", got)
	}
	if s := r.Stats(); s.FromLKG || s.Stale {
		t.Errorf("primed from source but FromLKG=%v Stale=%v", s.FromLKG, s.Stale)
	}
	if rep := health.Report(); !rep.Ready || rep.Status != "ok" {
		t.Errorf("health after a clean prime: ready=%v status=%q", rep.Ready, rep.Status)
	}
}

// TestColdStartFailsClosedWithNoGoodConfigEver is ADR-0014's whole point: an
// instance that has never had a valid snapshot must not serve. The assertion that
// matters is the second one — no snapshot comes back, so there is no way for a
// caller to accidentally start on Defaults().
func TestColdStartFailsClosedWithNoGoodConfigEver(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	r, health, log := newTestReloader(t,
		NewFileSource(filepath.Join(dir, "absent.yaml")),
		filepath.Join(dir, "lkg", "config.yaml"), clock)

	snap, err := r.Prime(context.Background())
	if err == nil {
		t.Fatal("Prime succeeded with no source and no last-known-good")
	}
	if snap != nil {
		t.Fatal("Prime returned a snapshot on a failed cold start; serving under a policy nobody authored is worse than not serving")
	}
	if !errors.Is(err, ErrNoLastKnownGood) {
		t.Errorf("error %v does not identify as ErrNoLastKnownGood, so a caller cannot act on it deliberately", err)
	}
	if rep := health.Report(); rep.Ready || rep.Status != "unavailable" {
		t.Errorf("cold start failure must fail readiness: ready=%v status=%q", rep.Ready, rep.Status)
	}
	if log.countAt("ERROR") == 0 {
		t.Error("a refusal to start must be logged loudly; a silent one is indistinguishable from a crash")
	}
}

// TestColdStartUsesPersistedLastKnownGood is the restart-during-a-config-outage
// case. It is the reason last-known-good is written to disk at all: an
// in-memory-only LKG is gone exactly when it was needed.
func TestColdStartUsesPersistedLastKnownGood(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	lkgPath := filepath.Join(dir, "lkg", "config.yaml")
	writeFile(t, path, validYAML(5, "before the outage"))

	// First process: comes up cleanly and persists.
	clock := newClock()
	first, _, _ := newTestReloader(t, NewFileSource(path), lkgPath, clock)
	if _, err := first.Prime(context.Background()); err != nil {
		t.Fatalf("first Prime: %v", err)
	}
	if _, err := os.Stat(lkgPath); err != nil {
		t.Fatalf("last-known-good was not persisted: %v", err)
	}

	// Second process: the source has vanished (config store down, ConfigMap not
	// yet mounted) but the file from the first process is still there.
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove source: %v", err)
	}
	second, health, log := newTestReloader(t, NewFileSource(path), lkgPath, clock)
	snap, err := second.Prime(context.Background())
	if err != nil {
		t.Fatalf("second Prime should have used the persisted last-known-good: %v", err)
	}
	if got := snap.Load().Version; got != 5 {
		t.Errorf("recovered version=%d, want 5", got)
	}

	s := second.Stats()
	if !s.FromLKG || !s.Stale {
		t.Errorf("FromLKG=%v Stale=%v, want both true: nobody has confirmed this policy against the control plane", s.FromLKG, s.Stale)
	}
	// Serving, but visibly so. 04 §9.2's rung, not a silent success.
	rep := health.Report()
	if !rep.Ready {
		t.Error("an instance serving persisted last-known-good is READY; refusing traffic would be the outage the fallback exists to avoid")
	}
	if rep.Status != "degraded" {
		t.Errorf("status=%q, want degraded", rep.Status)
	}
	if log.countAt("WARN") == 0 {
		t.Error("a cold start on last-known-good must be surfaced")
	}
}

// TestColdStartRejectsACorruptLastKnownGood: the persisted file is re-validated
// on read, so a truncated or hand-edited one fails closed rather than being
// trusted because this binary wrote it.
func TestColdStartRejectsACorruptLastKnownGood(t *testing.T) {
	dir := t.TempDir()
	lkgPath := filepath.Join(dir, "lkg", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(lkgPath), 0o750); err != nil {
		t.Fatal(err)
	}
	writeFile(t, lkgPath, []byte("version: 4\nmodels: {\n"))

	clock := newClock()
	r, health, _ := newTestReloader(t, NewFileSource(filepath.Join(dir, "absent.yaml")), lkgPath, clock)

	if _, err := r.Prime(context.Background()); err == nil {
		t.Fatal("Prime accepted a corrupt last-known-good file")
	}
	if rep := health.Report(); rep.Ready {
		t.Error("a corrupt last-known-good must leave the instance unready")
	}
}

// TestColdStartOnAnInvalidSourceIsLoudlyDifferent: readable-but-invalid and
// unreachable both fall back, but they need different responses — no amount of
// waiting fixes a control plane serving a policy this build rejects.
func TestColdStartOnAnInvalidSourceIsLoudlyDifferent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	lkgPath := filepath.Join(dir, "lkg", "config.yaml")

	writeFile(t, path, validYAML(2, "good"))
	clock := newClock()
	first, _, _ := newTestReloader(t, NewFileSource(path), lkgPath, clock)
	if _, err := first.Prime(context.Background()); err != nil {
		t.Fatalf("first Prime: %v", err)
	}

	writeFile(t, path, []byte(invalidYAML))
	second, _, log := newTestReloader(t, NewFileSource(path), lkgPath, clock)
	snap, err := second.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime should have fallen back to last-known-good: %v", err)
	}
	if got := snap.Load().Version; got != 2 {
		t.Errorf("version=%d, want the last-known-good 2 rather than the invalid 99", got)
	}
	if log.countAt("ERROR") == 0 {
		t.Error("an invalid source at cold start is an operator problem and must log at ERROR, not WARN")
	}
	if s := second.Stats(); s.Invalid != 1 || s.Unreachable != 0 {
		t.Errorf("Invalid=%d Unreachable=%d, want 1/0: an unparseable policy is not a staleness event", s.Invalid, s.Unreachable)
	}
}

func TestPrimeRejectsAnUnchangedResponseOnColdStart(t *testing.T) {
	dir := t.TempDir()
	clock := newClock()
	src := &stubSource{err: ErrUnchanged}
	r, _, _ := newTestReloader(t, src, filepath.Join(dir, "lkg.yaml"), clock)

	if _, err := r.Prime(context.Background()); err == nil {
		t.Fatal("Prime trusted an 'unchanged' answer from a source it had never fetched from")
	}
}

// --- Reload gates ---------------------------------------------------------

func TestReloadAppliesANewerVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	lkgPath := filepath.Join(dir, "lkg.yaml")
	writeFile(t, path, validYAML(1, "v1"))

	clock := newClock()
	r, _, _ := newTestReloader(t, NewFileSource(path), lkgPath, clock)
	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	writeFile(t, path, validYAML(2, "v2"))
	if out := r.Reload(context.Background()); out != OutcomeApplied {
		t.Fatalf("Reload = %q, want %q", out, OutcomeApplied)
	}
	if got := snap.Load().Version; got != 2 {
		t.Errorf("snapshot version=%d, want 2", got)
	}
	if got := snap.Load().Models["chat-default"].Description; got != "v2" {
		t.Errorf("description=%q, want v2: the whole snapshot swapped, not just the version", got)
	}

	// The persisted last-known-good tracks the active snapshot, so a restart now
	// recovers v2 rather than v1.
	raw, err := os.ReadFile(lkgPath)
	if err != nil {
		t.Fatalf("read lkg: %v", err)
	}
	persisted, err := parse(raw)
	if err != nil {
		t.Fatalf("parse lkg: %v", err)
	}
	if persisted.Version != 2 {
		t.Errorf("persisted last-known-good version=%d, want 2", persisted.Version)
	}
}

func TestReloadIsANoOpWhenNothingChanged(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	writeFile(t, path, validYAML(1, "v1"))

	clock := newClock()
	r, _, _ := newTestReloader(t, NewFileSource(path), "", clock)
	if _, err := r.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	for range 5 {
		if out := r.Reload(context.Background()); out != OutcomeUnchanged {
			t.Fatalf("Reload = %q, want %q", out, OutcomeUnchanged)
		}
	}
	if s := r.Stats(); s.Unchanged != 5 || s.Applied != 1 {
		t.Errorf("Unchanged=%d Applied=%d, want 5/1", s.Unchanged, s.Applied)
	}
}

// TestInvalidConfigIsRejectedAndThePreviousSnapshotRetained is the guarantee
// ADR-0014 exists for: an operator typo must not become an outage.
func TestInvalidConfigIsRejectedAndThePreviousSnapshotRetained(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	writeFile(t, path, validYAML(1, "good"))

	clock := newClock()
	r, health, log := newTestReloader(t, NewFileSource(path), "", clock)
	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	writeFile(t, path, []byte(invalidYAML))
	if out := r.Reload(context.Background()); out != OutcomeInvalid {
		t.Fatalf("Reload = %q, want %q", out, OutcomeInvalid)
	}

	got := snap.Load()
	if got.Version != 1 || got.Models["chat-default"].Description != "good" {
		t.Errorf("snapshot changed under an invalid config: version=%d description=%q",
			got.Version, got.Models["chat-default"].Description)
	}
	if log.countAt("ERROR") == 0 {
		t.Error("04 §6.1 requires an instance that rejects an update to log loudly")
	}
	// The source is UP, so this is not a staleness event and the config rung must
	// not be taken — otherwise an operator is sent to look at the control plane's
	// availability when the problem is the policy they just wrote.
	if rep := health.Report(); rep.Status != "ok" {
		t.Errorf("an invalid config marked the config rung degraded (status=%q); that rung is 04 §9.2 staleness, not a policy error", rep.Status)
	}
	// It also keeps being reported until a human fixes it, rather than going quiet
	// after the first poll.
	for range 3 {
		if out := r.Reload(context.Background()); out != OutcomeInvalid {
			t.Fatalf("a still-broken config reported %q; the operator alarm must persist", out)
		}
	}
}

// TestValidateRunsAtTheSwapGateEvenWhenTheSourceValidated is 04 §6.1's defense in
// depth. FileSource cannot produce this, which is exactly why the stub exists.
func TestValidateRunsAtTheSwapGateEvenWhenTheSourceValidated(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: goodConfig(1)}
	r, _, log := newTestReloader(t, src, "", clock)
	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	src.set(badConfig(2), nil)
	if out := r.Reload(context.Background()); out != OutcomeInvalid {
		t.Fatalf("Reload = %q, want %q: the reloader must validate whatever a source hands it", out, OutcomeInvalid)
	}
	if got := snap.Load().Version; got != 1 {
		t.Errorf("snapshot version=%d, want the retained 1", got)
	}
	if log.countAt("ERROR") == 0 {
		t.Error("the swap gate rejection must be logged")
	}
}

// TestNonMonotonicVersionsAreRefused stops a stale read from a replicated store
// rolling policy backwards, and catches the far more common operator error of
// editing policy without bumping `version`.
func TestNonMonotonicVersionsAreRefused(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: goodConfig(7)}
	r, _, _ := newTestReloader(t, src, "", clock)
	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	for _, offered := range []int64{6, 7, 0, 1} {
		cfg := goodConfig(offered)
		cfg.Models["chat-default"] = config.Model{
			Description: "rolled back",
			Candidates:  []config.Candidate{{Provider: "p1", Model: "model-a"}},
		}
		src.set(cfg, nil)

		if out := r.Reload(context.Background()); out != OutcomeRegressed {
			t.Errorf("version %d: Reload = %q, want %q", offered, out, OutcomeRegressed)
		}
		active := snap.Load()
		if active.Version != 7 || active.Models["chat-default"].Description == "rolled back" {
			t.Fatalf("version %d rolled policy backwards: active version=%d description=%q",
				offered, active.Version, active.Models["chat-default"].Description)
		}
	}
	if s := r.Stats(); s.Regressed != 4 {
		t.Errorf("Regressed=%d, want 4", s.Regressed)
	}

	// Strictly greater is applied, so monotonicity is a gate and not a freeze.
	src.set(goodConfig(8), nil)
	if out := r.Reload(context.Background()); out != OutcomeApplied {
		t.Errorf("version 8: Reload = %q, want %q", out, OutcomeApplied)
	}
}

// TestEqualVersionIsRefusedEvenWithDifferentContent: 04 §6.1 makes versions
// immutable, so identical version with different content is a mutation of a
// published version and there is no way to tell which body the rest of the fleet
// has.
func TestEqualVersionIsRefusedEvenWithDifferentContent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	writeFile(t, path, validYAML(4, "original"))

	clock := newClock()
	r, _, _ := newTestReloader(t, NewFileSource(path), "", clock)
	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	writeFile(t, path, validYAML(4, "edited without bumping version"))
	if out := r.Reload(context.Background()); out != OutcomeRegressed {
		t.Fatalf("Reload = %q, want %q", out, OutcomeRegressed)
	}
	if got := snap.Load().Models["chat-default"].Description; got != "original" {
		t.Errorf("description=%q; an unversioned edit was applied", got)
	}
}

// --- Last-known-good under outage (04 §9.2) ------------------------------

func TestUnreachableSourceKeepsServingAndSurfacesStaleness(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: goodConfig(1)}
	r, health, log := newTestReloader(t, src, "", clock)
	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	src.set(config.Config{}, fmt.Errorf("%w: dial tcp: connection refused", ErrUnavailable))

	for i := range 4 {
		clock.advance(30 * time.Second)
		if out := r.Reload(context.Background()); out != OutcomeUnreachable {
			t.Fatalf("poll %d: Reload = %q, want %q", i, out, OutcomeUnreachable)
		}
		// Requests keep being served on the snapshot they can read.
		if got := snap.Load().Version; got != 1 {
			t.Fatalf("poll %d: snapshot version=%d, want the retained 1", i, got)
		}
	}

	s := r.Stats()
	if !s.Stale || s.Unreachable != 4 {
		t.Errorf("Stale=%v Unreachable=%d, want true/4", s.Stale, s.Unreachable)
	}
	if s.StaleFor != 120*time.Second {
		t.Errorf("StaleFor=%v, want 2m: the duration is what an alert thresholds on", s.StaleFor)
	}

	rep := health.Report()
	if !rep.Ready {
		t.Error("a config-store outage must not fail readiness (04 §9.2)")
	}
	if rep.Status != "degraded" {
		t.Errorf("status=%q, want degraded", rep.Status)
	}
	degs := rep.Degradations()
	if len(degs) != 1 || degs[0].Kind != degrade.KindConfigLastKnownGood {
		t.Errorf("degradations=%+v, want one %s", degs, degrade.KindConfigLastKnownGood)
	}
	if log.countAt("WARN") == 0 {
		t.Error("staleness must be surfaced")
	}
}

func TestRecoveryClearsStaleness(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: goodConfig(1)}
	r, health, _ := newTestReloader(t, src, "", clock)
	if _, err := r.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	src.set(config.Config{}, fmt.Errorf("%w: down", ErrUnavailable))
	clock.advance(time.Minute)
	r.Reload(context.Background())
	if rep := health.Report(); rep.Status != "degraded" {
		t.Fatalf("status=%q before recovery, want degraded", rep.Status)
	}

	src.set(goodConfig(2), nil)
	if out := r.Reload(context.Background()); out != OutcomeApplied {
		t.Fatalf("Reload = %q, want %q", out, OutcomeApplied)
	}
	if s := r.Stats(); s.Stale || s.StaleFor != 0 || s.FromLKG {
		t.Errorf("after recovery Stale=%v StaleFor=%v FromLKG=%v, want false/0/false", s.Stale, s.StaleFor, s.FromLKG)
	}
	if rep := health.Report(); rep.Status != "ok" {
		t.Errorf("status=%q after recovery, want ok — one success clears the rung", rep.Status)
	}
}

// TestFetchTimeoutIsClassifiedAsUnreachable: a hung control-plane read must take
// the staleness rung, not the operator-alarm one.
func TestFetchTimeoutIsClassifiedAsUnreachable(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: goodConfig(1)}
	r, _, _ := newTestReloader(t, src, "", clock)
	if _, err := r.Prime(context.Background()); err != nil {
		t.Fatalf("Prime: %v", err)
	}

	// A source that returns the raw context error without classifying it.
	src.set(config.Config{}, context.DeadlineExceeded)
	if out := r.Reload(context.Background()); out != OutcomeUnreachable {
		t.Fatalf("Reload = %q, want %q", out, OutcomeUnreachable)
	}
}

func TestLKGWriteFailureDoesNotFailTheReload(t *testing.T) {
	dir := t.TempDir()
	// A path whose parent is a FILE, so MkdirAll cannot create the directory.
	blocker := filepath.Join(dir, "blocker")
	writeFile(t, blocker, []byte("not a directory"))

	clock := newClock()
	src := &stubSource{cfg: goodConfig(1)}
	r, _, log := newTestReloader(t, src, filepath.Join(blocker, "lkg.yaml"), clock)

	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime must succeed even when the snapshot cannot be persisted: %v", err)
	}
	if got := snap.Load().Version; got != 1 {
		t.Errorf("version=%d, want 1", got)
	}

	src.set(goodConfig(2), nil)
	if out := r.Reload(context.Background()); out != OutcomeApplied {
		t.Fatalf("Reload = %q, want %q: a working policy update must not be sacrificed to protect a hypothetical restart", out, OutcomeApplied)
	}
	if s := r.Stats(); s.LKGWriteFails < 2 {
		t.Errorf("LKGWriteFails=%d, want at least 2", s.LKGWriteFails)
	}
	if log.countAt("WARN") == 0 {
		t.Error("a lost last-known-good must be surfaced: a future cold start now has no fallback")
	}
}

// --- Lifecycle -----------------------------------------------------------

func TestRunRefreshesUntilCancelled(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "gateway.yaml")
	writeFile(t, path, validYAML(1, "v1"))

	clock := newClock()
	r, _, _ := newTestReloader(t, NewFileSource(path), "", clock)
	snap, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.Run(ctx)
	}()

	writeFile(t, path, validYAML(2, "v2"))
	deadline := time.Now().Add(2 * time.Second)
	for snap.Load().Version != 2 {
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("Run did not pick up the new version within 2s")
		}
		time.Sleep(2 * time.Millisecond)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not stop on context cancellation")
	}
}

func TestRunRefusesWithoutPrime(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: goodConfig(1)}
	r, _, log := newTestReloader(t, src, "", clock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r.Run(ctx) // must return immediately rather than refresh into nothing

	if src.calls() != 0 {
		t.Errorf("an unprimed Run fetched %d times, want 0", src.calls())
	}
	if log.countAt("ERROR") == 0 {
		t.Error("an unprimed Run must say so")
	}
}

// TestPrimeIsIdempotent: a second Prime must hand back the SAME snapshot object.
// Building a second one would leave every stage constructed from the first pinned
// to a pointer no reload will ever update again.
func TestPrimeIsIdempotent(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: goodConfig(1)}
	r, _, _ := newTestReloader(t, src, "", clock)

	first, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("Prime: %v", err)
	}
	callsAfterFirst := src.calls()

	src.set(goodConfig(9), nil)
	second, err := r.Prime(context.Background())
	if err != nil {
		t.Fatalf("second Prime: %v", err)
	}
	if second != first {
		t.Error("the second Prime built a new snapshot, orphaning every reader of the first")
	}
	if src.calls() != callsAfterFirst {
		t.Errorf("the second Prime fetched again (%d calls, was %d)", src.calls(), callsAfterFirst)
	}
	if got := first.Load().Version; got != 1 {
		t.Errorf("version=%d, want 1: a second Prime is a no-op, not a reload", got)
	}
}

func TestReloadRefusesWithoutPrime(t *testing.T) {
	clock := newClock()
	src := &stubSource{cfg: goodConfig(1)}
	r, _, log := newTestReloader(t, src, "", clock)

	if out := r.Reload(context.Background()); out != OutcomeUnreachable {
		t.Errorf("Reload = %q on an unprimed reloader, want %q", out, OutcomeUnreachable)
	}
	if src.calls() != 0 {
		t.Errorf("an unprimed Reload fetched %d times, want 0", src.calls())
	}
	if log.countAt("ERROR") == 0 {
		t.Error("an unprimed Reload must say so")
	}
}

func TestNewRequiresASource(t *testing.T) {
	if _, err := New(nil, Options{}); err == nil {
		t.Error("New accepted a nil source")
	}
}

func TestSettingsDefaults(t *testing.T) {
	s := Settings{}.withDefaults()
	if s.Interval != defaultInterval || s.FetchTimeout != defaultFetchTimeout {
		t.Errorf("defaults = %v/%v, want %v/%v", s.Interval, s.FetchTimeout, defaultInterval, defaultFetchTimeout)
	}

	// A fetch timeout longer than the interval cannot be honored by a ticker loop,
	// so it is clamped rather than left to silently redefine the interval.
	s = Settings{Interval: time.Second, FetchTimeout: time.Minute}.withDefaults()
	if s.FetchTimeout != time.Second {
		t.Errorf("FetchTimeout=%v, want it clamped to the 1s interval", s.FetchTimeout)
	}
}
