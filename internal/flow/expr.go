package flow

import (
	"errors"
	"strconv"
	"strings"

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
	// column marks a plain column, which cannot fail.
	column bool
}

type scopeColumn struct {
	table, name string
	typ         value.Type
	merged      bool  // by USING: only reachable through its table
	outer       bool  // of the enclosing query: inner names win
	used        *bool // set once an expression reads it; nil if nobody asks
}

func (c scopeColumn) use() {
	if c.used != nil {
		*c.used = true
	}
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
		refs: []int{i}, column: true,
		Eval: func(r value.Row) (value.Value, error) { return r[i], nil },
	}
}

var errNotColumn = errors.New("not a column")

func (b *binder) column(x sql.Expr) (Expr, error) {
	if p, ok := x.(*place); ok {
		c := b.cols[p.i]
		c.use()
		e := columnExpr(p.i, c)
		for i, o := range b.cols {
			if i != p.i && o.name == c.name && o.table == c.table {
				e.Text += "#" + strconv.Itoa(p.i)
				break
			}
		}
		return e, nil
	}
	c, ok := x.(*sql.Column)
	if !ok {
		return Expr{}, errNotColumn
	}
	for _, outer := range []bool{false, true} {
		found := -1
		for i, col := range b.cols {
			if col.outer != outer || col.name != c.Name || c.Table == "" && col.merged || c.Table != "" && col.table != c.Table {
				continue
			}
			if found >= 0 {
				return Expr{}, errAt(c.Pos, sql.CodeAmbiguous, "column reference %q is ambiguous", c.Name)
			}
			found = i
		}
		if found >= 0 {
			b.cols[found].use()
			return columnExpr(found, b.cols[found]), nil
		}
	}
	name := c.Name
	if c.Table != "" {
		name = c.Table + "." + name
	}
	e := sql.Errorf(sql.CodeNoColumn, "column %q does not exist", name)
	e.Pos, e.Missing = c.Pos, c
	return Expr{}, e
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
		if t == value.Int8 || t.Kind == value.Numeric && t.Mod == 0 {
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
	if done, ok := x.(*planned); ok {
		if b.inner != nil {
			for i, g := range b.groups {
				if g.Text == done.e.Text {
					return columnExpr(i, b.cols[i]), nil
				}
			}
		}
		return done.e, nil
	}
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
		e, err := b.inner.column(x)
		if err == nil {
			return e, sql.Errorf(sql.CodeGrouping, "column %q must appear in the GROUP BY clause or be used in an aggregate function", e.Text)
		}
		if err != errNotColumn {
			return e, err
		}
	}
	switch x := x.(type) {
	case *sql.Column, *place:
		return b.column(x)
	case *sql.Exists, *sql.Scalar:
		return Expr{}, sql.Errorf(sql.CodeUnsupported, "a subquery is not supported here")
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
		if x.Sub != nil {
			return Expr{}, sql.Errorf(sql.CodeUnsupported, "a subquery is not supported here")
		}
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
		if x.Over != nil {
			return Expr{}, errAt(x.Pos, "42P20", "window functions are not allowed here")
		}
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
	e.lit.Want = t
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
	if t.Kind == value.Numeric {
		t.Prec = 0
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
