package engine

import (
	"encoding/binary"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// SourceOp is one change from an upstream database.
type SourceOp struct {
	Table    string
	Old      value.Row // the replaced or deleted row; only its key columns count
	New      value.Row // nil for a delete
	Truncate bool
}

// SourceTx is one upstream transaction. Position orders transactions, like the
// commit LSN does in Postgres.
type SourceTx struct {
	Position uint64
	Ops      []SourceOp
}

// Position returns how far a source has been applied.
func (e *Engine) Position(source string) (uint64, error) {
	return position(e.state.Load().snap, source)
}

func position(s flow.Reader, source string) (uint64, error) {
	b, ok, err := s.Get(sourcePrefix + source)
	if err != nil || !ok {
		return 0, err
	}
	return binary.BigEndian.Uint64(b), nil
}

// copied fails if a relation reads a table whose first copy is not over, which is
// until its source has a position. Half a table looks like a wrong answer.
func (c *catalog) copied(s flow.Reader, ids ...uint32) error {
	for _, id := range ids {
		r := c.byID[id]
		if r.IsView() {
			if err := c.copied(s, r.Plan.Reads...); err != nil {
				return err
			}
			continue
		}
		if r.Origin == "" {
			continue
		}
		at, err := position(s, r.Origin)
		if err != nil {
			return err
		}
		if at == 0 {
			return sql.Errorf("55000", "table %q is still being copied from its source, try again in a moment", r.Name)
		}
	}
	return nil
}

// SetPosition records how far a source has been applied.
func (w *Writer) SetPosition(source string, pos uint64) {
	w.tx.Put(sourcePrefix+source, binary.BigEndian.AppendUint64(nil, pos))
}

// Ingest applies upstream transactions exactly once. The position is saved in
// the same commit as the rows and the views, so after a crash either all three
// are there or none is. Transactions that arrive a second time are skipped.
func (e *Engine) Ingest(source string, txs []SourceTx) error {
	return e.Write(func(w *Writer) error {
		at, err := position(w.tx, source)
		if err != nil {
			return err
		}
		for _, t := range txs {
			if t.Position <= at {
				continue
			}
			for _, op := range t.Ops {
				if err := w.Apply(op); err != nil {
					return err
				}
			}
			at = t.Position
		}
		w.SetPosition(source, at)
		return nil
	})
}

// Empty removes every row of a table that follows a source, in commits of at most
// this many rows.
func (e *Engine) Empty(r *flow.Relation, most int) error {
	for {
		var removed int
		err := e.Write(func(w *Writer) (err error) {
			removed, err = w.truncate(r, most)
			return err
		})
		if err != nil || removed < most {
			return err
		}
	}
}

// Apply makes one upstream change to a table.
func (w *Writer) Apply(op SourceOp) error {
	r, err := w.cat.need(op.Table)
	if err != nil {
		return err
	}
	if r.IsView() {
		return sql.Errorf(sql.CodeWrongObject, "%q is a view and cannot follow an upstream table", op.Table)
	}
	if op.Truncate {
		return w.Truncate(r)
	}
	if op.Old != nil {
		if err := w.Delete(r, op.Old); err != nil {
			return err
		}
	}
	if op.New == nil {
		return nil
	}
	return w.Set(r, op.New)
}
