package sim

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// The family is two tables full of constraints, whose columns come and go. The
// model below says which statements must be refused. It knows nothing of indexes:
// it looks at every row.
var familyTables = []string{"p", "c"}

const familyIDs = 14

type field struct {
	name    string
	typ     value.Type
	notNull bool
	def     value.Value
	defText string   // def as written
	was     []string // earlier names, which never come back
}

func (f *field) setDefault(v value.Value) string {
	f.def, f.defText = v, Literal(v, f.typ)
	return " default " + f.defText
}

// limit is CHECK (a > min), or CHECK (a <> b) if there is a b.
type limit struct {
	a, b string
	min  int64
}

type link struct{ column, parent, onDelete string }

// shape is never changed in place, so models can share it.
type shape struct {
	fields  []field
	uniques [][]string
	limits  []limit
	links   []link // in the order they were made
}

var familyShapes = map[string]shape{
	"p": {
		fields:  []field{{name: "id", typ: value.Int4, notNull: true}, {name: "u", typ: value.Int4}, {name: "n", typ: value.Int4, def: value.OfInt(4), defText: "4"}, {name: "t", typ: value.TextType}},
		uniques: [][]string{{"u"}},
		limits:  []limit{{a: "n", min: 0}},
	},
	"c": {
		fields: []field{{name: "id", typ: value.Int4, notNull: true}, {name: "p", typ: value.Int4}, {name: "q", typ: value.Int4},
			{name: "q2", typ: value.Int4}, {name: "r", typ: value.Int4}, {name: "up", typ: value.Int4}, {name: "m", typ: value.Int4}},
		uniques: [][]string{{"p", "m"}},
		limits:  []limit{{a: "q", b: "m"}},
		links:   []link{{"p", "p", "cascade"}, {"q", "p", "set null"}, {"q2", "p", "set null"}, {"r", "p", ""}, {"up", "c", "cascade"}},
	},
}

var familySchema = map[string]string{
	"p": "create table p (id int primary key, u int unique, n int default 4 check (n > 0), t text)",
	"c": "create table c (id int primary key, p int references p on delete cascade, q int references p on delete set null, " +
		"q2 int references p on delete set null, " +
		"r int references p, up int references c on delete cascade, m int, unique (p, m), check (q <> m))",
}

func (s shape) at(name string) int {
	return slices.IndexFunc(s.fields, func(f field) bool { return f.name == name })
}

func (s shape) describe() string {
	var sb strings.Builder
	for _, f := range s.fields {
		fmt.Fprintf(&sb, " %s %s %v %s", f.name, f.typ, f.notNull, f.defText)
	}
	return sb.String()
}

func shapeOf(r *flow.Relation) shape {
	var s shape
	for _, c := range r.Columns {
		s.fields = append(s.fields, field{name: c.Name, typ: c.Type, notNull: c.NotNull, defText: c.Default})
	}
	return s
}

// allows checks what a row can break by itself.
func (s shape) allows(row value.Row) bool {
	for i, f := range s.fields {
		if f.notNull && row[i].IsNull() {
			return false
		}
	}
	for _, l := range s.limits {
		a, b := row[s.at(l.a)], value.OfInt(l.min)
		if l.b != "" {
			b = row[s.at(l.b)]
		}
		if a.IsNull() || b.IsNull() {
			continue
		}
		if l.b == "" && a.I <= b.I || l.b != "" && a.I == b.I {
			return false
		}
	}
	return true
}

// clash says whether two rows share the values of a unique constraint.
func (s shape) clash(x, y value.Row) bool {
	return slices.ContainsFunc(s.uniques, func(names []string) bool {
		return !slices.ContainsFunc(names, func(name string) bool {
			a, b := x[s.at(name)], y[s.at(name)]
			return a.IsNull() || b.IsNull() || value.Key(value.Row{a}) != value.Key(value.Row{b})
		})
	})
}

