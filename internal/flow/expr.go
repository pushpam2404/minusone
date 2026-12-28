package flow

import (
	"math/big"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// Expr is a bound expression: names are resolved and types are settled.
type Expr struct {
	Type value.Type
	Eval func(value.Row) (value.Value, error)
	Text string // canonical form; equal texts mean equal expressions
	refs []int  // input columns used
	lit  *sql.Literal
}

type scopeColumn struct {
	table, name string
	typ         value.Type
}

// binder resolves expressions against a row layout.
type binder struct {
	cols []scopeColumn
	// Set while binding the output of a GROUP BY: inner is the binder for the
	// rows that go in, and results are read from the aggregate's output.
	inner  *binder
	groups []Expr
	aggs   *[]Agg
	args   map[string]int
}

func errAt(pos int, code, format string, args ...any) error {
	e := sql.Errorf(code, format, args...)
	e.Pos = pos
	return e
}

func columnExpr(i int, c scopeColumn) Expr {
	name := c.name
	if c.table != "" {
		name = c.table + "." + name
	}
	return Expr{
		Type: c.typ,
		Text: name,
		refs: []int{i},
		Eval: func(r value.Row) (value.Value, error) { return r[i], nil },
	}
}

func (b *binder) column(c *sql.Column) (Expr, error) {
	found := -1
	for i, col := range b.cols {
		if col.name != c.Name || c.Table != "" && col.table != c.Table {
			continue
		}
		if found >= 0 {
			return Expr{}, errAt(c.Pos, sql.CodeAmbiguous, "column reference %q is ambiguous", c.Name)
		}
		found = i
	}
	if found < 0 {
		name := c.Name
		if c.Table != "" {
			name = c.Table + "." + name
		}
		return Expr{}, errAt(c.Pos, sql.CodeNoColumn, "column %q does not exist", name)
	}
	return columnExpr(found, b.cols[found]), nil
}

// constant spells out the type wherever the digits alone do not give it away:
// expressions with equal texts are treated as the same expression.
func constant(v value.Value, t value.Type) Expr {
	text := "null::" + t.String()
	if !v.IsNull() {
		text = value.Format(v, t)
		if t.Kind == value.Text || t.Kind == value.Time {
			text = "'" + strings.ReplaceAll(text, "'", "''") + "'"
		}
		if t == value.Int8 || t == value.Decimal(0) {
			text += "::" + t.String()
		}
	}
	return Expr{Type: t, Text: text, Eval: func(value.Row) (value.Value, error) { return v, nil }}
}

func isAggregate(name string) bool {
	switch name {
	case "count", "sum", "avg", "min", "max":
		return true
	}
	return false
}

func (b *binder) bindAll(xs ...sql.Expr) ([]Expr, error) {
	out := make([]Expr, len(xs))
	for i, x := range xs {
		e, err := b.bind(x)
		if err != nil {
			return nil, err
		}
		out[i] = e
	}
	return out, nil
}

func (b *binder) bind(x sql.Expr) (Expr, error) {
	if b.inner != nil {
		if e, err := b.inner.bind(x); err == nil {
			for i, g := range b.groups {
				if g.Text == e.Text {
					out := columnExpr(i, b.cols[i])
					out.Text = g.Text
					return out, nil
				}
			}
		}
		if c, ok := x.(*sql.Column); ok {
			if _, err := b.inner.bind(x); err != nil {
				return Expr{}, err
			}
			return Expr{}, errAt(c.Pos, sql.CodeGrouping, "column %q must appear in the GROUP BY clause or be used in an aggregate function", c.Name)
		}
	}
	switch x := x.(type) {
	case *sql.Column:
		return b.column(x)
	case *sql.Literal:
		e := constant(x.Value, x.Type)
		if x.Untyped {
			e.lit = x
		}
		return e, nil
	case *sql.Unary:
		return b.unary(x)
	case *sql.Binary:
		return b.binary(x)
	case *sql.IsNull:
		e, err := b.bind(x.X)
		if err != nil {
			return e, err
		}
		text := e.Text + " is null"
		if x.Not {
			text = e.Text + " is not null"
		}
		return derive(value.BoolType, text, func(v []value.Value) (value.Value, error) {
			return value.OfBool(v[0].IsNull() != x.Not), nil
		}, e), nil
	case *sql.In:
		return b.in(x)
	case *sql.Like:
		return b.like(x)
	case *sql.Case:
		return b.caseExpr(x)
	case *sql.Cast:
		e, err := b.bind(x.X)
		if err != nil {
			return e, err
		}
		return cast(e, x.To)
	case *sql.Call:
		if isAggregate(x.Name) {
			return b.aggregate(x)
		}
		return b.call(x)
	}
	panic("unreachable")
}

// derive builds an expression that evaluates all its arguments first.
func derive(t value.Type, text string, f func([]value.Value) (value.Value, error), args ...Expr) Expr {
	e := Expr{Type: t, Text: text}
	for _, a := range args {
		e.refs = append(e.refs, a.refs...)
	}
	e.Eval = func(r value.Row) (value.Value, error) {
		var buf [3]value.Value
		vals := buf[:0]
		for _, a := range args {
			v, err := a.Eval(r)
			if err != nil {
				return v, err
			}
			vals = append(vals, v)
		}
		return f(vals)
	}
	return e
}

// strict is derive for functions that return NULL when any argument is NULL.
func strict(t value.Type, text string, f func([]value.Value) (value.Value, error), args ...Expr) Expr {
	return derive(t, text, func(v []value.Value) (value.Value, error) {
		for _, a := range v {
			if a.IsNull() {
				return value.Value{}, nil
			}
		}
		return f(v)
	}, args...)
}

func call(name string, args ...Expr) string { return name + "(" + texts(args) + ")" }

// settle gives an untyped literal the type t.
func settle(e Expr, t value.Type) (Expr, error) {
	if e.lit == nil {
		return e, nil
	}
	if e.lit.Value.IsNull() {
		return constant(value.Value{}, t), nil
	}
	if t.Kind == value.Numeric {
		// A quoted number keeps its own decimals: x > '1.005' must not round.
		if _, scale, ok := value.ParseDecimal(strings.TrimSpace(e.lit.Value.S)); ok {
			t = value.Decimal(max(scale, 0))
		}
	}
	v, err := value.Parse(e.lit.Value.S, t)
	if err != nil {
		return e, sql.Errorf(sql.CodeBadText, "%s", err.Error())
	}
	return constant(v, t), nil
}

func mismatch(what string, a, b value.Type) error {
	return sql.Errorf(sql.CodeTypeMismatch, "%s cannot combine %s and %s", what, a, b)
}

// unify brings expressions to one common type.
func unify(what string, es []Expr) ([]Expr, value.Type, error) {
	var t value.Type
	for _, e := range es {
		if e.lit != nil {
			continue
		}
		switch {
		case t.Kind == value.Null:
			t = e.Type
		case t.Kind == e.Type.Kind:
			t.Mod = max(t.Mod, e.Type.Mod)
		case t.Kind == value.Int && e.Type.Kind == value.Numeric:
			t = e.Type
		case t.Kind == value.Numeric && e.Type.Kind == value.Int:
		default:
			return nil, t, mismatch(what, t, e.Type)
		}
	}
	if t.Kind == value.Null {
		t = value.TextType
	}
	out := make([]Expr, len(es))
	for i, e := range es {
		s, err := settle(e, t)
		if err != nil {
			return nil, t, err
		}
		out[i] = s
		if t.Kind == value.Numeric {
			t.Mod = max(t.Mod, s.Type.Mod*b2i(s.Type.Kind == value.Numeric))
		}
	}
	for i, e := range out {
		if e.Type.Kind == t.Kind && (t.Kind != value.Numeric || e.Type.Mod == t.Mod) {
			continue
		}
		c, err := cast(e, t)
		if err != nil {
			return nil, t, err
		}
		out[i] = c
	}
	return out, t, nil
}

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

func cast(e Expr, t value.Type) (Expr, error) {
	if e.lit != nil {
		if e.lit.Value.IsNull() {
			return constant(value.Value{}, t), nil
		}
		v, err := value.Parse(e.lit.Value.S, t)
		if err != nil {
			return e, sql.Errorf(sql.CodeBadText, "%s", err.Error())
		}
		return constant(v, t), nil
	}
	from := e.Type
	if from == t {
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
			return out, nil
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
			return value.OfBig(value.Rescale(big.NewInt(v[0].I), 0, t.Mod)), nil
		}, e), nil
	case from.Kind == value.Numeric && t.Kind == value.Numeric:
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			return value.OfBig(value.Rescale(v[0].N, from.Mod, t.Mod)), nil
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

func (b *binder) caseExpr(x *sql.Case) (Expr, error) {
	conds := make([]Expr, len(x.Whens))
	thens := make([]Expr, len(x.Whens)+1)
	thens[len(x.Whens)] = Expr{lit: &sql.Literal{}}
	var err error
	for i, w := range x.Whens {
		if conds[i], err = b.condition(w.Cond); err != nil {
			return Expr{}, err
		}
		if thens[i], err = b.bind(w.Then); err != nil {
			return Expr{}, err
		}
	}
	if x.Else != nil {
		if thens[len(x.Whens)], err = b.bind(x.Else); err != nil {
			return Expr{}, err
		}
	}
	thens, t, err := unify("CASE", thens)
	if err != nil {
		return Expr{}, err
	}
	e := Expr{Type: t, Text: "case"}
	for i, c := range conds {
		e.Text += " when " + c.Text + " then " + thens[i].Text
		e.refs = append(append(e.refs, c.refs...), thens[i].refs...)
	}
	last := thens[len(conds)]
	e.Text += " else " + last.Text + " end"
	e.refs = append(e.refs, last.refs...)
	e.Eval = func(r value.Row) (value.Value, error) {
		for i, c := range conds {
			v, err := c.Eval(r)
			if err != nil {
				return v, err
			}
			if v.True() {
				return thens[i].Eval(r)
			}
		}
		return last.Eval(r)
	}
	return e, nil
}

func (b *binder) aggregate(x *sql.Call) (Expr, error) {
	if b.inner == nil || b.aggs == nil {
		return Expr{}, errAt(x.Pos, sql.CodeGrouping, "aggregate function %s is not allowed here", x.Name)
	}
	a := Agg{Fn: x.Name, Distinct: x.Distinct, Out: value.Int8}
	if x.Star != (len(x.Args) == 0) || len(x.Args) > 1 || x.Star && x.Name != "count" {
		return Expr{}, errAt(x.Pos, sql.CodeNoFunction, "%s takes exactly one argument", x.Name)
	}
	if x.Distinct && x.Name != "count" {
		if x.Name != "min" && x.Name != "max" {
			return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "%s(DISTINCT ...) is not supported", x.Name)
		}
		a.Distinct = false
	}
	if !x.Star {
		arg, err := b.inner.bind(x.Args[0])
		if err != nil {
			return arg, err
		}
		if arg, err = settle(arg, value.TextType); err != nil {
			return arg, err
		}
		a.Arg = arg
		switch x.Name {
		case "min", "max":
			if arg.Type.Kind == value.Bool {
				return arg, errAt(x.Pos, sql.CodeNoFunction, "%s(%s) does not exist", x.Name, arg.Type)
			}
			a.Out = arg.Type
		case "sum", "avg":
			if !numeric(arg) {
				return arg, errAt(x.Pos, sql.CodeNoFunction, "%s(%s) does not exist", x.Name, arg.Type)
			}
			switch {
			case x.Name == "avg":
				a.Out = value.Decimal(divScale)
				if arg.Type.Kind == value.Numeric {
					a.Out.Mod = max(divScale, arg.Type.Mod)
				}
			case arg.Type == value.Int8:
				a.Out = value.Decimal(0)
			case arg.Type.Kind == value.Numeric:
				a.Out = arg.Type
			}
		}
	}
	i, ok := b.args[a.text()]
	if !ok && len(*b.aggs) == maxAggs {
		return Expr{}, errAt(x.Pos, "54011", "a query can have at most %d aggregates", maxAggs)
	}
	if !ok {
		i = len(*b.aggs)
		b.args[a.text()] = i
		*b.aggs = append(*b.aggs, a)
	}
	e := columnExpr(len(b.groups)+i, scopeColumn{name: a.text(), typ: a.Out})
	return e, nil
}

