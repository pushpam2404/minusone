package sql

import (
	"strconv"
	"strings"

	"github.com/pushpam2404/minusone/internal/value"
)

type parser struct {
	src      string
	toks     []token
	i        int
	params   []value.Value
	depth    int
	maxParam int
	uses     map[int][]*Literal // where each parameter appears
}

// Parse reads every statement in src.
func Parse(src string) ([]Statement, error) {
	out, _, err := ParseParams(src, nil)
	return out, err
}

// ParseParams reads src with $1, $2 ... replaced by params, and returns how many
// parameters the text mentions. Missing parameters read as NULL, which is enough
// to work out result types.
func ParseParams(src string, params []value.Value) ([]Statement, int, error) {
	out, p, err := parse(src, params)
	if err != nil {
		return nil, 0, err
	}
	return out, p.maxParam, nil
}

// ParseUses reads src and returns the places where each parameter is used.
// Planning the statement fills in what type every place wants.
func ParseUses(src string) ([]Statement, map[int][]*Literal, error) {
	out, p, err := parse(src, nil)
	if err != nil {
		return nil, nil, err
	}
	return out, p.uses, nil
}

func parse(src string, params []value.Value) (out []Statement, p *parser, err error) {
	toks, err := lex(src)
	if err != nil {
		return nil, nil, err
	}
	p = &parser{src: src, toks: toks, params: params, uses: map[int][]*Literal{}}
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(*Error)
			if !ok {
				panic(r)
			}
			out, err = nil, e
		}
	}()
	for {
		for p.op(";") {
		}
		if p.peek().kind == tEOF {
			return out, p, nil
		}
		out = append(out, p.statement())
		if p.peek().kind != tEOF && !p.op(";") {
			p.unexpected()
		}
	}
}

// ParseQuery reads a single query, as stored in the catalog.
func ParseQuery(src string) (*Query, error) {
	stmts, err := Parse(src)
	if err != nil {
		return nil, err
	}
	if q, ok := stmts[0].(*Query); ok && len(stmts) == 1 {
		return q, nil
	}
	return nil, Errorf(CodeSyntax, "expected one query")
}

func (p *parser) peek() token { return p.toks[p.i] }

func (p *parser) next() token {
	t := p.toks[p.i]
	if t.kind != tEOF {
		p.i++
	}
	return t
}

func (p *parser) unexpected() {
	t := p.peek()
	if t.kind == tEOF {
		panic(syntax(t.pos, "syntax error at end of input"))
	}
	end := len(p.src)
	if p.i+1 < len(p.toks) {
		end = p.toks[p.i+1].pos
	}
	panic(syntax(t.pos, "syntax error at or near %q", strings.TrimSpace(p.src[t.pos:end])))
}

func (p *parser) unsupported(what string) {
	e := Errorf(CodeUnsupported, "%s is not supported", what)
	e.Pos = p.peek().pos + 1
	panic(e)
}

func (p *parser) is(kind tokenKind, text string) bool {
	t := p.peek()
	return t.kind == kind && t.text == text
}

func (p *parser) op(text string) bool {
	if p.is(tOp, text) {
		p.i++
		return true
	}
	return false
}

// word consumes the given words if all of them come next.
func (p *parser) word(words ...string) bool {
	for k, w := range words {
		if p.i+k >= len(p.toks) || p.toks[p.i+k].kind != tWord || p.toks[p.i+k].text != w {
			return false
		}
	}
	p.i += len(words)
	return true
}

func (p *parser) needOp(text string) {
	if !p.op(text) {
		p.unexpected()
	}
}

func (p *parser) need(words ...string) {
	if !p.word(words...) {
		p.unexpected()
	}
}

var reserved = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`all and as asc between by case cast create cross desc distinct else end
		except false fetch for from full group having in inner intersect into is join left like ilike limit
		natural not null offset on or order right select set table then true union using values when where with window`) {
		reserved[w] = true
	}
}

func (p *parser) name() string {
	t := p.peek()
	if t.kind == tQuoted || t.kind == tWord && !reserved[t.text] {
		p.i++
		return t.text
	}
	p.unexpected()
	return ""
}

// relation reads a table name. The public schema is the only one.
func (p *parser) relation() string {
	n := p.name()
	if p.op(".") {
		if n != "public" {
			panic(Errorf(CodeNoTable, "schema %q does not exist", n))
		}
		return p.name()
	}
	return n
}

