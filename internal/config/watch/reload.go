package watch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/config"
	"github.com/PrasanBora/llm-inference-gateway/internal/degrade"
)

// Settings are the reloader's operator-tunable knobs, shaped for a config file so
// the seam owner can add
//
//	Reload watch.Settings `yaml:"reload"`
//
// to config.Config.
//
// These are BOOTSTRAP settings and the reloader reads them exactly once, at
// construction. It never re-reads them from a snapshot it swapped in, for two
// reasons that both bite in the same direction: a refresh interval that changes
// under the refresher makes the staleness bound — the one property polling buys —
// unanalyzable; and `interval: 100h` typed into a policy file would then be
// unrecoverable without a restart, because the mechanism that would fix it is the
// one the typo just disabled. Config that can disable its own reload path has to
// be read from somewhere that path does not control.
type Settings struct {
	// Interval bounds staleness. 04 §6.1 wants propagation "eventual with a bound
	// of seconds"; ADR-0014 adds that the bound "must be kept short" because a
	// time-critical change (pull a provider now) is bounded by it.
	Interval time.Duration `yaml:"interval"`

	// FetchTimeout bounds one fetch. It is not the same as Interval: a fetch that
	// outlives its interval lets the loop fall behind and makes the staleness
	// bound untrue, so a hung control-plane read must be abandoned rather than
	// waited on.
	FetchTimeout time.Duration `yaml:"fetch_timeout"`

	// LKGPath is where the last-known-good snapshot is persisted. Empty disables
	// persistence, which means a cold start during a source outage has nothing to
	// fall back to and refuses to serve (04 §6.3) — correct, but strictly worse
	// than having the file.
	LKGPath string `yaml:"lkg_path"`
}

const (
	defaultInterval     = 15 * time.Second
	defaultFetchTimeout = 5 * time.Second
)

func (s Settings) withDefaults() Settings {
	if s.Interval <= 0 {
		s.Interval = defaultInterval
	}
	if s.FetchTimeout <= 0 {
		s.FetchTimeout = defaultFetchTimeout
	}
	if s.FetchTimeout > s.Interval {
		// A timeout longer than the interval cannot be honored by a ticker loop —
		// the next tick would arrive mid-fetch. Clamping keeps the two consistent
		// rather than letting the interval silently become the timeout.
		s.FetchTimeout = s.Interval
	}
	return s
}

// Options wires a Reloader. Settings are the file-shaped knobs; these are the
// collaborators.
type Options struct {
	Settings Settings

	// Health receives the config rung of the degradation ladder (04 §9.2). It may
	// be nil in a test; in the running gateway a nil Health means a config-store
	// outage is invisible to /health/ready, which is the one thing ADR-0014's
	// negative consequences call out as required.
	Health *degrade.Health

	// Log receives every reload outcome. Reload is the highest-consequence thing
	// that happens to a running gateway without a deploy, so a rejected or
	// regressed snapshot has to be loud: 04 §6.1 says an instance that rejects an
	// update keeps its prior snapshot "logging loudly".
	Log Logger

	// OnApply is called after a new snapshot has been accepted and swapped in,
	// with the configuration that is now live.
	//
	// It exists because a Snapshot swap only reaches the subsystems that READ
	// the snapshot per request. Everything compiled once at startup — the
	// limiter's policy, the router's routing document — keeps whatever it was
	// constructed with, so without this hook "configuration reloaded" would be
	// logged for a change that reached almost nothing. ADR-0008 and ADR-0014
	// both describe a live policy swap as the POINT of reload; this is where it
	// gets applied.
	//
	// It runs on the reloader's goroutine AFTER the swap, so a request arriving
	// mid-callback observes either the old policy or the new one and never a
	// half-applied mixture. It must not block: a slow callback delays the next
	// reload check, and one that never returns stops reloading altogether.
	//
	// An error is REPORTED rather than swallowed, so a subsystem that refuses a
	// new policy — a routing document that no longer compiles against the
	// current registry — is loud. The snapshot stays swapped either way: the
	// document already passed Validate, so a subsystem-level refusal is a
	// narrower failure than discarding the whole config, and the error names
	// which half did not take.
	OnApply func(*config.Config) error

	// Now is injectable so staleness is testable without sleeping.
	Now func() time.Time
}

// Logger is the subset of the gateway's logger this package needs. It is declared
// here rather than imported so watch does not depend on internal/obs for three
// method signatures.
type Logger interface {
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
	Error(msg string, args ...any)
}

