package flow

import (
	"encoding/binary"
	"fmt"

	"github.com/pushpam2404/minusone/internal/value"
)

// SortKey orders rows by one expression.
type SortKey struct {
	Expr       Expr
	Desc       bool
	NullsFirst bool
}

// SortBytes encodes a row's position. Ties are broken by the row itself, so an
// order is always total.
func SortBytes(keys []SortKey, row value.Row) (string, error) {
	var b []byte
	for _, k := range keys {
		v, err := k.Expr.Eval(row)
		if err != nil {
			return "", err
		}
		switch {
		case v.IsNull() && k.NullsFirst:
			b = append(b, 0)
		case v.IsNull():
			b = append(b, 2)
		case k.Desc:
			b = value.AppendDesc(append(b, 1), v)
		default:
			b = value.Append(append(b, 1), v)
		}
	}
	return string(value.AppendRow(b, row)), nil
}

// TopK is ORDER BY with LIMIT. State: sort key -> (copies, row), so the first
// entries are the answer.
type TopK struct {
	In            Node
	Keys          []SortKey
	Limit, Offset int64  // Limit < 0 means no limit
	By            []Expr // the limit holds for each value of these on its own
	Op            uint16
}

func (o *TopK) window(ctx *Ctx, prefix string) ([]Change, error) {
	var out []Change
	skip, left := o.Offset, o.Limit
	for e, err := range ctx.Tx.Scan(prefix) {
		if err != nil {
			return nil, err
		}
		if left == 0 {
			break
		}
		n, w := binary.Varint(e.Val)
		cut := min(skip, n)
		skip, n = skip-cut, n-cut
		if left > 0 {
			n = min(n, left)
			left -= n
		}
		if n > 0 {
			row, err := value.DecodeRow(string(e.Val[w:]))
			if err != nil {
				return nil, err
			}
			out = append(out, Change{row, n})
		}
	}
	return out, nil
}

func (o *TopK) Step(ctx *Ctx) (Delta, error) {
	in, err := o.In.Step(ctx)
	if err != nil {
		return in, err
	}
	out := Delta{Errs: in.Errs}
	parts := map[string][]keyed{}
	var order []string
	for _, c := range consolidate(in.Rows) {
		by, err := evalAll(o.By, c.Row)
		if err != nil {
			return out, err // these are plain columns
		}
		k := value.Key(by)
		if parts[k] == nil {
			order = append(order, k)
		}
		parts[k] = append(parts[k], c)
	}
	for _, k := range order {
		if err := o.step(ctx, &out, opPrefix(ctx, o.Op, 0)+k, parts[k]); err != nil {
			return out, err
		}
	}
	return out, nil
}

func (o *TopK) step(ctx *Ctx, out *Delta, prefix string, in []keyed) error {
	before, err := o.window(ctx, prefix)
	if err != nil {
		return err
	}
	for _, c := range in {
		sortKey, err := SortBytes(o.Keys, c.Row)
		if err != nil {
			if err := out.fail(err, c.N); err != nil {
				return err
			}
			continue
		}
		if err := bumpRow(ctx.Tx, prefix+sortKey, c); err != nil {
			return err
		}
	}
	after, err := o.window(ctx, prefix)
	if err != nil {
		return err
	}
	for _, c := range before {
		after = append(after, Change{c.Row, -c.N})
	}
	out.Rows = append(out.Rows, Net(after)...)
	return nil
}

func (o *TopK) Describe() (string, []Node) {
	keys := make([]Expr, len(o.Keys))
	for i, k := range o.Keys {
		keys[i] = k.Expr
		if k.Desc {
			keys[i].Text += " desc"
		}
	}
	s := fmt.Sprintf("Top %d", o.Limit)
	if o.Limit < 0 {
		s = "All"
	}
	if o.Offset > 0 {
		s += fmt.Sprintf(" after %d", o.Offset)
	}
	s += " by " + texts(keys)
	if len(o.By) > 0 {
		s += " for each " + texts(o.By)
	}
	return s, []Node{o.In}
}
