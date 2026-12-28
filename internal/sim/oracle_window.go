package sim

import (
	"math/big"
	"slices"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// window works out every function for every row from scratch.
func window(out *bag, n *flow.Window, in []value.Row) error {
	var args []flow.Expr
	for _, f := range n.Fns {
		args = append(args, f.Args...)
	}
	parts, err := partitions(out, in, n.By, n.Keys, args)
	if err != nil {
		return err
	}
	for _, all := range parts {
		for i, e := range all {
			row := slices.Clone(e.row)
			for _, f := range n.Fns {
				v, err := windowValue(n, f, all, i)
				if err != nil {
					return err
				}
				row = append(row, v)
			}
			out.rows = append(out.rows, row)
		}
	}
	return nil
}

func windowValue(n *flow.Window, f flow.WindowFn, all []entry, i int) (value.Value, error) {
	arg := func(at, k int) (value.Value, error) { return f.Args[k].Eval(all[at].row) }
	smaller, distinct, lastPeer := 0, 0, i
	for j := range all {
		switch c := before(n.Keys, all[j], all[i]); {
		case c < 0:
			smaller++
			if j == 0 || before(n.Keys, all[j-1], all[j]) != 0 {
				distinct++
			}
		case c == 0:
			lastPeer = j
		}
	}
	var frame []int
	for j := range all {
		inside, err := inFrame(n, f.Frame, all, i, j, lastPeer)
		if err != nil {
			return value.Value{}, err
		}
		if inside {
			frame = append(frame, j)
		}
	}
	switch f.Fn {
	case "row_number":
		return value.OfInt(int64(i + 1)), nil
	case "rank":
		return value.OfInt(int64(smaller + 1)), nil
	case "dense_rank":
		return value.OfInt(int64(distinct + 1)), nil
	case "lag", "lead":
		by, err := arg(i, 1)
		if err != nil || by.IsNull() {
			return value.Value{}, err
		}
		at := i + int(by.I)*(1-2*b2i(f.Fn == "lag"))
		if at < 0 || at >= len(all) {
			return arg(i, 2)
		}
		return arg(at, 0)
	case "first_value", "last_value":
		if len(frame) == 0 {
			return value.Value{}, nil
		}
		if f.Fn == "first_value" {
			return arg(frame[0], 0)
		}
		return arg(frame[len(frame)-1], 0)
	}
	var vals []value.Value
	for _, j := range frame {
		v := value.OfBool(true)
		if f.Agg.Arg.Eval != nil {
			var err error
			if v, err = arg(j, 0); err != nil {
				return v, err
			}
		}
		if !v.IsNull() {
			vals = append(vals, v)
		}
	}
	return fold(f.Agg, vals), nil
}

// inFrame says whether row j belongs to the frame of row i.
func inFrame(n *flow.Window, f *sql.Frame, all []entry, i, j, lastPeer int) (bool, error) {
	if f == nil {
		return j <= lastPeer, nil
	}
	if f.Mode == "rows" {
		return j-i >= f.From && j-i <= f.To, nil
	}
	side := before(n.Keys, all[j], all[i])
	if f.Mode == "groups" {
		groups := 0
		for k := min(i, j) + 1; k <= max(i, j); k++ {
			groups += b2i(before(n.Keys, all[k-1], all[k]) != 0)
		}
		if side < 0 {
			groups = -groups
		}
		return groups >= f.From && groups <= f.To, nil
	}
	// Inside a bound when unbounded, when a tie counts, or by distance.
	var distance *big.Rat
	if len(n.Keys) == 1 {
		x, y := all[i].by[0], all[j].by[0]
		if !x.IsNull() && !y.IsNull() {
			distance = new(big.Rat).Sub(rat(y, n.Keys[0].Expr.Type), rat(x, n.Keys[0].Expr.Type))
			if n.Keys[0].Desc {
				distance.Neg(distance)
			}
		}
	}
	within := func(by, sign int) bool {
		switch {
		case by*sign == sql.Unbounded:
			return true
		case by == 0:
			return side*sign <= 0
		case all[i].by[0].IsNull():
			return side*sign <= 0
		case distance == nil: // j is NULL and i is not
			return side*sign < 0
		}
		return distance.Cmp(big.NewRat(int64(by), 1))*sign <= 0
	}
	return within(f.From, -1) && within(f.To, 1), nil
}

func rat(v value.Value, t value.Type) *big.Rat {
	if v.Kind == value.Int {
		return big.NewRat(v.I, 1)
	}
	if v.Kind != value.Numeric {
		return new(big.Rat)
	}
	return new(big.Rat).SetFrac(v.N, value.Pow10(t.Mod))
}

