package cdc

import (
	"cmp"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"sync/atomic"
	"time"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/value"
)

const (
	batchOps    = 10_000
	idleAdvance = 1 << 20 // bytes of unrelated WAL before the position is moved up
	statusEvery = 5 * time.Second
	silence     = time.Minute
	// shortcut: a transaction is held in memory until its commit so that it can
	// be applied atomically, spill it to disk if upstream writes bigger ones.
	maxTxBytes = 512 << 20
)

type stream struct {
	*follower
	c       *conn
	durable atomic.Uint64 // the only position ever reported to the server

	rels  map[uint32]*flow.Relation // by the Postgres relation OID
	batch []engine.SourceTx
	ops   int // in batch and tx
	size  int // bytes of pgoutput messages in tx
	tx    []engine.SourceOp
	inTx  bool
	// Rows by primary key, engine and pending changes combined. Built only for
	// tables that need an old row, and only until the next flush.
	index map[uint32]map[string]value.Row
}

// status tells the server how far the data is safe, and asks for a reply so that
// a dead connection shows up.
func (s *stream) status(reply bool) error {
	pos := s.durable.Load()
	b := []byte{'r'}
	for range 3 {
		b = binary.BigEndian.AppendUint64(b, pos)
	}
	b = binary.BigEndian.AppendUint64(b, uint64(time.Since(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)).Microseconds()))
	if reply {
		return s.c.send('d', append(b, 1))
	}
	return s.c.send('d', append(b, 0))
}

func (f *follower) stream(ctx context.Context, c *conn, pos uint64, streaming func()) error {
	s := &stream{follower: f, c: c, rels: map[uint32]*flow.Relation{}}
	s.durable.Store(pos)
	start := fmt.Sprintf("START_REPLICATION SLOT %s LOGICAL %s (proto_version '1', publication_names %s)",
		f.c.Slot, formatLSN(pos), literal(ident(f.c.Publication)))
	if err := c.send('Q', append([]byte(start), 0)); err != nil {
		return err
	}
	typ, msg, err := c.read()
	switch {
	case err != nil:
		return err
	case typ == 'E':
		return serverError(msg)
	case typ != 'W':
		return fmt.Errorf("unexpected %q message instead of a replication stream", typ)
	}
	streaming()
	f.log("cdc: streaming from %s", formatLSN(pos))

	// Status goes out on its own goroutine so that a long Ingest does not run
	// into wal_sender_timeout.
	done := make(chan struct{})
	defer close(done)
	go func() {
		tick := time.NewTicker(statusEvery)
		defer tick.Stop()
		for {
			select {
			case <-done:
				return
			case <-tick.C:
				s.status(true) // a failure here also fails the read
			}
		}
	}()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		c.nc.SetReadDeadline(time.Now().Add(silence))
		typ, msg, err := c.read()
		if err != nil {
			return err
		}
		switch typ {
		case 'd':
			if err := s.copyData(msg); err != nil {
				return err
			}
		case 'E':
			return serverError(msg)
		case 'c':
			return netError{fmt.Errorf("the server ended the stream")}
		}
		if !s.inTx && len(s.batch) > 0 && (c.r.Buffered() == 0 || s.ops >= batchOps) {
			if err := s.flush(); err != nil {
				return err
			}
		}
	}
}

func (s *stream) flush() error {
	if len(s.batch) == 0 {
		return nil
	}
	if err := s.e.Ingest(s.origin, s.batch); err != nil {
		return fmt.Errorf("applying changes from postgres: %w", err)
	}
	s.durable.Store(s.batch[len(s.batch)-1].Position)
	s.batch, s.ops, s.index = nil, 0, nil
	return s.status(false)
}

