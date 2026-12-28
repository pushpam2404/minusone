// Package engine is the database: tables, views that are always current, and
// transactions that move both together.
package engine

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

// Engine is safe for concurrent use.
type Engine struct {
	db    *kv.DB
	state atomic.Pointer[state]

	queueMu sync.Mutex
	queue   []*request
	writeMu sync.Mutex // held by whoever is committing

	subsMu sync.Mutex
	subs   map[*Subscription]bool

	// Background runs upkeep on another goroutine. The simulator leaves it nil
	// and calls Maintain itself.
	Background func(func())
	upkeep     atomic.Bool

	// LoadChunk is how many rows a new view reads at a time.
	LoadChunk int
}

// state is what readers see: data and the catalog that describes it.
type state struct {
	snap   *kv.Snapshot
	cat    *catalog
	commit uint64
}

type request struct {
	fn   func(*Writer) error
	err  error
	done bool
}

// Open recovers the database stored in fs.
func Open(fs vfs.FS, opts kv.Options) (*Engine, error) {
	db, err := kv.Open(fs, opts)
	if err != nil {
		return nil, err
	}
	snap := db.Snapshot()
	cat, err := loadCatalog(snap)
	if err != nil {
		return nil, err
	}
	e := &Engine{db: db, subs: map[*Subscription]bool{}, LoadChunk: 1 << 16}
	e.state.Store(&state{snap: snap, cat: cat})
	return e, nil
}

// Close stops the engine. Committed data is already safe.
func (e *Engine) Close() error {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	return e.db.Close()
}

// Writer changes tables inside one transaction.
type Writer struct {
	tx     *kv.Tx
	cat    *catalog
	base   map[uint32][]flow.Change // table changes the views have not seen
	views  map[uint32]flow.Delta    // net view changes, for subscribers
	tables map[uint32][]flow.Change

	added, removed []touched // by the current statement

	loadChunk int
}

func (e *Engine) writer(cat *catalog) *Writer {
	return &Writer{
		tx: e.db.Begin(), cat: cat, loadChunk: e.LoadChunk,
		base: map[uint32][]flow.Change{}, views: map[uint32]flow.Delta{}, tables: map[uint32][]flow.Change{},
	}
}

// Write runs fn in a transaction. It returns after the transaction, including
// every view it touches, is on disk.
//
// Callers that arrive while a commit is being written wait together, and the
// first of them commits for all: one fsync, one pass through the views.
func (e *Engine) Write(fn func(*Writer) error) error {
	r := &request{fn: fn}
	e.queueMu.Lock()
	e.queue = append(e.queue, r)
	e.queueMu.Unlock()

	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if !r.done {
		e.queueMu.Lock()
		batch := e.queue
		e.queue = nil
		e.queueMu.Unlock()
		e.run(batch)
	}
	return r.err
}

// WriteBatch commits several requests together, the way Write does when they
// arrive at the same time.
func (e *Engine) WriteBatch(fns []func(*Writer) error) []error {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	batch := make([]*request, len(fns))
	for i, fn := range fns {
		batch[i] = &request{fn: fn}
	}
	e.run(batch)
	errs := make([]error, len(fns))
	for i, r := range batch {
		errs[i] = r.err
	}
	return errs
}

var errNotCommitted = errors.New("the transaction was not committed")

// run commits a batch. Until the commit succeeds every request counts as failed,
// so that a panic half way cannot leave one looking like a success.
func (e *Engine) run(batch []*request) {
	for _, r := range batch {
		r.done, r.err = true, errNotCommitted
	}
	w := e.writer(e.state.Load().cat)
	var ok []*request
	for _, r := range batch {
		undo := w.mark()
		if err := protect(r.fn, w); err != nil {
			undo()
			r.err = err
			continue
		}
		ok = append(ok, r)
	}
	if len(ok) == 0 {
		return
	}
	err := e.commit(w)
	for _, r := range ok {
		r.err = err
	}
}

// protect turns a panic into an error for the request that caused it.
func protect(fn func(*Writer) error, w *Writer) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("internal error: %v\n%s", p, debug.Stack())
		}
	}()
	return fn(w)
}

// commit is called with writeMu held.
func (e *Engine) commit(w *Writer) error {
	if err := w.settle(); err != nil {
		return err
	}
	if err := e.db.Commit(w.tx); err != nil {
		return err
	}
	old := e.state.Load()
	now := &state{snap: e.db.Snapshot(), cat: w.cat, commit: old.commit + 1}
	e.state.Store(now)
	e.publish(now.commit, w)
	if e.Background == nil {
		return nil
	}
	if e.db.NeedsFlush() {
		if err := e.flush(); err != nil {
			return nil // this commit is durable; the store refuses the next one
		}
		e.Background(func() {
			if e.upkeep.CompareAndSwap(false, true) {
				defer e.upkeep.Store(false)
				e.db.Compact()
			}
		})
	}
	return nil
}

func (e *Engine) flush() error {
	if err := e.db.Flush(); err != nil {
		return err
	}
	s := *e.state.Load()
	s.snap = e.db.Snapshot() // let go of the old memtable
	e.state.Store(&s)
	return nil
}

// Flush moves everything in memory to a run file.
func (e *Engine) Flush() error {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	return e.flush()
}

// Compaction exposes the next merge to the simulator, or nil.
func (e *Engine) Compaction() *kv.Compaction { return e.db.PickCompaction() }

// NeedsFlush reports a full memtable.
func (e *Engine) NeedsFlush() bool { return e.db.NeedsFlush() }

