package cost

import (
	"strings"
	"testing"
	"time"
)

func usd(t *testing.T, s string) Money {
	t.Helper()
	m, err := ParseMoney(s)
	if err != nil {
		t.Fatalf("ParseMoney(%q): %v", s, err)
	}
	return m
}

var (
	jan = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	jun = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)
)

func tokenRate(t *testing.T, provider, model, in, out string, from time.Time) Rate {
	t.Helper()
	return Rate{
		Provider:      provider,
		Model:         model,
		Unit:          UnitToken,
		Basis:         BasisMetered,
		InputPerMTok:  usd(t, in),
		OutputPerMTok: usd(t, out),
		EffectiveFrom: from,
		Currency:      "USD",
	}
}

func TestLookupResolvesTheRowInEffectAtTheRecordsTimestamp(t *testing.T) {
	// §4.2: a price change is a NEW ROW; to price any record you take the row
	// whose effective_from is the latest date not after the record's timestamp.
	table, err := NewTable("v1", jun, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "3.00", "15.00", jan),
		tokenRate(t, "anthropic", "claude-sonnet-5", "4.00", "20.00", jun),
	})
	if err != nil {
		t.Fatal(err)
	}

	before, ok := table.Lookup("anthropic", "claude-sonnet-5", jan.AddDate(0, 2, 0))
	if !ok {
		t.Fatal("no row for a March timestamp")
	}
	if got := before.InputPerMTok; got != usd(t, "3.00") {
		t.Errorf("March priced at %s/MTok, want the January row's 3.00", got)
	}

	after, ok := table.Lookup("anthropic", "claude-sonnet-5", jun.AddDate(0, 1, 0))
	if !ok {
		t.Fatal("no row for a July timestamp")
	}
	if got := after.InputPerMTok; got != usd(t, "4.00") {
		t.Errorf("July priced at %s/MTok, want the June row's 4.00", got)
	}

	// Earlier than every row: refuse rather than fall back to the oldest. An
	// unpriced record is recoverable; a wrongly-priced one is not.
	if _, ok := table.Lookup("anthropic", "claude-sonnet-5", jan.AddDate(-1, 0, 0)); ok {
		t.Error("a timestamp before every effective date resolved to a rate")
	}
}

func TestNewTableRejectsMalformedRateCards(t *testing.T) {
	for _, tc := range []struct {
		name    string
		version string
		rows    []Rate
		want    string
	}{
		{
			name: "no version",
			rows: []Rate{tokenRate(t, "p", "m", "1.00", "2.00", jan)},
			want: "must carry a version",
		},
		{
			// Two rows sharing an effective date make the §4.2 lookup ambiguous,
			// so the same record could price two ways depending on sort stability.
			name:    "ambiguous effective dates",
			version: "v1",
			rows: []Rate{
				tokenRate(t, "p", "m", "1.00", "2.00", jan),
				tokenRate(t, "p", "m", "9.00", "9.00", jan),
			},
			want: "ambiguous",
		},
		{
			name:    "negative price",
			version: "v1",
			rows:    []Rate{tokenRate(t, "p", "m", "-1.00", "2.00", jan)},
			want:    "negative price",
		},
		{
			// A rollup over mixed currencies is a sum of incommensurable numbers.
			name:    "mixed currency",
			version: "v1",
			rows: []Rate{{Provider: "p", Model: "m", Unit: UnitToken,
				Currency: "EUR", EffectiveFrom: jan}},
			want: "but the table is in USD",
		},
		{
			name:    "non-token unit with no price",
			version: "v1",
			rows: []Rate{{Provider: "p", Model: "m", Unit: UnitImage,
				Currency: "USD", EffectiveFrom: jan}},
			want: "sets no per-unit price",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewTable(tc.version, jan, "USD", tc.rows)
			if err == nil {
				t.Fatalf("expected an error mentioning %q", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %v, want it to mention %q", err, tc.want)
			}
		})
	}
}

