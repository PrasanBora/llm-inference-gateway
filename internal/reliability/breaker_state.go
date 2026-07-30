package reliability

import (
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// State is a breaker's health verdict for one target (12 §2).
//
// The names are the historical electrical ones and they read backwards on first
// encounter: CLOSED means healthy and conducting traffic; OPEN means tripped and
// blocking it.
type State string

const (
	// StateClosed is healthy: traffic flows and outcomes are counted.
	StateClosed State = "closed"

	// StateOpen is tripped: traffic is refused without contacting the provider.
	StateOpen State = "open"

	// StateHalfOpen is measuring recovery: a bounded number of trial requests are
	// admitted and everything else is still held off.
	StateHalfOpen State = "half_open"
)

// TripReason records what drove a transition, so post-incident analysis can
// answer "why did this trip?" without reconstructing it from request logs
// (12 §10).
type TripReason string

const (
	TripNone        TripReason = ""
	TripErrorRate   TripReason = "error_rate"
	TripConsecutive TripReason = "consecutive_failures"
	TripLatency     TripReason = "latency"
	TripProbeFailed TripReason = "probe_failed"
	TripForced      TripReason = "forced"
	TripFleet       TripReason = "fleet_signal"
	TripRecovered   TripReason = "recovered"
)

// FailureClass is how one attempt outcome bears on a TARGET's health (12 §3).
//
// The governing principle: a failure counts against a provider's health only if
// it is evidence about the provider's health. An error that is the caller's fault
// says nothing about whether the provider is up, and counting it would let one
// client sending malformed requests trip the breaker for everybody.
type FailureClass string

const (
	// ClassHealthy is a success: evidence the provider is up.
	ClassHealthy FailureClass = "healthy"

	// ClassFailure is full-weight evidence the provider is not.
	ClassFailure FailureClass = "failure"

	// ClassPartial is reduced-weight evidence — the 429 case of 12 §3.2.
	ClassPartial FailureClass = "partial"

	// ClassIgnored contributes to neither numerator nor denominator: the outcome
	// tells us nothing about provider health, so it must not move the ratio in
	// either direction.
	ClassIgnored FailureClass = "ignored"
)

// Outcome weights. They are integers so the trip decision is exact integer
// arithmetic — a ratio computed in floating point is a ratio that can compare
// differently on two instances against the same threshold, and a breaker whose
// verdict depends on rounding is a breaker on-call cannot reason about.
const (
	weightFull    = 2
	weightPartial = 1
)

// classify maps the canonical taxonomy onto health evidence (12 §3.1, §3.2).
//
// It reads the normalized code and never a provider status code: "provider
// unavailable" has to mean the same thing regardless of which vendor produced it,
// which is the entire purpose of the abstraction layer (06 §4.3).
func classify(code canonical.Code) FailureClass {
	switch code {
	case canonical.CodeProviderUnavailable, canonical.CodeTimeout:
		// Direct evidence: the provider is down, overloaded, unreachable, or
		// failed to answer in time. 12 §3.1 counts all of these at full weight.
		return ClassFailure

	case canonical.CodeRateLimited:
		// The 429 question (12 §3.2). A 429 is genuinely ambiguous: it can mean
		// "you exceeded your quota" (the rate limiter's problem) or "the provider
		// is shedding load because it is overwhelmed" (a health problem). The
		// canonical taxonomy separates gateway-side budget exhaustion into
		// CodeBudgetExceeded, so a CodeRateLimited here is always the PROVIDER's
		// 429 — but whether we were under our own quota when it arrived is not
		// something this layer can see. 12 §3.2 resolves the indistinguishable
		// case by counting at reduced weight, because under-counting a provider
		// that is shedding load re-admits the storm.
		return ClassPartial

	case canonical.CodeInvalidRequest, canonical.CodeCapabilityUnsupported,
		canonical.CodeContentFiltered, canonical.CodeUnauthenticated,
		canonical.CodePermissionDenied, canonical.CodeBudgetExceeded:
		// Caller-fault and gateway-config signals (12 §3.2). The provider is
		// healthy; it correctly rejected garbage, refused on policy, or was never
		// contacted. A content filter in particular is a SUCCESSFUL response in
		// health terms even though the caller may treat it as an error.
		return ClassIgnored

	case canonical.CodeInternal:
		// The taxonomy's catch-all. It carries a rejected gateway credential
		// (401/403, which 12 §3.2 explicitly excludes — laundering it through the
		// breaker would trip every target and mask the real cause), a cancelled
		// request, and any unmapped upstream status. Two of those three are
		// definitely not provider-health evidence, so the whole bucket is ignored.
		// The cost is that a genuinely novel provider failure mapped to `internal`
		// goes uncounted; that is the safer error, because the alternative trips
		// breakers on our own bugs.
		return ClassIgnored

	default:
		return ClassIgnored
	}
}

// Observation is one attempt outcome reported to a breaker.
//
// Exactly one Observation per network attempt, per 11 §3 contract 1. Three failed
// retries against a target are three Observations, which is correct: they are
// three pieces of evidence that the target is unhealthy.
type Observation struct {
	Success bool
	Code    canonical.Code
	Latency time.Duration
}

func (o Observation) class() FailureClass {
	if o.Success {
		return ClassHealthy
	}
	return classify(o.Code)
}

// latencyBuckets are the upper bounds of a fixed histogram, in milliseconds.
//
// A fixed log-spaced histogram is chosen over an exact reservoir because the
// breaker's contract is to be fast and cheap on the request path (12 §1): a
// bounded array of counters costs one increment per observation and sums across
// window buckets by adding arrays, where an exact quantile would cost a sorted
// structure per target per window.
var latencyBuckets = [...]time.Duration{
	5 * time.Millisecond, 10 * time.Millisecond, 25 * time.Millisecond,
	50 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond,
	500 * time.Millisecond, time.Second, 2500 * time.Millisecond,
	5 * time.Second, 10 * time.Second, 30 * time.Second, time.Minute,
}

// latencyHist counts observations per bucket, plus an overflow slot.
type latencyHist [len(latencyBuckets) + 1]int32

func (h *latencyHist) observe(d time.Duration) {
	for i, ub := range latencyBuckets {
		if d <= ub {
			h[i]++
			return
		}
	}
	h[len(latencyBuckets)]++
}

func (h *latencyHist) add(o *latencyHist) {
	for i := range h {
		h[i] += o[i]
	}
}

func (h *latencyHist) count() int32 {
	var n int32
	for _, v := range h {
		n += v
	}
	return n
}

// quantile estimates the q-th percentile latency.
//
// It returns each bucket's LOWER bound, so the estimate is an UNDER-estimate
// within one bucket. That direction is deliberate: this value is compared against
// a trip threshold, and 12 §6.3's stated bias is toward not-flapping over
// fast-tripping. Rounding up would manufacture trips on a target sitting just
// under the threshold.
//
// It is a quantile and never a mean, per 12 §3.3: a mean is dragged around by
// outliers and hides the tail that actually matters.
func (h *latencyHist) quantile(q int) time.Duration {
	total := h.count()
	if total == 0 {
		return 0
	}
	// The rank of the q-th percentile, rounded up so that q=95 over 20 samples
	// lands on the 19th rather than the 19th-and-a-bit.
	target := (int64(total)*int64(q) + 99) / 100
	if target < 1 {
		target = 1
	}
	var seen int64
	for i, v := range h {
		seen += int64(v)
		if seen < target {
			continue
		}
		if i == 0 {
			return 0
		}
		return latencyBuckets[i-1]
	}
	return latencyBuckets[len(latencyBuckets)-1]
}

// slot is one time bucket of the rolling window.
type slot struct {
	stamp int64 // window-relative slot index, so a stale slot is recognized not cleared
	obs   int32
	total int32 // weight of health-relevant observations
	fails int32 // weight of failures among them
	slow  int32 // observations whose latency exceeded the latency threshold
	lat   latencyHist
}

// window is a rolling count-and-latency window over a fixed ring of time slots.
//
// A ring with per-slot stamps is used rather than a timestamped event list
// because the window must be summarizable in constant time and constant memory
// per target, and 12 §4.2 already names per-target cardinality as a real cost.
// The cost of the ring is granularity: an event is attributed to its slot, so the
// window's true span varies by up to one slot width.
type window struct {
	slots []slot
	span  time.Duration
	width time.Duration
}

func newWindow(span time.Duration, count int) window {
	if count < 2 {
		count = 2
	}
	return window{
		slots: make([]slot, count),
		span:  span,
		width: span / time.Duration(count),
	}
}

// index converts an instant into a monotonic slot stamp.
func (w *window) index(now time.Time) int64 {
	if w.width <= 0 {
		return 0
	}
	return now.UnixNano() / int64(w.width)
}

// current returns the live slot, resetting it if the ring position belongs to an
// older stamp.
func (w *window) current(now time.Time) *slot {
	stamp := w.index(now)
	s := &w.slots[int(stamp%int64(len(w.slots)))]
	if s.stamp != stamp {
		*s = slot{stamp: stamp}
	}
	return s
}

// totals sums every slot still inside the window.
func (w *window) totals(now time.Time) (obs, total, fails, slow int32, lat latencyHist) {
	newest := w.index(now)
	oldest := newest - int64(len(w.slots)) + 1
	for i := range w.slots {
		s := &w.slots[i]
		if s.stamp < oldest || s.stamp > newest {
			continue
		}
		obs += s.obs
		total += s.total
		fails += s.fails
		slow += s.slow
		lat.add(&s.lat)
	}
	return obs, total, fails, slow, lat
}

func (w *window) reset() {
	for i := range w.slots {
		w.slots[i] = slot{}
	}
}

// observe records one outcome into the current slot.
func (w *window) observe(now time.Time, o Observation, slowAbove time.Duration) {
	s := w.current(now)
	class := o.class()
	if class == ClassIgnored {
		// Not counted at all — not in the numerator and not in the denominator.
		// Excluding it from the denominator too is the part that is easy to get
		// wrong: a target serving a hundred 400s and five 500s has a 100% failure
		// rate among health-relevant traffic, and diluting that with the 400s
		// would hide a genuine outage behind one buggy client.
		return
	}
	s.obs++
	s.total += weightFull
	switch class {
	case ClassFailure:
		s.fails += weightFull
	case ClassPartial:
		s.fails += weightPartial
	case ClassHealthy, ClassIgnored:
	}
	s.lat.observe(o.Latency)
	if slowAbove > 0 && o.Latency >= slowAbove {
		// Counted as a plain integer rather than derived from the histogram so it
		// can be published to the shared store: a COUNT of slow observations
		// aggregates across the fleet by addition, where a quantile does not
		// (shared.go).
		s.slow++
	}
}

// BreakerConfig is the tuning surface of 12 §2.2, defaulted per 12 §6.5.
//
// Every field is policy, not code, and hot-reloadable (12 §6.6): a breaker that
// needed a deploy to retune would be useless during the incident when retuning is
// what you need.
type BreakerConfig struct {
	// TripThresholdPercent is the windowed failure rate that trips Closed → Open,
	// as an integer percent of health-relevant weight. Half of windowed requests
	// failing is unambiguous degradation (12 §6.5).
	TripThresholdPercent int `yaml:"trip_threshold_percent"`

	// VolumeThreshold is the minimum number of health-relevant observations in the
	// window before a RATE-based trip is allowed.
	//
	// This single gate prevents the most common false trip (12 §6.2): a target that
	// received two requests, both of which failed, has a 100% failure rate and tells
	// you almost nothing. Its cost is that a very-low-traffic target may never reach
	// the gate, which is why the consecutive-failure floor below exists.
	VolumeThreshold int `yaml:"volume_threshold"`

	// ConsecutiveThreshold trips immediately after this many failures in a row,
	// regardless of rate or volume — the hard-down floor of 12 §6.1. There is no
	// point waiting for a window to fill when the provider is plainly unreachable.
	ConsecutiveThreshold int `yaml:"consecutive_threshold"`

	// Window is the rolling measurement span, and WindowSlots its granularity.
	Window      time.Duration `yaml:"window"`
	WindowSlots int           `yaml:"window_slots"`

	// ResetTimeout is the initial cooldown: how long the breaker stays Open before
	// allowing a trial. This is the PROVIDER's recovery window, and probing during
	// it defeats the purpose (12 §2.1).
	ResetTimeout time.Duration `yaml:"reset_timeout"`

	// ResetTimeoutMax caps the cooldown backoff so a recovered provider is
	// eventually re-probed rather than abandoned.
	ResetTimeoutMax time.Duration `yaml:"reset_timeout_max"`

	// ResetBackoffFactor multiplies the cooldown on each re-open without a clean
	// close (12 §6.4). A provider that keeps failing its trials is probed
	// exponentially less often, so probing cost stays bounded instead of growing
	// linearly with outage duration (12 §8.2).
	ResetBackoffFactor int `yaml:"reset_backoff_factor"`

	// SuccessThreshold is the number of CONSECUTIVE clean trials required to
	// close. Requiring consecutive successes rather than merely dropping below the
	// trip rate is the hysteresis of 12 §6.4: opening and closing use different,
	// non-adjacent conditions so the breaker cannot sit on a knife edge.
	SuccessThreshold int `yaml:"success_threshold"`

	// TrialMaxConcurrent bounds probes admitted at once. Fleet-wide enforcement is
	// the shared probe token's job (shared.go); this is the per-instance bound that
	// also applies when there is no shared store.
	TrialMaxConcurrent int `yaml:"trial_max_concurrent"`

	// LatencyTripThreshold is the windowed-quantile latency above which the target
	// is treated as failing even with no errors (12 §3.3). Zero disables it, which
	// is the default: 12 §11 keeps latency tripping off except for latency-
	// sensitive classes because it carries real false-positive risk.
	LatencyTripThreshold time.Duration `yaml:"latency_trip_threshold"`

	// LatencyQuantile is the percentile compared against the threshold.
	LatencyQuantile int `yaml:"latency_quantile"`

	// RampSchedule is the gradual re-admission ladder as integer percents
	// (12 §8.3). Closing must NOT instantly restore 100% of traffic: a provider
	// that just came back from overload is fragile, and slamming it with the
	// pent-up traffic failover has been diverting elsewhere re-overloads it
	// immediately, re-trips the breaker, and starts a flap. Empty means no ramp,
	// which is the behavior 12 §8.3 exists to forbid.
	RampSchedule []int `yaml:"ramp_schedule"`

	// RampStep is how long each rung of the ladder lasts.
	RampStep time.Duration `yaml:"ramp_step"`
}

func (c BreakerConfig) withDefaults() BreakerConfig {
	if c.TripThresholdPercent <= 0 || c.TripThresholdPercent > 100 {
		c.TripThresholdPercent = 50
	}
	if c.VolumeThreshold <= 0 {
		c.VolumeThreshold = 20
	}
	if c.ConsecutiveThreshold <= 0 {
		c.ConsecutiveThreshold = 5
	}
	if c.Window <= 0 {
		c.Window = 30 * time.Second
	}
	if c.WindowSlots <= 1 {
		c.WindowSlots = 6
	}
	if c.ResetTimeout <= 0 {
		c.ResetTimeout = 10 * time.Second
	}
	if c.ResetTimeoutMax < c.ResetTimeout {
		c.ResetTimeoutMax = 5 * time.Minute
	}
	if c.ResetBackoffFactor < 1 {
		c.ResetBackoffFactor = 2
	}
	if c.SuccessThreshold <= 0 {
		c.SuccessThreshold = 3
	}
	if c.TrialMaxConcurrent <= 0 {
		c.TrialMaxConcurrent = 3
	}
	if c.LatencyQuantile <= 0 || c.LatencyQuantile > 100 {
		c.LatencyQuantile = 95
	}
	if len(c.RampSchedule) == 0 {
		c.RampSchedule = []int{10, 25, 50, 100}
	}
	if c.RampStep <= 0 {
		c.RampStep = 5 * time.Second
	}
	return c
}

// Transition is the state-change event 12 §10 requires be emitted.
type Transition struct {
	Key    Key
	From   State
	To     State
	Reason TripReason
	At     time.Time

	// Window statistics that drove the decision, so the trip is explainable
	// without replaying request logs.
	Observations   int
	FailPercent    int
	LatencyP       time.Duration
	Consecutive    int
	ResetTimeout   time.Duration
	TimeInPrior    time.Duration
	FleetInduced   bool
	ProbesAdmitted int
}

// Health is the fleet-wide view of one target, as published by the shared store
// (12 §5.3). It also serves as the observability snapshot of a local breaker.
type Health struct {
	Key             string
	State           State
	Observations    int64
	FailPercent     int
	SlowPercent     int
	OpenedAt        time.Time
	Forced          bool
	CooldownElapsed bool
	ResetTimeout    time.Duration
}
