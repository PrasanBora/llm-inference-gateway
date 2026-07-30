// Package reliability executes the router's ordered candidate list.
//
// It is the layer 11-failover §1 specifies: it turns one canonical request plus an
// ordered list of capable, eligible targets into either one canonical response or
// one clean, normalized failure, surviving the failure or degradation of individual
// candidates along the way. The defining requirement from README goal G3 is that
// this happens BELOW THE SEAM — the caller sent one request and expects one
// response, and if three providers had to be tried, that is the gateway's business.
//
// # The division of responsibility, because blurring it is the characteristic bug
//
// 11 §3 assigns three components three jobs, and the most common failure when they
// blur is DOUBLE-COUNTING: the breaker records a failure, the retry loop records
// the same failure, and one network round-trip consumes two units of attempt
// budget — or a provider is tripped open by attempts that were this layer's own
// retries. The boundary this package holds:
//
//   - Routing (08) chooses WHICH targets and in what order. It makes no network
//     calls. This package never improvises a target outside its list (11 §11.2),
//     because the list is what guarantees every candidate is CAPABLE, and a
//     failover to an incapable model returns a confidently wrong answer — worse,
//     for infrastructure, than an error.
//   - This package executes the list: retry, per-attempt timeout, failover, and the
//     one absolute deadline that bounds all of it.
//   - The circuit breaker (12) holds health. This package READS it as a gate and
//     REPORTS exactly one outcome per network attempt. It never maintains a
//     parallel health view (11 §10).
//
// # What the naive version of each primitive does instead
//
// Every primitive here has a plausible-looking version that AMPLIFIES the outage it
// is reacting to, and the correct version differs from it by one property:
//
//   - Retry without a bound multiplies load by a factor nobody chose. The bound is
//     BudgetConfig.MaxAttempts, capping one request's cost multiplier at a small
//     constant (11 §6.1).
//   - Backoff without jitter time-shifts the herd instead of dispersing it
//     (11 §7.2, retry.go).
//   - Failover without classification pays a fresh provider to reproduce the same
//     400 (11 §4, the decision table below).
//   - Per-hop timeouts turn a 2-second promise into a 20-second wait by trying ten
//     candidates serially (ADR-0012, deadline.go).
//   - A retry loop with no breaker is the retry storm itself: every request
//     independently decides to try again and nobody counts the aggregate
//     (12 §1.1, breaker.go).
//   - Transparent failover mid-stream splices two different generations into one
//     incoherent answer (10 §7, stream.go).
package reliability

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// StageName is the pipeline stage these records are attributed to.
//
// It duplicates gateway.StageProvider rather than importing it: the gateway
// imports this package to build its provider stage, so importing back would be a
// cycle. The two must agree, and one duplicated constant is the price of this
// package staying independently testable — the same trade limiter.StageName makes.
const StageName = "provider"

// Key identifies one breaker target and one routing candidate.
//
// It is deliberately the SAME tuple routing uses to name a candidate (12 §4.1).
// The breaker's granularity must equal routing's granularity: if it were coarser
// the breaker would trip a unit routing cannot avoid, and if it were finer routing
// would select a unit the breaker cannot assess.
type Key struct {
	Provider string
	Model    string
	Region   string
}

// String renders the key for use as a store key and a telemetry dimension.
func (k Key) String() string {
	if k.Region == "" {
		return k.Provider + ":" + k.Model
	}
	return k.Provider + ":" + k.Model + "@" + k.Region
}

// ParseKey reverses String, for reading a key back off the shared store.
func ParseKey(s string) (Key, bool) {
	var k Key
	if at := strings.LastIndex(s, "@"); at >= 0 {
		k.Region = s[at+1:]
		s = s[:at]
	}
	colon := strings.Index(s, ":")
	if colon < 0 {
		return Key{}, false
	}
	k.Provider, k.Model = s[:colon], s[colon+1:]
	if k.Provider == "" || k.Model == "" {
		return Key{}, false
	}
	return k, true
}

func parseKey(s string) (Key, bool) { return ParseKey(s) }