// TestPriceTableVersionChangeDoesNotRepriceExistingRecords is the §4.2
// guarantee, tested end to end: swapping the active table must leave every
// already-emitted record's cost untouched, and re-pricing that record from the
// archive must reproduce the original figure exactly.
func TestPriceTableVersionChangeDoesNotRepriceExistingRecords(t *testing.T) {
	v1, err := NewTable("v1", jan, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "3.00", "15.00", jan),
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(v1)
	if err != nil {
		t.Fatal(err)
	}

	rec := priceOneAttempt(t, store, jan.AddDate(0, 1, 0), 1_000_000, 1_000_000)
	original := rec.ActualCost
	if want := usd(t, "18.00"); original != want {
		t.Fatalf("record priced at %s, want %s under v1", original, want)
	}

	// A rate card doubles, published as a NEW version — never an edit (§4.2).
	v2, err := NewTable("v2", jun, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "6.00", "30.00", jan),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Swap(v2); err != nil {
		t.Fatal(err)
	}

	if rec.ActualCost != original {
		t.Errorf("the emitted record's cost changed to %s after a table swap; "+
			"records are immutable and history must not be re-priced (§4.2)", rec.ActualCost)
	}
	if rec.PricingVersion != "v1" {
		t.Errorf("record pins version %q, want v1", rec.PricingVersion)
	}

	// Reproducible forever: the archived version re-prices it identically.
	got, err := store.Archive().Reprice(rec)
	if err != nil {
		t.Fatalf("Reprice: %v", err)
	}
	if got != original {
		t.Errorf("Reprice = %s, want the original %s", got, original)
	}

	// A record priced AFTER the swap uses the new prices, so the swap did take
	// effect — this is a version boundary, not a frozen table.
	next := priceOneAttempt(t, store, jun.AddDate(0, 1, 0), 1_000_000, 1_000_000)
	if want := usd(t, "36.00"); next.ActualCost != want {
		t.Errorf("post-swap record priced at %s, want %s under v2", next.ActualCost, want)
	}
	if next.PricingVersion != "v2" {
		t.Errorf("post-swap record pins version %q, want v2", next.PricingVersion)
	}
}

func TestArchiveRefusesToRewriteAVersion(t *testing.T) {
	// "Append-only" is an operational promise a record cannot verify, so the
	// archive makes it a check: the same version may not carry different content.
	v1a, err := NewTable("v1", jan, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "3.00", "15.00", jan),
	})
	if err != nil {
		t.Fatal(err)
	}
	v1b, err := NewTable("v1", jan, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "9.00", "45.00", jan),
	})
	if err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(v1a)
	if err != nil {
		t.Fatal(err)
	}
	err = store.Swap(v1b)
	if err == nil {
		t.Fatal("re-registering version v1 with different prices was accepted")
	}
	if !strings.Contains(err.Error(), "already archived with different content") {
		t.Errorf("error = %v, want it to name the version conflict", err)
	}
	// The refusal must not disturb the table that was already serving.
	if store.Table().Version() != "v1" {
		t.Error("the active table changed despite the swap being refused")
	}
	rate, _ := store.Table().Lookup("anthropic", "claude-sonnet-5", jan)
	if rate.InputPerMTok != usd(t, "3.00") {
		t.Errorf("active rate is %s/MTok, want the original 3.00", rate.InputPerMTok)
	}

	// Re-registering the IDENTICAL table is harmless — a restart reloading the
	// same config must not fail.
	if err := store.Swap(v1a); err != nil {
		t.Errorf("re-registering identical content failed: %v", err)
	}
}

func TestRepriceDetectsARowMutatedUnderAReusedVersion(t *testing.T) {
	// The digest in PriceSnapshot is what turns §4.2's immutability promise into
	// something an audit can verify. Simulate a rewritten history by pointing a
	// record at a fresh archive holding a same-named but different table.
	v1, err := NewTable("v1", jan, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "3.00", "15.00", jan),
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(v1)
	if err != nil {
		t.Fatal(err)
	}
	rec := priceOneAttempt(t, store, jan.AddDate(0, 1, 0), 1000, 1000)

	tampered, err := NewTable("v1", jan, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "30.00", "150.00", jan),
	})
	if err != nil {
		t.Fatal(err)
	}
	archive := NewArchive()
	if err := archive.Add(tampered); err != nil {
		t.Fatal(err)
	}

	if _, err := archive.Reprice(rec); err == nil {
		t.Fatal("re-pricing against a mutated row returned a figure instead of an error")
	} else if !strings.Contains(err.Error(), "changed since record") {
		t.Errorf("error = %v, want it to name the changed row", err)
	}

	// And an unarchived version is refused rather than approximated.
	rec.PricingVersion = "v9"
	if _, err := archive.Reprice(rec); err == nil {
		t.Error("re-pricing against an unarchived version returned a figure")
	}
}

