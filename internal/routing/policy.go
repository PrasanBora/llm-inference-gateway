package routing

import (
	"fmt"
	"sort"
	"sync/atomic"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/PrasanBora/llm-inference-gateway/internal/provider"
)

// Routing policy is DATA, not code (ADR-0008, 08-routing-engine §4).
//
// That split is the whole reason provider migration is a config edit rather than
// a two-quarter, eleven-service project (01 Scenario E). The routing ENGINE — the
// funnel, the rankers, the precedence rules — is code and lives in this package.
// The POLICY — which candidates, what strategy, what constraints, how deep to
// fall back, what the canary weight is — is the data in this file's types, and an
// operator changes it without a deploy.
//
// # Why these types are here and not in internal/config
//
// internal/config already imports internal/limiter and internal/reliability to
// embed their policy types, and the routing block follows that established shape:
// the package that OWNS a policy defines it, and config composes them. Defining
// it here rather than in config is also what keeps the dependency arrow pointing
// one way — the router never imports the config package, so a routing change can
// never become a config-loader change.
//
// # Two-layer policy, so an existing config keeps working
//
// A deployment that has only the `models:` block from ADR-0008 already has a
// complete routing policy: a pool per logical model and nothing else. Compile
// synthesizes the global default (precedence rank 3) for exactly that case, so
// adding a `routing:` block is additive and optional rather than a migration.

// Policies is the hot-reloadable routing policy document (08 §4.1).
type Policies struct {
	// Version is the policy document's own version, distinct from the config
	// snapshot epoch. Both are emitted on the decision: the epoch answers "which
	// config was live?", this answers "which revision of the routing policy was
	// that config carrying?" (08 §4.3).
	Version int `yaml:"version"`

	// Default is the floor. 08 §4.4 requires a global default always be defined
	// so there is never an undefined routing outcome; Compile enforces that by
	// filling one in rather than trusting the operator to.
	Default Defaults `yaml:"default"`

	// LogicalModels binds a caller-facing alias to a policy.
	LogicalModels map[string]Policy `yaml:"logical_models"`

	// Bundles are per-team / per-product policy overlays, selected by the
	// principal's PolicyRef (precedence rank 2). A bundle overrides a logical
	// model's policy for the callers bound to it and is invisible to everyone
	// else — which is how "the EU policy for the Support team" is expressed
	// without forking the alias.
	Bundles map[string]Bundle `yaml:"bundles"`

	// Cost tunes the cost estimator (§7).
	Cost CostPolicy `yaml:"cost"`

	// Freshness bounds signal staleness reporting (§5).
	Freshness Freshness `yaml:"freshness"`
}

// Defaults is the global fallback applied to any logical model without an
// explicit policy.
type Defaults struct {
	Strategy StrategyName `yaml:"strategy"`
	Fallback Fallback     `yaml:"fallback"`
}

// Bundle is a per-principal policy overlay.
type Bundle struct {
	Description   string            `yaml:"description"`
	LogicalModels map[string]Policy `yaml:"logical_models"`
}

// Policy binds one logical model to an ordered/weighted candidate pool, a
// strategy, constraints, and fallbacks (08 §4.1).
type Policy struct {
	// ID names the policy in telemetry and response metadata, so a past decision
	// can be traced to the exact policy that produced it (08 §4.3). It defaults
	// to the logical model id.
	ID string `yaml:"id"`

	Strategy    StrategyName `yaml:"strategy"`
	Constraints Constraints  `yaml:"constraints"`

	// Candidates is the POOL, not an answer. Under a dynamic strategy the config
	// lists what may be considered and the router computes the order from live
	// price and health; under `weighted` the config sets the split explicitly
	// because that is a policy decision, not a computed one (08 §4.2).
	Candidates []Candidate `yaml:"candidates"`

	// Shadow mirrors a sampled fraction of requests to a candidate whose
	// response is DISCARDED (§8). It is the only way to validate a provider
	// under production traffic without exposing a single user to it.
	Shadow []ShadowSpec `yaml:"shadow"`

	Fallback Fallback   `yaml:"fallback"`
	Sticky   StickySpec `yaml:"sticky"`

	// Pin forces one target to position 1, bypassing ranking (08 §3.1's
	// pinned/override). It still passes every filter: a pin is a preference, not
	// a license to violate a correctness gate.
	Pin *Candidate `yaml:"pin"`
}

