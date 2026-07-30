package reliability

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Basic admission shedding.
//
// Phase 7 owns the full load-shedding story (queue-depth signals, latency-based
// shedding, priority classes derived from policy). What is here is the minimum that
// makes the reliability layer coherent, and it is deliberately minimal rather than
// a partial version of the later design.
//
// # Why any shedding belongs in THIS phase at all
//
// The rest of this package spends the gateway's own resources to survive provider
// trouble: retries hold connections longer, failover holds them across two
// providers, and a Half-Open probe deliberately sends a request to a target we
// expect to be slow. Every one of those makes a request occupy the gateway for
// longer than the happy path does, which means the same provider degradation that
// the breaker is absorbing also inflates gateway-side concurrency. A reliability
// layer with no admission bound converts a provider's slow failure into the
// gateway's own resource exhaustion — the inward spread 12 §1 describes, arriving
// through the very mechanism meant to prevent it.
//
// # Why retry traffic is shed first
//
// The one non-obvious property here: under overload, SECONDARY work — a retry, a
// failover to a second candidate, a half-open probe — is shed before fresh inbound
// work. That ordering is the whole point. Shedding fresh requests while still
// admitting retries would preserve exactly the amplification the phase exists to
// prevent: the gateway would keep multiplying load on a struggling fleet while
// turning away the callers it is supposed to serve. A retry is, by construction, a
// second chance at a request that has already had one; a fresh request has had none.

// Priority is the admission class of one unit of work.
type Priority string

const (
	// PriorityPrimary is fresh inbound work: a request's first attempt.
	PriorityPrimary Priority = "primary"

	// PrioritySecondary is work that exists only because something already failed:
	// a retry, a failover attempt, a half-open probe.
	PrioritySecondary Priority = "secondary"
)

// ShedConfig configures admission control.
type ShedConfig struct {
	// MaxInFlight bounds concurrent in-gateway work. Zero disables shedding, which
	// is a legitimate setting for a deployment that bounds concurrency at a load
	// balancer instead — but it must be a choice, not a default nobody noticed.
	MaxInFlight int `yaml:"max_in_flight"`

	// SecondaryPercent is the share of MaxInFlight that secondary work may occupy.
	// Above it, retries and probes are refused while fresh requests are still
	// admitted. 100 disables the distinction.
	SecondaryPercent int `yaml:"secondary_percent"`

	// RetryAfter is the backoff hint returned to a shed caller. It is a real number
	// rather than absent because a shed caller with no hint retries immediately, and
	// a fleet of callers retrying immediately into an overloaded gateway is the
	// retry storm relocated one hop inward.
	RetryAfter time.Duration `yaml:"retry_after"`
}

func (c ShedConfig) withDefaults() ShedConfig {
	if c.SecondaryPercent <= 0 || c.SecondaryPercent > 100 {
		c.SecondaryPercent = 50
	}
	if c.RetryAfter <= 0 {
		c.RetryAfter = time.Second
	}
	return c
}

// ShedEvent is one rejection, for telemetry.
type ShedEvent struct {
	Priority Priority
	InFlight int
	Limit    int
}

// ShedStats are the admission counters.
type ShedStats struct {
	InFlight          int
	Limit             int
	Admitted          int64
	ShedPrimary       int64
	ShedSecondary     int64
	HighWaterInFlight int
}

// Shedder is the gateway's admission bound.
type Shedder struct {
	cfg   ShedConfig
	hooks Hooks

	mu        sync.Mutex
	inFlight  int
	secondary int
	highWater int

	admitted      atomic.Int64
	shedPrimary   atomic.Int64
	shedSecondary atomic.Int64
}

// NewShedder builds an admission controller.
func NewShedder(cfg ShedConfig, hooks Hooks) *Shedder {
	return &Shedder{cfg: cfg.withDefaults(), hooks: hooks}
}

// Admit reserves a slot, returning the release func that gives it back.
//
// The release func is returned rather than exposing a separate Release method so the
// caller can `defer` it at the point of admission. An in-flight gauge whose
// decrement lives somewhere else in the function is a gauge that leaks on the error
// path, and a leaked gauge slowly sheds everything.
func (s *Shedder) Admit(p Priority) (release func(), err *canonical.Error) {
	if s.cfg.MaxInFlight <= 0 {
		s.admitted.Add(1)
		return func() {}, nil
	}

	s.mu.Lock()
	limit := s.cfg.MaxInFlight
	if p == PrioritySecondary {
		limit = s.cfg.MaxInFlight * s.cfg.SecondaryPercent / 100
		if limit < 1 {
			limit = 1
		}
		if s.secondary >= limit {
			inFlight := s.inFlight
			s.mu.Unlock()
			s.shedSecondary.Add(1)
			s.hooks.onShed(ShedEvent{Priority: p, InFlight: inFlight, Limit: limit})
			return nil, s.err()
		}
	}
	if s.inFlight >= s.cfg.MaxInFlight {
		inFlight := s.inFlight
		s.mu.Unlock()
		if p == PrioritySecondary {
			s.shedSecondary.Add(1)
		} else {
			s.shedPrimary.Add(1)
		}
		s.hooks.onShed(ShedEvent{Priority: p, InFlight: inFlight, Limit: limit})
		return nil, s.err()
	}

	s.inFlight++
	if p == PrioritySecondary {
		s.secondary++
	}
	if s.inFlight > s.highWater {
		s.highWater = s.inFlight
	}
	s.mu.Unlock()
	s.admitted.Add(1)

	var once sync.Once
	return func() {
		once.Do(func() {
			s.mu.Lock()
			if s.inFlight > 0 {
				s.inFlight--
			}
			if p == PrioritySecondary && s.secondary > 0 {
				s.secondary--
			}
			s.mu.Unlock()
		})
	}, nil
}

// err is the normalized rejection.
//
// It is CodeProviderUnavailable — 503 with a Retry-After — rather than a distinct
// overload code, for two reasons. First, the taxonomy has no overload class, and
// Code is a CLOSED enumeration (05 §8.2) whose growth is a breaking change.
// Second, and more importantly, 05 §8.3's own rule is to distinguish only what
// changes the caller's ACTION: shedding and provider-unavailable both mean "back off
// and come back", so a separate code would partition the taxonomy without changing
// anyone's behavior. The message names the gateway so an operator reading a log can
// tell the two apart, which is where the distinction actually matters.
func (s *Shedder) err() *canonical.Error {
	return canonical.Newf(canonical.CodeProviderUnavailable,
		"the gateway is shedding load to protect in-flight requests").
		WithRetryAfter(int(s.cfg.RetryAfter.Milliseconds()))
}

// Stats snapshots the counters.
func (s *Shedder) Stats() ShedStats {
	s.mu.Lock()
	inFlight, high := s.inFlight, s.highWater
	s.mu.Unlock()
	return ShedStats{
		InFlight:          inFlight,
		Limit:             s.cfg.MaxInFlight,
		Admitted:          s.admitted.Load(),
		ShedPrimary:       s.shedPrimary.Load(),
		ShedSecondary:     s.shedSecondary.Load(),
		HighWaterInFlight: high,
	}
}

func (h Hooks) onShed(e ShedEvent) {
	if h.OnShed != nil {
		h.OnShed(e)
	}
}
