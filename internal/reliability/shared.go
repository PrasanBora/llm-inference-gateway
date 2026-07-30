package reliability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"
)

// Distributed circuit state (12 §5, ADR-0005).
//
// # Why a per-instance breaker is not enough
//
// The gateway is a stateless fleet: any request can land on any instance
// (ADR-0002). A textbook breaker holds its counters in process memory, which in a
// fleet means N independent breakers per target, each learning the same outage
// separately on its own slice of traffic. 12 §5.1 does the arithmetic: 50
// instances at volume_threshold 20 fire 1000 requests into a known-dead provider
// before the fleet as a whole stops, and in Half-Open those 50 instances each send
// TrialMaxConcurrent probes at a provider that just came back. A per-instance-only
// breaker reintroduces at the fleet layer the exact failure it prevents at the
// instance layer.
//
// # The hybrid, and the two things it buys
//
// 12 §5.3 resolves this as a hybrid, and this file is its second half:
//
//  1. The request-path DECISION stays local and in-memory (breaker.go), so it
//     costs microseconds and keeps working when the store is down.
//  2. Outcomes are published to a shared HEALTH SIGNAL out of band, and the fleet
//     aggregate can trip an instance that has itself seen only a couple of
//     failures — so the fleet converges in seconds instead of never.
//  3. The store owns a shared PROBE TOKEN, so Half-Open admits a fleet-wide
//     bounded number of trials rather than N × TrialMaxConcurrent.
//
// What is given up is strict consistency: there is a propagation window during
// which instances may disagree, and during it a few requests may reach a provider
// the fleet is about to shut off. The attempt budget (deadline.go) bounds the
// damage of any single mis-gate, which is what makes the trade affordable.
//
// # Why the shared signal carries a SLOW COUNT and not a quantile
//
// Latency tripping (12 §3.3) needs a quantile, and quantiles do not aggregate:
// you cannot add two instances' p95s and get the fleet's p95. So the fleet-wide
// signal carries a COUNT of observations that exceeded the latency threshold,
// which aggregates by plain addition and yields a well-defined fleet-wide "percent
// of requests over budget". The precise quantile stays a local decision, where
// each instance has a representative sample of its own traffic.

// SharedConfig configures the fleet-wide health signal.
type SharedConfig struct {
	// Enabled turns coordination on. Off is a legitimate production posture for a
	// single-instance deployment, where a shared store would be operational cost
	// for no correctness gain.
	Enabled bool `yaml:"enabled"`

	// PublishInterval is how often outcomes are shipped and health is read back.
	// It is the propagation window 12 §5.3 accepts, so it is the knob that trades
	// convergence speed against store load.
	PublishInterval time.Duration `yaml:"publish_interval"`

	// Timeout bounds one store round-trip. It exists because the shared store must
	// never be able to stall the publisher loop indefinitely — a reliability
	// component that hangs on its own dependency has become a new failure mode.
	Timeout time.Duration `yaml:"timeout"`

	// ProbeTokenTTL is the lease on the fleet-wide probe token. It must comfortably
	// exceed the time one probe takes, or a second instance acquires the token
	// while the first is still probing and the fleet-wide bound is broken. It must
	// also be finite, or an instance that crashes mid-probe would block recovery
	// for every other instance forever.
	ProbeTokenTTL time.Duration `yaml:"probe_token_ttl"`

	// InstanceID names the token holder so a release cannot delete another
	// instance's lease.
	InstanceID string `yaml:"instance_id"`

	// The fleet aggregate's own trip parameters. They are separate from the local
	// BreakerConfig because the fleet sees far more traffic per window: a volume
	// gate tuned for one instance's slice is trivially met by the fleet, and
	// reusing it would let the fleet trip on noise.
	Window               time.Duration `yaml:"window"`
	WindowSlots          int           `yaml:"window_slots"`
	VolumeThreshold      int           `yaml:"volume_threshold"`
	TripThresholdPercent int           `yaml:"trip_threshold_percent"`
	SlowTripPercent      int           `yaml:"slow_trip_percent"`
	Cooldown             time.Duration `yaml:"cooldown"`

	// KeyTTL expires an idle target's shared record, so a decommissioned candidate
	// does not accumulate in the store forever.
	KeyTTL time.Duration `yaml:"key_ttl"`
}

