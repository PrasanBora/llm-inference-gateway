package reliability

import "time"

// Config is the whole reliability policy, shaped to be embedded in the gateway's
// configuration snapshot as one `reliability:` block (ADR-0014).
//
// Everything here is POLICY, not code, for the reason 12 §6.6 gives: a breaker or a
// retry budget that needed a deploy to retune would be useless during the incident
// when retuning is what you need. The gateway reads it from an in-process snapshot
// and never from a config store on the request path.
type Config struct {
	// DefaultTier names the workload class used when a request does not select one.
	DefaultTier string `yaml:"default_tier"`

	// Tiers are the workload postures of 11 §6.2 and §14.2.
	//
	// The single most important thing this map expresses is that the
	// aggressive-vs-conservative failover posture is NOT a global constant. An
	// interactive coding assistant wants a small attempt budget and a tight
	// deadline, because the user is waiting and a fast clean failure beats a slow
	// rescued one. A batch content pipeline wants the opposite: cost of failure is a
	// delayed row, so exhausting the cheap target is worth the latency. Hard-coding
	// either posture makes the gateway wrong for half its traffic.
	Tiers map[string]Tier `yaml:"tiers"`

	// Breaker is the default target-class health policy (12 §6.5).
	Breaker BreakerConfig `yaml:"breaker"`

	// BreakerTargets overrides the breaker policy per target, keyed by
	// "provider:model" or "provider:model@region" — the same string Key.String
	// produces, which is the same tuple routing names a candidate with (12 §4.1).
	// The parameter that most often needs a per-target value is
	// LatencyTripThreshold, since "too slow" is a property of the workload the
	// target serves, not of the breaker.
	BreakerTargets map[string]BreakerConfig `yaml:"breaker_targets"`

	// Shared configures the fleet-wide health signal and probe token (12 §5).
	Shared SharedConfig `yaml:"shared"`

	// Shed configures admission control.
	Shed ShedConfig `yaml:"shed"`

	// Idempotency configures the retry-safety key space (05 §2.4).
	Idempotency IdemConfig `yaml:"idempotency"`
}

// Tier is one workload class's failover posture.
type Tier struct {
	Retry  RetryConfig  `yaml:"retry"`
	Budget BudgetConfig `yaml:"budget"`

	// FirstTokenTimeout is the streaming resilience boundary (10 §9): the only
	// stream timeout whose expiry lands inside the transparently-recoverable window,
	// and therefore the only one that can trigger failover instead of termination.
	FirstTokenTimeout time.Duration `yaml:"first_token_timeout"`
}

// TierInteractive and TierBatch are the two classes 01 §4.2 and 11 §6.2 name.
const (
	TierInteractive = "interactive"
	TierBatch       = "batch"
)