// Candidate is one entry on the router's ordered plan (11 §1).
type Candidate struct {
	Provider string
	Model    string
	Region   string

	// CostRank orders candidates by price, cheapest first, for the ONE failover
	// decision that must consult cost: budget-exceeded (11 §4.2). Zero means
	// UNKNOWN, and unknown is treated as "not provably cheaper", so the layer fails
	// fast rather than risk converting a budget-protection event into a budget
	// overrun by failing over to a pricier target.
	CostRank int

	// Reason is routing's explanation of this candidate's position, carried into
	// telemetry unchanged (08 §10).
	Reason string
}

// Key returns the candidate's breaker key.
func (c Candidate) Key() Key { return Key{Provider: c.Provider, Model: c.Model, Region: c.Region} }

// Target returns the concrete triple to hand an adapter.
func (c Candidate) Target() provider.Target {
	return provider.Target{Provider: c.Provider, Model: c.Model, Region: c.Region}
}

// action is what the decision table of 11 §4.1 permits for one classified failure.
type action struct {
	// RetrySameTarget: is another attempt against THIS candidate appropriate.
	RetrySameTarget bool

	// FailOver: is advancing to the next candidate appropriate.
	FailOver bool

	// RequiresCheaper restricts failover to a provably cheaper candidate. Only the
	// budget-exceeded row sets it.
	RequiresCheaper bool

	// HonorRetryAfterWhenLast permits one retry of the current target, spaced by
	// the provider's own Retry-After, when no further candidate exists. 11 §4.2
	// names this the only correct action for a provider 429 with nowhere else to go:
	// retrying the same saturated target SOONER just deepens the saturation, but
	// retrying it at the time the provider asked for is exactly right.
	HonorRetryAfterWhenLast bool
}

// decide is the failover decision table (11 §4.1), keyed on the normalized error
// class and NEVER on a raw provider error string.
//
// Normalization is what makes a rule like "a 429 means back off" expressible once
// instead of once per provider's idiosyncratic error shape, and it is why 11 §4
// says the quality of failover is capped by the quality of classification.
//
// Two rows are worth reading twice, because getting them wrong is actively harmful
// rather than merely suboptimal:
//
//   - INVALID REQUEST does not retry and does not fail over. Failing over a
//     malformed request tries the identical bad request against a fresh provider,
//     which returns the identical 400 after you have paid the round-trip and
//     possibly the input tokens. You spent money and time to reproduce the error
//     the caller was always going to get.
//   - CONTENT FILTERED does not fail over. A refusal is a decision, not a failure,
//     and shopping it to a more permissive provider is a policy and safety hole
//     dressed up as resilience.
func decide(e *canonical.Error) action {
	if e == nil {
		return action{}
	}

	var a action
	switch e.Code {
	case canonical.CodeProviderUnavailable:
		// The canonical retry-and-then-fail-over case: a 5xx, a connection reset, a
		// refused connection, or an open circuit — 05 §8.3 collapses all of them
		// into this one code because the CALLER's correct action is identical.
		//
		// The cost of that collapse lands here: 11 §4.1 distinguishes
		// transient-server (retry, then fail over) from provider-unavailable
		// (do NOT retry, fail over immediately), and the closed taxonomy cannot
		// tell them apart. This layer takes the retry-then-failover reading, which
		// is the doc's own "canonical retry/failover case", and bounds the cost of
		// being wrong with the per-candidate retry cap: at most one wasted
		// re-attempt against an unreachable host before advancing. The narrower
		// alternative — never retrying a 500 — would give up the doc's primary
		// retry case to save that one attempt.
		a = action{RetrySameTarget: true, FailOver: true}

	case canonical.CodeTimeout:
		// Retryable and failover-able, with the 11 §5.2 caveat that a LATE timeout
		// is weaker evidence for a retry than an early one; the walk applies that
		// refinement with tracker.lateTimeout.
		a = action{RetrySameTarget: true, FailOver: true}

	case canonical.CodeRateLimited:
		// The nuanced row (11 §4.2). The current target is saturated, so retrying it
		// immediately just deepens the saturation — but a DIFFERENT provider is not
		// saturated, so failing over is both correct and fast.
		a = action{FailOver: true, HonorRetryAfterWhenLast: true}

	case canonical.CodeBudgetExceeded:
		// Gateway-side budget denial. Failing over to a more expensive provider is
		// precisely wrong: it converts a budget-protection event into a budget
		// overrun. Permitted only to a cheaper-or-equal eligible candidate.
		a = action{FailOver: true, RequiresCheaper: true}

	case canonical.CodeInvalidRequest, canonical.CodeCapabilityUnsupported:
		// Deterministic: every candidate returns the same answer. Return it now.
		a = action{}

	case canonical.CodeContentFiltered:
		// A policy decision, not a failure. Failing over is safety-shopping.
		a = action{}

	case canonical.CodeUnauthenticated, canonical.CodePermissionDenied, canonical.CodeInternal:
		// An auth failure against a provider is a GATEWAY CONFIGURATION defect, not
		// a per-request condition (11 §4.1). Masking it by silently succeeding on
		// another provider's key hides a real operational bug, and retrying can lock
		// the account. Surface it. CodeInternal is here because the adapters map a
		// rejected provider credential and an unmapped upstream status into it.
		a = action{}

	default:
		// A code this table has never seen defaults to surfacing, never to spending.
		// The failure mode of the conservative default is one error the caller could
		// perhaps have been saved from; the failure mode of the other default is
		// money burned on every unknown class forever.
		a = action{}
	}

	// Retryability is gated by the taxonomy's own contract bit, which 05 §8.2 makes
	// authoritative precisely so no call site re-derives it. The table above may
	// only ever NARROW it, never widen it.
	if !retryPermitted(e) {
		a.RetrySameTarget = false
		a.HonorRetryAfterWhenLast = false
	}
	return a
}

