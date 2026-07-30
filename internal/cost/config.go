package cost

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Config is the cost subsystem's slice of the gateway configuration
// (FR-COST-006, FR-CFG-001).
//
// It is defined here rather than in internal/config so this package stays
// self-contained and so the price schema lives next to the code that interprets
// it; the gateway's Config embeds it as a `cost:` block. Pricing MUST be
// configuration and MUST be versioned — that is the requirement that keeps a
// price change a config update and keeps historical cost computed at the price
// that applied when the call was made.
type Config struct {
	// Org names the top of the attribution hierarchy (§5.1). It is deployment
	// state rather than credential state — auth.Principal deliberately carries
	// only what the key grants — and in a single-tenant install it is constant.
	Org string `yaml:"org"`

	Pricing PricingConfig `yaml:"pricing"`

	Estimator EstimatorConfig `yaml:"estimator"`

	Emitter EmitterConfig `yaml:"emitter"`

	// BaselineModel is the counterfactual routing savings are measured against
	// (§6.2), as `provider/model`. It must be STABLE: a moving baseline makes
	// savings unfalsifiable, so changing it is a deliberate act that
	// discontinues the series rather than a tuning knob.
	BaselineModel string `yaml:"baseline_model"`
}

// PricingConfig is a versioned price table as data (§4).
type PricingConfig struct {
	// Version is stamped onto every record priced by this table (§4.2). Reusing
	// a version for different content is refused at load time, because that is
	// exactly the silent re-pricing of history the versioning exists to prevent.
	Version string `yaml:"version"`

	// Currency is the canonical currency every row and every record is
	// denominated in (§2.1).
	Currency string `yaml:"currency"`

	// PublishedAt records when this version was cut, for audit.
	PublishedAt string `yaml:"published_at"`

	Rates []RateConfig `yaml:"rates"`
}

