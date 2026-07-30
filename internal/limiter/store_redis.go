package limiter

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/redis/go-redis/v9"
)

// The Redis-class store implementation (ADR-0005, 09 §5.2).
//
// # Why server-side scripts
//
// The bucket operation — lazy-refill, compare, decrement — must be indivisible
// or two instances read the same level, both decide there is room, and both
// decrement (09 §5.2). Doing that with client-side locking would put a lock
// acquisition on the hottest path in the gateway; doing it with WATCH/MULTI would
// make every contended meter a retry loop. A Lua script runs the whole sequence
// inside the store in one round-trip, which is both atomic and the ONE hop the
// latency budget allows (09 §10). The script path is the design's spine: it is
// what gives reserve/settle exactly-once-per-operation semantics.
//
// # Why every key carries a hash tag
//
// A single script may only touch keys in one Redis Cluster slot, and one
// request's admission spans meters for the key, team, product, environment,
// account, and global subjects (09 §2.2) — deliberately unrelated key names.
// Tagging the whole limiter keyspace into one slot is what makes cross-subject
// atomicity possible at all. The cost is real and worth stating: counter state
// does not shard, so a single slot's throughput is a gateway scaling limit
// (04 §7.2). The escape hatch when that slot saturates is 09 §5.5's sharded
// global counter, which trades exactness for write spread where exactness is
// affordable — not a different atomicity model.
//
// # Why numbers are microseconds, not nanoseconds
//
// Redis Lua is Lua 5.1: every number is an IEEE double, exact only to 2^53.
// Unix NANOseconds (~1.8e18) exceed that and would be silently rounded;
// MICROseconds (~1.8e15) do not. Time is therefore converted at this boundary,
// and money in MicroCents stays exact up to ~9e15 units — around $90 million on
// a single meter, far above any plausible budget. Where a product still exceeds
// 2^53 (a large allowance times a long elapsed interval) the double's single
// rounding can move a refill by at most one unit; the conformance suite therefore
// asserts semantics, not bit-equality with the exact integer math the in-process
// store uses.

