// Package limiter implements the token-aware rate-limiting and budget stage
// (09-rate-limiter; ADR-0006; ADR-0013).
//
// The stage exists to make one failure structurally impossible: one consumer
// exhausting a resource that other consumers depend on (09 §1). For LLM traffic
// that resource is tokens against a shared provider quota and the money those
// tokens cost — not requests, which are a 500×-variable proxy for both.
//
// Three properties shape every type in this package:
//
//   - The limiter runs BEFORE full normalization (04 §2.3), because rejection
//     must be cheaper than admission. It therefore decides on an ESTIMATE and
//     reconciles against the truth afterwards. That single fact is the source of
//     reserve/settle and of nearly every hard problem here (09 §3).
//   - Enforcement spans a stateless fleet, so the check-and-decrement must be
//     atomic in a shared store. A read-modify-write race is an overspend
//     (09 §5.1, §5.2).
//   - The failure mode is SPLIT and deliberately asymmetric: rate limits fail
//     OPEN to a coarse local bucket, hard spend ceilings fail CLOSED
//     (ADR-0013). Inverting either half is a severe defect — a self-inflicted
//     blackout in one direction, an unbounded invoice in the other.
//
// Money is never a float64 anywhere in this package; currency is MicroCents.
package limiter

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/auth"
)

// MicroCents is money as an integer count of 10^-6 cents (10^-8 USD).
//
// It is an integer type on purpose. A budget is a ceiling on real money, and
// float64 accumulation drifts: repeatedly adding a per-token price to a running
// total loses cents in a way that is invisible until a reconciliation says the
// gateway's number and the invoice disagree (NFR-CORR-004). Integers cannot
// drift, so the only error left is the price table's own precision.
//
// The unit is fine enough for real prices — a $3/1M-token model is 300
// MicroCents/token — and coarse enough that any plausible budget stays exactly
// representable in the shared store's Lua number type (see store.go on the 2^53
// bound).
type MicroCents int64

// String renders the amount as a decimal currency figure, for headers and error
// messages. It is a rendering, never a parse target.
func (m MicroCents) String() string {
	neg := m < 0
	if neg {
		m = -m
	}
	// 10^8 MicroCents to the currency unit.
	whole := int64(m) / 100_000_000
	frac := int64(m) % 100_000_000
	s := strconv.FormatInt(whole, 10) + "." + fmt.Sprintf("%08d", frac)
	s = strings.TrimRight(s, "0")
	s = strings.TrimSuffix(s, ".")
	if s == "" {
		s = "0"
	}
	if neg {
		return "-" + s
	}
	return s
}

// Dimension is the resource being metered — the unit on the meter (09 §2.1).
//
// The set is closed because each dimension implies different knowledge at
// admission time, and that difference is the whole design: requests are exact
// pre-call, input tokens are exact pre-call, output tokens are unknowable until
// generation ends, and cost is derived from tokens by a price the router has not
// yet chosen a model for.
type Dimension string

const (
	// DimRequests meters requests per interval. It is the coarse guard, not the
	// primary control (ADR-0006): a request-count limiter set generously enough
	// for interactive traffic is set far too generously to protect the token
	// quota.
	DimRequests Dimension = "requests"

	// DimTokens meters (input + output) tokens per interval — the resource that
	// actually runs out (09 §2.1, Scenario B).
	DimTokens Dimension = "tokens"

	// DimCost meters currency per interval, in MicroCents. It is DERIVED from
	// tokens rather than counted independently, so the two can never disagree
	// (09 §2.1).
	DimCost Dimension = "cost"

	// DimConcurrency meters in-flight requests as a gauge, not a flow. It
	// prevents one tenant monopolising provider connections and inducing
	// head-of-line blocking for others even while under its token budget
	// (09 §9.2).
	DimConcurrency Dimension = "concurrency"

	// DimProviderQuota meters the gateway's own guardrail against the VENDOR's
	// quota (09 §2.1). 09 §2.3's schema folds this into
	// (subject=provider-account, dimension=tokens); it is kept distinct here
	// because its posture differs — it is not a tenant's allowance but the
	// gateway's self-limit, tuned from observed upstream 429s — and because
	// rejection attribution must be able to say "we shed this to protect the
	// shared account", which is a different story from "your team is over
	// budget".
	DimProviderQuota Dimension = "provider_quota"
)

