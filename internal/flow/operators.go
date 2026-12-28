package flow

import (
	"math/big"
	"strings"
	"unicode/utf8"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func outOfRange(t value.Type) error {
	return sql.Errorf(sql.CodeOutOfRange, "%s out of range", t)
}

func fits(i int64, t value.Type) bool { return t.Mod != 4 || i == int64(int32(i)) }

func limited(v value.Value, t value.Type) (value.Value, error) {
	if t.Overflows(v) {
		return v, sql.Errorf(sql.CodeOutOfRange, "numeric field overflow: %s holds at most %d digits before the decimal point", t, t.Prec-t.Mod)
	}
	return v, nil
}

func cast(e Expr, t value.Type) (Expr, error) {
	if e.lit != nil {
		e.lit.Want = t
		if e.lit.Value.IsNull() {
			return constant(value.Value{}, t), nil
		}
		v, err := value.Parse(e.lit.Value.S, t)
		if err != nil {
			return e, sql.Errorf(sql.CodeBadText, "%s", err.Error())
		}
		if _, err := limited(v, t); err != nil {
			return e, err
		}
		return constant(v, t), nil
	}
	from := e.Type
	if from == t || from.Kind == value.Numeric && t.Kind == value.Numeric && from.Mod == t.Mod && (t.Prec == 0 || from.Prec > 0 && from.Prec <= t.Prec) {
		e.Type = t
		return e, nil
	}
	text := e.Text + "::" + t.String()
	switch {
	case t.Kind == value.Bool && from == value.Int4:
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			return value.OfBool(v[0].I != 0), nil
		}, e), nil
	case t.Kind == value.Text:
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			if from.Kind == value.Bool {
				return value.OfText([]string{"false", "true"}[v[0].I]), nil
			}
			return value.OfText(value.Format(v[0], from)), nil
		}, e), nil
	case from.Kind == value.Text:
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			out, err := value.Parse(v[0].S, t)
			if err != nil {
				return out, sql.Errorf(sql.CodeBadText, "%s", err.Error())
			}
			return limited(out, t)
		}, e), nil
	case from.Kind == value.Int && t.Kind == value.Int:
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			if !fits(v[0].I, t) {
				return v[0], outOfRange(t)
			}
			return v[0], nil
		}, e), nil
	case from.Kind == value.Int && t.Kind == value.Numeric:
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			return limited(value.OfBig(value.Rescale(big.NewInt(v[0].I), 0, t.Mod)), t)
		}, e), nil
	case from.Kind == value.Numeric && t.Kind == value.Numeric:
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			return limited(value.OfBig(value.Rescale(v[0].N, from.Mod, t.Mod)), t)
		}, e), nil
	case from.Kind == value.Numeric && t.Kind == value.Int:
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			n := value.Rescale(v[0].N, from.Mod, 0)
			if !n.IsInt64() || !fits(n.Int64(), t) {
				return v[0], outOfRange(t)
			}
			return value.OfInt(n.Int64()), nil
		}, e), nil
	}
	return e, sql.Errorf(sql.CodeTypeMismatch, "cannot cast type %s to %s", from, t)
}

func (b *binder) condition(x sql.Expr) (Expr, error) {
	e, err := b.bind(x)
	if err != nil {
		return e, err
	}
	return asBool(e)
}

func asBool(e Expr) (Expr, error) {
	e, err := settle(e, value.BoolType)
	if err == nil && e.Type.Kind != value.Bool {
		err = sql.Errorf(sql.CodeTypeMismatch, "expected a condition, got %s", e.Type)
	}
	return e, err
}

func (b *binder) unary(x *sql.Unary) (Expr, error) {
	e, err := b.bind(x.X)
	if err != nil {
		return e, err
	}
	if x.Op == "not" {
		if e, err = asBool(e); err != nil {
			return e, err
		}
		return strict(value.BoolType, "not ("+e.Text+")", func(v []value.Value) (value.Value, error) {
			return value.OfBool(v[0].I == 0), nil
		}, e), nil
	}
	return arithmetic("-", constant(value.OfInt(0), value.Int4), e)
}

