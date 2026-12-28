// Package value holds SQL values, their types and an encoding whose byte order
// is the SQL order.
package value

import (
	"cmp"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"
)

// Kind is the runtime tag of a value.
type Kind uint8

const (
	Null Kind = iota
	Bool
	Int
	Numeric
	Text
	Time // timestamptz, microseconds since the Unix epoch
)

// Type is a column type. Mod is the width in bytes for Int (4 or 8) and the
// number of decimals for Numeric. Keeping the scale in the type means values of
// one column always compare and group by their coefficient alone. Prec is the most
// digits a declared numeric(p,s) may hold, or 0 for the result of a calculation.
type Type struct {
	Kind Kind
	Mod  int
	Prec int `json:",omitempty"`
}

var (
	BoolType = Type{Kind: Bool}
	Int4     = Type{Kind: Int, Mod: 4}
	Int8     = Type{Kind: Int, Mod: 8}
	TextType = Type{Kind: Text}
	TimeType = Type{Kind: Time}
)

// Decimal is numeric with a fixed number of decimals.
func Decimal(scale int) Type { return Type{Kind: Numeric, Mod: scale} }

func (t Type) String() string {
	switch t.Kind {
	case Bool:
		return "boolean"
	case Int:
		if t.Mod == 4 {
			return "integer"
		}
		return "bigint"
	case Numeric:
		return fmt.Sprintf("numeric(%d,%d)", cmp.Or(t.Prec, 38), t.Mod)
	case Text:
		return "text"
	case Time:
		return "timestamptz"
	}
	return "unknown"
}

// Overflows says whether v has more digits than a declared numeric(p,s) allows.
func (t Type) Overflows(v Value) bool {
	return t.Prec > 0 && v.Kind == Numeric && v.N.CmpAbs(Pow10(t.Prec)) >= 0
}

// Value is one SQL value. The zero Value is NULL.
type Value struct {
	Kind Kind
	I    int64    // Bool (0 or 1), Int, Time
	S    string   // Text
	N    *big.Int // Numeric coefficient; never changed after creation
}

func OfInt(i int64) Value    { return Value{Kind: Int, I: i} }
func OfText(s string) Value  { return Value{Kind: Text, S: s} }
func OfTime(us int64) Value  { return Value{Kind: Time, I: us} }
func OfBig(n *big.Int) Value { return Value{Kind: Numeric, N: n} }

func OfBool(b bool) Value {
	if b {
		return Value{Kind: Bool, I: 1}
	}
	return Value{Kind: Bool}
}

func (v Value) IsNull() bool { return v.Kind == Null }

// True is SQL truth: NULL is not true.
func (v Value) True() bool { return v.Kind == Bool && v.I == 1 }

// Compare orders two values of the same type. NULL sorts last, as in Postgres.
func Compare(a, b Value) int {
	if a.Kind == Null || b.Kind == Null {
		return -cmp.Compare(min(a.Kind, 1), min(b.Kind, 1))
	}
	switch a.Kind {
	case Text:
		return strings.Compare(a.S, b.S)
	case Numeric:
		return a.N.Cmp(b.N)
	}
	return cmp.Compare(a.I, b.I)
}

// Row is a tuple.
type Row []Value

// Pow10 returns 10^n.
func Pow10(n int) *big.Int { return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil) }

// Rescale converts a coefficient between scales, rounding halves away from zero.
func Rescale(n *big.Int, from, to int) *big.Int {
	if from == to {
		return n
	}
	if to > from {
		return new(big.Int).Mul(n, Pow10(to-from))
	}
	return DivRound(n, Pow10(from-to))
}

// DivRound divides, rounding halves away from zero.
func DivRound(a, b *big.Int) *big.Int {
	q, r := new(big.Int).QuoRem(a, b, new(big.Int))
	if r.Lsh(r, 1).CmpAbs(b) >= 0 {
		if (a.Sign() < 0) == (b.Sign() < 0) {
			q.Add(q, big.NewInt(1))
		} else {
			q.Sub(q, big.NewInt(1))
		}
	}
	return q
}

func formatDecimal(n *big.Int, scale int) string {
	s := n.String()
	if scale == 0 {
		return s
	}
	sign := ""
	if s[0] == '-' {
		sign, s = "-", s[1:]
	}
	if len(s) <= scale {
		s = strings.Repeat("0", scale-len(s)+1) + s
	}
	return sign + s[:len(s)-scale] + "." + s[len(s)-scale:]
}

// ParseDecimal reads a decimal literal and returns its coefficient and scale.
func ParseDecimal(s string) (*big.Int, int, bool) {
	digits, exp, hasExp := strings.Cut(strings.ToLower(s), "e")
	e := 0
	if hasExp {
		var err error
		if e, err = strconv.Atoi(exp); err != nil || e > 1000 || e < -1000 {
			return nil, 0, false
		}
	}
	whole, frac, _ := strings.Cut(digits, ".")
	if whole+frac == "" || strings.ContainsAny(whole+frac, "_ ") || strings.ContainsAny(frac, "+-") {
		return nil, 0, false
	}
	n, ok := new(big.Int).SetString(whole+frac, 10)
	if !ok {
		return nil, 0, false
	}
	scale := len(frac) - e
	if scale < 0 {
		return n.Mul(n, Pow10(-scale)), 0, true
	}
	return n, scale, true
}

// Format renders a value the way Postgres prints it with TimeZone=UTC.
func Format(v Value, t Type) string {
	switch v.Kind {
	case Bool:
		if v.I == 1 {
			return "t"
		}
		return "f"
	case Int:
		return strconv.FormatInt(v.I, 10)
	case Numeric:
		return formatDecimal(v.N, t.Mod)
	case Text:
		return v.S
	case Time:
		tm := time.UnixMicro(v.I).UTC()
		if tm.Nanosecond() == 0 {
			return tm.Format("2006-01-02 15:04:05+00")
		}
		return strings.TrimRight(tm.Format("2006-01-02 15:04:05.000000"), "0") + "+00"
	}
	return ""
}

var timeLayouts = []string{
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999Z07",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04Z07:00",
	"2006-01-02 15:04Z07",
	"2006-01-02 15:04",
	"2006-01-02Z07:00",
	"2006-01-02",
}

// Parse reads the text form of a value of type t.
func Parse(s string, t Type) (Value, error) {
	bad := func() (Value, error) {
		return Value{}, fmt.Errorf("invalid input syntax for type %s: %q", t, s)
	}
	switch t.Kind {
	case Text:
		return OfText(s), nil
	case Bool:
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "t", "true", "yes", "on", "1":
			return OfBool(true), nil
		case "f", "false", "no", "off", "0":
			return OfBool(false), nil
		}
		return bad()
	case Int:
		i, err := strconv.ParseInt(strings.TrimSpace(s), 10, t.Mod*8)
		if err != nil {
			return bad()
		}
		return OfInt(i), nil
	case Numeric:
		n, scale, ok := ParseDecimal(strings.TrimSpace(s))
		if !ok {
			return bad()
		}
		return OfBig(Rescale(n, scale, t.Mod)), nil
	case Time:
		s := strings.TrimSpace(s)
		if at := len(s) - 3; at > 0 && strings.EqualFold(s[at:], "UTC") {
			s = strings.TrimSpace(s[:at]) + "Z"
		}
		s = strings.Replace(s, "T", " ", 1)
		for _, layout := range timeLayouts {
			if tm, err := time.Parse(layout, s); err == nil {
				return OfTime(tm.UnixMicro()), nil
			}
		}
	}
	return bad()
}