func TestSyntheticTokenRateRefusesAnIdleDeployment(t *testing.T) {
	// §4.4: the synthetic price is utilization-dependent, and an idle GPU has an
	// infinite per-token cost. Defaulting the denominator would launder an
	// assumption into a number nobody can audit.
	if _, err := SyntheticTokenRate(usd(t, "12.00"), 0); err == nil {
		t.Fatal("a zero-throughput deployment yielded a finite per-token rate")
	}
	if _, err := SyntheticTokenRate(usd(t, "12.00"), -1); err == nil {
		t.Fatal("a negative throughput yielded a rate")
	}

	// $12/hour over 4M tokens/hour is $3 per million tokens.
	got, err := SyntheticTokenRate(usd(t, "12.00"), 4_000_000)
	if err != nil {
		t.Fatal(err)
	}
	if want := usd(t, "3.00"); got != want {
		t.Errorf("SyntheticTokenRate = %s per MTok, want %s", got, want)
	}
}

func TestNonTokenBasisFlowsThroughTheSameSchema(t *testing.T) {
	// §4.3: a per-image request and a per-token request must flow through one
	// record schema and one rollup with no special-casing downstream.
	table, err := NewTable("v1", jan, "USD", []Rate{
		{Provider: "self-hosted", Model: "sd-xl", Unit: UnitImage,
			Basis: BasisModeled, PerUnit: usd(t, "0.04"),
			FixedCapacityPerHour: usd(t, "12.00"), TokensPerHourAssumed: 0,
			EffectiveFrom: jan, Currency: "USD"},
	})
	if err != nil {
		t.Fatal(err)
	}

	rate, ok := table.Lookup("self-hosted", "sd-xl", jan)
	if !ok {
		t.Fatal("no per-image row")
	}
	// Cost dispatches on Unit, so the token counts are ignored on this basis.
	if got := rate.Cost(5000, 5000, 0, 3); got != usd(t, "0.12") {
		t.Errorf("3 images cost %s, want 0.12", got)
	}
	if rate.Basis != BasisModeled {
		t.Errorf("basis = %q, want modeled so a consumer never mistakes it for billed (§4.4)",
			rate.Basis)
	}
	if rate.FixedCapacityPerHour != usd(t, "12.00") {
		t.Error("the fixed capacity cost was not retained; §4.4 requires the " +
			"amortization assumption stay visible rather than be inherited silently")
	}
}

func TestSeedTableCarriesTheCurrentPublishedRates(t *testing.T) {
	table := SeedTable()
	if table.Version() != SeedTableVersion {
		t.Errorf("seed version = %q, want %q", table.Version(), SeedTableVersion)
	}
	if table.Currency() != "USD" {
		t.Errorf("seed currency = %q, want USD", table.Currency())
	}

	for _, tc := range []struct{ model, in, out, cached string }{
		{"claude-opus-5", "5.00", "25.00", "0.50"},
		{"claude-sonnet-5", "3.00", "15.00", "0.30"},
		{"claude-haiku-4-5", "1.00", "5.00", "0.10"},
	} {
		rate, ok := table.Lookup("anthropic", tc.model, time.Time{})
		if !ok {
			t.Fatalf("no seeded rate for %s", tc.model)
		}
		if rate.InputPerMTok != usd(t, tc.in) || rate.OutputPerMTok != usd(t, tc.out) {
			t.Errorf("%s = %s/%s per MTok, want %s/%s",
				tc.model, rate.InputPerMTok, rate.OutputPerMTok, tc.in, tc.out)
		}
		if rate.CachedInputPerMTok != usd(t, tc.cached) {
			t.Errorf("%s cached input = %s per MTok, want %s (one tenth of input)",
				tc.model, rate.CachedInputPerMTok, tc.cached)
		}
		if rate.Basis != BasisMetered {
			t.Errorf("%s basis = %q, want metered", tc.model, rate.Basis)
		}
	}

	// No self-hosted row is seeded: §4.4's basis is a deployment fact this
	// repository does not know, and inventing one would present a modeled cost
	// as a billed one.
	for _, r := range table.Rows() {
		if r.Basis == BasisModeled {
			t.Errorf("the seed table carries a modeled row for %s; amortized rates "+
				"must come from deployment configuration (§4.4)", r.Key())
		}
	}
}