func (c SharedConfig) withDefaults() SharedConfig {
	if c.PublishInterval <= 0 {
		c.PublishInterval = time.Second
	}
	if c.Timeout <= 0 {
		c.Timeout = 250 * time.Millisecond
	}
	if c.ProbeTokenTTL <= 0 {
		c.ProbeTokenTTL = 10 * time.Second
	}
	if c.Window <= 0 {
		c.Window = 30 * time.Second
	}
	if c.WindowSlots <= 1 {
		c.WindowSlots = 6
	}
	if c.VolumeThreshold <= 0 {
		c.VolumeThreshold = 50
	}
	if c.TripThresholdPercent <= 0 || c.TripThresholdPercent > 100 {
		c.TripThresholdPercent = 50
	}
	if c.Cooldown <= 0 {
		c.Cooldown = 10 * time.Second
	}
	if c.KeyTTL <= 0 {
		c.KeyTTL = 4 * c.Window
	}
	if c.InstanceID == "" {
		c.InstanceID = "instance"
	}
	return c
}

// ErrSharedStoreUnavailable marks a failure to reach or use the shared store.
//
// It is a distinct sentinel for the same reason limiter.ErrStoreUnavailable is:
// it is the trigger for a degradation posture, and every other error from a Store
// is a programming fault that must not reach that decision path. Taking a
// degradation posture over a bug hides the bug.
var ErrSharedStoreUnavailable = errors.New("reliability: shared circuit store unavailable")

// Store is the shared circuit-state contract (12 §5.3, ADR-0005).
//
// It is deliberately NOT on the request path. Every method here is called by the
// publisher loop, which is why a slow store costs convergence speed rather than
// request latency.
type Store interface {
	// Report adds this instance's batched deltas to the fleet-wide window and
	// returns the resulting fleet verdict per key. Passing no deltas makes it a
	// pure read, which is how an instance with no traffic still learns that the
	// fleet has tripped a target.
	Report(ctx context.Context, now time.Time, cfg SharedConfig, deltas map[string]Delta) (map[string]Health, error)

	// AcquireProbe takes the fleet-wide probe token for one target. Exactly one
	// holder at a time is the whole mechanism (12 §5.3 step 3).
	AcquireProbe(ctx context.Context, key, holder string, ttl time.Duration) (bool, error)

	// ReleaseProbe returns the token if this holder still owns it.
	ReleaseProbe(ctx context.Context, key, holder string) error

	// Force records an operator or out-of-band trip fleet-wide (12 §3.3, §6.6).
	Force(ctx context.Context, key string, state State, until time.Time) error

	// Close releases the store's resources.
	Close() error
}

// sharedWindow is the fleet-wide rolling window for one key.
//
// It mirrors the in-process window of breaker_state.go slot for slot, and the
// Redis implementation below mirrors it again in Lua. Three implementations of one
// set of semantics is a real risk, and the mitigation is that they are written
// against the same conformance expectations: a change to one belongs in the same
// commit as the change to the others.
type sharedWindow struct {
	slots       []sharedSlot
	state       State
	opened      time.Time
	forced      State
	forcedUntil time.Time
}

type sharedSlot struct {
	stamp int64
	obs   int64
	total int64
	fails int64
	slow  int64
}

// MemoryStore is an in-process Store.
//
// It exists so the fleet-convergence and probe-token behavior is testable without
// a live Redis — otherwise the highest-stakes code in this file would go unverified
// in CI — and so a single-instance deployment can enable coordination semantics
// without operating a store.
type MemoryStore struct {
	mu     sync.Mutex
	keys   map[string]*sharedWindow
	probes map[string]probeLease
}

type probeLease struct {
	holder  string
	expires time.Time
}

// NewMemoryStore builds an in-process shared store.
func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		keys:   make(map[string]*sharedWindow),
		probes: make(map[string]probeLease),
	}
}