// RateConfig is one price row.
//
// Every money field is a STRING, not a YAML number. A YAML scalar like `5.00`
// decodes to a float64, which reintroduces the representation error Money exists
// to eliminate — and it would do so at the one point where the whole ledger's
// accuracy is established. Quoting the price keeps the config file the
// authoritative decimal.
type RateConfig struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`

	// Unit is the billing basis: token (default), request, image, second,
	// gpu_second (§4.3).
	Unit string `yaml:"unit"`

	// Basis is `metered` for a vendor-billed rate or `modeled` for an amortized
	// one (§4.4). It defaults to metered, and to modeled when the amortization
	// inputs below are supplied.
	Basis string `yaml:"basis"`

	// Per-million-token prices, for unit `token`.
	InputPerMTok       string `yaml:"input_per_mtok"`
	OutputPerMTok      string `yaml:"output_per_mtok"`
	CachedInputPerMTok string `yaml:"cached_input_per_mtok"`

	// PerUnit is the single price for every non-token unit.
	PerUnit string `yaml:"per_unit"`

	// The self-hosted amortization inputs (§4.4). When both are set, the
	// synthetic per-million-token input and output prices are DERIVED from them
	// rather than stated, so the utilization assumption behind the figure is
	// visible in configuration instead of pre-baked into a number nobody can
	// audit. Supplying these implies basis `modeled`.
	GPUHourlyCost string `yaml:"gpu_hourly_cost"`
	TokensPerHour int64  `yaml:"tokens_per_hour"`

	// FixedCapacityPerHour is the deployment's fixed hourly cost, recorded
	// separately from the synthetic per-token rate (§4.4) so FinOps can see that
	// a team using 5% of a reserved cluster still owes a share of the idle
	// capacity.
	FixedCapacityPerHour string `yaml:"fixed_capacity_per_hour"`

	// EffectiveFrom is an RFC 3339 date or timestamp. Rows are append-only: a
	// price change is a new row with a later date, never an edit to this one
	// (§4.2).
	EffectiveFrom string `yaml:"effective_from"`
}

// EstimatorConfig tunes the pre-call estimate (§3, 04 §2.3).
type EstimatorConfig struct {
	// BytesPerToken is the length-based divisor the limiter's pre-normalization
	// estimate uses.
	BytesPerToken int `yaml:"bytes_per_token"`

	// OutputPriorTokens is the output-length prior used when the caller declared
	// no max_tokens.
	OutputPriorTokens int `yaml:"output_prior_tokens"`
}

// EmitterConfig tunes the bounded buffer and flush cadence (§10.2). The three
// numbers together ARE the bound on how much cost data a crash can lose, which
// is why they are operator-visible rather than compiled in.
type EmitterConfig struct {
	Buffer        int           `yaml:"buffer"`
	BatchSize     int           `yaml:"batch_size"`
	FlushInterval time.Duration `yaml:"flush_interval"`
	WriteTimeout  time.Duration `yaml:"write_timeout"`
}

// Defaults returns a configuration whose every field is set to a safe value,
// with the seeded price table as its pricing.
func Defaults() Config {
	return Config{
		Org: "default",
		Pricing: PricingConfig{
			Version:  SeedTableVersion,
			Currency: "USD",
		},
		Estimator: EstimatorConfig{
			BytesPerToken:     DefaultEstimator().BytesPerToken,
			OutputPriorTokens: DefaultEstimator().OutputPriorTokens,
		},
		Emitter: EmitterConfig{
			Buffer:        DefaultEmitterOptions().Buffer,
			BatchSize:     DefaultEmitterOptions().BatchSize,
			FlushInterval: DefaultEmitterOptions().FlushInterval,
			WriteTimeout:  DefaultEmitterOptions().WriteTimeout,
		},
	}
}

// Table builds the immutable price table this configuration describes.
//
// An empty rate list yields the seeded table rather than an empty one, so a
// deployment that has not yet ingested a rate card still meters at a defensible
// price instead of emitting a stream of unpriced records.
func (c PricingConfig) Table() (*Table, error) {
	if len(c.Rates) == 0 {
		return SeedTable(), nil
	}

	version := c.Version
	if version == "" {
		return nil, fmt.Errorf("cost.pricing.version is required: it is stamped on every record (15 §4.2)")
	}
	currency := c.Currency
	if currency == "" {
		currency = "USD"
	}

	publishedAt := time.Time{}
	if c.PublishedAt != "" {
		t, err := parseEffective(c.PublishedAt)
		if err != nil {
			return nil, fmt.Errorf("cost.pricing.published_at: %w", err)
		}
		publishedAt = t
	}

	rows := make([]Rate, 0, len(c.Rates))
	for i, rc := range c.Rates {
		r, err := rc.rate(currency)
		if err != nil {
			return nil, fmt.Errorf("cost.pricing.rates[%d] (%s/%s): %w", i, rc.Provider, rc.Model, err)
		}
		rows = append(rows, r)
	}
	return NewTable(version, publishedAt, currency, rows)
}

func (rc RateConfig) rate(currency string) (Rate, error) {
	money := func(field, s string) (Money, error) {
		if s == "" {
			return 0, nil
		}
		m, err := ParseMoney(s)
		if err != nil {
			return 0, fmt.Errorf("%s: %w", field, err)
		}
		return m, nil
	}

	r := Rate{
		Provider: rc.Provider,
		Model:    rc.Model,
		Unit:     Unit(rc.Unit),
		Basis:    Basis(rc.Basis),
		Currency: currency,
	}
	if r.Unit == "" {
		r.Unit = UnitToken
	}

	var err error
	if r.InputPerMTok, err = money("input_per_mtok", rc.InputPerMTok); err != nil {
		return Rate{}, err
	}
	if r.OutputPerMTok, err = money("output_per_mtok", rc.OutputPerMTok); err != nil {
		return Rate{}, err
	}
	if r.CachedInputPerMTok, err = money("cached_input_per_mtok", rc.CachedInputPerMTok); err != nil {
		return Rate{}, err
	}
	if r.PerUnit, err = money("per_unit", rc.PerUnit); err != nil {
		return Rate{}, err
	}
	if r.FixedCapacityPerHour, err = money("fixed_capacity_per_hour", rc.FixedCapacityPerHour); err != nil {
		return Rate{}, err
	}

	if rc.GPUHourlyCost != "" || rc.TokensPerHour != 0 {
		hourly, err := money("gpu_hourly_cost", rc.GPUHourlyCost)
		if err != nil {
			return Rate{}, err
		}
		synthetic, err := SyntheticTokenRate(hourly, rc.TokensPerHour)
		if err != nil {
			return Rate{}, err
		}
		// A self-hosted GPU does not distinguish input from output work in what
		// it costs to run, so the derived rate applies to both. Stating that
		// here — rather than letting an operator invent a split — keeps the
		// synthetic figure traceable to the one measurement behind it.
		r.InputPerMTok = synthetic
		r.OutputPerMTok = synthetic
		r.CachedInputPerMTok = 0
		r.TokensPerHourAssumed = rc.TokensPerHour
		r.Basis = BasisModeled
		if r.Unit == "" {
			r.Unit = UnitToken
		}
	}
	if r.Basis == "" {
		r.Basis = BasisMetered
	}
	if r.Basis != BasisMetered && r.Basis != BasisModeled {
		return Rate{}, fmt.Errorf("basis %q must be %q or %q", r.Basis, BasisMetered, BasisModeled)
	}

	if rc.EffectiveFrom == "" {
		return Rate{}, fmt.Errorf(
			"effective_from is required: a row without one cannot be ordered against " +
				"its predecessors, and pricing history must be resolvable by date (15 §4.2)")
	}
	if r.EffectiveFrom, err = parseEffective(rc.EffectiveFrom); err != nil {
		return Rate{}, fmt.Errorf("effective_from: %w", err)
	}
	return r, nil
}

// parseEffective accepts a bare date or a full RFC 3339 timestamp, because a
// rate card is authored in dates and a migration boundary occasionally needs an
// hour.
func parseEffective(s string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC(), nil
	}
	t, err := time.Parse("2006-01-02", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%q is not an RFC 3339 timestamp or a YYYY-MM-DD date", s)
	}
	return t.UTC(), nil
}

// EstimatorOpt builds the Estimator this configuration describes.
func (c EstimatorConfig) EstimatorOpt() Estimator {
	e := DefaultEstimator()
	if c.BytesPerToken > 0 {
		e.BytesPerToken = c.BytesPerToken
	}
	if c.OutputPriorTokens > 0 {
		e.OutputPriorTokens = c.OutputPriorTokens
	}
	return e
}

// Options builds the EmitterOptions this configuration describes.
func (c EmitterConfig) Options() EmitterOptions {
	return EmitterOptions{
		Buffer:        c.Buffer,
		BatchSize:     c.BatchSize,
		FlushInterval: c.FlushInterval,
		WriteTimeout:  c.WriteTimeout,
	}
}

// Validate checks the configuration before it takes effect (FR-CFG-004).
//
// It fails at apply time rather than at request time, on the same reasoning
// config.Validate applies to dangling model references: a malformed price is an
// operator error they can fix now, and a stream of unpriced records discovered at
// month-end is one they cannot.
func (c Config) Validate() error {
	if _, err := c.Pricing.Table(); err != nil {
		return err
	}
	if c.Emitter.BatchSize < 0 || c.Emitter.Buffer < 0 {
		return fmt.Errorf("cost.emitter buffer and batch_size must not be negative")
	}
	if c.Estimator.BytesPerToken < 0 || c.Estimator.OutputPriorTokens < 0 {
		return fmt.Errorf("cost.estimator values must not be negative")
	}
	return nil
}

// Meter is the assembled cost subsystem: the price store, the estimator, and the
// emitter, built from one configuration.
//
// It exists so the gateway wires ONE object into the pipeline rather than three,
// and so the pinning discipline is available as a single call: Ledger takes the
// table Meter pinned for a request, which is what keeps a mid-request rate-card
// swap from pricing two attempts of one request under two versions.
type Meter struct {
	Store     *Store
	Estimator Estimator
	Emitter   *Emitter
	Org       string

	baselineProvider string
	baselineModel    string
}

// NewMeter assembles the subsystem over a sink.
func NewMeter(c Config, sink Sink) (*Meter, error) {
	table, err := c.Pricing.Table()
	if err != nil {
		return nil, err
	}
	store, err := NewStore(table)
	if err != nil {
		return nil, err
	}

	m := &Meter{
		Store:     store,
		Estimator: c.Estimator.EstimatorOpt(),
		Emitter:   NewEmitter(sink, c.Emitter.Options()),
		Org:       c.Org,
	}
	if c.BaselineModel != "" {
		p, mod, ok := splitTarget(c.BaselineModel)
		if !ok {
			// Stop the flush goroutine we already started, so a configuration
			// error does not leak it.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			_ = m.Emitter.Close(ctx)
			return nil, fmt.Errorf("cost.baseline_model %q must be \"provider/model\"", c.BaselineModel)
		}
		m.baselineProvider, m.baselineModel = p, mod
	}
	return m, nil
}

// Ledger opens a per-request ledger, pinning the currently active price table for
// the request's lifetime.
//
// A Table the caller has already set is respected, so a backfill or a replay can
// deliberately price against a specific archived version.
func (m *Meter) Ledger(opts LedgerOptions) *Ledger {
	if opts.Table == nil {
		opts.Table = m.Store.Table()
	}
	return NewLedger(opts)
}

// BaselineCost prices a record's actual tokens against the configured baseline
// model (§6.2), from the same table version the record was priced under so the
// counterfactual is reproducible.
func (m *Meter) BaselineCost(rec Record) (Money, bool) {
	if m.baselineModel == "" {
		return 0, false
	}
	t, ok := m.Store.Archive().Table(rec.PricingVersion)
	if !ok {
		return 0, false
	}
	rate, ok := t.Lookup(m.baselineProvider, m.baselineModel, rec.TimestampStart)
	if !ok {
		return 0, false
	}
	return rate.Cost(rec.InputTokens, rec.OutputTokens, rec.CachedTokens, rec.BilledUnits), true
}

// Close stops the emitter, draining what it holds within the context's bound.
func (m *Meter) Close(ctx context.Context) error { return m.Emitter.Close(ctx) }

func splitTarget(s string) (provider, model string, ok bool) {
	p, m, found := strings.Cut(s, "/")
	if !found || p == "" || m == "" {
		return "", "", false
	}
	return p, m, true
}