// SubjectType is the entity a meter is attached to (09 §2.2).
//
// Subjects form a containment hierarchy. A request belongs to exactly one leaf
// (an API key) and, through it, to every ancestor, and it is charged against
// every one of them simultaneously.
type SubjectType string

const (
	SubjectGlobal          SubjectType = "global"
	SubjectProviderAccount SubjectType = "provider-account"
	SubjectEnvironment     SubjectType = "environment"
	SubjectProduct         SubjectType = "product"
	SubjectTeam            SubjectType = "team"
	SubjectAPIKey          SubjectType = "api-key"
)

// subjectDepth orders the hierarchy root-first (09 §2.2). Depth is what makes
// "the tightest binding ancestor wins" computable, and it is what response
// signalling uses to name the subject nearest its cap.
var subjectDepth = map[SubjectType]int{
	SubjectGlobal:          0,
	SubjectProviderAccount: 1,
	SubjectEnvironment:     2,
	SubjectProduct:         3,
	SubjectTeam:            4,
	SubjectAPIKey:          5,
}

// Subject is one node in the hierarchy: a type and the id of the instance.
type Subject struct {
	Type SubjectType `yaml:"type"`
	ID   string      `yaml:"id"`
}

// Wildcard is the Subject.ID that makes a limit a TEMPLATE applying to every
// subject of its type, rather than a limit on one named subject.
//
// The distinction matters and is easy to get backwards. A wildcard limit is
// instantiated per concrete subject: `(api-key, *, 100 rps)` gives every key its
// own 100-rps meter. It does NOT create one shared 100-rps meter that all keys
// contend on — that would make unrelated tenants throttle each other, which is
// the very cross-tenant coupling this component exists to remove.
const Wildcard = "*"

// String renders the subject as its stable meter-key component.
func (s Subject) String() string { return string(s.Type) + ":" + s.ID }

// IsZero reports whether the subject is unset.
func (s Subject) IsZero() bool { return s.Type == "" && s.ID == "" }

// Lineage returns the subjects a request is charged against, root-first
// (09 §2.2).
//
// Every limit on this path must pass and every counter on it is decremented —
// an AND across the whole matrix column for the request's lineage (09 §2.3).
// That simultaneity is what makes cross-tenant isolation expressible at all:
// without ancestors there is nothing for a per-tenant reservation (09 §9) to
// partition.
//
// providerAccount may be empty. The limiter runs before routing, so the account
// that will serve the request is not always known yet; when it is not, the
// provider-account rung is simply absent from the lineage rather than guessed.
func Lineage(p auth.Principal, providerAccount string) []Subject {
	out := make([]Subject, 0, 6)
	out = append(out, Subject{Type: SubjectGlobal, ID: "global"})
	if providerAccount != "" {
		out = append(out, Subject{Type: SubjectProviderAccount, ID: providerAccount})
	}
	if p.Environment != "" {
		out = append(out, Subject{Type: SubjectEnvironment, ID: p.Environment})
	}
	if p.Product != "" {
		out = append(out, Subject{Type: SubjectProduct, ID: p.Product})
	}
	if p.Team != "" {
		out = append(out, Subject{Type: SubjectTeam, ID: p.Team})
	}
	if p.KeyID != "" {
		out = append(out, Subject{Type: SubjectAPIKey, ID: p.KeyID})
	}
	return out
}

// Enforcement is whether breaching a limit stops the request or only warns
// (09 §6.2).
type Enforcement string

const (
	// EnforceHard is a true ceiling: on breach the request is rejected,
	// degraded, or queued. Reserved conservatively (09 §3.3) and enforced with
	// strong consistency (09 §5.3), because exceeding it has real consequences.
	EnforceHard Enforcement = "hard"

	// EnforceSoft is a warning threshold, not a wall: the request is admitted
	// and the overage is recorded. Brief overshoot is a non-event, so soft
	// limits reserve tightly and tolerate under-reservation (09 §3.3).
	EnforceSoft Enforcement = "soft"
)