// CompleteFunc performs one non-streaming attempt against a concrete target.
//
// The executor takes a closure rather than a provider.Registry so that this
// package has no opinion about how an adapter is resolved, and so a test can drive
// the whole walk against a fake without standing up a registry. The closure MUST
// make exactly one attempt: retry and failover are this package's job (06 §4.3).
type CompleteFunc func(ctx context.Context, target provider.Target) (*canonical.Response, error)

// OpenFunc opens one streaming attempt against a concrete target.
type OpenFunc func(ctx context.Context, target provider.Target) (provider.Stream, error)

// Plan is one request's execution plan.
type Plan struct {
	RequestID string

	// Candidates is routing's ORDERED list. The walk goes forward through it and
	// never reorders: 11 §11.2 makes "only ever fail over to a candidate on the
	// list" the discipline that keeps the capability floor intact.
	Candidates []Candidate

	Budget Budget
	Retry  RetryConfig

	// Idempotency ties every attempt of this logical request together, so
	// reserve/reconcile, metering, and cache writes converge on one identity
	// instead of one per attempt (11 §5.1).
	Idempotency IdemKey

	// ProbeEligible marks the request as safe to spend as a Half-Open trial.
	//
	// 12 §7 requires a probe be a request failover can rescue. A request that
	// cannot be safely re-attempted must not be volunteered as the one that finds
	// out whether a sick provider has recovered.
	ProbeEligible bool

	// FirstTokenTimeout bounds the pre-first-delta window of a streaming attempt
	// (10 §9). It is on the plan rather than only in config because it is the one
	// stream clock this layer enforces — the other two belong to the egress pump,
	// which is the only component positioned to terminate a stream that has already
	// delivered content.
	FirstTokenTimeout time.Duration

	// OnAttempt receives each completed network attempt as it happens, so a
	// streaming request's attempt trail lands on the request context while the
	// stream is still open rather than after it closes.
	OnAttempt func(canonical.Attempt)
}

// AttemptEvent is the per-attempt telemetry of 11 §12.2.
type AttemptEvent struct {
	RequestID      string
	Key            Key
	CandidateIndex int
	AttemptIndex   int
	Retry          int

	// Outcome is one of success, failed, skipped. "skipped" is a candidate the
	// breaker refused, which made no network call at all.
	Outcome string

	Code       canonical.Code
	Latency    time.Duration
	State      State
	Probe      bool
	GateReason GateReason
	Streaming  bool

	// RemainingBudget is the time left on the absolute deadline, so
	// "when are requests burning the budget?" is answerable (11 §12.2).
	RemainingBudget time.Duration
}