// luaPrelude holds the meter primitives shared by every script.
//
// These functions mirror bucket.go and window.go step for step, deliberately: two
// implementations of the same enforcement semantics that drift apart are a
// limiter whose behavior depends on which store it is running against. Any change
// to one side belongs in the same commit as the change to the other.
const luaPrelude = `
local function num(v, d)
  if v == false or v == nil then return d end
  local n = tonumber(v)
  if n == nil then return d end
  return n
end

local function fmt(n) return string.format("%.0f", n) end

-- mirrors bucketRefill: lazy refill, capped at capacity, advancing the clock
-- only by the time the granted units actually cost so the remainder is banked.
local function bucket_refill(lvl, ts, cap, rf, rw, now)
  if ts == 0 then return cap, now end
  if now <= ts then return lvl, ts end
  if lvl >= cap then return cap, now end
  if rf <= 0 or rw <= 0 then return lvl, now end
  local added = math.floor(rf * (now - ts) / rw)
  if added <= 0 then return lvl, ts end
  local level = lvl + added
  if level >= cap then return cap, now end
  return level, ts + math.floor(added * rw / rf)
end

-- mirrors bucketAdmit. Returns level, ts, admitted, retry (micros).
local function bucket_admit(lvl, ts, cap, rf, rw, cost, minlvl, now)
  local l, t = bucket_refill(lvl, ts, cap, rf, rw, now)
  local need = cost + minlvl
  if l >= need then return l - cost, t, 1, 0 end
  if rf <= 0 or rw <= 0 then return l, t, 0, 0 end
  return l, t, 0, math.floor((need - l) * rw / rf)
end

-- mirrors bucketApply: charge or refund, clamped at capacity on refund and
-- deliberately NOT clamped at zero on charge (overshoot is recorded, not hidden).
local function bucket_apply(lvl, ts, cap, rf, rw, delta, now)
  local l, t = bucket_refill(lvl, ts, cap, rf, rw, now)
  l = l - delta
  if l > cap then l = cap end
  return l, t
end

-- mirrors windowRoll, including the capped rollover carry.
local function window_roll(used, rst, cry, cap, rcap, reset, roll)
  if rst == reset then return used, rst, cry end
  if rst == 0 then return 0, reset, 0 end
  if reset < rst then return used, rst, cry end
  if roll == 0 then return 0, reset, 0 end
  local unused = cap + cry - used
  if unused < 0 then unused = 0 end
  if rcap <= 0 then rcap = cap end
  if unused > rcap then unused = rcap end
  return 0, reset, unused
end

-- mirrors windowAdmit. Returns used, rst, cry, admitted, retry (micros).
local function window_admit(used, rst, cry, cap, rcap, reset, roll, cost, minlvl, now)
  local u, r, c = window_roll(used, rst, cry, cap, rcap, reset, roll)
  if cap + c - u >= cost + minlvl then return u + cost, r, c, 1, 0 end
  local retry = r - now
  if retry < 0 then retry = 0 end
  return u, r, c, 0, retry
end

-- mirrors windowApply.
local function window_apply(used, rst, cry, cap, rcap, reset, roll, delta)
  local u, r, c = window_roll(used, rst, cry, cap, rcap, reset, roll)
  u = u + delta
  if u < 0 then u = 0 end
  return u, r, c
end

local function load_bucket(key)
  local v = redis.call('HMGET', key, 'lvl', 'ts')
  return num(v[1], 0), num(v[2], 0)
end

local function load_window(key)
  local v = redis.call('HMGET', key, 'used', 'rst', 'cry')
  return num(v[1], 0), num(v[2], 0), num(v[3], 0)
end

local function load_gauge(key)
  return num(redis.call('HGET', key, 'n'), 0)
end

local function save_bucket(key, lvl, ts)
  redis.call('HSET', key, 'lvl', fmt(lvl), 'ts', fmt(ts))
end

local function save_window(key, used, rst, cry)
  redis.call('HSET', key, 'used', fmt(used), 'rst', fmt(rst), 'cry', fmt(cry))
end

local function save_gauge(key, n)
  if n < 0 then n = 0 end
  redis.call('HSET', key, 'n', fmt(n))
end

-- apply_meter charges (delta > 0) or refunds (delta < 0) one meter in place.
local function apply_meter(m, delta, now)
  if m.t == 'w' then
    local u, r, c = load_window(m.key)
    u, r, c = window_apply(u, r, c, m.cap, m.rc, m.rs, m.ro, delta)
    save_window(m.key, u, r, c)
  elseif m.t == 'g' then
    save_gauge(m.key, load_gauge(m.key) + delta)
  else
    local l, t = load_bucket(m.key)
    l, t = bucket_apply(l, t, m.cap, m.rf, m.rw, delta, now)
    save_bucket(m.key, l, t)
  end
end

-- meter_state returns limit, remaining, reset (micros) and persists any roll or
-- refill it had to compute.
local function meter_state(m, now)
  if m.t == 'w' then
    local u, r, c = load_window(m.key)
    u, r, c = window_roll(u, r, c, m.cap, m.rc, m.rs, m.ro)
    save_window(m.key, u, r, c)
    local rem = m.cap + c - u
    if rem < 0 then rem = 0 end
    local reset = r - now
    if reset < 0 then reset = 0 end
    return m.cap + c, rem, reset
  elseif m.t == 'g' then
    local rem = m.cap - load_gauge(m.key)
    if rem < 0 then rem = 0 end
    return m.cap, rem, 0
  else
    local l, t = load_bucket(m.key)
    l, t = bucket_refill(l, t, m.cap, m.rf, m.rw, now)
    save_bucket(m.key, l, t)
    local rem = l
    if rem < 0 then rem = 0 end
    local reset = 0
    local missing = m.cap - l
    if missing > 0 and m.rf > 0 then reset = math.floor(missing * m.rw / m.rf) end
    return m.cap, rem, reset
  end
end

-- charged_for mirrors reservedMeter.charged: the reservation decremented the
-- estimate up front, so accruals only move the meter once real consumption
-- passes what was already paid for.
local function charged_for(rm)
  if rm.rel == 1 then return rm.res end
  if rm.acc > rm.res then return rm.acc end
  return rm.res
end

-- settle_res closes a reservation exactly once. Absent blob => no-op, which is
-- what makes a duplicate settle (or one racing the sweep) harmless.
local function settle_res(idxKey, resKey, consumed, now)
  local raw = redis.call('GET', resKey)
  if not raw then return nil end
  local r = cjson.decode(raw)
  local moved = {}
  for i = 1, #r.m do
    local rm = r.m[i]
    local final = 0
    if rm.rel ~= 1 then
      final = num(consumed[rm.key], 0)
      if final < 0 then final = 0 end
    end
    local delta = final - charged_for(rm)
    if delta ~= 0 then
      apply_meter(rm, delta, now)
      moved[#moved + 1] = rm.key
      moved[#moved + 1] = fmt(delta)
    end
  end
  redis.call('DEL', resKey)
  redis.call('ZREM', idxKey, r.id)
  return moved
end
`

