package shed

import (
	"fmt"
	"time"
)

// defaultClasses is the built-in value ordering over internal/classify's
// vocabulary.
//
// It is shared and never mutated — withDefaults installs it by reference and
// rankOf only reads — so a deployment that configures nothing still gets a
// coherent order rather than a flat one in which shedding picks at random.
//
// An operator-supplied table REPLACES this one rather than merging with it.
// Merging would leave "batch" carrying a rank the operator never wrote and
// cannot see in their config file, and a priority order that is not fully
// visible in the config is a priority order nobody can predict during an
// incident.
var defaultClasses = map[string]int{
	"batch":       0,
	"":            1,
	"interactive": 2,
}

// Policy configures the shedder.
//
// Every duration here has a derivation rather than a chosen value, and the
// derivations are in signal.go (the two delay thresholds), priority.go (the
// ladder), and on the fields below. A load shedder tuned by feel is a load
// shedder nobody will leave enabled, because the first time it fires nobody can
// say whether it was right.
type Policy struct {
	// TargetDelay is the standing accept-to-start delay above which the process
	// is judged not to be keeping up. Default 5ms, from NFR-LAT-001's p99
	// budget less 04 §8.2's per-stage work (signal.go).
	TargetDelay time.Duration `yaml:"target_delay"`

	// ClearDelay is the standing delay below which shedding may stop. It must
	// be strictly below TargetDelay — that gap IS the hysteresis, and a policy
	// that sets them equal has written a single threshold with extra words.
	// Default 2ms, inside NFR-LAT-001's p50 promise.
	ClearDelay time.Duration `yaml:"clear_delay"`

	// Interval is the window the standing delay is minimised over, and also the
	// rate at which the shed floor is allowed to relax. Default 100ms: long
	// enough that a healthy queue has a chance to drain inside it (which is the
	// whole discriminating power of the minimum), short enough that engaging
	// costs a fraction of one request's provider round trip.
	Interval time.Duration `yaml:"interval"`

	// MinEngaged is the minimum time the shedder stays engaged once it has
	// engaged, whatever the signal does. Default 1s.
	//
	// It is the second half of the hysteresis and it exists because the signal
	// improves BECAUSE of the shedding: without a dwell, the first clear reading
	// after engagement is not evidence of recovery, it is evidence that the
	// shedder works.
	MinEngaged time.Duration `yaml:"min_engaged"`

	// MaxInFlight caps outstanding work regardless of the delay signal. Zero
	// disables the ceiling, which is legitimate for a deployment that bounds
	// concurrency at a load balancer or a worker pool — but it must be a choice
	// somebody made, not a default nobody noticed, which is why it is not
	// defaulted to a number this package would have to invent. What the ceiling
	// catches that the delay cannot is argued in signal.go.
	MaxInFlight int `yaml:"max_in_flight"`

	// RetryAfter is the base backoff hint returned to a shed caller, scaled by
	// the ladder rung (priority.go). Default 2s, chosen against MinEngaged: the
	// retry policy of 11 §7.2 applies equal jitter over [d/2, d], so a 2s hint
	// brings a caller back at 1–2s — at or after the earliest instant the
	// shedder could have disengaged, rather than into the middle of the episode
	// that just refused them.
	RetryAfter time.Duration `yaml:"retry_after"`

	// MaxRetryAfter caps the scaled hint. Default 10s: past roughly that, the
	// caller's own deadline (04 §4.5) has usually expired, so a longer hint is
	// advice nobody is still around to take.
	MaxRetryAfter time.Duration `yaml:"max_retry_after"`

	// Classes maps a workload class from internal/classify to its value rank.
	// Higher survives longer. The empty key is both classify's "no rule
	// matched" verdict and the fallback for any class this table does not name
	// (priority.go).
	Classes map[string]int `yaml:"classes"`
}

func (p Policy) withDefaults() Policy {
	if p.TargetDelay <= 0 {
		p.TargetDelay = 5 * time.Millisecond
	}
	if p.ClearDelay <= 0 {
		p.ClearDelay = 2 * time.Millisecond
	}
	if p.Interval <= 0 {
		p.Interval = 100 * time.Millisecond
	}
	if p.MinEngaged <= 0 {
		p.MinEngaged = time.Second
	}
	if p.RetryAfter <= 0 {
		p.RetryAfter = 2 * time.Second
	}
	if p.MaxRetryAfter <= 0 {
		p.MaxRetryAfter = 10 * time.Second
	}
	if len(p.Classes) == 0 {
		p.Classes = defaultClasses
	}
	return p
}

// Validate rejects a policy that cannot do what it appears to say.
//
// It checks the EFFECTIVE policy — defaults applied — because the mistakes that
// matter are relational. A config that leaves TargetDelay unset and sets
// ClearDelay to 8ms is inconsistent only once the 5ms default is in place, and
// validating the raw struct would pass it and then flap in production.
func (p Policy) Validate() error {
	for _, f := range []struct {
		name string
		val  time.Duration
	}{
		{"target_delay", p.TargetDelay},
		{"clear_delay", p.ClearDelay},
		{"interval", p.Interval},
		{"min_engaged", p.MinEngaged},
		{"retry_after", p.RetryAfter},
		{"max_retry_after", p.MaxRetryAfter},
	} {
		if f.val < 0 {
			return fmt.Errorf("shed: %s is %s; a negative duration would be silently replaced by the default", f.name, f.val)
		}
	}
	if p.MaxInFlight < 0 {
		return fmt.Errorf("shed: max_in_flight is %d; use 0 to disable the ceiling", p.MaxInFlight)
	}

	eff := p.withDefaults()
	if eff.ClearDelay >= eff.TargetDelay {
		return fmt.Errorf("shed: clear_delay (%s) must be strictly below target_delay (%s); "+
			"equal thresholds are a single threshold and will flap at the boundary", eff.ClearDelay, eff.TargetDelay)
	}
	if eff.MaxRetryAfter < eff.RetryAfter {
		return fmt.Errorf("shed: max_retry_after (%s) is below retry_after (%s), which would cap the hint "+
			"below its own base", eff.MaxRetryAfter, eff.RetryAfter)
	}
	for class, rank := range eff.Classes {
		if rank < 0 || rank > maxRank {
			return fmt.Errorf("shed: class %q has rank %d; ranks must be within [0, %d] so the packed "+
				"priority stays below the never-shed sentinel", class, rank, maxRank)
		}
	}
	return nil
}
