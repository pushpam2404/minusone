package flow

import (
	"slices"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// condition is one AND-ed term of WHERE or ON, and the inputs it touches.
type condition struct {
	x    sql.Expr
	e    Expr
	used map[int]bool
	last int
}

type from struct {
	p      *planner
	inputs []*input
	scope  []scopeColumn
	star   []int // what * expands to
}

// add appends one more input. JOIN ... USING (c) merges the two columns: the
// right one can then only be reached through its table.
func (f *from) add(in *input, using []string) error {
	at := len(f.scope)
	var merged []int
	for _, name := range using {
		right := slices.IndexFunc(in.cols, func(c scopeColumn) bool { return c.name == name })
		left := slices.IndexFunc(f.star, func(i int) bool { return f.scope[i].name == name })
		if right < 0 || left < 0 {
			return sql.Errorf(sql.CodeNoColumn, "column %q specified in USING clause does not exist in both tables", name)
		}
		in.cols[right].merged = true
		in.on = append(in.on, &sql.Binary{Op: "=", L: &sql.Column{Name: name}, R: &sql.Column{Table: in.alias, Name: name}})
		merged = append(merged, f.star[left])
		f.star = slices.Delete(f.star, left, left+1)
	}
	f.star = append(merged, f.star...)
	for i, c := range in.cols {
		if !c.merged {
			f.star = append(f.star, at+i)
		}
	}
	f.inputs = append(f.inputs, in)
	f.scope = append(f.scope, in.cols...)
	return nil
}

func (f *from) analyze(x sql.Expr, upTo int) (condition, error) {
	end := f.inputs[upTo].at + len(f.inputs[upTo].cols)
	e, err := (&binder{cols: f.scope[:end]}).condition(x)
	if err != nil {
		return condition{}, err
	}
	c := condition{x: x, e: e, used: map[int]bool{}}
	for _, r := range e.refs {
		i := f.owner(r)
		c.used[i] = true
		c.last = max(c.last, i)
	}
	return c, nil
}

func (f *from) owner(col int) int {
	i := len(f.inputs) - 1
	for f.inputs[i].at > col {
		i--
	}
	return i
}

// equality splits "left side = right side" for the join that adds input k.
func (f *from) equality(c condition, k int) (l, r Expr, ok bool, err error) {
	b, isBinary := c.x.(*sql.Binary)
	if !isBinary || b.Op != "=" {
		return l, r, false, nil
	}
	end := f.inputs[k].at + len(f.inputs[k].cols)
	es, err := (&binder{cols: f.scope[:end]}).bindAll(b.L, b.R)
	if err != nil {
		return l, r, false, err
	}
	side := func(e Expr) (left, right bool) {
		for _, ref := range e.refs {
			if ref >= f.inputs[k].at {
				right = true
			} else {
				left = true
			}
		}
		return left, right
	}
	l0, r0 := side(es[0])
	l1, r1 := side(es[1])
	if l0 && !r0 && r1 && !l1 {
		l, r = es[0], es[1]
	} else if r0 && !l0 && l1 && !r1 {
		l, r = es[1], es[0]
	} else {
		return l, r, false, nil
	}
	pair, _, err := unify("=", []Expr{l, r})
	if err != nil {
		return l, r, false, err
	}
	return pair[0], shift(pair[1], f.inputs[k].at), true, nil
}

// shift makes an expression over the joined row read from one input alone.
func shift(e Expr, by int) Expr {
	eval := e.Eval
	e.Eval = func(r value.Row) (value.Value, error) {
		return eval(shifted(r, by))
	}
	refs := make([]int, len(e.refs))
	for i, ref := range e.refs {
		refs[i] = ref - by
	}
	e.refs = refs
	return e
}

func shifted(r value.Row, by int) value.Row {
	if by == 0 {
		return r
	}
	return append(make(value.Row, by, by+len(r)), r...)
}

func all(cs []condition) Expr {
	var e Expr
	for i, c := range cs {
		if i == 0 {
			e = c.e
			continue
		}
		e, _ = logic("and", e, c.e)
	}
	return e
}

func filtered(n Node, cs []condition, by int) Node {
	if len(cs) == 0 {
		return n
	}
	return &Filter{n, shift(all(cs), by)}
}

// plan joins the inputs left to right. Conditions run as early as they can:
// a filter below a join keeps rows out of the join's state.
func (f *from) plan(where []sql.Expr) (Node, error) {
	at := 0
	for _, in := range f.inputs {
		in.at = at
		at += len(in.cols)
	}
	var pool []condition
	for i, in := range f.inputs {
		if in.left {
			continue
		}
		for _, x := range in.on {
			c, err := f.analyze(x, i)
			if err != nil {
				return nil, err
			}
			pool = append(pool, c)
		}
	}
	for _, x := range where {
		c, err := f.analyze(x, len(f.inputs)-1)
		if err != nil {
			return nil, err
		}
		pool = append(pool, c)
	}
	var node Node
	for k, in := range f.inputs {
		var alone, spanning []condition
		for _, c := range pool {
			if c.last != k {
				continue
			}
			if len(c.used) <= 1 && !in.left {
				alone = append(alone, c)
			} else {
				spanning = append(spanning, c)
			}
		}
		if k == 0 {
			f.p.seek(in, alone)
			node = filtered(in.node, append(alone, spanning...), 0)
			continue
		}
		var err error
		if node, err = f.join(node, in, k, alone, spanning); err != nil {
			return nil, err
		}
	}
	return node, nil
}

func (f *from) join(left Node, in *input, k int, alone, spanning []condition) (Node, error) {
	j := &Join{L: left, Left: in.left, RWidth: len(in.cols), Op: f.p.op()}
	conds := spanning
	if in.left {
		conds = nil
		for _, x := range in.on {
			c, err := f.analyze(x, k)
			if err != nil {
				return nil, err
			}
			conds = append(conds, c)
		}
	}
	var rest []condition
	for i, c := range conds {
		l, r, ok, err := f.equality(c, k)
		if err != nil {
			return nil, err
		}
		if !ok {
			rest = append(rest, c)
			continue
		}
		if in.left {
			l = guarded(l, conds[:i], 0, func(c condition) bool { return c.last < k })
			r = guarded(r, conds[:i], in.at, func(c condition) bool { return c.last == k && len(c.used) == 1 })
		}
		j.LKeys = append(j.LKeys, l)
		j.RKeys = append(j.RKeys, r)
	}
	if j.useLookup(in) {
		rest = append(rest, alone...)
		j.R = in.node
	} else {
		j.R = filtered(in.node, alone, in.at)
	}
	j.On = all(rest)
	if in.left {
		return filtered(j, spanning, 0), nil
	}
	return j, nil
}

// guarded makes a join key NULL, which matches nothing, where an earlier term of
// ON is not true: in a.x <> 0 and 10 / a.x = b.y the division must not run first.
func guarded(key Expr, before []condition, at int, own func(condition) bool) Expr {
	before = slices.DeleteFunc(slices.Clone(before), func(c condition) bool { return !own(c) })
	if len(before) == 0 || key.column {
		return key
	}
	guard, eval := shift(all(before), at), key.Eval
	key.Text = "case when " + guard.Text + " then " + key.Text + " end"
	key.Eval = func(r value.Row) (value.Value, error) {
		if v, err := guard.Eval(r); err != nil || !v.True() {
			return value.Value{}, err
		}
		return eval(r)
	}
	return key
}

// useLookup reorders the keys to match the primary key of the right table, if
// they cover exactly that.
func (j *Join) useLookup(in *input) bool {
	if in.rel == nil || in.rel.Counted() || len(j.RKeys) != len(in.rel.Key) {
		return false
	}
	order := make([]int, len(in.rel.Key))
	for i, col := range in.rel.Key {
		order[i] = slices.IndexFunc(j.RKeys, func(e Expr) bool {
			return e.Text == in.alias+"."+in.cols[col].name
		})
		if order[i] < 0 {
			return false
		}
	}
	l, r := slices.Clone(j.LKeys), slices.Clone(j.RKeys)
	for i, o := range order {
		j.LKeys[i], j.RKeys[i] = l[o], r[o]
	}
	j.Lookup = in.rel.ID
	return true
}

// seek turns "leading column = constant" into a key prefix for one-off reads.
// Tables are ordered by primary key, and what has none by its columns.
func (p *planner) seek(in *input, conds []condition) {
	src, ok := in.node.(*Source)
	if !ok || !p.oneOff {
		return
	}
	order := in.rel.Key
	if in.rel.Counted() {
		order = make([]int, len(in.cols))
		for i := range order {
			order[i] = i
		}
	}
	var prefix []byte
	for _, col := range order {
		v, ok := pinned(in, conds, col)
		if !ok {
			break
		}
		prefix = value.Append(prefix, v)
	}
	src.Prefix = string(prefix)
}

func pinned(in *input, conds []condition, col int) (value.Value, bool) {
	for _, c := range conds {
		b, ok := c.x.(*sql.Binary)
		if !ok || b.Op != "=" {
			continue
		}
		name, lit := b.L, b.R
		if _, ok := name.(*sql.Column); !ok {
			name, lit = lit, name
		}
		column, ok := name.(*sql.Column)
		if !ok || column.Name != in.cols[col].name {
			continue
		}
		if _, ok := lit.(*sql.Literal); !ok {
			continue
		}
		es, err := (&binder{cols: in.cols}).bindAll(name, lit)
		if err != nil {
			continue
		}
		es, t, err := unify("=", es)
		if err != nil || t.Kind != in.cols[col].typ.Kind || t.Kind == value.Numeric && t.Mod != in.cols[col].typ.Mod {
			continue
		}
		if v, err := es[1].Eval(nil); err == nil && !v.IsNull() {
			return v, true
		}
	}
	return value.Value{}, false
}