// luaAdmit evaluates the whole limit matrix column and reserves all-or-nothing.
//
// KEYS[1] is the reservation index, KEYS[2] the reservation record, KEYS[3..] the
// meter keys (declared so the script is Cluster-legal). ARGV[1] is the payload.
const luaAdmit = luaPrelude + `
local idxKey = KEYS[1]
local resKey = KEYS[2]
local p = cjson.decode(ARGV[1])
local now = num(p.now, 0)

if redis.call('EXISTS', resKey) == 1 then
  return redis.error_reply('LIMITERDUP reservation id already live')
end

-- Staged writes, applied only if every group is satisfiable. A partially applied
-- admission would leak reservation against meters the request never got to use.
local pend = {}
local function stage_get(key) return pend[key] end

local admitted = 1
local binding = ''
local retry = 0
local chosen = {}
local held = {}
local over = {}

for gi = 1, #p.g do
  local group = p.g[gi]
  local ok = 0
  local bbind, bretry = '', -1
  for ai = 1, #group do
    local m = group[ai]
    local got, r, od = 0, 0, 0
    if m.t == 'w' then
      local st = stage_get(m.key)
      local u, rs, c
      if st then u, rs, c = st[1], st[2], st[3] else u, rs, c = load_window(m.key) end
      local nu, nr, nc
      nu, nr, nc, got, r = window_admit(u, rs, c, m.cap, m.rc, m.rs, m.ro, m.c, m.m, now)
      if got == 0 and m.od == 1 then
        nu, nr, nc = window_apply(u, rs, c, m.cap, m.rc, m.rs, m.ro, m.c)
        got, r, od = 1, 0, 1
      end
      pend[m.key] = {nu, nr, nc, t = 'w'}
    elseif m.t == 'g' then
      local st = stage_get(m.key)
      local n
      if st then n = st[1] else n = load_gauge(m.key) end
      if n + m.c + m.m <= m.cap then
        pend[m.key] = {n + m.c, t = 'g'}
        got, r = 1, 0
      elseif m.od == 1 then
        pend[m.key] = {n + m.c, t = 'g'}
        got, r, od = 1, 0, 1
      else
        -- No refill, so no computable retry: the slot frees when another
        -- request finishes, which is not a clock event.
        got, r = 0, 0
      end
    else
      local st = stage_get(m.key)
      local l, ts
      if st then l, ts = st[1], st[2] else l, ts = load_bucket(m.key) end
      local nl, nts
      nl, nts, got, r = bucket_admit(l, ts, m.cap, m.rf, m.rw, m.c, m.m, now)
      if got == 0 and m.od == 1 then
        nl, nts = bucket_apply(l, ts, m.cap, m.rf, m.rw, m.c, now)
        got, r, od = 1, 0, 1
      end
      pend[m.key] = {nl, nts, t = 'b'}
    end
    if got == 1 then
      chosen[#chosen + 1] = m.key
      if od == 1 then over[#over + 1] = m.key end
      held[#held + 1] = {key = m.key, t = m.t, cap = m.cap, rf = m.rf, rw = m.rw,
                         rs = m.rs, ro = m.ro, rc = m.rc, res = m.c, acc = 0, rel = m.rel}
      ok = 1
      break
    end
    if bbind == '' or (r > 0 and (bretry <= 0 or r < bretry)) then
      bbind, bretry = m.key, r
    end
  end
  if ok == 0 then
    admitted = 0
    binding = bbind
    if bretry > 0 then retry = bretry end
    break
  end
end

if admitted == 1 then
  for key, st in pairs(pend) do
    if st.t == 'w' then save_window(key, st[1], st[2], st[3])
    elseif st.t == 'g' then save_gauge(key, st[1])
    else save_bucket(key, st[1], st[2]) end
  end
  redis.call('SET', resKey, cjson.encode({id = p.id, m = held}), 'PX', num(p.keyttl, 60000))
  redis.call('ZADD', idxKey, fmt(num(p.exp, 0)), p.id)
end

-- States describe every meter the request touched, whichever way it went: a
-- caller that was just rejected is exactly the caller who needs to know how much
-- room is left (09 §8.1).
local states = {}
local seen = {}
for gi = 1, #p.g do
  local group = p.g[gi]
  for ai = 1, #group do
    local m = group[ai]
    if not seen[m.key] then
      seen[m.key] = true
      local lim, rem, reset = meter_state(m, now)
      states[#states + 1] = m.key
      states[#states + 1] = m.t
      states[#states + 1] = fmt(lim)
      states[#states + 1] = fmt(rem)
      states[#states + 1] = fmt(reset)
    end
  end
end

return {admitted, binding, fmt(retry), chosen, states, over}
`

