package reliability

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/PrasanBora/llm-inference-gateway/internal/canonical"
	"github.com/redis/go-redis/v9"
)

func sharedTestConfig() SharedConfig {
	return SharedConfig{
		Enabled:              true,
		PublishInterval:      time.Millisecond,
		Timeout:              time.Second,
		ProbeTokenTTL:        30 * time.Second,
		Window:               30 * time.Second,
		WindowSlots:          6,
		VolumeThreshold:      10,
		TripThresholdPercent: 50,
		Cooldown:             10 * time.Second,
	}
}

// TestFleetConvergesWithoutEveryInstanceRelearning is the whole point of 12 §5.
//
// Instance B has seen almost nothing. Without a shared signal it would have to
// re-learn the outage on its own traffic, firing volume_threshold requests into a
// provider instance A already knows is dead — which at fleet scale is 12 §5.1's
// thousand wasted requests.
func TestFleetConvergesWithoutEveryInstanceRelearning(t *testing.T) {
	clock := newTestClock()
	store := NewMemoryStore()

	cfgA := sharedTestConfig()
	cfgA.InstanceID = "a"
	cfgB := sharedTestConfig()
	cfgB.InstanceID = "b"

	local := BreakerConfig{VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1 << 20}
	instA := NewBreaker(local, WithClock(clock.Now))
	instB := NewBreaker(local, WithClock(clock.Now))
	sigA := NewSharedSignal(cfgA, instA, store, Hooks{})
	sigB := NewSharedSignal(cfgB, instB, store, Hooks{})

	// Instance A absorbs the outage. Its own local thresholds are set impossibly
	// high, so any trip here can only have come from the fleet aggregate.
	feed(instA, testKey, 12, Observation{Code: canonical.CodeProviderUnavailable})
	// Instance B has seen a single healthy request against the same target.
	feed(instB, testKey, 1, Observation{Success: true})

	sigA.Tick(context.Background())
	sigB.Tick(context.Background())

	if got := instA.State(testKey); got != StateOpen {
		t.Fatalf("instance A state = %s, want open", got)
	}
	if got := instB.State(testKey); got != StateOpen {
		t.Fatalf("instance B state = %s, want open: the fleet aggregate must trip an "+
			"instance that has itself seen almost nothing (12 §5.3 step 4)", got)
	}
	if sigB.Stats().FleetTrips == 0 {
		t.Error("the fleet-induced trip must be counted")
	}
}

// TestExactlyOneInstanceProbes is the shared probe token of 12 §5.3 step 3. Without
// it, N instances each send TrialMaxConcurrent probes at a provider that just came
// back — a thundering herd onto the most fragile target in the fleet.
func TestExactlyOneInstanceProbes(t *testing.T) {
	clock := newTestClock()
	store := NewMemoryStore()

	local := BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1,
		ResetTimeout: 5 * time.Second, TrialMaxConcurrent: 2, SuccessThreshold: 5,
	}
	var signals []*SharedSignal
	var breakers []*Breaker
	for _, id := range []string{"a", "b", "c"} {
		cfg := sharedTestConfig()
		cfg.InstanceID = id
		b := NewBreaker(local, WithClock(clock.Now))
		breakers = append(breakers, b)
		signals = append(signals, NewSharedSignal(cfg, b, store, Hooks{}))
		feed(b, testKey, 1, Observation{Code: canonical.CodeProviderUnavailable})
	}
	for _, b := range breakers {
		if b.State(testKey) != StateOpen {
			t.Fatal("every instance should have tripped locally")
		}
	}

	// Before the cooldown, nobody probes.
	for _, s := range signals {
		s.Tick(context.Background())
	}
	for i, b := range breakers {
		if b.State(testKey) == StateHalfOpen {
			t.Fatalf("instance %d promoted before its cooldown elapsed", i)
		}
	}

	clock.Advance(6 * time.Second)
	for _, s := range signals {
		s.Tick(context.Background())
	}

	probing := 0
	for _, b := range breakers {
		if b.State(testKey) == StateHalfOpen {
			probing++
		}
	}
	if probing != 1 {
		t.Fatalf("%d of 3 instances entered half-open, want exactly 1: the shared token "+
			"is what bounds probe load fleet-wide rather than per instance", probing)
	}
}

// TestProbeGatingIsDroppedWhenTheStoreFails is the load-bearing half of "failure of
// the shared store must not fail the breaker" (12 §5.3). If gated instances kept
// waiting for a grant that can never arrive, a store outage would become a
// permanent, fleet-wide provider outage.
func TestProbeGatingIsDroppedWhenTheStoreFails(t *testing.T) {
	clock := newTestClock()
	cfg := sharedTestConfig()
	b := NewBreaker(BreakerConfig{
		VolumeThreshold: 1 << 20, ConsecutiveThreshold: 1, ResetTimeout: time.Second,
	}, WithClock(clock.Now))

	var degraded string
	sig := NewSharedSignal(cfg, b, brokenStore{}, Hooks{
		OnDegradation: func(_, kind, _ string) { degraded = kind },
	})

	feed(b, testKey, 1, Observation{Code: canonical.CodeProviderUnavailable})
	clock.Advance(2 * time.Second)

	sig.Tick(context.Background())

	if sig.Stats().StoreHealthy {
		t.Fatal("a failing store must be recorded as unhealthy")
	}
	if degraded != "breaker_shared_store_unavailable" {
		t.Errorf("degradation kind = %q, want the store-outage record", degraded)
	}
	if g := b.Allow(testKey); !g.Admit || !g.Probe {
		t.Fatalf("admit=%v probe=%v: with the shared store gone the breaker must fall "+
			"back to per-instance self-promotion rather than staying open forever",
			g.Admit, g.Probe)
	}
}