// Result is the outcome of a walk. It is populated even on failure, because the
// attempt trail is exactly what a failed request most needs to carry.
type Result struct {
	Response *canonical.Response

	// Attempts holds one record per NETWORK attempt, in order. Skipped candidates
	// are not attempts and are counted separately: 12 §9 makes an open breaker
	// invisible to the request, which just gets routed to a healthy provider.
	Attempts []canonical.Attempt

	// Skipped counts candidates the breaker refused without a network call.
	Skipped int

	// Stop records why the walk ended.
	Stop StopReason

	// Served names the target that produced the response, if any.
	Served *Key
}

// Executor is the reliability layer.
type Executor struct {
	cfg     Config
	breaker *Breaker
	hooks   Hooks
	now     func() time.Time
}

// ExecutorOption configures an Executor.
type ExecutorOption func(*Executor)

// WithExecutorClock injects the time source, so a test can assert deadline
// arithmetic without waiting out real deadlines.
func WithExecutorClock(f func() time.Time) ExecutorOption {
	return func(e *Executor) {
		if f != nil {
			e.now = f
		}
	}
}

// WithHooks attaches observability.
func WithHooks(h Hooks) ExecutorOption { return func(e *Executor) { e.hooks = h } }

// NewExecutor builds the reliability layer over a breaker.
//
// The breaker is injected rather than constructed here because its state must
// OUTLIVE any one executor and be shared with routing's eligibility filter
// (12 §7): a breaker owned privately by the executor could not be read by the
// router, and routing would keep selecting targets the breaker had already
// declared dead.
func NewExecutor(cfg Config, b *Breaker, opts ...ExecutorOption) *Executor {
	e := &Executor{cfg: cfg.withDefaults(), breaker: b, now: time.Now}
	for _, o := range opts {
		o(e)
	}
	if b == nil {
		e.breaker = NewBreaker(e.cfg.Breaker, WithClock(e.now), WithBreakerHooks(e.hooks))
	}
	return e
}

// Breaker exposes the health model so routing can use it as an eligibility filter
// (12 §7) and so an operator surface can read and force state (12 §6.6).
func (e *Executor) Breaker() *Breaker { return e.breaker }

// NewPlan builds a plan for one request from a workload tier.
//
// The budget is resolved against the INBOUND context's deadline, which is how
// ADR-0012's single absolute deadline reaches every attempt: the tier supplies a
// default, and a caller-imposed deadline can only narrow it.
func (e *Executor) NewPlan(ctx context.Context, tier string, candidates []Candidate) Plan {
	t := e.cfg.tier(tier)
	return Plan{
		Candidates:        candidates,
		Budget:            ResolveBudget(ctx, t.Budget, e.now()),
		Retry:             t.Retry.withDefaults(),
		FirstTokenTimeout: t.FirstTokenTimeout,
		ProbeEligible:     true,
	}
}

// Do executes the plan for a non-streaming request.
func (e *Executor) Do(ctx context.Context, plan Plan, call CompleteFunc) (Result, error) {
	w := e.newWalk(plan, false)

	for {
		cand, gate, ok := w.nextGate(ctx)
		if !ok {
			break
		}

		start := e.now()
		attemptCtx, cancel := context.WithDeadline(ctx, w.tr.attemptDeadline(start))
		resp, err := call(attemptCtx, cand.Target())
		cancel()
		latency := e.now().Sub(start)
		w.tr.spend()

		if err == nil {
			w.settle(ctx, cand, gate, Observation{Success: true, Latency: latency})
			w.succeeded(cand, latency)
			key := cand.Key()
			return Result{
				Response: resp, Attempts: w.attempts, Skipped: w.skipped,
				Stop: "", Served: &key,
			}, nil
		}

		ce := canonical.AsError(err)
		w.settle(ctx, cand, gate, Observation{Success: false, Code: ce.Code, Latency: latency})
		if !w.failed(ctx, cand, ce, latency) {
			break
		}
	}

	return Result{Attempts: w.attempts, Skipped: w.skipped, Stop: w.stop}, w.err(ctx)
}

// walk is the resumable state of one traversal of the candidate list.
//
// It is a type rather than local variables because the STREAMING path resumes the
// same traversal from inside the stream's first read (stream.go): a provider that
// accepts the connection and then dies before emitting a token is still inside the
// transparently-recoverable window, and recovering there means continuing this
// exact walk — same budget, same attempt count, same breaker reports.
type walk struct {
	e    *Executor
	plan Plan
	tr   *tracker

	streaming bool

	ci    int // candidate index
	retry int // retry index within the current candidate

	attempts  []canonical.Attempt
	skipped   int
	attempted bool
	last      *canonical.Error
	stop      StopReason
}