// Action is what happens when a request would breach a limit (09 §6.4).
//
// "Reject" is not the only option, and the three actions map onto workload
// character: interactive → reject, cost-sensitive-but-quality-flexible →
// degrade, latency-tolerant → queue.
type Action string

const (
	// ActionReject returns the normalized rejection with a retry hint. The
	// default for hard limits and the cheapest outcome — the request does no
	// expensive work.
	ActionReject Action = "reject"

	// ActionDegrade admits the request but caps the cost tier the routing
	// engine may spend on it (09 §6.4). The limiter does NOT choose a model; it
	// sets a ceiling routing honors. This is the graceful path Scenario B's
	// chatbot wants: keep answering customers, just more cheaply.
	ActionDegrade Action = "degrade"

	// ActionQueue admits-but-delays until the meter refills, turning a hard rate
	// limit into backpressure for workloads that can absorb it. Queue admission
	// is the streaming/batch stage's job, not this package's — the limiter
	// reports the wait and the caller decides whether to serve it.
	ActionQueue Action = "queue"
)

// ReserveBias selects the reservation percentile by limit type (09 §3.3).
//
// Every estimate is wrong in one of two directions and they fail differently.
// Over-reservation causes spurious rejections under headroom that exists but is
// reserved away; under-reservation causes transient overspend discovered only at
// settle. The design rule is that the bias is per-limit policy, not a global
// constant, because a hard cost ceiling and a per-key smoother have opposite
// costs of being wrong.
type ReserveBias string

const (
	// BiasWorstCase reserves the caller-declared max_tokens (or the policy
	// default cap). It is often a large over-estimate but never an
	// under-estimate, which is exactly what a hard ceiling needs: better to
	// reject a request that would have fit than to admit one that overshoots.
	BiasWorstCase ReserveBias = "worst-case"

	// BiasTypical reserves a tight, distribution-based estimate. Accepts
	// occasional under-reservation and the brief overshoot that settle corrects,
	// because for a smoothing limit a spurious rejection of a legitimate
	// interactive request is the worse outcome.
	BiasTypical ReserveBias = "typical"
)

// Period is a calendar-aligned budget period (09 §6.3).
type Period string

const (
	// PeriodNone marks a rate window — seconds to minutes, token-bucket
	// semantics.
	PeriodNone Period = ""

	// PeriodDaily resets at the configured local midnight.
	PeriodDaily Period = "daily"

	// PeriodMonthly resets on the calendar month boundary shared with
	// 15-cost-tracking.
	PeriodMonthly Period = "monthly"
)

// LimitWindow is the interval or budget period a limit's allowance applies over.
//
// The window selects the ALGORITHM, per 09 §4.2: rate windows get a token
// bucket (burst and sustained rate as two independent knobs, which is the shape
// bursty LLM traffic actually wants), calendar periods get a fixed window
// (whose one weakness — the boundary burst — does not apply when the boundary is
// a real month and "$X per calendar month" is what finance means).
type LimitWindow struct {
	// Interval is the rate window: the time over which Allowance refills.
	Interval time.Duration `yaml:"interval"`

	// Period, when set, selects calendar-aligned fixed-window accounting and
	// Interval is ignored.
	Period Period `yaml:"period"`

	// Rollover carries unused allowance into the next period. The default is
	// false, deliberately: a daily budget is a daily ceiling, not an allowance
	// that banks, and banking budgets recreates the boundary-burst problem at
	// monthly scale (09 §6.3).
	Rollover bool `yaml:"rollover"`

	// TZ names the timezone whose midnight or month boundary the period follows.
	// Empty means UTC. It is policy because "daily" is a local-calendar concept
	// and a budget that resets at the wrong hour is a budget the owning team
	// cannot reason about.
	TZ string `yaml:"tz"`
}

// IsCalendar reports whether this window uses fixed-window calendar accounting.
func (w LimitWindow) IsCalendar() bool { return w.Period != PeriodNone }

