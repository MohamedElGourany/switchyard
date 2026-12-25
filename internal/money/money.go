// Package money counts money in integers. An amount is a number of nanodollars
// (a billionth of a dollar) and a price is a number of picodollars per token, so
// that a price like "0.0375 dollars per million tokens" is exact.
package money

import (
	"fmt"
	"math"
	"math/bits"
	"strconv"
	"strings"
)

// Amount is a sum of money in nanodollars. An int64 holds 9.2 billion dollars.
type Amount int64

// Dollar is one dollar.
const Dollar Amount = 1e9

// Max is the largest amount. Sums stop there instead of wrapping around.
const Max Amount = math.MaxInt64

// Price is what one token costs, in picodollars. It is the same number as
// millionths of a dollar per million tokens.
type Price int64

// Parse reads a decimal number of dollars, such as "12.50".
func Parse(s string) (Amount, error) {
	n, err := decimal(s, 9)
	return Amount(n), err
}

// ParsePrice reads dollars per million tokens, such as "0.0375".
func ParsePrice(s string) (Price, error) {
	n, err := decimal(s, 6)
	return Price(n), err
}

// decimal reads a non-negative decimal number as an integer with that many
// digits behind the point. It refuses digits it would have to round.
func decimal(s string, digits int) (int64, error) {
	whole, frac, point := strings.Cut(s, ".")
	if whole == "" || point && frac == "" || len(frac) > digits {
		return 0, fmt.Errorf("%q is not an amount with at most %d digits after the point", s, digits)
	}
	all := whole + frac + strings.Repeat("0", digits-len(frac))
	for _, c := range []byte(all) {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%q is not a plain decimal number", s)
		}
	}
	n, err := strconv.ParseInt(all, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%q is too large", s)
	}
	return n, nil
}

// String writes the exact amount in dollars, with at least two decimals.
func (a Amount) String() string {
	sign := ""
	u := uint64(a)
	if a < 0 {
		sign, u = "-", -u
	}
	frac := strings.TrimRight(fmt.Sprintf("%09d", u%1e9), "0")
	for len(frac) < 2 {
		frac += "0"
	}
	return fmt.Sprintf("%s%d.%s", sign, u/1e9, frac)
}

// Dollars is for charts and metrics, where rounding does no harm.
func (a Amount) Dollars() float64 { return float64(a) / 1e9 }

// Add returns a+b, or Max if that does not fit. Both must not be negative.
func Add(a, b Amount) Amount {
	if a > Max-b {
		return Max
	}
	return a + b
}

// Sum collects what the parts of a request cost and rounds once, at the end.
type Sum struct{ hi, lo uint64 }

// Add adds a number of tokens at a price.
func (s *Sum) Add(tokens int64, p Price) {
	if tokens <= 0 || p <= 0 {
		return
	}
	hi, lo := bits.Mul64(uint64(tokens), uint64(p))
	var carry uint64
	s.lo, carry = bits.Add64(s.lo, lo, 0)
	s.hi, _ = bits.Add64(s.hi, hi, carry)
}

// Total returns the sum rounded up to a whole nanodollar.
func (s *Sum) Total() Amount {
	if s.hi >= 1000 {
		return Max
	}
	q, r := bits.Div64(s.hi, s.lo, 1000)
	if q >= math.MaxInt64 {
		return Max
	}
	if r > 0 {
		q++
	}
	return Amount(q)
}
