package degrade

import (
	"fmt"
	"sync"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// The status vocabulary of canonical.HealthResponse (05 §4.4). Named here rather
// than spelled inline because /health/ready's contract is what an orchestrator's
// probe and an alert rule are both written against, and a fourth value invented at
// one call site would be a silent contract change.
const (
	// StatusOK means no rung is in effect.
	StatusOK = "ok"

	// StatusDegraded means at least one rung's posture is active and the instance
	// is still serving. It is deliberately NOT a readiness failure.
	StatusDegraded = "degraded"

	// StatusUnavailable means a rung is blocked and this instance must not serve.
	StatusUnavailable = "unavailable"
)

// State is a rung's current condition.
type State string

const (
	// StateHealthy means the dependency is answering and its rung is not in
	// effect.
	StateHealthy State = "healthy"

	// StateDegraded means the rung's posture is active and the instance is still
	// serving. Every posture in 04 §9 reaches this state, including the
	// fail-closed ones: a fail-closed rung rejects the AFFECTED work (calls to
	// one provider, requests against one ceiling), not all of it.
	StateDegraded State = "degraded"

	// StateBlocked means this instance has no safe way to serve at all and must
	// not take traffic.
	//
	// Exactly one condition in 04 §9 reaches it: the cold-start asymmetry of
	// §6.3 / §9.2, where an instance that has NEVER loaded config has no policy
	// to serve under. Everything else is scoped. Marking a scoped failure as
	// blocked would take the instance out of service for a degradation it was
	// designed to survive — turning a per-provider secrets outage into a fleet
	// outage, which is the precise mistake the ladder exists to prevent.
	StateBlocked State = "blocked"
)

// Condition is one rung's live status.
type Condition struct {
	Rung   Rung
	State  State
	Reason string

	// Since is when the rung entered its current non-healthy state. It is the
	// basis of 04 §9.2's staleness metric — "the config store is unreachable" is
	// not actionable, "it has been unreachable for 40 minutes" is.
	Since time.Time

	// Count is how many times the rung has been entered since process start,
	// which distinguishes a flapping dependency from a sustained outage. Two
	// conditions with identical State and Since tell an operator nothing about
	// which of those they have.
	Count int64
}

// Report is a point-in-time view of the whole ladder, shaped for /health/ready.
type Report struct {
	// Status uses canonical.HealthResponse's vocabulary: ok | degraded |
	// unavailable.
	Status string

	// Ready is false only when a rung is blocked. It is a separate field from
	// Status because "degraded" must NOT fail readiness: a gateway that removes
	// itself from the load balancer because its cache is down has converted a
	// cost regression into an outage.
	Ready bool

	// Conditions covers every rung, healthy ones included, in ladder order. The
	// healthy rungs are the more useful half during an incident — they are how an
	// on-call reader rules a dependency out.
	Conditions []Condition

	// At is when the report was taken.
	At time.Time
}

// Health tracks each rung's live state.
//
// It is process-wide and outlives any request, which is what distinguishes it
// from the per-request degradation record: ctx.degradations answers "what
// happened to THIS request", Health answers "what is wrong right now". Both are
// needed and neither substitutes — a readiness endpoint cannot read request
// contexts, and a request's record cannot say how long the outage has run.
type Health struct {
	ladder *Ladder
	now    func() time.Time

	mu    sync.Mutex
	state map[rungKey]*Condition
}

// NewHealth builds a Health over a ladder. A nil clock uses time.Now.
func NewHealth(l *Ladder, now func() time.Time) *Health {
	if l == nil {
		l = NewLadder()
	}
	if now == nil {
		now = time.Now
	}
	return &Health{ladder: l, now: now, state: make(map[rungKey]*Condition)}
}

// Ladder returns the ladder this Health reports against.
func (h *Health) Ladder() *Ladder { return h.ladder }

// MarkDegraded records that dep has failed and its rung's posture is now in
// effect.
//
// Repeated calls while already degraded refresh the reason but NOT Since, so the
// outage duration keeps growing across a poll loop that reports the same failure
// every few seconds. Resetting Since on each report would make a long outage
// permanently look like a fresh one, which is the failure mode that lets a
// config store be unreachable for an hour without anyone noticing.
func (h *Health) MarkDegraded(dep Dependency, class Class, reason string) {
	h.mark(dep, class, StateDegraded, reason)
}

// MarkBlocked records that this instance cannot serve. See StateBlocked: 04 §6.3
// cold start is the only condition the design puts here.
func (h *Health) MarkBlocked(dep Dependency, class Class, reason string) {
	h.mark(dep, class, StateBlocked, reason)
}

// MarkHealthy clears a rung.
//
// One success clears it, matching limiter.Guard.MarkHealthy: requiring a streak
// of successes before leaving degraded mode keeps the instance in a degraded
// posture after the dependency has recovered, which extends the dependency's
// outage with one of the gateway's own making.
func (h *Health) MarkHealthy(dep Dependency, class Class) {
	key := rungKey{dep, class}
	h.mu.Lock()
	defer h.mu.Unlock()
	if c, ok := h.state[key]; ok {
		c.State = StateHealthy
		c.Reason = ""
		c.Since = time.Time{}
	}
}

func (h *Health) mark(dep Dependency, class Class, state State, reason string) {
	rung, ok := h.ladder.Rung(dep, class)
	if !ok {
		// A dependency off the ladder is dropped rather than recorded under a
		// synthetic rung. 04 §9 is the complete list of failure domains the
		// design has postures for; admitting an unknown one here would report a
		// degradation whose behavior nobody specified, and the caller would read
		// the report as evidence the case is handled.
		return
	}

	key := rungKey{dep, class}
	h.mu.Lock()
	defer h.mu.Unlock()

	c, exists := h.state[key]
	if !exists {
		c = &Condition{Rung: rung}
		h.state[key] = c
	}
	if c.State != state {
		c.Since = h.now()
		c.Count++
	}
	c.State = state
	c.Reason = reason
}

// Report snapshots every rung.
func (h *Health) Report() Report {
	now := h.now()

	h.mu.Lock()
	live := make(map[rungKey]Condition, len(h.state))
	for k, c := range h.state {
		live[k] = *c
	}
	h.mu.Unlock()

	rungs := h.ladder.Rungs()
	sortRungs(rungs)

	rep := Report{Status: StatusOK, Ready: true, At: now, Conditions: make([]Condition, 0, len(rungs))}
	for _, r := range rungs {
		c, ok := live[rungKey{r.Dep, r.Class}]
		if !ok {
			c = Condition{Rung: r, State: StateHealthy}
		}
		switch c.State {
		case StateBlocked:
			// Blocked outranks degraded: a report where anything is blocked is
			// unavailable, however many other rungs are merely degraded.
			rep.Ready = false
			rep.Status = StatusUnavailable
		case StateDegraded:
			if rep.Status == StatusOK {
				rep.Status = StatusDegraded
			}
		case StateHealthy:
		}
		rep.Conditions = append(rep.Conditions, c)
	}
	return rep
}

// Checks renders the report as canonical.HealthResponse.Checks.
//
// Every rung appears, healthy ones as "ok", because 16-roadmap §11 asks for a
// readiness surface covering every failure mode — a body that lists only the
// broken things cannot tell "the cache is fine" from "nobody checks the cache".
func (r Report) Checks() map[string]string {
	out := make(map[string]string, len(r.Conditions))
	for _, c := range r.Conditions {
		out[checkKey(c.Rung)] = c.describe(r.At)
	}
	return out
}

// Degradations renders the currently-degraded rungs as canonical.Degradation
// values, for the Degradations field of a health response.
//
// The per-request path does not use this — a request records the rungs IT took
// via Recorder, not every rung the process currently has trouble with. Reporting
// the process-wide set on a request would attribute to it degradations it never
// experienced.
func (r Report) Degradations() []canonical.Degradation {
	var out []canonical.Degradation
	for _, c := range r.Conditions {
		if c.State == StateHealthy {
			continue
		}
		out = append(out, canonical.Degradation{
			Stage:  c.Rung.Stage,
			Kind:   c.Rung.Kind,
			Reason: c.describe(r.At),
		})
	}
	return out
}

// Degraded returns the non-healthy conditions in ladder order — the answer to
// "which rungs are currently degraded".
func (r Report) Degraded() []Condition {
	var out []Condition
	for _, c := range r.Conditions {
		if c.State != StateHealthy {
			out = append(out, c)
		}
	}
	return out
}

// checkKey names a rung in the readiness body. The limiter's two rungs are
// qualified by class so ADR-0013's split is visible there rather than collapsed
// into one line that could only report half of it.
func checkKey(r Rung) string {
	if r.Class == ClassNone {
		return string(r.Dep)
	}
	return string(r.Dep) + "/" + string(r.Class)
}

// describe renders one condition as a single human-readable line, including the
// posture in effect and how long it has been. An on-call reader gets the
// behavior and its duration without cross-referencing 04 §9.
func (c Condition) describe(now time.Time) string {
	if c.State == StateHealthy {
		return StatusOK
	}
	line := fmt.Sprintf("%s: posture=%s (%s)", c.State, c.Rung.Posture, c.Rung.Behavior)
	if !c.Since.IsZero() {
		line += fmt.Sprintf(" for=%s", now.Sub(c.Since).Round(time.Second))
	}
	if c.Reason != "" {
		line += " reason=" + c.Reason
	}
	return line
}