func (b *binder) call(x *sql.Call) (Expr, error) {
	args, err := b.bindAll(x.Args...)
	if err != nil {
		return Expr{}, err
	}
	kinds := make([]string, len(args))
	for i, a := range args {
		kinds[i] = a.Type.String()
	}
	unknown := errAt(x.Pos, sql.CodeNoFunction, "function %s(%s) does not exist", x.Name, strings.Join(kinds, ", "))
	if x.Star || x.Distinct {
		return Expr{}, unknown
	}
	text := call(x.Name, args...)
	switch x.Name {
	case "coalesce", "greatest", "least":
		if len(args) == 0 {
			return Expr{}, unknown
		}
		args, t, err := unify(x.Name, args)
		if err != nil {
			return Expr{}, err
		}
		if x.Name == "coalesce" {
			return coalesce(t, text, args), nil
		}
		want := 1 - 2*b2i(x.Name == "least")
		return derive(t, text, func(v []value.Value) (value.Value, error) {
			var best value.Value
			for _, o := range v {
				if !o.IsNull() && (best.IsNull() || value.Compare(o, best) == want) {
					best = o
				}
			}
			return best, nil
		}, args...), nil
	case "nullif":
		if len(args) != 2 {
			return Expr{}, unknown
		}
		eq, err := comparison("=", args[0], args[1])
		if err != nil {
			return Expr{}, err
		}
		a, err := settle(args[0], value.TextType)
		return derive(a.Type, text, func(v []value.Value) (value.Value, error) {
			if v[0].True() {
				return value.Value{}, nil
			}
			return v[1], nil
		}, eq, a), err
	case "lower", "upper", "length":
		if len(args) != 1 {
			return Expr{}, unknown
		}
		a, err := settle(args[0], value.TextType)
		if err != nil || a.Type.Kind != value.Text {
			return Expr{}, unknown
		}
		t := value.TextType
		if x.Name == "length" {
			t = value.Int4
		}
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			switch x.Name {
			case "lower":
				return value.OfText(strings.ToLower(v[0].S)), nil
			case "upper":
				return value.OfText(strings.ToUpper(v[0].S)), nil
			}
			return value.OfInt(int64(utf8.RuneCountInString(v[0].S))), nil
		}, a), nil
	case "abs":
		if len(args) != 1 || !numeric(args[0]) {
			return Expr{}, unknown
		}
		t := args[0].Type
		return strict(t, text, func(v []value.Value) (value.Value, error) {
			if t.Kind == value.Numeric {
				return value.OfBig(new(big.Int).Abs(v[0].N)), nil
			}
			if n := v[0].I; n < 0 {
				if n == -1<<63 || !fits(-n, t) {
					return v[0], outOfRange(t)
				}
				return value.OfInt(-n), nil
			}
			return v[0], nil
		}, args[0]), nil
	case "round", "floor", "ceil", "ceiling":
		return rounding(x, args, text, unknown)
	case "date_trunc", "extract":
		if len(args) != 2 {
			return Expr{}, unknown
		}
		return b.timePart(x, args, text)
	}
	return Expr{}, unknown
}

