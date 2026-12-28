package flow

import (
	"encoding/binary"
	"math/big"
	"sort"
	"strings"

	"github.com/pushpam2404/minusone/internal/value"
)

// maxAggs is how many aggregates fit in the one byte that tells their state
// apart. Part 0 holds the group itself.
const maxAggs = 255

// Agg is one aggregate call.
type Agg struct {
	Fn       string // count, sum, avg, min, max
	Arg      Expr   // Eval is nil for count(*)
	Distinct bool   // for count, sum and avg
	Out      value.Type
}

func (a Agg) text() string {
	switch {
	case a.Arg.Eval == nil:
		return a.Fn + "(*)"
	case a.Distinct:
		return a.Fn + "(distinct " + a.Arg.Text + ")"
	}
	return a.Fn + "(" + a.Arg.Text + ")"
}

// keepsValues says whether undoing a row needs all the values seen so far. A
// sum can subtract; a minimum cannot.
func (a Agg) keepsValues() bool { return a.Distinct || a.Fn == "min" || a.Fn == "max" }

// Aggregate is GROUP BY. State: group -> accumulators, plus an ordered multiset
// of values for aggregates that cannot simply subtract.
type Aggregate struct {
	In   Node
	Keys []Expr
	Aggs []Agg
	Op   uint16
}

// acc is the running state of one aggregate in one group.
type acc struct {
	n    int64       // non-NULL inputs, or distinct ones
	sum  *big.Int    // sum, avg
	best value.Value // min, max
}

type group struct {
	rows int64
	accs []acc
}

var zero = new(big.Int)

func (o *Aggregate) load(b []byte) (group, error) {
	g := group{accs: make([]acc, len(o.Aggs))}
	for i := range g.accs {
		g.accs[i].sum = zero
	}
	if len(b) == 0 {
		return g, nil
	}
	n, w := binary.Varint(b)
	g.rows = n
	rest := string(b[w:])
	for i := range g.accs {
		var vals [3]value.Value
		for j := range vals {
			v, r, err := value.Decode(rest)
			if err != nil {
				return g, err
			}
			vals[j], rest = v, r
		}
		g.accs[i] = acc{n: vals[0].I, sum: vals[1].N, best: vals[2]}
	}
	return g, nil
}

func (g group) encode() []byte {
	b := binary.AppendVarint(nil, g.rows)
	for _, a := range g.accs {
		b = value.AppendRow(b, value.Row{value.OfInt(a.n), value.OfBig(a.sum), a.best})
	}
	return b
}

func (o *Aggregate) output(key value.Row, g group) value.Row {
	row := append(make(value.Row, 0, len(key)+len(o.Aggs)), key...)
	for i, a := range o.Aggs {
		row = append(row, a.result(g.accs[i]))
	}
	return row
}

func (a Agg) result(st acc) value.Value {
	switch {
	case a.Fn == "count":
		return value.OfInt(st.n)
	case st.n == 0:
		return value.Value{}
	case a.Fn == "sum" && a.Out.Kind == value.Int:
		return value.OfInt(st.sum.Int64())
	case a.Fn == "sum":
		return value.OfBig(st.sum)
	case a.Fn == "avg":
		from := a.Arg.Type.Mod * b2i(a.Arg.Type.Kind == value.Numeric)
		return value.OfBig(value.DivRound(value.Rescale(st.sum, from, a.Out.Mod), big.NewInt(st.n)))
	}
	return st.best
}

// times returns n copies of a number added up.
func times(v value.Value, n int64) *big.Int {
	x := v.N
	if v.Kind == value.Int {
		x = big.NewInt(v.I)
	}
	return new(big.Int).Mul(x, big.NewInt(n))
}

type groupInput struct {
	key  string
	row  value.Row
	args []Change // aggregate arguments
}