// luaAccrue charges observed consumption against a live reservation.
const luaAccrue = luaPrelude + `
local resKey = KEYS[1]
local p = cjson.decode(ARGV[1])
local now = num(p.now, 0)

local raw = redis.call('GET', resKey)
if not raw then return {0} end
local r = cjson.decode(raw)

local exceeded = {}
local ttl = redis.call('PTTL', resKey)
for i = 1, #r.m do
  local rm = r.m[i]
  if rm.rel ~= 1 then
    local d = num(p.d[rm.key], 0)
    if d ~= 0 then
      local before = charged_for(rm)
      rm.acc = rm.acc + d
      local move = charged_for(rm) - before
      if move ~= 0 then apply_meter(rm, move, now) end
      local _, rem = meter_state(rm, now)
      if rem <= 0 then exceeded[#exceeded + 1] = rm.key end
    end
  end
end

if ttl and ttl > 0 then
  redis.call('SET', resKey, cjson.encode(r), 'PX', ttl)
else
  redis.call('SET', resKey, cjson.encode(r))
end
return {1, exceeded}
`

// luaSettle closes a reservation exactly once.
const luaSettle = luaPrelude + `
local p = cjson.decode(ARGV[1])
local moved = settle_res(KEYS[1], KEYS[2], p.c, num(p.now, 0))
if moved == nil then return {0} end
return {1, moved}
`

