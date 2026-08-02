package routing

import "github.com/PrasanBora/llm-inference-gateway/internal/canonical"

// Router is the request path's handle on routing: a hot-swappable compiled
// policy plus the signal sources to read it against.
//
// It exists so the pipeline holds ONE object rather than four, and so the
// hot-reload seam lives here instead of at every call site. A stage that had to
// assemble a Compiled, a Signals, and a Strategies per request would be a stage
// where a reload could be observed half-applied — the exact failure Holder's
// atomic swap is designed to make unexpressible.
//
// Signals and Strategies are fixed for the process lifetime while the POLICY is
// not, and that asymmetry is real rather than an oversight: a policy document is
// operator-edited config (ADR-0008), while a signal source is a wired dependency
// that changes only when the process restarts. Making the mutable half a Holder
// and the stable half a plain field says which is which.
type Router struct {
	policy     *Holder
	signals    Signals
	strategies *Strategies
}

// NewRouter binds a policy holder to its signal sources.
//
// A nil Strategies uses the built-ins. Every Signals field is optional; see
// Signals on why an absent source degrades toward keeping traffic flowing and
// never toward admitting something a present source would have excluded.
func NewRouter(policy *Holder, sig Signals, strategies *Strategies) *Router {
	if strategies == nil {
		strategies = DefaultStrategies()
	}
	return &Router{policy: policy, signals: sig, strategies: strategies}
}

// Route produces the plan for one request against the currently active policy.
//
// The policy pointer is loaded ONCE here and used for the whole decision. A
// reload that lands mid-decision therefore affects the next request, never this
// one: a plan half-built from two policy revisions would be a plan no version
// number could explain.
func (r *Router) Route(in Request) (*Decision, error) {
	if r == nil || r.policy == nil {
		return nil, canonical.Newf(canonical.CodeInternal, "routing: no policy loaded")
	}
	return Route(r.policy.Load(), r.signals, r.strategies, in)
}

// Signals exposes the wired sources, so a readiness probe can report which of
// them a deployment actually has. A gateway routing on no health signal is
// working as designed and is still worth saying out loud.
func (r *Router) Signals() Signals { return r.signals }

// Store swaps in a newly compiled policy (ADR-0008's hot reload).
//
// Compile is the validation seam and it runs BEFORE this: an invalid document
// is rejected wholesale and never reaches a Holder, so the router keeps serving
// last-known-good rather than partially applying a broken edit (08 §4.3).
func (r *Router) Store(c *Compiled) {
	if r != nil && r.policy != nil && c != nil {
		r.policy.Store(c)
	}
}