// Candidate is one concrete target in a policy's pool.
type Candidate struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
	Region   string `yaml:"region"`

	// Weight is the traffic share under the `weighted` strategy (§8). A nil
	// weight means unweighted; an explicit 0 means "receives no traffic", which
	// is what makes the last step of a cutover a real cutover rather than a
	// 99/1 split that quietly keeps the incumbent on the failover path.
	Weight *int `yaml:"weight"`

	// Tier is the operator's asserted quality/capability preference order for
	// `capability-first`, lower first (08 §3.1). It is a CONFIGURED assertion,
	// not measured quality — 08 §11 is explicit that real quality-aware routing
	// needs an evaluation signal the gateway does not have.
	Tier int `yaml:"tier"`

	// Residency lists the residency tags this deployment satisfies.
	Residency []string `yaml:"residency"`
}

// Target renders the candidate as a concrete provider target.
func (c Candidate) Target() Target {
	return Target{Provider: c.Provider, Model: c.Model, Region: c.Region}
}

// ShadowSpec mirrors a sampled fraction of traffic to a candidate (§8).
type ShadowSpec struct {
	Provider   string  `yaml:"provider"`
	Model      string  `yaml:"model"`
	Region     string  `yaml:"region"`
	SampleRate float64 `yaml:"sample_rate"`
}

// Target renders the shadow spec as a concrete provider target.
func (s ShadowSpec) Target() Target {
	return Target{Provider: s.Provider, Model: s.Model, Region: s.Region}
}

// Constraints are the HARD gates a candidate must satisfy (08 §3.2, §3.3).
//
// Nothing here is a preference and nothing here is tradeable. A per-request hint
// may narrow any of these further; none of them may be relaxed by any caller,
// any strategy, or any optimization (see precedence.go).
type Constraints struct {
	RequiredCapabilities []canonical.Capability `yaml:"required_capabilities"`
	MinContextTokens     int                    `yaml:"min_context_tokens"`

	// Residency is the compliance gate. Empty or "any" means unconstrained;
	// anything else is a tag every candidate must declare. It has the same
	// status as capability — never a preference to be traded against cost
	// (08 §3.3).
	Residency string `yaml:"residency"`

	// MaxLatencyMS excludes candidates whose observed p95 exceeds the bound. A
	// candidate with NO latency reading is kept: absence of evidence that a
	// target is slow is not evidence that it is, and excluding unmeasured
	// targets would make a cold instance route to nothing.
	MaxLatencyMS int `yaml:"max_latency_ms"`

	// RequireScope names an authorization scope the principal must hold to reach
	// this policy's targets at all (14 §4). It is the third hard gate alongside
	// capability and residency: precedence rank 1 may never route a caller to a
	// target their principal is not permitted.
	RequireScope string `yaml:"require_scope"`
}

// Fallback bounds how deep failover may walk the plan (08 §6).
//
// The router contributes the breadth LIMIT via config; it does not itself
// execute or count anything. Both the breadth bound and the per-candidate
// attempt cap are enforced in exactly one place — failover — which is the
// structural defense against the retry storm of 01 Scenario A.
type Fallback struct {
	MaxCandidates int    `yaml:"max_candidates"`
	OnExhaustion  string `yaml:"on_exhaustion"` // error | serve-degraded-alias
	DegradedAlias string `yaml:"degraded_alias"`
}

// StickySpec configures conversation stickiness (08 §9).
type StickySpec struct {
	Enabled bool `yaml:"enabled"`

	// Key names the request metadata field carrying the stability key, e.g.
	// "conversation_id". Hash-based stickiness needs a key that is stable across
	// a conversation and meaningless to anyone else; the request id is neither.
	Key string `yaml:"key"`

	// RecoveringDampingPercent scales a just-recovered target's stickiness score
	// so a circuit closing does not instantly reclaim every sticky key it used
	// to hold (08 §9's thundering herd on recovery). 0 uses the default.
	RecoveringDampingPercent int `yaml:"recovering_damping_percent"`
}

