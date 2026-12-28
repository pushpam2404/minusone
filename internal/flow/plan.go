package flow

import (
	"slices"
	"strconv"
	"strings"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// Column describes one output column.
type Column struct {
	Name    string
	Type    value.Type
	NotNull bool
}

// Relation is a stored table, or a view that is kept up to date.
type Relation struct {
	ID      uint32
	Name    string
	Columns []Column
	Key     []int  // primary key columns of a table; nil for a view
	Text    string // the query of a view
	Origin  string // the replication source that owns the table, if any
	Plan    *Plan  `json:"-"`
}

// IsView tells views from tables.
func (r *Relation) IsView() bool { return r.Key == nil }

// Plan is a query turned into operators.
type Plan struct {
	Root    Node
	Columns []Column
	Reads   []uint32 // relations the query reads, sorted
	// Order is how a one-off query sorts its result. Views have none.
	Order         []SortKey
	Hidden        int // trailing columns that exist only for sorting
	Limit, Offset int64
}

type planner struct {
	lookup func(string) *Relation
	oneOff bool
	ops    uint16
	ctes   []sql.CTE
	reads  map[uint32]bool
	depth  int
}

// PlanView plans a query whose result will be maintained.
func PlanView(q *sql.Query, lookup func(string) *Relation) (*Plan, error) {
	p := &planner{lookup: lookup, reads: map[uint32]bool{}}
	return p.top(q)
}

// PlanOnce plans a query that runs once.
func PlanOnce(q *sql.Query, lookup func(string) *Relation) (*Plan, error) {
	p := &planner{lookup: lookup, oneOff: true, reads: map[uint32]bool{}}
	return p.top(q)
}

func (p *planner) top(q *sql.Query) (*Plan, error) {
	if !p.oneOff && len(q.OrderBy) > 0 && q.Limit == nil && q.Offset == nil {
		return nil, sql.Errorf(sql.CodeUnsupported, "ORDER BY in a view needs a LIMIT; order the rows when you read the view")
	}
	plan, err := p.query(q, p.oneOff)
	if err != nil {
		return nil, err
	}
	for id := range p.reads {
		plan.Reads = append(plan.Reads, id)
	}
	slices.Sort(plan.Reads)
	return plan, nil
}

func (p *planner) op() uint16 {
	p.ops++
	return p.ops
}

// query plans SELECTs, UNION ALL and ordering. When defer is set, sorting is
// left to the caller through Plan.Order.
func (p *planner) query(q *sql.Query, deferOrder bool) (*Plan, error) {
	saved := p.ctes
	defer func() { p.ctes = saved }()
	p.ctes = append(slices.Clone(p.ctes), q.With...)

	plan := &Plan{Limit: -1}
	var err error
	if plan.Limit, err = bound(q.Limit, "LIMIT", -1); err != nil {
		return nil, err
	}
	if plan.Offset, err = bound(q.Offset, "OFFSET", 0); err != nil {
		return nil, err
	}
	if len(q.Selects) == 1 {
		if err := p.selectOne(plan, q.Selects[0], q.OrderBy); err != nil {
			return nil, err
		}
	} else if err := p.union(plan, q); err != nil {
		return nil, err
	}
	if deferOrder {
		return plan, nil
	}
	if plan.Limit >= 0 || plan.Offset > 0 {
		plan.Root = &TopK{In: plan.Root, Keys: plan.Order, Limit: plan.Limit, Offset: plan.Offset, Op: p.op()}
	}
	if plan.Hidden > 0 {
		plan.Root = &Project{plan.Root, passThrough(plan.Columns)}
	}
	plan.Order, plan.Hidden, plan.Limit, plan.Offset = nil, 0, -1, 0
	return plan, nil
}

func bound(x sql.Expr, what string, missing int64) (int64, error) {
	if x == nil {
		return missing, nil
	}
	e, err := (&binder{}).bind(x)
	if err == nil {
		e, err = cast(e, value.Int8)
	}
	if err != nil {
		return 0, err
	}
	v, err := e.Eval(nil)
	if err != nil {
		return 0, err
	}
	if v.IsNull() {
		return missing, nil
	}
	if v.I < 0 {
		return 0, sql.Errorf("2201W", "%s must not be negative", what)
	}
	return v.I, nil
}

func passThrough(cols []Column) []Expr {
	out := make([]Expr, len(cols))
	for i, c := range cols {
		out[i] = columnExpr(i, scopeColumn{name: c.Name, typ: c.Type})
	}
	return out
}

// untyped returns item c of s if it is a bare literal, which a UNION may still
// give the type of its other branches.
func untyped(s *sql.Select, c int) *sql.Literal {
	// A * before it would shift the positions.
	if slices.ContainsFunc(s.Items, func(it sql.SelectItem) bool { return it.Expr == nil }) {
		return nil
	}
	if lit, ok := s.Items[c].Expr.(*sql.Literal); ok && lit.Untyped {
		return lit
	}
	return nil
}

func (p *planner) union(plan *Plan, q *sql.Query) error {
	var parts []*Plan
	for _, s := range q.Selects {
		part := &Plan{}
		if err := p.selectOne(part, s, nil); err != nil {
			return err
		}
		if len(parts) > 0 && len(part.Columns) != len(parts[0].Columns) {
			return sql.Errorf(sql.CodeSyntax, "each UNION query must have the same number of columns")
		}
		parts = append(parts, part)
	}
	plan.Columns = slices.Clone(parts[0].Columns)
	exprs := make([][]Expr, len(parts))
	for i := range parts {
		exprs[i] = passThrough(parts[i].Columns)
	}
	for c := range plan.Columns {
		column := make([]Expr, len(parts))
		for i := range parts {
			column[i] = exprs[i][c]
			if lit := untyped(q.Selects[i], c); lit != nil {
				column[i] = Expr{lit: lit}
			}
		}
		column, t, err := unify("UNION", column)
		if err != nil {
			return err
		}
		for i := range parts {
			exprs[i][c] = column[i]
		}
		plan.Columns[c].Type = t
	}
	u := &Union{}
	for i, part := range parts {
		u.In = append(u.In, &Project{part.Root, exprs[i]})
	}
	plan.Root = u
	for _, o := range q.OrderBy {
		k, err := orderByOutput(o, plan.Columns)
		if err != nil {
			return err
		}
		if k == nil {
			return sql.Errorf(sql.CodeUnsupported, "ORDER BY on a UNION must name an output column")
		}
		plan.Order = append(plan.Order, *k)
	}
	return nil
}

// orderByOutput resolves ORDER BY 2 and ORDER BY alias. It returns nil when the
// expression is something else.
func orderByOutput(o sql.OrderItem, cols []Column) (*SortKey, error) {
	at := -1
	switch x := o.Expr.(type) {
	case *sql.Literal:
		if x.Value.Kind != value.Int {
			return nil, nil
		}
		at = int(x.Value.I) - 1
		if at < 0 || at >= len(cols) {
			return nil, sql.Errorf("42P10", "ORDER BY position %d is not in select list", at+1)
		}
	case *sql.Column:
		if x.Table == "" {
			at = slices.IndexFunc(cols, func(c Column) bool { return c.Name == x.Name })
		}
	}
	if at < 0 {
		return nil, nil
	}
	e := columnExpr(at, scopeColumn{name: cols[at].Name, typ: cols[at].Type})
	return &SortKey{e, o.Desc, o.NullsFirst}, nil
}

type input struct {
	alias string
	cols  []scopeColumn
	node  Node
	rel   *Relation // set for a plain stored table or view
	from  sql.FromItem
	at    int // offset of the first column in the joined row
}

func (p *planner) input(f sql.FromItem) (*input, error) {
	in := &input{alias: f.Alias, from: f}
	sub := f.Sub
	if sub == nil {
		for i := len(p.ctes) - 1; i >= 0; i-- {
			if p.ctes[i].Name == f.Table {
				sub = p.ctes[i].Query
				saved := p.ctes
				p.ctes = p.ctes[:i]
				defer func() { p.ctes = saved }()
				break
			}
		}
	}
	var cols []Column
	if sub != nil {
		if p.depth++; p.depth > 50 {
			return nil, sql.Errorf("54001", "query is nested too deeply")
		}
		plan, err := p.query(sub, false)
		p.depth--
		if err != nil {
			return nil, err
		}
		in.node, cols = plan.Root, plan.Columns
	} else {
		in.rel = p.lookup(f.Table)
		if in.rel == nil {
			return nil, sql.Errorf(sql.CodeNoTable, "relation %q does not exist", f.Table)
		}
		p.reads[in.rel.ID] = true
		in.node, cols = &Source{Rel: in.rel.ID, Name: in.rel.Name, View: in.rel.IsView()}, in.rel.Columns
	}
	for _, c := range cols {
		in.cols = append(in.cols, scopeColumn{f.Alias, c.Name, c.Type})
	}
	return in, nil
}

func conjuncts(x sql.Expr) []sql.Expr {
	if x == nil {
		return nil
	}
	if b, ok := x.(*sql.Binary); ok && b.Op == "and" {
		return append(conjuncts(b.L), conjuncts(b.R)...)
	}
	return []sql.Expr{x}
}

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
func (f *from) plan(where sql.Expr) (Node, error) {
	at := 0
	for _, in := range f.inputs {
		in.at = at
		at += len(in.cols)
	}
	var pool []condition
	for i, in := range f.inputs {
		if in.from.On == nil || in.from.Left {
			continue
		}
		for _, x := range conjuncts(in.from.On) {
			c, err := f.analyze(x, i)
			if err != nil {
				return nil, err
			}
			pool = append(pool, c)
		}
	}
	for _, x := range conjuncts(where) {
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
			if len(c.used) <= 1 && !in.from.Left {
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
	j := &Join{L: left, Left: in.from.Left, RWidth: len(in.cols), Op: f.p.op()}
	conds := spanning
	if in.from.Left {
		conds = nil
		for _, x := range conjuncts(in.from.On) {
			c, err := f.analyze(x, k)
			if err != nil {
				return nil, err
			}
			conds = append(conds, c)
		}
	}
	var rest []condition
	for _, c := range conds {
		l, r, ok, err := f.equality(c, k)
		if err != nil {
			return nil, err
		}
		if !ok {
			rest = append(rest, c)
			continue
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
	if in.from.Left {
		return filtered(j, spanning, 0), nil
	}
	return j, nil
}

// useLookup reorders the keys to match the primary key of the right table, if
// they cover exactly that.
func (j *Join) useLookup(in *input) bool {
	if in.rel == nil || in.rel.IsView() || len(j.RKeys) != len(in.rel.Key) {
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
// Tables are ordered by primary key and views by their columns.
func (p *planner) seek(in *input, conds []condition) {
	src, ok := in.node.(*Source)
	if !ok || !p.oneOff {
		return
	}
	order := in.rel.Key
	if in.rel.IsView() {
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

func (p *planner) selectOne(plan *Plan, s *sql.Select, orderBy []sql.OrderItem) error {
	f := &from{p: p}
	seen := map[string]bool{}
	for _, item := range s.From {
		if seen[item.Alias] {
			return sql.Errorf("42712", "table name %q specified more than once", item.Alias)
		}
		seen[item.Alias] = true
		in, err := p.input(item)
		if err != nil {
			return err
		}
		f.inputs = append(f.inputs, in)
		f.scope = append(f.scope, in.cols...)
	}
	var node Node = Single{}
	var err error
	if len(f.inputs) > 0 {
		if node, err = f.plan(s.Where); err != nil {
			return err
		}
	} else if s.Where != nil {
		cond, err := (&binder{}).condition(s.Where)
		if err != nil {
			return err
		}
		node = &Filter{node, cond}
	}
	items, err := expand(s.Items, f)
	if err != nil {
		return err
	}
	b := &binder{cols: f.scope}
	var group *Aggregate
	if len(s.GroupBy) > 0 || s.Having != nil || slices.ContainsFunc(items, func(it sql.SelectItem) bool { return hasAggregate(it.Expr) }) {
		group = &Aggregate{In: node, Op: p.op()}
		if b, err = grouping(b, group, s.GroupBy, items); err != nil {
			return err
		}
	}
	var exprs []Expr
	for i, it := range items {
		e, err := b.bind(it.Expr)
		if err != nil {
			return err
		}
		if e, err = settle(e, value.TextType); err != nil {
			return err
		}
		exprs = append(exprs, e)
		plan.Columns = append(plan.Columns, Column{Name: outputName(items[i]), Type: e.Type})
	}
	for _, o := range orderBy {
		k, err := orderByOutput(o, plan.Columns)
		if err != nil {
			return err
		}
		if k == nil {
			e, err := b.bind(o.Expr)
			if err != nil {
				return err
			}
			at := slices.IndexFunc(exprs, func(x Expr) bool { return x.Text == e.Text })
			if at < 0 {
				if s.Distinct {
					return sql.Errorf("42P10", "for SELECT DISTINCT, ORDER BY expressions must appear in select list")
				}
				at = len(exprs)
				exprs = append(exprs, e)
				plan.Hidden++
			}
			k = &SortKey{columnExpr(at, scopeColumn{name: e.Text, typ: e.Type}), o.Desc, o.NullsFirst}
		}
		plan.Order = append(plan.Order, *k)
	}
	var having Expr
	if s.Having != nil {
		if having, err = b.condition(s.Having); err != nil {
			return err
		}
	}
	if group != nil {
		node = group
	}
	if s.Having != nil {
		node = &Filter{node, having}
	}
	plan.Root = &Project{node, exprs}
	if s.Distinct {
		plan.Root = &Distinct{plan.Root, p.op()}
	}
	return nil
}

func expand(items []sql.SelectItem, f *from) ([]sql.SelectItem, error) {
	var out []sql.SelectItem
	for _, it := range items {
		if it.Expr != nil {
			out = append(out, it)
			continue
		}
		before := len(out)
		for _, c := range f.scope {
			if it.Table == "" || it.Table == c.table {
				out = append(out, sql.SelectItem{Expr: &sql.Column{Table: c.table, Name: c.name}})
			}
		}
		if len(out) == before {
			return nil, sql.Errorf(sql.CodeSyntax, "* has nothing to expand to")
		}
	}
	return out, nil
}

func outputName(it sql.SelectItem) string {
	if it.Alias != "" {
		return it.Alias
	}
	x := it.Expr
	for {
		switch e := x.(type) {
		case *sql.Column:
			return e.Name
		case *sql.Call:
			return e.Name
		case *sql.Case:
			return "case"
		case *sql.Cast:
			x = e.X
			if _, ok := x.(*sql.Literal); !ok {
				continue
			}
		}
		return "?column?"
	}
}

func hasAggregate(x sql.Expr) bool {
	any := func(xs ...sql.Expr) bool { return slices.ContainsFunc(xs, hasAggregate) }
	switch x := x.(type) {
	case *sql.Call:
		return isAggregate(x.Name) || any(x.Args...)
	case *sql.Unary:
		return any(x.X)
	case *sql.Binary:
		return any(x.L, x.R)
	case *sql.IsNull:
		return any(x.X)
	case *sql.In:
		return any(x.X) || any(x.List...)
	case *sql.Like:
		return any(x.X, x.Pattern)
	case *sql.Cast:
		return any(x.X)
	case *sql.Case:
		for _, w := range x.Whens {
			if any(w.Cond, w.Then) {
				return true
			}
		}
		return any(x.Else)
	}
	return false
}

func grouping(in *binder, node *Aggregate, by []sql.Expr, items []sql.SelectItem) (*binder, error) {
	out := &binder{inner: in, aggs: &node.Aggs, args: map[string]int{}}
	for _, x := range by {
		switch g := x.(type) {
		case *sql.Literal:
			if g.Value.Kind == value.Int {
				if g.Value.I < 1 || int(g.Value.I) > len(items) {
					return nil, sql.Errorf("42P10", "GROUP BY position %d is not in select list", g.Value.I)
				}
				x = items[g.Value.I-1].Expr
			}
		case *sql.Column:
			// An input column wins over an output alias, as in Postgres.
			if _, err := in.bind(g); err != nil && g.Table == "" {
				if i := slices.IndexFunc(items, func(it sql.SelectItem) bool { return it.Alias == g.Name }); i >= 0 {
					x = items[i].Expr
				}
			}
		}
		e, err := in.bind(x)
		if err != nil {
			return nil, err
		}
		if e, err = settle(e, value.TextType); err != nil {
			return nil, err
		}
		out.groups = append(out.groups, e)
		out.cols = append(out.cols, scopeColumn{name: "group " + strconv.Itoa(len(out.cols)), typ: e.Type})
	}
	node.Keys = out.groups
	return out, nil
}

// Explain draws the operator tree.
func Explain(n Node) string {
	var sb strings.Builder
	var walk func(n Node, depth int)
	walk = func(n Node, depth int) {
		text, kids := n.Describe()
		if sb.Len() > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(strings.Repeat("  ", depth) + text)
		for _, k := range kids {
			walk(k, depth+1)
		}
	}
	walk(n, 0)
	return sb.String()
}