// key renders the window as its stable meter-key component. Two limits over the
// same subject and dimension but different windows are different meters.
func (w LimitWindow) key() string {
	if w.IsCalendar() {
		tz := w.TZ
		if tz == "" {
			tz = "UTC"
		}
		return string(w.Period) + "@" + tz
	}
	return w.Interval.String()
}

// location resolves the window's timezone, defaulting to UTC. A bad timezone is
// caught at Validate time, not at request time.
func (w LimitWindow) location() (*time.Location, error) {
	if w.TZ == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(w.TZ)
	if err != nil {
		return nil, fmt.Errorf("limiter: unknown timezone %q: %w", w.TZ, err)
	}
	return loc, nil
}

// Limit is one cell of the policy matrix: a (subject, dimension,
// allowance-per-window) triple plus the semantics of breaching it (09 §2.3).
//
// The matrix is stored SPARSELY. A cell is set only where a limit is
// intentionally imposed; everything else inherits the tightest applicable
// ancestor. Evaluation resolves every limit whose subject is on the request's
// lineage and admits only if all pass.
type Limit struct {
	Subject   Subject     `yaml:"subject"`
	Dimension Dimension   `yaml:"dimension"`
	Window    LimitWindow `yaml:"window"`

	// Allowance is the ceiling in the dimension's units: requests, tokens,
	// MicroCents, or concurrent slots.
	Allowance int64 `yaml:"allowance"`

	// Burst is the token bucket's capacity B, sizing the largest tolerated
	// burst independently of the sustained rate R = Allowance/Interval
	// (09 §4.2). Zero means B = Allowance, i.e. one window's worth of burst.
	// Ignored for calendar windows, which have no burst concept.
	Burst int64 `yaml:"burst"`

	Enforcement Enforcement `yaml:"enforcement"`
	OnExceed    Action      `yaml:"on_exceed"`

	// FailPosture overrides the ADR-0013 default derived from the limit's own
	// character. 09 §7 makes the posture a field on the limit record because a
	// given organization may value availability or spend-safety differently for
	// a given product. The DEFAULT, however, encodes the principle that you do
	// not stop enforcing a hard cost ceiling just because it became inconvenient
	// to enforce.
	FailPosture FailPosture `yaml:"fail_posture"`

	// Reserve selects the reservation bias (09 §3.3). Empty derives it from
	// Enforcement: hard limits reserve worst-case, soft limits reserve typical.
	Reserve ReserveBias `yaml:"reserve"`

	// SoftAtBP is the warn threshold in basis points of Allowance — most
	// subjects carry a soft threshold below a hard one (soft at 80%, hard at
	// 100%) so operators and tenants get runway before the wall (09 §6.2).
	// Zero disables the near-limit signal.
	SoftAtBP int `yaml:"soft_at_bp"`

	// DegradeTier is the cost-tier ceiling handed to routing when OnExceed is
	// ActionDegrade (09 §6.4).
	DegradeTier string `yaml:"degrade_tier"`

	// Class scopes this limit to one workload class ("interactive", "batch").
	// Empty matches every class. Class is a MATCHER only — it selects whether the
	// limit applies to a request, and does not by itself name a separate meter.
	Class string `yaml:"class"`

	// Tag distinguishes limits that share a (subject, dimension, window) cell and
	// is part of the meter key. Capacity partitioning uses it to separate a
	// class's guaranteed floor from the shared burst pool (09 §9.1): two limits,
	// two meters, one cell.
	//
	// A limit that sets Class but no Tag gets Tag derived from Class at compile
	// time. Without that, two per-class limits on the same cell would silently
	// share one meter and each class would throttle the other — the exact
	// cross-tenant coupling this component exists to remove.
	Tag string `yaml:"tag"`

	// Group makes several limits ALTERNATIVES rather than conjuncts: a request
	// satisfies the group by fitting in any one of its members, tried in order.
	// This is how "draw from your guaranteed floor, and only if that is empty
	// draw from the shared burst pool" is expressed (09 §9.1). Empty means the
	// limit stands alone and must pass on its own.
	Group string `yaml:"group"`

	// Floor is headroom the holder of this limit may not consume — the slice of a
	// shared pool held for higher-priority classes (09 §9.2). It is what makes
	// priority a guarantee rather than a tiebreak: a batch request cannot drain
	// the pool below the interactive floor even when it arrives first, which is
	// precisely how the batch job won in Scenario B.
	Floor int64 `yaml:"floor"`
}

