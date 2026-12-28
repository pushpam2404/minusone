package flow

import (
	"slices"
	"strconv"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

func conjuncts(x sql.Expr) []sql.Expr {
	if x == nil {
		return nil
	}
	if b, ok := x.(*sql.Binary); ok && b.Op == "and" {
		return append(conjuncts(b.L), conjuncts(b.R)...)
	}
	return []sql.Expr{x}
}

// find says whether x or anything inside it passes the test. It does not look
// into the queries of subqueries.
func find(x sql.Expr, test func(sql.Expr) bool) bool {
	return test(x) || slices.ContainsFunc(sql.Children(x), func(c sql.Expr) bool { return find(c, test) })
}

func aggregateCall(x sql.Expr) bool {
	c, ok := x.(*sql.Call)
	return ok && c.Over == nil && isAggregate(c.Name)
}

func hasAggregate(x sql.Expr) bool { return find(x, aggregateCall) }

func isSubquery(x sql.Expr) bool {
	switch x := x.(type) {
	case *sql.Exists, *sql.Scalar:
		return true
	case *sql.In:
		return x.Sub != nil
	}
	return false
}

// place is a column known by its position, as * expands to: names may repeat.
type place struct {
	sql.Expr
	i    int
	name string
}

// selectOne plans one SELECT. outer holds the columns of the enclosing query it
// uses, if any: they come first in every row and are returned after the items.
func (p *planner) selectOne(plan *Plan, s *sql.Select, orderBy []sql.OrderItem, outer *domain) error {
	f := &from{p: p}
	if outer != nil {
		f.inputs = append(f.inputs, &input{cols: outer.cols, node: outer.node})
		f.scope = append(f.scope, outer.cols...)
	}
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
		if in.right && outer != nil {
			return sql.Errorf(sql.CodeUnsupported, "a RIGHT or FULL JOIN is not supported in a subquery that uses columns of an outer query")
		}
		if err := f.add(in, item); err != nil {
			return err
		}
	}
	where := conjuncts(s.Where)
	for i, in := range f.inputs {
		if !in.outer() { // an inner join's ON can wait for WHERE
			late := slices.DeleteFunc(slices.Clone(in.on), func(x sql.Expr) bool { return !find(x, isSubquery) })
			if len(late) > 0 && slices.ContainsFunc(f.inputs[i:], func(in *input) bool { return in.right }) {
				return sql.Errorf(sql.CodeUnsupported, "a subquery in ON is not supported before a RIGHT or FULL JOIN")
			}
			in.on = slices.DeleteFunc(in.on, func(x sql.Expr) bool { return find(x, isSubquery) })
			where = append(late, where...)
		}
	}
	var early, late []sql.Expr
	for _, x := range where {
		if find(x, isSubquery) || len(f.inputs) == 0 {
			late = append(late, x)
		} else {
			early = append(early, x)
		}
	}
	st := &stage{p: p, node: Single{}, b: &binder{cols: f.scope}, base: func() int { return len(f.scope) }}
	var err error
	if len(f.inputs) > 0 {
		if st.node, err = f.plan(early); err != nil {
			return err
		}
	}
	if err := st.filter(late); err != nil {
		return err
	}
	items, err := expand(s.Items, f)
	if err != nil {
		return err
	}
	orderBy = slices.Clone(orderBy)
	finish := func() {}
	if len(s.GroupBy) > 0 || s.Having != nil || slices.ContainsFunc(items, func(it sql.SelectItem) bool { return hasAggregate(it.Expr) }) {
		if st, finish, err = st.group(s, f, items, orderBy, outer); err != nil {
			return err
		}
	}
	st.windows, st.partition = true, outer.columns(0)

	var exprs []Expr
	for _, it := range items {
		e, err := st.bind(it.Expr)
		if err != nil {
			return err
		}
		exprs = append(exprs, e)
		plan.Columns = append(plan.Columns, Column{Name: outputName(it), Type: e.Type})
	}
	exprs = append(exprs, st.partition...)
	plan.by = outer.columns(len(items))
	for _, o := range orderBy {
		k, err := orderByOutput(o, plan.Columns)
		if err != nil {
			return err
		}
		if k == nil {
			e, err := st.bind(o.Expr)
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
	if s.DistinctOn != nil {
		if err := st.distinctOn(s.DistinctOn, items, orderBy, plan.Columns); err != nil {
			return err
		}
	}
	for _, c := range st.partition {
		plan.Columns = append(plan.Columns, Column{Name: c.Text, Type: c.Type})
	}
	finish()
	plan.Root = &Project{st.node, exprs}
	if s.Distinct {
		plan.Root = &Distinct{plan.Root, p.op()}
	}
	return nil
}

// distinctOn keeps the first row of each group: the one row_number() calls 1.
func (st *stage) distinctOn(on []sql.Expr, items []sql.SelectItem, orderBy []sql.OrderItem, cols []Column) error {
	// ORDER BY and DISTINCT ON may name an output column or its position.
	input := func(x sql.Expr) (sql.Expr, error) {
		k, err := orderByOutput(sql.OrderItem{Expr: x}, cols)
		if err != nil || k == nil {
			return x, err
		}
		return items[k.Expr.refs[0]].Expr, nil
	}
	w := &sql.Window{}
	keys := map[string]bool{}
	for _, x := range on {
		x, err := input(x)
		if err != nil {
			return err
		}
		e, err := st.bind(x)
		if err != nil {
			return err
		}
		keys[e.Text] = true
		w.Partition = append(w.Partition, x)
	}
	for i, o := range orderBy {
		x, err := input(o.Expr)
		if err != nil {
			return err
		}
		e, err := st.bind(x)
		if err != nil {
			return err
		}
		if i < len(keys) && !keys[e.Text] {
			return sql.Errorf("42P10", "SELECT DISTINCT ON expressions must match initial ORDER BY expressions")
		}
		w.OrderBy = append(w.OrderBy, sql.OrderItem{Expr: x, Desc: o.Desc, NullsFirst: o.NullsFirst})
	}
	first := &sql.Binary{Op: "=", L: &sql.Call{Name: "row_number", Over: w}, R: &sql.Literal{Value: value.OfInt(1), Type: value.Int8}}
	return st.filter([]sql.Expr{first})
}

func expand(items []sql.SelectItem, f *from) ([]sql.SelectItem, error) {
	var out []sql.SelectItem
	for _, it := range items {
		if it.Expr != nil {
			out = append(out, it)
			continue
		}
		at := f.star
		if it.Table != "" {
			at = nil
			for i, c := range f.scope {
				if c.table == it.Table && !c.outer {
					at = append(at, i)
				}
			}
		}
		if len(at) == 0 {
			return nil, sql.Errorf(sql.CodeSyntax, "* has nothing to expand to")
		}
		for _, i := range at {
			out = append(out, sql.SelectItem{Expr: &place{i: i, name: f.scope[i].name}})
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
		case *place:
			return e.name
		case *sql.Call:
			return e.Name
		case *sql.Case:
			return "case"
		case *sql.Exists:
			return "exists"
		case *sql.Scalar:
			if len(e.Query.Selects[0].Items) == 1 && e.Query.Selects[0].Items[0].Expr != nil {
				return outputName(e.Query.Selects[0].Items[0])
			}
		case *sql.Cast:
			x = e.X
			if _, ok := x.(*sql.Literal); !ok {
				continue
			}
		}
		return "?column?"
	}
}

// group puts a GROUP BY on top of the rows so far. Aggregates are discovered
// while the rest of the query is bound, so what depends on their number is left
// to finish.
func (st *stage) group(s *sql.Select, f *from, items []sql.SelectItem, orderBy []sql.OrderItem, outer *domain) (*stage, func(), error) {
	by, err := st.groupBy(s.GroupBy, items)
	if err != nil {
		return nil, nil, err
	}
	// Subqueries inside an aggregate are computed before grouping.
	having := conjuncts(s.Having)
	for i := range items {
		if items[i].Expr, err = st.lowerArguments(items[i].Expr); err != nil {
			return nil, nil, err
		}
	}
	for i := range orderBy {
		if orderBy[i].Expr, err = st.lowerArguments(orderBy[i].Expr); err != nil {
			return nil, nil, err
		}
	}
	for i := range having {
		if having[i], err = st.lowerArguments(having[i]); err != nil {
			return nil, nil, err
		}
	}
	node := &Aggregate{In: st.node, Op: st.p.op()}
	out := &binder{inner: st.b, aggs: &node.Aggs, args: map[string]int{}}
	add := func(e Expr) {
		out.groups = append(out.groups, e)
		out.cols = append(out.cols, scopeColumn{name: "group " + strconv.Itoa(len(out.cols)), typ: e.Type})
	}
	for _, e := range append(outer.columns(0), by...) {
		add(e)
	}
	rest := slices.Clone(having)
	for _, it := range items {
		rest = append(rest, it.Expr)
	}
	for _, o := range orderBy {
		rest = append(rest, o.Expr)
	}
	for _, e := range f.dependent(st.b, out.groups, rest) {
		add(e)
	}
	node.Keys = out.groups
	next := &stage{p: st.p, node: node, b: out, base: func() int { return len(out.groups) + len(node.Aggs) }}
	finish := func() {}
	if outer != nil && len(s.GroupBy) == 0 {
		next.node, finish = st.p.everyGroup(node, outer)
	}
	return next, finish, next.filter(having)
}

// groupBy resolves GROUP BY 2 and GROUP BY alias.
func (st *stage) groupBy(by []sql.Expr, items []sql.SelectItem) ([]Expr, error) {
	var out []Expr
	for _, x := range by {
		item := -1
		switch g := x.(type) {
		case *sql.Literal:
			if g.Value.Kind == value.Int {
				if g.Value.I < 1 || int(g.Value.I) > len(items) {
					return nil, sql.Errorf("42P10", "GROUP BY position %d is not in select list", g.Value.I)
				}
				item = int(g.Value.I) - 1
			}
		case *sql.Column:
			// An input column wins over an output alias, as in Postgres.
			if _, err := st.b.bind(g); err != nil && g.Table == "" {
				item = slices.IndexFunc(items, func(it sql.SelectItem) bool { return it.Alias == g.Name })
			}
		}
		if item >= 0 {
			x = items[item].Expr
		}
		x, err := st.lower(x, false)
		if err != nil {
			return nil, err
		}
		if item >= 0 {
			// Lowering twice would make two subqueries that are not known to be equal.
			items[item].Alias, items[item].Expr = outputName(items[item]), x
		}
		e, err := st.b.bind(x)
		if err != nil {
			return nil, err
		}
		if e, err = settle(e, value.TextType); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

// lowerArguments lowers what is inside the aggregates of x.
func (st *stage) lowerArguments(x sql.Expr) (sql.Expr, error) {
	if aggregateCall(x) {
		return st.lowerChildren(x)
	}
	var failed error
	out := sql.Rewrite(x, func(c sql.Expr) sql.Expr {
		c, err := st.lowerArguments(c)
		if err != nil {
			failed = err
		}
		return c
	})
	return out, failed
}

// dependent returns the columns that xs use outside of aggregates and that the
// groups already decide, because a table's whole primary key is among them.
func (f *from) dependent(b *binder, groups []Expr, xs []sql.Expr) []Expr {
	has := func(es []Expr, text string) bool {
		return slices.ContainsFunc(es, func(e Expr) bool { return e.Text == text })
	}
	decided := map[int]bool{}
	for i, in := range f.inputs {
		decided[i] = in.rel != nil && len(in.rel.Key) > 0 && !slices.ContainsFunc(in.rel.Key, func(k int) bool {
			return !has(groups, columnExpr(0, in.cols[k]).Text)
		})
	}
	var out []Expr
	var visit func(sql.Expr)
	visit = func(x sql.Expr) {
		if aggregateCall(x) {
			return
		}
		if e, err := b.column(x); err == nil && decided[f.owner(e.refs[0])] && !has(groups, e.Text) && !has(out, e.Text) {
			out = append(out, e)
		}
		for _, c := range sql.Children(x) {
			visit(c)
		}
	}
	for _, x := range xs {
		visit(x)
	}
	return out
}

// everyGroup gives each outer value a group, also when no row belongs to it:
// count(*) over nothing is 0 and not NULL.
func (p *planner) everyGroup(group *Aggregate, outer *domain) (Node, func()) {
	n := len(outer.cols)
	join := &Join{L: outer.node, R: group, LKeys: outer.columns(0), RKeys: outer.columns(0), NullSafe: n, Left: true, Op: p.op()}
	fill := &Project{In: join, Exprs: outer.columns(0)}
	return fill, func() {
		join.RWidth = n + len(group.Aggs)
		for i, a := range group.Aggs {
			e := columnExpr(2*n+i, scopeColumn{name: a.text(), typ: a.Out})
			if a.Fn == "count" {
				e = coalesce(e.Type, e.Text, []Expr{e, constant(value.OfInt(0), e.Type)})
			}
			fill.Exprs = append(fill.Exprs, e)
		}
	}
}