// Report implements Store.
func (s *MemoryStore) Report(_ context.Context, now time.Time, cfg SharedConfig, deltas map[string]Delta) (map[string]Health, error) {
	cfg = cfg.withDefaults()
	width := cfg.Window / time.Duration(cfg.WindowSlots)
	if width <= 0 {
		width = time.Second
	}
	stamp := now.UnixNano() / int64(width)

	s.mu.Lock()
	defer s.mu.Unlock()

	out := make(map[string]Health, len(deltas))
	for key, d := range deltas {
		w := s.windowLocked(key, cfg)
		pos := int(stamp % int64(len(w.slots)))
		if w.slots[pos].stamp != stamp {
			w.slots[pos] = sharedSlot{stamp: stamp}
		}
		w.slots[pos].obs += d.Observations
		w.slots[pos].total += d.TotalWeight
		w.slots[pos].fails += d.FailWeight
		w.slots[pos].slow += d.SlowCount
	}
	// Every known key is evaluated, not only the ones this instance reported on:
	// an instance whose traffic has already moved off a failing target still needs
	// to learn that the target is open.
	for key, w := range s.keys {
		out[key] = evaluateShared(w, key, now, stamp, cfg)
	}
	return out, nil
}

func (s *MemoryStore) windowLocked(key string, cfg SharedConfig) *sharedWindow {
	if w, ok := s.keys[key]; ok {
		return w
	}
	w := &sharedWindow{slots: make([]sharedSlot, cfg.WindowSlots), state: StateClosed}
	s.keys[key] = w
	return w
}

// evaluateShared applies the fleet trip conditions and returns the verdict.
func evaluateShared(w *sharedWindow, key string, now time.Time, stamp int64, cfg SharedConfig) Health {
	var obs, total, fails, slow int64
	oldest := stamp - int64(len(w.slots)) + 1
	for _, sl := range w.slots {
		if sl.stamp < oldest || sl.stamp > stamp {
			continue
		}
		obs += sl.obs
		total += sl.total
		fails += sl.fails
		slow += sl.slow
	}

	h := Health{Key: key, Observations: obs, ResetTimeout: cfg.Cooldown}
	if total > 0 {
		h.FailPercent = int(fails * 100 / total)
	}
	if obs > 0 {
		h.SlowPercent = int(slow * 100 / obs)
	}

	if w.forced != "" && (w.forcedUntil.IsZero() || now.Before(w.forcedUntil)) {
		h.State = w.forced
		h.Forced = true
		return h
	}
	w.forced = ""

	if w.state == StateOpen {
		h.State = StateOpen
		h.OpenedAt = w.opened
		h.CooldownElapsed = now.Sub(w.opened) >= cfg.Cooldown
		return h
	}

	tripped := obs >= int64(cfg.VolumeThreshold) &&
		(total > 0 && fails*100 >= total*int64(cfg.TripThresholdPercent) ||
			cfg.SlowTripPercent > 0 && obs > 0 && slow*100 >= obs*int64(cfg.SlowTripPercent))
	if tripped {
		w.state = StateOpen
		w.opened = now
		h.State = StateOpen
		h.OpenedAt = now
		return h
	}
	h.State = StateClosed
	return h
}

// AcquireProbe implements Store.
func (s *MemoryStore) AcquireProbe(_ context.Context, key, holder string, ttl time.Duration) (bool, error) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if lease, ok := s.probes[key]; ok && now.Before(lease.expires) {
		return lease.holder == holder, nil
	}
	s.probes[key] = probeLease{holder: holder, expires: now.Add(ttl)}
	return true, nil
}

// ReleaseProbe implements Store.
func (s *MemoryStore) ReleaseProbe(_ context.Context, key, holder string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if lease, ok := s.probes[key]; ok && lease.holder == holder {
		delete(s.probes, key)
	}
	return nil
}

// Force implements Store.
func (s *MemoryStore) Force(_ context.Context, key string, state State, until time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w := s.windowLocked(key, SharedConfig{}.withDefaults())
	w.forced = state
	w.forcedUntil = until
	if state == StateOpen {
		w.state = StateOpen
		w.opened = time.Now()
	}
	return nil
}

// Close implements Store.
func (s *MemoryStore) Close() error { return nil }

