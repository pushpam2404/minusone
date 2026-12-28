package flow

import (
	"math/big"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// textFunction has a fixed argument list: s for text, i for an int.
type textFunction struct {
	args string
	out  value.Type
	eval func(v []value.Value) (value.Value, error)
}

func ofText(f func(v []value.Value) string) func([]value.Value) (value.Value, error) {
	return func(v []value.Value) (value.Value, error) { return value.OfText(f(v)), nil }
}

const spaces = " "

// textFunctions lists the overloads of each name.
var textFunctions = map[string][]textFunction{
	"lower": {{"s", value.TextType, ofText(func(v []value.Value) string { return strings.ToLower(v[0].S) })}},
	"upper": {{"s", value.TextType, ofText(func(v []value.Value) string { return strings.ToUpper(v[0].S) })}},
	"btrim": {
		{"s", value.TextType, ofText(func(v []value.Value) string { return strings.Trim(v[0].S, spaces) })},
		{"ss", value.TextType, ofText(func(v []value.Value) string { return strings.Trim(v[0].S, v[1].S) })},
	},
	"ltrim": {
		{"s", value.TextType, ofText(func(v []value.Value) string { return strings.TrimLeft(v[0].S, spaces) })},
		{"ss", value.TextType, ofText(func(v []value.Value) string { return strings.TrimLeft(v[0].S, v[1].S) })},
	},
	"rtrim": {
		{"s", value.TextType, ofText(func(v []value.Value) string { return strings.TrimRight(v[0].S, spaces) })},
		{"ss", value.TextType, ofText(func(v []value.Value) string { return strings.TrimRight(v[0].S, v[1].S) })},
	},
	"replace": {{"sss", value.TextType, ofText(func(v []value.Value) string {
		if v[1].S == "" {
			return v[0].S
		}
		return strings.ReplaceAll(v[0].S, v[1].S, v[2].S)
	})}},
	"left": {{"si", value.TextType, ofText(func(v []value.Value) string {
		r := []rune(v[0].S)
		return string(r[:fromEnd(v[1].I, len(r))])
	})}},
	"right": {{"si", value.TextType, ofText(func(v []value.Value) string {
		r := []rune(v[0].S)
		return string(r[len(r)-fromEnd(v[1].I, len(r)):])
	})}},
	"substring": {
		{"si", value.TextType, ofText(func(v []value.Value) string {
			r := []rune(v[0].S)
			return string(r[min(max(v[1].I-1, 0), int64(len(r))):])
		})},
		{"sii", value.TextType, func(v []value.Value) (value.Value, error) {
			if v[2].I < 0 {
				return v[0], sql.Errorf("22011", "negative substring length not allowed")
			}
			r := []rune(v[0].S)
			n := int64(len(r))
			from := min(max(v[1].I-1, 0), n)
			to := min(max(v[1].I-1+v[2].I, from), n)
			return value.OfText(string(r[from:to])), nil
		}},
	},
	"strpos": {{"ss", value.Int4, func(v []value.Value) (value.Value, error) {
		at := strings.Index(v[0].S, v[1].S)
		if at < 0 {
			return value.OfInt(0), nil
		}
		return value.OfInt(int64(utf8.RuneCountInString(v[0].S[:at]) + 1)), nil
	}}},
	"starts_with": {{"ss", value.BoolType, func(v []value.Value) (value.Value, error) {
		return value.OfBool(strings.HasPrefix(v[0].S, v[1].S)), nil
	}}},
	"split_part": {{"ssi", value.TextType, func(v []value.Value) (value.Value, error) {
		parts, n := []string{v[0].S}, v[2].I
		if v[1].S != "" {
			parts = strings.Split(v[0].S, v[1].S)
		}
		if n == 0 {
			return v[0], sql.Errorf("22023", "field position must not be zero")
		}
		if n < 0 {
			n += int64(len(parts)) + 1
		}
		if n < 1 || n > int64(len(parts)) {
			return value.OfText(""), nil
		}
		return value.OfText(parts[n-1]), nil
	}}},
	"length": {{"s", value.Int4, func(v []value.Value) (value.Value, error) {
		return value.OfInt(int64(utf8.RuneCountInString(v[0].S))), nil
	}}},
}

func init() {
	textFunctions["trim"] = textFunctions["btrim"]
	textFunctions["substr"] = textFunctions["substring"]
}

// fromEnd is the count of left and right: a negative one leaves out that many.
func fromEnd(n int64, size int) int {
	if n < 0 {
		n += int64(size)
	}
	return int(min(max(n, 0), int64(size)))
}

func textCall(overloads []textFunction, args []Expr, text string, unknown error) (Expr, error) {
	at := slices.IndexFunc(overloads, func(f textFunction) bool { return len(f.args) == len(args) })
	if at < 0 {
		return Expr{}, unknown
	}
	f := overloads[at]
	args = slices.Clone(args)
	for i, want := range f.args {
		t := map[rune]value.Type{'s': value.TextType, 'i': value.Int4}[want]
		var err error
		if args[i], err = settle(args[i], t); err != nil {
			return Expr{}, err
		}
		if args[i].Type != t {
			return Expr{}, unknown
		}
	}
	return strict(f.out, text, f.eval, args...), nil
}

// concat skips NULLs, unlike ||.
func concat(args []Expr, text string) (Expr, error) {
	args = slices.Clone(args)
	for i := range args {
		var err error
		if args[i], err = settle(args[i], value.TextType); err != nil {
			return Expr{}, err
		}
	}
	return derive(value.TextType, text, func(v []value.Value) (value.Value, error) {
		var sb strings.Builder
		for i := range v {
			sb.WriteString(value.Format(v[i], args[i].Type))
		}
		return value.OfText(sb.String()), nil
	}, args...), nil
}

func sign(a Expr, text string) Expr {
	return strict(value.Decimal(0), text, func(v []value.Value) (value.Value, error) {
		if v[0].Kind == value.Int {
			return value.OfBig(big.NewInt(int64(b2i(v[0].I > 0) - b2i(v[0].I < 0)))), nil
		}
		return value.OfBig(big.NewInt(int64(v[0].N.Sign()))), nil
	}, a)
}
