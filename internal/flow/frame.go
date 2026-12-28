package flow

import (
	"math/big"
	"slices"
	"sort"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// ties is the run of ties a row belongs to: positions start to end, and how
// many groups come before it.
type ties struct{ start, end, nth int }

func peers(rows []WindowRow) []ties {
	out := make([]ties, len(rows))
	for i := 0; i < len(rows); {
		g := ties{start: i, end: i + 1}
		if i > 0 {
			g.nth = out[i-1].nth + 1
		}
		for g.end < len(rows) && rows[g.end].Peer == rows[i].Peer {
			g.end++
		}
		for ; i < g.end; i++ {
			out[i] = g
		}
	}
	return out
}

func checkFrame(f *sql.Frame, keys []SortKey) error {
	offset := func(n int) bool { return n != 0 && n != sql.Unbounded && n != -sql.Unbounded }
	switch {
	case f.Mode == "groups" && len(keys) == 0:
		return sql.Errorf("42P20", "GROUPS mode requires an ORDER BY clause")
	case f.Mode != "range" || !offset(f.From) && !offset(f.To):
		return nil
	case len(keys) != 1:
		return sql.Errorf("42P20", "RANGE with offset PRECEDING/FOLLOWING requires exactly one ORDER BY column")
	case !numeric(keys[0].Expr):
		return sql.Errorf(sql.CodeUnsupported, "RANGE with an offset is only supported over numbers")
	}
	return nil
}

// frames returns a function from a row to the positions its frame covers.
func (o *Window) frames(f *sql.Frame, rows []WindowRow, groups []ties) (func(int) (int, int), error) {
	n := len(rows)
	if f == nil {
		return func(i int) (int, int) { return 0, groups[i].end }, nil
	}
	clip := func(lo, hi int) (int, int) {
		lo = min(max(lo, 0), n)
		return lo, max(min(hi, n), lo)
	}
	if f.Mode == "rows" {
		return func(i int) (int, int) { return clip(i+f.From, i+f.To+1) }, nil
	}
	if f.Mode == "groups" {
		var starts []int
		for i, g := range groups {
			if g.start == i {
				starts = append(starts, i)
			}
		}
		start := func(g int) int {
			if g = max(g, 0); g >= len(starts) {
				return n
			}
			return starts[g]
		}
		return func(i int) (int, int) { return clip(start(groups[i].nth+f.From), start(groups[i].nth+f.To+1)) }, nil
	}
	var nearest func(i, by int, after bool) int
	if abs := max(f.From, -f.From); abs != 0 && abs != sql.Unbounded || f.To != 0 && f.To != sql.Unbounded {
		var err error
		if nearest, err = o.distances(rows); err != nil {
			return nil, err
		}
	}
	edge := func(i, by int, after bool) int {
		switch {
		case by == -sql.Unbounded:
			return 0
		case by == sql.Unbounded:
			return n
		case by == 0 && after:
			return groups[i].end
		case by == 0:
			return groups[i].start
		}
		if at := nearest(i, by, after); at >= 0 {
			return at
		}
		// NULL is at no distance from anything but other NULLs.
		if after {
			return groups[i].end
		}
		return groups[i].start
	}
	return func(i int) (int, int) { return clip(edge(i, f.From, false), edge(i, f.To, true)) }, nil
}

// distances returns a function that finds the first row whose sort value is at
// least by away from that of row i or, with after, more than by. It answers -1
// for a NULL.
func (o *Window) distances(rows []WindowRow) (func(i, by int, after bool) int, error) {
	key := o.Keys[0]
	at := make([]*big.Int, len(rows)) // growing, or nil for NULL
	for i, r := range rows {
		v, err := key.Expr.Eval(r.Row)
		if err != nil {
			return nil, err
		}
		if !v.IsNull() {
			if at[i] = new(big.Int).Set(times(v, 1)); key.Desc {
				at[i].Neg(at[i])
			}
		}
	}
	first := max(slices.IndexFunc(at, func(n *big.Int) bool { return n != nil }), 0)
	last := first
	for last < len(at) && at[last] != nil {
		last++
	}
	scale := value.Pow10(key.Expr.Type.Mod * b2i(key.Expr.Type.Kind == value.Numeric))
	return func(i, by int, after bool) int {
		if at[i] == nil {
			return -1
		}
		limit := new(big.Int).Mul(big.NewInt(int64(by)), scale)
		limit.Add(limit, at[i])
		return first + sort.Search(last-first, func(k int) bool {
			c := at[first+k].Cmp(limit)
			return c > 0 || c == 0 && !after
		})
	}, nil
}
