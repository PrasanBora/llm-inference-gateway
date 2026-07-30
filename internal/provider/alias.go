package provider

import (
	"sort"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
)

// Logical → physical model aliasing (06-provider-abstraction §6).
//
// A LOGICAL model is a caller-facing, stable name — "chat-default",
// "summarize-cheap". A PHYSICAL target is a concrete (provider, model, region)
// that actually serves the request. Callers name only the former.
//
// The indirection exists for one reason, stated plainly in 06 §6.1: the moment a
// caller names a physical target, provider choice is diffused back into
// application code, and repointing a model becomes a cross-team migration
// instead of a config edit (01 Scenario E). Everything else this type does —
// candidate pools, capability preconditions, deprecation signals — is in service
// of keeping that one property true.
//
// # Why the physical-name rejection is here and not in validation
//
// Resolve refuses an alias that is actually a concrete model id, even though
// that request would otherwise "work" by falling through to an unknown-model
// error. The distinction matters because the two failures teach the caller
// different things: "unknown model" invites them to go find the right vendor
// string, and the whole point is that there is no right vendor string for them
// to find. The error has to say so.

// LogicalModel is a caller-facing alias and the pool it draws from (06 §6.1).
type LogicalModel struct {
	// Alias is what the caller puts in the request's model field.
	Alias string

	// Description is operator-facing documentation, surfaced by /v1/models.
	Description string

	// RequiredCapabilities are preconditions every candidate must declare for
	// this alias to be well-formed.
	//
	// They are a property of the ALIAS, not of a request: an alias called
	// "chat-tools" that lists a candidate without tool support is a
	// configuration error, and catching it at construction beats discovering it
	// when a request lands on that candidate at 3am (compare config.Validate's
	// dangling-reference check).
	RequiredCapabilities []canonical.Capability

	// Candidates is the ordered pool. Order is the failover order; the router
	// may reorder it by policy (08-routing-engine §2), and this type does not.
	Candidates []Target

	// Status and SunsetDate carry the deprecation signal in band (05 §9.3), so a
	// caller can discover a model is going away without reading a changelog.
	Status     string
	SunsetDate string
}

// Aliases resolves logical model ids to ordered physical candidate lists.
type Aliases struct {
	byAlias map[string]LogicalModel

	// physical indexes every concrete "provider/model" this alias set can reach,
	// so a caller naming one directly can be told precisely why that is refused
	// rather than getting a generic unknown-model error.
	physical map[string]bool
}

// NewAliases builds an alias table and validates it against the registry.
//
// Validation is at construction, not at request time: a candidate no adapter
// declares, or one that cannot satisfy the alias's own stated requirements, is a
// policy error an operator can fix now — and a no_viable_route error under load
// is one they cannot.
func NewAliases(reg *Registry, models ...LogicalModel) (*Aliases, error) {
	a := &Aliases{
		byAlias:  make(map[string]LogicalModel, len(models)),
		physical: make(map[string]bool),
	}

	for _, m := range models {
		if m.Alias == "" {
			return nil, canonical.Newf(canonical.CodeInternal,
				"a logical model was configured with no alias")
		}
		if len(m.Candidates) == 0 {
			return nil, canonical.Newf(canonical.CodeInternal,
				"logical model %q has no candidates", m.Alias)
		}

		for _, cand := range m.Candidates {
			key := cand.Provider + "/" + cand.Model
			a.physical[key] = true

			if reg == nil {
				continue
			}
			mc, ok := reg.Capabilities(cand.Provider, cand.Model)
			if !ok {
				return nil, canonical.Newf(canonical.CodeInternal,
					"logical model %q lists candidate %q, which no registered adapter declares",
					m.Alias, key)
			}
			for _, need := range m.RequiredCapabilities {
				if !mc.Has(need) {
					return nil, canonical.Newf(canonical.CodeInternal,
						"logical model %q requires capability %q but candidate %q does not declare it",
						m.Alias, need, key)
				}
			}
		}
		a.byAlias[m.Alias] = m
	}
	return a, nil
}