// Outcome is the result of one refresh cycle. The five values are distinct
// because they call for five different operator responses, and a single
// "reload failed" would collapse "your policy has a typo" into "the network
// blipped".
type Outcome string

const (
	// OutcomeApplied swapped in a new version.
	OutcomeApplied Outcome = "applied"

	// OutcomeUnchanged found nothing new. The overwhelmingly common case.
	OutcomeUnchanged Outcome = "unchanged"

	// OutcomeInvalid read a snapshot that failed validation. The prior snapshot
	// is retained (04 §6.1). Needs a human.
	OutcomeInvalid Outcome = "invalid"

	// OutcomeRegressed refused a snapshot whose version was not greater than the
	// active one. Either a stale replica served an old version, or — far more
	// often — an operator edited policy without bumping `version`.
	OutcomeRegressed Outcome = "regressed"

	// OutcomeUnreachable could not read the source. Last-known-good continues
	// (04 §9.2). Clears itself if the store returns.
	OutcomeUnreachable Outcome = "unreachable"
)

// Stats is the reloader's observable state, for metrics and the readiness body.
type Stats struct {
	// Version is the active snapshot's version, 0 before Prime.
	Version int64

	// AppliedAt is when the active snapshot was swapped in.
	AppliedAt time.Time

	// LastSuccess is the last time the source answered. StaleFor is derived from
	// it and is 04 §9.2's staleness metric — the number that turns "the config
	// store is unreachable" into something an alert can threshold.
	LastSuccess time.Time
	StaleFor    time.Duration

	// Stale reports whether the source is currently believed unreachable, i.e.
	// whether this instance is serving last-known-good.
	Stale bool

	// FromLKG records that the ACTIVE snapshot came off disk rather than from the
	// source — a cold start that survived a source outage. It stays true until a
	// real fetch replaces the snapshot, because until then nobody has confirmed
	// this instance's policy against the control plane.
	FromLKG bool

	Applied       int64
	Unchanged     int64
	Invalid       int64
	Regressed     int64
	Unreachable   int64
	LKGWriteFails int64

	// LastError is the most recent failure's message, for the readiness body.
	LastError string

	Source  string
	LKGPath string
}

// Reloader refreshes a config snapshot out of band and swaps it atomically.
//
// One Reloader owns one snapshot. It is safe for concurrent use: readers go
// through config.Snapshot's atomic pointer and never touch the Reloader's mutex,
// which is what keeps a reload off the request path's latency budget entirely.
type Reloader struct {
	src      Source
	settings Settings
	lkg      lkgStore
	log      Logger
	now      func() time.Time
	rec      *degrade.Recorder
	onApply  func(*config.Config) error

	// snap is set by Prime and never replaced, only stored into. Handing the same
	// *config.Snapshot to every reader for the process's life is what makes the
	// swap a single atomic pointer store.
	//
	// It is not itself synchronized, because it is written exactly once during
	// single-threaded startup and only read afterwards. Prime must therefore
	// return before Run, Reload, or Snapshot is called from another goroutine;
	// Run and Reload refuse rather than assume.
	snap *config.Snapshot

	mu    sync.Mutex
	stats Stats
}

