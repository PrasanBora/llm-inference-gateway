package reliability

import (
	"sync"
	"time"
)

// GateReason explains a denial, so "why is traffic not going here?" always has a
// one-glance answer (12 §10).
type GateReason string

const (
	GateAdmitted    GateReason = ""
	GateOpen        GateReason = "breaker_open"
	GateForcedOpen  GateReason = "breaker_forced_open"
	GateProbeBudget GateReason = "probe_budget_exhausted"
	GateRamp        GateReason = "re_admission_ramp"
)

// Gate is the breaker's verdict for one prospective attempt.
//
// The caller MUST close the loop on an admitted Gate with exactly one call to
// Breaker.Report or Breaker.Abandon. That is not bookkeeping hygiene: the
// half-open probe count is what bounds load onto a recovering provider, and a
// leaked permit is a probe slot that never comes back, which eventually pins a
// recovering target in Half-Open forever.
type Gate struct {
	// Admit reports whether the attempt may be made.
	Admit bool

	// State is the breaker's state at decision time, for telemetry.
	State State

	// Probe marks this attempt as a Half-Open trial. 12 §7 requires that a probe
	// be a request failover can rescue, and that the user whose request was used
	// as a probe is not harmed if it fails.
	Probe bool

	// Reason explains a denial.
	Reason GateReason

	// RetryAfter is how long until this target could plausibly be admitted again —
	// the input to the retry guidance of 12 §9.
	RetryAfter time.Duration
}

// Hooks are the observability seams (11 §12, 12 §10).
//
// They are function fields rather than an interface so a caller can wire one
// signal without implementing five, and they are the ONLY way this package emits:
// importing the telemetry package here would make a reliability primitive depend
// on an observability pipeline that 04 §2.9 forbids being a hard dependency of
// the request path.
type Hooks struct {
	// OnTransition fires on every breaker state change. Transitions are the
	// highest-signal events the breaker produces — the record of the fleet's
	// reliability posture changing (12 §10).
	OnTransition func(Transition)

	// OnAttempt fires once per provider attempt, including skipped candidates.
	OnAttempt func(AttemptEvent)

	// OnDegradation fires when the layer takes a fail-open / best-effort path,
	// for the per-request degradation ledger of 04 §9.
	OnDegradation func(stage, kind, reason string)

	// OnShed fires when admission control rejects a request.
	OnShed func(ShedEvent)
}

func (h Hooks) transition(t Transition) {
	if h.OnTransition != nil {
		h.OnTransition(t)
	}
}

func (h Hooks) attempt(e AttemptEvent) {
	if h.OnAttempt != nil {
		h.OnAttempt(e)
	}
}

func (h Hooks) degrade(stage, kind, reason string) {
	if h.OnDegradation != nil {
		h.OnDegradation(stage, kind, reason)
	}
}

// Delta is one instance's batched contribution to a target's fleet-wide health
// (12 §5.3 step 2).
type Delta struct {
	Observations int64
	TotalWeight  int64
	FailWeight   int64
	SlowCount    int64
}

func (d Delta) isZero() bool { return d.Observations == 0 }

// targetBreaker is the per-target state machine. One per breaker key (12 §4.1).
type targetBreaker struct {
	key Key
	cfg BreakerConfig

	state     State
	win       window
	consec    int
	openedAt  time.Time
	resetFor  time.Duration
	reopens   int
	lastTrip  TripReason
	changedAt time.Time

	probesInFlight int
	probeSuccesses int

	// rampStart is when the current gradual re-admission began. Zero means the
	// target is fully re-admitted.
	rampStart time.Time
	rampSeq   uint64

	forced      State
	forcedUntil time.Time

	// pending accumulates outcomes for the next shared-store publish, so the
	// request path never makes a network call to report health (12 §5.3 step 1).
	pending Delta

	transitions int64
	timeInOpen  time.Duration
}