type brokenStore struct{}

func (brokenStore) Report(context.Context, time.Time, SharedConfig, map[string]Delta) (map[string]Health, error) {
	return nil, ErrSharedStoreUnavailable
}
func (brokenStore) AcquireProbe(context.Context, string, string, time.Duration) (bool, error) {
	return false, ErrSharedStoreUnavailable
}
func (brokenStore) ReleaseProbe(context.Context, string, string) error { return nil }
func (brokenStore) Force(context.Context, string, State, time.Time) error {
	return ErrSharedStoreUnavailable
}
func (brokenStore) Close() error { return nil }

func TestForcedFleetTripIsAdopted(t *testing.T) {
	clock := newTestClock()
	store := NewMemoryStore()
	cfg := sharedTestConfig()
	b := NewBreaker(BreakerConfig{}, WithClock(clock.Now))
	sig := NewSharedSignal(cfg, b, store, Hooks{})

	// Seed the key locally so the publisher has something to ask about, then force
	// it open the way the out-of-band quality detector of 12 §3.3 would.
	feed(b, testKey, 1, Observation{Success: true})
	if err := store.Force(context.Background(), testKey.String(), StateOpen, time.Time{}); err != nil {
		t.Fatalf("force: %v", err)
	}

	sig.Tick(context.Background())
	if got := b.State(testKey); got != StateOpen {
		t.Fatalf("state = %s, want open: an externally forced trip must reach every instance", got)
	}
	if g := b.Allow(testKey); g.Admit {
		t.Fatal("a forced-open target must not receive traffic")
	}
}

func TestKeyRoundTrips(t *testing.T) {
	for _, k := range []Key{
		{Provider: "anthropic", Model: "claude-sonnet-5"},
		{Provider: "openai", Model: "gpt-5.1", Region: "us-east-1"},
	} {
		got, ok := ParseKey(k.String())
		if !ok || got != k {
			t.Fatalf("ParseKey(%q) = %+v, %v; want %+v", k.String(), got, ok, k)
		}
	}
	if _, ok := ParseKey("nonsense"); ok {
		t.Error("a key with no provider separator must be rejected rather than guessed at")
	}
}

// TestRedisSharedStore exercises the production path. It is gated behind an env var
// because CI must not require a live Redis — an untestable production path is worse
// than a slow one, but a test suite that cannot run offline is worse than both.
func TestRedisSharedStore(t *testing.T) {
	addr := os.Getenv("RELIABILITY_TEST_REDIS")
	if addr == "" {
		t.Skip("set RELIABILITY_TEST_REDIS=host:port to exercise the Redis-backed store")
	}

	client := redis.NewClient(&redis.Options{Addr: addr})
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	if err := client.Ping(ctx).Err(); err != nil {
		t.Fatalf("redis unreachable: %v", err)
	}

	store := NewRedisStore(client, RedisOptions{HashTag: "breaker-test"})
	key := Key{Provider: "p", Model: "redis-" + time.Now().Format("150405.000")}.String()
	cfg := sharedTestConfig()
	now := time.Now()

	health, err := store.Report(ctx, now, cfg, map[string]Delta{
		key: {Observations: 12, TotalWeight: 24, FailWeight: 24},
	})
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	if h := health[key]; h.State != StateOpen {
		t.Fatalf("state = %s, want open at a 100%% failure rate over the volume gate", h.State)
	}

	ok, err := store.AcquireProbe(ctx, key, "a", 10*time.Second)
	if err != nil || !ok {
		t.Fatalf("first acquire = %v, %v; want the token", ok, err)
	}
	ok, err = store.AcquireProbe(ctx, key, "b", 10*time.Second)
	if err != nil {
		t.Fatalf("second acquire: %v", err)
	}
	if ok {
		t.Fatal("a second instance must not hold the probe token concurrently")
	}
	if err := store.ReleaseProbe(ctx, key, "b"); err != nil {
		t.Fatalf("release by a non-holder must be a no-op, got %v", err)
	}
	if ok, _ := store.AcquireProbe(ctx, key, "c", time.Second); ok {
		t.Fatal("a non-holder's release must not free the token")
	}
	if err := store.ReleaseProbe(ctx, key, "a"); err != nil {
		t.Fatalf("release: %v", err)
	}
	if ok, err := store.AcquireProbe(ctx, key, "c", time.Second); err != nil || !ok {
		t.Fatalf("after release the token must be available: %v, %v", ok, err)
	}
}

func TestSharedStoreErrorClassification(t *testing.T) {
	if !errors.Is(classifySharedError("report", errors.New("dial tcp: refused")), ErrSharedStoreUnavailable) {
		t.Error("a transport failure is an outage")
	}
	if errors.Is(classifySharedError("report", context.Canceled), ErrSharedStoreUnavailable) {
		t.Error("a cancelled request is not an outage: there is no posture left to take")
	}
}
