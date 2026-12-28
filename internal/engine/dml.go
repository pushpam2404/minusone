package engine

import (
	"errors"
	"fmt"
	"slices"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// target is a table that DML may touch.
func (c *catalog) target(name string) (*flow.Relation, error) {
	r, err := c.need(name)
	if err != nil {
		return nil, err
	}
	if r.IsView() {
		return nil, sql.Errorf(sql.CodeWrongObject, "cannot change materialized view %q, change the tables it reads", name)
	}
	if r.Origin != "" {
		return nil, sql.Errorf(sql.CodeReadOnly, "table %q follows %s and cannot be changed here", name, r.Origin)
	}
	return r, nil
}

func column(r *flow.Relation, name string) (int, error) {
	for i, c := range r.Columns {
		if c.Name == name {
			return i, nil
		}
	}
	return 0, sql.Errorf(sql.CodeNoColumn, "column %q of relation %q does not exist", name, r.Name)
}

func insertColumns(r *flow.Relation, names []string) ([]int, error) {
	if names != nil {
		return columnsNamed(r, names)
	}
	at := make([]int, len(r.Columns))
	for i := range at {
		at[i] = i
	}
	return at, nil
}

// written collects what a statement returns: a tag with the number of rows, and
// the rows themselves if it has RETURNING.
type written struct {
	res   *Result
	verb  string
	n     int
	exprs []flow.Expr
}

func writes(verb string, r *flow.Relation, returning []sql.SelectItem) (*written, error) {
	out := &written{res: &Result{}, verb: verb}
	if returning == nil {
		return out, nil
	}
	var err error
	out.res.Columns, out.exprs, err = flow.Compile(returning, scopeOf(r))
	return out, err
}

func (o *written) add(row value.Row) error {
	o.n++
	if o.exprs == nil {
		return nil
	}
	got, err := flow.EvalAll(o.exprs, row)
	o.res.Rows = append(o.res.Rows, got)
	return err
}

func (o *written) done() *Result {
	o.res.Tag = fmt.Sprintf("%s %d", o.verb, o.n)
	return o.res
}

func (w *Writer) insert(s *sql.Insert) (*Result, error) {
	r, err := w.cat.target(s.Table)
	if err != nil {
		return nil, err
	}
	at, err := insertColumns(r, s.Columns)
	if err != nil {
		return nil, err
	}
	out, err := writes("INSERT 0", r, s.Returning)
	if err != nil {
		return nil, err
	}
	rows, width, err := w.newRows(r, s, at)
	if err != nil {
		return nil, err
	}
	resolve, err := w.resolver(r, s.Conflict)
	if err != nil {
		return nil, err
	}
	// Columns the statement does not name get their default.
	missing := make([]value.Value, len(r.Columns))
	for i, c := range r.Columns {
		if !slices.Contains(at[:width], i) {
			if missing[i], err = defaultValue(c); err != nil {
				return nil, err
			}
		}
	}
	for _, values := range rows {
		row := slices.Clone(missing)
		for i, v := range values {
			row[at[i]] = v
		}
		if row, err = resolve(row); err != nil {
			return nil, err
		}
		if row == nil {
			continue
		}
		if err := out.add(row); err != nil {
			return nil, err
		}
	}
	return out.done(), nil
}

// newRows computes the values of an INSERT, for the first width columns of at.
func (w *Writer) newRows(r *flow.Relation, s *sql.Insert, at []int) (rows []value.Row, width int, err error) {
	wrong := func(n int) error {
		return sql.Errorf(sql.CodeSyntax, "INSERT has %d values for %d columns", n, len(at))
	}
	if s.Query != nil {
		res, err := query(w.tx.Fork(), w.cat, s.Query)
		if err != nil {
			return nil, 0, err
		}
		width = len(res.Columns)
		if width > len(at) || s.Columns != nil && width != len(at) {
			return nil, 0, wrong(width)
		}
		from, to := make([]value.Type, width), make([]value.Type, width)
		for i, c := range res.Columns {
			from[i], to[i] = c.Type, r.Columns[at[i]].Type
		}
		convert, err := flow.Convert(from, to)
		if err != nil {
			return nil, 0, err
		}
		for i := range res.Rows {
			if res.Rows[i], err = convert(res.Rows[i]); err != nil {
				return nil, 0, err
			}
		}
		return res.Rows, width, nil
	}
	width = len(s.Rows[0])
	for _, exprs := range s.Rows {
		if len(exprs) != width {
			return nil, 0, sql.Errorf(sql.CodeSyntax, "VALUES lists must all be the same length")
		}
		if width > len(at) || s.Columns != nil && width != len(at) && width > 0 {
			return nil, 0, wrong(width)
		}
		row := make(value.Row, width)
		for i, x := range exprs {
			c := r.Columns[at[i]]
			if _, ok := x.(*sql.Default); ok {
				row[i], err = defaultValue(c)
			} else {
				row[i], err = flow.Constant(x, c.Type)
			}
			if err != nil {
				return nil, 0, err
			}
		}
		rows = append(rows, row)
	}
	return rows, width, nil
}

// resolver returns the function that puts a new row in. It returns the row that
// is stored in the end, or nil if ON CONFLICT leaves things as they are.
func (w *Writer) resolver(r *flow.Relation, c *sql.Conflict) (func(value.Row) (value.Row, error), error) {
	if c == nil {
		return func(row value.Row) (value.Row, error) { return row, w.Insert(r, row) }, nil
	}
	target := -1 // an index, or -1 for the primary key
	if c.Columns != nil {
		at, err := columnsNamed(r, c.Columns)
		if err != nil {
			return nil, err
		}
		same := func(o []int) bool {
			return len(o) == len(at) && !slices.ContainsFunc(o, func(i int) bool { return !slices.Contains(at, i) })
		}
		if !same(r.Key) {
			target = slices.IndexFunc(r.Indexes, func(x flow.Index) bool { return x.Unique && same(x.Columns) })
			if target < 0 {
				return nil, sql.Errorf("42P10", "there is no unique or primary key constraint matching the ON CONFLICT columns")
			}
		}
	}
	if c.Set == nil {
		return func(row value.Row) (value.Row, error) {
			if err := check(r, row); err != nil {
				return nil, err
			}
			for i := -1; i < len(r.Indexes); i++ {
				if c.Columns != nil && i != target {
					continue
				}
				if old, err := w.conflicting(r, row, i); err != nil || old != nil {
					return nil, err
				}
			}
			return row, w.Insert(r, row)
		}, nil
	}
	scopes := []flow.Scope{scopeOf(r), {Name: "excluded", Columns: r.Columns}}
	at, items, err := assignments(r, c.Set)
	if err != nil {
		return nil, err
	}
	_, exprs, err := flow.Compile(items, scopes...)
	if err != nil {
		return nil, err
	}
	where := flow.Expr{}
	if c.Where != nil {
		if where, err = flow.Condition(c.Where, scopes...); err != nil {
			return nil, err
		}
	}
	mine := map[string]bool{} // rows this statement has put in already
	return func(row value.Row) (value.Row, error) {
		if err := check(r, row); err != nil {
			return nil, err
		}
		old, err := w.conflicting(r, row, target)
		if err != nil {
			return nil, err
		}
		if old != nil {
			if mine[rowKey(r, old)] {
				return nil, sql.Errorf("21000", "ON CONFLICT DO UPDATE command cannot affect row a second time")
			}
			both := slices.Concat(old, row)
			if where.Eval != nil {
				if v, err := where.Eval(both); err != nil || !v.True() {
					return nil, err
				}
			}
			values, err := flow.EvalAll(exprs, both)
			if err != nil {
				return nil, err
			}
			if err := w.Delete(r, old); err != nil {
				return nil, err
			}
			row = slices.Clone(old)
			for i, col := range at {
				row[col] = values[i]
			}
		}
		mine[rowKey(r, row)] = true
		return row, w.Insert(r, row)
	}, nil
}

// conflicting returns the stored row that has the primary key of row, or its
// values in a unique index.
func (w *Writer) conflicting(r *flow.Relation, row value.Row, index int) (value.Row, error) {
	if index < 0 {
		if r.Counted() {
			return nil, nil
		}
		return w.get(r, rowKey(r, row))
	}
	columns, ok := pick(row, r.Indexes[index].Columns)
	if !ok || !r.Indexes[index].Unique {
		return nil, nil
	}
	keys, err := w.indexed(r, index, columns)
	if err != nil || len(keys) == 0 {
		return nil, err
	}
	old, _, err := w.stored(r, keys[0])
	return old, err
}

// matching finds the rows a WHERE selects, followed by extra computed columns.
func (w *Writer) matching(r *flow.Relation, where sql.Expr, extra []sql.SelectItem) ([]value.Row, error) {
	res, err := query(w.tx.Fork(), w.cat, matchingQuery(r, where, extra))
	if err != nil {
		return nil, err
	}
	return res.Rows, nil
}

func matchingQuery(r *flow.Relation, where sql.Expr, extra []sql.SelectItem) *sql.Query {
	return &sql.Query{Selects: []*sql.Select{{
		Items: append([]sql.SelectItem{{}}, extra...),
		From:  []sql.FromItem{{Table: r.Name, Alias: r.Name}},
		Where: where,
	}}}
}

func (w *Writer) delete(s *sql.Delete) (*Result, error) {
	r, err := w.cat.target(s.Table)
	if err != nil {
		return nil, err
	}
	out, err := writes("DELETE", r, s.Returning)
	if err != nil {
		return nil, err
	}
	rows, err := w.matching(r, s.Where, nil)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if err := errors.Join(w.Delete(r, row), out.add(row)); err != nil {
			return nil, err
		}
	}
	return out.done(), nil
}