// Breaker is the fleet's health model of every provider target (12 §1).
//
// Granularity is the routing candidate tuple — provider + model, extended with
// region when routing addresses regions independently (12 §4.1). The breaker's
// units MUST equal routing's units: a mismatch means either the breaker trips
// something routing cannot avoid, or routing selects something the breaker cannot
// assess.
type Breaker struct {
	mu      sync.Mutex
	cfg     BreakerConfig
	perKey  map[string]BreakerConfig
	targets map[string]*targetBreaker

	hooks Hooks
	now   func() time.Time

	// probeGated is set when a shared signal owns Half-Open promotion, so that
	// exactly one instance in the fleet probes a recovering provider instead of
	// all N (12 §5.1, §5.3 step 3).
	probeGated bool
}

// BreakerOption configures a Breaker.
type BreakerOption func(*Breaker)

// WithClock injects the time source. Tests drive the cooldown, the ramp, and the
// window by advancing it, which is the only way to assert the state machine's
// timing without sleeping through it.
func WithClock(f func() time.Time) BreakerOption {
	return func(b *Breaker) {
		if f != nil {
			b.now = f
		}
	}
}

// WithBreakerHooks attaches observability.
func WithBreakerHooks(h Hooks) BreakerOption { return func(b *Breaker) { b.hooks = h } }

// NewBreaker builds a breaker registry over a default target-class config.
func NewBreaker(cfg BreakerConfig, opts ...BreakerOption) *Breaker {
	b := &Breaker{
		cfg:     cfg.withDefaults(),
		perKey:  make(map[string]BreakerConfig),
		targets: make(map[string]*targetBreaker),
		now:     time.Now,
	}
	for _, o := range opts {
		o(b)
	}
	return b
}

// Configure overrides the config for one target.
//
// 12 §6.5's defaults are per target CLASS, and a target inherits its class and may
// override specific parameters — most usefully LatencyTripThreshold, since "too
// slow" for an interactive assistant is fine for a batch job.
func (b *Breaker) Configure(k Key, cfg BreakerConfig) {
	b.mu.Lock()
	defer b.mu.Unlock()
	merged := cfg.withDefaults()
	b.perKey[k.String()] = merged
	if t, ok := b.targets[k.String()]; ok {
		t.cfg = merged
		t.win = newWindow(merged.Window, merged.WindowSlots)
	}
}

func (b *Breaker) targetLocked(k Key) *targetBreaker {
	id := k.String()
	if t, ok := b.targets[id]; ok {
		return t
	}
	cfg := b.cfg
	if over, ok := b.perKey[id]; ok {
		cfg = over
	}
	t := &targetBreaker{
		key:       k,
		cfg:       cfg,
		state:     StateClosed,
		win:       newWindow(cfg.Window, cfg.WindowSlots),
		resetFor:  cfg.ResetTimeout,
		changedAt: b.now(),
	}
	b.targets[id] = t
	return t
}

