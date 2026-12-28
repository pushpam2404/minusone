package sql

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
	q.Selects = p.combined()
	if p.word("order", "by") {
		named := len(p.windows)
		q.OrderBy = p.orderList()
		p.nameWindows(named, q.Selects[0])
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

// combined reads SELECTs joined by UNION, EXCEPT and INTERSECT. What it returns
// is put together with UNION ALL; the other operators become a SELECT over the
// pair they combine.
func (p *parser) combined() []*Select {
	out := p.intersected()
	for n := 0; ; {
		var op string
		switch {
		case p.word("union"):
			op = "union"
		case p.word("except"):
			op = "except"
		default:
			return out
		}
		p.link(&n)
		all := p.duplicates()
		right := p.intersected()
		if op == "except" {
			out = []*Select{over(&Query{Op: op, All: all, Selects: []*Select{single(out), single(right)}})}
			continue
		}
		if out = append(out, right...); !all {
			// a UNION b is SELECT DISTINCT * FROM (a UNION ALL b).
			s := over(&Query{Selects: out})
			s.Distinct = true
			out = []*Select{s}
		}
	}
}

func (p *parser) intersected() []*Select {
	out := p.operand()
	for n := 0; p.word("intersect"); {
		p.link(&n)
		all := p.duplicates()
		out = []*Select{over(&Query{Op: "intersect", All: all, Selects: []*Select{single(out), single(p.operand())}})}
	}
	return out
}

func (p *parser) duplicates() (all bool) {
	all = p.word("all")
	if !all {
		p.word("distinct")
	}
	return all
}

func (p *parser) operand() []*Select {
	if !p.op("(") {
		return []*Select{p.selectBody()}
	}
	q := p.query()
	p.needOp(")")
	if len(q.With) == 0 && len(q.OrderBy) == 0 && q.Limit == nil && q.Offset == nil {
		return q.Selects
	}
	return []*Select{over(q)}
}

func over(q *Query) *Select {
	return &Select{Items: []SelectItem{{}}, From: []FromItem{{Sub: q, Alias: "union"}}}
}

func single(s []*Select) *Select {
	if len(s) == 1 {
		return s[0]
	}
	return over(&Query{Selects: s})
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
	named := len(p.windows)
	s := &Select{}
	if p.word("distinct", "on") {
		s.DistinctOn = parens(p, p.expression)
	} else if s.Distinct = p.word("distinct"); !s.Distinct {
		p.word("all")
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
	if p.word("window") {
		s.Windows = map[string]*Window{}
		list(p, func() struct{} {
			name := p.name()
			p.need("as")
			from := len(p.windows)
			w := p.window()
			p.nameWindows(from, s)
			if s.Windows[name] != nil {
				panic(Errorf("42P20", "window %q is already defined", name))
			}
			s.Windows[name] = w
			return struct{}{}
		})
	}
	p.nameWindows(named, s)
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
		if p.op(",") || p.word("cross", "join") {
			s.From = append(s.From, p.fromItem())
			continue
		}
		var f FromItem
		natural, start := p.word("natural"), p.i
		switch {
		case p.word("left"):
			f.Left = true
		case p.word("right"):
			f.Right = true
		case p.word("full"):
			f.Left, f.Right = true, true
		default:
			p.word("inner")
		}
		if f.Left || f.Right {
			p.word("outer")
		}
		if !p.word("join") {
			if natural || p.i != start {
				p.unexpected()
			}
			return
		}
		item := p.fromItem()
		item.Left, item.Right, item.Natural = f.Left, f.Right, natural
		switch {
		case natural:
		case p.word("using"):
			item.Using = parens(p, p.name)
		default:
			p.need("on")
			item.On = p.expression()
		}
		s.From = append(s.From, item)
	}
}