// CostPolicy tunes cost estimation (08 §7).
type CostPolicy struct {
	// DefaultOutputTokens is the output estimate for a request that sets no
	// max_tokens. Output length is the softest input to cost ranking, and 08 §7
	// requires the ranking be ROBUST to its error rather than precise about it.
	DefaultOutputTokens int `yaml:"default_output_tokens"`

	// TieTolerancePercent treats costs within this band as equal, so ranking
	// falls through to a tiebreaker instead of chasing sub-cent differences the
	// output estimate cannot actually resolve (08 §7).
	TieTolerancePercent int `yaml:"tie_tolerance_percent"`
}

// Defaults for cost estimation. The output figure is deliberately modest: it is
// used only when the caller declared no ceiling, and over-estimating it would
// bias ranking toward whichever provider has the cheapest OUTPUT price for a
// length nobody asked for.
const (
	defaultOutputTokens    = 512
	defaultTieTolerancePct = 5
	defaultMaxCandidates   = 3
)

// ---------------------------------------------------------------------------
// Compilation
// ---------------------------------------------------------------------------

// CompileOptions supply what validation needs and what the hot path must not
// recompute.
type CompileOptions struct {
	// Version is the config snapshot epoch, stamped on every decision so any
	// past decision traces to the exact policy that produced it (08 §4.3).
	Version int64

	// Caps is the provider registry. Supplying it enables the dangling-reference
	// and unsatisfiable-constraint checks of 08 §4.3, which turn a policy that
	// can never produce a CAPABLE set from a 3am no-viable-route into a
	// config-load failure.
	Caps CapabilitySource

	// Pools carries the logical models declared in the existing `models:` block.
	// Any alias present here without a routing policy gets the global default —
	// this is what makes the routing block additive rather than a migration.
	Pools map[string][]Candidate

	// Strategies resolves a strategy name to a ranker. Nil uses the built-ins.
	Strategies *Strategies

	// Residency supplies deployment tags from outside the routing config.
	Residency ResidencySource
}

// Compiled is the request-path form of the policy document.
//
// Everything expensive — validation, alias resolution, residency tag merging,
// target key rendering, universe construction — happens once here, at config
// load, so the request path is a map lookup and a walk over a pre-sized slice.
// That is the 08 §5 latency discipline applied to policy itself.
type Compiled struct {
	version   int64
	policyRev int
	cost      CostPolicy
	freshness Freshness

	global  map[string]*compiledPolicy
	bundles map[string]map[string]*compiledPolicy

	// universe is every registered (provider, model) pair in a deterministic
	// order — the seed for a capability-selector request, which names no alias
	// and therefore has no pool (08 §3.1). It is sorted at compile time because
	// the registry's own iteration order is a map's, and a router whose fallback
	// order changed run to run would be unauditable.
	universe []*compiledCandidate
}

type compiledPolicy struct {
	id      string
	logical string

	strategy StrategyName
	ranker   Ranker

	constraints Constraints

	// residency is the constraint's tag, pre-normalized ("" means unconstrained).
	residency string

	candidates []*compiledCandidate

	weighted    bool
	totalWeight int

	shadow   []compiledShadow
	fallback Fallback
	sticky   StickySpec
	pin      *Target

	cost CostPolicy
}

// compiledCandidate is a pool entry with everything the hot path would otherwise
// derive per request already derived.
type compiledCandidate struct {
	target Target

	// key is the rendered "provider:model@region" used to index every signal
	// table. Rendering it once here is what keeps per-candidate signal lookups
	// allocation-free.
	key string

	weight    int
	weighted  bool
	tier      int
	residency []string
}

// Holder publishes the active compiled policy behind an atomic pointer.
//
// It mirrors config.Snapshot's discipline for the same reason: policy is
// hot-reloaded (ADR-0008) and the swap must not stall the request path, and no
// request may ever observe a half-applied policy. An invalid document is
// rejected by Compile before it ever reaches a Holder, which is 08 §4.3's
// reject-wholesale rule — the router keeps serving last-known-good rather than
// partially applying a broken edit.
type Holder struct {
	v atomic.Pointer[Compiled]
}

// NewHolder seeds a holder.
func NewHolder(c *Compiled) *Holder {
	h := &Holder{}
	h.v.Store(c)
	return h
}

