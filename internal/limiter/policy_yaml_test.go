package limiter

import (
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestPolicyParsesFromYAML pins the configuration seam.
//
// The policy is meant to be embedded in the gateway's config file as a `limiter:`
// block and hot-reloaded through the same versioned snapshot as everything else
// (ADR-0014). That only works if the types decode from YAML, and the failure mode
// of getting it wrong is silent: an unparsed duration is a zero duration, and a
// limit with a zero window is a limit that either rejects everything or refills
// instantly. This test is the guard against shipping a schema the config loader
// cannot actually read.
func TestPolicyParsesFromYAML(t *testing.T) {
	const src = `
currency: USD
provider_account: openai-prod-a

estimate:
  default_max_output_tokens: 4096
  typical_output_tokens: 512
  bytes_per_token: 4

reservation:
  ttl: 5m
  sweep_batch: 128

degraded:
  expected_instances: 12
  tighten_after: 30s
  tighten_factor: 2
  fail_closed_after: 5m
  gauge_window: 1s

limits:
  - subject: {type: api-key, id: "*"}
    dimension: requests
    window: {interval: 1s}
    allowance: 50
    burst: 100
    enforcement: hard
    on_exceed: reject

  - subject: {type: team, id: support}
    dimension: cost
    window: {period: monthly, tz: America/New_York, rollover: false}
    allowance: 800000000000
    enforcement: hard
    soft_at_bp: 8000

  - subject: {type: api-key, id: "*"}
    dimension: concurrency
    allowance: 20
    enforcement: hard

capacity:
  - subject: {type: provider-account, id: openai-prod-a}
    dimension: tokens
    window: {interval: 1m}
    total: 2000000
    enforcement: hard
    shares:
      - {class: interactive, reserved_bp: 6000, priority: 10, pool_floor_bp: 5000, on_exceed: reject}
      - {class: batch, reserved_bp: 2000, priority: 1, on_exceed: queue}
`

	var p Policy
	if err := yaml.Unmarshal([]byte(src), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	if p.Reservation.TTL != 5*time.Minute {
		t.Errorf("reservation.ttl = %v, want 5m", p.Reservation.TTL)
	}
	if p.Degraded.FailClosedAfter != 5*time.Minute || p.Degraded.TightenAfter != 30*time.Second {
		t.Errorf("degraded = %+v", p.Degraded)
	}
	if p.Limits[0].Window.Interval != time.Second || p.Limits[0].Burst != 100 {
		t.Errorf("rate limit = %+v", p.Limits[0])
	}
	if p.Limits[1].Window.Period != PeriodMonthly || p.Limits[1].Window.TZ != "America/New_York" {
		t.Errorf("calendar window = %+v", p.Limits[1].Window)
	}
	if p.Limits[1].Allowance != 800_000_000_000 {
		t.Errorf("monthly budget = %d MicroCents, want 800000000000 ($8000)", p.Limits[1].Allowance)
	}
	if len(p.Partitions) != 1 {
		t.Fatalf("partitions = %+v", p.Partitions)
	}
	if p.Partitions[0].Shares[0].ReservedBP != 6_000 || p.Partitions[0].Shares[0].PoolFloorBP != 5_000 {
		t.Errorf("interactive share = %+v", p.Partitions[0].Shares[0])
	}
	if p.Partitions[0].Shares[1].OnExceed != ActionQueue {
		t.Errorf("batch on_exceed = %q, want %q", p.Partitions[0].Shares[1].OnExceed, ActionQueue)
	}

	if _, err := p.Compile(); err != nil {
		t.Fatalf("compile: %v", err)
	}
}
