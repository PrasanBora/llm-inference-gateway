package shed

import (
	"sync"
	"time"
)

// The shedder's observability (13 §3.2, 13 §4.3).
//
// A load shedder that cannot be interrogated is a load shedder that gets
// disabled after its first incident, because "it started returning 503s" and
// "it correctly refused the least valuable 4% of traffic for eleven seconds"
// are the same event and only one of them is defensible. The metric surface is
// built to answer three specific questions rather than to emit undifferentiated
// counters:
//
//	are we shedding?   Snapshot.Engaged, EngagedFor, Episodes — and the standing
//	                   delay and floor that justify it, so the answer arrives
//	                   with its own evidence.
//	whom?              Snapshot.Outcomes, keyed by class and attempt. This is the
//	                   question the priority order exists to control, so it is
//	                   the one the metric must be able to answer; a shedder whose
//	                   telemetry says only "shed: 4,120" cannot demonstrate that
//	                   it protected interactive traffic at all.
//	why?               The Reason label separates saturation from the in-flight
//	                   ceiling, which are different incidents with opposite fixes
//	                   (see Reason).
//
// # Cardinality
//
// Every label is bounded by construction: Attempt and Reason are closed
// enumerations of three values each, and Class is drawn from the operator's own
// classification table. 13 §3.2 makes cardinality the price of a metric, so
// nothing unbounded — request id, principal, model, meter key — is a label
// here. The per-class dimension is paid for deliberately because it is the
// point; the per-request one is not.
//
// # Why the counters are one map and not two
//
// Admits and sheds share a label set and a counter, with ReasonAdmitted as an
// ordinary value. "What fraction of interactive first attempts survived?" is
// then a ratio between two rows of one metric rather than a join across two
// metrics that were sampled at different instants and disagree at the edges.

// Labels are the dimensions of the outcome counter.
type Labels struct {
	Class   string
	Attempt Attempt
	Reason  Reason
}

// metrics is the shedder's in-process counter set.
//
// It is unexported because nothing outside this package constructs one: the
// Shedder owns exactly one and Snapshot is the seam an exporter reads. That
// differs from cache.Metrics, which is injected by its caller and therefore has
// to be public; the shape — a mutex, a map, and a copying Snapshot — is the
// same, and so is the property that matters: telemetry is never a synchronous
// dependency of the request path (04 §2.9), so recording is a lock and one add
// and cannot fail a request.
//
// Its mutex is always taken on its own, never nested inside the Shedder's, so
// the two locks have no order to get wrong.
type metrics struct {
	mu       sync.Mutex
	outcomes map[Labels]int64
}

func (m *metrics) init() {
	m.outcomes = make(map[Labels]int64, 8)
}

func (m *metrics) record(l Labels) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.outcomes[l]++
}

func (m *metrics) snapshot() map[Labels]int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[Labels]int64, len(m.outcomes))
	for k, v := range m.outcomes {
		out[k] = v
	}
	return out
}

// Snapshot is a point-in-time copy of the shedder's counters and gauges.
type Snapshot struct {
	// Outcomes counts every decision by (class, attempt, reason), including
	// admissions.
	Outcomes map[Labels]int64

	// Admitted and Shed are the roll-ups of Outcomes, carried so the common
	// dashboard query does not have to re-derive them from the label map.
	Admitted int64
	Shed     int64

	// Engaged reports whether the delay ladder is currently refusing work, and
	// EngagedFor how long the current episode has run.
	Engaged    bool
	EngagedFor time.Duration

	// Episodes counts how many times the shedder has engaged. It is the
	// flapping detector: a rising episode count with a low total shed count
	// means the thresholds are wrong, and that is a different problem from
	// sustained overload even though the shed counter looks similar.
	Episodes int64

	// Floor is the highest priority currently being shed, and Level the ladder
	// rung it came from. Floor is the single number that answers "whom are we
	// refusing right now?" without waiting for the next counter scrape.
	Floor Priority
	Level int

	// InFlight and HighWaterInFlight describe the concurrency gauge. The high
	// water mark is what sizes MaxInFlight for a deployment that has not set
	// one yet.
	InFlight          int
	HighWaterInFlight int
	MaxInFlight       int

	// StandingDelay is the current load signal, and TargetDelay the threshold
	// it is judged against. Exporting both means a dashboard shows the ratio
	// that drives every decision here rather than a bare number whose
	// significance lives in a config file.
	StandingDelay time.Duration
	TargetDelay   time.Duration

	// DelaySamples counts accept-to-start observations taken. Zero with a
	// non-zero Admitted count means no caller is setting Request.EnqueuedAt, so
	// the delay ladder is inert — the one misconfiguration that makes this
	// package silently do nothing.
	DelaySamples int64
}

// Snapshot copies the current counters and gauges.
//
// It rolls the load signal's window forward as a side effect, for the reason
// loadSignal.roll gives: an idle process's standing delay must decay on its own
// rather than waiting for an arrival, or the reported signal is stale exactly
// when traffic has stopped.
func (s *Shedder) Snapshot() Snapshot {
	now := s.now()

	s.mu.Lock()
	reading := s.signal.reading(now)
	snap := Snapshot{
		Engaged:           s.engaged,
		Episodes:          s.episodes,
		Floor:             s.floor,
		Level:             s.level,
		InFlight:          reading.InFlight,
		HighWaterInFlight: s.signal.highWater,
		MaxInFlight:       s.policy.MaxInFlight,
		StandingDelay:     reading.StandingDelay,
		TargetDelay:       s.policy.TargetDelay,
		DelaySamples:      reading.Samples,
	}
	if s.engaged {
		snap.EngagedFor = now.Sub(s.since)
	}
	s.mu.Unlock()

	snap.Outcomes = s.metrics.snapshot()
	for labels, n := range snap.Outcomes {
		if labels.Reason == ReasonAdmitted {
			snap.Admitted += n
		} else {
			snap.Shed += n
		}
	}
	return snap
}

// The roll-ups below take a pointer receiver only because a Snapshot is a wide
// value and copying it per call is waste with no upside; they never mutate it.

// ShedByReason rolls the outcome counter up by reason.
func (s *Snapshot) ShedByReason() map[Reason]int64 {
	out := make(map[Reason]int64, 2)
	for labels, n := range s.Outcomes {
		if labels.Reason != ReasonAdmitted {
			out[labels.Reason] += n
		}
	}
	return out
}

// ShedByClass rolls the outcome counter up by workload class — the "whom?"
// question in its shortest form.
func (s *Snapshot) ShedByClass() map[string]int64 {
	out := make(map[string]int64, 4)
	for labels, n := range s.Outcomes {
		if labels.Reason != ReasonAdmitted {
			out[labels.Class] += n
		}
	}
	return out
}

// ShedRate returns the shed fraction over all decisions, and the counts it came
// from.
//
// Continuations are in the denominator even though they can never be shed. They
// are real decisions the stage made, and excluding them would flatter the rate
// on exactly the traffic shape — long streams, many continuation checks — where
// an operator most wants to know what fraction of arriving work was refused.
func (s *Snapshot) ShedRate() (rate float64, shed, total int64) {
	total = s.Admitted + s.Shed
	if total == 0 {
		return 0, 0, 0
	}
	// A ratio is not money; float64 is correct here.
	return float64(s.Shed) / float64(total), s.Shed, total
}