// bias returns the effective reservation bias (09 §3.3).
func (l Limit) bias() ReserveBias {
	if l.Reserve != "" {
		return l.Reserve
	}
	if l.Enforcement == EnforceHard {
		return BiasWorstCase
	}
	return BiasTypical
}

// action returns the effective on-exceed action, defaulting to reject.
func (l Limit) action() Action {
	if l.OnExceed == "" {
		return ActionReject
	}
	return l.OnExceed
}

// IsSpendCeiling reports whether this limit guards irreversible spend rather
// than recoverable throughput.
//
// This predicate is the pivot of ADR-0013 and the single most consequential
// line in the package: it decides which limits fail CLOSED when the shared store
// goes dark. Three things qualify, and each for a stated reason:
//
//   - Any hard limit on a CALENDAR period. A daily or monthly ceiling is a
//     spend cap whatever unit it is denominated in; tokens and dollars are the
//     same money one price table apart.
//   - Any hard limit on DimCost, in any window. A cost ceiling is money by
//     construction.
//   - Any hard limit on DimProviderQuota. Breaching the vendor's quota returns
//     429s that hurt every tenant on the account and are hard to attribute
//     (09 §2.1, §7) — unrecoverable in the same sense as spend, because the
//     damage lands on parties who did nothing wrong.
//
// Everything else — request rates, token RATE smoothing, concurrency, and every
// soft limit — protects contention and fairness, which is recoverable, and so
// fails open.
func (l Limit) IsSpendCeiling() bool {
	if l.Enforcement != EnforceHard {
		return false
	}
	switch {
	case l.Window.IsCalendar():
		return true
	case l.Dimension == DimCost:
		return true
	case l.Dimension == DimProviderQuota:
		return true
	default:
		return false
	}
}

// MeterKey renders the shared-store key for this limit against a concrete
// subject.
//
// The concrete subject is passed in rather than read from l.Subject because a
// wildcard limit is a template: every api-key gets its own meter, not a shared
// one.
func (l Limit) MeterKey(s Subject) string {
	var b strings.Builder
	b.WriteString("lim:")
	b.WriteString(string(l.Dimension))
	b.WriteByte(':')
	b.WriteString(s.String())
	b.WriteByte(':')
	b.WriteString(l.Window.key())
	if l.Tag != "" {
		b.WriteByte(':')
		b.WriteString(l.Tag)
	}
	return b.String()
}

// EstimatePolicy tunes the pre-flight estimate the limiter reserves against
// (09 §3.2).
//
// Estimate quality determines how much waste the reservation mechanism carries,
// and its error distribution is itself a metric (09 §11) — systematic
// over-estimation means wasted headroom and spurious rejections, systematic
// under-estimation means chronic overshoot.
type EstimatePolicy struct {
	// DefaultMaxOutputTokens is the worst-case reserve when the caller declared
	// no max_tokens. Without a declared ceiling there is no safe upper bound, so
	// policy must supply one; a hard limit cannot reserve against "unknown".
	DefaultMaxOutputTokens int `yaml:"default_max_output_tokens"`

	// TypicalOutputTokens is the tight, p90-style reserve used for soft limits.
	TypicalOutputTokens int `yaml:"typical_output_tokens"`

	// BytesPerToken converts request body size into a pre-flight input-token
	// estimate. The limiter runs before normalization (04 §2.3) and so cannot
	// run the real tokenizer over the canonical form; a coarse divisor is the
	// deliberate price of shedding load at the cheapest possible point.
	BytesPerToken int `yaml:"bytes_per_token"`
}

func (e EstimatePolicy) withDefaults() EstimatePolicy {
	if e.DefaultMaxOutputTokens <= 0 {
		e.DefaultMaxOutputTokens = 4096
	}
	if e.TypicalOutputTokens <= 0 {
		e.TypicalOutputTokens = 512
	}
	if e.BytesPerToken <= 0 {
		e.BytesPerToken = 4
	}
	return e
}