func list[T any](p *parser, item func() T) []T {
	out := []T{item()}
	for p.op(",") {
		out = append(out, item())
	}
	return out
}

func parens[T any](p *parser, item func() T) []T {
	p.needOp("(")
	out := list(p, item)
	p.needOp(")")
	return out
}

func (p *parser) statement() Statement {
	switch {
	case p.is(tWord, "select") || p.is(tWord, "with"):
		return p.query()
	case p.word("create", "table"):
		return p.createTable()
	case p.word("create", "materialized", "view") || p.word("create", "view"):
		v := &CreateView{Name: p.relation()}
		p.need("as")
		from := p.peek().pos
		v.Query = p.query()
		v.Text = strings.TrimSpace(p.src[from:p.peek().pos])
		return v
	case p.word("drop"):
		d := &Drop{}
		if p.word("materialized", "view") || p.word("view") {
			d.View = true
		} else {
			p.need("table")
		}
		d.IfExists = p.word("if", "exists")
		d.Name = p.relation()
		return d
	case p.word("insert", "into"):
		s := &Insert{Table: p.relation()}
		if p.is(tOp, "(") {
			s.Columns = parens(p, p.name)
		}
		if !p.word("values") {
			p.unsupported("INSERT without VALUES")
		}
		s.Rows = list(p, func() []Expr { return parens(p, p.expression) })
		return s
	case p.word("update"):
		s := &Update{Table: p.relation()}
		p.need("set")
		s.Set = list(p, func() Assignment {
			a := Assignment{Column: p.name()}
			p.needOp("=")
			a.Value = p.expression()
			return a
		})
		if p.word("where") {
			s.Where = p.expression()
		}
		return s
	case p.word("delete", "from"):
		s := &Delete{Table: p.relation()}
		if p.word("where") {
			s.Where = p.expression()
		}
		return s
	case p.word("begin"), p.word("start", "transaction"):
		p.skipStatement()
		return &Begin{}
	case p.word("commit"), p.word("end"):
		p.skipStatement()
		return &Commit{}
	case p.word("rollback"), p.word("abort"):
		p.skipStatement()
		return &Rollback{}
	case p.word("set"), p.word("reset"), p.word("discard"), p.word("deallocate"):
		p.skipStatement()
		return &Set{}
	case p.word("show"):
		s := &Show{}
		for t := p.peek(); t.kind == tWord; t = p.peek() {
			s.What = strings.TrimSpace(s.What + " " + p.next().text)
		}
		return s
	case p.word("explain"):
		return &Explain{Query: p.query()}
	case p.word("subscribe"):
		p.word("to")
		return &Subscribe{Name: p.relation()}
	}
	p.unexpected()
	return nil
}

func (p *parser) skipStatement() {
	for p.peek().kind != tEOF && !p.is(tOp, ";") {
		p.i++
	}
}

