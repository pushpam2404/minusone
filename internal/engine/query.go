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
	if err := cat.copied(scratch, plan.Reads...); err != nil {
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

// Contents returns everything stored in a table or view, including the errors a
// view carries.
func (e *Engine) Contents(r *flow.Relation) (flow.Delta, error) {
	src := &flow.Source{Rel: r.ID, Counted: r.Counted()}
	return src.Step(&flow.Ctx{Tx: e.db.Fork(e.state.Load().snap), Init: true})
}
