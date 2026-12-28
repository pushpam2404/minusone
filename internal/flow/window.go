package flow

import (
	"encoding/binary"
	"math/big"
	"slices"
	"strconv"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// WindowFn is one function computed over a window.
type WindowFn struct {
	Fn    string
	Args  []Expr
	Frame *sql.Frame
	Agg   Agg // for sum, count and the like
	Out   value.Type
}

// Window adds the results of window functions to each row. State: partition,
// sort key -> (copies, row). A change recomputes the partitions it touches.
//
// shortcut: one new row costs as much as its whole partition; keep running
// totals per block of rows if partitions grow past a few hundred thousand.
type Window struct {
	In   Node
	By   []Expr
	Keys []SortKey
	Fns  []WindowFn
	Op   uint16
	spec string
}

// WindowRow is a row of a partition. Rows with equal Peer are ties.
type WindowRow struct {
	Row  value.Row
	Peer string
}

func (o *Window) partition(ctx *Ctx, prefix string) ([]WindowRow, error) {
	var rows []WindowRow
	for e, err := range ctx.Tx.Scan(prefix) {
		if err != nil {
			return nil, err
		}
		n, w := binary.Varint(e.Val)
		row, err := value.DecodeRow(string(e.Val[w:]))
		if err != nil {
			return nil, err
		}
		peer := e.Key[len(prefix) : len(e.Key)-(len(e.Val)-w)]
		for range n {
			rows = append(rows, WindowRow{row, peer})
		}
	}
	return rows, nil
}

func (o *Window) Step(ctx *Ctx) (Delta, error) {
	in, err := o.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs}
	type entry struct {
		keyed
		sort string
	}
	parts := map[string][]entry{}
	var order []string
	for _, c := range consolidate(in.Rows) {
		by, err := evalAll(o.By, c.Row)
		var sortKey string
		if err == nil {
			sortKey, err = SortBytes(o.Keys, c.Row)
		}
		for i := 0; i < len(o.Fns) && err == nil; i++ {
			_, err = evalAll(o.Fns[i].Args, c.Row)
		}
		if err != nil {
			if err := out.fail(err, c.N); err != nil {
				return out, err
			}
			continue
		}
		k := value.Key(by)
		if parts[k] == nil {
			order = append(order, k)
		}
		parts[k] = append(parts[k], entry{c, sortKey})
	}
	for _, k := range order {
		prefix := opPrefix(ctx, o.Op, 0) + k
		before, err := o.partition(ctx, prefix)
		if err != nil {
			return out, err
		}
		for _, c := range parts[k] {
			if err := bumpRow(ctx.Tx, prefix+c.sort, c.keyed); err != nil {
				return out, err
			}
		}
		after, err := o.partition(ctx, prefix)
		if err != nil {
			return out, err
		}
		var change []Change
		for _, side := range []struct {
			rows []WindowRow
			n    int64
		}{{before, -1}, {after, 1}} {
			results, err := o.results(side.rows)
			if err != nil {
				return out, err
			}
			for i, r := range side.rows {
				change = append(change, Change{slices.Concat(r.Row, results[i]), side.n})
			}
		}
		out.Rows = append(out.Rows, Net(change)...)
	}
	return out, nil
}

func (o *Window) results(rows []WindowRow) ([]value.Row, error) {
	out := make([]value.Row, len(rows))
	for i := range out {
		out[i] = make(value.Row, len(o.Fns))
	}
	peersEnd := make([]int, len(rows))
	for i := len(rows) - 1; i >= 0; i-- {
		peersEnd[i] = i + 1
		if i+1 < len(rows) && rows[i+1].Peer == rows[i].Peer {
			peersEnd[i] = peersEnd[i+1]
		}
	}
	for f, fn := range o.Fns {
		args := make([]value.Row, len(rows))
		for i, r := range rows {
			var err error
			if args[i], err = evalAll(fn.Args, r.Row); err != nil {
				return nil, err
			}
		}
		fn.fill(args, rows, peersEnd, func(i int, v value.Value) { out[i][f] = v })
	}
	return out, nil
}

// bounds returns the frame of row i as a range of positions.
func (fn WindowFn) bounds(i, peersEnd, n int) (int, int) {
	if fn.Frame == nil {
		return 0, peersEnd
	}
	lo := min(max(i+fn.Frame.From, 0), n)
	return lo, max(min(i+fn.Frame.To+1, n), lo)
}

func (fn WindowFn) fill(args []value.Row, rows []WindowRow, peersEnd []int, set func(int, value.Value)) {
	n := len(rows)
	start, group := 0, 0 // the current peers begin at start and are the group-th
	total, from, to := acc{sum: zero}, 0, 0
	for i := range rows {
		if i == 0 || rows[i].Peer != rows[i-1].Peer {
			start = i
			group++
		}
		switch fn.Fn {
		case "row_number":
			set(i, value.OfInt(int64(i+1)))
		case "rank":
			set(i, value.OfInt(int64(start+1)))
		case "dense_rank":
			set(i, value.OfInt(int64(group)))
		case "lag", "lead":
			set(i, shiftedArg(args, i, fn.Fn == "lead"))
		case "first_value", "last_value":
			lo, hi := fn.bounds(i, peersEnd[i], n)
			if lo == hi {
				continue
			}
			if fn.Fn == "last_value" {
				lo = hi - 1
			}
			set(i, args[lo][0])
		default:
			lo, hi := fn.bounds(i, peersEnd[i], n)
			if lo != from {
				total, from, to = acc{sum: zero}, lo, lo
			}
			for ; to < hi; to++ {
				total = fn.Agg.with(total, args[to])
			}
			set(i, fn.Agg.result(total))
		}
	}
}

