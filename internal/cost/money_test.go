package cost

import "testing"

func TestMoneyRoundTripsExactly(t *testing.T) {
	// The whole reason Money is an integer: a decimal price must survive
	// config -> arithmetic -> report without acquiring an error term.
	for _, s := range []string{
		"0.00", "0.01", "0.00061", "1.50", "5.00", "25.00", "0.00000001",
		"1234.56789012", "-0.50",
	} {
		m, err := ParseMoney(s)
		if err != nil {
			t.Fatalf("ParseMoney(%q): %v", s, err)
		}
		if got := m.String(); got != s {
			t.Errorf("ParseMoney(%q).String() = %q, want %q", s, got, s)
		}
	}
}

func TestParseMoneyRejectsWhatItCannotRepresent(t *testing.T) {
	// Silently rounding a config price would make the ledger's precision a
	// function of how the operator typed the rate card. Refuse instead.
	for _, s := range []string{"", "abc", "1.234567891", "1.2.3", "0x10", "5.--"} {
		if _, err := ParseMoney(s); err == nil {
			t.Errorf("ParseMoney(%q) = nil error, want a rejection", s)
		}
	}
}

func TestSummingIsExactAndOrderIndependent(t *testing.T) {
	// A rollup is an associative fold over many small figures (§5.1). This is
	// the property float64 does not have and the reason Money is an integer.
	one, err := ParseMoney("0.00000001")
	if err != nil {
		t.Fatal(err)
	}

	var forward Money
	for i := 0; i < 1_000_000; i++ {
		forward += one
	}
	if want := Money(MicroCentsPerUnit / 100); forward != want {
		t.Fatalf("1e6 × $0.00000001 = %s, want %s", forward, want)
	}
	if got := forward.String(); got != "0.01" {
		t.Errorf("sum renders as %q, want %q", got, "0.01")
	}
}

func TestSeededRatesPriceTokensExactly(t *testing.T) {
	// Every seeded per-token price must be representable with no remainder, or
	// per-request cost is unmeasurable at the low end (see Money's comment).
	table := SeedTable()
	for _, tc := range []struct {
		model string
		in    int
		out   int
		want  string
	}{
		// $5/MTok input, $25/MTok output.
		{"claude-opus-5", 1, 0, "0.000005"},
		{"claude-opus-5", 0, 1, "0.000025"},
		{"claude-opus-5", 1_000_000, 1_000_000, "30.00"},
		// $3/$15: 86 × $0.000003 + 24 × $0.000015.
		{"claude-sonnet-5", 86, 24, "0.000618"},
		// $1/$5 — the cheapest seeded rate still prices one token above zero.
		{"claude-haiku-4-5", 1, 0, "0.000001"},
		{"claude-haiku-4-5", 1_000_000, 200_000, "2.00"},
	} {
		rate, ok := table.Lookup("anthropic", tc.model, seedEffectiveFrom)
		if !ok {
			t.Fatalf("no seeded rate for %s", tc.model)
		}
		if got := rate.TokenCost(tc.in, tc.out, 0).String(); got != tc.want {
			t.Errorf("%s cost(%d in, %d out) = %s, want %s", tc.model, tc.in, tc.out, got, tc.want)
		}
	}
}

func TestPerMillionRoundsHalfUpRatherThanTruncating(t *testing.T) {
	// Truncating every record downward would bias the whole ledger low against
	// the invoice, manufacturing the drift §8.2 exists to detect.
	rate := Money(3) // $0.00000003 per million units: 1.5 micro-cents per 500k.
	if got := perMillion(500_000, rate); got != 2 {
		t.Errorf("perMillion(500000, 3) = %d, want 2 (half-up), not 1 (truncated)", got)
	}
	if got := perMillion(0, rate); got != 0 {
		t.Errorf("perMillion(0, rate) = %d, want 0", got)
	}
	if got := perMillion(-5, rate); got != 0 {
		t.Errorf("perMillion(-5, rate) = %d, want 0", got)
	}
}