// luaSweep refunds reservations past their TTL (09 §3.5).
//
// Each orphan is settled at whatever it had ACCRUED, not at zero: settling at
// zero would refund tokens the provider really did generate, turning a
// reliability problem into an accounting one.
const luaSweep = luaPrelude + `
local idxKey = KEYS[1]
local p = cjson.decode(ARGV[1])
local now = num(p.now, 0)
local ids = redis.call('ZRANGEBYSCORE', idxKey, '-inf', fmt(now), 'LIMIT', 0, num(p.max, 128))
local n = 0
for i = 1, #ids do
  local resKey = p.prefix .. ids[i]
  local raw = redis.call('GET', resKey)
  if raw then
    local r = cjson.decode(raw)
    local consumed = {}
    for j = 1, #r.m do consumed[r.m[j].key] = r.m[j].acc end
    settle_res(idxKey, resKey, consumed, now)
  else
    -- The record expired without being settled; drop the index entry so the
    -- sweep does not spin on it. Bucket meters have already self-healed by
    -- refill; window and gauge meters keep the leak, which is why the record TTL
    -- is set far longer than the sweep interval.
    redis.call('ZREM', idxKey, ids[i])
  end
  n = n + 1
end
return n
`

// luaPeek reads meter levels without reserving.
const luaPeek = luaPrelude + `
local p = cjson.decode(ARGV[1])
local now = num(p.now, 0)
local out = {}
for i = 1, #p.m do
  local m = p.m[i]
  local lim, rem, reset = meter_state(m, now)
  out[#out + 1] = m.key
  out[#out + 1] = m.t
  out[#out + 1] = fmt(lim)
  out[#out + 1] = fmt(rem)
  out[#out + 1] = fmt(reset)
end
return out
`

// RedisOptions configures the Redis-backed store.
type RedisOptions struct {
	// HashTag forces every limiter key into one Cluster slot so a single script
	// may touch the whole subject hierarchy. Empty uses "limiter".
	HashTag string

	// KeyTTLFactor multiplies the reservation TTL to get the record's own Redis
	// expiry. The sweep is the mechanism that refunds orphans; this expiry is only
	// a memory backstop for records the sweep never reached, so it must be
	// comfortably longer than the sweep interval or the sweep would find records
	// already gone and lose the refund. Zero uses 10.
	KeyTTLFactor int
}

// RedisStore is the production Store: a Redis-class shared store driven by
// atomic server-side scripts (ADR-0005, 09 §5.2).
type RedisStore struct {
	client redis.UniversalClient
	tag    string
	ttlx   int

	admit  *redis.Script
	accrue *redis.Script
	settle *redis.Script
	sweep  *redis.Script
	peek   *redis.Script
}

// NewRedisStore builds a store over an existing client.
//
// The client is injected rather than dialed here so that connection policy —
// pool size, timeouts, cluster topology, TLS — stays with the process that owns
// the dependency. The store's own contribution is the scripts.
func NewRedisStore(client redis.UniversalClient, opts RedisOptions) *RedisStore {
	tag := opts.HashTag
	if tag == "" {
		tag = "limiter"
	}
	ttlx := opts.KeyTTLFactor
	if ttlx <= 0 {
		ttlx = 10
	}
	return &RedisStore{
		client: client,
		tag:    tag,
		ttlx:   ttlx,
		admit:  redis.NewScript(luaAdmit),
		accrue: redis.NewScript(luaAccrue),
		settle: redis.NewScript(luaSettle),
		sweep:  redis.NewScript(luaSweep),
		peek:   redis.NewScript(luaPeek),
	}
}

func (s *RedisStore) meterKey(k string) string { return "{" + s.tag + "}" + k }
func (s *RedisStore) resKey(id string) string  { return "{" + s.tag + "}res:" + id }
func (s *RedisStore) idxKey() string           { return "{" + s.tag + "}res:idx" }
func (s *RedisStore) resPrefix() string        { return "{" + s.tag + "}res:" }