// Allow is the request-path gate: is this target allowed to be attempted right now?
//
// It is answered entirely from local memory, in microseconds, with no network call
// — that is 12 §5.3 step 1, and it is what lets the breaker keep working when the
// shared store is down. A denial here is a failover that costs zero tokens and
// zero latency against the down provider, which 11 §3 calls the highest-value kind.
func (b *Breaker) Allow(k Key) Gate {
	now := b.now()

	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.targetLocked(k)

	// A forced state (12 §6.6) outranks the measured machine: it is an operator
	// draining a provider for maintenance, or the out-of-band quality detector of
	// 12 §3.3 forcing a trip the on-path signals cannot see.
	if t.forced != "" {
		if t.forcedUntil.IsZero() || now.Before(t.forcedUntil) {
			if t.forced == StateOpen {
				return Gate{State: StateOpen, Reason: GateForcedOpen, RetryAfter: t.forcedRemaining(now)}
			}
			// Forced closed: pinned open for traffic, breaker suppressed. Logged
			// loudly by the caller because it is a deliberate, dangerous override.
			return Gate{Admit: true, State: StateClosed}
		}
		t.forced = ""
		t.forcedUntil = time.Time{}
	}

	if t.state == StateOpen {
		cooled := now.Sub(t.openedAt) >= t.resetFor
		switch {
		case !cooled:
			return Gate{State: StateOpen, Reason: GateOpen, RetryAfter: t.resetRemaining(now)}
		case b.probeGated:
			// The shared store owns the probe token. Staying Open until it grants
			// is the whole mechanism that stops N instances each sending
			// TrialMaxConcurrent probes at a provider that just came back (12 §5.1).
			return Gate{State: StateOpen, Reason: GateOpen}
		default:
			// Lazy promotion (12 §2.1): the transition happens on the next
			// evaluation after the cooldown elapses, not on a background timer, so
			// a target with no traffic simply stays notionally Open until someone
			// asks about it.
			b.transitionLocked(t, StateHalfOpen, TripRecovered, now, false)
		}
	}

	if t.state == StateHalfOpen {
		if t.probesInFlight >= t.cfg.TrialMaxConcurrent {
			return Gate{State: StateHalfOpen, Reason: GateProbeBudget}
		}
		t.probesInFlight++
		return Gate{Admit: true, State: StateHalfOpen, Probe: true}
	}

	// Closed, possibly mid-ramp. The ramp is the single most effective anti-flap
	// measure (12 §8.3): traffic returns at a rising fraction with the breaker
	// fully armed, so a marginal provider that closes and immediately degrades
	// again is caught before it ever sees full load.
	if pct := t.rampPercentLocked(now); pct < 100 {
		if !t.rampAdmitLocked(pct) {
			return Gate{State: StateClosed, Reason: GateRamp, RetryAfter: t.cfg.RampStep}
		}
	}
	return Gate{Admit: true, State: StateClosed}
}

// Report closes the loop for an admitted Gate with the attempt's outcome.
//
// Exactly one Observation per network attempt (11 §3 contract 1). Retries are
// multiple attempts and therefore multiple Reports, which is correct: three failed
// retries against a target ARE three pieces of evidence that the target is
// unhealthy.
func (b *Breaker) Report(k Key, g Gate, o Observation) {
	now := b.now()

	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.targetLocked(k)

	if g.Probe && t.probesInFlight > 0 {
		t.probesInFlight--
	}

	class := o.class()
	if class == ClassIgnored {
		// Not evidence about the provider (12 §3.2). It does not move the window,
		// it does not advance a probe toward closing, and it does not re-open a
		// half-open breaker — a caller sending malformed requests must not be able
		// to hold a recovering provider down.
		return
	}

	t.win.observe(now, o, t.cfg.LatencyTripThreshold)
	t.pending.Observations++
	t.pending.TotalWeight += weightFull
	switch class {
	case ClassFailure:
		t.pending.FailWeight += weightFull
		t.consec++
	case ClassPartial:
		t.pending.FailWeight += weightPartial
	case ClassHealthy:
		t.consec = 0
	case ClassIgnored:
	}
	if t.cfg.LatencyTripThreshold > 0 && o.Latency >= t.cfg.LatencyTripThreshold {
		t.pending.SlowCount++
	}

	switch t.state {
	case StateHalfOpen:
		if class == ClassHealthy {
			t.probeSuccesses++
			if t.probeSuccesses >= t.cfg.SuccessThreshold {
				b.transitionLocked(t, StateClosed, TripRecovered, now, false)
			}
			return
		}
		// Half-Open is intentionally pessimistic (12 §2.1): a single failed trial
		// re-opens it. The provider has just told us it is not ready, and believing
		// it after one failure would re-admit the retry storm.
		b.reopenLocked(t, TripProbeFailed, now)

	case StateClosed:
		if reason := t.tripReasonLocked(now); reason != TripNone {
			b.transitionLocked(t, StateOpen, reason, now, false)
		}

	case StateOpen:
		// A late report from an attempt that was in flight when the breaker
		// tripped. Its evidence is recorded but it cannot drive a transition:
		// 12 §2.1 says trials in flight when a re-trip happens are allowed to
		// complete but their outcomes no longer matter for the decision.
	}
}