// valid checks every constraint of the family on every row.
func (m model) valid() bool {
	for _, name := range familyTables {
		s, rows := m.shapes[name], m.tables[name]
		for id, row := range rows {
			if !s.allows(row) {
				return false
			}
			for other, o := range rows {
				if other < id && s.clash(row, o) {
					return false
				}
			}
			for _, l := range s.links {
				if v := row[s.at(l.column)]; !v.IsNull() && m.tables[l.parent][int(v.I)] == nil {
					return false
				}
			}
		}
	}
	return true
}

// remove deletes rows and follows ON DELETE. It returns false if a row is still
// referred to by a key without an action.
func (m model) remove(table string, ids []int) bool {
	type gone struct {
		table string
		id    int
	}
	var queue []gone
	drop := func(table string, id int) {
		delete(m.tables[table], id)
		queue = append(queue, gone{table, id})
	}
	for _, id := range ids {
		drop(table, id)
	}
	for ; len(queue) > 0; queue = queue[1:] {
		for _, child := range familyTables {
			for _, l := range m.shapes[child].links {
				if l.parent != queue[0].table {
					continue
				}
				at, rows := m.shapes[child].at(l.column), m.tables[child]
				for _, id := range slices.Sorted(maps.Keys(rows)) {
					if v := rows[id][at]; v.IsNull() || int(v.I) != queue[0].id {
						continue
					}
					switch l.onDelete {
					case "cascade":
						drop(child, id)
					case "set null":
						rows[id] = replaced(rows[id], at, value.Value{})
					default:
						return false
					}
				}
			}
		}
	}
	return true
}

func replaced(row value.Row, at int, v value.Value) value.Row {
	row = slices.Clone(row)
	row[at] = v
	return row
}

const violation = "23" // the class of constraint errors

// relative writes a random statement on the family. It returns the model that
// follows from m, or the start of the error code that the engine must give.
func (r *run) relative(m model) (text string, next model, refused string) {
	next = m.clone()
	name := pick(r.gen, familyTables...)
	ok := false
	switch n := r.rng.IntN(20); {
	case n < 9:
		text, ok = r.insertRelative(next, name)
	case n < 13:
		text, ok = r.updateRelative(next, name)
	case n < 16:
		lo, hi := r.rng.IntN(familyIDs), r.rng.IntN(3)
		var ids []int
		for _, id := range slices.Sorted(maps.Keys(next.tables[name])) {
			if id >= lo && id <= lo+hi {
				ids = append(ids, id)
			}
		}
		text, ok = fmt.Sprintf("delete from %s where id between %d and %d", name, lo, lo+hi), next.remove(name, ids)
	default:
		text = r.alter(next, name)
		_, gone, dropped := strings.Cut(text, " drop column ")
		for _, v := range r.e.Relations() {
			if dropped && name == "c" && m.views[v.Name] != "" && familyViewUses(v, m.shapes[name], gone) {
				return text, m, sql.CodeDependent
			}
		}
		ok = true
	}
	if !ok || !next.valid() {
		return text, m, violation
	}
	return text, next, ""
}

// fill returns a value for a column. Links mostly find their parent.
func (r *run) fill(m model, s shape, f field) value.Value {
	if r.chance(6) {
		return value.Value{}
	}
	for _, l := range s.links {
		if ids := slices.Sorted(maps.Keys(m.tables[l.parent])); l.column == f.name && len(ids) > 0 && !r.chance(12) {
			return value.OfInt(int64(pick(r.gen, ids...)))
		}
	}
	if f.typ.Kind == value.Text {
		return r.gen.Value(f.typ)
	}
	return value.OfInt(int64(r.rng.IntN(familyIDs + 2)))
}