func (b *binder) binary(x *sql.Binary) (Expr, error) {
	es, err := b.bindAll(x.L, x.R)
	if err != nil {
		return Expr{}, err
	}
	switch x.Op {
	case "and", "or":
		return logic(x.Op, es[0], es[1])
	case "+", "-", "*", "/", "%":
		return arithmetic(x.Op, es[0], es[1])
	case "||":
		if es[0].Type.Kind != value.Text && es[1].Type.Kind != value.Text {
			return Expr{}, sql.Errorf(sql.CodeNoFunction, "operator does not exist: %s || %s", es[0].Type, es[1].Type)
		}
		for i, e := range es {
			if es[i], err = cast(e, value.TextType); err != nil {
				return Expr{}, err
			}
		}
		return strict(value.TextType, "("+es[0].Text+" || "+es[1].Text+")", func(v []value.Value) (value.Value, error) {
			return value.OfText(v[0].S + v[1].S), nil
		}, es...), nil
	}
	return comparison(x.Op, es[0], es[1])
}

// logic follows SQL's three-valued rules and skips the right side when the left
// side has already decided.
func logic(op string, l, r Expr) (Expr, error) {
	l, err := asBool(l)
	if err != nil {
		return l, err
	}
	if r, err = asBool(r); err != nil {
		return r, err
	}
	decides := int64(b2i(op == "or"))
	e := Expr{Type: value.BoolType, Text: "(" + l.Text + " " + op + " " + r.Text + ")", refs: append(append([]int{}, l.refs...), r.refs...)}
	e.Eval = func(row value.Row) (value.Value, error) {
		a, err := l.Eval(row)
		if err != nil || !a.IsNull() && a.I == decides {
			return a, err
		}
		b, err := r.Eval(row)
		if err != nil || !b.IsNull() && b.I == decides {
			return b, err
		}
		if a.IsNull() {
			return a, nil
		}
		return b, nil
	}
	return e, nil
}

func comparison(op string, l, r Expr) (Expr, error) {
	es, _, err := unify(op, []Expr{l, r})
	if err != nil {
		return Expr{}, err
	}
	test := map[string]func(int) bool{
		"=":  func(c int) bool { return c == 0 },
		"<>": func(c int) bool { return c != 0 },
		"<":  func(c int) bool { return c < 0 },
		"<=": func(c int) bool { return c <= 0 },
		">":  func(c int) bool { return c > 0 },
		">=": func(c int) bool { return c >= 0 },
	}[op]
	return strict(value.BoolType, "("+es[0].Text+" "+op+" "+es[1].Text+")", func(v []value.Value) (value.Value, error) {
		return value.OfBool(test(value.Compare(v[0], v[1]))), nil
	}, es...), nil
}

func numeric(e Expr) bool { return e.Type.Kind == value.Int || e.Type.Kind == value.Numeric }

func arithmetic(op string, l, r Expr) (Expr, error) {
	var err error
	if l.lit != nil && r.lit == nil {
		l, err = settle(l, r.Type)
	} else if r.lit != nil {
		r, err = settle(r, l.Type)
	}
	if err != nil {
		return l, err
	}
	if !numeric(l) || !numeric(r) {
		return l, mismatch("operator "+op, l.Type, r.Type)
	}
	text := "(" + l.Text + " " + op + " " + r.Text + ")"
	if l.Type.Kind == value.Int && r.Type.Kind == value.Int {
		t := l.Type
		t.Mod = max(t.Mod, r.Type.Mod)
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			n, err := intOp(op, v[0].I, v[1].I)
			if err == nil && !fits(n, t) {
				err = outOfRange(t)
			}
			return value.OfInt(n), err
		}, l, r), nil
	}
	ls, rs := l.Type.Mod*b2i(l.Type.Kind == value.Numeric), r.Type.Mod*b2i(r.Type.Kind == value.Numeric)
	if l, err = cast(l, value.Decimal(ls)); err != nil {
		return l, err
	}
	if r, err = cast(r, value.Decimal(rs)); err != nil {
		return r, err
	}
	scale := max(ls, rs)
	switch op {
	case "*":
		scale = ls + rs
	case "/":
		scale = max(scale, divScale)
	}
	return strict(value.Decimal(scale), text, func(v []value.Value) (value.Value, error) {
		a, b := v[0].N, v[1].N
		if (op == "/" || op == "%") && b.Sign() == 0 {
			return value.Value{}, sql.Errorf(sql.CodeDivByZero, "division by zero")
		}
		out := new(big.Int)
		switch op {
		case "*":
			return value.OfBig(out.Mul(a, b)), nil
		case "/":
			return value.OfBig(value.DivRound(value.Rescale(a, ls, scale+rs), b)), nil
		}
		a, b = value.Rescale(a, ls, scale), value.Rescale(b, rs, scale)
		switch op {
		case "+":
			out.Add(a, b)
		case "-":
			out.Sub(a, b)
		default:
			out.Rem(a, b)
		}
		return value.OfBig(out), nil
	}, l, r), nil
}