func (e *Executor) newWalk(plan Plan, streaming bool) *walk {
	// A hand-built Plan is normalized here rather than trusted. A zero
	// BudgetConfig would otherwise mean MaxAttempts of zero — a walk that makes no
	// attempt at all and reports "attempt budget exhausted" — and a zero
	// RetryConfig would silently disable retry. Both are failures that look like
	// policy, which is the worst kind.
	plan.Retry = plan.Retry.withDefaults()
	plan.Budget.cfg = plan.Budget.cfg.withDefaults()
	if plan.Budget.Deadline.IsZero() {
		plan.Budget.Deadline = e.now().Add(plan.Budget.cfg.RequestTimeout)
	}
	return &walk{
		e:         e,
		plan:      plan,
		tr:        newTracker(plan.Budget),
		streaming: streaming,
		stop:      StopCandidatesExhausted,
	}
}

// nextGate advances to the next candidate that the budget allows and the breaker
// admits.
//
// A breaker denial here is the highest-value kind of failover (11 §3): it costs
// zero tokens and zero latency against the down provider, because no network call
// is made at all.
func (w *walk) nextGate(ctx context.Context) (Candidate, Gate, bool) {
	for w.ci < len(w.plan.Candidates) {
		now := w.e.now()
		if reason := w.tr.canStart(ctx, now); reason != "" {
			w.stop = reason
			return Candidate{}, Gate{}, false
		}

		cand := w.plan.Candidates[w.ci]
		key := cand.Key()
		gate := w.e.breaker.Allow(key)

		switch {
		case !gate.Admit:
			w.skip(cand, gate)
			continue

		case gate.Probe && !w.plan.ProbeEligible:
			// 12 §7: a Half-Open target is only conditionally eligible, and only for
			// a request that failover can rescue. Return the permit rather than
			// burning it on a request we are not willing to risk.
			w.e.breaker.Abandon(key, gate)
			w.skip(cand, Gate{State: gate.State, Reason: GateProbeBudget})
			continue

		default:
			return cand, gate, true
		}
	}

	if !w.attempted && w.skipped > 0 {
		// Every candidate was refused without a call. 12 §9's total-outage path: the
		// gateway sheds load instantly rather than melting down trying.
		w.stop = StopAllOpen
	} else {
		w.stop = StopCandidatesExhausted
	}
	return Candidate{}, Gate{}, false
}

func (w *walk) skip(cand Candidate, gate Gate) {
	w.skipped++
	w.e.hooks.attempt(AttemptEvent{
		RequestID: w.plan.RequestID, Key: cand.Key(), CandidateIndex: w.ci,
		Outcome: "skipped", State: gate.State, GateReason: gate.Reason,
		Streaming: w.streaming, RemainingBudget: w.tr.remaining(w.e.now()),
	})
	w.e.hooks.degrade(StageName, "breaker_skip", cand.Key().String()+" "+string(gate.Reason))
	w.ci++
	w.retry = 0
}

// settle reports exactly one outcome per network attempt to the breaker (11 §3
// contract 1), or withholds it when the outcome is not evidence about the provider.
func (w *walk) settle(ctx context.Context, cand Candidate, gate Gate, o Observation) {
	// A request cut off because the CALLER went away, or because the gateway's own
	// budget ran out while this attempt was in flight, says nothing about the
	// provider's health (12 §3). Counting it would let a burst of client
	// disconnects trip a healthy provider — and during an incident, client
	// disconnects are exactly what you get.
	if !o.Success && ctx.Err() != nil {
		w.e.breaker.Abandon(cand.Key(), gate)
		return
	}
	w.e.breaker.Report(cand.Key(), gate, o)
}