// Abandon closes the loop for an admitted Gate that produced no health evidence —
// a cancelled request, or an attempt cut off by the gateway's own deadline.
//
// It exists so that "the caller went away" cannot be laundered into a provider
// failure. 12 §3 requires that a failure count only if it is evidence about the
// provider's health, and a client disconnect is evidence about the client.
func (b *Breaker) Abandon(k Key, g Gate) {
	if !g.Probe {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.targetLocked(k)
	if t.probesInFlight > 0 {
		t.probesInFlight--
	}
}

// Force pins a target's state regardless of measured health (12 §6.6).
//
// ttl of zero means "until manually released": a forced-open target does not
// auto-recover, which is the point — it is a drain for maintenance or a response
// to a quality regression the on-path signals cannot see (12 §3.3).
func (b *Breaker) Force(k Key, s State, ttl time.Duration) {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.targetLocked(k)
	t.forced = s
	if ttl > 0 {
		t.forcedUntil = now.Add(ttl)
	} else {
		t.forcedUntil = time.Time{}
	}
	reason := TripForced
	b.hooks.transition(Transition{
		Key: k, From: t.state, To: s, Reason: reason, At: now,
		ResetTimeout: ttl,
	})
}

// ReleaseForced clears an override.
func (b *Breaker) ReleaseForced(k Key) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.targetLocked(k)
	t.forced = ""
	t.forcedUntil = time.Time{}
}

// State reports a target's current state, for routing's eligibility filter
// (12 §7) and for the state dashboard of 12 §10.
func (b *Breaker) State(k Key) State {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.targetLocked(k)
	if t.forced != "" {
		return t.forced
	}
	return t.state
}

// SoonestReset is the shortest time until any currently-open target could be
// probed again — the Retry-After of the all-candidates-open error (12 §9).
//
// Returning the SOONEST rather than an average or the longest is what makes the
// hint honest: it is the first moment at which a retry could plausibly succeed,
// and a well-behaved caller backing off by that much is the gateway declining to
// become the retry storm it prevents upstream.
func (b *Breaker) SoonestReset() time.Duration {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()

	soonest := time.Duration(-1)
	for _, t := range b.targets {
		var left time.Duration
		switch {
		case t.forced == StateOpen:
			// An operator drain with no expiry does not auto-recover (12 §6.6), so
			// it contributes no honest hint — guessing one would tell the caller to
			// come back at a time nothing will have changed.
			if t.forcedUntil.IsZero() {
				continue
			}
			left = t.forcedRemaining(now)
		case t.state == StateOpen:
			left = t.resetRemaining(now)
		default:
			continue
		}
		if soonest < 0 || left < soonest {
			soonest = left
		}
	}
	if soonest < 0 {
		return 0
	}
	return soonest
}

// Snapshot exposes every target's live state as a gauge (12 §10).
func (b *Breaker) Snapshot() []Health {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()

	out := make([]Health, 0, len(b.targets))
	for id, t := range b.targets {
		obs, total, fails, slow, lat := t.win.totals(now)
		h := Health{
			Key:             id,
			State:           t.state,
			Observations:    int64(obs),
			OpenedAt:        t.openedAt,
			Forced:          t.forced != "",
			CooldownElapsed: t.state == StateOpen && now.Sub(t.openedAt) >= t.resetFor,
			ResetTimeout:    t.resetFor,
		}
		if t.forced != "" {
			h.State = t.forced
		}
		if total > 0 {
			h.FailPercent = int(int64(fails) * 100 / int64(total))
		}
		if obs > 0 {
			h.SlowPercent = int(int64(slow) * 100 / int64(obs))
		}
		_ = lat
		out = append(out, h)
	}
	return out
}

// DrainDeltas hands the accumulated per-target outcomes to the shared publisher
// and zeroes them.
//
// Batching outcomes and shipping them out of band is 12 §5.3 step 2: the request
// path reports health into process memory, and a background loop is what pays the
// network cost. Doing it synchronously would put a store round-trip on every
// attempt, which is the exact cost that made the pure-shared option of 12 §5.2
// unaffordable.
func (b *Breaker) DrainDeltas() map[string]Delta {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make(map[string]Delta, len(b.targets))
	for id, t := range b.targets {
		if t.pending.isZero() {
			continue
		}
		out[id] = t.pending
		t.pending = Delta{}
	}
	return out
}