func (p *parser) createTable() Statement {
	t := &CreateTable{Name: p.relation()}
	parens(p, func() struct{} {
		if p.word("primary", "key") {
			if t.Key != nil {
				panic(Errorf(CodeSyntax, "multiple primary keys for table %q", t.Name))
			}
			t.Key = parens(p, p.name)
			return struct{}{}
		}
		c := ColumnDef{Name: p.name(), Type: p.typeName()}
		for {
			switch {
			case p.word("primary", "key"):
				if t.Key != nil {
					panic(Errorf(CodeSyntax, "multiple primary keys for table %q", t.Name))
				}
				t.Key = []string{c.Name}
			case p.word("not", "null"):
				c.NotNull = true
			case p.word("null"):
			case p.is(tWord, "default"), p.is(tWord, "references"), p.is(tWord, "check"), p.is(tWord, "unique"):
				p.unsupported(strings.ToUpper(p.peek().text) + " on a column")
			default:
				t.Columns = append(t.Columns, c)
				return struct{}{}
			}
		}
	})
	return t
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

func (p *parser) query() *Query {
	p.enter()
	defer p.leave()
	q := &Query{}
	if p.word("with") {
		q.With = list(p, func() CTE {
			c := CTE{Name: p.name()}
			p.need("as")
			p.needOp("(")
			c.Query = p.query()
			p.needOp(")")
			return c
		})
	}
	q.Selects = append(q.Selects, p.selectBody())
	for n := 0; p.word("union"); {
		p.link(&n)
		all := p.word("all")
		q.Selects = append(q.Selects, p.selectBody())
		if !all {
			// a UNION b is SELECT DISTINCT * FROM (a UNION ALL b).
			both := FromItem{Sub: &Query{Selects: q.Selects}, Alias: "union"}
			q.Selects = []*Select{{Distinct: true, Items: []SelectItem{{}}, From: []FromItem{both}}}
		}
	}
	if p.is(tWord, "except") || p.is(tWord, "intersect") {
		p.unsupported(strings.ToUpper(p.peek().text))
	}
	if p.word("order", "by") {
		q.OrderBy = p.orderList()
	}
	for {
		switch {
		case q.Limit == nil && p.word("limit"):
			if !p.word("all") {
				q.Limit = p.expression()
			}
		case q.Offset == nil && p.word("offset"):
			q.Offset = p.expression()
		default:
			return q
		}
	}
}

func (p *parser) orderList() []OrderItem {
	return list(p, func() OrderItem {
		o := OrderItem{Expr: p.expression()}
		if p.word("desc") {
			o.Desc, o.NullsFirst = true, true
		} else {
			p.word("asc")
		}
		if p.word("nulls", "first") {
			o.NullsFirst = true
		} else if p.word("nulls", "last") {
			o.NullsFirst = false
		}
		return o
	})
}

func (p *parser) selectBody() *Select {
	p.need("select")
	s := &Select{Distinct: p.word("distinct")}
	if s.Distinct && p.is(tWord, "on") {
		p.unsupported("DISTINCT ON")
	}
	s.Items = list(p, p.selectItem)
	if p.word("from") {
		s.From = append(s.From, p.fromItem())
		p.joins(s)
	}
	if p.word("where") {
		s.Where = p.expression()
	}
	if p.word("group", "by") {
		s.GroupBy = list(p, p.expression)
	}
	if p.word("having") {
		s.Having = p.expression()
	}
	if p.is(tWord, "window") {
		p.unsupported("WINDOW")
	}
	return s
}

func (p *parser) selectItem() SelectItem {
	if p.op("*") {
		return SelectItem{}
	}
	if t := p.peek(); (t.kind == tWord || t.kind == tQuoted) && p.i+2 < len(p.toks) &&
		p.toks[p.i+1] == (token{tOp, ".", p.toks[p.i+1].pos}) && p.toks[p.i+2].text == "*" && p.toks[p.i+2].kind == tOp {
		p.i += 3
		return SelectItem{Table: t.text}
	}
	it := SelectItem{Expr: p.expression()}
	if p.word("as") {
		t := p.next()
		if t.kind != tWord && t.kind != tQuoted {
			p.i--
			p.unexpected()
		}
		it.Alias = t.text
	} else if t := p.peek(); t.kind == tQuoted || t.kind == tWord && !reserved[t.text] {
		it.Alias = p.name()
	}
	return it
}

func (p *parser) fromItem() FromItem {
	var f FromItem
	if p.op("(") {
		f.Sub = p.query()
		p.needOp(")")
	} else {
		f.Table = p.relation()
		f.Alias = f.Table
	}
	if p.word("as") {
		f.Alias = p.name()
	} else if t := p.peek(); t.kind == tQuoted || t.kind == tWord && !reserved[t.text] {
		f.Alias = p.name()
	}
	if f.Alias == "" {
		panic(Errorf(CodeSyntax, "subquery in FROM must have an alias"))
	}
	return f
}

func (p *parser) joins(s *Select) {
	for {
		switch {
		case p.op(","), p.word("cross", "join"):
			s.From = append(s.From, p.fromItem())
			continue
		case p.is(tWord, "right"), p.is(tWord, "full"), p.is(tWord, "natural"):
			p.unsupported(strings.ToUpper(p.peek().text) + " JOIN")
		}
		left := p.word("left", "outer", "join") || p.word("left", "join")
		if !left && !p.word("inner", "join") && !p.word("join") {
			return
		}
		f := p.fromItem()
		f.Left = left
		if p.word("using") {
			f.Using = parens(p, p.name)
		} else {
			p.need("on")
			f.On = p.expression()
		}
		s.From = append(s.From, f)
	}
}
