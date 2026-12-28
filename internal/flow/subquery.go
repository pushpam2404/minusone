package flow

import (
	"errors"
	"slices"
	"strconv"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// Subqueries inside expressions become joins. EXISTS, IN and a subquery that
// stands for a value each turn into a LEFT JOIN that adds a few columns to the
// row, and into an expression over those columns.
//
// A subquery that uses columns of the enclosing query is planned with one more
// input: the distinct values of those columns. Its result then has them as
// extra columns to join on, and there is no loop per outer row.

// domain is the distinct values of the outer columns a subquery uses.
type domain struct {
	cols  []scopeColumn
	exprs []Expr // the same columns in the enclosing query
	node  Node
}

// columns reads the outer values from a row that has them at the given position.
func (d *domain) columns(at int) []Expr {
	if d == nil {
		return nil
	}
	out := make([]Expr, len(d.cols))
	for i, c := range d.cols {
		out[i] = columnExpr(at+i, c)
	}
	return out
}

// Shared lets two operators read the same input. An operator with a memory must
// not see a change twice, so the first reader's answer is kept for the second.
type Shared struct{ In Node }

func (s *Shared) Step(ctx *Ctx) (Delta, error) {
	if rows, ok := ctx.shared[s]; ok {
		return Delta{Rows: rows}, nil // errors count once
	}
	d, err := s.In.Step(ctx)
	if err != nil {
		return d, err
	}
	d.Rows = slices.Clip(d.Rows)
	if ctx.shared == nil {
		ctx.shared = map[*Shared][]Change{}
	}
	ctx.shared[s] = d.Rows
	return d, nil
}
func (s *Shared) Describe() (string, []Node) { return "Shared", []Node{s.In} }

// planned stands in for an expression that has been planned already.
type planned struct {
	sql.Expr
	e Expr
}

// stage is the point in a SELECT at which subqueries and window functions are
// computed. Each adds columns to the right of the row.
type stage struct {
	p         *planner
	node      Node
	b         *binder
	base      func() int // width without the added columns; known once planning is over
	added     int
	windows   bool   // window functions are allowed here
	partition []Expr // columns that keep outer values apart
	seen      map[string]Expr
}

// column reads added column k.
func (st *stage) column(k int, t value.Type, text string) Expr {
	base := st.base
	return Expr{Type: t, Text: text, Eval: func(r value.Row) (value.Value, error) { return r[base()+k], nil }}
}

func (st *stage) bind(x sql.Expr) (Expr, error) {
	x, err := st.lower(x, false)
	if err != nil {
		return Expr{}, err
	}
	e, err := st.b.bind(x)
	if err != nil {
		return e, err
	}
	return settle(e, value.TextType)
}

func (st *stage) filter(conds []sql.Expr) error {
	for _, x := range conds {
		x, err := st.lower(x, true)
		if err != nil {
			return err
		}
		cond, err := st.b.condition(x)
		if err != nil {
			return err
		}
		st.node = &Filter{st.node, cond}
	}
	return nil
}

// lower replaces the subqueries and window functions of x by columns. filter
// says that x is a whole condition, where NULL is as good as false.
func (st *stage) lower(x sql.Expr, filter bool) (sql.Expr, error) {
	if aggregateCall(x) && st.b.inner != nil {
		return x, nil // its arguments were lowered before grouping
	}
	x, err := st.lowerChildren(x)
	if err != nil {
		return nil, err
	}
	var e Expr
	switch x := x.(type) {
	case *sql.Exists:
		e, err = st.exists(x.Query)
	case *sql.Scalar:
		e, err = st.scalar(x.Query)
	case *sql.In:
		if x.Sub == nil {
			return x, nil
		}
		e, err = st.in(x, filter)
	case *sql.Call:
		if x.Over == nil {
			return x, nil
		}
		if !st.windows {
			return nil, errAt(x.Pos, "42P20", "window functions are not allowed here")
		}
		e, err = st.window(x)
	default:
		return x, nil
	}
	return &planned{e: e}, err
}

func (st *stage) lowerChildren(x sql.Expr) (sql.Expr, error) {
	if !find(x, func(x sql.Expr) bool {
		c, ok := x.(*sql.Call)
		return isSubquery(x) || ok && c.Over != nil
	}) {
		return x, nil
	}
	var failed error
	out := sql.Rewrite(x, func(c sql.Expr) sql.Expr {
		c, err := st.lower(c, false)
		if err != nil && failed == nil {
			failed = err
		}
		return c
	})
	return out, failed
}

// subquery plans q for every row of the stage. When q turns out to need a
// column from here, that column joins the domain and planning starts again.
func (st *stage) subquery(q *sql.Query, columns int) (*Plan, *domain, error) {
	if st.p.depth > 50 {
		return nil, nil, sql.Errorf("54001", "query is nested too deeply")
	}
	ops := *st.p.ops
	var d *domain
	for {
		*st.p.ops = ops
		if d != nil {
			d.node = &Shared{&Distinct{&Project{st.node, d.exprs}, st.p.op()}}
		}
		sub := &planner{lookup: st.p.lookup, ops: st.p.ops, ctes: st.p.ctes, reads: st.p.reads, depth: st.p.depth + 1, domain: d}
		plan, err := sub.query(q, false)
		if err == nil {
			if n := len(plan.Columns) - len(d.columns(0)); columns > 0 && n != columns {
				err = sql.Errorf(sql.CodeSyntax, "subquery must return only one column")
			}
			return plan, d, err
		}
		var e *sql.Error
		if !errors.As(err, &e) || e.Missing == nil {
			return nil, nil, err
		}
		outer, outerErr := st.b.bind(e.Missing)
		if outerErr != nil {
			if errors.As(outerErr, &e) && e.Missing != nil {
				return nil, nil, err
			}
			return nil, nil, outerErr
		}
		c := scopeColumn{table: e.Missing.Table, name: e.Missing.Name, typ: outer.Type, outer: true}
		if d == nil {
			d = &domain{}
			if _, ok := st.node.(*Shared); !ok {
				st.node = &Shared{st.node}
			}
		}
		if slices.Contains(d.cols, c) {
			return nil, nil, errAt(e.Missing.Pos, sql.CodeUnsupported,
				"%s belongs to an outer query and cannot be used in a UNION or a FROM inside the subquery", outer.Text)
		}
		d.cols, d.exprs = append(d.cols, c), append(d.exprs, outer)
	}
}

// attach joins a subquery's result, whose first columns are the outer values.
func (st *stage) attach(right Node, d *domain, width int) *Join {
	j := &Join{L: st.node, R: right, Left: true, RWidth: width, Op: st.p.op()}
	if d != nil {
		j.LKeys, j.RKeys, j.NullSafe = slices.Clone(d.exprs), d.columns(0), len(d.cols)
	}
	st.node = j
	st.added += width
	return j
}

// name tells one subquery from another. Two are never known to be equal.
func (st *stage) name(what string) string {
	return what + "(subquery " + strconv.Itoa(int(*st.p.ops)) + ")"
}

func yes() Expr { return constant(value.OfBool(true), value.BoolType) }

func (st *stage) exists(q *sql.Query) (Expr, error) {
	plan, d, err := st.subquery(q, 0)
	if err != nil {
		return Expr{}, err
	}
	keys := d.columns(len(plan.Columns) - len(d.columns(0)))
	right := &Distinct{&Project{plan.Root, append(keys, yes())}, st.p.op()}
	at := st.added + len(keys)
	st.attach(right, d, len(keys)+1)
	mark := st.column(at, value.BoolType, "")
	return derive(value.BoolType, st.name("exists"), func(v []value.Value) (value.Value, error) {
		return value.OfBool(v[0].True()), nil
	}, mark), nil
}

func (st *stage) scalar(q *sql.Query) (Expr, error) {
	plan, d, err := st.subquery(q, 1)
	if err != nil {
		return Expr{}, err
	}
	item := columnExpr(0, scopeColumn{name: plan.Columns[0].Name, typ: plan.Columns[0].Type})
	keys := d.columns(1)
	right := &Aggregate{In: plan.Root, Keys: keys, Op: st.p.op(), Aggs: []Agg{
		{Fn: "count", Out: value.Int8}, {Fn: "min", Arg: item, Out: item.Type}}}
	at := st.added + len(keys)
	st.attach(right, d, len(keys)+2)
	rows, v := st.column(at, value.Int8, ""), st.column(at+1, item.Type, "")
	return derive(item.Type, st.name("value"), func(v []value.Value) (value.Value, error) {
		if v[0].I > 1 {
			return value.Value{}, sql.Errorf("21000", "more than one row returned by a subquery used as an expression")
		}
		return v[1], nil
	}, rows, v), nil
}

// in needs up to three facts: is there an equal value, is there any row, and is
// there a NULL among them. In a WHERE the first is enough.
func (st *stage) in(x *sql.In, filter bool) (Expr, error) {
	left, err := st.b.bind(x.X)
	if err != nil {
		return left, err
	}
	plan, d, err := st.subquery(x.Sub, 1)
	if err != nil {
		return left, err
	}
	item := columnExpr(0, scopeColumn{name: plan.Columns[0].Name, typ: plan.Columns[0].Type})
	pair, _, err := unify("IN", []Expr{left, item})
	if err != nil {
		return left, err
	}
	left, item = pair[0], pair[1]
	root, keys := plan.Root, d.columns(1)
	if !filter {
		root = &Shared{root}
	}
	equal := &Distinct{&Project{root, append(slices.Clone(keys), item, yes())}, st.p.op()}
	at := st.added + len(keys) + 1
	j := st.attach(equal, d, len(keys)+2)
	j.LKeys = append(j.LKeys, left)
	j.RKeys = append(j.RKeys, columnExpr(len(keys), scopeColumn{name: item.Text, typ: item.Type}))
	j.Quiet = true
	mark := st.column(at, value.BoolType, "")
	if filter {
		return derive(value.BoolType, st.name("in"), func(v []value.Value) (value.Value, error) {
			return value.OfBool(v[1].True()), nil
		}, left, mark), nil
	}
	counts := &Aggregate{In: root, Keys: keys, Op: st.p.op(), Aggs: []Agg{
		{Fn: "count", Out: value.Int8}, {Fn: "count", Arg: item, Out: value.Int8}}}
	at = st.added + len(keys)
	st.attach(counts, d, len(keys)+2)
	rows, filled := st.column(at, value.Int8, ""), st.column(at+1, value.Int8, "")
	return derive(value.BoolType, st.name("in"), func(v []value.Value) (value.Value, error) {
		x, equal, rows, filled := v[0], v[1], v[2], v[3]
		switch {
		case equal.True():
			return equal, nil
		case rows.I == 0:
			return value.OfBool(false), nil
		case x.IsNull() || filled.I < rows.I:
			return value.Value{}, nil
		}
		return value.OfBool(false), nil
	}, left, mark, rows, filled), nil
}