// Load returns the active compiled policy. This is the hot-path read.
func (h *Holder) Load() *Compiled { return h.v.Load() }

// Store atomically swaps in a new compiled policy.
func (h *Holder) Store(c *Compiled) { h.v.Store(c) }

// Version is the config epoch this policy was compiled from.
func (c *Compiled) Version() int64 { return c.version }

// PolicyRevision is the routing document's own version.
func (c *Compiled) PolicyRevision() int { return c.policyRev }

// LogicalModels lists every alias with a compiled policy, sorted.
func (c *Compiled) LogicalModels() []string {
	out := make([]string, 0, len(c.global))
	for k := range c.global {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// forPrincipal resolves the policy that applies to an alias for a caller,
// walking precedence ranks 2 then 3 (08 §4.4).
func (c *Compiled) forPrincipal(logical, policyRef string) (*compiledPolicy, bool) {
	if policyRef != "" {
		if b, ok := c.bundles[policyRef]; ok {
			if p, ok := b[logical]; ok {
				return p, true
			}
		}
	}
	p, ok := c.global[logical]
	return p, ok
}

// Compile validates a policy document and reduces it to its request-path form.
//
// Validation is wholesale and up front (08 §4.3): a document with one dangling
// candidate reference is rejected entirely rather than applied with that entry
// dropped, because a silently-shrunk candidate pool is a redundancy loss nobody
// is told about. Every check here exists to convert a runtime no-viable-route
// into a config-load error an operator can fix while nothing is on fire.
func Compile(p Policies, opts CompileOptions) (*Compiled, error) {
	strategies := opts.Strategies
	if strategies == nil {
		strategies = DefaultStrategies()
	}

	def := p.Default
	if def.Strategy == "" {
		// The floor of 08 §4.4. Configured order is the least surprising default
		// and the only one that needs no live signal to compute — a gateway with
		// no health, price, or latency source still routes deterministically.
		def.Strategy = StrategyConfiguredOrder
	}
	if _, ok := strategies.Lookup(def.Strategy); !ok {
		return nil, fmt.Errorf("routing: default strategy %q is not registered", def.Strategy)
	}
	def.Fallback = def.Fallback.withDefaults()

	costPolicy := p.Cost
	if costPolicy.DefaultOutputTokens <= 0 {
		costPolicy.DefaultOutputTokens = defaultOutputTokens
	}
	if costPolicy.TieTolerancePercent <= 0 {
		costPolicy.TieTolerancePercent = defaultTieTolerancePct
	}

	c := &Compiled{
		version:   opts.Version,
		policyRev: p.Version,
		cost:      costPolicy,
		freshness: p.Freshness.withDefaults(),
		global:    make(map[string]*compiledPolicy, len(p.LogicalModels)+len(opts.Pools)),
	}

	for logical, pol := range p.LogicalModels {
		cp, err := compilePolicy(logical, pol, def, costPolicy, strategies, opts)
		if err != nil {
			return nil, err
		}
		c.global[logical] = cp
	}

	// Precedence rank 3: any alias the deployment declares but the routing
	// document does not mention still routes, under the global default. Without
	// this an operator adding a model to `models:` would silently get no route
	// until they remembered a second file.
	for logical, pool := range opts.Pools {
		if _, ok := c.global[logical]; ok {
			continue
		}
		cp, err := compilePolicy(logical, Policy{Candidates: pool}, def, costPolicy, strategies, opts)
		if err != nil {
			return nil, err
		}
		c.global[logical] = cp
	}

	if len(p.Bundles) > 0 {
		c.bundles = make(map[string]map[string]*compiledPolicy, len(p.Bundles))
		for name, b := range p.Bundles {
			compiledBundle := make(map[string]*compiledPolicy, len(b.LogicalModels))
			for logical, pol := range b.LogicalModels {
				cp, err := compilePolicy(logical, pol, def, costPolicy, strategies, opts)
				if err != nil {
					return nil, fmt.Errorf("routing: bundle %q: %w", name, err)
				}
				cp.id = name + "/" + cp.id
				compiledBundle[logical] = cp
			}
			c.bundles[name] = compiledBundle
		}
	}

	c.universe = buildUniverse(opts)
	return c, nil
}

func (f Fallback) withDefaults() Fallback {
	if f.MaxCandidates <= 0 {
		f.MaxCandidates = defaultMaxCandidates
	}
	if f.OnExhaustion == "" {
		f.OnExhaustion = ExhaustionError
	}
	return f
}

// Exhaustion behaviors when failover runs out of plan (08 §4.1).
const (
	// ExhaustionError surfaces the failure. It is the default because the
	// alternative silently answers from a model the caller did not ask for.
	ExhaustionError = "error"

	// ExhaustionDegradedAlias re-routes to a declared lesser alias. It is only
	// safe because the alias is DECLARED in policy — an operator asserting that
	// this workload would rather have a weaker answer than an error.
	ExhaustionDegradedAlias = "serve-degraded-alias"
)

func compilePolicy(
	logical string,
	pol Policy,
	def Defaults,
	costPolicy CostPolicy,
	strategies *Strategies,
	opts CompileOptions,
) (*compiledPolicy, error) {
	if len(pol.Candidates) == 0 {
		return nil, fmt.Errorf("routing: logical model %q has no candidates", logical)
	}

	strategy := pol.Strategy
	if strategy == "" {
		strategy = def.Strategy
	}
	ranker, ok := strategies.Lookup(strategy)
	if !ok {
		return nil, fmt.Errorf("routing: logical model %q names unregistered strategy %q", logical, strategy)
	}

	id := pol.ID
	if id == "" {
		id = logical
	}

	cp := &compiledPolicy{
		id:          id,
		logical:     logical,
		strategy:    strategy,
		ranker:      ranker,
		constraints: pol.Constraints,
		residency:   normalizeResidency(pol.Constraints.Residency),
		candidates:  make([]*compiledCandidate, 0, len(pol.Candidates)),
		fallback:    pol.Fallback.withDefaults(),
		sticky:      pol.Sticky,
		cost:        costPolicy,
	}

	var (
		anyWeighted bool
		anyCapable  bool
	)
	for i := range pol.Candidates {
		cand := pol.Candidates[i]
		if cand.Provider == "" || cand.Model == "" {
			return nil, fmt.Errorf("routing: logical model %q candidate %d must set provider and model", logical, i)
		}
		t := cand.Target()

		cc := &compiledCandidate{
			target:    t,
			key:       targetKey(t),
			tier:      cand.Tier,
			residency: mergeResidency(cand.Residency, opts.Residency, t),
		}
		if cand.Weight != nil {
			if *cand.Weight < 0 {
				return nil, fmt.Errorf("routing: logical model %q candidate %s has a negative weight", logical, cc.key)
			}
			cc.weight = *cand.Weight
			cc.weighted = true
			anyWeighted = true
			cp.totalWeight += cc.weight
		}

		if opts.Caps != nil {
			mc, ok := opts.Caps.Capabilities(cand.Provider, cand.Model)
			if !ok {
				return nil, fmt.Errorf(
					"routing: logical model %q lists candidate %s, which no registered adapter declares",
					logical, cc.key)
			}
			if satisfiesPolicy(mc, pol.Constraints) {
				anyCapable = true
			}
		} else {
			anyCapable = true
		}

		cp.candidates = append(cp.candidates, cc)
	}

	// A policy that can never produce a CAPABLE set is a config bug, and 08 §4.3
	// requires it be caught at load rather than discovered by the first request
	// that needs it.
	if !anyCapable {
		return nil, fmt.Errorf(
			"routing: logical model %q declares required capabilities no candidate satisfies", logical)
	}

	if cp.residency != "" && opts.Caps != nil {
		compliant := 0
		for _, cc := range cp.candidates {
			if hasTag(cc.residency, cp.residency) {
				compliant++
			}
		}
		if compliant == 0 {
			return nil, fmt.Errorf(
				"routing: logical model %q requires residency %q but no candidate declares it",
				logical, cp.residency)
		}
	}

	cp.weighted = anyWeighted
	if anyWeighted && cp.totalWeight == 0 {
		// All-zero weights would make every request unroutable while looking
		// like a valid split. 08 §4.3 names this check explicitly.
		return nil, fmt.Errorf("routing: logical model %q has weights that sum to zero", logical)
	}

	if cp.fallback.MaxCandidates > len(cp.candidates) {
		cp.fallback.MaxCandidates = len(cp.candidates)
	}
	if cp.fallback.OnExhaustion == ExhaustionDegradedAlias && cp.fallback.DegradedAlias == "" {
		return nil, fmt.Errorf(
			"routing: logical model %q sets on_exhaustion=%s without naming a degraded_alias",
			logical, ExhaustionDegradedAlias)
	}

	for i, s := range pol.Shadow {
		if s.Provider == "" || s.Model == "" {
			return nil, fmt.Errorf("routing: logical model %q shadow %d must set provider and model", logical, i)
		}
		if s.SampleRate < 0 || s.SampleRate > 1 {
			return nil, fmt.Errorf(
				"routing: logical model %q shadow %d sample_rate %v is outside [0,1]", logical, i, s.SampleRate)
		}
		st := s.Target()
		if opts.Caps != nil {
			if _, ok := opts.Caps.Capabilities(s.Provider, s.Model); !ok {
				return nil, fmt.Errorf(
					"routing: logical model %q shadows %s, which no registered adapter declares",
					logical, targetKey(st))
			}
		}
		cp.shadow = append(cp.shadow, compiledShadow{
			target:    st,
			key:       targetKey(st),
			threshold: uint64(s.SampleRate * shadowDrawSpace),
		})
	}

	if pol.Pin != nil {
		pinned := pol.Pin.Target()
		found := false
		for _, cc := range cp.candidates {
			if cc.target == pinned {
				found = true
				break
			}
		}
		if !found {
			// A pin outside the pool would be a candidate that bypassed the pool's
			// own validation — the one way a "preference" could become a route to
			// an unvetted target.
			return nil, fmt.Errorf(
				"routing: logical model %q pins %s, which is not in its candidate pool",
				logical, targetKey(pinned))
		}
		cp.pin = &pinned
	}

	return cp, nil
}

// satisfiesPolicy reports whether a declaration meets a policy's stated
// constraints. It is the load-time half of the Stage-1 filter: the same
// predicate the request path applies, asked about the policy rather than a
// request, so an unsatisfiable policy fails at load.
func satisfiesPolicy(mc canonical.ModelCapabilities, c Constraints) bool {
	for _, need := range c.RequiredCapabilities {
		if !mc.Has(need) {
			return false
		}
	}
	if c.MinContextTokens > 0 && mc.MaxContextTokens > 0 && mc.MaxContextTokens < c.MinContextTokens {
		return false
	}
	return true
}

func normalizeResidency(s string) string {
	if s == "" || s == "any" {
		return ""
	}
	return s
}

func mergeResidency(inline []string, src ResidencySource, t Target) []string {
	if src == nil {
		return inline
	}
	tags := src.ResidencyTags(t)
	if len(tags) == 0 {
		return inline
	}
	if len(inline) == 0 {
		return tags
	}
	out := make([]string, 0, len(inline)+len(tags))
	out = append(out, inline...)
	for _, tag := range tags {
		if !hasTag(out, tag) {
			out = append(out, tag)
		}
	}
	return out
}

func hasTag(tags []string, want string) bool {
	for _, t := range tags {
		if t == want {
			return true
		}
	}
	return false
}

// buildUniverse renders every registered target once, sorted, as the seed for
// capability-selector requests.
func buildUniverse(opts CompileOptions) []*compiledCandidate {
	if opts.Caps == nil {
		return nil
	}
	all := opts.Caps.All()
	out := make([]*compiledCandidate, 0, len(all))
	for _, mc := range all {
		t := Target{Provider: mc.Provider, Model: mc.Model}
		out = append(out, &compiledCandidate{
			target:    t,
			key:       targetKey(t),
			residency: mergeResidency(nil, opts.Residency, t),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].key < out[j].key })
	return out
}

// PoolsFromTargets adapts an ordered candidate list to the Pools shape, for
// wiring a deployment's existing `models:` block into Compile without the config
// package having to know this package's Candidate type.
func PoolsFromTargets(targets []provider.Target) []Candidate {
	out := make([]Candidate, 0, len(targets))
	for _, t := range targets {
		out = append(out, Candidate{Provider: t.Provider, Model: t.Model, Region: t.Region})
	}
	return out
}
