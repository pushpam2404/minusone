package cdc

import (
	"fmt"
	"strings"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// The first copy commits whenever it holds this many rows or bytes.
const (
	copyRows  = 10_000
	copyBytes = 8 << 20
)

// snapshot creates the slot and copies the tables as of its consistent point.
//
// The position is stored only after the last row, so a copy that stops half way
// leaves it at zero and the next session empties the tables and starts over.
// Readers can see the rows committed so far.
func (f *follower) snapshot(c *conn) (pos uint64, err error) {
	// Fail on a bad table before leaving a slot behind.
	if _, err := f.describe(c); err != nil {
		return 0, err
	}
	if _, err := c.query("BEGIN READ ONLY ISOLATION LEVEL REPEATABLE READ"); err != nil {
		return 0, err
	}
	created, err := c.query("CREATE_REPLICATION_SLOT " + f.c.Slot + " LOGICAL pgoutput (SNAPSHOT 'use')")
	if err != nil {
		return 0, err
	}
	defer func() {
		if err == nil || retryable(err) {
			return // the next session drops it and starts over
		}
		c.query("ROLLBACK")
		c.query("DROP_REPLICATION_SLOT " + f.c.Slot)
	}()
	if pos, err = parseLSN(text(created[0][1])); err != nil {
		return 0, err
	}
	tables, err := f.describe(c)
	if err != nil {
		return 0, err
	}
	if err := f.prepare(tables); err != nil {
		return 0, err
	}
	for _, t := range tables {
		if err := f.copyTable(c, t); err != nil {
			return 0, err
		}
	}
	if _, err := c.query("COMMIT"); err != nil {
		return 0, err
	}
	return pos, f.e.Write(func(w *engine.Writer) error {
		w.SetPosition(f.origin, pos)
		return nil
	})
}

// prepare leaves one empty table here for each published one, in one commit.
//
// shortcut: Truncate holds every removed row in memory, so starting over after a
// large partial copy is not bounded. The engine needs a chunked truncate.
func (f *follower) prepare(tables []table) error {
	have := owned(f.e, f.origin)
	return f.e.Write(func(w *engine.Writer) error {
		for _, t := range tables {
			if r := have[t.stmt.Name]; r != nil {
				delete(have, t.stmt.Name)
				if matches(r, t.stmt) {
					if err := w.Truncate(r); err != nil {
						return err
					}
					continue
				}
				if err := w.Drop(&sql.Drop{Name: r.Name}); err != nil {
					return err
				}
			}
			if err := w.CreateTable(&t.stmt, f.origin); err != nil {
				return err
			}
		}
		for name := range have {
			if err := w.Drop(&sql.Drop{Name: name}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (f *follower) copyTable(c *conn, t table) error {
	cols := make([]string, len(t.stmt.Columns))
	for i, col := range t.stmt.Columns {
		cols[i] = ident(col.Name)
	}
	var batch []value.Row
	size, total := 0, 0
	commit := func() error {
		err := f.e.Write(func(w *engine.Writer) error {
			for _, row := range batch {
				if err := w.Apply(engine.SourceOp{Table: t.stmt.Name, New: row}); err != nil {
					return err
				}
			}
			return nil
		})
		total += len(batch)
		batch, size = batch[:0], 0
		return err
	}
	err := c.each("SELECT "+strings.Join(cols, ", ")+" FROM "+t.from, func(r []*string) error {
		row := make(value.Row, len(r))
		for i, p := range r {
			if p == nil {
				continue
			}
			var err error
			col := t.stmt.Columns[i]
			if row[i], err = f.parse(t.stmt.Name, col.Name, col.Type, *p); err != nil {
				return err
			}
			size += len(*p)
		}
		batch = append(batch, row)
		if len(batch) < copyRows && size < copyBytes {
			return nil
		}
		return commit()
	})
	if err != nil {
		return err
	}
	if err := commit(); err != nil {
		return fmt.Errorf("table %q: %w", t.stmt.Name, err)
	}
	f.log("cdc: copied %d rows from %s", total, t.stmt.Name)
	return nil
}