// AdoptFleet applies the shared store's verdict to the local breaker (12 §5.3
// step 3).
//
// Adoption is deliberately ONE-DIRECTIONAL toward pessimism: a fleet signal can
// trip a local breaker that has itself seen only a couple of failures, so the
// fleet converges in seconds instead of every instance re-learning the same
// outage on its own traffic. It never CLOSES a locally-open breaker, because a
// local trip is this instance's own first-hand evidence and 12 §5.3 step 4 makes
// local self-defense fast and unilateral.
func (b *Breaker) AdoptFleet(k Key, h Health) {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.targetLocked(k)

	if h.Forced {
		t.forced = h.State
		t.forcedUntil = time.Time{}
		return
	}
	if h.State == StateOpen && t.state == StateClosed {
		b.transitionLocked(t, StateOpen, TripFleet, now, true)
	}
}

// GrantProbe promotes an open target to Half-Open on this instance because this
// instance holds the fleet-wide probe token (12 §5.3 step 3).
func (b *Breaker) GrantProbe(k Key) bool {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	t := b.targetLocked(k)
	if t.state != StateOpen || t.forced == StateOpen {
		return false
	}
	if now.Sub(t.openedAt) < t.resetFor {
		return false
	}
	b.transitionLocked(t, StateHalfOpen, TripRecovered, now, false)
	return true
}

// setProbeGated switches Half-Open promotion between local self-service and
// shared-token arbitration.
//
// It is toggled, not set once, and that is load-bearing: when the shared store goes
// unreachable the signal turns gating OFF again (shared.go). A local breaker that
// kept waiting for a grant that can never arrive would stay open forever, turning a
// store outage into a permanent provider outage — the coordination layer becoming
// the failure mode it exists to prevent (12 §5.3).
func (b *Breaker) setProbeGated(on bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.probeGated = on
}

// knownKeys lists every target this instance has observed, so the publisher can ask
// the shared store about targets whose traffic has already moved away.
func (b *Breaker) knownKeys() []Key {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Key, 0, len(b.targets))
	for _, t := range b.targets {
		out = append(out, t.key)
	}
	return out
}

// OpenKeys lists targets whose cooldown has elapsed and which therefore want a
// probe token. It is the shared publisher's input, not a request-path call.
func (b *Breaker) OpenKeys() []Key {
	now := b.now()
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []Key
	for _, t := range b.targets {
		if t.state == StateOpen && t.forced != StateOpen && now.Sub(t.openedAt) >= t.resetFor {
			out = append(out, t.key)
		}
	}
	return out
}

// tripReasonLocked evaluates the Closed → Open conditions of 12 §2.1 and §6.1.
//
// The order encodes which evidence is strongest. Consecutive failures come first
// because a target that has refused N connections in a row is plainly unreachable
// and waiting for a window to fill is pure waste. Rate comes next, gated by
// volume. Latency comes last because it carries the highest false-positive risk
// (12 §11) and is off unless a threshold was configured.
func (t *targetBreaker) tripReasonLocked(now time.Time) TripReason {
	if t.cfg.ConsecutiveThreshold > 0 && t.consec >= t.cfg.ConsecutiveThreshold {
		return TripConsecutive
	}

	obs, total, fails, _, lat := t.win.totals(now)
	if int(obs) < t.cfg.VolumeThreshold {
		// Below the volume gate the breaker stays Closed regardless of rate
		// (12 §6.2). This single gate prevents the most common false trip.
		return TripNone
	}
	if total > 0 && int64(fails)*100 >= int64(total)*int64(t.cfg.TripThresholdPercent) {
		return TripErrorRate
	}
	if t.cfg.LatencyTripThreshold > 0 {
		// Latency tripping (12 §3.3): a provider whose p95 has blown past the
		// workload's budget is, from the system's perspective, down — it is
		// consuming connection-pool slots and returning nothing useful in time,
		// and an error-rate-only breaker is blind to it because every request
		// "succeeds". Subject to the same volume gate, so one slow request cannot
		// trip it.
		if lat.quantile(t.cfg.LatencyQuantile) >= t.cfg.LatencyTripThreshold {
			return TripLatency
		}
	}
	return TripNone
}

