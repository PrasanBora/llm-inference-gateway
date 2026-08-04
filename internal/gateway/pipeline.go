package gateway

import (
	"context"
	"fmt"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/obs"
)

// Stage names. Each corresponds to a module in 04-system-design §2.
const (
	StageIngress   = "ingress"
	StageClassify  = "classify"
	StageLimiter   = "limiter"
	StageNormalize = "normalize"
	StageCache     = "cache"
	StageRouting   = "routing"
	StageRefine    = "refine_reservation"
	StageProvider  = "provider"
	StageEgress    = "egress"
)

// Stage is one unit of the linear pipeline (04 §2.1). It takes the request
// context, does one job, and returns an error or nil.
//
// A stage may only READ the parts of Ctx its predecessors have populated, and
// may only WRITE the parts the contract assigns to it. That discipline is what
// keeps stages swappable — the cache stage never touches Principal, the router
// never re-parses HTTP. Violations are the beginning of the tangle the gateway
// exists to prevent.
type Stage interface {
	Name() string
	Run(ctx context.Context, c *Ctx) error
}

// StageFunc adapts a function to the Stage interface.
type StageFunc struct {
	StageName string
	Fn        func(ctx context.Context, c *Ctx) error
}

// Name implements Stage.
func (s StageFunc) Name() string { return s.StageName }

// Run implements Stage.
func (s StageFunc) Run(ctx context.Context, c *Ctx) error { return s.Fn(ctx, c) }

// Pipeline is an ordered chain of stages.
type Pipeline struct {
	stages []Stage
	clock  func() time.Time
}

// NewPipeline builds a pipeline from an ordered stage list.
func NewPipeline(stages ...Stage) *Pipeline {
	return &Pipeline{stages: stages, clock: time.Now}
}

// Run executes every stage in order, each wrapped in the uniform envelope.
//
// This is the single most important structural decision in the data plane
// (04 §2.1): because the envelope is uniform, observability and failure
// isolation are properties of the pipeline FRAMEWORK, not of each stage
// author remembering to add them. Correctness of the cross-cutting concerns is
// enforced by the harness, not by discipline.
//
// A stage returning ErrShortCircuit stops the chain successfully — that is how
// a cache hit skips routing and the provider call and goes straight to egress
// (04 §2.5).
func (p *Pipeline) Run(ctx context.Context, c *Ctx) error {
	for _, stage := range p.stages {
		err := p.runStage(ctx, c, stage)
		if err != nil {
			if IsShortCircuit(err) {
				return nil
			}
			return err
		}
	}
	return nil
}

// runStage applies the envelope to a single stage: open a timing span, enforce
// the deadline, record the outcome, and translate any internal fault into a
// typed canonical error rather than an unhandled panic.
func (p *Pipeline) runStage(ctx context.Context, c *Ctx, stage Stage) (err error) {
	start := p.clock()

	// The deadline is checked BETWEEN stages so a request that has already
	// blown its budget does not start new work (ADR-0012). Returning the
	// canonical timeout code here means the caller sees the same 504 whether
	// the deadline expired in the gateway or upstream.
	if err := ctx.Err(); err != nil {
		c.RecordSpan(Span{Stage: stage.Name(), Start: start, End: p.clock(), Status: StatusError, Err: err})
		return canonical.Wrap(canonical.CodeTimeout, err,
			"request deadline exceeded before stage %q", stage.Name())
	}

	// Open the telemetry span for this stage (13 §5, ADR-0010). The span is
	// derived from ctx, so the returned ctx must be the one handed to the stage
	// or its children attach to the wrong parent.
	//
	// DEFER ORDERING IS LOAD-BEARING HERE. Defers run LIFO, so registering the
	// span's End before the recover below means the recover runs FIRST and has
	// already assigned the named `err` by the time EndSpan reads it. Reverse
	// these two and a panicking stage records a *successful* span — the failure
	// would be invisible in exactly the case you most need it.
	ctx, span := obs.StartSpan(ctx, stage.Name())
	defer func() { obs.EndSpan(span, err) }()

	// A panic in one stage must not take down the process and must not leak a
	// Go runtime message to the caller. It becomes a typed internal error, and
	// the span records it, so the failure is observable rather than silent.
	defer func() {
		if r := recover(); r != nil {
			err = canonical.Newf(canonical.CodeInternal,
				"stage %q failed unexpectedly", stage.Name())
			// Attach the panic value for server-side logs only.
			err = canonical.Wrap(canonical.CodeInternal,
				fmt.Errorf("panic in stage %q: %v", stage.Name(), r),
				"stage %q failed unexpectedly", stage.Name())
			c.RecordSpan(Span{
				Stage: stage.Name(), Start: start, End: p.clock(),
				Status: StatusError, Err: err,
			})
		}
	}()

	runErr := stage.Run(ctx, c)

	status := StatusOK
	switch {
	case runErr != nil && IsShortCircuit(runErr):
		status = StatusOK
	case runErr != nil:
		status = StatusError
	}
	c.RecordSpan(Span{
		Stage: stage.Name(), Start: start, End: p.clock(),
		Status: status, Err: runErr,
	})

	return runErr
}

// shortCircuit signals that the pipeline should stop early and succeed. It is a
// sentinel error rather than a boolean return so a stage deep in a helper chain
// can trigger it without changing every signature.
type shortCircuit struct{ reason string }

func (s shortCircuit) Error() string { return "pipeline short-circuited: " + s.reason }

// ShortCircuit returns the sentinel that halts the pipeline successfully.
func ShortCircuit(reason string) error { return shortCircuit{reason: reason} }

// IsShortCircuit reports whether an error is the short-circuit sentinel.
func IsShortCircuit(err error) bool {
	var sc shortCircuit
	return asShortCircuit(err, &sc)
}

func asShortCircuit(err error, target *shortCircuit) bool {
	for err != nil {
		if sc, ok := err.(shortCircuit); ok {
			*target = sc
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}
