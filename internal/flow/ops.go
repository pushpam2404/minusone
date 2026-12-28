package flow

import (
	"encoding/binary"
	"fmt"
	"iter"
	"math/big"
	"sort"
	"strings"

	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/value"
)

// Reader is a snapshot or a transaction.
type Reader interface {
	Get(key string) ([]byte, bool, error)
	Scan(prefix string) iter.Seq2[kv.Entry, error]
}

// Source passes on the change of a table or view.
type Source struct {
	Rel  uint32
	Name string
	View bool
	// Prefix narrows a one-off scan to keys that start with these bytes.
	Prefix string
}

func (s *Source) Step(ctx *Ctx) (Delta, error) {
	if !ctx.Init {
		return ctx.In[s.Rel], nil
	}
	return s.stored(ctx.Tx)
}

// stored reads the whole relation as one big insert.
func (s *Source) stored(r Reader) (Delta, error) {
	var d Delta
	base := TablePrefix(s.Rel)
	if s.View {
		base = ViewPrefix(s.Rel)
	}
	for e, err := range r.Scan(base + s.Prefix) {
		if err != nil {
			return d, err
		}
		n, text := int64(1), ""
		if s.View {
			n, text = count(e.Val), e.Key[len(base):]
		} else {
			text = string(e.Val)
		}
		row, err := value.DecodeRow(text)
		if err != nil {
			return d, err
		}
		d.Rows = append(d.Rows, Change{row, n})
	}
	if !s.View {
		return d, nil
	}
	for e, err := range r.Scan(ErrPrefix(s.Rel)) {
		if err != nil {
			return d, err
		}
		d.Errs = append(d.Errs, ErrChange{errorFromKey(e.Key), count(e.Val)})
	}
	return d, nil
}
func (s *Source) Describe() (string, []Node) {
	if s.Prefix != "" {
		return "Seek " + s.Name, nil
	}
	return "Read " + s.Name, nil
}

// Single is SELECT without FROM: one empty row, once.
type Single struct{}

func (Single) Step(ctx *Ctx) (Delta, error) {
	var d Delta
	if ctx.Init {
		d.add(value.Row{}, 1)
	}
	return d, nil
}
func (Single) Describe() (string, []Node) { return "One row", nil }

// Filter keeps rows for which Cond is true.
type Filter struct {
	In   Node
	Cond Expr
}

func (f *Filter) Step(ctx *Ctx) (Delta, error) {
	in, err := f.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs}
	for _, c := range in.Rows {
		v, err := f.Cond.Eval(c.Row)
		if err != nil {
			if err := out.fail(err, c.N); err != nil {
				return out, err
			}
		} else if v.True() {
			out.Rows = append(out.Rows, c)
		}
	}
	return out, nil
}
func (f *Filter) Describe() (string, []Node) { return "Filter " + f.Cond.Text, []Node{f.In} }

// Project computes new columns.
type Project struct {
	In    Node
	Exprs []Expr
}

func evalAll(exprs []Expr, in value.Row) (value.Row, error) {
	row := make(value.Row, len(exprs))
	for i, e := range exprs {
		v, err := e.Eval(in)
		if err != nil {
			return nil, err
		}
		row[i] = v
	}
	return row, nil
}

func (p *Project) Step(ctx *Ctx) (Delta, error) {
	in, err := p.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs, Rows: make([]Change, 0, len(in.Rows))}
	for _, c := range in.Rows {
		row, err := evalAll(p.Exprs, c.Row)
		if err != nil {
			if err := out.fail(err, c.N); err != nil {
				return out, err
			}
			continue
		}
		out.add(row, c.N)
	}
	return out, nil
}

func texts(exprs []Expr) string {
	s := make([]string, len(exprs))
	for i, e := range exprs {
		s[i] = e.Text
	}
	return strings.Join(s, ", ")
}

func (p *Project) Describe() (string, []Node) { return "Compute " + texts(p.Exprs), []Node{p.In} }

// Union is UNION ALL.
type Union struct{ In []Node }

func (u *Union) Step(ctx *Ctx) (Delta, error) {
	var out Delta
	for _, n := range u.In {
		d, err := n.Step(ctx)
		if err != nil {
			return out, err
		}
		out.Rows = append(out.Rows, d.Rows...)
		out.Errs = append(out.Errs, d.Errs...)
	}
	return out, nil
}
func (u *Union) Describe() (string, []Node) { return "Append", u.In }

// Distinct counts copies and lets one through. State: row -> copies.
type Distinct struct {
	In Node
	Op uint16
}

func (o *Distinct) Step(ctx *Ctx) (Delta, error) {
	in, err := o.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs}
	prefix := opPrefix(ctx, o.Op, 0)
	for _, c := range consolidate(in.Rows) {
		before, after, err := bump(ctx.Tx, prefix+c.key, c.N)
		if err != nil {
			return out, err
		}
		if before == 0 {
			out.add(c.Row, 1)
		} else if after == 0 {
			out.add(c.Row, -1)
		}
	}
	return out, nil
}
func (o *Distinct) Describe() (string, []Node) { return "Distinct", []Node{o.In} }