// succeeded records a successful attempt.
func (w *walk) succeeded(cand Candidate, latency time.Duration) {
	w.attempted = true
	a := canonical.Attempt{
		Provider: cand.Provider, Model: cand.Model, Region: cand.Region,
		Outcome: "success", LatencyMS: latency.Milliseconds(), Retry: w.retry,
	}
	w.record(a)
	w.e.hooks.attempt(AttemptEvent{
		RequestID: w.plan.RequestID, Key: cand.Key(), CandidateIndex: w.ci,
		AttemptIndex: w.tr.used - 1, Retry: w.retry, Outcome: "success",
		Latency: latency, Streaming: w.streaming,
		RemainingBudget: w.tr.remaining(w.e.now()),
	})
}

// failed records a failed attempt and applies the decision table, returning
// whether the walk may continue.
func (w *walk) failed(ctx context.Context, cand Candidate, ce *canonical.Error, latency time.Duration) bool {
	w.attempted = true
	w.last = ce

	a := canonical.Attempt{
		Provider: cand.Provider, Model: cand.Model, Region: cand.Region,
		Outcome: "failed", ErrorClass: string(ce.Code),
		LatencyMS: latency.Milliseconds(), Retry: w.retry,
	}
	w.record(a)
	w.e.hooks.attempt(AttemptEvent{
		RequestID: w.plan.RequestID, Key: cand.Key(), CandidateIndex: w.ci,
		AttemptIndex: w.tr.used - 1, Retry: w.retry, Outcome: "failed",
		Code: ce.Code, Latency: latency, Streaming: w.streaming,
		RemainingBudget: w.tr.remaining(w.e.now()),
	})

	if ctx.Err() != nil {
		w.stop = StopCancelled
		return false
	}

	act := decide(ce)
	lastCandidate := w.ci+1 >= len(w.plan.Candidates)

	retryHere := act.RetrySameTarget
	hint := time.Duration(0)
	switch {
	case retryHere && ce.Code == canonical.CodeTimeout && w.tr.lateTimeout(latency):
		// 11 §5.2: a timeout that fired at the end of its budget is weak evidence
		// that the same target will beat the clock on a second try. A fresh target
		// is more likely to. Advance instead of retrying — unless there is nowhere
		// to advance to, in which case another try here is strictly better than
		// giving up.
		retryHere = lastCandidate

	case !retryHere && act.HonorRetryAfterWhenLast && lastCandidate:
		// A provider 429 with no other provider to fall back on. Honoring the
		// provider's own Retry-After is the only correct move (11 §4.2); the
		// deadline decides whether there is room for it.
		retryHere = true
		hint = retryAfterHint(ce)
	}

	if retryHere && w.retry+1 < w.plan.Retry.MaxAttempts {
		if hint == 0 {
			hint = retryAfterHint(ce)
		}
		delay := w.plan.Retry.Delay(w.retry, hint)
		if reason := w.tr.wait(ctx, w.e.now(), delay); reason != "" {
			w.stop = reason
			return false
		}
		w.retry++
		return true
	}

	if !act.FailOver {
		w.stop = StopNotFailoverable
		return false
	}
	if act.RequiresCheaper && !w.cheaperAhead(cand) {
		// No cheaper eligible candidate exists, so the budget error stands. Failing
		// over to a pricier target would make the budget problem worse (11 §4.2).
		w.stop = StopNotFailoverable
		return false
	}

	w.ci++
	w.retry = 0
	return true
}

// cheaperAhead reports whether any remaining candidate is provably cheaper.
//
// "Provably" is the operative word: a candidate with an unknown CostRank is not
// cheaper, it is unknown, and treating unknown as cheaper is how a budget guard
// becomes a budget leak.
func (w *walk) cheaperAhead(cand Candidate) bool {
	if cand.CostRank <= 0 {
		return false
	}
	for _, next := range w.plan.Candidates[w.ci+1:] {
		if next.CostRank > 0 && next.CostRank <= cand.CostRank {
			return true
		}
	}
	return false
}

func (w *walk) record(a canonical.Attempt) {
	w.attempts = append(w.attempts, a)
	if w.plan.OnAttempt != nil {
		w.plan.OnAttempt(a)
	}
}

