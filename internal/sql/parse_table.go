package sql

import (
	"strconv"
	"strings"

	"github.com/pushpam2404/minusone/internal/value"
)

// source runs parse and returns the text it read. Defaults, checks and views are
// stored that way.
func (p *parser) source(parse func()) string {
	from := p.peek().pos
	parse()
	return strings.TrimSpace(p.src[from:p.peek().pos])
}

func (p *parser) createTable() Statement {
	t := &CreateTable{Name: p.relation()}
	parens(p, func() struct{} {
		if !p.constraint(t, nil) {
			p.columnDef(t)
		}
		return struct{}{}
	})
	return t
}

func (p *parser) columnDef(t *CreateTable) {
	t.Columns = append(t.Columns, ColumnDef{Name: p.name(), Type: p.typeName()})
	c := &t.Columns[len(t.Columns)-1]
	for {
		switch {
		case p.word("not", "null"):
			c.NotNull = true
		case p.word("null"):
		case p.word("default"):
			c.Default = p.source(func() { p.expression() })
		case !p.constraint(t, []string{c.Name}):
			return
		}
	}
}

// constraint reads one constraint of the table, or of the given column.
func (p *parser) constraint(t *CreateTable, column []string) bool {
	if p.word("constraint") {
		p.name() // messages name the columns instead
	}
	columns := func() []string {
		if column != nil {
			return column
		}
		return parens(p, p.name)
	}
	switch {
	case p.word("primary", "key"):
		if t.Key != nil {
			panic(Errorf(CodeSyntax, "multiple primary keys for table %q", t.Name))
		}
		t.Key = columns()
	case p.word("unique"):
		t.Uniques = append(t.Uniques, columns())
	case p.word("check"):
		p.needOp("(")
		t.Checks = append(t.Checks, p.source(func() { p.expression() }))
		p.needOp(")")
	case p.is(tWord, "references"), column == nil && p.word("foreign", "key"):
		p.reference(t, columns())
	default:
		return false
	}
	return true
}

func (p *parser) reference(t *CreateTable, columns []string) {
	p.need("references")
	r := Reference{Columns: columns, Table: p.relation()}
	if p.is(tOp, "(") {
		r.Key = parens(p, p.name)
	}
	for p.word("on") {
		deleting := p.word("delete")
		if !deleting {
			p.need("update")
		}
		switch {
		case p.word("no", "action"), p.word("restrict"):
		case deleting && p.word("cascade"):
			r.OnDelete = "cascade"
		case deleting && p.word("set", "null"):
			r.OnDelete = "set null"
		default:
			p.unsupported("this action of a foreign key")
		}
	}
	if p.is(tWord, "deferrable") || p.is(tWord, "initially") {
		p.unsupported("a deferrable constraint")
	}
	t.References = append(t.References, r)
}

func (p *parser) alterTable() Statement {
	s := &AlterTable{IfExists: p.word("if", "exists")}
	p.word("only")
	s.Table = p.relation()
	if p.word("rename") {
		s.Actions = []AlterAction{p.rename()}
		return s
	}
	s.Actions = list(p, func() AlterAction { return p.alterAction(s.Table) })
	return s
}

func (p *parser) rename() AlterAction {
	if p.is(tWord, "constraint") {
		p.unsupported("renaming a constraint")
	}
	var a AlterAction
	if !p.word("to") {
		p.word("column")
		a.Column = p.name()
		p.need("to")
	}
	a.To = p.name()
	return a
}

func (p *parser) alterColumn() AlterAction {
	p.word("column")
	a := AlterAction{Column: p.name()}
	switch {
	case p.word("set", "default"):
		a.Default = p.source(func() { p.expression() })
	case !p.word("drop", "default"):
		p.unsupported("ALTER COLUMN other than SET DEFAULT and DROP DEFAULT")
	}
	return a
}

