package cost

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestConfigDecodesTheDocumentedYAML pins the exact `cost:` block an operator
// writes and the gateway's Config embeds. It exists because the schema is the
// contract between this package and the config file: a renamed tag would be a
// silent fall-back to defaults rather than a load error, which for a PRICE table
// means metering quietly at the wrong rate.
func TestConfigDecodesTheDocumentedYAML(t *testing.T) {
	const body = `
org: acme
baseline_model: anthropic/claude-opus-5
pricing:
  version: rates-2026-07
  currency: USD
  published_at: 2026-07-01
  rates:
    # Money is quoted, always. An unquoted 5.00 decodes to a float64 and
    # reintroduces the representation error Money exists to eliminate.
    - provider: anthropic
      model: claude-opus-5
      unit: token
      input_per_mtok: "5.00"
      output_per_mtok: "25.00"
      cached_input_per_mtok: "0.50"
      effective_from: 2026-01-01
    - provider: anthropic
      model: claude-opus-5
      input_per_mtok: "6.00"
      output_per_mtok: "30.00"
      cached_input_per_mtok: "0.60"
      effective_from: 2026-06-01
    - provider: self-hosted
      model: llama-3.3-70b
      gpu_hourly_cost: "12.00"
      tokens_per_hour: 4000000
      fixed_capacity_per_hour: "12.00"
      effective_from: 2026-01-01
estimator:
  bytes_per_token: 4
  output_prior_tokens: 384
emitter:
  buffer: 4096
  batch_size: 128
  flush_interval: 250ms
  write_timeout: 3s
`

	cfg := Defaults()
	if err := yaml.Unmarshal([]byte(body), &cfg); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("validate: %v", err)
	}

	if cfg.Org != "acme" || cfg.BaselineModel != "anthropic/claude-opus-5" {
		t.Errorf("org/baseline = %q/%q", cfg.Org, cfg.BaselineModel)
	}
	if got := cfg.Estimator.EstimatorOpt().OutputPriorTokens; got != 384 {
		t.Errorf("output prior = %d, want 384", got)
	}
	opts := cfg.Emitter.Options()
	if opts.Buffer != 4096 || opts.BatchSize != 128 {
		t.Errorf("emitter bounds = %d/%d, want 4096/128", opts.Buffer, opts.BatchSize)
	}
	if opts.FlushInterval != 250*time.Millisecond || opts.WriteTimeout != 3*time.Second {
		t.Errorf("emitter durations = %v/%v, want 250ms/3s", opts.FlushInterval, opts.WriteTimeout)
	}

	table, err := cfg.Pricing.Table()
	if err != nil {
		t.Fatal(err)
	}
	if table.Version() != "rates-2026-07" {
		t.Errorf("version = %q, want rates-2026-07", table.Version())
	}

	// The two dated rows for one pairing are a price CHANGE, not a conflict, and
	// each applies only from its own effective date forward (§4.2).
	early, ok := table.Lookup("anthropic", "claude-opus-5", jan.AddDate(0, 2, 0))
	if !ok || early.InputPerMTok != usd(t, "5.00") {
		t.Errorf("March rate = %s, want 5.00", early.InputPerMTok)
	}
	late, ok := table.Lookup("anthropic", "claude-opus-5", jun.AddDate(0, 1, 0))
	if !ok || late.InputPerMTok != usd(t, "6.00") {
		t.Errorf("July rate = %s, want 6.00", late.InputPerMTok)
	}

	self, ok := table.Lookup("self-hosted", "llama-3.3-70b", jan)
	if !ok {
		t.Fatal("no self-hosted row")
	}
	if self.Basis != BasisModeled || self.InputPerMTok != usd(t, "3.00") {
		t.Errorf("self-hosted row = %s basis %q, want 3.00 modeled",
			self.InputPerMTok, self.Basis)
	}
}

func TestDefaultsMeterAtTheSeededRatesRatherThanUnpriced(t *testing.T) {
	// A deployment that has not yet ingested a rate card must still meter at a
	// defensible price instead of emitting a stream of unpriced records.
	cfg := Defaults()
	table, err := cfg.Pricing.Table()
	if err != nil {
		t.Fatal(err)
	}
	if table.Version() != SeedTableVersion {
		t.Errorf("default table version = %q, want the seed %q", table.Version(), SeedTableVersion)
	}
	if len(table.Rows()) == 0 {
		t.Error("the default table is empty; every record would be unpriced")
	}
}

func TestBaselineModelMustNameAConcreteTarget(t *testing.T) {
	// §6.2's counterfactual is priced against a concrete (provider, model); a bare
	// name would silently disable savings reporting.
	cfg := Defaults()
	cfg.BaselineModel = "claude-opus-5"
	if _, err := NewMeter(cfg, NewMemorySink()); err == nil {
		t.Error("a baseline without a provider was accepted")
	}
}