// luaReport mirrors evaluateShared, in Lua, so the whole read-add-evaluate-write
// sequence is one atomic round-trip.
//
// Atomicity is the requirement, not the optimization: two instances publishing
// concurrently must not both read the pre-trip counters, both decide the threshold
// is not met, and both write back a Closed state — the check-then-act race whose
// consequence here is a fleet that never converges.
//
// Every key carries a hash tag so one script may touch them all in a Redis
// Cluster, exactly as the limiter does (store_redis.go). The cost is the same: the
// breaker keyspace does not shard.
const luaReport = `
local function num(v, d)
  if v == false or v == nil then return d end
  local n = tonumber(v)
  if n == nil then return d end
  return n
end
local function fmt(n) return string.format("%.0f", n) end

local p = cjson.decode(ARGV[1])
local now = num(p.now, 0)
local width = num(p.width, 1000)
if width <= 0 then width = 1000 end
local nslots = num(p.nslots, 6)
local stamp = math.floor(now / width)
local oldest = stamp - nslots + 1
local pos = stamp % nslots

local out = {}
for i = 1, #p.k do
  local item = p.k[i]
  local key = KEYS[i]
  local raw = redis.call('HGETALL', key)
  local h = {}
  for j = 1, #raw, 2 do h[raw[j]] = raw[j + 1] end

  -- Fold this instance's deltas into the live slot, resetting the ring position
  -- first when it belongs to an older stamp.
  local sf = 's' .. pos
  if num(h[sf], -1) ~= stamp then
    h[sf] = fmt(stamp)
    h['o' .. pos] = '0'
    h['t' .. pos] = '0'
    h['f' .. pos] = '0'
    h['w' .. pos] = '0'
  end
  h['o' .. pos] = fmt(num(h['o' .. pos], 0) + num(item.o, 0))
  h['t' .. pos] = fmt(num(h['t' .. pos], 0) + num(item.t, 0))
  h['f' .. pos] = fmt(num(h['f' .. pos], 0) + num(item.f, 0))
  h['w' .. pos] = fmt(num(h['w' .. pos], 0) + num(item.w, 0))

  local obs, total, fails, slow = 0, 0, 0, 0
  for s = 0, nslots - 1 do
    local st = num(h['s' .. s], -1)
    if st >= oldest and st <= stamp then
      obs = obs + num(h['o' .. s], 0)
      total = total + num(h['t' .. s], 0)
      fails = fails + num(h['f' .. s], 0)
      slow = slow + num(h['w' .. s], 0)
    end
  end

  local state = h['st'] or 'closed'
  local opened = num(h['oa'], 0)
  local forced = 0
  local cooled = 0
  local fs = h['fs']
  local fu = num(h['fu'], 0)
  if fs and fs ~= '' and (fu == 0 or now < fu) then
    state = fs
    forced = 1
  else
    if fs and fs ~= '' then h['fs'] = '' end
    if state == 'open' then
      if now - opened >= num(p.cooldown, 0) then cooled = 1 end
    else
      local trip = 0
      if obs >= num(p.volume, 0) then
        if total > 0 and fails * 100 >= total * num(p.trippct, 100) then trip = 1 end
        local slowpct = num(p.slowpct, 0)
        if slowpct > 0 and obs > 0 and slow * 100 >= obs * slowpct then trip = 1 end
      end
      if trip == 1 then
        state = 'open'
        opened = now
      else
        state = 'closed'
      end
    end
  end
  h['st'] = state
  h['oa'] = fmt(opened)

  local flat = {}
  for k, v in pairs(h) do flat[#flat + 1] = k; flat[#flat + 1] = v end
  redis.call('HSET', key, unpack(flat))
  redis.call('PEXPIRE', key, num(p.ttl, 120000))

  local failpct = 0
  if total > 0 then failpct = math.floor(fails * 100 / total) end
  local slowpct = 0
  if obs > 0 then slowpct = math.floor(slow * 100 / obs) end
  out[#out + 1] = {item.n, state, fmt(obs), fmt(failpct), fmt(slowpct), fmt(opened), forced, cooled}
end
return out
`

// luaRelease returns the probe token only if this holder still owns it, so a
// lease that expired and was re-acquired elsewhere is not deleted by its previous
// owner.
const luaRelease = `
if redis.call('GET', KEYS[1]) == ARGV[1] then
  return redis.call('DEL', KEYS[1])
end
return 0
`

// RedisOptions configures the Redis-backed shared store.
type RedisOptions struct {
	// HashTag forces every breaker key into one Cluster slot so one script may
	// touch the whole set. Empty uses "breaker".
	HashTag string
}

// RedisStore is the production Store (ADR-0005).
type RedisStore struct {
	client redis.UniversalClient
	tag    string

	report  *redis.Script
	release *redis.Script
}