// luaMeter is the wire form of a MeterSpec. Field names are terse because they
// are repeated once per meter per request and the payload is on the hot path.
type luaMeter struct {
	Key string `json:"key"`
	T   string `json:"t"`
	Cap int64  `json:"cap"`
	RF  int64  `json:"rf"`
	RW  int64  `json:"rw"`
	RS  int64  `json:"rs"`
	RO  int    `json:"ro"`
	RC  int64  `json:"rc"`
	C   int64  `json:"c"`
	M   int64  `json:"m"`
	Rel int    `json:"rel"`
	OD  int    `json:"od"`
}

func micros(t time.Time) int64       { return t.UnixNano() / 1000 }
func toMicros(d time.Duration) int64 { return int64(d / time.Microsecond) }

func kindCode(k MeterKind) string {
	switch k {
	case MeterWindow:
		return "w"
	case MeterGauge:
		return "g"
	default:
		return "b"
	}
}

func kindOf(code string) MeterKind {
	switch code {
	case "w":
		return MeterWindow
	case "g":
		return MeterGauge
	default:
		return MeterBucket
	}
}

func (s *RedisStore) wireMeter(spec MeterSpec, charge MeterCharge) luaMeter {
	m := luaMeter{
		Key: s.meterKey(spec.Key),
		T:   kindCode(spec.Kind),
		Cap: spec.Capacity,
		RF:  spec.Refill,
		RW:  toMicros(spec.RefillWindow),
		RS:  spec.ResetNanos / 1000,
		RC:  spec.RolloverCap,
		C:   charge.Amount,
		M:   charge.MinLevel,
	}
	if spec.Rollover {
		m.RO = 1
	}
	if charge.ReleaseOnSettle {
		m.Rel = 1
	}
	if charge.Overdraft {
		m.OD = 1
	}
	return m
}

// Admit implements Store.
func (s *RedisStore) Admit(ctx context.Context, op AdmitOp) (AdmitResult, error) {
	if op.ID == "" {
		return AdmitResult{}, fmt.Errorf("limiter: admit requires a reservation id")
	}

	keys := []string{s.idxKey(), s.resKey(op.ID)}
	groups := make([][]luaMeter, 0, len(op.Groups))
	for _, group := range op.Groups {
		wire := make([]luaMeter, 0, len(group))
		for _, c := range group {
			m := s.wireMeter(c.Meter, c)
			wire = append(wire, m)
			keys = append(keys, m.Key)
		}
		groups = append(groups, wire)
	}

	payload, err := json.Marshal(struct {
		ID     string       `json:"id"`
		Now    int64        `json:"now"`
		Exp    int64        `json:"exp"`
		KeyTTL int64        `json:"keyttl"`
		G      [][]luaMeter `json:"g"`
	}{
		ID:     op.ID,
		Now:    micros(op.Now),
		Exp:    micros(op.Now.Add(op.TTL)),
		KeyTTL: op.TTL.Milliseconds() * int64(s.ttlx),
		G:      groups,
	})
	if err != nil {
		return AdmitResult{}, fmt.Errorf("limiter: encode admit payload: %w", err)
	}

	raw, err := s.admit.Run(ctx, s.client, keys, string(payload)).Result()
	if err != nil {
		if redis.HasErrorPrefix(err, "LIMITERDUP") {
			return AdmitResult{}, fmt.Errorf("%w: %s", ErrDuplicateReservation, op.ID)
		}
		return AdmitResult{}, classifyRedisError("admit", err)
	}

	fields, ok := raw.([]any)
	if !ok || len(fields) < 6 {
		return AdmitResult{}, fmt.Errorf("limiter: malformed admit reply %T", raw)
	}
	out := AdmitResult{
		Admitted:   luaInt(fields[0]) == 1,
		Binding:    s.stripTag(luaStr(fields[1])),
		RetryAfter: time.Duration(luaInt(fields[2])) * time.Microsecond,
	}
	for _, v := range luaList(fields[3]) {
		out.Chosen = append(out.Chosen, s.stripTag(luaStr(v)))
	}
	out.States = s.decodeStates(luaList(fields[4]))
	for _, v := range luaList(fields[5]) {
		out.Overdrawn = append(out.Overdrawn, s.stripTag(luaStr(v)))
	}
	return out, nil
}

