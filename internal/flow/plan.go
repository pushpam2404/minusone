package flow

import (
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// Column describes one output column.
type Column struct {
	Name    string
	Type    value.Type
	NotNull bool
	Default string `json:",omitempty"` // the expression as written
	// Added is the id that ALTER TABLE took when it added the column. Views with a
	// lower id were there before and do not know the column.
	Added uint32   `json:",omitempty"`
	Was   []Former `json:",omitempty"`
}

// Former is a name from before a rename. Views with an id below Until were made
// when it was still in use, and their text has it.
type Former struct {
	Name  string
	Until uint32
}

func nameFor(view uint32, name string, was []Former) string {
	for _, f := range was {
		if view < f.Until {
			return f.Name
		}
	}
	return name
}

// NameFor returns the name under which a view knows the column.
func (c Column) NameFor(view uint32) string {
	if c.Added > view {
		return unseen
	}
	return nameFor(view, c.Name, c.Was)
}

// unseen is the name of a column that a view does not know. No query can write it.
const unseen = "\x00"

// Relation is a stored table, or a view that is kept up to date.
type Relation struct {
	ID      uint32
	Name    string
	Was     []Former `json:",omitempty"`
	Columns []Column
	Key     []int  // primary key columns of a table; nil for a view
	Text    string // the query of a view
	Origin  string // the replication source that owns the table, if any
	Plan    *Plan  `json:"-"`

	Indexes    []Index     `json:",omitempty"`
	Checks     []string    `json:",omitempty"` // conditions as written
	References []Reference `json:",omitempty"`
	Conditions []Expr      `json:"-"` // Checks, ready to run
}

// Index finds rows by some of their columns.
type Index struct {
	Columns []int
	Unique  bool
}

// Reference says that Columns hold a primary key of Table, or a NULL.
type Reference struct {
	Table    uint32
	Columns  []int // in the order of the key of Table
	OnDelete string
	Index    int // of Columns, to find the rows that refer to a key
}

// IsView tells views from tables.
func (r *Relation) IsView() bool { return r.Key == nil }

// Counted says that rows are stored with a number of copies, not under a key.
// Views are, and so are tables without a primary key.
func (r *Relation) Counted() bool { return len(r.Key) == 0 }

// Plan is a query turned into operators.
type Plan struct {
	Root    Node
	Columns []Column
	Reads   []uint32 // relations the query reads, sorted
	// Order is how a one-off query sorts its result. Views have none.
	Order         []SortKey
	Hidden        int // trailing columns that exist only for sorting
	Limit, Offset int64
	by            []Expr // LIMIT counts separately for each value of these
	used          map[uint32]map[string]*bool
}

// Uses says whether the query names a column of a relation, or has it in a *. The
// column goes by the name that the view knows.
func (p *Plan) Uses(rel uint32, column string) bool {
	used := p.used[rel][column]
	return used != nil && *used
}

type planner struct {
	lookup func(string) *Relation
	oneOff bool
	ops    *uint16
	ctes   []sql.CTE
	reads  map[uint32]map[string]*bool // columns by name, and whether they are used
	depth  int
	domain *domain // columns of the enclosing query, for the next query planned
}

// PlanView plans a query whose result will be maintained.
func PlanView(q *sql.Query, lookup func(string) *Relation) (*Plan, error) {
	p := &planner{lookup: lookup, ops: new(uint16), reads: map[uint32]map[string]*bool{}}
	return p.top(q)
}

// Replan plans the query of an existing view again. It means what it meant when
// the view was created, whatever columns and names its tables have got since.
func (r *Relation) Replan(rels []*Relation) error {
	q, err := sql.ParseQuery(r.Text)
	if err != nil {
		return err
	}
	r.Plan, err = PlanView(q, func(name string) *Relation {
		at := slices.IndexFunc(rels, func(in *Relation) bool { return in.ID < r.ID && nameFor(r.ID, in.Name, in.Was) == name })
		if at < 0 {
			return nil
		}
		known := *rels[at]
		known.Columns = slices.Clone(known.Columns)
		for i, c := range known.Columns {
			known.Columns[i].Name = c.NameFor(r.ID)
		}
		return &known
	})
	return err
}

// PlanOnce plans a query that runs once.
func PlanOnce(q *sql.Query, lookup func(string) *Relation) (*Plan, error) {
	p := &planner{lookup: lookup, oneOff: true, ops: new(uint16), reads: map[uint32]map[string]*bool{}}
	return p.top(q)
}

func (p *planner) top(q *sql.Query) (*Plan, error) {
	if !p.oneOff && len(q.OrderBy) > 0 && q.Limit == nil && q.Offset == nil {
		if q.Selects[0].DistinctOn == nil {
			return nil, sql.Errorf(sql.CodeUnsupported, "ORDER BY in a view needs a LIMIT; order the rows when you read the view")
		}
	}
	plan, err := p.query(q, p.oneOff)
	if err != nil {
		return nil, err
	}
	for id := range p.reads {
		plan.Reads = append(plan.Reads, id)
	}
	slices.Sort(plan.Reads)
	plan.used = p.reads
	return plan, nil
}

// Load runs the plan for the first time over the relations it reads, size rows at
// a time, and passes on the changes to the result.
func (p *Plan) Load(tx *kv.Tx, state string, reads []*Relation, size int, emit func(Delta) error) error {
	step := func(ctx Ctx) error {
		ctx.Tx, ctx.State, ctx.Load = tx, state, true
		d, err := p.Root.Step(&ctx)
		if err != nil {
			return err
		}
		return emit(d)
	}
	if err := step(Ctx{Init: true}); err != nil {
		return err
	}
	for _, r := range reads {
		src := Source{Rel: r.ID, Counted: r.Counted()}
		err := src.chunks(tx, size, func(d Delta) error { return step(Ctx{In: map[uint32]Delta{r.ID: d}}) })
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *planner) op() uint16 {
	*p.ops++
	return *p.ops
}

// query plans SELECTs, UNION ALL and ordering. When defer is set, sorting is
// left to the caller through Plan.Order.
func (p *planner) query(q *sql.Query, deferOrder bool) (*Plan, error) {
	outer := p.domain
	p.domain = nil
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
		if err := p.selectOne(plan, q.Selects[0], q.OrderBy, outer); err != nil {
			return nil, err
		}
	} else if err := p.union(plan, q); err != nil {
		return nil, err
	}
	if deferOrder {
		return plan, nil
	}
	if plan.Limit >= 0 || plan.Offset > 0 {
		plan.Root = &TopK{In: plan.Root, Keys: plan.Order, Limit: plan.Limit, Offset: plan.Offset, By: plan.by, Op: p.op()}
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

// union plans SELECTs that are combined by UNION ALL, EXCEPT or INTERSECT.
func (p *planner) union(plan *Plan, q *sql.Query) error {
	what := "UNION"
	if q.Op != "" {
		what = strings.ToUpper(q.Op)
	}
	var parts []*Plan
	for _, s := range q.Selects {
		part := &Plan{}
		if err := p.selectOne(part, s, nil, nil); err != nil {
			return err
		}
		if len(parts) > 0 && len(part.Columns) != len(parts[0].Columns) {
			return sql.Errorf(sql.CodeSyntax, "each %s query must have the same number of columns", what)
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
		column, t, err := unify(what, column)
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
	if q.Op != "" {
		plan.Root = &SetOp{L: u.In[0], R: u.In[1], Except: q.Op == "except", All: q.All, Op: p.op()}
	}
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
	// left keeps rows of the inputs so far that find no partner here, right keeps
	// rows of this one.
	left, right bool
	on          []sql.Expr
	at          int // offset of the first column in the joined row
	// computed columns are made after the join and come last in cols.
	computed []Expr
}

func (in *input) outer() bool { return in.left || in.right }

func (p *planner) input(f sql.FromItem) (*input, error) {
	in := &input{alias: f.Alias, left: f.Left, right: f.Right, on: conjuncts(f.On)}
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
		if p.reads[in.rel.ID] == nil {
			p.reads[in.rel.ID] = map[string]*bool{}
		}
		in.node, cols = &Source{Rel: in.rel.ID, Name: in.rel.Name, Counted: in.rel.Counted()}, in.rel.Columns
	}
	for _, c := range cols {
		col := scopeColumn{table: f.Alias, name: c.Name, typ: c.Type}
		if c.Name == unseen {
			col.table, col.merged = "", true // out of reach for names and for *
		} else if in.rel != nil {
			used := p.reads[in.rel.ID]
			if used[c.Name] == nil {
				used[c.Name] = new(bool)
			}
			col.used = used[c.Name]
		}
		in.cols = append(in.cols, col)
	}
	return in, nil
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