// ReservationPolicy bounds the damage of a settle that never arrives (09 §3.5).
type ReservationPolicy struct {
	// TTL is how long a reservation may go unsettled before the sweep presumes
	// it orphaned and refunds it. A reservation is a decrement some later event
	// is responsible for correcting; if that event is lost — the instance
	// crashed after reserving, the provider connection died — the quota is
	// leaked permanently and the subject is throttled despite consuming
	// nothing. The TTL converts a permanent leak into a bounded one.
	//
	// It is set from the request-timeout distribution, comfortably longer than
	// the longest legitimate request, because refunding a reservation that is
	// genuinely still in flight briefly under-counts.
	TTL time.Duration `yaml:"ttl"`

	// SweepBatch bounds how many orphans one sweep pass reclaims, so recovery
	// cannot itself become a load spike against the store.
	SweepBatch int `yaml:"sweep_batch"`
}

func (r ReservationPolicy) withDefaults() ReservationPolicy {
	if r.TTL <= 0 {
		r.TTL = 5 * time.Minute
	}
	if r.SweepBatch <= 0 {
		r.SweepBatch = 128
	}
	return r
}

// Policy is the limiter's complete configuration: the sparse limit matrix, the
// capacity partitions that make isolation structural, and the knobs governing
// estimation, reservation lifetime, and degraded operation.
type Policy struct {
	Limits     []Limit             `yaml:"limits"`
	Partitions []CapacityPartition `yaml:"capacity"`

	Estimate    EstimatePolicy    `yaml:"estimate"`
	Reservation ReservationPolicy `yaml:"reservation"`
	Degraded    EscalationPolicy  `yaml:"degraded"`

	// Currency labels MicroCents figures in headers and errors. It is a label,
	// never a conversion: the limiter does no FX.
	Currency string `yaml:"currency"`

	// ProviderAccount is the default account whose vendor quota this gateway
	// protects, used when the caller cannot yet name one (see Lineage).
	ProviderAccount string `yaml:"provider_account"`
}

// Compiled is a validated Policy indexed for request-time resolution.
//
// Resolution happens on the hot path, so it must not allocate a policy scan per
// request or parse a timezone per request. Compiling once at config-swap time is
// what keeps the limiter inside its slice of the latency budget (09 §10).
type Compiled struct {
	policy Policy

	// bySubjectType indexes limits by the subject type they attach to, so
	// resolving a lineage is one map lookup per rung instead of a full scan.
	bySubjectType map[SubjectType][]Limit

	// namedCells records which (subject type, subject id, cell) triples carry an
	// EXPLICIT limit, so wildcard precedence is a lookup rather than a per-request
	// pre-pass. It exists purely to keep resolution allocation-free: building this
	// set on every request would put two map allocations on the hottest path in the
	// gateway, and the limiter's whole claim to being cheap enough not to route
	// around rests on not doing things like that (09 §10).
	namedCells map[SubjectType]map[string]map[string]struct{}

	// locations caches resolved timezones by window key.
	locations map[string]*time.Location
}

// Policy returns the compiled policy's source configuration.
func (c *Compiled) Policy() Policy { return c.policy }