// shiftedArg is lag and lead: value, offset, what to return past the end.
func shiftedArg(args []value.Row, i int, forward bool) value.Value {
	a := args[i]
	if a[1].IsNull() {
		return value.Value{}
	}
	by := a[1].I
	if !forward {
		by = -by
	}
	if at := int64(i) + by; at >= 0 && at < int64(len(args)) {
		return args[at][0]
	}
	return a[2]
}

// with adds one more input to a running aggregate.
func (a Agg) with(st acc, args value.Row) acc {
	if a.Arg.Eval == nil {
		st.n++
		return st
	}
	v := args[0]
	if v.IsNull() {
		return st
	}
	st.n++
	switch a.Fn {
	case "sum", "avg":
		st.sum = new(big.Int).Add(st.sum, times(v, 1))
	case "min", "max":
		if c := value.Compare(v, st.best); st.best.IsNull() || a.Fn == "min" && c < 0 || a.Fn == "max" && c > 0 {
			st.best = v
		}
	}
	return st
}

func (o *Window) Describe() (string, []Node) {
	s := "Window"
	for i, f := range o.Fns {
		s += []string{", ", " "}[b2i(i == 0)] + call(f.Fn, f.Args...)
	}
	return s + " " + o.spec, []Node{o.In}
}

// window plans one window function. Functions over the same window share an
// operator.
func (st *stage) window(x *sql.Call) (Expr, error) {
	if x.Distinct {
		return Expr{}, errAt(x.Pos, sql.CodeUnsupported, "DISTINCT is not supported for window functions")
	}
	fn := WindowFn{Fn: x.Name, Frame: x.Over.Frame}
	args, err := st.b.bindAll(x.Args...)
	if err != nil {
		return Expr{}, err
	}
	if fn.Args, fn.Out, fn.Agg, err = windowArgs(x, args); err != nil {
		return Expr{}, err
	}
	by, err := st.b.bindAll(x.Over.Partition...)
	if err != nil {
		return Expr{}, err
	}
	for i := range by {
		if by[i], err = settle(by[i], value.TextType); err != nil {
			return Expr{}, err
		}
	}
	by = append(slices.Clone(st.partition), by...)
	spec := "over (partition by " + texts(by)
	var keys []SortKey
	for i, o := range x.Over.OrderBy {
		e, err := st.b.bind(o.Expr)
		if err != nil {
			return Expr{}, err
		}
		if e, err = settle(e, value.TextType); err != nil {
			return Expr{}, err
		}
		keys = append(keys, SortKey{e, o.Desc, o.NullsFirst})
		spec += []string{", ", " order by "}[b2i(i == 0)] + e.Text +
			map[bool]string{true: " desc"}[o.Desc] + map[bool]string{true: " nulls first"}[o.NullsFirst]
	}
	spec += ")"
	text := call(x.Name, fn.Args...) + spec
	if fn.Frame != nil {
		text += " rows " + strconv.Itoa(fn.Frame.From) + ".." + strconv.Itoa(fn.Frame.To)
	}
	if e, ok := st.seen[text]; ok {
		return e, nil
	}
	w, ok := st.node.(*Window)
	if !ok || w.spec != spec {
		w = &Window{In: st.node, By: by, Keys: keys, Op: st.p.op(), spec: spec}
		st.node = w
	}
	w.Fns = append(w.Fns, fn)
	e := st.column(st.added, fn.Out, text)
	st.added++
	if st.seen == nil {
		st.seen = map[string]Expr{}
	}
	st.seen[text] = e
	return e, nil
}

func windowArgs(x *sql.Call, args []Expr) ([]Expr, value.Type, Agg, error) {
	wrong := errAt(x.Pos, sql.CodeNoFunction, "window function %s does not exist with these arguments", x.Name)
	switch x.Name {
	case "row_number", "rank", "dense_rank":
		if len(args) > 0 || x.Star {
			return nil, value.Type{}, Agg{}, wrong
		}
		return nil, value.Int8, Agg{}, nil
	case "first_value", "last_value":
		if len(args) != 1 {
			return nil, value.Type{}, Agg{}, wrong
		}
		e, err := settle(args[0], value.TextType)
		return []Expr{e}, e.Type, Agg{}, err
	case "lag", "lead":
		if len(args) < 1 || len(args) > 3 {
			return nil, value.Type{}, Agg{}, wrong
		}
		if len(args) == 1 {
			args = append(args, constant(value.OfInt(1), value.Int4))
		}
		if len(args) == 2 {
			args = append(args, Expr{lit: &sql.Literal{}})
		}
		offset, err := settle(args[1], value.Int4)
		if err != nil {
			return nil, value.Type{}, Agg{}, err
		}
		if offset.Type != value.Int4 {
			return nil, value.Type{}, Agg{}, wrong
		}
		pair, t, err := unify(x.Name, []Expr{args[0], args[2]})
		if err != nil {
			return nil, t, Agg{}, err
		}
		return []Expr{pair[0], offset, pair[1]}, t, Agg{}, nil
	}
	if !isAggregate(x.Name) {
		return nil, value.Type{}, Agg{}, wrong
	}
	a, err := newAgg(x, args)
	if a.Arg.Eval != nil {
		args = []Expr{a.Arg}
	}
	return args, a.Out, a, err
}
