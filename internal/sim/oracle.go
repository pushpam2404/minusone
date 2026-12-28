package sim

import (
	"fmt"
	"math/big"
	"slices"
	"sort"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// The oracle computes a query the slow and obvious way: plain slices, nested
// loops, nothing remembered. It shares expressions with the engine but none of
// the incremental logic, which is what is on trial here. Expressions and
// planning are checked against a real Postgres instead.

type bag struct {
	rows []value.Row
	errs map[string]int64
}

func (b *bag) fail(err error, n int64) error {
	e, ok := err.(*sql.Error)
	if !ok {
		return err
	}
	if b.errs == nil {
		b.errs = map[string]int64{}
	}
	b.errs[e.Code+e.Msg] += n
	return nil
}

func (b *bag) take(o bag) {
	for k, n := range o.errs {
		if b.errs == nil {
			b.errs = map[string]int64{}
		}
		b.errs[k] += n
	}
}

type oracle struct {
	relations map[uint32]bag
	shared    map[*flow.Shared]bag
}

func newOracle() oracle { return oracle{map[uint32]bag{}, map[*flow.Shared]bag{}} }

func (o oracle) eval(n flow.Node) (bag, error) {
	if s, ok := n.(*flow.Shared); ok {
		if b, ok := o.shared[s]; ok {
			return bag{rows: b.rows}, nil // errors count once
		}
		b, err := o.eval(s.In)
		o.shared[s] = b
		return b, err
	}
	var kids []bag
	_, nodes := n.Describe()
	var out bag
	for _, k := range nodes {
		b, err := o.eval(k)
		if err != nil {
			return b, err
		}
		kids = append(kids, b)
		out.take(b)
	}
	switch n := n.(type) {
	case *flow.Source:
		return o.relations[n.Rel], nil
	case flow.Single:
		out.rows = []value.Row{{}}
	case *flow.Filter:
		for _, r := range kids[0].rows {
			v, err := n.Cond.Eval(r)
			if err != nil {
				if err := out.fail(err, 1); err != nil {
					return out, err
				}
			} else if v.True() {
				out.rows = append(out.rows, r)
			}
		}
	case *flow.Project:
		for _, r := range kids[0].rows {
			if row, err := evalRow(n.Exprs, r); err == nil {
				out.rows = append(out.rows, row)
			} else if err := out.fail(err, 1); err != nil {
				return out, err
			}
		}
	case *flow.Union:
		for _, k := range kids {
			out.rows = append(out.rows, k.rows...)
		}
	case *flow.Distinct:
		seen := map[string]bool{}
		for _, r := range kids[0].rows {
			if k := value.Key(r); !seen[k] {
				seen[k] = true
				out.rows = append(out.rows, r)
			}
		}
	case *flow.TopK:
		return out, topK(&out, n, kids[0].rows)
	case *flow.Join:
		return out, join(&out, n, kids[0].rows, kids[1].rows)
	case *flow.Aggregate:
		return out, aggregate(&out, n, kids[0].rows)
	case *flow.Window:
		return out, window(&out, n, kids[0].rows)
	default:
		return out, fmt.Errorf("the oracle does not know %T", n)
	}
	return out, nil
}

func evalRow(exprs []flow.Expr, in value.Row) (value.Row, error) {
	out := make(value.Row, len(exprs))
	for i, e := range exprs {
		v, err := e.Eval(in)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

func topK(out *bag, n *flow.TopK, in []value.Row) error {
	parts, err := partitions(out, in, n.By, n.Keys, nil)
	if err != nil {
		return err
	}
	for _, all := range parts {
		from := min(int(n.Offset), len(all))
		to := len(all)
		if n.Limit >= 0 {
			to = min(from+int(n.Limit), len(all))
		}
		for _, e := range all[from:to] {
			out.rows = append(out.rows, e.row)
		}
	}
	return nil
}

type entry struct {
	by  value.Row
	row value.Row
}

func before(keys []flow.SortKey, a, b entry) int {
	for k, key := range keys {
		x, y := a.by[k], b.by[k]
		if x.IsNull() != y.IsNull() {
			return 1 - 2*b2i(x.IsNull() == key.NullsFirst)
		}
		if c := value.Compare(x, y); c != 0 {
			return c * (1 - 2*b2i(key.Desc))
		}
	}
	return 0
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// partitions splits rows by some values and sorts each part. A row for which
// something fails, args included, is left out.
func partitions(out *bag, in []value.Row, by []flow.Expr, keys []flow.SortKey, args []flow.Expr) (map[string][]entry, error) {
	order := make([]flow.Expr, len(keys))
	for i, k := range keys {
		order[i] = k.Expr
	}
	parts := map[string][]entry{}
	for _, r := range in {
		part, err := evalRow(by, r)
		var sortBy value.Row
		if err == nil {
			sortBy, err = evalRow(order, r)
		}
		if err == nil {
			_, err = evalRow(args, r)
		}
		if err != nil {
			if err := out.fail(err, 1); err != nil {
				return nil, err
			}
			continue
		}
		parts[value.Key(part)] = append(parts[value.Key(part)], entry{sortBy, r})
	}
	for _, all := range parts {
		sort.SliceStable(all, func(i, j int) bool {
			if c := before(keys, all[i], all[j]); c != 0 {
				return c < 0
			}
			return slices.CompareFunc(all[i].row, all[j].row, value.Compare) < 0
		})
	}
	return parts, nil
}

// window works out every function for every row from scratch.
func window(out *bag, n *flow.Window, in []value.Row) error {
	var args []flow.Expr
	for _, f := range n.Fns {
		args = append(args, f.Args...)
	}
	parts, err := partitions(out, in, n.By, n.Keys, args)
	if err != nil {
		return err
	}
	for _, all := range parts {
		for i, e := range all {
			row := slices.Clone(e.row)
			for _, f := range n.Fns {
				v, err := windowValue(n, f, all, i)
				if err != nil {
					return err
				}
				row = append(row, v)
			}
			out.rows = append(out.rows, row)
		}
	}
	return nil
}

func windowValue(n *flow.Window, f flow.WindowFn, all []entry, i int) (value.Value, error) {
	arg := func(at, k int) (value.Value, error) { return f.Args[k].Eval(all[at].row) }
	smaller, distinct, lastPeer := 0, 0, i
	for j := range all {
		switch c := before(n.Keys, all[j], all[i]); {
		case c < 0:
			smaller++
			if j == 0 || before(n.Keys, all[j-1], all[j]) != 0 {
				distinct++
			}
		case c == 0:
			lastPeer = j
		}
	}
	var frame []int
	for j := range all {
		if f.Frame == nil && j <= lastPeer || f.Frame != nil && j-i >= f.Frame.From && j-i <= f.Frame.To {
			frame = append(frame, j)
		}
	}
	switch f.Fn {
	case "row_number":
		return value.OfInt(int64(i + 1)), nil
	case "rank":
		return value.OfInt(int64(smaller + 1)), nil
	case "dense_rank":
		return value.OfInt(int64(distinct + 1)), nil
	case "lag", "lead":
		by, err := arg(i, 1)
		if err != nil || by.IsNull() {
			return value.Value{}, err
		}
		at := i + int(by.I)*(1-2*b2i(f.Fn == "lag"))
		if at < 0 || at >= len(all) {
			return arg(i, 2)
		}
		return arg(at, 0)
	case "first_value", "last_value":
		if len(frame) == 0 {
			return value.Value{}, nil
		}
		if f.Fn == "first_value" {
			return arg(frame[0], 0)
		}
		return arg(frame[len(frame)-1], 0)
	}
	var vals []value.Value
	for _, j := range frame {
		v := value.OfBool(true)
		if f.Agg.Arg.Eval != nil {
			var err error
			if v, err = arg(j, 0); err != nil {
				return v, err
			}
		}
		if !v.IsNull() {
			vals = append(vals, v)
		}
	}
	return fold(f.Agg, vals), nil
}

func join(out *bag, n *flow.Join, left, right []value.Row) error {
	var rkeys []value.Row
	var rrows []value.Row
	for _, r := range right {
		k, err := evalRow(n.RKeys, r)
		if err != nil {
			if err := out.fail(err, 1); err != nil {
				return err
			}
			continue
		}
		rkeys, rrows = append(rkeys, k), append(rrows, r)
	}
	for _, l := range left {
		lk, err := evalRow(n.LKeys, l)
		if err != nil && n.Quiet {
			out.rows = append(out.rows, slices.Concat(l, make(value.Row, n.RWidth)))
			continue
		}
		if err != nil {
			if err := out.fail(err, 1); err != nil {
				return err
			}
			continue
		}
		matched := false
		for i, r := range rrows {
			equal := true
			for k := range lk {
				bothNull := lk[k].IsNull() && rkeys[i][k].IsNull()
				equal = equal && (bothNull && k < n.NullSafe || !lk[k].IsNull() && !rkeys[i][k].IsNull() && value.Compare(lk[k], rkeys[i][k]) == 0)
			}
			if !equal {
				continue
			}
			row := slices.Concat(l, r)
			if n.On.Eval != nil {
				v, err := n.On.Eval(row)
				if err != nil {
					if err := out.fail(err, 1); err != nil {
						return err
					}
					continue
				}
				if !v.True() {
					continue
				}
			}
			matched = true
			out.rows = append(out.rows, row)
		}
		if n.Left && !matched {
			out.rows = append(out.rows, slices.Concat(l, make(value.Row, n.RWidth)))
		}
	}
	return nil
}

func aggregate(out *bag, n *flow.Aggregate, in []value.Row) error {
	type member struct{ args value.Row }
	groups := map[string][]member{}
	keys := map[string]value.Row{}
	if len(n.Keys) == 0 {
		groups[""], keys[""] = nil, nil
	}
	for _, r := range in {
		key, err := evalRow(n.Keys, r)
		args := make(value.Row, len(n.Aggs))
		for i := 0; i < len(n.Aggs) && err == nil; i++ {
			args[i] = value.OfBool(true)
			if n.Aggs[i].Arg.Eval != nil {
				args[i], err = n.Aggs[i].Arg.Eval(r)
			}
		}
		if err != nil {
			if err := out.fail(err, 1); err != nil {
				return err
			}
			continue
		}
		k := value.Key(key)
		keys[k] = key
		groups[k] = append(groups[k], member{args})
	}
	for k, members := range groups {
		row := slices.Clone(keys[k])
		for i, a := range n.Aggs {
			var vals []value.Value
			for _, m := range members {
				if !m.args[i].IsNull() {
					vals = append(vals, m.args[i])
				}
			}
			row = append(row, fold(a, vals))
		}
		out.rows = append(out.rows, row)
	}
	return nil
}

func fold(a flow.Agg, vals []value.Value) value.Value {
	if a.Distinct {
		slices.SortFunc(vals, value.Compare)
		vals = slices.CompactFunc(vals, func(x, y value.Value) bool { return value.Compare(x, y) == 0 })
	}
	if a.Fn == "count" {
		return value.OfInt(int64(len(vals)))
	}
	if len(vals) == 0 {
		return value.Value{}
	}
	switch a.Fn {
	case "min":
		return slices.MinFunc(vals, value.Compare)
	case "max":
		return slices.MaxFunc(vals, value.Compare)
	}
	sum, scale := new(big.Int), 0
	for _, v := range vals {
		if v.Kind == value.Int {
			sum.Add(sum, big.NewInt(v.I))
		} else {
			sum.Add(sum, v.N)
			scale = a.Arg.Type.Mod
		}
	}
	switch {
	case a.Fn == "avg":
		return value.OfBig(value.DivRound(value.Rescale(sum, scale, a.Out.Mod), big.NewInt(int64(len(vals)))))
	case a.Out.Kind == value.Int:
		return value.OfInt(sum.Int64())
	}
	return value.OfBig(sum)
}

// counts turns rows into a comparable form.
func counts(rows []value.Row) map[string]int64 {
	out := map[string]int64{}
	for _, r := range rows {
		out[value.Key(r)]++
	}
	return out
}

// Check recomputes every view of a running engine from its tables and compares.
// It returns how many views it checked.
func Check(e *engine.Engine) (int, error) {
	o := newOracle()
	views := 0
	for _, rel := range e.Relations() {
		d, err := e.Contents(rel)
		if err != nil {
			return views, err
		}
		got := bag{}
		stored := map[string]int64{}
		for _, c := range d.Rows {
			stored[value.Key(c.Row)] += c.N
			got.rows = append(got.rows, c.Row)
		}
		if !rel.IsView() {
			o.relations[rel.ID] = got
			continue
		}
		want, err := o.eval(rel.Plan.Root)
		if err != nil {
			return views, err
		}
		if err := same(rel.Name, stored, counts(want.rows)); err != nil {
			return views, err
		}
		o.relations[rel.ID] = want
		views++
	}
	return views, nil
}