// New builds an unprimed Reloader. The returned Reloader has no snapshot: call
// Prime.
func New(src Source, opts Options) (*Reloader, error) {
	if src == nil {
		return nil, errors.New("watch: a config source is required")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	s := opts.Settings.withDefaults()

	return &Reloader{
		src:      src,
		settings: s,
		lkg:      lkgStore{path: s.LKGPath},
		log:      opts.Log,
		now:      now,
		rec:      degrade.NewRecorder(nil, opts.Health),
		onApply:  opts.OnApply,
		stats:    Stats{Source: src.Describe(), LKGPath: s.LKGPath},
	}, nil
}

// Prime establishes the first snapshot, and is where the cold-start asymmetry of
// 04 §6.3 lives.
//
// The order is source, then persisted last-known-good, then refuse:
//
//  1. The source is authoritative, so it is asked first even when a
//     last-known-good file exists — a fresh instance should come up on current
//     policy, not on whatever the last instance was running.
//  2. If the source is UNREACHABLE, the persisted snapshot is used and the config
//     rung is marked degraded. This is the case ADR-0014 does not cover: the ADR
//     says a cold instance has no proof it ever had valid policy, but a
//     last-known-good file written by a previous instance of this same deployment
//     IS that proof, and it is better evidence than Defaults() by a wide margin.
//  3. If the source is readable but INVALID, the last-known-good is used too, but
//     that is a materially different situation and is logged as such: the control
//     plane is serving a policy this binary will not accept, and no amount of
//     waiting fixes it.
//  4. If neither yields a valid config, Prime returns ErrNoLastKnownGood and the
//     instance has no safe policy. It must not serve. See that error for why this
//     package refuses to decide between exiting and waiting unready.
//
// A second call returns the snapshot the first produced and does nothing else.
// Re-priming would build a SECOND *config.Snapshot and leave every reader holding
// the first — a fleet where half the stages are pinned to an orphaned pointer that
// no reload will ever update again, which is a far worse failure than the
// duplicate call it would be masking.
func (r *Reloader) Prime(ctx context.Context) (*config.Snapshot, error) {
	if r.snap != nil {
		return r.snap, nil
	}

	cfg, err := r.fetch(ctx)
	switch {
	case err == nil:
		r.snap = config.NewSnapshot(cfg)
		r.mu.Lock()
		r.stats.Version = cfg.Version
		r.stats.AppliedAt = r.now()
		r.stats.LastSuccess = r.stats.AppliedAt
		r.stats.Applied++
		r.mu.Unlock()
		r.rec.Recovered(degrade.DepConfigStore, degrade.ClassNone)
		r.persist(cfg)
		r.infof("config primed from source", "source", r.src.Describe(), "version", cfg.Version)
		return r.snap, nil

	case errors.Is(err, ErrUnchanged):
		// A source cannot legitimately report "unchanged" to an instance that has
		// never fetched anything. Treating it as unreachable rather than trusting
		// it is the conservative reading: the alternative is priming with no
		// config at all.
		err = fmt.Errorf("%w: source reported unchanged on a cold start", ErrUnavailable)
	}

	lkgCfg, lkgErr := r.lkg.read()
	if lkgErr != nil {
		r.errorf("cold start has no valid configuration; this instance must not serve",
			"source", r.src.Describe(), "source_error", err.Error(),
			"lkg_path", r.settings.LKGPath, "lkg_error", lkgErr.Error())
		r.rec.Blocked(degrade.DepConfigStore, degrade.ClassNone, "cold_start no_snapshot")
		r.mu.Lock()
		r.stats.LastError = err.Error()
		r.mu.Unlock()
		return nil, fmt.Errorf("%w: source: %w; last-known-good: %w", ErrNoLastKnownGood, err, lkgErr)
	}

	r.snap = config.NewSnapshot(lkgCfg)
	r.mu.Lock()
	r.stats.Version = lkgCfg.Version
	r.stats.AppliedAt = r.now()
	r.stats.Stale = true
	r.stats.FromLKG = true
	r.stats.LastError = err.Error()
	if errors.Is(err, ErrUnavailable) {
		r.stats.Unreachable++
	} else {
		r.stats.Invalid++
	}
	r.mu.Unlock()

	r.rec.Take(degrade.DepConfigStore, degrade.ClassNone,
		fmt.Sprintf("cold_start from_lkg version=%d", lkgCfg.Version))

	if errors.Is(err, ErrUnavailable) {
		r.warnf("config source unreachable at startup; serving persisted last-known-good",
			"source", r.src.Describe(), "error", err.Error(),
			"lkg_path", r.settings.LKGPath, "version", lkgCfg.Version)
	} else {
		r.errorf("config source is serving a snapshot this build rejects; serving persisted last-known-good",
			"source", r.src.Describe(), "error", err.Error(),
			"lkg_path", r.settings.LKGPath, "version", lkgCfg.Version)
	}
	return r.snap, nil
}

// Snapshot returns the snapshot readers hold. It is nil before a successful
// Prime, and that nil is the fail-closed cold start: there is no way to obtain a
// snapshot without having proven a valid config existed.
func (r *Reloader) Snapshot() *config.Snapshot { return r.snap }

// Run refreshes on the configured interval until ctx is cancelled.
//
// It returns nothing, and that is a claim rather than an omission: no refresh
// failure is fatal. Unreachable is a rung of the ladder, invalid keeps the prior
// snapshot, and regressed is refused — none of them is a reason to stop the loop
// or to stop serving. A Run that could return an error would invite a caller to
// treat a config-store blip as a process failure, which is exactly the coupling
// ADR-0014 rejects.
func (r *Reloader) Run(ctx context.Context) {
	if r.snap == nil {
		// Refreshing without a primed snapshot would mean the first successful
		// fetch swapping into nothing, or worse, into a snapshot the server was
		// never handed. Prime is not optional.
		r.errorf("reloader started without a primed snapshot; refusing to refresh")
		return
	}

	t := time.NewTicker(r.settings.Interval)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			r.infof("config reloader stopped", "version", r.Stats().Version)
			return
		case <-t.C:
			r.Reload(ctx)
		}
	}
}