// Validate checks the policy for the mistakes that are cheap to catch now and
// expensive to discover at 3am.
//
// It follows the same discipline as config.Validate: a policy error an operator
// can fix now beats a mis-enforced limit under load, so validation is
// deliberately strict about anything that would silently change enforcement
// semantics.
func (p Policy) Validate() error {
	for i, l := range p.Limits {
		if _, ok := subjectDepth[l.Subject.Type]; !ok {
			return fmt.Errorf("limiter: limits[%d] has unknown subject type %q", i, l.Subject.Type)
		}
		if l.Subject.ID == "" {
			return fmt.Errorf("limiter: limits[%d] must set subject.id (use %q for a per-subject default)", i, Wildcard)
		}
		switch l.Dimension {
		case DimRequests, DimTokens, DimCost, DimConcurrency, DimProviderQuota:
		default:
			return fmt.Errorf("limiter: limits[%d] has unknown dimension %q", i, l.Dimension)
		}
		if l.Allowance <= 0 {
			return fmt.Errorf("limiter: limits[%d] allowance must be positive", i)
		}
		if l.Burst < 0 {
			return fmt.Errorf("limiter: limits[%d] burst must not be negative", i)
		}
		switch l.Enforcement {
		case EnforceHard, EnforceSoft:
		default:
			return fmt.Errorf("limiter: limits[%d] enforcement must be %q or %q", i, EnforceHard, EnforceSoft)
		}
		switch l.action() {
		case ActionReject, ActionDegrade, ActionQueue:
		default:
			return fmt.Errorf("limiter: limits[%d] has unknown on_exceed %q", i, l.OnExceed)
		}
		switch l.FailPosture {
		case "", FailOpen, FailClosed:
		default:
			return fmt.Errorf("limiter: limits[%d] has unknown fail_posture %q", i, l.FailPosture)
		}
		switch l.bias() {
		case BiasWorstCase, BiasTypical:
		default:
			return fmt.Errorf("limiter: limits[%d] has unknown reserve bias %q", i, l.Reserve)
		}
		if l.SoftAtBP < 0 || l.SoftAtBP > 10_000 {
			return fmt.Errorf("limiter: limits[%d] soft_at_bp must be within [0, 10000]", i)
		}
		// A floor at or above the allowance would exclude its holder permanently
		// rather than throttle it, which is a different thing from reserving
		// headroom and is never what an operator means.
		if l.Floor < 0 || (l.Floor > 0 && l.Floor >= l.Allowance) {
			return fmt.Errorf("limiter: limits[%d] floor must be within [0, allowance)", i)
		}
		if l.OnExceed == ActionDegrade && l.DegradeTier == "" {
			return fmt.Errorf("limiter: limits[%d] uses on_exceed degrade but sets no degrade_tier", i)
		}
		// A concurrency limit is a gauge, not a flow: it has no window because
		// nothing refills — a slot is released when the request finishes.
		// Accepting a window here would imply refill semantics the store does
		// not apply, which is exactly the kind of silent mismatch that makes a
		// limiter untrustworthy.
		if l.Dimension == DimConcurrency {
			if l.Window.IsCalendar() || l.Window.Interval != 0 {
				return fmt.Errorf("limiter: limits[%d] is a concurrency gauge and must not set a window", i)
			}
			continue
		}
		if !l.Window.IsCalendar() {
			if l.Window.Interval <= 0 {
				return fmt.Errorf("limiter: limits[%d] must set window.interval or window.period", i)
			}
		} else {
			switch l.Window.Period {
			case PeriodDaily, PeriodMonthly:
			default:
				return fmt.Errorf("limiter: limits[%d] has unknown window.period %q", i, l.Window.Period)
			}
			if _, err := l.Window.location(); err != nil {
				return fmt.Errorf("limiter: limits[%d]: %w", i, err)
			}
		}
	}
	for i, part := range p.Partitions {
		if err := part.validate(); err != nil {
			return fmt.Errorf("limiter: capacity[%d]: %w", i, err)
		}
	}
	return nil
}