func (o *Aggregate) Step(ctx *Ctx) (Delta, error) {
	in, err := o.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs}
	byKey := map[string]*groupInput{}
	for _, c := range in.Rows {
		key, err := evalAll(o.Keys, c.Row)
		var args value.Row
		if err == nil {
			args, err = o.args(c.Row)
		}
		if err != nil {
			if err := out.fail(err, c.N); err != nil {
				return out, err
			}
			continue
		}
		k := value.Key(key)
		g := byKey[k]
		if g == nil {
			g = &groupInput{key: k, row: key}
			byKey[k] = g
		}
		g.args = append(g.args, Change{args, c.N})
	}
	global := len(o.Keys) == 0
	if global && ctx.Init && len(byKey) == 0 {
		byKey[""] = &groupInput{}
	}
	groups := make([]*groupInput, 0, len(byKey))
	for _, g := range byKey {
		groups = append(groups, g)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].key < groups[j].key })

	for _, in := range groups {
		stateKey := opPrefix(ctx, o.Op, 0) + in.key
		b, _, err := ctx.Tx.Get(stateKey)
		if err != nil {
			return out, err
		}
		g, err := o.load(b)
		if err != nil {
			return out, err
		}
		var before value.Row
		if g.rows > 0 || global && !ctx.Init {
			before = o.output(in.row, g)
		}
		for _, c := range in.args {
			g.rows += c.N
		}
		for i := range o.Aggs {
			if err := o.update(ctx, i, &g.accs[i], in); err != nil {
				return out, err
			}
		}
		if g.rows == 0 {
			ctx.Tx.Delete(stateKey)
		} else {
			ctx.Tx.Put(stateKey, g.encode())
		}
		var after value.Row
		if g.rows > 0 || global {
			after = o.output(in.row, g)
		}
		if before != nil && after != nil && value.Key(before) == value.Key(after) {
			continue
		}
		if before != nil {
			out.add(before, -1)
		}
		if after != nil {
			out.add(after, 1)
		}
	}
	return out, nil
}

func (o *Aggregate) args(row value.Row) (value.Row, error) {
	args := make(value.Row, len(o.Aggs))
	for i, a := range o.Aggs {
		if a.Arg.Eval == nil {
			args[i] = value.OfBool(true)
			continue
		}
		v, err := a.Arg.Eval(row)
		if err != nil {
			return nil, err
		}
		args[i] = v
	}
	return args, nil
}

func (o *Aggregate) update(ctx *Ctx, i int, st *acc, in *groupInput) error {
	a := o.Aggs[i]
	if a.keepsValues() {
		return o.updateValues(ctx, i, st, in)
	}
	sum := new(big.Int).Set(st.sum)
	for _, c := range in.args {
		v := c.Row[i]
		if v.IsNull() {
			continue
		}
		st.n += c.N
		if a.Fn == "count" {
			continue
		}
		sum.Add(sum, times(v, c.N))
	}
	st.sum = sum
	return nil
}

func (o *Aggregate) updateValues(ctx *Ctx, i int, st *acc, in *groupInput) error {
	a := o.Aggs[i]
	desc := a.Fn == "max"
	prefix := opPrefix(ctx, o.Op, byte(1+i)) + in.key
	single := make([]Change, 0, len(in.args))
	for _, c := range in.args {
		if !c.Row[i].IsNull() {
			single = append(single, Change{c.Row[i : i+1], c.N})
		}
	}
	lostBest := false
	for _, c := range consolidate(single) {
		v := c.Row[0]
		key := c.key
		if desc {
			key = string(value.AppendDesc(nil, v))
		}
		before, after, err := bump(ctx.Tx, prefix+key, c.N)
		if err != nil {
			return err
		}
		if a.Distinct {
			came := int64(b2i(before == 0) - b2i(after == 0))
			st.n += came
			if a.Fn != "count" {
				st.sum = new(big.Int).Add(st.sum, times(v, came))
			}
			continue
		}
		st.n += c.N
		switch {
		case after == 0:
			lostBest = lostBest || value.Compare(v, st.best) == 0
		case st.best.IsNull(), !desc && value.Compare(v, st.best) < 0, desc && value.Compare(v, st.best) > 0:
			st.best = v
		}
	}
	if a.Distinct || !lostBest {
		return nil
	}
	// The best value left. The next best is the first key of the multiset.
	st.best = value.Value{}
	for e, err := range ctx.Tx.Scan(prefix) {
		if err != nil {
			return err
		}
		text := e.Key[len(prefix):]
		if desc {
			st.best, err = value.DecodeDesc(text)
		} else {
			st.best, _, err = value.Decode(text)
		}
		return err
	}
	return nil
}

func (o *Aggregate) Describe() (string, []Node) {
	aggs := make([]string, len(o.Aggs))
	for i, a := range o.Aggs {
		aggs[i] = a.text()
	}
	s := "Aggregate " + strings.Join(aggs, ", ")
	if len(o.Keys) > 0 {
		s += " by " + texts(o.Keys)
	}
	return s, []Node{o.In}
}