// divScale is the number of decimals of numeric division and avg.
const divScale = 16

func intOp(op string, a, b int64) (int64, error) {
	var n int64
	ok := true
	switch op {
	case "+":
		n = a + b
		ok = (n > a) == (b > 0)
	case "-":
		n = a - b
		ok = (n < a) == (b > 0)
	case "*":
		n = a * b
		ok = a == 0 || b == 0 || n/b == a && !(a == -1 && b == -1<<63) && !(b == -1 && a == -1<<63)
	default:
		if b == 0 {
			return 0, sql.Errorf(sql.CodeDivByZero, "division by zero")
		}
		if op == "%" {
			if b == -1 {
				return 0, nil
			}
			return a % b, nil
		}
		ok = !(a == -1<<63 && b == -1)
		if ok {
			n = a / b
		}
	}
	if !ok {
		return 0, outOfRange(value.Int8)
	}
	return n, nil
}

func (b *binder) in(x *sql.In) (Expr, error) {
	es, err := b.bindAll(append([]sql.Expr{x.X}, x.List...)...)
	if err != nil {
		return Expr{}, err
	}
	if es, _, err = unify("IN", es); err != nil {
		return Expr{}, err
	}
	return derive(value.BoolType, es[0].Text+" in ("+texts(es[1:])+")", func(v []value.Value) (value.Value, error) {
		null := v[0].IsNull()
		for _, o := range v[1:] {
			if v[0].IsNull() || o.IsNull() {
				null = true
			} else if value.Compare(v[0], o) == 0 {
				return value.OfBool(true), nil
			}
		}
		if null {
			return value.Value{}, nil
		}
		return value.OfBool(false), nil
	}, es...), nil
}

func (b *binder) like(x *sql.Like) (Expr, error) {
	es, err := b.bindAll(x.X, x.Pattern)
	if err != nil {
		return Expr{}, err
	}
	for i := range es {
		if es[i], err = settle(es[i], value.TextType); err != nil {
			return Expr{}, err
		}
		if es[i].Type.Kind != value.Text {
			return Expr{}, sql.Errorf(sql.CodeTypeMismatch, "LIKE needs text, got %s", es[i].Type)
		}
	}
	op := " like "
	if x.Fold {
		op = " ilike "
	}
	return strict(value.BoolType, es[0].Text+op+es[1].Text, func(v []value.Value) (value.Value, error) {
		s, p := v[0].S, v[1].S
		if x.Fold {
			s, p = strings.ToLower(s), strings.ToLower(p)
		}
		return value.OfBool(like(s, p)), nil
	}, es...), nil
}

// like matches % and _ with backtracking to the last % only, so it is never
// worse than len(s) * len(p).
func like(s, p string) bool {
	star, mark := -1, 0
	i, j := 0, 0
	for i < len(s) {
		if j < len(p) && p[j] == '%' {
			star, mark = j, i
			j++
			continue
		}
		if j < len(p) {
			if p[j] == '_' {
				_, w := utf8.DecodeRuneInString(s[i:])
				i += w
				j++
				continue
			}
			k := j
			if p[k] == '\\' && k+1 < len(p) {
				k++
			}
			if p[k] == s[i] {
				i++
				j = k + 1
				continue
			}
		}
		if star < 0 {
			return false
		}
		_, w := utf8.DecodeRuneInString(s[mark:])
		mark += w
		i, j = mark, star+1
	}
	for j < len(p) && p[j] == '%' {
		j++
	}
	return j == len(p)
}