// Compile validates the policy and builds its request-time index.
func (p Policy) Compile() (*Compiled, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	p.Estimate = p.Estimate.withDefaults()
	p.Reservation = p.Reservation.withDefaults()
	p.Degraded = p.Degraded.withDefaults()
	if p.Currency == "" {
		p.Currency = "USD"
	}

	c := &Compiled{
		policy:        p,
		bySubjectType: make(map[SubjectType][]Limit, len(subjectDepth)),
		namedCells:    make(map[SubjectType]map[string]map[string]struct{}, len(subjectDepth)),
		locations:     make(map[string]*time.Location),
	}

	// Capacity partitions expand into ordinary limits — a guaranteed floor per
	// class plus a shared burst pool — so the isolation mechanism rides the same
	// atomic primitive as everything else rather than being a second enforcement
	// path (see capacity.go).
	limits := make([]Limit, 0, len(p.Limits)+len(p.Partitions)*4)
	limits = append(limits, p.Limits...)
	for _, part := range p.Partitions {
		limits = append(limits, part.expand()...)
	}

	for _, l := range limits {
		// A per-class limit gets its own meter by default, so two classes on one
		// cell cannot silently contend on a single counter.
		if l.Tag == "" && l.Class != "" {
			l.Tag = "class:" + l.Class
		}
		c.bySubjectType[l.Subject.Type] = append(c.bySubjectType[l.Subject.Type], l)
		if l.Subject.ID != Wildcard {
			byID := c.namedCells[l.Subject.Type]
			if byID == nil {
				byID = make(map[string]map[string]struct{}, 4)
				c.namedCells[l.Subject.Type] = byID
			}
			cells := byID[l.Subject.ID]
			if cells == nil {
				cells = make(map[string]struct{}, 4)
				byID[l.Subject.ID] = cells
			}
			cells[cellKey(l)] = struct{}{}
		}
		if l.Window.IsCalendar() {
			loc, err := l.Window.location()
			if err != nil {
				return nil, err
			}
			c.locations[l.Window.key()] = loc
		}
	}
	return c, nil
}

// resolve returns every limit binding a request, in lineage order (root-first),
// paired with the concrete subject it applies to.
//
// Precedence within a (subject type, dimension, window) cell: an explicitly
// named subject WINS over a wildcard template. A team that negotiated its own
// ceiling should get that ceiling, not the org default on top of it — stacking
// both would silently enforce the tighter of two numbers an operator believes
// they replaced.
func (c *Compiled) resolve(lineage []Subject, class string) []boundLimit {
	out := make([]boundLimit, 0, 8)
	for _, subj := range lineage {
		candidates := c.bySubjectType[subj.Type]
		if len(candidates) == 0 {
			continue
		}
		named := c.namedCells[subj.Type][subj.ID]
		for _, l := range candidates {
			if !matchesClass(l, class) {
				continue
			}
			switch l.Subject.ID {
			case subj.ID:
			case Wildcard:
				if _, overridden := named[cellKey(l)]; overridden {
					continue
				}
			default:
				continue
			}
			out = append(out, boundLimit{Limit: l, Subject: subj})
		}
	}
	return out
}

// boundLimit is a limit paired with the concrete subject it was resolved
// against — the pairing a wildcard template needs before it names a meter.
type boundLimit struct {
	Limit   Limit
	Subject Subject
}

func (b boundLimit) meterKey() string { return b.Limit.MeterKey(b.Subject) }

func cellKey(l Limit) string {
	return string(l.Dimension) + "|" + l.Window.key() + "|" + l.Tag + "|" + l.Class
}

func matchesClass(l Limit, class string) bool {
	return l.Class == "" || l.Class == class
}

// periodEnd returns the instant the given calendar window's current period
// rolls over.
//
// The calendar arithmetic lives here, in Go, rather than in the shared store's
// script: timezones, month lengths, and DST are exactly the kind of thing a Lua
// script should never be asked to know. The store receives only the resulting
// instant and compares it with the one it recorded, which is enough to detect
// "the period rolled" without understanding calendars at all.
func (c *Compiled) periodEnd(w LimitWindow, now time.Time) time.Time {
	loc := c.locations[w.key()]
	if loc == nil {
		loc = time.UTC
	}
	t := now.In(loc)
	switch w.Period {
	case PeriodMonthly:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, 1, 0)
	default: // PeriodDaily
		return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
	}
}

// EstimateInputTokens converts a raw request body size into the pre-flight input
// estimate (04 §2.3).
//
// It is deliberately crude. The limiter runs before normalization so that a
// rejected request costs one identity resolution and a handful of counter reads
// — no tokenizer pass over a canonical form that was never built, no embedding,
// no routing decision. Trading estimate precision for that is the whole reason
// the stage sits where it does; pretending otherwise by tokenizing here would
// move the cost back onto the requests the limiter exists to shed cheaply.
func (p Policy) EstimateInputTokens(bodyBytes int) int {
	per := p.Estimate.withDefaults().BytesPerToken
	if bodyBytes <= 0 {
		return 0
	}
	return (bodyBytes + per - 1) / per
}