// Reload performs one refresh cycle. Exported so a caller can drive it from a
// SIGHUP or an admin endpoint without waiting for the interval, and so tests do
// not have to sleep.
func (r *Reloader) Reload(ctx context.Context) Outcome {
	if r.snap == nil {
		// There is nothing to swap into, and fetching anyway would burn a source
		// call and, on success, leave the source's change-detection state saying
		// the config had already been consumed.
		r.errorf("reload called before Prime; refusing to refresh")
		return OutcomeUnreachable
	}

	cfg, err := r.fetch(ctx)

	switch {
	case errors.Is(err, ErrUnchanged):
		r.mu.Lock()
		r.stats.Unchanged++
		r.stats.LastSuccess = r.now()
		r.stats.Stale = false
		r.stats.LastError = ""
		r.mu.Unlock()
		r.rec.Recovered(degrade.DepConfigStore, degrade.ClassNone)
		return OutcomeUnchanged

	case errors.Is(err, ErrUnavailable):
		// 04 §9.2: keep serving, say so, do not fail requests.
		r.mu.Lock()
		r.stats.Unreachable++
		r.stats.Stale = true
		r.stats.LastError = err.Error()
		stale := r.staleForLocked()
		r.mu.Unlock()
		r.rec.Take(degrade.DepConfigStore, degrade.ClassNone,
			fmt.Sprintf("unreachable stale_for=%s", stale.Round(time.Second)))
		r.warnf("config source unreachable; serving last-known-good",
			"source", r.src.Describe(), "error", err.Error(),
			"version", r.Stats().Version, "stale_for", stale.Round(time.Second).String())
		return OutcomeUnreachable

	case err != nil:
		// Readable but invalid. The source is UP, so this is not a staleness
		// event and the rung is not taken — recording it as one would tell an
		// operator to go look at the control plane's availability when the
		// problem is a policy they just wrote.
		r.mu.Lock()
		r.stats.Invalid++
		r.stats.LastSuccess = r.now()
		r.stats.Stale = false
		r.stats.LastError = err.Error()
		r.mu.Unlock()
		r.rec.Recovered(degrade.DepConfigStore, degrade.ClassNone)
		r.errorf("rejected invalid configuration; keeping previous snapshot",
			"source", r.src.Describe(), "error", err.Error(),
			"retained_version", r.Stats().Version)
		return OutcomeInvalid
	}

	// The source answered, so staleness is over regardless of what happens to
	// this particular snapshot below.
	r.mu.Lock()
	r.stats.LastSuccess = r.now()
	r.stats.Stale = false
	r.stats.LastError = ""
	active := r.stats.Version
	r.mu.Unlock()
	r.rec.Recovered(degrade.DepConfigStore, degrade.ClassNone)

	// Validate before swap, ALWAYS — even though FileSource already validated.
	// 04 §6.1 makes this defense in depth on purpose: validation belongs at commit
	// in the control plane, and this second gate exists for the snapshot that
	// somehow arrives anyway. It is checked before the version so a snapshot this
	// build rejects is never reasoned about as a version at all.
	if err := cfg.Validate(); err != nil {
		r.mu.Lock()
		r.stats.Invalid++
		r.stats.LastError = err.Error()
		r.mu.Unlock()
		r.errorf("rejected invalid configuration at the swap gate; keeping previous snapshot",
			"source", r.src.Describe(), "error", err.Error(),
			"rejected_version", cfg.Version, "retained_version", active)
		return OutcomeInvalid
	}

	// Version monotonicity. Not-greater is refused, INCLUDING equal: 04 §6.1 makes
	// versions immutable, so identical version with different content is a
	// mutation of a published version and there is no way to tell which of the two
	// bodies the rest of the fleet has. Refusing is what stops a stale read from a
	// replicated store rolling policy backwards — and what catches the far more
	// common operator error of editing policy without bumping `version`, which is
	// why the log line names it.
	if cfg.Version <= active {
		r.mu.Lock()
		r.stats.Regressed++
		r.mu.Unlock()
		r.warnf("refused non-monotonic configuration version; keeping previous snapshot",
			"source", r.src.Describe(), "offered_version", cfg.Version, "active_version", active,
			"hint", "policy edits must bump `version`; an equal version is a mutation of a published one")
		return OutcomeRegressed
	}

	// The swap. A single atomic pointer store, which is the whole of 04 §6.2: an
	// in-flight request holds the *config.Config it already loaded and finishes
	// against it, so no request observes a half-applied policy and none can error
	// because of a reload.
	r.snap.Store(cfg)

	r.mu.Lock()
	r.stats.Version = cfg.Version
	r.stats.AppliedAt = r.now()
	r.stats.Applied++
	r.stats.FromLKG = false
	r.mu.Unlock()

	r.persist(cfg)

	// Push the new policy into the subsystems that compiled it at startup. The
	// snapshot swap above only reaches per-request readers; without this a
	// limiter or routing edit would be logged as applied and change nothing.
	applyErr := r.apply(&cfg)

	if applyErr != nil {
		// The config IS live — the swap already happened and per-request readers
		// see it. What failed is one subsystem's adoption of it, and saying so
		// precisely beats a generic "reloaded" that hides a half-applied state.
		r.errorf("configuration reloaded but a subsystem refused the new policy",
			"source", r.src.Describe(), "from_version", active,
			"to_version", cfg.Version, "error", applyErr.Error())
		return OutcomeApplied
	}

	r.infof("configuration reloaded",
		"source", r.src.Describe(), "from_version", active, "to_version", cfg.Version)
	return OutcomeApplied
}

