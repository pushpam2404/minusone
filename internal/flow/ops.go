package flow

import (
	"iter"
	"math"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/value"
)

// Reader is a snapshot or a transaction.
type Reader interface {
	Get(key string) ([]byte, bool, error)
	Scan(prefix string) iter.Seq2[kv.Entry, error]
}

// Source passes on the change of a table or view.
type Source struct {
	Rel     uint32
	Name    string
	Counted bool // stored as row -> copies
	// Prefix narrows a one-off scan to keys that start with these bytes.
	Prefix string
}

func (s *Source) Step(ctx *Ctx) (Delta, error) {
	if !ctx.Init || ctx.Load {
		// Two readers of one relation must not append to the same array.
		in := ctx.In[s.Rel]
		return Delta{slices.Clip(in.Rows), slices.Clip(in.Errs)}, nil
	}
	return s.stored(ctx.Tx)
}

// stored reads the whole relation as one big insert.
func (s *Source) stored(r Reader) (Delta, error) {
	var all Delta
	err := s.chunks(r, math.MaxInt, func(d Delta) error {
		all = d
		return nil
	})
	return all, err
}

// chunks reads the relation as inserts of at most size rows.
func (s *Source) chunks(r Reader, size int, yield func(Delta) error) error {
	var d Delta
	base := TablePrefix(s.Rel)
	if s.Counted {
		base = ViewPrefix(s.Rel)
	}
	for e, err := range r.Scan(base + s.Prefix) {
		if err != nil {
			return err
		}
		n, text := int64(1), ""
		if s.Counted {
			n, text = count(e.Val), e.Key[len(base):]
		} else {
			text = string(e.Val)
		}
		row, err := value.DecodeRow(text)
		if err != nil {
			return err
		}
		if len(d.Rows) == size {
			if err := yield(d); err != nil {
				return err
			}
			d = Delta{}
		}
		d.Rows = append(d.Rows, Change{row, n})
	}
	if s.Counted {
		for e, err := range r.Scan(ErrPrefix(s.Rel)) {
			if err != nil {
				return err
			}
			d.Errs = append(d.Errs, ErrChange{errorFromKey(e.Key), count(e.Val)})
		}
	}
	return yield(d)
}
func (s *Source) Describe() (string, []Node) {
	if s.Prefix != "" {
		return "Seek " + s.Name, nil
	}
	return "Read " + s.Name, nil
}

// Single is SELECT without FROM: one empty row, once.
type Single struct{}

func (Single) Step(ctx *Ctx) (Delta, error) {
	var d Delta
	if ctx.Init {
		d.add(value.Row{}, 1)
	}
	return d, nil
}
func (Single) Describe() (string, []Node) { return "One row", nil }

// Filter keeps rows for which Cond is true.
type Filter struct {
	In   Node
	Cond Expr
}

func (f *Filter) Step(ctx *Ctx) (Delta, error) {
	in, err := f.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs}
	for _, c := range in.Rows {
		v, err := f.Cond.Eval(c.Row)
		if err != nil {
			if err := out.fail(err, c.N); err != nil {
				return out, err
			}
		} else if v.True() {
			out.Rows = append(out.Rows, c)
		}
	}
	return out, nil
}
func (f *Filter) Describe() (string, []Node) { return "Filter " + f.Cond.Text, []Node{f.In} }

// Project computes new columns.
type Project struct {
	In    Node
	Exprs []Expr
}

func evalAll(exprs []Expr, in value.Row) (value.Row, error) {
	row := make(value.Row, len(exprs))
	for i, e := range exprs {
		v, err := e.Eval(in)
		if err != nil {
			return nil, err
		}
		row[i] = v
	}
	return row, nil
}

func (p *Project) Step(ctx *Ctx) (Delta, error) {
	in, err := p.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs, Rows: make([]Change, 0, len(in.Rows))}
	for _, c := range in.Rows {
		row, err := evalAll(p.Exprs, c.Row)
		if err != nil {
			if err := out.fail(err, c.N); err != nil {
				return out, err
			}
			continue
		}
		out.add(row, c.N)
	}
	return out, nil
}

func texts(exprs []Expr) string {
	s := make([]string, len(exprs))
	for i, e := range exprs {
		s[i] = e.Text
	}
	return strings.Join(s, ", ")
}

func (p *Project) Describe() (string, []Node) { return "Compute " + texts(p.Exprs), []Node{p.In} }

// Union is UNION ALL.
type Union struct{ In []Node }

func (u *Union) Step(ctx *Ctx) (Delta, error) {
	var out Delta
	for _, n := range u.In {
		d, err := n.Step(ctx)
		if err != nil {
			return out, err
		}
		out.Rows = append(out.Rows, d.Rows...)
		out.Errs = append(out.Errs, d.Errs...)
	}
	return out, nil
}
func (u *Union) Describe() (string, []Node) { return "Append", u.In }

// Distinct counts copies and lets one through. State: row -> copies.
type Distinct struct {
	In Node
	Op uint16
}

func (o *Distinct) Step(ctx *Ctx) (Delta, error) {
	in, err := o.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs}
	prefix := opPrefix(ctx, o.Op, 0)
	for _, c := range consolidate(in.Rows) {
		before, after, err := bump(ctx.Tx, prefix+c.key, c.N)
		if err != nil {
			return out, err
		}
		if before == 0 {
			out.add(c.Row, 1)
		} else if after == 0 {
			out.add(c.Row, -1)
		}
	}
	return out, nil
}
func (o *Distinct) Describe() (string, []Node) { return "Distinct", []Node{o.In} }
