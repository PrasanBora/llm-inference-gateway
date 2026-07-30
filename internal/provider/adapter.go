// Package provider defines the adapter seam between the provider-agnostic
// gateway and the provider-specific world (06-provider-abstraction §4).
//
// The interface is small on purpose. A small interface is what makes adding a
// provider low-effort (06 §8) and what makes it possible to reason about
// whether an adapter is correct.
package provider

import (
	"context"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Target is a concrete (provider, model, region) triple to call.
type Target struct {
	Provider string
	Model    string
	Region   string
}

// Adapter is the sole component that knows a given provider.
//
// # The invariant, as an interface property (06 §4.2)
//
// The canonical types on the left of every signature contain no
// provider-specific field, and the vendor types on the right never escape the
// adapter. If a reviewer finds a provider name or a vendor field name anywhere
// outside an adapter package, that is a defect regardless of behavior, because
// it is a future migration break waiting to happen.
//
// # On the shape of this interface
//
// 06 §4.1 decomposes an adapter into six responsibilities: declare_capabilities,
// translate_request, translate_response, translate_stream, classify_error, and
// report_usage. Four of those six take or return a *vendor* type, which by the
// invariant above cannot appear in a shared Go interface without erasing it to
// `any` and losing exactly the type safety the seam exists to provide.
//
// So the cross-adapter interface exposes the two vendor-free outcomes the
// reliability wrapper actually calls — Complete and Stream — while each adapter
// package implements the six responsibilities as named, separately-testable
// functions (see anthropic.TranslateRequest, TranslateResponse, ClassifyError,
// ReportUsage). The decomposition is preserved where it has correctness stakes;
// only its expression as a Go interface is adjusted. The conformance suite
// (06 §8) exercises both surfaces.
//
// # What adapters do NOT do (06 §4.3)
//
// Adapters translate what a failure MEANS; they do not decide what to do about
// it. ClassifyError turns a 429 + Retry-After into a canonical rate_limited —
// but whether to retry, fail over, or trip the breaker is decided by the shared
// reliability layer reading that classification. Policy must be uniform across
// providers, so it cannot live in per-provider adapters. Adapters supply
// classified facts; the reliability layer supplies uniform policy. Keeping
// these apart is what stops each adapter from re-inventing retry logic.
type Adapter interface {
	// Name is the stable provider identifier used in routing config,
	// telemetry, and the gateway metadata block.
	Name() string

	// DeclareCapabilities reports, per model this adapter serves, the
	// capabilities in 06 §3.
	//
	// MUST NOT overstate support: a declared capability is a promise the
	// translate methods keep. Routing filters on these declarations, so a
	// false declaration routes a request to a target that cannot serve it.
	DeclareCapabilities() []canonical.ModelCapabilities

	// Complete performs one non-streaming attempt against a concrete target.
	//
	// Returns a canonical response, or a canonical error produced by the
	// adapter's own error classification. It performs exactly ONE attempt:
	// retry, backoff, and failover are the reliability layer's job.
	//
	// The context carries the absolute deadline (ADR-0012); the adapter must
	// pass it to the outbound call so cancellation propagates upstream.
	Complete(ctx context.Context, req *canonical.Request, target Target) (*canonical.Response, error)

	// Stream performs one streaming attempt against a concrete target.
	//
	// The returned Stream yields canonical events. The adapter MUST NOT buffer
	// the whole upstream stream to fake incrementality (06 §4.1), and MUST
	// propagate cancellation: when ctx is cancelled the upstream generation is
	// cancelled too, so token billing stops as soon as the provider allows
	// (10-streaming §5).
	Stream(ctx context.Context, req *canonical.Request, target Target) (Stream, error)
}

// Stream is an open upstream generation, normalized to canonical events.
//
// The consumer drives it: Next advances, Event returns the current event, and
// Close releases the upstream connection. Close MUST be safe to call at any
// time, including mid-stream, and MUST cancel the upstream generation — that
// is the mechanism behind the wasted-token guarantee.
type Stream interface {
	// Next advances to the next event. It returns false when the stream is
	// exhausted or has failed; check Err to distinguish.
	Next() bool

	// Event returns the event Next just advanced to.
	Event() Event

	// Err returns the terminal error, if any. A nil Err after Next returns
	// false means the upstream ended cleanly.
	Err() error

	// Close releases the upstream connection and cancels the generation.
	Close() error
}

// Event is one canonical stream event, tagged by type.
//
// Exactly one of the payload fields is populated, selected by Type. This is the
// Go encoding of the sum type in 10 §2.2; because the compiler cannot enforce
// exhaustiveness here, the conformance suite asserts well-formedness (exactly
// one terminal event, deltas before terminal, monotonic seq).
type Event struct {
	Type canonical.EventType

	Delta          *canonical.DeltaContent
	Index          int
	ToolCall       *canonical.ToolCallDeltaBody
	Usage          *canonical.Usage
	UsageEstimated bool
	FinishReason   canonical.FinishReason
	Err            *canonical.Error
}

// Registry maps provider names to adapters and indexes their capability
// declarations (06 §3).
type Registry struct {
	adapters map[string]Adapter
	// caps is indexed by "provider/model" for O(1) capability lookup on the
	// routing path, which is on the latency budget (08-routing-engine §5).
	caps map[string]canonical.ModelCapabilities
}

// NewRegistry builds a registry over a set of adapters.
func NewRegistry(adapters ...Adapter) *Registry {
	r := &Registry{
		adapters: make(map[string]Adapter, len(adapters)),
		caps:     make(map[string]canonical.ModelCapabilities),
	}
	for _, a := range adapters {
		r.adapters[a.Name()] = a
		for _, mc := range a.DeclareCapabilities() {
			r.caps[mc.Provider+"/"+mc.Model] = mc
		}
	}
	return r
}

// Adapter returns the adapter registered under a provider name.
func (r *Registry) Adapter(name string) (Adapter, bool) {
	a, ok := r.adapters[name]
	return a, ok
}

// Capabilities returns the declaration for a concrete target.
func (r *Registry) Capabilities(provider, model string) (canonical.ModelCapabilities, bool) {
	mc, ok := r.caps[provider+"/"+model]
	return mc, ok
}

// All returns every registered capability declaration.
func (r *Registry) All() []canonical.ModelCapabilities {
	out := make([]canonical.ModelCapabilities, 0, len(r.caps))
	for _, mc := range r.caps {
		out = append(out, mc)
	}
	return out
}
