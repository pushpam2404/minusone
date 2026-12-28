// Package flow is the incremental core. A query becomes a tree of operators,
// and what moves through the tree is not rows but changes: a row and a weight.
// An insert is a row with weight +1, a delete the same row with weight -1, an
// update one of each.
//
// Each operator answers a single question: given the change to your input, what
// is the change to your output? Operators that need memory (joins, groups) keep
// it in the store, inside the transaction that brought the change.
package flow

import (
	"encoding/binary"
	"sort"

	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// Change is a row and how many copies of it came (+) or went (-).
type Change struct {
	Row value.Row
	N   int64
}

// ErrChange is a runtime error with a weight. When the row that causes a
// division by zero is deleted, the error is deleted with it.
type ErrChange struct {
	Err *sql.Error
	N   int64
}

// Delta is a batch of changes.
type Delta struct {
	Rows []Change
	Errs []ErrChange
}

func (d *Delta) add(row value.Row, n int64) {
	if n != 0 {
		d.Rows = append(d.Rows, Change{row, n})
	}
}

// fail records a row-level error. Errors that are not about a row, such as a
// corrupt file, are returned instead and abort the transaction.
func (d *Delta) fail(err error, n int64) error {
	e, ok := err.(*sql.Error)
	if !ok {
		return err
	}
	d.Errs = append(d.Errs, ErrChange{&sql.Error{Code: e.Code, Msg: e.Msg}, n})
	return nil
}

type keyed struct {
	key string
	Change
}

// Net adds up the weights of equal rows, drops what cancels out and sorts the
// rest by encoded row, so that the same change always has the same shape.
func Net(rows []Change) []Change {
	net := consolidate(rows)
	out := make([]Change, len(net))
	for i, k := range net {
		out[i] = k.Change
	}
	return out
}

func consolidate(rows []Change) []keyed {
	all := make([]keyed, len(rows))
	for i, c := range rows {
		all[i] = keyed{value.Key(c.Row), c}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].key < all[j].key })
	out := all[:0]
	for _, k := range all {
		if n := len(out); n > 0 && out[n-1].key == k.key {
			out[n-1].N += k.N
			continue
		}
		if n := len(out); n > 0 && out[n-1].N == 0 {
			out = out[:n-1]
		}
		out = append(out, k)
	}
	if n := len(out); n > 0 && out[n-1].N == 0 {
		out = out[:n-1]
	}
	return out
}

// Ctx is what an operator can see while a change passes through.
type Ctx struct {
	Tx *kv.Tx
	In map[uint32]Delta // relation id -> change, already applied to stored tables
	// Init marks the first run. Sources read everything that is stored, and
	// operators that make a row out of nothing, like COUNT(*) over an empty
	// table, do so now.
	Init bool
	// Load marks the first runs over tables that are full already, but whose rows
	// arrive in chunks.
	Load   bool
	State  string // key prefix for operator state
	shared map[*Shared][]Change
}

// Node is an operator.
type Node interface {
	Step(ctx *Ctx) (Delta, error)
	Describe() (string, []Node)
}

// Keys of the store, by first byte.
const (
	spaceTable = 0x01
	spaceView  = 0x02
	spaceState = 0x03
	spaceErr   = 0x04
)

func space(tag byte, rel uint32) string {
	return string(binary.BigEndian.AppendUint32([]byte{tag}, rel))
}

// TablePrefix holds primary key -> row.
func TablePrefix(rel uint32) string { return space(spaceTable, rel) }

// ViewPrefix holds row -> number of copies.
func ViewPrefix(rel uint32) string { return space(spaceView, rel) }

// StatePrefix holds the operator state of a view.
func StatePrefix(rel uint32) string { return space(spaceState, rel) }

// ErrPrefix holds error -> number of rows that cause it.
func ErrPrefix(rel uint32) string { return space(spaceErr, rel) }

func opPrefix(ctx *Ctx, op uint16, part byte) string {
	return ctx.State + string([]byte{byte(op >> 8), byte(op), part})
}

// bump adds n to the counter at key and removes it at zero.
func bump(tx *kv.Tx, key string, n int64) (before, after int64, err error) {
	b, ok, err := tx.Get(key)
	if err != nil {
		return 0, 0, err
	}
	if ok {
		before = count(b)
	}
	after = before + n
	if after == 0 {
		tx.Delete(key)
	} else {
		tx.Put(key, binary.AppendVarint(nil, after))
	}
	return before, after, nil
}

// bumpRow is bump for operators that keep rows under a key of their own.
func bumpRow(tx *kv.Tx, key string, c keyed) error {
	b, _, err := tx.Get(key)
	if err != nil {
		return err
	}
	n := c.N
	if b != nil {
		n += count(b)
	}
	if n == 0 {
		tx.Delete(key)
	} else {
		tx.Put(key, append(binary.AppendVarint(nil, n), c.key...))
	}
	return nil
}

// Count adds n copies of the row stored at key.
func Count(tx *kv.Tx, key string, n int64) error {
	_, _, err := bump(tx, key, n)
	return err
}

func count(b []byte) int64 {
	n, _ := binary.Varint(b)
	return n
}

// Apply stores a view's change and returns it in net form.
func Apply(tx *kv.Tx, rel uint32, d Delta) (Delta, error) {
	net := consolidate(d.Rows)
	out := Delta{Rows: make([]Change, len(net)), Errs: d.Errs}
	prefix := ViewPrefix(rel)
	for i, k := range net {
		if _, _, err := bump(tx, prefix+k.key, k.N); err != nil {
			return out, err
		}
		out.Rows[i] = k.Change
	}
	for _, e := range d.Errs {
		if _, _, err := bump(tx, ErrPrefix(rel)+e.Err.Code+e.Err.Msg, e.N); err != nil {
			return out, err
		}
	}
	return out, nil
}

func errorFromKey(key string) *sql.Error {
	text := key[len(ErrPrefix(0)):]
	return &sql.Error{Code: text[:5], Msg: text[5:]}
}