func coalesce(t value.Type, text string, args []Expr) Expr {
	e := Expr{Type: t, Text: text}
	for _, a := range args {
		e.refs = append(e.refs, a.refs...)
	}
	e.Eval = func(r value.Row) (value.Value, error) {
		for _, a := range args {
			if v, err := a.Eval(r); err != nil || !v.IsNull() {
				return v, err
			}
		}
		return value.Value{}, nil
	}
	return e
}

func rounding(x *sql.Call, args []Expr, text string, unknown error) (Expr, error) {
	if len(args) == 0 || len(args) > 2 || !numeric(args[0]) || len(args) == 2 && x.Name != "round" {
		return Expr{}, unknown
	}
	to := 0
	if len(args) == 2 {
		lit, ok := x.Args[1].(*sql.Literal)
		if !ok || lit.Value.Kind != value.Int || lit.Value.I < 0 || lit.Value.I > 100 {
			return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "the second argument of round must be a constant from 0 to 100")
		}
		to = int(lit.Value.I)
	}
	from := args[0].Type.Mod * b2i(args[0].Type.Kind == value.Numeric)
	a, err := cast(args[0], value.Decimal(from))
	if err != nil {
		return a, err
	}
	return strict(value.Decimal(to), text, func(v []value.Value) (value.Value, error) {
		if x.Name == "round" {
			return value.OfBig(value.Rescale(v[0].N, from, to)), nil
		}
		q, m := new(big.Int).DivMod(v[0].N, value.Pow10(from), new(big.Int))
		if x.Name != "floor" && m.Sign() != 0 {
			q.Add(q, big.NewInt(1))
		}
		return value.OfBig(q), nil
	}, a), nil
}

