package sql

import (
	"slices"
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
}

// Parse reads every statement in src.
func Parse(src string) ([]Statement, error) {
	out, _, err := ParseParams(src, nil)
	return out, err
}

// ParseParams reads src with $1, $2 ... replaced by params, and returns how many
// parameters the text mentions. Missing parameters read as NULL, which is enough
// to work out result types.
func ParseParams(src string, params []value.Value) (out []Statement, count int, err error) {
	toks, err := lex(src)
	if err != nil {
		return nil, 0, err
	}
	p := &parser{src: src, toks: toks, params: params}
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
			return out, p.maxParam, nil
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
	if t.Key == nil {
		panic(Errorf(CodeUnsupported, "table %q needs a PRIMARY KEY", t.Name))
	}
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
		return value.Decimal(mods[1])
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
	for {
		if p.word("union", "all") {
			q.Selects = append(q.Selects, p.selectBody())
			continue
		}
		if p.is(tWord, "union") || p.is(tWord, "except") || p.is(tWord, "intersect") {
			p.unsupported(strings.ToUpper(p.peek().text) + " (UNION ALL works)")
		}
		break
	}
	if p.word("order", "by") {
		q.OrderBy = list(p, func() OrderItem {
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
			for _, c := range parens(p, p.name) {
				f.On = and(f.On, &Binary{"=", &Column{Table: s.From[len(s.From)-1].Alias, Name: c}, &Column{Table: f.Alias, Name: c}})
			}
		} else {
			p.need("on")
			f.On = p.expression()
		}
		s.From = append(s.From, f)
	}
}

func and(a, b Expr) Expr {
	if a == nil {
		return b
	}
	return &Binary{"and", a, b}
}

const maxDepth = 200

func (p *parser) enter() {
	if p.depth++; p.depth > maxDepth {
		panic(Errorf("54001", "statement is nested too deeply"))
	}
}

func (p *parser) leave() { p.depth-- }

const maxChain = 1000

// link counts one more operator in a chain such as a + b + c. Chains parse in
// a loop but build a tree as deep as they are long, which later code recurses into.
func (p *parser) link(n *int) {
	if *n++; *n > maxChain {
		panic(Errorf("54001", "more than %d operators in a row", maxChain))
	}
}

func (p *parser) expression() Expr {
	p.enter()
	defer p.leave()
	x, n := p.conjunction(), 0
	for p.word("or") {
		p.link(&n)
		x = &Binary{"or", x, p.conjunction()}
	}
	return x
}

func (p *parser) conjunction() Expr {
	x, n := p.negation(), 0
	for p.word("and") {
		p.link(&n)
		x = &Binary{"and", x, p.negation()}
	}
	return x
}

func (p *parser) negation() Expr {
	if p.word("not") {
		p.enter()
		defer p.leave()
		return &Unary{"not", p.negation()}
	}
	return p.comparison()
}

func negate(x Expr, not bool) Expr {
	if not {
		return &Unary{"not", x}
	}
	return x
}

func (p *parser) comparison() Expr {
	x, n := p.predicate(), 0
	compared := false
	for {
		// Comparisons do not chain in Postgres: a < b = c is a syntax error.
		if t := p.peek(); !compared && t.kind == tOp && slices.Contains([]string{"=", "<>", "!=", "<", "<=", ">", ">="}, t.text) {
			p.i++
			if t.text == "!=" {
				t.text = "<>"
			}
			x = &Binary{t.text, x, p.predicate()}
			compared = true
			continue
		}
		if !p.word("is") {
			return x
		}
		p.link(&n)
		compared = false
		not := p.word("not")
		switch {
		case p.word("null"):
			x = &IsNull{x, not}
		case p.word("true"):
			x = negate(&Call{Name: "coalesce", Args: []Expr{x, boolean(false)}}, not)
		case p.word("false"):
			x = negate(&Call{Name: "coalesce", Args: []Expr{&Unary{"not", x}, boolean(false)}}, not)
		default:
			p.unsupported("IS " + strings.ToUpper(p.peek().text))
		}
	}
}

// predicate is IN, BETWEEN or LIKE, which bind tighter than comparisons.
func (p *parser) predicate() Expr {
	x := p.concat()
	not := p.is(tWord, "not") && p.toks[p.i+1].kind == tWord &&
		slices.Contains([]string{"in", "between", "like", "ilike"}, p.toks[p.i+1].text)
	if not {
		p.i++
	}
	switch {
	case p.word("in"):
		if p.is(tOp, "(") && p.toks[p.i+1].text == "select" {
			p.unsupported("IN (SELECT ...), use a JOIN")
		}
		return negate(&In{x, parens(p, p.expression)}, not)
	case p.word("between"):
		lo := p.concat()
		p.need("and")
		return negate(&Binary{"and", &Binary{">=", x, lo}, &Binary{"<=", x, p.concat()}}, not)
	case p.word("like"):
		return negate(&Like{x, p.concat(), false}, not)
	case p.word("ilike"):
		return negate(&Like{x, p.concat(), true}, not)
	}
	return x
}

// concat binds looser than + and -, so 'a' || 1 + 2 is 'a3'.
func (p *parser) concat() Expr {
	x, n := p.sum(), 0
	for p.op("||") {
		p.link(&n)
		x = &Binary{"||", x, p.sum()}
	}
	return x
}

func boolean(b bool) Expr { return &Literal{Value: value.OfBool(b), Type: value.BoolType} }

func (p *parser) sum() Expr {
	x, n := p.product(), 0
	for {
		t := p.peek()
		if t.kind != tOp || t.text != "+" && t.text != "-" {
			return x
		}
		p.i++
		p.link(&n)
		x = &Binary{t.text, x, p.product()}
	}
}

func (p *parser) product() Expr {
	x, n := p.unary(), 0
	for {
		t := p.peek()
		if t.kind != tOp || t.text != "*" && t.text != "/" && t.text != "%" {
			return x
		}
		p.i++
		p.link(&n)
		x = &Binary{t.text, x, p.unary()}
	}
}

func (p *parser) unary() Expr {
	p.enter()
	defer p.leave()
	if p.op("-") {
		// As in Postgres, :: binds tighter than the sign.
		if t := p.peek(); t.kind == tNumber && p.toks[p.i+1].text != "::" {
			t.text = "-" + t.text
			p.toks[p.i] = t
			return p.postfix()
		}
		return &Unary{"-", p.unary()}
	}
	if p.op("+") {
		return p.unary()
	}
	return p.postfix()
}

func (p *parser) postfix() Expr {
	x, n := p.primary(), 0
	for p.op("::") {
		p.link(&n)
		x = &Cast{x, p.typeName()}
	}
	return x
}

func number(t token) Expr {
	n, scale, ok := value.ParseDecimal(t.text)
	if !ok {
		panic(syntax(t.pos, "invalid number %q", t.text))
	}
	if !strings.ContainsAny(t.text, ".eE") && n.IsInt64() {
		typ := value.Int8
		if n.Int64() == int64(int32(n.Int64())) {
			typ = value.Int4
		}
		return &Literal{Value: value.OfInt(n.Int64()), Type: typ}
	}
	return &Literal{Value: value.OfBig(n), Type: value.Decimal(scale)}
}

func (p *parser) primary() Expr {
	t := p.next()
	switch t.kind {
	case tNumber:
		return number(t)
	case tString:
		return &Literal{Value: value.OfText(t.text), Type: value.TextType, Untyped: true}
	case tParam:
		n, err := strconv.Atoi(t.text)
		if err != nil || n < 1 || n > 65535 {
			panic(syntax(t.pos, "there is no parameter $%s", t.text))
		}
		p.maxParam = max(p.maxParam, n)
		lit := &Literal{Type: value.TextType, Untyped: true}
		if n <= len(p.params) {
			lit.Value = p.params[n-1]
		}
		return lit
	case tOp:
		if t.text == "(" {
			if p.is(tWord, "select") {
				p.unsupported("a subquery inside an expression, use a JOIN")
			}
			x := p.expression()
			p.needOp(")")
			return x
		}
	case tWord:
		switch t.text {
		case "null":
			return &Literal{Type: value.TextType, Untyped: true}
		case "true", "false":
			return boolean(t.text == "true")
		case "case":
			return p.caseExpr()
		case "cast":
			p.needOp("(")
			x := p.expression()
			p.need("as")
			c := &Cast{x, p.typeName()}
			p.needOp(")")
			return c
		case "extract":
			p.needOp("(")
			field := p.next().text
			p.need("from")
			x := p.expression()
			p.needOp(")")
			return &Call{Name: "extract", Args: []Expr{&Literal{Value: value.OfText(field), Type: value.TextType}, x}, Pos: t.pos + 1}
		case "timestamptz":
			if s := p.peek(); s.kind == tString {
				p.i++
				return &Cast{&Literal{Value: value.OfText(s.text), Type: value.TextType, Untyped: true}, value.TimeType}
			}
		case "exists", "array", "interval", "row":
			p.i--
			p.unsupported(strings.ToUpper(t.text))
		}
		if p.is(tOp, "(") && !reserved[t.text] {
			return p.call(t)
		}
	}
	p.i--
	c := &Column{Name: p.name(), Pos: t.pos + 1}
	if p.op(".") {
		c.Table, c.Name = c.Name, p.name()
	}
	return c
}

func (p *parser) caseExpr() Expr {
	c := &Case{}
	var subject Expr
	if !p.is(tWord, "when") {
		subject = p.expression()
	}
	for p.word("when") {
		cond := p.expression()
		if subject != nil {
			cond = &Binary{"=", subject, cond}
		}
		p.need("then")
		c.Whens = append(c.Whens, When{cond, p.expression()})
	}
	if len(c.Whens) == 0 {
		p.unexpected()
	}
	if p.word("else") {
		c.Else = p.expression()
	}
	p.need("end")
	return c
}

func (p *parser) call(name token) Expr {
	c := &Call{Name: name.text, Pos: name.pos + 1}
	p.needOp("(")
	if p.op("*") {
		c.Star = true
		p.needOp(")")
	} else if !p.op(")") {
		c.Distinct = p.word("distinct")
		c.Args = list(p, p.expression)
		p.needOp(")")
	}
	if p.is(tWord, "over") {
		p.unsupported("a window function")
	}
	if p.word("filter") {
		p.needOp("(")
		p.need("where")
		cond := p.expression()
		p.needOp(")")
		// agg(x) FILTER (WHERE c) is agg(CASE WHEN c THEN x END): NULLs are skipped.
		if c.Star {
			c.Star, c.Args = false, []Expr{&Literal{Value: value.OfInt(1), Type: value.Int4}}
		}
		if len(c.Args) != 1 {
			p.unsupported("FILTER on this call")
		}
		c.Args = []Expr{&Case{Whens: []When{{cond, c.Args[0]}}}}
	}
	return c
}
