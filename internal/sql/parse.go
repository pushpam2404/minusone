package sql

import (
	"strings"
	"time"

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
	kept     bool               // inside a view, where now() has no fixed answer
	clock    int64              // now, in microseconds
	windows  []*Window          // those that name another one, until it is known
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

// ParseExpr reads one expression, as stored for a CHECK.
func ParseExpr(src string) (Expr, error) { return parseExpr(src, true) }

// ParseExprNow reads a column default. now() becomes the current time.
func ParseExprNow(src string) (Expr, error) { return parseExpr(src, false) }

func parseExpr(src string, kept bool) (x Expr, err error) {
	p, err := newParser(src, nil)
	if err != nil {
		return nil, err
	}
	p.kept = kept
	defer recoverError(&err)
	x = p.expression()
	if p.peek().kind != tEOF {
		p.unexpected()
	}
	return x, nil
}

// recoverError turns the panic of a parser into an error.
func recoverError(err *error) {
	if r := recover(); r != nil {
		e, ok := r.(*Error)
		if !ok {
			panic(r)
		}
		*err = e
	}
}

func newParser(src string, params []value.Value) (*parser, error) {
	toks, err := lex(src)
	if err != nil {
		return nil, err
	}
	return &parser{src: src, toks: toks, params: params, uses: map[int][]*Literal{}, clock: time.Now().UnixMicro()}, nil
}

func parse(src string, params []value.Value) (out []Statement, p *parser, err error) {
	p, err = newParser(src, params)
	if err != nil {
		return nil, nil, err
	}
	defer recoverError(&err)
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
	for _, w := range strings.Fields(`all and as asc between by case cast check constraint create cross default desc distinct else end
		except false fetch for from full group foreign having in inner intersect into is join left like ilike limit
		natural not null offset on or order primary references returning right select set table then true union unique using values when where with window`) {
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
	case p.startsQuery(p.i) || p.is(tOp, "("):
		return p.query()
	case p.word("create", "table"):
		return p.createTable()
	case p.word("alter", "table"):
		return p.alterTable()
	case p.word("create", "materialized", "view") || p.word("create", "view"):
		v := &CreateView{Name: p.relation()}
		p.need("as")
		p.kept = true
		v.Text = p.source(func() { v.Query = p.query() })
		p.kept = false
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
		return p.insert()
	case p.word("update"):
		s := &Update{Table: p.relation()}
		p.need("set")
		s.Set = p.assignments()
		if p.word("where") {
			s.Where = p.expression()
		}
		s.Returning = p.returning()
		return s
	case p.word("delete", "from"):
		s := &Delete{Table: p.relation()}
		if p.word("where") {
			s.Where = p.expression()
		}
		s.Returning = p.returning()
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
		p.kept = true
		defer func() { p.kept = false }()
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
