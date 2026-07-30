package degrade

import (
	"strings"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Recorder turns a rung being taken into a canonical.Degradation and updates
// process health in the same call.
//
// The two are one operation on purpose. They are the same event seen from two
// distances — "this request was served under a stale snapshot" and "the config
// store is unreachable" — and letting a caller do one without the other produces
// the two failure modes that make a degradation ladder untrustworthy: a request
// marked degraded while /health/ready reports ok, or a red readiness surface with
// no request that can show what it cost.
//
// Recorder does not touch gateway.Ctx. It returns the value and the caller
// appends it (Ctx.RecordDegradation, or the Degradations field of a limiter
// decision), because internal/gateway owns the request-context seam and a
// package that reached into it would make the pipeline depend on the ladder in
// the direction that creates a cycle.
type Recorder struct {
	ladder *Ladder
	health *Health
}

// NewRecorder builds a Recorder. A nil Health mints degradations without
// tracking process health — correct for a unit test, wrong for the running
// gateway, where an unreported outage is an outage nobody is paged for.
func NewRecorder(l *Ladder, h *Health) *Recorder {
	if l == nil {
		if h != nil {
			l = h.Ladder()
		} else {
			l = NewLadder()
		}
	}
	return &Recorder{ladder: l, health: h}
}

// Take records that dep failed, the rung's posture was applied to this request,
// and returns the per-request observable (04 §3, §9).
//
// detail is appended to the reason as free text; callers pass the same
// key=value shape the limiter already uses so a degradation reason is greppable
// across packages rather than prose in one and fields in another.
//
// The second return value reports whether dep is on the ladder. An off-ladder
// dependency yields a zero Degradation and false rather than a synthesized
// record, so a caller cannot accidentally publish a degradation for a failure
// mode 04 §9 never specified a posture for.
func (r *Recorder) Take(dep Dependency, class Class, detail string) (canonical.Degradation, bool) {
	rung, ok := r.ladder.Rung(dep, class)
	if !ok {
		return canonical.Degradation{}, false
	}
	if r.health != nil {
		r.health.MarkDegraded(dep, class, detail)
	}
	return canonical.Degradation{
		Stage:  rung.Stage,
		Kind:   rung.Kind,
		Reason: reason(rung, detail),
	}, true
}

// Recovered clears a rung. It mints nothing: recovery is not something that
// happened to a request, so it has no per-request observable.
func (r *Recorder) Recovered(dep Dependency, class Class) {
	if r.health != nil {
		r.health.MarkHealthy(dep, class)
	}
}

// Blocked records that this instance cannot serve (StateBlocked) and returns the
// observable for the attempt that discovered it.
//
// The degradation is returned even though a blocked instance serves no requests,
// because the discovery itself is worth a record: 04 §6.3's cold-start refusal is
// the one rung whose whole purpose is to be visible at startup, and a silent
// refusal to start is indistinguishable from a crash.
func (r *Recorder) Blocked(dep Dependency, class Class, detail string) (canonical.Degradation, bool) {
	rung, ok := r.ladder.Rung(dep, class)
	if !ok {
		return canonical.Degradation{}, false
	}
	if r.health != nil {
		r.health.MarkBlocked(dep, class, detail)
	}
	return canonical.Degradation{
		Stage:  rung.Stage,
		Kind:   rung.Kind,
		Reason: reason(rung, "blocked "+detail),
	}, true
}

// reason composes the degradation reason: the posture, the doc clause that chose
// it, then the caller's detail.
//
// The section reference is in the reason rather than only in the code because the
// reason is what reaches a log aggregator, and "posture=closed 04 §9.5" lets
// whoever finds it at 3am read the argument for the rejection instead of
// guessing whether it was a bug.
func reason(rung Rung, detail string) string {
	var b strings.Builder
	b.WriteString("posture=")
	b.WriteString(string(rung.Posture))
	b.WriteByte(' ')
	b.WriteString(rung.Section)
	if rung.Class != ClassNone {
		b.WriteString(" class=")
		b.WriteString(string(rung.Class))
	}
	if detail != "" {
		b.WriteByte(' ')
		b.WriteString(detail)
	}
	return b.String()
}