func TestSnapshotIdentifiesTheRowThatPricedARecord(t *testing.T) {
	v1, err := NewTable("v1", jan, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "3.00", "15.00", jan),
	})
	if err != nil {
		t.Fatal(err)
	}
	rate, _ := v1.Lookup("anthropic", "claude-sonnet-5", jan)

	snap := rate.Snapshot("v1")
	// Readable enough that an auditor sees version, pairing, and effective date
	// without a lookup; digested so the row behind it cannot move unnoticed.
	for _, want := range []string{"v1:", "anthropic/claude-sonnet-5", "@2026-01-01", "#"} {
		if !strings.Contains(snap, want) {
			t.Errorf("snapshot %q does not contain %q", snap, want)
		}
	}
	if snap == rate.Snapshot("v2") {
		t.Error("the same row under two versions produced the same snapshot")
	}

	changed := rate
	changed.OutputPerMTok = usd(t, "16.00")
	if changed.Snapshot("v1") == snap {
		t.Error("changing a price left the snapshot identical; the digest must " +
			"make a mutated row detectable (§4.2)")
	}
}

func TestArchiveExposesItsVersionHistoryForAudit(t *testing.T) {
	// §4.2's reproducibility is only usable if an auditor can enumerate what is
	// reachable and when each version was cut.
	v1, err := NewTable("v1", jan, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "3.00", "15.00", jan),
	})
	if err != nil {
		t.Fatal(err)
	}
	v2, err := NewTable("v2", jun, "USD", []Rate{
		tokenRate(t, "anthropic", "claude-sonnet-5", "4.00", "20.00", jun),
	})
	if err != nil {
		t.Fatal(err)
	}

	store, err := NewStore(v1)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Swap(v2); err != nil {
		t.Fatal(err)
	}

	versions := store.Archive().Versions()
	if len(versions) != 2 || versions[0] != "v1" || versions[1] != "v2" {
		t.Errorf("archived versions = %v, want [v1 v2]", versions)
	}
	// The superseded version stays reachable, which is what makes a record
	// stamped with it re-priceable.
	archived, ok := store.Archive().Table("v1")
	if !ok {
		t.Fatal("the superseded version is no longer reachable")
	}
	if !archived.PublishedAt().Equal(jan) {
		t.Errorf("v1 published at %s, want %s", archived.PublishedAt(), jan)
	}

	if _, err := NewStore(nil); err == nil {
		t.Error("a nil table was accepted as a store's initial state")
	}
}

// priceOneAttempt runs one metered attempt against a store at a given instant
// and returns its record.
func priceOneAttempt(t *testing.T, store *Store, at time.Time, in, out int) Record {
	t.Helper()
	ledger := NewLedger(LedgerOptions{
		RequestID: "req_1",
		Principal: Principal{Org: "acme", Team: "support", Product: "chatbot",
			Environment: "prod", KeyID: "key-1"},
		LogicalModel: "chat-default",
		Table:        store.Table(),
		Now:          func() time.Time { return at },
	})
	attempt := ledger.Attempt(AttemptSpec{
		Provider: "anthropic", Model: "claude-sonnet-5", Reason: RoutingPrimary,
	})
	attempt.ObserveFinalUsage(canonicalUsage(in, out, 0))
	return attempt.Close(OutcomeSuccess, true)
}