func (b *binder) timePart(x *sql.Call, args []Expr, text string) (Expr, error) {
	unit, ok := x.Args[0].(*sql.Literal)
	if !ok || unit.Value.Kind != value.Text {
		return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "the unit of %s must be a constant", x.Name)
	}
	at, err := settle(args[1], value.TimeType)
	if err != nil {
		return at, err
	}
	if at.Type.Kind != value.Time {
		return at, errAt(x.Pos, sql.CodeNoFunction, "%s needs a timestamptz, got %s", x.Name, at.Type)
	}
	name := strings.ToLower(unit.Value.S)
	if x.Name == "date_trunc" {
		if _, ok := truncate(name, time.Unix(0, 0).UTC()); !ok {
			return at, errAt(x.Pos, sql.CodeUnsupported, "date_trunc unit %q is not supported", name)
		}
		return strict(value.TimeType, text, func(v []value.Value) (value.Value, error) {
			t, _ := truncate(name, time.UnixMicro(v[0].I).UTC())
			return value.OfTime(t.UnixMicro()), nil
		}, at), nil
	}
	if _, ok := part(name, time.Unix(0, 0).UTC()); !ok {
		return at, errAt(x.Pos, sql.CodeUnsupported, "extract field %q is not supported", name)
	}
	return strict(value.Decimal(0), text, func(v []value.Value) (value.Value, error) {
		n, _ := part(name, time.UnixMicro(v[0].I).UTC())
		return value.OfBig(big.NewInt(int64(n))), nil
	}, at), nil
}

