package sim

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"strings"

	"github.com/pushpam2404/minusone/internal/value"
)

// Gen writes random schemas, changes and queries. Everything it produces is
// valid in minusone and in Postgres, so the same text can be run in both.
type Gen struct {
	rng *rand.Rand
	// Risky lets queries divide by a column, which can fail at run time.
	Risky bool
	views []relation
	alias int
	flat  bool // no subqueries in the expression being written
}

type relation struct {
	name string
	cols []column
	size int
}

// maxSize bounds the estimated rows of a query. Joins of joins of views would
// otherwise grow until the oracle's nested loops never finish.
const maxSize = 3000

const tableSize = 40

type column struct {
	name string
	typ  value.Type
}

// NewGen returns a generator that draws from rng.
func NewGen(rng *rand.Rand) *Gen { return &Gen{rng: rng} }

var baseColumns = []column{
	{"id", value.Int4}, {"a", value.Int4}, {"b", value.Int8},
	{"s", value.TextType}, {"n", value.Decimal(2)}, {"at", value.TimeType}, {"ok", value.BoolType},
}

// Tables are the base tables of every run. They share a shape so that one row
// generator serves all.
var Tables = []string{"t0", "t1", "t2"}

// Schema creates the base tables.
func Schema() []string {
	var out []string
	for _, t := range Tables {
		out = append(out, "create table "+t+" (id int primary key, a int, b bigint, s text, n numeric(10,2), at timestamptz, ok boolean)")
	}
	return out
}

func (g *Gen) chance(oneIn int) bool { return g.rng.IntN(oneIn) == 0 }

func pick[T any](g *Gen, xs ...T) T { return xs[g.rng.IntN(len(xs))] }

// Value returns a random value. Domains are small so that keys collide.
func (g *Gen) Value(t value.Type) value.Value {
	if g.chance(6) {
		return value.Value{}
	}
	switch t.Kind {
	case value.Int:
		return value.OfInt(int64(g.rng.IntN(9) - 3))
	case value.Numeric:
		v, _ := value.Parse(fmt.Sprintf("%d.%02d", g.rng.IntN(20)-10, g.rng.IntN(100)), t)
		return v
	case value.Text:
		return value.OfText(pick(g, "", "x", "y", "Xy", "it's", "zeta", "a%b"))
	case value.Time:
		return value.OfTime(1767225600e6 + int64(g.rng.IntN(72))*1800e6 + int64(g.rng.IntN(3))*500e3)
	}
	return value.OfBool(g.chance(2))
}

// Row returns a random row of a base table with the given id.
func (g *Gen) Row(id int) value.Row {
	row := value.Row{value.OfInt(int64(id))}
	for _, c := range baseColumns[1:] {
		row = append(row, g.Value(c.typ))
	}
	return row
}

// Literal writes v as SQL.
func Literal(v value.Value, t value.Type) string {
	if v.IsNull() {
		return "null"
	}
	s := value.Format(v, t)
	switch t.Kind {
	case value.Text:
		return "'" + strings.ReplaceAll(s, "'", "''") + "'"
	case value.Time:
		return "timestamptz '" + s + "'"
	case value.Bool:
		return map[string]string{"t": "true", "f": "false"}[s]
	case value.Numeric:
		return "'" + s + "'::numeric(20," + fmt.Sprint(t.Mod) + ")"
	}
	return s
}

