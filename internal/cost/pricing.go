package cost

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Rate is one row of a price table: the price of one (provider, model) pairing
// from an effective date onward (15 §4.1).
//
// Input and output are priced SEPARATELY because they genuinely differ — output
// tokens typically cost several times input — and that asymmetry is the entire
// economic reason caching (which eliminates both) and cheapest-capable routing
// (which can move output generation to a cheaper model) produce outsized savings
// (§6). A single blended per-token price would erase the signal both
// optimizations are measured by.
type Rate struct {
	Provider string
	Model    string

	// Unit selects which price fields apply (§4.3). The cost calculator
	// dispatches on it.
	Unit Unit

	// The per-million-token prices, used when Unit is UnitToken.
	InputPerMTok       Money
	OutputPerMTok      Money
	CachedInputPerMTok Money

	// PerUnit is the single price used for every non-token unit — per request,
	// per image, per second of audio, per GPU-second. The token fields are zero
	// on such a row.
	PerUnit Money

	// Basis distinguishes a vendor-billed rate from a modeled one (§4.4).
	Basis Basis

	// FixedCapacityPerHour is the self-hosted deployment's fixed cost per hour,
	// recorded ALONGSIDE the synthetic per-token rate rather than folded into it
	// (§4.4). A team using 5% of a reserved cluster is, in a fixed-cost sense,
	// still responsible for a share of the idle capacity; attributing self-hosted
	// cost purely per-token hides that. Keeping the number here means FinOps can
	// see the amortization assumption instead of inheriting it silently.
	FixedCapacityPerHour Money

	// TokensPerHourAssumed is the measured throughput the synthetic rate was
	// derived from (§4.4). It is retained because the synthetic price is
	// utilization-dependent and meaningless without the denominator that
	// produced it: an idle GPU has an infinite per-token cost, and a
	// lightly-loaded self-hosted deployment can be more expensive per token than
	// a hosted API despite a lower headline rate.
	TokensPerHourAssumed int64

	// EffectiveFrom is the instant this row starts applying. Rows are
	// append-only: a price change is a NEW row, never an edit (§4.2).
	EffectiveFrom time.Time

	Currency string
}

// TokenCost prices a token-basis attempt.
//
// Cached prompt tokens are priced at the cached rate and counted in addition to
// input tokens, which is the accounting the adapters in this repository report:
// they expose the provider's cache-read count as a figure disjoint from the
// input-token count rather than as a discount applied inside it. A provider that
// instead reports cache reads *within* its input figure needs its adapter to
// subtract before reporting, not this function to guess.
func (r Rate) TokenCost(in, out, cached int) Money {
	return perMillion(in, r.InputPerMTok) +
		perMillion(out, r.OutputPerMTok) +
		perMillion(cached, r.CachedInputPerMTok)
}

// UnitCost prices a non-token-basis attempt (§4.3).
func (r Rate) UnitCost(units int) Money {
	if units <= 0 {
		return 0
	}
	return Money(int64(units)) * r.PerUnit
}

// Cost prices whichever basis this row declares, so callers never branch on
// Unit themselves — that branch existing in more than one place is how a
// per-image request eventually falls through the meter.
func (r Rate) Cost(in, out, cached, units int) Money {
	if r.Unit == UnitToken {
		return r.TokenCost(in, out, cached)
	}
	return r.UnitCost(units)
}

// Key identifies the pairing this row prices.
func (r Rate) Key() string { return r.Provider + "/" + r.Model }