func (r *run) insertRelative(m model, name string) (string, bool) {
	s, rows := m.shapes[name], m.tables[name]
	given := map[string]bool{"id": true}
	var names, lines []string
	for _, f := range s.fields {
		if f.name == "id" || !r.chance(4) {
			given[f.name] = true
			names = append(names, f.name)
		}
	}
	skip, ok := r.chance(4), true
	for range 1 + r.rng.IntN(3) {
		row := make(value.Row, len(s.fields))
		var parts []string
		for i, f := range s.fields {
			switch row[i] = f.def; {
			case i == 0:
				row[i] = value.OfInt(int64(r.rng.IntN(familyIDs)))
			case given[f.name]:
				row[i] = r.fill(m, s, f)
			}
			if given[f.name] {
				parts = append(parts, Literal(row[i], f.typ))
			}
		}
		lines = append(lines, "("+strings.Join(parts, ", ")+")")
		id := int(row[0].I)
		taken := rows[id] != nil
		for _, o := range rows {
			taken = taken || s.clash(row, o)
		}
		switch {
		case !s.allows(row), taken && !skip:
			ok = false
		case !taken:
			rows[id] = row
		}
	}
	text := fmt.Sprintf("insert into %s (%s) values %s", name, strings.Join(names, ", "), strings.Join(lines, ", "))
	if skip {
		text += " on conflict do nothing"
	}
	return text, ok
}

func (r *run) updateRelative(m model, name string) (string, bool) {
	s, rows := m.shapes[name], m.tables[name]
	if len(s.fields) == 1 || r.chance(4) {
		from, to := r.rng.IntN(familyIDs), r.rng.IntN(familyIDs)
		text := fmt.Sprintf("update %s set id = %d where id = %d", name, to, from)
		row := rows[from]
		if row == nil {
			return text, true
		}
		delete(rows, from)
		if rows[to] != nil {
			return text, false
		}
		rows[to] = replaced(row, 0, value.OfInt(int64(to)))
		return text, true
	}
	at := 1 + r.rng.IntN(len(s.fields)-1)
	f := s.fields[at]
	v, lo := r.fill(m, s, f), r.rng.IntN(familyIDs)
	text := Literal(v, f.typ)
	if r.chance(6) {
		v, text = f.def, "default"
	}
	for id, row := range rows {
		if id >= lo && id <= lo+2 {
			rows[id] = replaced(row, at, v)
		}
	}
	return fmt.Sprintf("update %s set %s = %s where id between %d and %d", name, f.name, text, lo, lo+2), true
}

// renamed gives a column another name, in the constraints too.
func (s shape) renamed(from, to string) shape {
	name := func(n string) string {
		if n == from {
			return to
		}
		return n
	}
	var out shape
	for _, f := range s.fields {
		if f.name == from {
			f.name, f.was = to, append(slices.Clone(f.was), from)
		}
		out.fields = append(out.fields, f)
	}
	for _, names := range s.uniques {
		names = slices.Clone(names)
		for i, n := range names {
			names[i] = name(n)
		}
		out.uniques = append(out.uniques, names)
	}
	for _, l := range s.limits {
		out.limits = append(out.limits, limit{name(l.a), name(l.b), l.min})
	}
	for _, l := range s.links {
		out.links = append(out.links, link{name(l.column), l.parent, l.onDelete})
	}
	return out
}