// Resolve maps a logical alias to its ordered physical candidate list.
//
// It never returns a partial list: an alias either resolves to its whole pool or
// to an error. Filtering the pool by health or capability belongs to routing and
// negotiation, which run over the result.
func (a *Aliases) Resolve(alias string) ([]Target, error) {
	if alias == "" {
		return nil, canonical.Newf(canonical.CodeInvalidRequest, "model is required")
	}

	m, ok := a.byAlias[alias]
	if ok {
		out := make([]Target, len(m.Candidates))
		copy(out, m.Candidates)
		return out, nil
	}

	// A caller naming a concrete model gets a specific refusal, because the
	// generic one would send them looking for a vendor string that, by design,
	// they are never supposed to know (06 §6.1).
	if a.physical[alias] || a.isPhysicalModel(alias) {
		return nil, canonical.Newf(canonical.CodeInvalidRequest,
			"%q is a concrete provider model, not a logical model; requests must target a "+
				"logical model so the backing provider can change without a caller change",
			alias)
	}

	return nil, canonical.Newf(canonical.CodeInvalidRequest, "unknown model %q", alias)
}

// isPhysicalModel reports whether a bare model id appears in any candidate pool,
// so a caller pasting a vendor model name alone is caught as well as one pasting
// the fully-qualified "provider/model" form.
func (a *Aliases) isPhysicalModel(name string) bool {
	for _, m := range a.byAlias {
		for _, cand := range m.Candidates {
			if cand.Model == name {
				return true
			}
		}
	}
	return false
}

// Lookup returns the full logical-model record, for capability discovery.
func (a *Aliases) Lookup(alias string) (LogicalModel, bool) {
	m, ok := a.byAlias[alias]
	return m, ok
}

// List returns every alias in a stable order.
//
// Sorted rather than map-ordered on purpose: a varying /v1/models body would be
// a cache invalidator and a noisy diff for consumers.
func (a *Aliases) List() []LogicalModel {
	out := make([]LogicalModel, 0, len(a.byAlias))
	for _, m := range a.byAlias {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Alias < out[j].Alias })
	return out
}

// Capabilities returns the capability set a logical model can PROMISE.
//
// It is the INTERSECTION of its candidates' declarations, never the union.
// Advertising the union would be a promise the failover path cannot keep: a
// request relying on a union-only capability breaks the moment it lands on the
// candidate lacking it, and it would break intermittently, which is worse than
// breaking always.
func (a *Aliases) Capabilities(reg *Registry, alias string) (canonical.ModelCapabilities, bool) {
	m, ok := a.byAlias[alias]
	if !ok || reg == nil {
		return canonical.ModelCapabilities{}, false
	}

	var (
		out   canonical.ModelCapabilities
		first = true
	)
	for _, cand := range m.Candidates {
		mc, ok := reg.Capabilities(cand.Provider, cand.Model)
		if !ok {
			continue
		}
		if first {
			first = false
			out = canonical.ModelCapabilities{
				Model:            alias,
				Capabilities:     make(map[canonical.Capability]bool, len(mc.Capabilities)),
				MaxContextTokens: mc.MaxContextTokens,
				MaxOutputTokens:  mc.MaxOutputTokens,
				MaxStopSequences: mc.MaxStopSequences,
			}
			for k, v := range mc.Capabilities {
				out.Capabilities[k] = v
			}
			continue
		}

		for k := range out.Capabilities {
			if !mc.Capabilities[k] {
				out.Capabilities[k] = false
			}
		}
		// Scalar limits take the MINIMUM for the same reason the boolean set
		// takes the intersection: the promise has to hold on whichever candidate
		// actually serves the request.
		out.MaxContextTokens = min(out.MaxContextTokens, mc.MaxContextTokens)
		out.MaxOutputTokens = min(out.MaxOutputTokens, mc.MaxOutputTokens)
		out.MaxStopSequences = min(out.MaxStopSequences, mc.MaxStopSequences)
	}

	// SystemPromptStyle is deliberately left unset. It is a per-PHYSICAL-target
	// translation detail, and a logical model that spans providers has no single
	// answer — which is correct, because no caller should ever need one.
	return out, !first
}

// ResolveFor resolves an alias and negotiates the request against its pool in
// one step — the whole 06 §6 + §3.5 path a request takes before any provider is
// called.
func (a *Aliases) ResolveFor(
	reg *Registry,
	req *canonical.Request,
	policy DegradationPolicy,
) (*RoutePlan, error) {
	candidates, err := a.Resolve(req.Model.Logical)
	if err != nil {
		return nil, err
	}
	return NegotiateRoute(reg, candidates, req, policy)
}