// NewRedisStore builds a store over an existing client.
//
// The client is injected rather than dialed here so connection policy stays with
// the process that owns the dependency — and so the breaker shares the pool with
// the limiter and the cache instead of opening a third one to the same Redis.
func NewRedisStore(client redis.UniversalClient, opts RedisOptions) *RedisStore {
	tag := opts.HashTag
	if tag == "" {
		tag = "breaker"
	}
	return &RedisStore{
		client:  client,
		tag:     tag,
		report:  redis.NewScript(luaReport),
		release: redis.NewScript(luaRelease),
	}
}

func (s *RedisStore) stateKey(k string) string { return "{" + s.tag + "}h:" + k }
func (s *RedisStore) probeKey(k string) string { return "{" + s.tag + "}p:" + k }

type luaKeyDelta struct {
	N string `json:"n"`
	O int64  `json:"o"`
	T int64  `json:"t"`
	F int64  `json:"f"`
	W int64  `json:"w"`
}

// Report implements Store.
func (s *RedisStore) Report(ctx context.Context, now time.Time, cfg SharedConfig, deltas map[string]Delta) (map[string]Health, error) {
	cfg = cfg.withDefaults()
	if len(deltas) == 0 {
		return map[string]Health{}, nil
	}

	width := cfg.Window / time.Duration(cfg.WindowSlots)
	if width <= 0 {
		width = time.Second
	}

	keys := make([]string, 0, len(deltas))
	items := make([]luaKeyDelta, 0, len(deltas))
	for key, d := range deltas {
		keys = append(keys, s.stateKey(key))
		items = append(items, luaKeyDelta{N: key, O: d.Observations, T: d.TotalWeight, F: d.FailWeight, W: d.SlowCount})
	}

	payload, err := json.Marshal(struct {
		Now      int64         `json:"now"`
		Width    int64         `json:"width"`
		NSlots   int           `json:"nslots"`
		Volume   int           `json:"volume"`
		TripPct  int           `json:"trippct"`
		SlowPct  int           `json:"slowpct"`
		Cooldown int64         `json:"cooldown"`
		TTL      int64         `json:"ttl"`
		K        []luaKeyDelta `json:"k"`
	}{
		Now:      now.UnixMilli(),
		Width:    width.Milliseconds(),
		NSlots:   cfg.WindowSlots,
		Volume:   cfg.VolumeThreshold,
		TripPct:  cfg.TripThresholdPercent,
		SlowPct:  cfg.SlowTripPercent,
		Cooldown: cfg.Cooldown.Milliseconds(),
		TTL:      cfg.KeyTTL.Milliseconds(),
		K:        items,
	})
	if err != nil {
		return nil, fmt.Errorf("reliability: encode breaker report payload: %w", err)
	}

	raw, err := s.report.Run(ctx, s.client, keys, string(payload)).Result()
	if err != nil {
		return nil, classifySharedError("report", err)
	}
	rows, _ := raw.([]any)
	out := make(map[string]Health, len(rows))
	for _, row := range rows {
		fields, ok := row.([]any)
		if !ok || len(fields) < 8 {
			continue
		}
		key := luaString(fields[0])
		h := Health{
			Key:             key,
			State:           State(luaString(fields[1])),
			Observations:    luaInt64(fields[2]),
			FailPercent:     int(luaInt64(fields[3])),
			SlowPercent:     int(luaInt64(fields[4])),
			Forced:          luaInt64(fields[6]) == 1,
			CooldownElapsed: luaInt64(fields[7]) == 1,
			ResetTimeout:    cfg.Cooldown,
		}
		if ms := luaInt64(fields[5]); ms > 0 {
			h.OpenedAt = time.UnixMilli(ms)
		}
		out[key] = h
	}
	return out, nil
}

// AcquireProbe implements Store.
func (s *RedisStore) AcquireProbe(ctx context.Context, key, holder string, ttl time.Duration) (bool, error) {
	ok, err := s.client.SetArgs(ctx, s.probeKey(key), holder, redis.SetArgs{Mode: "NX", TTL: ttl}).Result()
	if err != nil {
		if errors.Is(err, redis.Nil) {
			// Someone else holds the token. That is the mechanism working, not a
			// failure: exactly one instance probes.
			return false, nil
		}
		return false, classifySharedError("acquire_probe", err)
	}
	return ok == "OK", nil
}