// Stats describes the store.
func (e *Engine) Stats() kv.Stats {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	return e.db.Stats()
}

// mark remembers the writer's state and returns a function that restores it.
func (w *Writer) mark() func() {
	sp, cat := w.tx.Savepoint(), w.cat
	lens := map[uint32]int{}
	for id, rows := range w.base {
		lens[id] = len(rows)
	}
	views, tables, base := maps.Clone(w.views), maps.Clone(w.tables), w.base
	return func() {
		w.tx.Rollback(sp)
		w.cat, w.views, w.tables, w.base = cat, views, tables, base
		for id := range w.base {
			w.base[id] = w.base[id][:lens[id]]
		}
	}
}

// settle carries table changes through every view that depends on them. Views
// are visited in the order they were created, so a view always sees the finished
// change of the views it reads.
func (w *Writer) settle() error {
	if len(w.base) == 0 {
		return nil
	}
	in := map[uint32]flow.Delta{}
	for id, rows := range w.base {
		if net := flow.Net(rows); len(net) > 0 {
			in[id] = flow.Delta{Rows: net}
			w.tables[id] = append(w.tables[id], net...)
		}
	}
	w.base = map[uint32][]flow.Change{}
	return w.propagate(in, 0)
}

// propagate takes changes through the views. Views that read the relation altered
// are computed anew, because their memory holds rows of the old shape.
func (w *Writer) propagate(in map[uint32]flow.Delta, altered uint32) error {
	for _, v := range w.cat.views {
		var d flow.Delta
		var err error
		if slices.Contains(v.Plan.Reads, altered) {
			d, err = w.rebuild(v)
		} else if slices.ContainsFunc(v.Plan.Reads, func(id uint32) bool { _, ok := in[id]; return ok }) {
			d, err = v.Plan.Root.Step(&flow.Ctx{Tx: w.tx, In: in, State: flow.StatePrefix(v.ID)})
			if err == nil {
				d, err = flow.Apply(w.tx, v.ID, d)
			}
		}
		if err != nil {
			return err
		}
		if len(d.Rows) == 0 && len(d.Errs) == 0 {
			continue
		}
		in[v.ID] = d
		seen := w.views[v.ID]
		w.views[v.ID] = flow.Delta{Rows: append(seen.Rows, d.Rows...)}
	}
	return nil
}

func rowKey(r *flow.Relation, row value.Row) string {
	if r.Counted() {
		return flow.ViewPrefix(r.ID) + value.Key(row)
	}
	b := []byte(flow.TablePrefix(r.ID))
	for _, k := range r.Key {
		b = value.Append(b, row[k])
	}
	return string(b)
}

func (w *Writer) get(r *flow.Relation, key string) (value.Row, error) {
	b, ok, err := w.tx.Get(key)
	if err != nil || !ok {
		return nil, err
	}
	return value.DecodeRow(string(b))
}

func (w *Writer) change(r *flow.Relation, row value.Row, n int64) {
	w.base[r.ID] = append(w.base[r.ID], flow.Change{Row: row, N: n})
}

// Insert adds a row and refuses a key that exists.
func (w *Writer) Insert(r *flow.Relation, row value.Row) error {
	if err := check(r, row); err != nil {
		return err
	}
	key := rowKey(r, row)
	if r.Counted() {
		if err := w.reindex(r, key, row, 1); err != nil {
			return err
		}
		w.change(r, row, 1)
		return flow.Count(w.tx, key, 1)
	}
	old, err := w.get(r, key)
	if err != nil {
		return err
	}
	if old != nil {
		return sql.Errorf(sql.CodeUnique, "duplicate key value violates the primary key of %q", r.Name)
	}
	if err := w.reindex(r, key, row, 1); err != nil {
		return err
	}
	w.tx.Put(key, value.AppendRow(nil, row))
	w.change(r, row, 1)
	return nil
}

// Delete removes the row with the key columns of row, if it is there. Without a
// key it removes one copy of row, which must exist.
func (w *Writer) Delete(r *flow.Relation, row value.Row) error {
	key := rowKey(r, row)
	if r.Counted() {
		if err := w.reindex(r, key, row, -1); err != nil {
			return err
		}
		w.change(r, row, -1)
		return flow.Count(w.tx, key, -1)
	}
	old, err := w.get(r, key)
	if err != nil || old == nil {
		return err
	}
	if err := w.reindex(r, key, old, -1); err != nil {
		return err
	}
	w.tx.Delete(key)
	w.change(r, old, -1)
	return nil
}

// Set inserts a row or replaces the one with its key.
func (w *Writer) Set(r *flow.Relation, row value.Row) error {
	if err := w.Delete(r, row); err != nil {
		return err
	}
	return w.Insert(r, row)
}

// Truncate removes every row of a table that follows a source. Those have a key
// and no constraints.
func (w *Writer) Truncate(r *flow.Relation) error {
	_, err := w.truncate(r, math.MaxInt)
	return err
}

func (w *Writer) truncate(r *flow.Relation, most int) (removed int, err error) {
	for e, err := range w.tx.Scan(flow.TablePrefix(r.ID)) {
		if err != nil {
			return removed, err
		}
		if removed == most {
			return removed, nil
		}
		removed++
		row, err := value.DecodeRow(string(e.Val))
		if err != nil {
			return removed, err
		}
		w.tx.Delete(e.Key)
		w.change(r, row, -1)
	}
	return removed, nil
}
