package sim

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/value"
)

func same(what string, got, want map[string]int64) error {
	if maps.Equal(got, want) {
		return nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s is wrong", what)
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if got[k] != want[k] {
			row, _ := value.DecodeRow(k)
			fmt.Fprintf(&sb, "\n  has %d of %s, should have %d", got[k], show(row), want[k])
		}
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if _, ok := got[k]; !ok {
			row, _ := value.DecodeRow(k)
			fmt.Fprintf(&sb, "\n  is missing %d of %s", want[k], show(row))
		}
	}
	return errors.New(sb.String())
}

func show(row value.Row) string {
	parts := make([]string, len(row))
	for i, v := range row {
		switch v.Kind {
		case value.Null:
			parts[i] = "null"
		case value.Text:
			parts[i] = fmt.Sprintf("%q", v.S)
		case value.Numeric:
			parts[i] = v.N.String() + "n"
		default:
			parts[i] = fmt.Sprint(v.I)
		}
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// stored loads the base tables from the engine for the oracle, and computes
// every view from them.
func (r *run) stored() (map[string]*flow.Relation, oracle, error) {
	o := newOracle()
	byName := map[string]*flow.Relation{}
	for _, rel := range r.e.Relations() {
		byName[rel.Name] = rel
		if rel.IsView() {
			b, err := o.eval(rel.Plan.Root)
			if err != nil {
				return nil, o, err
			}
			o.relations[rel.ID] = b
			continue
		}
		b := bag{}
		for _, id := range slices.Sorted(maps.Keys(r.acked.tables[rel.Name])) {
			b.rows = append(b.rows, r.acked.tables[rel.Name][id])
		}
		o.relations[rel.ID] = b
	}
	return byName, o, nil
}

// verify is the promise under test: every table and every view equals what the
// oracle computes from scratch, and every subscriber has seen the same.
func (r *run) verify() error {
	_, o, err := r.stored()
	if err != nil {
		return err
	}
	for _, rel := range r.e.Relations() {
		d, err := r.e.Contents(rel)
		if err != nil {
			return err
		}
		want := o.relations[rel.ID]
		got := map[string]int64{}
		for _, c := range d.Rows {
			got[value.Key(c.Row)] += c.N
			r.rep.RowsRead++
		}
		what := rel.Name
		if rel.IsView() {
			if !slices.EqualFunc(rel.Columns, rel.Plan.Columns, func(a, b flow.Column) bool { return a.Name == b.Name && a.Type == b.Type }) {
				return fmt.Errorf("view %s has columns %v, but its plan makes %v", rel.Name, rel.Columns, rel.Plan.Columns)
			}
			what += " as " + rel.Text + "\n" + flow.Explain(rel.Plan.Root) + "\n"
		}
		if err := same(what, got, counts(want.rows)); err != nil {
			return err
		}
		errs := map[string]int64{}
		for _, e := range d.Errs {
			errs[e.Err.Code+e.Err.Msg] += e.N
		}
		if !maps.Equal(errs, want.errs) {
			return fmt.Errorf("%s carries errors %v, should carry %v", what, errs, want.errs)
		}
		r.rep.ViewChecks++
	}
	for _, w := range r.subs {
		for len(w.sub.Updates) > 0 {
			for _, c := range (<-w.sub.Updates).Rows {
				k := value.Key(c.Row)
				if w.sum[k] += c.N; w.sum[k] == 0 {
					delete(w.sum, k)
				}
			}
		}
		if err := same("subscription to "+w.sub.Relation.Name, w.sum, counts(o.relations[w.sub.Relation.ID].rows)); err != nil {
			return err
		}
	}
	r.log("check", "%d tables and views match a full recompute", len(o.relations))
	return nil
}