func (p *parser) alterAction(table string) AlterAction {
	if p.word("alter") {
		return p.alterColumn()
	}
	add := p.word("add")
	if !add && !p.word("drop") {
		p.unsupported("ALTER TABLE other than ADD, DROP, RENAME and ALTER COLUMN")
	}
	for _, w := range []string{"constraint", "primary", "unique", "check", "foreign"} {
		if p.is(tWord, w) {
			p.unsupported("adding or dropping a constraint without its column")
		}
	}
	p.word("column")
	if add {
		a := AlterAction{IfExists: p.word("if", "not", "exists"), Add: &CreateTable{Name: table}}
		p.columnDef(a.Add)
		return a
	}
	a := AlterAction{IfExists: p.word("if", "exists"), Drop: p.name()}
	if p.is(tWord, "cascade") {
		p.unsupported("DROP COLUMN ... CASCADE")
	}
	p.word("restrict")
	return a
}

func (p *parser) insert() Statement {
	s := &Insert{Table: p.relation()}
	if p.is(tOp, "(") && !p.startsQuery(p.i+1) {
		s.Columns = parens(p, p.name)
	}
	switch {
	case p.word("default", "values"):
		s.Rows = [][]Expr{{}}
	case p.word("values"):
		s.Rows = list(p, func() []Expr { return parens(p, p.valueOrDefault) })
	default:
		s.Query = p.query()
	}
	if p.word("on", "conflict") {
		c := &Conflict{}
		if p.is(tOp, "(") {
			c.Columns = parens(p, p.name)
		}
		p.need("do")
		if !p.word("nothing") {
			p.need("update", "set")
			if c.Columns == nil {
				panic(Errorf(CodeSyntax, "ON CONFLICT DO UPDATE requires the columns that conflict"))
			}
			c.Set = p.assignments()
			if p.word("where") {
				c.Where = p.expression()
			}
		}
		s.Conflict = c
	}
	s.Returning = p.returning()
	return s
}

func (p *parser) valueOrDefault() Expr {
	if p.word("default") {
		return &Default{}
	}
	return p.expression()
}

func (p *parser) assignments() []Assignment {
	return list(p, func() Assignment {
		a := Assignment{Column: p.name()}
		p.needOp("=")
		a.Value = p.valueOrDefault()
		return a
	})
}

func (p *parser) returning() []SelectItem {
	if !p.word("returning") {
		return nil
	}
	return list(p, p.selectItem)
}

func (p *parser) typeName() value.Type {
	t := p.next()
	if t.kind != tWord {
		p.i--
		p.unexpected()
	}
	switch t.text {
	case "int", "integer", "int4", "smallint", "int2":
		return value.Int4
	case "bigint", "int8":
		return value.Int8
	case "bool", "boolean":
		return value.BoolType
	case "text", "varchar":
		if p.is(tOp, "(") {
			p.unsupported("a length limit on text")
		}
		return value.TextType
	case "timestamptz":
		return value.TimeType
	case "timestamp":
		if p.word("with", "time", "zone") {
			return value.TimeType
		}
		p.i--
		p.unsupported("timestamp without time zone")
	case "numeric", "decimal":
		if !p.is(tOp, "(") {
			p.unsupported("numeric without a precision, write numeric(12,2)")
		}
		mods := parens(p, p.integer)
		if len(mods) == 1 {
			mods = append(mods, 0)
		}
		if len(mods) != 2 || mods[0] < 1 || mods[0] > 1000 || mods[1] > mods[0] {
			panic(Errorf(CodeSyntax, "numeric precision and scale are out of range"))
		}
		return value.Type{Kind: value.Numeric, Mod: mods[1], Prec: mods[0]}
	}
	p.i--
	p.unsupported("type " + t.text)
	return value.Type{}
}

func (p *parser) integer() int {
	n, err := strconv.Atoi(p.peek().text)
	if err != nil || p.peek().kind != tNumber {
		p.unexpected()
	}
	p.i++
	return n
}
