package value

import (
	"cmp"
	"math/big"
	"math/rand/v2"
	"strings"
	"testing"
)

func random(rng *rand.Rand, k Kind) Value {
	if rng.IntN(10) == 0 {
		return Value{}
	}
	switch k {
	case Bool:
		return OfBool(rng.IntN(2) == 0)
	case Int:
		return OfInt(int64(rng.Uint64()) >> rng.IntN(64))
	case Numeric:
		n := big.NewInt(int64(rng.Uint64()) >> rng.IntN(64))
		return OfBig(n.Mul(n, Pow10(rng.IntN(30))))
	case Time:
		return OfTime(int64(rng.Uint64()) >> rng.IntN(64))
	}
	b := make([]byte, rng.IntN(5))
	for i := range b {
		b[i] = "\x00\x01\xffab"[rng.IntN(5)]
	}
	return OfText(string(b))
}

func TestEncodingKeepsOrder(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 1))
	for range 200000 {
		k := Kind(1 + rng.IntN(5))
		a, b, tail := random(rng, k), random(rng, k), random(rng, Text)
		ka, kb := Key(Row{a, tail}), Key(Row{b, tail})
		want := Compare(a, b)
		if got := strings.Compare(ka, kb); got != want {
			t.Fatalf("%v vs %v: bytes say %d, values say %d", a, b, got, want)
		}
		if got := strings.Compare(string(AppendDesc(nil, a)), string(AppendDesc(nil, b))); got != -want {
			t.Fatalf("%v vs %v: descending bytes say %d", a, b, got)
		}
		row, err := DecodeRow(ka)
		if err != nil || len(row) != 2 || Compare(row[0], a) != 0 || cmp.Compare(row[0].Kind, a.Kind) != 0 || Compare(row[1], tail) != 0 {
			t.Fatalf("%v came back as %v (%v)", a, row, err)
		}
		if d, err := DecodeDesc(string(AppendDesc(nil, a))); err != nil || Compare(d, a) != 0 {
			t.Fatalf("%v came back as %v (%v)", a, d, err)
		}
	}
}

func TestFormat(t *testing.T) {
	for _, c := range []struct {
		in   string
		typ  Type
		want string
	}{
		{"-0.005", Decimal(2), "-0.01"},
		{"0.004", Decimal(2), "0.00"},
		{"12.5e1", Decimal(1), "125.0"},
		{"-7", Decimal(3), "-7.000"},
		{"2026-01-02 03:04:05.120000+05:30", TimeType, "2026-01-01 21:34:05.12+00"},
		{"2026-01-02", TimeType, "2026-01-02 00:00:00+00"},
		{"2026-01-02 03:04:05+00", TimeType, "2026-01-02 03:04:05+00"},
	} {
		v, err := Parse(c.in, c.typ)
		if err != nil || Format(v, c.typ) != c.want {
			t.Errorf("%s as %s: got %q (%v), want %q", c.in, c.typ, Format(v, c.typ), err, c.want)
		}
	}
}
