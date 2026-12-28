package sql

func (p *parser) window() *Window {
	p.needOp("(")
	w := &Window{}
	if t := p.peek(); p.word("partition", "by") {
		w.Partition = list(p, p.expression)
	} else if t.kind == tQuoted || t.kind == tWord && !reserved[t.text] && !p.frameAhead() {
		w.Name = p.name()
		p.windows = append(p.windows, w)
	}
	if p.word("order", "by") {
		w.OrderBy = p.orderList()
	}
	if p.frameAhead() {
		w.Frame = p.frame()
	}
	p.needOp(")")
	return w
}

func (p *parser) frameAhead() bool {
	return p.is(tWord, "rows") || p.is(tWord, "range") || p.is(tWord, "groups")
}

func (p *parser) frame() *Frame {
	f := &Frame{Mode: p.next().text}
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
	if p.is(tWord, "exclude") {
		p.unsupported("EXCLUDE in a frame")
	}
	return f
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

// nameWindows fills in the windows read since the given one that refer to the
// WINDOW clause of s.
func (p *parser) nameWindows(since int, s *Select) {
	for _, w := range p.windows[since:] {
		base := s.Windows[w.Name]
		if base == nil {
			panic(Errorf("42704", "window %q does not exist", w.Name))
		}
		if w.Whole {
			*w = *base
			continue
		}
		if len(base.OrderBy) > 0 && len(w.OrderBy) > 0 {
			panic(Errorf("42P20", "cannot override ORDER BY clause of window %q", w.Name))
		}
		if base.Frame != nil {
			panic(Errorf("42P20", "cannot copy window %q because it has a frame clause", w.Name))
		}
		w.Partition = base.Partition
		if len(base.OrderBy) > 0 {
			w.OrderBy = base.OrderBy
		}
	}
	p.windows = p.windows[:since]
}
