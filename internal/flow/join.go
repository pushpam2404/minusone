package flow

import (
	"encoding/binary"
	"strings"

	"github.com/pushpam2404/minusone/internal/value"
)

// Join matches rows on equal keys. State: key, row -> copies, for both sides.
//
// With L and R the inputs and d a change, the output change is
//
//	d(L JOIN R) = dL JOIN R(new) + L(old) JOIN dR
//
// so the right side is brought up to date first and the left side last. Using
// the new R has a pleasant effect: when the right side is a stored table joined
// on its primary key, the table itself is the state, and no copy is needed.
type Join struct {
	L, R         Node
	LKeys, RKeys []Expr
	On           Expr // extra condition over the joined row; Eval may be nil
	Left         bool
	RWidth       int
	Lookup       uint32 // table to look up instead of right state, or 0
	NullSafe     int    // for the first this many keys, NULL equals NULL
	Quiet        bool   // a left key that fails just finds no partner
	Op           uint16
}

const (
	partL = 0
	partR = 1
)

// joinKey returns false when some key is NULL, which equals nothing, apart from
// the first nullSafe keys.
func joinKey(exprs []Expr, row value.Row, nullSafe int) (string, bool, error) {
	var b []byte
	for i, e := range exprs {
		v, err := e.Eval(row)
		if err != nil || v.IsNull() && i >= nullSafe {
			return "", false, err
		}
		b = value.Append(b, v)
	}
	return string(b), true, nil
}

type match struct {
	row value.Row
	n   int64
}

func (j *Join) rightMatches(ctx *Ctx, key string) ([]match, error) {
	if j.Lookup != 0 {
		b, ok, err := ctx.Tx.Get(TablePrefix(j.Lookup) + key)
		if err != nil || !ok {
			return nil, err
		}
		row, err := value.DecodeRow(string(b))
		return []match{{row, 1}}, err
	}
	var out []match
	prefix := opPrefix(ctx, j.Op, partR) + key
	for e, err := range ctx.Tx.Scan(prefix) {
		if err != nil {
			return nil, err
		}
		row, err := value.DecodeRow(e.Key[len(prefix):])
		if err != nil {
			return nil, err
		}
		out = append(out, match{row, count(e.Val)})
	}
	return out, nil
}

// pair emits the joined row if the extra condition holds, and says if it did.
func (j *Join) pair(out *Delta, l, r value.Row, n int64) (bool, error) {
	row := append(append(make(value.Row, 0, len(l)+j.RWidth), l...), r...)
	if j.On.Eval != nil {
		v, err := j.On.Eval(row)
		if err != nil {
			return false, out.fail(err, n)
		}
		if !v.True() {
			return false, nil
		}
	}
	out.add(row, n)
	return true, nil
}

func (j *Join) alone(out *Delta, l value.Row, n int64) {
	out.add(append(append(make(value.Row, 0, len(l)+j.RWidth), l...), make(value.Row, j.RWidth)...), n)
}

type side struct {
	keyed
	join string
}

func (j *Join) side(out *Delta, in Delta, keys []Expr, left bool) ([]side, error) {
	out.Errs = append(out.Errs, in.Errs...)
	var rows []side
	for _, c := range consolidate(in.Rows) {
		key, ok, err := joinKey(keys, c.Row, j.NullSafe)
		if err != nil && !(left && j.Quiet) {
			if err := out.fail(err, c.N); err != nil {
				return nil, err
			}
		} else if ok {
			rows = append(rows, side{c, key})
		} else if left {
			j.alone(out, c.Row, c.N)
		}
	}
	return rows, nil
}