// ValuesList writes a row for INSERT.
func ValuesList(row value.Row) string {
	parts := make([]string, len(row))
	for i, v := range row {
		parts[i] = Literal(v, baseColumns[i].typ)
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// SetList writes a row for UPDATE, without the key.
func SetList(row value.Row) string {
	var parts []string
	for i, v := range row[1:] {
		parts = append(parts, baseColumns[i+1].name+" = "+Literal(v, baseColumns[i+1].typ))
	}
	return strings.Join(parts, ", ")
}

type scope []column // names are qualified

func (g *Gen) col(sc scope, k value.Kind) (string, bool) {
	var fit []string
	for _, c := range sc {
		if c.typ.Kind == k {
			fit = append(fit, c.name)
		}
	}
	if len(fit) == 0 {
		return "", false
	}
	return pick(g, fit...), true
}

// expr writes an expression of the given kind.
func (g *Gen) expr(sc scope, k value.Kind, depth int) string {
	if c, ok := g.col(sc, k); ok && (depth <= 0 || !g.chance(3)) {
		return c
	}
	if depth <= 0 {
		t := map[value.Kind]value.Type{
			value.Int: value.Int4, value.Numeric: value.Decimal(2), value.Text: value.TextType,
			value.Time: value.TimeType, value.Bool: value.BoolType,
		}[k]
		v := g.Value(t)
		if v.IsNull() {
			return "null::" + map[value.Kind]string{
				value.Int: "int", value.Numeric: "numeric(20,2)", value.Text: "text", value.Time: "timestamptz", value.Bool: "boolean",
			}[k]
		}
		if s := Literal(v, t); s[0] != '-' {
			return s
		}
		// -3::text would mean -(3::text).
		return "(" + Literal(v, t) + ")"
	}
	d := depth - 1
	if !g.flat && g.chance(12) {
		if q := g.subquery(sc, k, d); q != "" {
			return q
		}
	}
	sub := func(k value.Kind) string { return g.expr(sc, k, d) }
	if g.chance(5) {
		return pick(g,
			"case when "+sub(value.Bool)+" then "+sub(k)+" else "+sub(k)+" end",
			"coalesce("+sub(k)+", "+sub(k)+")",
			"nullif("+sub(k)+", "+sub(k)+")",
			"greatest("+sub(k)+", "+sub(k)+")",
			"least("+sub(k)+", "+sub(k)+")")
	}
	switch k {
	case value.Int:
		if g.Risky && g.chance(3) {
			return "(" + sub(value.Int) + " " + pick(g, "/", "%") + " " + sub(value.Int) + ")"
		}
		return pick(g,
			"("+sub(k)+" "+pick(g, "+", "-", "*")+" "+sub(k)+")",
			"abs("+sub(k)+")",
			"(- "+sub(k)+")",
			"length("+sub(value.Text)+")",
			"("+sub(k)+" / "+pick(g, "2", "3", "-2")+")",
			"("+sub(k)+" % "+pick(g, "2", "3", "-2")+")",
			sub(value.Numeric)+"::int")
	case value.Numeric:
		return pick(g,
			"("+sub(k)+" "+pick(g, "+", "-", "*")+" "+sub(pick(g, value.Int, value.Numeric))+")",
			"abs("+sub(k)+")",
			"round("+sub(k)+", "+pick(g, "0", "1", "4")+")",
			pick(g, "floor", "ceil")+"("+sub(k)+")",
			"round("+sub(k)+" / "+pick(g, "3", "7", "-1.5")+", 5)",
			"extract("+pick(g, "hour", "minute", "day", "dow", "month", "year", "doy", "isodow", "quarter")+" from "+sub(value.Time)+")")
	case value.Text:
		return pick(g,
			"("+sub(k)+" || "+sub(pick(g, value.Text, value.Int))+")",
			pick(g, "lower", "upper")+"("+sub(k)+")",
			sub(value.Int)+"::text",
			sub(value.Bool)+"::text")
	case value.Time:
		return "date_trunc('" + pick(g, "second", "minute", "hour", "day", "week", "month", "quarter", "year") + "', " + sub(k) + ")"
	}
	x := pick(g, value.Int, value.Numeric, value.Text, value.Time, value.Bool)
	y := x
	if x == value.Int && g.chance(3) {
		y = value.Numeric
	}
	return pick(g,
		"("+sub(x)+" "+pick(g, "=", "<>", "<", "<=", ">", ">=")+" "+sub(y)+")",
		"("+sub(x)+" "+pick(g, "=", "<", ">=")+" "+sub(y)+")",
		"("+sub(k)+" "+pick(g, "and", "or")+" "+sub(k)+")",
		"(not "+sub(k)+")",
		"("+sub(x)+" is "+pick(g, "", "not ")+"null)",
		"("+sub(k)+" is "+pick(g, "", "not ")+pick(g, "true", "false")+")",
		"("+sub(x)+pick(g, "", " not")+" in ("+sub(x)+", "+sub(x)+"))",
		"("+sub(x)+pick(g, "", " not")+" between "+sub(x)+" and "+sub(x)+")",
		"("+sub(value.Text)+pick(g, "", " not")+pick(g, " like ", " ilike ")+pick(g, "'%x%'", "'_y'", "'%'", "'a\\%b'", "'%e_a'")+")")
}

// subquery writes a subquery inside an expression. Most use a column of sc.
func (g *Gen) subquery(sc scope, k value.Kind, depth int) string {
	alias := g.name("r")
	from := pick(g, Tables...) + " " + alias
	inner := qualified(alias, baseColumns)
	both := append(append(scope{}, sc...), inner...)
	where := ""
	if g.chance(3) {
		where = " where " + g.expr(both, value.Bool, min(depth, 1))
	} else if c, ok := g.col(sc, value.Int); ok && !g.chance(4) {
		where = " where " + alias + pick(g, ".id", ".a", ".a", ".b") + pick(g, " = ", " = ", " < ") + c
	}
	if k == value.Bool && !g.chance(4) {
		if g.chance(2) {
			return "(" + pick(g, "", "not ") + "exists (select 1 from " + from + where + "))"
		}
		x := pick(g, value.Int, value.Numeric, value.Text)
		c, _ := g.col(inner, x)
		return "(" + g.expr(sc, x, 0) + pick(g, "", " not") + " in (select " + c + " from " + from + where + "))"
	}
	c, _ := g.col(inner, k)
	if g.chance(3) {
		return "(select " + c + " from " + from + where + " order by " + c + pick(g, "", " desc", " nulls first") + " limit 1)"
	}
	if k == value.Int && g.chance(2) {
		return "(select count(*)" + pick(g, "", " + 1") + " from " + from + where + ")"
	}
	if k == value.Bool {
		return ""
	}
	return "(select " + pick(g, "min", "max") + "(" + c + ") from " + from + where + ")"
}

// window writes a window function. Where ties would let the answer vary, every
// column takes part in the order.
func (g *Gen) window(sc scope) (string, value.Kind) {
	over := "over ("
	if g.chance(2) {
		over += "partition by " + g.expr(sc, pick(g, kinds...), 0) + " "
	}
	k := pick(g, value.Int, value.Numeric, value.Text, value.Time)
	order := "order by " + g.expr(sc, k, 0) + pick(g, "", " desc", " nulls first", " desc nulls last")
	arg := g.expr(sc, k, 1)
	switch g.rng.IntN(3) {
	case 0:
		return pick(g, "rank()", "dense_rank()", "count(*)") + " " + over + order + ")", value.Int
	case 1:
		if g.chance(3) {
			order = ""
		}
		return pick(g, "min", "max") + "(" + arg + ") " + over + order + ")", k
	}
	for _, c := range sc {
		order += ", " + c.name
	}
	if g.chance(2) {
		return pick(g, "lag", "lead") + "(" + arg + pick(g, "", ", 1", ", 2") + ") " + over + order + ")", k
	}
	frame := pick(g, "", " rows 1 preceding", " rows between 1 preceding and 2 following",
		" rows between current row and unbounded following", " rows between unbounded preceding and 1 preceding")
	if g.chance(2) {
		return pick(g, "first_value", "last_value", "min") + "(" + arg + ") " + over + order + frame + ")", k
	}
	n := g.expr(sc, value.Int, 0)
	return pick(g, "row_number()", "count(*)", "count("+n+")") + " " + over + order + ")", value.Int
}

func (g *Gen) name(prefix string) string {
	g.alias++
	return fmt.Sprintf("%s%d", prefix, g.alias)
}

func qualified(alias string, cols []column) scope {
	out := make(scope, len(cols))
	for i, c := range cols {
		out[i] = column{alias + "." + c.name, c.typ}
	}
	return out
}

// source returns something to put after FROM, and the columns it brings.
func (g *Gen) source(depth int) (string, scope, int) {
	alias := g.name("r")
	if depth > 0 && g.chance(5) {
		q, cols, size := g.query(depth - 1)
		return "(" + q + ") " + alias, qualified(alias, cols), size
	}
	if len(g.views) > 0 && g.chance(4) {
		v := pick(g, g.views...)
		return v.name + " " + alias, qualified(alias, v.cols), v.size
	}
	return pick(g, Tables...) + " " + alias, qualified(alias, baseColumns), tableSize
}

var kinds = []value.Kind{value.Int, value.Numeric, value.Text, value.Time, value.Bool}

func typeOf(k value.Kind) value.Type {
	if k == value.Int {
		return value.Int8
	}
	return value.Type{Kind: k}
}

// query writes a SELECT, the columns it returns and roughly how many rows.
func (g *Gen) query(depth int) (string, []column, int) {
	if depth > 0 && g.chance(10) {
		return g.union(depth - 1)
	}
	from, sc, size := g.source(depth)
	for joins := pick(g, 0, 0, 1, 1, 2); joins > 0; joins-- {
		right, rsc, rsize := g.source(depth)
		var on []string
		for range pick(g, 1, 1, 2) {
			k := pick(g, value.Int, value.Int, value.Text, value.Numeric)
			l, okL := g.col(sc, k)
			r, okR := g.col(rsc, k)
			if okL && okR {
				on = append(on, l+" = "+r)
			}
		}
		if id := rsc[0]; strings.HasSuffix(id.name, ".id") && g.chance(2) {
			if l, ok := g.col(sc, value.Int); ok {
				on = []string{l + " = " + id.name}
			}
		}
		both := append(append(scope{}, sc...), rsc...)
		if g.chance(3) {
			g.flat = true
			on = append(on, g.expr(both, value.Bool, 1))
			g.flat = false
		}
		if len(on) == 0 {
			on = []string{"true"}
			size *= 6
		}
		size = max(size, size*rsize/6)
		from += pick(g, " join ", " left join ") + right + " on " + strings.Join(on, " and ")
		sc = both
	}
	where := ""
	if g.chance(2) {
		where = " where " + g.expr(sc, value.Bool, 2)
	}
	if g.chance(2) {
		q, cols := g.grouped(from+where, sc)
		return q, cols, size
	}
	items, cols := []string{}, []column{}
	for range 1 + g.rng.IntN(4) {
		k := pick(g, kinds...)
		c := column{g.name("c"), typeOf(k)}
		e := g.expr(sc, k, 2)
		if g.chance(8) {
			e, k = g.window(sc)
			c.typ = typeOf(k)
		}
		items = append(items, e+" as "+c.name)
		cols = append(cols, c)
	}
	head := "select "
	if g.chance(4) {
		head = "select distinct "
	}
	q := head + strings.Join(items, ", ") + " from " + from + where
	if g.chance(5) {
		q += g.topK(cols)
	}
	return q, cols, size
}

// topK orders by every column, so ties are between equal rows only.
func (g *Gen) topK(cols []column) string {
	var by []string
	for _, i := range g.rng.Perm(len(cols)) {
		by = append(by, cols[i].name+pick(g, "", " desc", " nulls first", " desc nulls last"))
	}
	q := " order by " + strings.Join(by, ", ") + fmt.Sprintf(" limit %d", g.rng.IntN(6))
	if g.chance(3) {
		q += fmt.Sprintf(" offset %d", g.rng.IntN(4))
	}
	return q
}

func (g *Gen) union(depth int) (string, []column, int) {
	size := 0
	var parts []string
	var cols []column
	shape := []value.Kind{pick(g, kinds...), pick(g, kinds...)}
	for i := range 2 + g.rng.IntN(2) {
		from, sc, n := g.source(depth)
		size += n
		var items []string
		for _, k := range shape {
			c := column{g.name("c"), typeOf(k)}
			items = append(items, g.expr(sc, k, 1)+" as "+c.name)
			if i == 0 {
				cols = append(cols, c)
			}
		}
		parts = append(parts, "select "+strings.Join(items, ", ")+" from "+from)
	}
	return strings.Join(parts, " union all "), cols, size
}

var hasColumn = regexp.MustCompile(`\br[0-9]+\.`)

func (g *Gen) grouped(from string, sc scope) (string, []column) {
	var keys, items []string
	var cols []column
	for range g.rng.IntN(3) {
		k := pick(g, kinds...)
		g.flat = true
		e := g.expr(sc, k, 1)
		g.flat = false
		if !hasColumn.MatchString(e) { // Postgres refuses constants here
			continue
		}
		c := column{g.name("c"), typeOf(k)}
		keys = append(keys, e)
		items = append(items, e+" as "+c.name)
		cols = append(cols, c)
	}
	for range 1 + g.rng.IntN(3) {
		e, k := g.aggregate(sc)
		c := column{g.name("c"), typeOf(k)}
		items = append(items, e+" as "+c.name)
		cols = append(cols, c)
	}
	q := "select " + strings.Join(items, ", ") + " from " + from
	if len(keys) > 0 {
		q += " group by " + strings.Join(keys, ", ")
	}
	if g.chance(4) {
		q += " having count(*) " + pick(g, "> 1", "< 4", "= 2")
	}
	return q, cols
}

func (g *Gen) aggregate(sc scope) (string, value.Kind) {
	filter := ""
	if g.chance(4) {
		filter = " filter (where " + g.expr(sc, value.Bool, 1) + ")"
	}
	k := pick(g, kinds...)
	switch g.rng.IntN(6) {
	case 0:
		return "count(*)" + filter, value.Int
	case 1:
		return "count(" + g.expr(sc, k, 1) + ")" + filter, value.Int
	case 2:
		return "count(distinct " + g.expr(sc, k, 1) + ")" + filter, value.Int
	case 3:
		return "round(avg(" + g.expr(sc, pick(g, value.Int, value.Numeric), 1) + ")" + filter + ", 6)", value.Numeric
	case 4:
		return "sum(" + g.expr(sc, pick(g, value.Int, value.Numeric), 1) + ")" + filter + "::numeric(30,4)", value.Numeric
	}
	if k == value.Bool { // Postgres has no min(boolean)
		k = value.Text
	}
	return pick(g, "min", "max") + "(" + g.expr(sc, k, 1) + ")" + filter, k
}

// bounded retries until the query is small enough to check by brute force.
func (g *Gen) bounded() (string, []column, int) {
	for {
		if q, cols, size := g.query(2); size <= maxSize {
			return q, cols, size
		}
	}
}

// View writes a query and remembers it under a new view name.
func (g *Gen) View() (name, query string) {
	q, cols, size := g.bounded()
	name = g.name("v")
	g.views = append(g.views, relation{name, cols, size})
	return name, q
}

// Query writes a query that is not remembered.
func (g *Gen) Query() string {
	q, _, _ := g.bounded()
	return q
}

// Forget removes a view, so that later queries do not read it.
func (g *Gen) Forget(name string) {
	for i, v := range g.views {
		if v.name == name {
			g.views = append(g.views[:i:i], g.views[i+1:]...)
			return
		}
	}
}