// Accrue implements Store.
func (s *RedisStore) Accrue(ctx context.Context, op AccrueOp) (AccrueResult, error) {
	delta := make(map[string]int64, len(op.Delta))
	for k, v := range op.Delta {
		delta[s.meterKey(k)] = v
	}
	payload, err := json.Marshal(struct {
		Now int64            `json:"now"`
		D   map[string]int64 `json:"d"`
	}{Now: micros(op.Now), D: delta})
	if err != nil {
		return AccrueResult{}, fmt.Errorf("limiter: encode accrue payload: %w", err)
	}

	raw, err := s.accrue.Run(ctx, s.client, []string{s.resKey(op.ID)}, string(payload)).Result()
	if err != nil {
		return AccrueResult{}, classifyRedisError("accrue", err)
	}
	fields, ok := raw.([]any)
	if !ok || len(fields) == 0 {
		return AccrueResult{}, fmt.Errorf("limiter: malformed accrue reply %T", raw)
	}
	out := AccrueResult{Live: luaInt(fields[0]) == 1}
	if len(fields) > 1 {
		for _, v := range luaList(fields[1]) {
			out.Exceeded = append(out.Exceeded, s.stripTag(luaStr(v)))
		}
	}
	return out, nil
}

// Settle implements Store.
func (s *RedisStore) Settle(ctx context.Context, op SettleOp) (SettleResult, error) {
	consumed := make(map[string]int64, len(op.Consumed))
	for k, v := range op.Consumed {
		consumed[s.meterKey(k)] = v
	}
	payload, err := json.Marshal(struct {
		Now int64            `json:"now"`
		C   map[string]int64 `json:"c"`
	}{Now: micros(op.Now), C: consumed})
	if err != nil {
		return SettleResult{}, fmt.Errorf("limiter: encode settle payload: %w", err)
	}

	raw, err := s.settle.Run(ctx, s.client,
		[]string{s.idxKey(), s.resKey(op.ID)}, string(payload)).Result()
	if err != nil {
		return SettleResult{}, classifyRedisError("settle", err)
	}
	fields, ok := raw.([]any)
	if !ok || len(fields) == 0 {
		return SettleResult{}, fmt.Errorf("limiter: malformed settle reply %T", raw)
	}
	out := SettleResult{
		Settled:  luaInt(fields[0]) == 1,
		Refunded: map[string]int64{},
		Charged:  map[string]int64{},
	}
	if len(fields) > 1 {
		moved := luaList(fields[1])
		for i := 0; i+1 < len(moved); i += 2 {
			key := s.stripTag(luaStr(moved[i]))
			d := luaInt(moved[i+1])
			if d < 0 {
				out.Refunded[key] = -d
			} else {
				out.Charged[key] = d
			}
		}
	}
	return out, nil
}

// Peek implements Store.
func (s *RedisStore) Peek(ctx context.Context, now time.Time, specs []MeterSpec) ([]MeterState, error) {
	keys := make([]string, 0, len(specs))
	wire := make([]luaMeter, 0, len(specs))
	for _, spec := range specs {
		m := s.wireMeter(spec, MeterCharge{})
		wire = append(wire, m)
		keys = append(keys, m.Key)
	}
	payload, err := json.Marshal(struct {
		Now int64      `json:"now"`
		M   []luaMeter `json:"m"`
	}{Now: micros(now), M: wire})
	if err != nil {
		return nil, fmt.Errorf("limiter: encode peek payload: %w", err)
	}
	raw, err := s.peek.Run(ctx, s.client, keys, string(payload)).Result()
	if err != nil {
		return nil, classifyRedisError("peek", err)
	}
	return s.decodeStates(luaList(raw)), nil
}