// alter adds, drops or changes one column. The first column, id, stays.
func (r *run) alter(m model, name string) string {
	s, rows := m.shapes[name], m.tables[name]
	if n := len(s.fields); n > 1 && r.chance(3) {
		at := 1 + r.rng.IntN(n-1)
		f := s.fields[at]
		if r.chance(2) {
			to := r.gen.name("x")
			m.shapes[name] = s.renamed(f.name, to)
			return "alter table " + name + " rename column " + f.name + " to " + to
		}
		text := "alter table " + name + " alter column " + f.name + " set" + f.setDefault(r.fill(m, s, f))
		s.fields = slices.Clone(s.fields)
		s.fields[at] = f
		m.shapes[name] = s
		return text
	}
	if n := len(s.fields); n > 1 && (n > 7 || r.chance(2)) {
		at := 1 + r.rng.IntN(n-1)
		gone := s.fields[at].name
		m.shapes[name] = shape{
			fields:  slices.Delete(slices.Clone(s.fields), at, at+1),
			uniques: slices.DeleteFunc(slices.Clone(s.uniques), func(names []string) bool { return slices.Contains(names, gone) }),
			limits:  slices.DeleteFunc(slices.Clone(s.limits), func(l limit) bool { return l.a == gone || l.b == gone }),
			links:   slices.DeleteFunc(slices.Clone(s.links), func(l link) bool { return l.column == gone }),
		}
		for id, row := range rows {
			rows[id] = slices.Delete(slices.Clone(row), at, at+1)
		}
		return "alter table " + name + " drop column " + gone
	}
	f := field{name: r.gen.name("x"), typ: value.Int4}
	if r.chance(4) {
		f.typ = value.TextType
	}
	text := "alter table " + name + " add column " + f.name + " " + f.typ.String()
	if r.chance(2) {
		text += f.setDefault(r.fill(m, s, f))
	}
	s = shape{slices.Clone(s.fields), slices.Clone(s.uniques), slices.Clone(s.limits), slices.Clone(s.links)}
	switch n := r.rng.IntN(6); {
	case n == 0:
		f.notNull = true
		text += " not null"
	case n == 1:
		s.uniques = append(s.uniques, []string{f.name})
		text += " unique"
	case n == 2 && f.typ.Kind == value.Int:
		s.limits = append(s.limits, limit{a: f.name, min: 2})
		text += " check (" + f.name + " > 2)"
	case n < 5 && f.typ.Kind == value.Int:
		l := link{f.name, name, pick(r.gen, "", "cascade", "set null")}
		if name == "c" {
			l.parent = pick(r.gen, familyTables...)
		}
		s.links = append(s.links, l)
		text += " references " + l.parent
		if l.onDelete != "" {
			text += " on delete " + l.onDelete
		}
	}
	s.fields = append(s.fields, f)
	m.shapes[name] = s
	for id, row := range rows {
		rows[id] = append(slices.Clone(row), f.def)
	}
	return text
}

// familyView writes a view that ON DELETE has to keep right. Its name starts with
// k, and only the tables it reads stand between spaces.
func (r *run) familyView() (name, query string) {
	var ints []string
	for _, f := range r.acked.shapes["c"].fields {
		if f.typ.Kind == value.Int {
			ints = append(ints, f.name)
		}
	}
	key := pick(r.gen, ints...)
	return r.gen.name("k"), pick(r.gen,
		"select c."+key+" as x, count(*) as n, count(p.id) as found from c left join p on c."+key+" = p.id group by c."+key,
		"select c.* from c where c."+key+" > 3",
		"select p.id from p except select c."+key+" from c")
}

// familyViewUses reads it off the text, not the plan. The columns of c.* are those
// the view was created with.
func familyViewUses(v *flow.Relation, s shape, column string) bool {
	if !strings.HasPrefix(v.Name, "k") {
		return false
	}
	star := strings.HasPrefix(v.Text, "select c.* ")
	names := append(slices.Clone(s.fields[s.at(column)].was), column)
	return slices.ContainsFunc(names, func(name string) bool {
		return strings.Contains(v.Text+" ", "c."+name+" ") ||
			star && slices.ContainsFunc(v.Columns, func(c flow.Column) bool { return c.Name == name })
	})
}

// refusal checks that a statement failed with the code the model asks for.
func (r *run) refusal(text string, err error, code string) error {
	if err == nil {
		return fmt.Errorf("%s: accepted, but must fail with %s", text, code)
	}
	var e *sql.Error
	if errors.As(err, &e) && strings.HasPrefix(e.Code, code) {
		r.rep.Refused++
		return nil
	}
	return err
}