// assignments returns the columns that SET changes and their new values.
func assignments(r *flow.Relation, set []sql.Assignment) ([]int, []sql.SelectItem, error) {
	var at []int
	var values []sql.SelectItem
	for _, a := range set {
		i, err := column(r, a.Column)
		if err != nil {
			return nil, nil, err
		}
		x, typ := a.Value, r.Columns[i].Type
		if _, ok := x.(*sql.Default); ok {
			v, err := defaultValue(r.Columns[i])
			if err != nil {
				return nil, nil, err
			}
			x = &sql.Literal{Value: v, Type: typ}
		}
		at = append(at, i)
		values = append(values, sql.SelectItem{Expr: &sql.Cast{X: x, To: typ}})
	}
	return at, values, nil
}

func (w *Writer) update(s *sql.Update) (*Result, error) {
	r, err := w.cat.target(s.Table)
	if err != nil {
		return nil, err
	}
	out, err := writes("UPDATE", r, s.Returning)
	if err != nil {
		return nil, err
	}
	at, extra, err := assignments(r, s.Set)
	if err != nil {
		return nil, err
	}
	rows, err := w.matching(r, s.Where, extra)
	if err != nil {
		return nil, err
	}
	// Take every old row out before putting new ones in, so that
	// SET id = id + 1 does not trip over its own neighbours.
	for _, row := range rows {
		if err := w.Delete(r, row[:len(r.Columns)]); err != nil {
			return nil, err
		}
	}
	for _, row := range rows {
		next := slices.Clone(row[:len(r.Columns)])
		for i, col := range at {
			next[col] = row[len(r.Columns)+i]
		}
		if err := w.Insert(r, next); err != nil {
			return nil, err
		}
		if err := out.add(next); err != nil {
			return nil, err
		}
	}
	return out.done(), nil
}