// Sweep implements Store.
func (s *RedisStore) Sweep(ctx context.Context, now time.Time, max int) (int, error) {
	payload, err := json.Marshal(struct {
		Now    int64  `json:"now"`
		Max    int    `json:"max"`
		Prefix string `json:"prefix"`
	}{Now: micros(now), Max: max, Prefix: s.resPrefix()})
	if err != nil {
		return 0, fmt.Errorf("limiter: encode sweep payload: %w", err)
	}
	raw, err := s.sweep.Run(ctx, s.client, []string{s.idxKey()}, string(payload)).Result()
	if err != nil {
		return 0, classifyRedisError("sweep", err)
	}
	return int(luaInt(raw)), nil
}

// Close implements Store. The client's lifetime belongs to whoever injected it,
// so closing the store does not close the connection pool other consumers of the
// same Redis (the exact-match cache, circuit-breaker state — ADR-0005) share.
func (s *RedisStore) Close() error { return nil }

func (s *RedisStore) stripTag(k string) string {
	prefix := "{" + s.tag + "}"
	if len(k) > len(prefix) && k[:len(prefix)] == prefix {
		return k[len(prefix):]
	}
	return k
}

func (s *RedisStore) decodeStates(flat []any) []MeterState {
	const stride = 5
	out := make([]MeterState, 0, len(flat)/stride)
	for i := 0; i+stride-1 < len(flat); i += stride {
		out = append(out, MeterState{
			Key:       s.stripTag(luaStr(flat[i])),
			Kind:      kindOf(luaStr(flat[i+1])),
			Limit:     luaInt(flat[i+2]),
			Remaining: luaInt(flat[i+3]),
			ResetIn:   time.Duration(luaInt(flat[i+4])) * time.Microsecond,
		})
	}
	return out
}

// classifyRedisError decides whether a failure is a store OUTAGE (which drives
// the split failure posture of ADR-0013) or a programming fault (which must not).
//
// The distinction matters because taking a degradation posture over a bug hides
// the bug: a script that fails to parse would look, forever, like a Redis that is
// slightly unwell, and every hard budget would silently fail closed. Server-side
// reply errors are therefore faults — EXCEPT the handful that genuinely mean "the
// server cannot serve right now", which are outages by any reasonable reading.
func classifyRedisError(op string, err error) error {
	if errors.Is(err, context.Canceled) {
		// The client went away. There is no admission decision left to make and
		// no posture to take; propagating the cancellation is the honest answer.
		return fmt.Errorf("limiter: %s cancelled: %w", op, err)
	}
	for _, prefix := range []string{"LOADING", "CLUSTERDOWN", "MASTERDOWN", "READONLY", "TRYAGAIN", "BUSY", "NOSCRIPT"} {
		if redis.HasErrorPrefix(err, prefix) {
			return fmt.Errorf("%w: %s: %v", ErrStoreUnavailable, op, err)
		}
	}
	var rerr redis.Error
	if errors.As(err, &rerr) {
		return fmt.Errorf("limiter: %s rejected by store: %w", op, err)
	}
	return fmt.Errorf("%w: %s: %v", ErrStoreUnavailable, op, err)
}

// luaInt coerces a Lua reply element to int64. Lua returns integers as RESP
// integers and large values as strings (via string.format), so both are handled.
func luaInt(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case string:
		n, err := strconv.ParseInt(t, 10, 64)
		if err != nil {
			f, ferr := strconv.ParseFloat(t, 64)
			if ferr != nil {
				return 0
			}
			return int64(f)
		}
		return n
	default:
		return 0
	}
}

func luaStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case int64:
		return strconv.FormatInt(t, 10)
	default:
		return ""
	}
}

func luaList(v any) []any {
	if l, ok := v.([]any); ok {
		return l
	}
	return nil
}