// ReleaseProbe implements Store.
func (s *RedisStore) ReleaseProbe(ctx context.Context, key, holder string) error {
	if err := s.release.Run(ctx, s.client, []string{s.probeKey(key)}, holder).Err(); err != nil {
		return classifySharedError("release_probe", err)
	}
	return nil
}

// Force implements Store.
func (s *RedisStore) Force(ctx context.Context, key string, state State, until time.Time) error {
	var untilMS int64
	if !until.IsZero() {
		untilMS = until.UnixMilli()
	}
	if err := s.client.HSet(ctx, s.stateKey(key),
		"fs", string(state), "fu", strconv.FormatInt(untilMS, 10)).Err(); err != nil {
		return classifySharedError("force", err)
	}
	return nil
}

// Close implements Store. The client's lifetime belongs to whoever injected it,
// so closing the store does not close a pool the limiter and the cache share.
func (s *RedisStore) Close() error { return nil }

// classifySharedError separates a store OUTAGE, which drives the degradation
// posture, from a programming fault, which must not.
func classifySharedError(op string, err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("reliability: %s cancelled: %w", op, err)
	}
	for _, prefix := range []string{"LOADING", "CLUSTERDOWN", "MASTERDOWN", "READONLY", "TRYAGAIN", "BUSY", "NOSCRIPT"} {
		if redis.HasErrorPrefix(err, prefix) {
			return fmt.Errorf("%w: %s: %v", ErrSharedStoreUnavailable, op, err)
		}
	}
	var rerr redis.Error
	if errors.As(err, &rerr) {
		return fmt.Errorf("reliability: %s rejected by store: %w", op, err)
	}
	return fmt.Errorf("%w: %s: %v", ErrSharedStoreUnavailable, op, err)
}

func luaInt64(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case string:
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return n
		}
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			return int64(f)
		}
	}
	return 0
}

func luaString(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int64:
		return strconv.FormatInt(t, 10)
	}
	return ""
}

// SharedStats are the coordination counters an operator needs to trust the
// hybrid.
type SharedStats struct {
	// StoreHealthy reports whether coordination is currently working. When it is
	// false the fleet is running as N independent breakers (12 §5.1's degraded
	// mode), which is worse than hybrid and strictly better than an outage.
	StoreHealthy bool

	Publishes     int64
	StoreErrors   int64
	FleetTrips    int64
	ProbesGranted int64
}

// SharedSignal is the out-of-band loop that publishes outcomes, adopts the fleet
// verdict, and arbitrates the probe token.
type SharedSignal struct {
	cfg     SharedConfig
	breaker *Breaker
	store   Store
	hooks   Hooks
	now     func() time.Time

	healthy atomic.Bool

	publishes     atomic.Int64
	storeErrors   atomic.Int64
	fleetTrips    atomic.Int64
	probesGranted atomic.Int64

	// held tracks probe tokens this instance owns, so they are released rather
	// than left to expire — a token held to its TTL after the probe finished
	// delays the fleet's next probe for no reason.
	mu   sync.Mutex
	held map[string]bool
}

// NewSharedSignal wires a breaker to a shared store.
//
// Attaching a signal switches the breaker into probe-gated mode: local breakers
// stop self-promoting to Half-Open and wait for a grant, which is what makes the
// probe bound fleet-wide rather than per-instance.
func NewSharedSignal(cfg SharedConfig, b *Breaker, store Store, hooks Hooks) *SharedSignal {
	s := &SharedSignal{
		cfg:     cfg.withDefaults(),
		breaker: b,
		store:   store,
		hooks:   hooks,
		now:     b.now,
		held:    make(map[string]bool),
	}
	s.healthy.Store(true)
	b.setProbeGated(true)
	return s
}

// Run drives the loop until ctx is cancelled. The caller owns the goroutine.
func (s *SharedSignal) Run(ctx context.Context) {
	ticker := time.NewTicker(s.cfg.PublishInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.Tick(ctx)
		}
	}
}

