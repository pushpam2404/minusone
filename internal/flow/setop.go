package flow

// SetOp is EXCEPT and INTERSECT. State: row -> copies on the left and the right.
type SetOp struct {
	L, R   Node
	Except bool
	All    bool
	Op     uint16
}

func (o *SetOp) copies(l, r int64) int64 {
	if !o.All {
		return int64(b2i(l > 0 && (r > 0) != o.Except))
	}
	if o.Except {
		return max(l-r, 0)
	}
	return min(l, r)
}

func (o *SetOp) Step(ctx *Ctx) (Delta, error) {
	var out Delta
	for i, in := range []Node{o.L, o.R} {
		d, err := in.Step(ctx)
		if err != nil {
			return out, err
		}
		out.Errs = append(out.Errs, d.Errs...)
		for _, c := range consolidate(d.Rows) {
			key := opPrefix(ctx, o.Op, 0) + c.key
			b, _, err := ctx.Tx.Get(key)
			if err != nil {
				return out, err
			}
			l, r := pairOf(b)
			before := o.copies(l, r)
			if i == 0 {
				l += c.N
			} else {
				r += c.N
			}
			out.add(c.Row, o.copies(l, r)-before)
			if l == 0 && r == 0 {
				ctx.Tx.Delete(key)
			} else {
				ctx.Tx.Put(key, putPair(l, r))
			}
		}
	}
	out.Rows = Net(out.Rows)
	return out, nil
}

func (o *SetOp) Describe() (string, []Node) {
	s := map[bool]string{true: "Except", false: "Intersect"}[o.Except]
	if o.All {
		s += " all"
	}
	return s, []Node{o.L, o.R}
}