func (s *stream) copyData(msg []byte) error {
	d := &decoder{b: msg}
	switch d.byte() {
	case 'w':
		d.take(24) // start LSN, end LSN, send time
		if err := s.change(d); err != nil {
			return err
		}
	case 'k':
		end := d.uint64()
		d.uint64()
		reply := d.byte() == 1
		// Everything committed before end has been sent. Moving up lets the
		// server recycle WAL that holds nothing for us.
		at := s.durable.Load()
		if !s.inTx && len(s.batch) == 0 && end > at && (end-at >= idleAdvance || reply) {
			s.batch = []engine.SourceTx{{Position: end}}
			return s.flush()
		}
		if reply {
			return s.status(false)
		}
	}
	if d.bad {
		return errMalformed
	}
	return nil
}

// change handles one pgoutput message.
func (s *stream) change(d *decoder) error {
	if s.size += len(d.b); s.inTx && s.size > maxTxBytes {
		return fmt.Errorf("a postgres transaction is over the %d MB limit for one transaction. Sync again from an empty database, which copies its result instead", maxTxBytes>>20)
	}
	switch d.byte() {
	case 'B':
		s.inTx, s.tx, s.size = true, nil, 0
	case 'C':
		d.byte()
		d.uint64()
		s.batch = append(s.batch, engine.SourceTx{Position: d.uint64(), Ops: s.tx})
		s.inTx, s.tx = false, nil
	case 'R':
		return s.relation(d)
	case 'I':
		r, err := s.rel(d.uint32())
		if err != nil {
			return err
		}
		d.byte()
		return s.write(r, nil, d.tuple(), d)
	case 'U':
		r, err := s.rel(d.uint32())
		if err != nil {
			return err
		}
		var old []field
		kind := d.byte()
		if kind == 'K' || kind == 'O' {
			old = d.tuple()
			d.byte()
		}
		return s.write(r, old, d.tuple(), d)
	case 'D':
		r, err := s.rel(d.uint32())
		if err != nil {
			return err
		}
		d.byte()
		old, err := s.row(r, d.tuple(), nil)
		if err != nil || d.bad {
			return cmp.Or(err, errMalformed)
		}
		s.add(r, engine.SourceOp{Table: r.Name, Old: old})
	case 'T':
		n := d.uint32()
		d.byte()
		for range n {
			r, err := s.rel(d.uint32())
			if err != nil {
				return err
			}
			s.add(r, engine.SourceOp{Table: r.Name, Truncate: true})
		}
	}
	if d.bad {
		return errMalformed
	}
	return nil
}

func (s *stream) add(r *flow.Relation, op engine.SourceOp) {
	if rows := s.index[r.ID]; rows != nil {
		apply(rows, r, op)
	}
	s.tx = append(s.tx, op)
	s.ops++
}

func (s *stream) rel(oid uint32) (*flow.Relation, error) {
	if r := s.rels[oid]; r != nil {
		return r, nil
	}
	return nil, errMalformed
}

// relation checks that the table still looks the way it did when it was copied.
func (s *stream) relation(d *decoder) error {
	oid := d.uint32()
	d.string() // schema
	name := d.string()
	identity := d.byte()
	r := owned(s.e, s.origin)[name]
	if r == nil {
		return fmt.Errorf("schema changed: table %q is published but was not copied. Sync again from an empty database", name)
	}
	if identity != 'd' && identity != 'f' {
		return fmt.Errorf("table %q: replica identity must be DEFAULT or FULL", name)
	}
	same := int(d.uint16()) == len(r.Columns)
	for i := 0; same && i < len(r.Columns); i++ {
		flags, column := d.byte(), d.string()
		typ, err := s.up.columnType(d.uint32(), int32(d.uint32()))
		same = err == nil && column == r.Columns[i].Name && typ == r.Columns[i].Type &&
			(identity == 'f' || (flags&1 == 1) == slices.Contains(r.Key, i))
	}
	if !same {
		return fmt.Errorf("schema changed: table %q in postgres no longer matches the copy here. Schema changes are not replicated, so sync again from an empty database", name)
	}
	s.rels[oid] = r
	return nil
}