// Tick performs one publish-adopt-probe cycle. It is exported so a test can drive
// convergence deterministically instead of sleeping through intervals.
func (s *SharedSignal) Tick(ctx context.Context) {
	now := s.now()
	deltas := s.breaker.DrainDeltas()

	// Keys with no new outcomes are still included with a zero delta so this
	// instance learns a fleet trip it contributed nothing to — which is the entire
	// point of the shared signal for an instance whose traffic already moved away.
	for _, k := range s.breaker.knownKeys() {
		if _, ok := deltas[k.String()]; !ok {
			deltas[k.String()] = Delta{}
		}
	}
	if len(deltas) == 0 {
		return
	}

	callCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	health, err := s.store.Report(callCtx, now, s.cfg, deltas)
	cancel()

	if err != nil {
		s.degrade(err)
		return
	}
	s.recover()
	s.publishes.Add(1)

	for key, h := range health {
		k, ok := parseKey(key)
		if !ok {
			continue
		}
		if h.State == StateOpen && s.breaker.State(k) == StateClosed {
			s.fleetTrips.Add(1)
		}
		s.breaker.AdoptFleet(k, h)
	}

	s.arbitrateProbes(ctx)
}

// arbitrateProbes acquires the fleet-wide token for targets whose cooldown has
// elapsed, and grants Half-Open locally only to the instance that won it.
func (s *SharedSignal) arbitrateProbes(ctx context.Context) {
	for _, k := range s.breaker.OpenKeys() {
		callCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
		ok, err := s.store.AcquireProbe(callCtx, k.String(), s.cfg.InstanceID, s.cfg.ProbeTokenTTL)
		cancel()
		if err != nil {
			s.degrade(err)
			return
		}
		if !ok {
			continue
		}
		if s.breaker.GrantProbe(k) {
			s.probesGranted.Add(1)
			s.mu.Lock()
			s.held[k.String()] = true
			s.mu.Unlock()
			continue
		}
		// The local breaker declined the grant — it already left Open. Give the
		// token straight back rather than sitting on a lease we are not using.
		s.releaseToken(ctx, k.String())
	}

	// Release tokens for targets that have left Half-Open, in either direction.
	s.mu.Lock()
	holding := make([]string, 0, len(s.held))
	for key := range s.held {
		holding = append(holding, key)
	}
	s.mu.Unlock()
	for _, key := range holding {
		k, ok := parseKey(key)
		if !ok {
			continue
		}
		if s.breaker.State(k) != StateHalfOpen {
			s.releaseToken(ctx, key)
		}
	}
}

func (s *SharedSignal) releaseToken(ctx context.Context, key string) {
	callCtx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	err := s.store.ReleaseProbe(callCtx, key, s.cfg.InstanceID)
	cancel()
	if err != nil {
		s.degrade(err)
		return
	}
	s.mu.Lock()
	delete(s.held, key)
	s.mu.Unlock()
}

// degrade records a store failure and falls back to per-instance behavior.
//
// Dropping probe gating here is the load-bearing half. If the shared store is
// unreachable and local breakers keep waiting for a grant that can never arrive,
// every open breaker stays open forever — the coordination layer would have
// converted a store outage into a total, permanent provider outage. 12 §5.3 is
// explicit that failure of the shared store must not fail the breaker, and this is
// what that sentence costs.
func (s *SharedSignal) degrade(err error) {
	s.storeErrors.Add(1)
	if s.healthy.CompareAndSwap(true, false) {
		s.breaker.setProbeGated(false)
		s.hooks.degrade("reliability", "breaker_shared_store_unavailable", err.Error())
	}
}

func (s *SharedSignal) recover() {
	if s.healthy.CompareAndSwap(false, true) {
		s.breaker.setProbeGated(true)
	}
}

// Stats snapshots the coordination counters.
func (s *SharedSignal) Stats() SharedStats {
	return SharedStats{
		StoreHealthy:  s.healthy.Load(),
		Publishes:     s.publishes.Load(),
		StoreErrors:   s.storeErrors.Load(),
		FleetTrips:    s.fleetTrips.Load(),
		ProbesGranted: s.probesGranted.Load(),
	}
}

// Close releases every token this instance holds. Skipping it would leave the
// fleet unable to probe a recovering target until each lease expired.
func (s *SharedSignal) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), s.cfg.Timeout)
	defer cancel()
	s.mu.Lock()
	keys := make([]string, 0, len(s.held))
	for key := range s.held {
		keys = append(keys, key)
	}
	s.held = make(map[string]bool)
	s.mu.Unlock()
	for _, key := range keys {
		_ = s.store.ReleaseProbe(ctx, key, s.cfg.InstanceID)
	}
	return s.store.Close()
}