func (j *Join) Step(ctx *Ctx) (Delta, error) {
	var out Delta
	dl, err := j.L.Step(ctx)
	if err != nil {
		return out, err
	}
	var dr Delta
	if j.Lookup == 0 || !ctx.Init && !ctx.Load {
		if dr, err = j.R.Step(ctx); err != nil {
			return out, err
		}
	}
	left, err := j.side(&out, dl, j.LKeys, j.Left)
	if err != nil {
		return out, err
	}
	right, err := j.side(&out, dr, j.RKeys, false)
	if err != nil {
		return out, err
	}
	if j.Lookup == 0 {
		prefix := opPrefix(ctx, j.Op, partR)
		for _, r := range right {
			if _, _, err := bump(ctx.Tx, prefix+r.join+r.key, r.N); err != nil {
				return out, err
			}
		}
	}
	if err := j.stepRight(ctx, &out, right); err != nil {
		return out, err
	}
	return out, j.stepLeft(ctx, &out, left)
}

// stepRight joins the change on the right with the old left side. For a LEFT
// JOIN each left row remembers how many partners it has: when that count leaves
// or reaches zero, the row padded with NULLs goes or comes.
func (j *Join) stepRight(ctx *Ctx, out *Delta, right []side) error {
	byKey := map[string][]side{}
	var order []string
	for _, r := range right {
		if byKey[r.join] == nil {
			order = append(order, r.join)
		}
		byKey[r.join] = append(byKey[r.join], r)
	}
	for _, key := range order {
		prefix := opPrefix(ctx, j.Op, partL) + key
		for e, err := range ctx.Tx.Scan(prefix) {
			if err != nil {
				return err
			}
			l, err := value.DecodeRow(e.Key[len(prefix):])
			if err != nil {
				return err
			}
			copies, partners := leftState(e.Val)
			now := partners
			for _, r := range byKey[key] {
				ok, err := j.pair(out, l, r.Row, copies*r.N)
				if err != nil {
					return err
				}
				if ok {
					now += r.N
				}
			}
			if !j.Left || now == partners {
				continue
			}
			if partners == 0 {
				j.alone(out, l, -copies)
			} else if now == 0 {
				j.alone(out, l, copies)
			}
			ctx.Tx.Put(e.Key, putLeftState(copies, now))
		}
	}
	return nil
}

func (j *Join) stepLeft(ctx *Ctx, out *Delta, left []side) error {
	prefix := opPrefix(ctx, j.Op, partL)
	partners := make([]int64, len(left))
	for i, l := range left {
		matches, err := j.rightMatches(ctx, l.join)
		if err != nil {
			return err
		}
		for _, r := range matches {
			ok, err := j.pair(out, l.Row, r.row, l.N*r.n)
			if err != nil {
				return err
			}
			if ok {
				partners[i] += r.n
			}
		}
		if j.Left && partners[i] == 0 {
			j.alone(out, l.Row, l.N)
		}
	}
	for i, l := range left {
		key := prefix + l.join + l.key
		b, _, err := ctx.Tx.Get(key)
		if err != nil {
			return err
		}
		copies, _ := leftState(b)
		if copies += l.N; copies == 0 {
			ctx.Tx.Delete(key)
		} else {
			ctx.Tx.Put(key, putLeftState(copies, partners[i]))
		}
	}
	return nil
}

func leftState(b []byte) (copies, partners int64) {
	copies, w := binary.Varint(b)
	if w > 0 {
		partners, _ = binary.Varint(b[w:])
	}
	return copies, partners
}

func putLeftState(copies, partners int64) []byte {
	return binary.AppendVarint(binary.AppendVarint(nil, copies), partners)
}

func (j *Join) Describe() (string, []Node) {
	var on []string
	for i := range j.LKeys {
		on = append(on, j.LKeys[i].Text+" = "+j.RKeys[i].Text)
	}
	s := "Join"
	if j.Left {
		s = "Left join"
	}
	if len(on) > 0 {
		s += " on " + strings.Join(on, " and ")
	}
	if j.On.Eval != nil {
		s += " if " + j.On.Text
	}
	if j.Lookup != 0 {
		s += " (looks up the table by primary key)"
	}
	return s, []Node{j.L, j.R}
}
