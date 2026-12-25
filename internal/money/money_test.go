package money

import (
	"math"
	"math/big"
	"math/rand/v2"
	"testing"
)

func TestParse(t *testing.T) {
	for in, want := range map[string]Amount{
		"0": 0, "1": Dollar, "12.50": 12_500_000_000, "0.000000001": 1, "9223372036.854775807": Max,
	} {
		if got, err := Parse(in); err != nil || got != want {
			t.Errorf("Parse(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"", ".5", "5.", "-1", "+1", "1e3", "1,5", " 1", "0.0000000001", "9223372036.854775808", "١"} {
		if got, err := Parse(in); err == nil {
			t.Errorf("Parse(%q) = %d, want an error", in, got)
		}
	}
	if p, err := ParsePrice("0.0375"); err != nil || p != 37_500 {
		t.Errorf("got %d, %v", p, err)
	}
}

func TestString(t *testing.T) {
	for in, want := range map[Amount]string{
		0: "0.00", 1: "0.000000001", 12_500_000_000: "12.50", -Dollar: "-1.00", 1_234_000_000: "1.234",
		math.MinInt64: "-9223372036.854775808",
	} {
		if got := in.String(); got != want {
			t.Errorf("%d is %q, want %q", int64(in), got, want)
		}
	}
}

// Sum must agree with exact arithmetic, also where 64 bits are not enough.
func TestSum(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for range 20_000 {
		var s Sum
		exact := new(big.Int)
		for range 1 + rng.IntN(5) {
			tokens, price := rng.Int64()>>rng.IntN(63), Price(rng.Int64()>>rng.IntN(63))
			s.Add(tokens, price)
			exact.Add(exact, new(big.Int).Mul(big.NewInt(tokens), big.NewInt(int64(price))))
		}
		exact.Add(exact, big.NewInt(999))
		exact.Div(exact, big.NewInt(1000))
		want := Max
		if exact.IsInt64() {
			want = Amount(exact.Int64())
		}
		if got := s.Total(); got != want {
			t.Fatalf("got %d, want %d", got, want)
		}
	}
}

func TestAddStopsAtMax(t *testing.T) {
	if Add(Max, 1) != Max || Add(1, 2) != 3 {
		t.Fatal("wrong sum")
	}
}