// maxAggs is how many aggregates fit in the one byte that tells their state
// apart. Part 0 holds the group itself.
const maxAggs = 255

// Agg is one aggregate call.
type Agg struct {
	Fn       string // count, sum, avg, min, max
	Arg      Expr   // Eval is nil for count(*)
	Distinct bool   // only for count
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
		st := g.accs[i]
		switch {
		case a.Fn == "count":
			row = append(row, value.OfInt(st.n))
		case st.n == 0:
			row = append(row, value.Value{})
		case a.Fn == "sum" && a.Out.Kind == value.Int:
			row = append(row, value.OfInt(st.sum.Int64()))
		case a.Fn == "sum":
			row = append(row, value.OfBig(st.sum))
		case a.Fn == "avg":
			from := 0
			if a.Arg.Type.Kind == value.Numeric {
				from = a.Arg.Type.Mod
			}
			row = append(row, value.OfBig(value.DivRound(value.Rescale(st.sum, from, a.Out.Mod), big.NewInt(st.n))))
		default:
			row = append(row, st.best)
		}
	}
	return row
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
		x := v.N
		if v.Kind == value.Int {
			x = big.NewInt(v.I)
		}
		sum.Add(sum, new(big.Int).Mul(x, big.NewInt(c.N)))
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
			if before == 0 {
				st.n++
			} else if after == 0 {
				st.n--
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

// SortKey orders rows by one expression.
type SortKey struct {
	Expr       Expr
	Desc       bool
	NullsFirst bool
}

// SortBytes encodes a row's position. Ties are broken by the row itself, so an
// order is always total.
func SortBytes(keys []SortKey, row value.Row) (string, error) {
	var b []byte
	for _, k := range keys {
		v, err := k.Expr.Eval(row)
		if err != nil {
			return "", err
		}
		switch {
		case v.IsNull() && k.NullsFirst:
			b = append(b, 0)
		case v.IsNull():
			b = append(b, 2)
		case k.Desc:
			b = value.AppendDesc(append(b, 1), v)
		default:
			b = value.Append(append(b, 1), v)
		}
	}
	return string(value.AppendRow(b, row)), nil
}

// TopK is ORDER BY with LIMIT. State: sort key -> (copies, row), so the first
// entries are the answer.
type TopK struct {
	In            Node
	Keys          []SortKey
	Limit, Offset int64 // Limit < 0 means no limit
	Op            uint16
}

func (o *TopK) window(ctx *Ctx, prefix string) ([]Change, error) {
	var out []Change
	skip, left := o.Offset, o.Limit
	for e, err := range ctx.Tx.Scan(prefix) {
		if err != nil {
			return nil, err
		}
		if left == 0 {
			break
		}
		n, w := binary.Varint(e.Val)
		cut := min(skip, n)
		skip, n = skip-cut, n-cut
		if left > 0 {
			n = min(n, left)
			left -= n
		}
		if n > 0 {
			row, err := value.DecodeRow(string(e.Val[w:]))
			if err != nil {
				return nil, err
			}
			out = append(out, Change{row, n})
		}
	}
	return out, nil
}

func (o *TopK) Step(ctx *Ctx) (Delta, error) {
	in, err := o.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs}
	prefix := opPrefix(ctx, o.Op, 0)
	before, err := o.window(ctx, prefix)
	if err != nil {
		return out, err
	}
	for _, c := range consolidate(in.Rows) {
		sortKey, err := SortBytes(o.Keys, c.Row)
		if err != nil {
			if err := out.fail(err, c.N); err != nil {
				return out, err
			}
			continue
		}
		b, _, err := ctx.Tx.Get(prefix + sortKey)
		if err != nil {
			return out, err
		}
		n := c.N
		if b != nil {
			n += count(b)
		}
		if n == 0 {
			ctx.Tx.Delete(prefix + sortKey)
		} else {
			ctx.Tx.Put(prefix+sortKey, append(binary.AppendVarint(nil, n), c.key...))
		}
	}
	after, err := o.window(ctx, prefix)
	if err != nil {
		return out, err
	}
	for _, c := range before {
		after = append(after, Change{c.Row, -c.N})
	}
	out.Rows = Net(after)
	return out, nil
}

func (o *TopK) Describe() (string, []Node) {
	keys := make([]Expr, len(o.Keys))
	for i, k := range o.Keys {
		keys[i] = k.Expr
		if k.Desc {
			keys[i].Text += " desc"
		}
	}
	s := fmt.Sprintf("Top %d", o.Limit)
	if o.Limit < 0 {
		s = "All"
	}
	if o.Offset > 0 {
		s += fmt.Sprintf(" after %d", o.Offset)
	}
	return s + " by " + texts(keys), []Node{o.In}
}