// err builds the ONE clean normalized error of 11 §13.
//
// Two properties this preserves, and they are the reason the error is rebuilt here
// rather than passed through:
//
//   - Determinism of contract. The same logical failure yields the same normalized
//     error regardless of which providers happened to be in the list, so callers
//     write error handling once.
//   - No provider leakage. The vendor whose outage caused this is named only in
//     operator telemetry and the opt-in metadata block, never forced into the
//     caller's error path. The underlying cause is WRAPPED, which keeps it in
//     server-side logs and out of the serialized envelope (canonical/errors.go).
func (w *walk) err(ctx context.Context) *canonical.Error {
	trail := w.providerContext()

	switch w.stop {
	case StopCancelled:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return canonical.Wrap(canonical.CodeTimeout, ctx.Err(),
				"the request deadline expired before any candidate produced a response").
				WithProviderContext(trail)
		}
		return canonical.Wrap(canonical.CodeInternal, ctx.Err(), "request was cancelled").
			WithProviderContext(trail)

	case StopDeadline, StopNoViableBudget:
		// Deliberately a timeout and not a 503: the request ran out of the time the
		// caller allotted it, which is a different operational fact from "no
		// provider would serve it" and demands a different fix.
		return canonical.Newf(canonical.CodeTimeout,
			"the request deadline left no budget to attempt a provider after %d attempt(s)",
			len(w.attempts)).WithProviderContext(trail)

	case StopNotFailoverable:
		// The failure is definitive for every candidate — a malformed request, a
		// content filter, an auth defect. It is already normalized by the adapter,
		// so returning it preserves the specific, actionable message; only the
		// attempt trail is added. A copy is taken so the adapter's error value is
		// not mutated under a caller that may still hold it.
		if w.last != nil {
			out := *w.last
			out.ProviderContext = trail
			return &out
		}
	}

	if !w.attempted {
		// 12 §9: every capable candidate is open, so there is nowhere healthy to
		// route. The answer is immediate and honest rather than a 30-second hang
		// followed by a leaked vendor 503, and it carries retry guidance derived
		// from the soonest cooldown expiry so a well-behaved caller backs off.
		e := canonical.Newf(canonical.CodeProviderUnavailable,
			"no healthy provider is available for this request right now")
		if after := w.e.breaker.SoonestReset(); after > 0 {
			e = e.WithRetryAfter(int(after.Milliseconds()))
		}
		return e.WithProviderContext(trail)
	}

	// 11 §13 prefers the most informative normalized class among the attempts over
	// a generic 503: if every candidate rate-limited, a rate-limit with a
	// Retry-After is far more actionable than "service unavailable".
	if code, unanimous := w.unanimousCode(); unanimous {
		e := canonical.Wrap(code, w.last,
			"every candidate failed with %s after %d attempt(s)", code, len(w.attempts))
		if after := retryAfterHint(w.last); after > 0 {
			e = e.WithRetryAfter(int(after.Milliseconds()))
		}
		return e.WithProviderContext(trail)
	}

	reason := w.stop
	if reason == "" {
		reason = StopCandidatesExhausted
	}
	return canonical.Wrap(canonical.CodeProviderUnavailable, w.last,
		"all candidates exhausted after %d attempt(s) (%s)", len(w.attempts), reason).
		WithProviderContext(trail)
}

// unanimousCode reports the single class every failed attempt shared, if there was
// one.
func (w *walk) unanimousCode() (canonical.Code, bool) {
	var code canonical.Code
	for _, a := range w.attempts {
		if a.Outcome != "failed" {
			continue
		}
		c := canonical.Code(a.ErrorClass)
		if code == "" {
			code = c
			continue
		}
		if c != code {
			return "", false
		}
	}
	return code, code != ""
}

// providerContext renders the attempt trail as the non-contractual debugging
// detail of 05 §8.1.
//
// 11 §13 requires the clean failure to carry the trail of what was tried, so the
// caller — or on-call reading the caller's logs — gets an actionable summary
// rather than a bare 503.
func (w *walk) providerContext() *canonical.ProviderContext {
	if len(w.attempts) == 0 {
		return nil
	}
	out := &canonical.ProviderContext{Attempts: make([]canonical.AttemptError, 0, len(w.attempts))}
	for _, a := range w.attempts {
		if a.Outcome == "success" {
			continue
		}
		out.Attempts = append(out.Attempts, canonical.AttemptError{
			Provider:   a.Provider,
			ErrorClass: a.ErrorClass,
		})
	}
	if len(out.Attempts) == 0 {
		return nil
	}
	return out
}
