package flow

import (
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// Scope is a named set of columns.
type Scope struct {
	Name    string
	Columns []Column
}

// Compile binds expressions over one row that holds the columns of the scopes
// side by side. RETURNING, CHECK and ON CONFLICT work on rows and not on queries.
func Compile(items []sql.SelectItem, scopes ...Scope) ([]Column, []Expr, error) {
	f := &from{}
	for i, s := range scopes {
		in := &input{alias: s.Name}
		for _, c := range s.Columns {
			// Only the first is reachable without its name.
			in.cols = append(in.cols, scopeColumn{table: s.Name, name: c.Name, typ: c.Type, merged: i > 0})
		}
		if err := f.add(in, sql.FromItem{}); err != nil {
			return nil, nil, err
		}
	}
	items, err := expand(items, f)
	if err != nil {
		return nil, nil, err
	}
	b := &binder{cols: f.scope}
	var cols []Column
	var exprs []Expr
	for _, it := range items {
		e, err := b.bind(it.Expr)
		if err == nil {
			e, err = settle(e, value.TextType)
		}
		if err != nil {
			return nil, nil, err
		}
		cols, exprs = append(cols, Column{Name: outputName(it), Type: e.Type}), append(exprs, e)
	}
	return cols, exprs, nil
}

// Condition binds a condition over one row, like Compile.
func Condition(x sql.Expr, scopes ...Scope) (Expr, error) {
	_, exprs, err := Compile([]sql.SelectItem{{Expr: x}}, scopes...)
	if err != nil {
		return Expr{}, err
	}
	if exprs[0].Type.Kind != value.Bool {
		return Expr{}, sql.Errorf(sql.CodeTypeMismatch, "the condition must be boolean, not %s", exprs[0].Type)
	}
	return exprs[0], nil
}

// EvalAll computes every expression on one row.
func EvalAll(exprs []Expr, in value.Row) (value.Row, error) { return evalAll(exprs, in) }

// Convert returns a function that turns rows of the given types into others, as
// an assignment to a column does.
func Convert(from, to []value.Type) (func(value.Row) (value.Row, error), error) {
	exprs := make([]Expr, len(from))
	for i := range from {
		e, err := cast(columnExpr(i, scopeColumn{typ: from[i]}), to[i])
		if err != nil {
			return nil, err
		}
		exprs[i] = e
	}
	return func(r value.Row) (value.Row, error) { return evalAll(exprs, r) }, nil
}
