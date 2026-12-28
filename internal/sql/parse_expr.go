package sql

import (
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/pushpam2404/minusone/internal/value"
)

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
		if p.is(tOp, "(") && p.startsQuery(p.i+1) {
			return negate(&In{X: x, Sub: p.subquery()}, not)
		}
		return negate(&In{X: x, List: parens(p, p.expression)}, not)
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
	// The sign is not part of the number: 2147483648 is a bigint, and so is its
	// negative.
	if !strings.ContainsAny(t.text, ".eE") && n.IsInt64() && n.Int64() != math.MinInt64 {
		typ := value.Int8
		if i := n.Int64(); i > math.MinInt32 && i <= math.MaxInt32 {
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
		p.uses[n] = append(p.uses[n], lit)
		return lit
	case tOp:
		if t.text == "(" {
			if p.startsQuery(p.i) {
				p.i--
				return &Scalar{p.subquery()}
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
		case "exists":
			if p.is(tOp, "(") {
				return &Exists{p.subquery()}
			}
		case "array", "interval", "row":
			p.i--
			p.unsupported(strings.ToUpper(t.text))
		}
		if p.is(tOp, "(") && (!reserved[t.text] || t.text == "left" || t.text == "right") {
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

func (p *parser) startsQuery(at int) bool {
	t := p.toks[at]
	return t.kind == tWord && (t.text == "select" || t.text == "with")
}

func (p *parser) subquery() *Query {
	p.needOp("(")
	q := p.query()
	p.needOp(")")
	return q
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
		if c.Name == "substring" && len(c.Args) == 1 && p.word("from") {
			c.Args = append(c.Args, p.expression())
			if p.word("for") {
				c.Args = append(c.Args, p.expression())
			}
		}
		p.needOp(")")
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
	if p.word("over") {
		c.Over = p.window()
	}
	return c
}

func (p *parser) window() *Window {
	if !p.is(tOp, "(") {
		p.unsupported("a named window, write it out after OVER")
	}
	p.needOp("(")
	w := &Window{}
	if p.word("partition", "by") {
		w.Partition = list(p, p.expression)
	}
	if p.word("order", "by") {
		w.OrderBy = p.orderList()
	}
	if p.is(tWord, "range") || p.is(tWord, "groups") {
		p.unsupported("a " + strings.ToUpper(p.peek().text) + " frame, ROWS works")
	}
	if p.word("rows") {
		f := &Frame{}
		if p.word("between") {
			f.From = p.bound()
			p.need("and")
			f.To = p.bound()
		} else {
			f.From = p.bound()
		}
		if f.From > f.To || f.From == Unbounded || f.To == -Unbounded {
			panic(Errorf("42P20", "the frame ends before it starts"))
		}
		w.Frame = f
	}
	p.needOp(")")
	return w
}

// bound reads one end of a frame as an offset from the current row.
func (p *parser) bound() int {
	if p.word("current", "row") {
		return 0
	}
	n := Unbounded
	if !p.word("unbounded") {
		n = min(p.integer(), Unbounded)
	}
	if p.word("preceding") {
		return -n
	}
	p.need("following")
	return n
}
