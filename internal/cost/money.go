package cost

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Money is an exact currency amount held as an integer count of MICRO-CENTS:
// 10^-8 of one currency unit, so $1.00 is 100,000,000 Money.
//
// # Why not float64
//
// A binary float cannot represent most decimal fractions exactly, so a sum of
// float costs accumulates error proportional to the number of terms. Every
// number this package produces exists to be summed: §5 rolls each record up
// five levels of the principal hierarchy, and §8 reconciles that sum against a
// provider invoice. A rollup that does not tie out to the invoice is not
// attribution (NFR-CORR-004), and a drift the design cannot explain is exactly
// the defect signal §8.2 uses reconciliation to detect — so metering must not
// manufacture one. Integer arithmetic makes addition exact and associative: a
// rollup computed in any order is the same number, forever.
//
// # Why micro-cents rather than cents
//
// Cents are far too coarse here. One input token on the cheapest seeded model
// costs $0.000001, which rounds to zero cents; a unit that prices a single
// token at zero makes per-request cost unmeasurable and makes the estimate/
// actual comparison of §3.4 vacuous. Micro-cents represent every seeded
// per-token price exactly and match the unit the budget headers of 09 §8.1
// already publish, so the limiter and the meter speak the same unit.
type Money int64

// MicroCentsPerUnit is how many Money there are in one whole currency unit.
const MicroCentsPerUnit = 100_000_000

// moneyFractionDigits is Money's decimal resolution: 10^-8.
const moneyFractionDigits = 8

// String renders the amount as a plain decimal string with no currency symbol,
// which is what the canonical Cost.Amount field carries (05 §6.3).
//
// Trailing zeros are trimmed to a minimum of two fraction digits, so an
// ordinary figure reads as money ("1.50") while a sub-cent per-request figure
// keeps every digit it has ("0.00061"). Rendering is lossless in both cases:
// the trimmed digits were zero.
func (m Money) String() string {
	v := int64(m)
	neg := v < 0
	if neg {
		v = -v
	}

	frac := strconv.FormatInt(v%MicroCentsPerUnit, 10)
	frac = strings.Repeat("0", moneyFractionDigits-len(frac)) + frac
	trimmed := strings.TrimRight(frac, "0")
	if len(trimmed) < 2 {
		trimmed = frac[:2]
	}

	s := strconv.FormatInt(v/MicroCentsPerUnit, 10) + "." + trimmed
	if neg {
		s = "-" + s
	}
	return s
}

// ParseMoney reads a decimal string into Money.
//
// Prices enter the gateway as configuration (FR-COST-006), and they are typed
// as STRINGS in that configuration rather than YAML numbers: a YAML scalar like
// `5.00` decodes to a float64, which reintroduces exactly the representation
// error this type exists to eliminate. Parsing from text keeps the config file
// the authoritative decimal and never rounds it on the way in.
func ParseMoney(s string) (Money, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("money value is empty")
	}

	neg := false
	switch s[0] {
	case '+':
		s = s[1:]
	case '-':
		neg, s = true, s[1:]
	}

	whole, frac := s, ""
	if i := strings.IndexByte(s, '.'); i >= 0 {
		whole, frac = s[:i], s[i+1:]
	}
	if whole == "" {
		whole = "0"
	}
	if len(frac) > moneyFractionDigits {
		return 0, fmt.Errorf("money value %q has %d fraction digits; %d is the exact limit",
			s, len(frac), moneyFractionDigits)
	}

	w, err := strconv.ParseInt(whole, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("money value %q is not a decimal number", s)
	}
	if w > math.MaxInt64/MicroCentsPerUnit {
		return 0, fmt.Errorf("money value %q exceeds the representable range", s)
	}

	var f int64
	if frac != "" {
		padded := frac + strings.Repeat("0", moneyFractionDigits-len(frac))
		if f, err = strconv.ParseInt(padded, 10, 64); err != nil || f < 0 {
			return 0, fmt.Errorf("money value %q has a non-numeric fraction", s)
		}
	}

	out := Money(w*MicroCentsPerUnit + f)
	if neg {
		out = -out
	}
	return out, nil
}

// perMillion scales a count by a per-million-units rate: count × rate ÷ 10^6.
//
// Two properties are deliberate. The division is split into whole and remainder
// halves so the intermediate product cannot overflow int64 for any rate up to
// roughly $92,000 per million units — far above any plausible rate card, and
// bounded rather than merely unlikely. And the sub-Money remainder is rounded
// half away from zero rather than truncated: truncating every record downward
// would bias the entire ledger low against the invoice, and a systematic bias
// is what §8.2's reconciliation exists to *detect*, not to be the cause of.
func perMillion(count int, rate Money) Money {
	if count <= 0 || rate <= 0 {
		return 0
	}
	const million = 1_000_000
	n := int64(count)
	out := Money(n/million) * rate
	rem := (n % million) * int64(rate)
	return out + Money((rem+million/2)/million)
}