// apply runs the OnApply hook, converting a panic into an error.
//
// A subsystem's policy compiler is ordinary code that can have ordinary bugs,
// and this runs on the reloader's own goroutine — an unrecovered panic here
// would kill the process on a config edit, which is a far worse outcome than
// the bad edit itself. The gateway keeps serving on its previous policy.
func (r *Reloader) apply(cfg *config.Config) (err error) {
	if r.onApply == nil {
		return nil
	}
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic applying configuration: %v", rec)
		}
	}()
	return r.onApply(cfg)
}

// Stats snapshots the reloader's observable state.
func (r *Reloader) Stats() Stats {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.stats
	s.StaleFor = r.staleForLocked()
	return s
}

// staleForLocked reports how long since the source last answered. It is 0 when
// the source is healthy, so the value is a staleness measure and not merely an
// age — a caller can alert on it directly without also checking Stale.
func (r *Reloader) staleForLocked() time.Duration {
	if !r.stats.Stale {
		return 0
	}
	// On an instance primed from last-known-good the source has NEVER answered,
	// so staleness runs from when this instance started serving instead. That
	// gives an operator the number they want in the case they most need it: "this
	// instance has been serving unconfirmed policy for twelve minutes."
	from := r.stats.LastSuccess
	if from.IsZero() {
		from = r.stats.AppliedAt
	}
	if from.IsZero() {
		return 0
	}
	return r.now().Sub(from)
}

// fetch calls the source under a bounded timeout.
func (r *Reloader) fetch(ctx context.Context) (config.Config, error) {
	fetchCtx, cancel := context.WithTimeout(ctx, r.settings.FetchTimeout)
	defer cancel()

	cfg, err := r.src.Fetch(fetchCtx)
	if err == nil {
		return cfg, nil
	}
	if errors.Is(err, ErrUnchanged) {
		return config.Config{}, ErrUnchanged
	}
	// A fetch that timed out or was cancelled is an UNREACHABLE source, not an
	// invalid one. A source that does not classify its own timeouts would
	// otherwise have them read as a policy error and page the wrong person.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return config.Config{}, fmt.Errorf("%w: fetch from %s: %w", ErrUnavailable, r.src.Describe(), err)
	}
	return config.Config{}, err
}

// persist writes the last-known-good file.
//
// A failure here is logged and counted but never propagated. The snapshot is
// already live and serving correctly; all that has been lost is the ability of a
// FUTURE cold start to fall back to it. Failing the reload over that would
// sacrifice a working policy update to protect a hypothetical restart.
func (r *Reloader) persist(cfg config.Config) {
	if r.settings.LKGPath == "" {
		return
	}
	if err := r.lkg.write(cfg); err != nil {
		r.mu.Lock()
		r.stats.LKGWriteFails++
		r.mu.Unlock()
		r.warnf("could not persist last-known-good configuration; a restart during a config outage will have no fallback",
			"lkg_path", r.settings.LKGPath, "version", cfg.Version, "error", err.Error())
	}
}

func (r *Reloader) infof(msg string, args ...any) {
	if r.log != nil {
		r.log.Info(msg, args...)
	}
}

func (r *Reloader) warnf(msg string, args ...any) {
	if r.log != nil {
		r.log.Warn(msg, args...)
	}
}

func (r *Reloader) errorf(msg string, args ...any) {
	if r.log != nil {
		r.log.Error(msg, args...)
	}
}