func (t *targetBreaker) resetRemaining(now time.Time) time.Duration {
	left := t.resetFor - now.Sub(t.openedAt)
	if left < 0 {
		return 0
	}
	return left
}

func (t *targetBreaker) forcedRemaining(now time.Time) time.Duration {
	if t.forcedUntil.IsZero() {
		return 0
	}
	left := t.forcedUntil.Sub(now)
	if left < 0 {
		return 0
	}
	return left
}

// rampPercentLocked is the share of traffic currently re-admitted (12 §8.3).
func (t *targetBreaker) rampPercentLocked(now time.Time) int {
	if t.rampStart.IsZero() || len(t.cfg.RampSchedule) == 0 {
		return 100
	}
	step := int(now.Sub(t.rampStart) / t.cfg.RampStep)
	if step >= len(t.cfg.RampSchedule) {
		t.rampStart = time.Time{}
		return 100
	}
	if step < 0 {
		step = 0
	}
	return t.cfg.RampSchedule[step]
}

// rampAdmitLocked decides whether this request is one of the admitted fraction.
//
// The selection is a deterministic Bresenham stride rather than a random draw:
// `(n * pct) mod 100 < pct` admits pct of every hundred requests EVENLY SPACED,
// where a counter modulo would admit them as a burst at the start of each hundred
// and a random draw would sometimes cluster. A recovering provider is fragile
// precisely against bursts, and a deterministic stride is also reproducible in a
// test, which a random one is not.
func (t *targetBreaker) rampAdmitLocked(pct int) bool {
	n := t.rampSeq
	t.rampSeq++
	return (n*uint64(pct))%100 < uint64(pct)
}

// reopenLocked returns a target to Open and applies the cooldown backoff of
// 12 §6.4.
func (b *Breaker) reopenLocked(t *targetBreaker, reason TripReason, now time.Time) {
	t.reopens++
	next := t.resetFor * time.Duration(t.cfg.ResetBackoffFactor)
	if next > t.cfg.ResetTimeoutMax {
		next = t.cfg.ResetTimeoutMax
	}
	t.resetFor = next
	b.transitionLocked(t, StateOpen, reason, now, false)
}

// transitionLocked performs a state change and emits the event of 12 §10.
func (b *Breaker) transitionLocked(t *targetBreaker, to State, reason TripReason, now time.Time, fleet bool) {
	from := t.state
	if from == to {
		return
	}

	prior := now.Sub(t.changedAt)
	if from == StateOpen {
		t.timeInOpen += prior
	}

	obs, total, fails, _, lat := t.win.totals(now)
	ev := Transition{
		Key: t.key, From: from, To: to, Reason: reason, At: now,
		Observations:   int(obs),
		Consecutive:    t.consec,
		LatencyP:       lat.quantile(t.cfg.LatencyQuantile),
		ResetTimeout:   t.resetFor,
		TimeInPrior:    prior,
		FleetInduced:   fleet,
		ProbesAdmitted: t.probesInFlight,
	}
	if total > 0 {
		ev.FailPercent = int(int64(fails) * 100 / int64(total))
	}

	t.state = to
	t.changedAt = now
	t.lastTrip = reason
	t.transitions++

	switch to {
	case StateOpen:
		t.openedAt = now
		t.probeSuccesses = 0
		t.rampStart = time.Time{}
		// The window is NOT cleared on tripping. Clearing it would erase the
		// evidence that justified the trip, which is exactly what an operator
		// needs while the target is open (12 §10).

	case StateHalfOpen:
		t.probeSuccesses = 0

	case StateClosed:
		// A clean close resets everything the outage accumulated: the window (so
		// the next trip is judged on fresh evidence), the cooldown backoff (so a
		// target that recovers is not punished for an earlier outage — 12 §6.4),
		// and the ramp start (so re-admission is gradual — 12 §8.3).
		t.win.reset()
		t.consec = 0
		t.reopens = 0
		t.resetFor = t.cfg.ResetTimeout
		t.probeSuccesses = 0
		t.rampStart = now
		t.rampSeq = 0
	}

	b.hooks.transition(ev)
}
