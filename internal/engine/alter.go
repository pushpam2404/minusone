package engine

import (
	"slices"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// alter runs ALTER TABLE. As in Postgres, a view keeps the columns it was created
// with, and a column that a view uses cannot be dropped.
func (w *Writer) alter(s *sql.AlterTable) (*Result, error) {
	done := &Result{Tag: "ALTER TABLE"}
	if s.IfExists && w.cat.lookup(s.Table) == nil {
		return done, nil
	}
	r, err := w.cat.target(s.Table)
	if err != nil {
		return nil, err
	}
	if err := w.settle(); err != nil {
		return nil, err
	}
	reshaped := false
	for _, a := range s.Actions {
		before := r
		switch {
		case a.Add != nil:
			r, err = w.addColumn(r, a)
			reshaped = reshaped || r != before
		case a.Drop != "":
			r, err = w.dropColumn(r, a)
			reshaped = reshaped || r != before
		case a.To != "":
			r, err = w.rename(r, a)
		default:
			r, err = w.setDefault(r, a)
		}
		if err != nil {
			return nil, err
		}
	}
	if !reshaped {
		return done, nil
	}
	return done, w.propagate(map[uint32]flow.Delta{}, r.ID)
}

// redefine replaces r by next, which has the same id and rows.
func (w *Writer) redefine(r, next *flow.Relation) error {
	w.cat = w.cat.without(r)
	return w.register(next)
}

// rename changes the name of a column, or of the table. Checks are written anew.
// Views keep their text and find the old name in Was.
func (w *Writer) rename(r *flow.Relation, a sql.AlterAction) (*flow.Relation, error) {
	id, err := nextID(w.tx)
	if err != nil {
		return nil, err
	}
	next := *r
	if a.Column == "" {
		if w.cat.lookup(a.To) != nil {
			return nil, sql.Errorf(sql.CodeDuplicate, "relation %q already exists", a.To)
		}
		next.Name, next.Was = a.To, append(slices.Clone(r.Was), flow.Former{Name: r.Name, Until: id})
	} else {
		at, err := column(r, a.Column)
		if err != nil {
			return nil, err
		}
		if _, err := column(r, a.To); err == nil {
			return nil, sql.Errorf("42701", "column %q of relation %q already exists", a.To, r.Name)
		}
		next.Columns = slices.Clone(r.Columns)
		c := &next.Columns[at]
		c.Name, c.Was = a.To, append(slices.Clone(c.Was), flow.Former{Name: a.Column, Until: id})
	}
	next.Checks = nil
	for _, text := range r.Checks {
		text, err := sql.Rename(text, next.Name, func(name string) string {
			if name == a.Column {
				return a.To
			}
			return name
		})
		if err != nil {
			return nil, err
		}
		next.Checks = append(next.Checks, text)
	}
	if err := w.redefine(r, &next); err != nil {
		return nil, err
	}
	return &next, prepareChecks(&next)
}

func (w *Writer) setDefault(r *flow.Relation, a sql.AlterAction) (*flow.Relation, error) {
	at, err := column(r, a.Column)
	if err != nil {
		return nil, err
	}
	next := *r
	next.Columns = slices.Clone(r.Columns)
	next.Columns[at].Default = a.Default
	if _, err := defaultValue(next.Columns[at]); err != nil {
		return nil, err
	}
	return &next, w.redefine(r, &next)
}

// rebuild computes a view again and returns what changed. That is mostly nothing,
// but a column that is gone can have decided the order of equal rows in a window.
func (w *Writer) rebuild(v *flow.Relation) (flow.Delta, error) {
	contents := func() (flow.Delta, error) {
		return (&flow.Source{Rel: v.ID, Counted: true}).Step(&flow.Ctx{Tx: w.tx, Init: true})
	}
	old, err := contents()
	if err != nil {
		return old, err
	}
	next := *v
	if err := next.Replan(w.cat.all()); err != nil {
		return old, err
	}
	if err := w.wipe(v); err != nil {
		return old, err
	}
	w.cat = w.cat.without(v)
	if err := w.fill(&next); err != nil {
		return old, err
	}
	d, err := contents()
	for _, c := range old.Rows {
		d.Rows = append(d.Rows, flow.Change{Row: c.Row, N: -c.N})
	}
	for _, e := range old.Errs {
		d.Errs = append(d.Errs, flow.ErrChange{Err: e.Err, N: -e.N})
	}
	d.Rows = flow.Net(d.Rows)
	return d, err
}

func (w *Writer) addColumn(r *flow.Relation, a sql.AlterAction) (*flow.Relation, error) {
	c := a.Add.Columns[0]
	if _, err := column(r, c.Name); err == nil {
		if a.IfExists {
			return r, nil
		}
		return nil, sql.Errorf("42701", "column %q of relation %q already exists", c.Name, r.Name)
	}
	next := *r
	next.Columns = append(slices.Clone(r.Columns), flow.Column{Name: c.Name, Type: c.Type, NotNull: c.NotNull || a.Add.Key != nil})
	next.Indexes, next.Checks, next.References = slices.Clone(r.Indexes), slices.Clone(r.Checks), slices.Clone(r.References)
	if a.Add.Key != nil {
		if len(r.Key) > 0 {
			return nil, sql.Errorf("42P16", "multiple primary keys for table %q", r.Name)
		}
		next.Key = []int{len(r.Columns)}
	}
	if err := w.constrain(&next, a.Add); err != nil {
		return nil, err
	}
	v, err := defaultValue(next.Columns[len(r.Columns)])
	if err != nil {
		return nil, err
	}
	if next.Columns[len(r.Columns)].Added, err = nextID(w.tx); err != nil {
		return nil, err
	}
	return &next, w.rewrite(r, &next, func(row value.Row) value.Row { return append(slices.Clone(row), v) })
}

// dropColumn also drops the constraints that involve the column, as Postgres does.
func (w *Writer) dropColumn(r *flow.Relation, a sql.AlterAction) (*flow.Relation, error) {
	at, err := column(r, a.Drop)
	if err != nil {
		if a.IfExists {
			return r, nil
		}
		return nil, err
	}
	for _, v := range w.cat.views {
		if v.Plan.Uses(r.ID, r.Columns[at].NameFor(v.ID)) {
			return nil, sql.Errorf(sql.CodeDependent, "cannot drop column %q of %q because view %q uses it", a.Drop, r.Name, v.Name)
		}
	}
	if len(r.Columns) == 1 {
		return nil, sql.Errorf(sql.CodeUnsupported, "a table without columns is not supported")
	}
	without := func(columns []int) []int {
		out := make([]int, len(columns))
		for i, c := range columns {
			if out[i] = c; c > at {
				out[i]--
			}
		}
		return out
	}
	next := *r
	next.Columns = slices.Delete(slices.Clone(r.Columns), at, at+1)
	next.Indexes, next.Checks, next.References = nil, nil, nil
	moved := map[int]int{} // indexes that stay
	for i, index := range r.Indexes {
		if !slices.Contains(index.Columns, at) {
			moved[i] = len(next.Indexes)
			next.Indexes = append(next.Indexes, flow.Index{Columns: without(index.Columns), Unique: index.Unique})
		}
	}
	for _, f := range r.References {
		if !slices.Contains(f.Columns, at) {
			f.Columns, f.Index = without(f.Columns), moved[f.Index]
			next.References = append(next.References, f)
		}
	}
	for _, text := range r.Checks {
		x, err := sql.ParseExpr(text)
		if err != nil {
			return nil, err
		}
		// It was valid before, so what fails now is the missing column.
		if _, err := flow.Condition(x, scopeOf(&next)); err == nil {
			next.Checks = append(next.Checks, text)
		}
	}
	if err := prepareChecks(&next); err != nil {
		return nil, err
	}
	next.Key = without(r.Key)
	if slices.Contains(r.Key, at) {
		next.Key = []int{}
		if w.cat.without(r).with(&next).referenced(r) {
			return nil, sql.Errorf(sql.CodeDependent, "cannot drop column %q of %q because a foreign key refers to it", a.Drop, r.Name)
		}
	}
	return &next, w.rewrite(r, &next, func(row value.Row) value.Row { return slices.Delete(slices.Clone(row), at, at+1) })
}

// rewrite replaces r by next, which keeps its id, and stores every row again.
//
// shortcut: the whole table is one transaction and must fit in RAM, keep a
// version with each row and convert when reading once it does not.
func (w *Writer) rewrite(r, next *flow.Relation, convert func(value.Row) value.Row) error {
	d, err := (&flow.Source{Rel: r.ID, Counted: r.Counted()}).Step(&flow.Ctx{Tx: w.tx, Init: true})
	if err != nil {
		return err
	}
	if err := w.wipe(r); err != nil {
		return err
	}
	w.cat = w.cat.without(r)
	if err := w.register(next); err != nil {
		return err
	}
	w.added = nil // an earlier action of this statement noted the old shape
	for _, c := range d.Rows {
		row := convert(c.Row)
		for range c.N {
			if err := w.Insert(next, row); err != nil {
				return err
			}
		}
	}
	delete(w.base, r.ID) // the views are rebuilt, and subscribers of the table are let go
	return nil
}