func truncate(unit string, t time.Time) (time.Time, bool) {
	y, m, d := t.Date()
	day := func(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }
	switch unit {
	case "second":
		return time.Date(y, m, d, t.Hour(), t.Minute(), t.Second(), 0, time.UTC), true
	case "minute":
		return time.Date(y, m, d, t.Hour(), t.Minute(), 0, 0, time.UTC), true
	case "hour":
		return time.Date(y, m, d, t.Hour(), 0, 0, 0, time.UTC), true
	case "day":
		return day(y, m, d), true
	case "week":
		return day(y, m, d-(int(t.Weekday())+6)%7), true
	case "month":
		return day(y, m, 1), true
	case "quarter":
		return day(y, m-(m-1)%3, 1), true
	case "year":
		return day(y, 1, 1), true
	}
	return t, false
}

func part(field string, t time.Time) (int, bool) {
	switch field {
	case "minute":
		return t.Minute(), true
	case "hour":
		return t.Hour(), true
	case "day":
		return t.Day(), true
	case "dow":
		return int(t.Weekday()), true
	case "isodow":
		return (int(t.Weekday())+6)%7 + 1, true
	case "doy":
		return t.YearDay(), true
	case "month":
		return int(t.Month()), true
	case "quarter":
		return (int(t.Month()) + 2) / 3, true
	case "year":
		return t.Year(), true
	}
	return 0, false
}

// Constant evaluates an expression without columns and casts it to t.
func Constant(x sql.Expr, t value.Type) (value.Value, error) {
	e, err := (&binder{}).bind(x)
	if err == nil {
		e, err = cast(e, t)
	}
	if err != nil {
		return value.Value{}, err
	}
	return e.Eval(nil)
}