// DefaultConfig is the safe starting posture.
//
// The numbers are chosen against 11 §6.2 and 12 §6.5 and are a POSTURE, not a claim
// of optimality: bias toward not amplifying over reacting fast, because a slightly
// late trip costs a bounded number of extra failed requests that failover absorbs,
// where a false trip sheds healthy capacity and dumps load onto the backup.
func DefaultConfig() Config {
	return Config{
		DefaultTier: TierInteractive,
		Tiers: map[string]Tier{
			TierInteractive: {
				// Aggressive: one retry, then move on. The user is waiting, and a
				// fresh target is a better bet than a second try at one that just
				// failed.
				Retry: RetryConfig{
					MaxAttempts: 2, BaseBackoff: 100 * time.Millisecond,
					MaxBackoff: 2 * time.Second, BackoffMultiplier: 2,
				},
				Budget: BudgetConfig{
					// Three total attempts caps one request's cost multiplier at 3x
					// no matter how long the candidate list is. This is the single
					// most important number in the file (11 §6.1).
					MaxAttempts: 3, PerAttempt: 30 * time.Second,
					MinViable: 250 * time.Millisecond, RequestTimeout: 60 * time.Second,
					LateTimeoutPercent: 80,
				},
				FirstTokenTimeout: 15 * time.Second,
			},
			TierBatch: {
				// Conservative: exhaust the cheap target before paying for the
				// expensive one, and tolerate the latency that costs.
				Retry: RetryConfig{
					MaxAttempts: 3, BaseBackoff: 500 * time.Millisecond,
					MaxBackoff: 15 * time.Second, BackoffMultiplier: 2,
				},
				Budget: BudgetConfig{
					MaxAttempts: 5, PerAttempt: 120 * time.Second,
					MinViable: time.Second, RequestTimeout: 10 * time.Minute,
					LateTimeoutPercent: 90,
				},
				FirstTokenTimeout: 60 * time.Second,
			},
		},
		Breaker: BreakerConfig{
			TripThresholdPercent: 50,
			VolumeThreshold:      20,
			ConsecutiveThreshold: 5,
			Window:               30 * time.Second,
			WindowSlots:          6,
			ResetTimeout:         10 * time.Second,
			ResetTimeoutMax:      5 * time.Minute,
			ResetBackoffFactor:   2,
			SuccessThreshold:     3,
			TrialMaxConcurrent:   3,
			LatencyQuantile:      95,
			// Latency tripping is OFF by default (12 §11): it catches the
			// degraded-but-not-erroring provider that error rate alone misses
			// entirely, and it carries real false-positive risk, so it is opted into
			// per target class rather than imposed on every one.
			LatencyTripThreshold: 0,
			RampSchedule:         []int{10, 25, 50, 100},
			RampStep:             5 * time.Second,
		},
		Shared: SharedConfig{
			Enabled:              false,
			PublishInterval:      time.Second,
			Timeout:              250 * time.Millisecond,
			ProbeTokenTTL:        10 * time.Second,
			Window:               30 * time.Second,
			WindowSlots:          6,
			VolumeThreshold:      50,
			TripThresholdPercent: 50,
			Cooldown:             10 * time.Second,
		},
		Shed: ShedConfig{
			MaxInFlight:      0,
			SecondaryPercent: 50,
			RetryAfter:       time.Second,
		},
		Idempotency: IdemConfig{
			Retention:    24 * time.Hour,
			MaxKeyLength: 255,
		},
	}
}

func (c Config) withDefaults() Config {
	def := DefaultConfig()
	if c.DefaultTier == "" {
		c.DefaultTier = def.DefaultTier
	}
	if len(c.Tiers) == 0 {
		c.Tiers = def.Tiers
	}
	normalized := make(map[string]Tier, len(c.Tiers))
	for name, t := range c.Tiers {
		t.Retry = t.Retry.withDefaults()
		t.Budget = t.Budget.withDefaults()
		if t.FirstTokenTimeout <= 0 {
			t.FirstTokenTimeout = 30 * time.Second
		}
		normalized[name] = t
	}
	c.Tiers = normalized
	c.Breaker = c.Breaker.withDefaults()
	c.Shared = c.Shared.withDefaults()
	c.Shed = c.Shed.withDefaults()
	c.Idempotency = c.Idempotency.withDefaults()
	return c
}

// tier resolves a workload class, falling back to the default rather than to zero
// values. A misspelled tier name must not silently produce an unbounded retry
// policy.
func (c Config) tier(name string) Tier {
	if t, ok := c.Tiers[name]; ok {
		return t
	}
	if t, ok := c.Tiers[c.DefaultTier]; ok {
		return t
	}
	return DefaultConfig().Tiers[TierInteractive]
}

// ApplyBreakerTargets pushes per-target overrides into a breaker. It is called on
// construction and again on every config reload (12 §6.6).
func (c Config) ApplyBreakerTargets(b *Breaker) {
	for raw, cfg := range c.BreakerTargets {
		k, ok := ParseKey(raw)
		if !ok {
			continue
		}
		b.Configure(k, cfg)
	}
}