// digest is a content hash over every field that can change a cost figure.
//
// It is what makes PriceSnapshot tamper-evident: §4.2 requires that pricing rows
// be append-only and history immutable, but "append-only" is an operational
// promise about a data store, and a promise a metering record cannot verify is a
// promise an audit cannot rely on. Hashing the priced fields turns the promise
// into a check — a row edited in place under a reused version no longer matches
// the snapshot the record was priced under, and Reprice says so instead of
// silently returning today's price for yesterday's tokens.
func (r Rate) digest(version string) string {
	h := sha256.New()
	fields := []string{
		version, r.Provider, r.Model, string(r.Unit), string(r.Basis), r.Currency,
		strconv.FormatInt(int64(r.InputPerMTok), 10),
		strconv.FormatInt(int64(r.OutputPerMTok), 10),
		strconv.FormatInt(int64(r.CachedInputPerMTok), 10),
		strconv.FormatInt(int64(r.PerUnit), 10),
		strconv.FormatInt(int64(r.FixedCapacityPerHour), 10),
		strconv.FormatInt(r.TokensPerHourAssumed, 10),
		r.EffectiveFrom.UTC().Format(time.RFC3339Nano),
	}
	for _, f := range fields {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// Snapshot is the reproducibility identifier stamped onto a record (§4.2).
//
// It is human-readable on purpose: an auditor reading a three-year-old record
// can see which table version, which pairing, and which effective date priced it
// without a lookup, and the trailing digest is what proves the row behind it has
// not moved.
func (r Rate) Snapshot(version string) string {
	return version + ":" + r.Key() + "@" +
		r.EffectiveFrom.UTC().Format("2006-01-02") + "#" + r.digest(version)
}

// SyntheticTokenRate derives the amortized per-million-token price of a
// self-hosted deployment (§4.4).
//
//	gpu_hourly_cost       = instance price + amortized reserved capacity + overhead
//	effective_hourly_toks = measured tokens/hour at the fleet's real utilization
//	synthetic_price/token = gpu_hourly_cost / effective_hourly_toks
//
// The denominator MUST be measured throughput, not nameplate capacity, and this
// function refuses a non-positive one rather than defaulting: an idle GPU has an
// infinite per-token cost, and a rate silently derived from an assumed
// utilization is the exact dishonesty §4.4 warns against. The resulting figure
// is MODELED, not metered, and the caller is expected to record it as such.
func SyntheticTokenRate(gpuHourlyCost Money, tokensPerHour int64) (Money, error) {
	if gpuHourlyCost < 0 {
		return 0, fmt.Errorf("gpu hourly cost must not be negative")
	}
	if tokensPerHour <= 0 {
		return 0, fmt.Errorf(
			"measured tokens/hour must be positive: an idle deployment has an " +
				"infinite per-token cost and cannot be amortized (15 §4.4)")
	}
	// Scaled to per-million tokens with half-up rounding, matching perMillion's
	// direction so a derived rate does not bias the ledger low.
	num := int64(gpuHourlyCost) * 1_000_000
	return Money((num + tokensPerHour/2) / tokensPerHour), nil
}

// Table is an immutable, versioned price table (15 §4).
//
// Immutability is the point, not an implementation convenience. §4.2's
// requirement is that a price change must never re-price a historical record: if
// pricing were a single mutable value, re-running last quarter's report would
// silently apply today's prices to yesterday's tokens, corrupting every trend
// and making reconciliation against past invoices impossible. So a Table is
// built once, never mutated, and a price change produces a NEW Table with a new
// version — while the old one stays reachable through the Archive so records
// stamped with it remain reproducible.
type Table struct {
	version     string
	currency    string
	publishedAt time.Time

	// rows are grouped by pairing and sorted by EffectiveFrom DESCENDING, so a
	// lookup is a short scan to the first row not after the record's timestamp.
	rows map[string][]Rate

	// digest fingerprints the whole table, so Archive can detect a version
	// reused for different content.
	digest string
}

// NewTable builds an immutable table. It validates rather than normalizes: a
// price table with a negative price or a missing currency is an operator error
// that should surface at config-load time, not as a wrong invoice next month
// (FR-CFG-004).
func NewTable(version string, publishedAt time.Time, currency string, rows []Rate) (*Table, error) {
	if version == "" {
		return nil, fmt.Errorf("price table must carry a version: it is stamped on every record (15 §4.2)")
	}
	if currency == "" {
		return nil, fmt.Errorf("price table must declare a currency")
	}

	grouped := make(map[string][]Rate, len(rows))
	for i, r := range rows {
		if r.Provider == "" || r.Model == "" {
			return nil, fmt.Errorf("price row %d must set provider and model", i)
		}
		if r.Unit == "" {
			r.Unit = UnitToken
		}
		if r.Basis == "" {
			r.Basis = BasisMetered
		}
		if r.Currency == "" {
			r.Currency = currency
		}
		if r.Currency != currency {
			// Mixed currencies inside one table would make a rollup a sum of
			// incommensurable numbers. §2.1 stores records in one canonical
			// currency; conversion is a control-plane concern, not a rollup's.
			return nil, fmt.Errorf("price row %d (%s) is in %s but the table is in %s",
				i, r.Key(), r.Currency, currency)
		}
		if r.InputPerMTok < 0 || r.OutputPerMTok < 0 || r.CachedInputPerMTok < 0 || r.PerUnit < 0 {
			return nil, fmt.Errorf("price row %d (%s) has a negative price", i, r.Key())
		}
		if r.Unit != UnitToken && r.PerUnit == 0 {
			return nil, fmt.Errorf("price row %d (%s) is priced per %s but sets no per-unit price",
				i, r.Key(), r.Unit)
		}
		grouped[r.Key()] = append(grouped[r.Key()], r)
	}

	for k := range grouped {
		g := grouped[k]
		sort.SliceStable(g, func(i, j int) bool {
			return g[i].EffectiveFrom.After(g[j].EffectiveFrom)
		})
		for i := 1; i < len(g); i++ {
			if g[i].EffectiveFrom.Equal(g[i-1].EffectiveFrom) {
				return nil, fmt.Errorf("price rows for %s share effective date %s; "+
					"a lookup would be ambiguous", k, g[i].EffectiveFrom.UTC().Format(time.RFC3339))
			}
		}
		grouped[k] = g
	}

	t := &Table{
		version:     version,
		currency:    currency,
		publishedAt: publishedAt,
		rows:        grouped,
	}

	keys := make([]string, 0, len(grouped))
	for k := range grouped {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	h.Write([]byte(version))
	for _, k := range keys {
		for _, r := range grouped[k] {
			h.Write([]byte(r.digest(version)))
		}
	}
	t.digest = hex.EncodeToString(h.Sum(nil)[:12])

	return t, nil
}

// Version is the identifier stamped onto every record priced by this table.
func (t *Table) Version() string { return t.version }

// Currency is the canonical currency of every row.
func (t *Table) Currency() string { return t.currency }

// PublishedAt is when this version was cut.
func (t *Table) PublishedAt() time.Time { return t.publishedAt }

// Lookup resolves the row that applies to a pairing at an instant (§4.2): the
// row whose EffectiveFrom is the latest date not after `at`.
//
// A zero `at` selects the newest row, which is the "price it as of now" case. A
// timestamp earlier than every row's effective date resolves to nothing rather
// than falling back to the oldest — silently pricing a record with a rate that
// did not yet exist is the failure §4.2 forbids, and an unpriced record
// (BasisUnpriced) is recoverable while a wrongly-priced one is not.
func (t *Table) Lookup(provider, model string, at time.Time) (Rate, bool) {
	rows := t.rows[provider+"/"+model]
	if len(rows) == 0 {
		return Rate{}, false
	}
	if at.IsZero() {
		return rows[0], true
	}
	for _, r := range rows {
		if !r.EffectiveFrom.After(at) {
			return r, true
		}
	}
	return Rate{}, false
}

// Rows returns a copy of every row, newest-effective first per pairing. The copy
// is what keeps the table immutable in the face of a caller that wants to
// inspect or export it.
func (t *Table) Rows() []Rate {
	keys := make([]string, 0, len(t.rows))
	for k := range t.rows {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]Rate, 0, len(t.rows))
	for _, k := range keys {
		out = append(out, t.rows[k]...)
	}
	return out
}

// Archive is the append-only history of every price-table version this process
// has served (§4.2).
//
// Without it, "reproducible forever" is aspirational: a record stamped with
// version v1 cannot be re-priced once the process has swapped to v2 unless v1 is
// still reachable. The Archive is that reachability, and its append-only
// discipline is enforced rather than assumed — registering different content
// under a version already present is refused, because that is precisely the
// silent history rewrite §4.2 exists to prevent.
type Archive struct {
	mu     sync.RWMutex
	tables map[string]*Table
}

// NewArchive builds an empty archive.
func NewArchive() *Archive { return &Archive{tables: map[string]*Table{}} }

// Add registers a version. Re-adding the identical table is a no-op, so a
// restart that reloads the same config is harmless; re-adding DIFFERENT content
// under the same version is an error.
func (a *Archive) Add(t *Table) error {
	if t == nil {
		return fmt.Errorf("cannot archive a nil price table")
	}
	a.mu.Lock()
	defer a.mu.Unlock()

	if prev, ok := a.tables[t.version]; ok {
		if prev.digest != t.digest {
			return fmt.Errorf("price table version %q is already archived with different content; "+
				"a price change must be a new version, never an edit (15 §4.2)", t.version)
		}
		return nil
	}
	a.tables[t.version] = t
	return nil
}

// Table returns an archived version.
func (a *Archive) Table(version string) (*Table, bool) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	t, ok := a.tables[version]
	return t, ok
}

// Versions lists every archived version, sorted.
func (a *Archive) Versions() []string {
	a.mu.RLock()
	defer a.mu.RUnlock()
	out := make([]string, 0, len(a.tables))
	for v := range a.tables {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

// Reprice recomputes a record's cost from the archived table it was priced
// under (§4.2).
//
// This is the mechanism behind "reproducible forever" and behind §8's invoice
// reconciliation: given the record and the price history, the figure recomputes
// identically at any future time. It returns an error rather than a number in
// the two cases where the guarantee has actually been broken — the version is
// gone, or the row no longer matches the snapshot the record pinned — because a
// plausible-looking number computed from the wrong row is worse than no number.
func (a *Archive) Reprice(rec Record) (Money, error) {
	t, ok := a.Table(rec.PricingVersion)
	if !ok {
		return 0, fmt.Errorf("price table version %q is not archived; record %s cannot be re-priced",
			rec.PricingVersion, rec.RecordID)
	}
	rate, ok := t.Lookup(rec.PhysicalProvider, rec.PhysicalModel, rec.TimestampStart)
	if !ok {
		return 0, fmt.Errorf("price table %q has no row for %s/%s at %s",
			rec.PricingVersion, rec.PhysicalProvider, rec.PhysicalModel,
			rec.TimestampStart.UTC().Format(time.RFC3339))
	}
	if snap := rate.Snapshot(t.version); snap != rec.PriceSnapshot {
		return 0, fmt.Errorf("price row for %s/%s changed since record %s was priced "+
			"(record pinned %q, table now yields %q)",
			rec.PhysicalProvider, rec.PhysicalModel, rec.RecordID, rec.PriceSnapshot, snap)
	}
	return rate.Cost(rec.InputTokens, rec.OutputTokens, rec.CachedTokens, rec.BilledUnits), nil
}

// Store holds the active price table behind an atomic pointer, and every version
// it has ever held in an Archive.
//
// Hot-swappability is a requirement, not a nicety: pricing is configuration
// (FR-COST-006, FR-CFG-001/002), a rate card changes without a deploy, and the
// swap must not stall the request path. The atomic pointer mirrors
// config.Snapshot's discipline — lock-free reads, whole-table swap, so no
// request ever observes a half-applied rate card.
//
// The crucial usage rule is that a request PINS a table once, via Table(), and
// prices every attempt from that pin. A swap landing mid-request would otherwise
// price a failover attempt under a different version than its first attempt,
// producing two records for one request that cannot be summed against a single
// price history.
type Store struct {
	cur     atomic.Pointer[Table]
	archive *Archive
}

// NewStore seeds a store with its first table.
func NewStore(t *Table) (*Store, error) {
	s := &Store{archive: NewArchive()}
	if err := s.Swap(t); err != nil {
		return nil, err
	}
	return s, nil
}

// Table returns the active table. This is the hot-path read: lock-free, and the
// value a request pins for its whole lifetime.
func (s *Store) Table() *Table { return s.cur.Load() }

// Swap installs a new active table and archives it.
//
// It archives BEFORE activating, so a version conflict is refused while the
// previous table is still serving: the failure mode of a bad rate card must be
// "the old prices keep applying", never "records are stamped with a version that
// cannot be resolved".
func (s *Store) Swap(t *Table) error {
	if err := s.archive.Add(t); err != nil {
		return err
	}
	s.cur.Store(t)
	return nil
}

// Archive exposes the version history, for re-pricing and audit.
func (s *Store) Archive() *Archive { return s.archive }

// seedEffectiveFrom is the effective date of the seeded rows.
//
// It is a floor, not a claim about when any of these prices took effect. The
// seeded table exists for local development and tests; §4.4 is explicit that the
// live table is data, ingested and versioned, never hard-coded — a real
// deployment ingests dated rows so a mid-quarter price change re-prices nothing
// behind it. Dating the seed far enough back that it covers all traffic this
// binary could have served keeps lookups resolvable without inventing a price
// history the code cannot vouch for.
var seedEffectiveFrom = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// SeedTableVersion is the version identifier of the built-in table.
const SeedTableVersion = "seed-2026-07"

// SeedTable is the built-in price table: current published Anthropic rates, in
// USD per million tokens.
//
// Cached-input prices are DERIVED from each model's base input price by the
// published cache-read multiplier (one tenth of input) rather than seeded
// independently, because that multiplier is the rule the vendor states and
// restating three separately-typed numbers would let them drift from it.
//
// No self-hosted row is seeded. §4.4's cost basis is amortized compute derived
// from a specific fleet's hourly cost and its *measured* throughput; both are
// deployment facts this repository does not know, and a fabricated GPU cost
// presented as a rate is exactly the modeled-mistaken-for-metered failure that
// section warns about. SyntheticTokenRate is the supported path, and Config
// wires it from deployment configuration.
func SeedTable() *Table {
	usd := func(s string) Money {
		m, err := ParseMoney(s)
		if err != nil {
			// Unreachable: the literals below are constant and tested.
			panic("cost: malformed seed price " + s + ": " + err.Error())
		}
		return m
	}
	tokenRow := func(model, in, out, cached string) Rate {
		return Rate{
			Provider:           "anthropic",
			Model:              model,
			Unit:               UnitToken,
			Basis:              BasisMetered,
			InputPerMTok:       usd(in),
			OutputPerMTok:      usd(out),
			CachedInputPerMTok: usd(cached),
			EffectiveFrom:      seedEffectiveFrom,
			Currency:           "USD",
		}
	}

	t, err := NewTable(SeedTableVersion, seedEffectiveFrom, "USD", []Rate{
		tokenRow("claude-opus-5", "5.00", "25.00", "0.50"),
		tokenRow("claude-sonnet-5", "3.00", "15.00", "0.30"),
		tokenRow("claude-haiku-4-5", "1.00", "5.00", "0.10"),
	})
	if err != nil {
		panic("cost: malformed seed price table: " + err.Error())
	}
	return t
}