// row converts a tuple. An unchanged column takes its value from before.
func (s *stream) row(r *flow.Relation, t []field, before value.Row) (value.Row, error) {
	if len(t) != len(r.Columns) {
		return nil, errMalformed
	}
	row := make(value.Row, len(t))
	for i, f := range t {
		switch f.kind {
		case 't':
			v, err := s.parse(r.Name, r.Columns[i].Name, r.Columns[i].Type, f.text)
			if err != nil {
				return nil, err
			}
			row[i] = v
		case 'u':
			if before == nil {
				return nil, fmt.Errorf("table %q, column %q: unchanged value with no row to take it from", r.Name, r.Columns[i].Name)
			}
			row[i] = before[i]
		}
	}
	return row, nil
}

// write records an insert or update. oldTuple is nil unless the key changed or
// the table has REPLICA IDENTITY FULL.
func (s *stream) write(r *flow.Relation, oldTuple, newTuple []field, d *decoder) error {
	if d.bad || len(newTuple) != len(r.Columns) {
		return errMalformed
	}
	var old, before value.Row
	var err error
	if oldTuple != nil {
		if old, err = s.row(r, oldTuple, nil); err != nil {
			return err
		}
		before = old
	}
	// Postgres leaves out large values that an update did not touch. A key-only
	// old tuple does not have them either, so read the row being replaced.
	missing := false
	for i, f := range newTuple {
		missing = missing || f.kind == 'u' && (oldTuple == nil || oldTuple[i].kind != 't')
	}
	if missing {
		key := old
		if key == nil {
			// The key did not change, so the new tuple has it.
			key = make(value.Row, len(r.Columns))
			for _, k := range r.Key {
				if newTuple[k].kind == 'u' {
					return fmt.Errorf("table %q: the primary key is too large to replicate without REPLICA IDENTITY FULL", r.Name)
				}
				if key[k], err = s.parse(r.Name, r.Columns[k].Name, r.Columns[k].Type, newTuple[k].text); err != nil {
					return err
				}
			}
		}
		if before, err = s.current(r, key); err != nil {
			return err
		}
	}
	row, err := s.row(r, newTuple, before)
	if err != nil {
		return err
	}
	s.add(r, engine.SourceOp{Table: r.Name, Old: old, New: row})
	return nil
}

func keyOf(r *flow.Relation, row value.Row) string {
	var b []byte
	for _, k := range r.Key {
		b = value.Append(b, row[k])
	}
	return string(b)
}

func apply(rows map[string]value.Row, r *flow.Relation, op engine.SourceOp) {
	if op.Truncate {
		clear(rows)
	}
	if op.Old != nil {
		delete(rows, keyOf(r, op.Old))
	}
	if op.New != nil {
		rows[keyOf(r, op.New)] = op.New
	}
}

// current finds the row with the given key, counting changes not yet ingested.
//
// shortcut: reads the whole table once per batch that needs an old row, have the
// engine keep unchanged columns itself if large values are updated often.
func (s *stream) current(r *flow.Relation, key value.Row) (value.Row, error) {
	rows := s.index[r.ID]
	if rows == nil {
		stored, err := s.e.Contents(r)
		if err != nil {
			return nil, err
		}
		rows = make(map[string]value.Row, len(stored.Rows))
		for _, c := range stored.Rows {
			rows[keyOf(r, c.Row)] = c.Row
		}
		for _, t := range append(slices.Clone(s.batch), engine.SourceTx{Ops: s.tx}) {
			for _, op := range t.Ops {
				if op.Table == r.Name {
					apply(rows, r, op)
				}
			}
		}
		if s.index == nil {
			s.index = map[uint32]map[string]value.Row{}
		}
		s.index[r.ID] = rows
	}
	if row := rows[keyOf(r, key)]; row != nil {
		return row, nil
	}
	return nil, fmt.Errorf("table %q: update of a row that is not here, the copy is out of step with postgres", r.Name)
}
