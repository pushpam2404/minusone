package engine

import (
	"fmt"
	"sort"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// Result is what a statement returns.
type Result struct {
	Columns []flow.Column // nil for statements that return no rows
	Rows    []value.Row
	Tag     string
}

func textResult(tag string, names []string, rows ...[]string) *Result {
	r := &Result{Tag: tag}
	for _, n := range names {
		r.Columns = append(r.Columns, flow.Column{Name: n, Type: value.TextType})
	}
	for _, row := range rows {
		out := make(value.Row, len(row))
		for i, s := range row {
			out[i] = value.OfText(s)
		}
		r.Rows = append(r.Rows, out)
	}
	return r
}

// query runs a SELECT on a scratch pad. It uses the very operators that keep
// views current: a one-off query is a view that lives for a moment.
func query(scratch *kv.Tx, cat *catalog, q *sql.Query) (*Result, error) {
	plan, err := flow.PlanOnce(q, cat.lookup)
	if err != nil {
		return nil, err
	}
	d, err := plan.Root.Step(&flow.Ctx{Tx: scratch, Init: true, State: flow.StatePrefix(^uint32(0))})
	if err != nil {
		return nil, err
	}
	if len(d.Errs) > 0 {
		return nil, d.Errs[0].Err
	}
	rows, err := arrange(d.Rows, plan)
	if err != nil {
		return nil, err
	}
	return &Result{Columns: plan.Columns, Rows: rows, Tag: fmt.Sprintf("SELECT %d", len(rows))}, nil
}

func arrange(changes []flow.Change, plan *flow.Plan) ([]value.Row, error) {
	if len(plan.Order) > 0 {
		keys := make([]string, len(changes))
		for i, c := range changes {
			k, err := flow.SortBytes(plan.Order, c.Row)
			if err != nil {
				return nil, err
			}
			keys[i] = k
		}
		sort.Sort(byKey{keys, changes})
	}
	var rows []value.Row
	skip := plan.Offset
	for _, c := range changes {
		for range c.N {
			if skip > 0 {
				skip--
				continue
			}
			if plan.Limit >= 0 && int64(len(rows)) >= plan.Limit {
				return rows, nil
			}
			rows = append(rows, c.Row[:len(plan.Columns)])
		}
	}
	return rows, nil
}

type byKey struct {
	keys []string
	rows []flow.Change
}

func (s byKey) Len() int           { return len(s.keys) }
func (s byKey) Less(i, j int) bool { return s.keys[i] < s.keys[j] }
func (s byKey) Swap(i, j int) {
	s.keys[i], s.keys[j] = s.keys[j], s.keys[i]
	s.rows[i], s.rows[j] = s.rows[j], s.rows[i]
}

// Relations lists tables and views in creation order.
func (e *Engine) Relations() []*flow.Relation { return e.state.Load().cat.all() }

// Query runs one SELECT on the latest committed state.
func (e *Engine) Query(q *sql.Query) (*Result, error) {
	s := e.state.Load()
	return query(e.db.Fork(s.snap), s.cat, q)
}

// target is a table that DML may touch.
func (w *Writer) target(name string) (*flow.Relation, error) {
	r, err := w.cat.need(name)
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
	var at []int
	if names == nil {
		for i := range r.Columns {
			at = append(at, i)
		}
	}
	for _, name := range names {
		i, err := column(r, name)
		if err != nil {
			return nil, err
		}
		at = append(at, i)
	}
	return at, nil
}

func (w *Writer) insert(s *sql.Insert) (int, error) {
	r, err := w.target(s.Table)
	if err != nil {
		return 0, err
	}
	at, err := insertColumns(r, s.Columns)
	if err != nil {
		return 0, err
	}
	for _, exprs := range s.Rows {
		if len(exprs) > len(at) || s.Columns != nil && len(exprs) != len(at) {
			return 0, sql.Errorf(sql.CodeSyntax, "INSERT has %d values for %d columns", len(exprs), len(at))
		}
		row := make(value.Row, len(r.Columns))
		for i, x := range exprs {
			if row[at[i]], err = flow.Constant(x, r.Columns[at[i]].Type); err != nil {
				return 0, err
			}
		}
		if err := w.Insert(r, row); err != nil {
			return 0, err
		}
	}
	return len(s.Rows), nil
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

func (w *Writer) delete(s *sql.Delete) (int, error) {
	r, err := w.target(s.Table)
	if err != nil {
		return 0, err
	}
	rows, err := w.matching(r, s.Where, nil)
	if err != nil {
		return 0, err
	}
	for _, row := range rows {
		if err := w.Delete(r, row); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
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
		at = append(at, i)
		values = append(values, sql.SelectItem{Expr: &sql.Cast{X: a.Value, To: r.Columns[i].Type}})
	}
	return at, values, nil
}

func (w *Writer) update(s *sql.Update) (int, error) {
	r, err := w.target(s.Table)
	if err != nil {
		return 0, err
	}
	at, extra, err := assignments(r, s.Set)
	if err != nil {
		return 0, err
	}
	rows, err := w.matching(r, s.Where, extra)
	if err != nil {
		return 0, err
	}
	// Take every old row out before putting new ones in, so that
	// SET id = id + 1 does not trip over its own neighbours.
	for _, row := range rows {
		if err := w.Delete(r, row[:len(r.Columns)]); err != nil {
			return 0, err
		}
	}
	for _, row := range rows {
		next := append(value.Row{}, row[:len(r.Columns)]...)
		for i, col := range at {
			next[col] = row[len(r.Columns)+i]
		}
		if err := w.Insert(r, next); err != nil {
			return 0, err
		}
	}
	return len(rows), nil
}

// Contents returns everything stored in a table or view, including the errors a
// view carries.
func (e *Engine) Contents(r *flow.Relation) (flow.Delta, error) {
	src := &flow.Source{Rel: r.ID, Counted: r.Counted()}
	return src.Step(&flow.Ctx{Tx: e.db.Fork(e.state.Load().snap), Init: true})
}
