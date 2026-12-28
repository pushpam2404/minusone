// Package kv is a small log-structured merge store: a write-ahead log, a
// copy-on-write memtable and sorted run files. One writer, any number of
// lock-free snapshot readers.
package kv

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pushpam2404/minusone/internal/vfs"
)

const manifestName = "MANIFEST"

// Options sizes the store. Zero values pick the defaults.
type Options struct {
	MemtableBytes int // flush to a run file beyond this; default 32 MiB
	CacheBytes    int // decoded block cache; default 128 MiB
}

type version struct {
	id   uint64
	mem  btree
	runs []*table // newest first
}

type manifest struct {
	Next uint64   // next unused file number
	Log  uint64   // logs with a smaller number are already in Runs
	Runs []uint64 // newest first
}

// DB is the store. Commit, Flush and Close must be called by one goroutine at a
// time. Snapshot is safe from anywhere, and so is Compact.
type DB struct {
	fs    vfs.FS
	opts  Options
	cache *cache
	cur   atomic.Pointer[version]
	owner atomic.Uint64

	mu      sync.Mutex // guards man, cur swaps and dead
	man     manifest
	dead    error
	log     vfs.File
	logSize int64

	compacting sync.Mutex
}

// Open loads the store and replays its log.
func Open(fs vfs.FS, opts Options) (*DB, error) {
	if opts.MemtableBytes == 0 {
		opts.MemtableBytes = 32 << 20
	}
	if opts.CacheBytes == 0 {
		opts.CacheBytes = 128 << 20
	}
	db := &DB{fs: fs, opts: opts, cache: newCache(opts.CacheBytes), man: manifest{Next: 1}}
	names, err := fs.List()
	if err != nil {
		return nil, err
	}
	if slices.Contains(names, manifestName) {
		if db.man, err = readManifest(fs); err != nil {
			return nil, err
		}
	} else if i := slices.IndexFunc(names, func(n string) bool { return strings.HasSuffix(n, ".run") }); i >= 0 {
		return nil, fmt.Errorf("%s exists but %s is missing: %w", names[i], manifestName, ErrCorrupt)
	}
	v := &version{}
	for _, num := range db.man.Runs {
		t, err := openTable(fs, num, db.cache)
		if err != nil {
			return nil, err
		}
		v.runs = append(v.runs, t)
	}
	if first := logName(db.man.Log); db.man.Log > 0 && !slices.Contains(names, first) {
		return nil, fmt.Errorf("%s is missing: %w", first, ErrCorrupt)
	}
	owner := db.owner.Add(1)
	for _, name := range names {
		num, kind := parseName(name)
		if num >= db.man.Next {
			db.man.Next = num + 1
		}
		if kind == "log" && num >= db.man.Log {
			if err := replay(fs, name, &v.mem, owner); err != nil {
				return nil, err
			}
		}
	}
	db.cur.Store(v)
	// Whatever the log held may be sitting in the page cache only, and its tail
	// may be torn. Moving it into a run file settles both before new commits
	// can build on top of it.
	if err := db.Flush(); err != nil {
		return nil, err
	}
	db.sweep(names)
	return db, nil
}

func logName(num uint64) string { return fmt.Sprintf("%08d.log", num) }

func parseName(name string) (uint64, string) {
	var num uint64
	var kind string
	if n, _ := fmt.Sscanf(name, "%d.%s", &num, &kind); n != 2 {
		return 0, ""
	}
	return num, kind
}

// sweep deletes files that no manifest mentions: leftovers of a crash.
func (db *DB) sweep(names []string) {
	for _, name := range names {
		num, kind := parseName(name)
		stale := kind == "log" && num < db.man.Log ||
			kind == "run" && !slices.Contains(db.man.Runs, num) ||
			strings.HasSuffix(name, ".tmp")
		if stale {
			db.fs.Remove(name)
		}
	}
}

func readManifest(fs vfs.FS) (manifest, error) {
	var m manifest
	b, err := readAll(fs, manifestName)
	if err != nil {
		return m, err
	}
	body, err := unseal(b)
	if err != nil {
		return m, fmt.Errorf("%s: %w", manifestName, err)
	}
	return m, json.Unmarshal(body, &m)
}

func readAll(fs vfs.FS, name string) ([]byte, error) {
	f, err := fs.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	size, err := f.Size()
	if err != nil {
		return nil, err
	}
	b := make([]byte, size)
	if _, err := f.ReadAt(b, 0); err != nil && !(errors.Is(err, io.EOF) && size == 0) {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return b, nil
}

func (db *DB) writeManifest(m manifest) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp := manifestName + ".tmp"
	f, err := db.fs.Create(tmp)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(sealed(body)); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	// The files this manifest names must be on disk before it can be.
	if err := db.fs.SyncDir(); err != nil {
		return err
	}
	if err := db.fs.Rename(tmp, manifestName); err != nil {
		return err
	}
	return db.fs.SyncDir()
}

// A log record is a header and a payload. The header holds the payload size and
// CRC, the offset the record was written at, and a CRC of the header itself.
const recordHeader = 20

func sealRecord(rec []byte, off int64) {
	binary.LittleEndian.PutUint32(rec, uint32(len(rec)-recordHeader))
	binary.LittleEndian.PutUint32(rec[4:], checksum(rec[recordHeader:]))
	binary.LittleEndian.PutUint64(rec[8:], uint64(off))
	binary.LittleEndian.PutUint32(rec[16:], checksum(rec[:16]))
}

// recordAt returns the payload size of the record that starts at off, if its
// header is intact and was written for this offset.
func recordAt(b []byte, off int) (int, bool) {
	if len(b)-off < recordHeader {
		return 0, false
	}
	h := b[off : off+recordHeader]
	ok := binary.LittleEndian.Uint64(h[8:]) == uint64(off) && checksum(h[:16]) == binary.LittleEndian.Uint32(h[16:])
	return int(binary.LittleEndian.Uint32(h)), ok
}

// replay applies every intact record. Each record is synced before the next is
// written, so a crash can only tear the last one. A bad record with a good one
// after it is damage to acknowledged data, and that has to be loud.
func replay(fs vfs.FS, name string, mem *btree, owner uint64) error {
	b, err := readAll(fs, name)
	if err != nil {
		return err
	}
	off := 0
	for {
		size, ok := recordAt(b, off)
		if !ok || size > len(b)-off-recordHeader {
			break
		}
		payload := b[off+recordHeader : off+recordHeader+size]
		if checksum(payload) != binary.LittleEndian.Uint32(b[off+4:]) {
			break
		}
		off += recordHeader + size
		for len(payload) > 0 {
			var it item
			it, payload = readOp(payload)
			mem.set(it, owner)
		}
	}
	for later := off + 1; later < len(b); later++ {
		if _, ok := recordAt(b, later); ok {
			return fmt.Errorf("%s at byte %d: %w", name, off, ErrCorrupt)
		}
	}
	return nil
}

func appendOp(b []byte, it item) []byte {
	b = binary.AppendUvarint(b, uint64(len(it.key)))
	if it.dead {
		b = append(b, 0)
	} else {
		b = binary.AppendUvarint(b, uint64(len(it.val))+1)
	}
	b = append(b, it.key...)
	return append(b, it.val...)
}

func readOp(b []byte) (item, []byte) {
	kl, w := binary.Uvarint(b)
	b = b[w:]
	vl, w := binary.Uvarint(b)
	b = b[w:]
	it := item{key: string(b[:kl]), dead: vl == 0}
	b = b[kl:]
	if vl > 0 {
		it.val = slices.Clone(b[:vl-1])
		b = b[vl-1:]
	}
	return it, b
}

// fail poisons the store. After a failed write or fsync nobody knows what the
// disk holds, so the only safe move is to stop and recover from the log.
func (db *DB) fail(err error) error {
	db.mu.Lock()
	defer db.mu.Unlock()
	if db.dead == nil {
		db.dead = fmt.Errorf("store stopped, restart to recover: %w", err)
	}
	return db.dead
}

func (db *DB) state() error {
	db.mu.Lock()
	defer db.mu.Unlock()
	return db.dead
}

func (db *DB) allocate() uint64 {
	db.mu.Lock()
	defer db.mu.Unlock()
	db.man.Next++
	return db.man.Next - 1
}

// Commit makes a transaction durable, then visible.
func (db *DB) Commit(tx *Tx) error {
	if err := db.state(); err != nil {
		return err
	}
	if tx.base.id != db.cur.Load().id {
		return ErrConflict
	}
	if len(tx.log) == recordHeader {
		return nil
	}
	size := len(tx.log) - recordHeader
	if int64(size) > 1<<32-1 {
		return errors.New("transaction is larger than 4 GiB")
	}
	sealRecord(tx.log, db.logSize)
	if _, err := db.log.Write(tx.log); err != nil {
		return db.fail(err)
	}
	if err := db.log.Sync(); err != nil {
		return db.fail(err)
	}
	db.logSize += int64(len(tx.log))
	db.mu.Lock()
	db.cur.Store(&version{id: tx.base.id + 1, mem: tx.mem, runs: db.cur.Load().runs})
	db.mu.Unlock()
	tx.done = true
	return nil
}

// NeedsFlush reports that the memtable has outgrown its budget.
func (db *DB) NeedsFlush() bool { return db.cur.Load().mem.bytes > db.opts.MemtableBytes }

// Flush writes the memtable to a new run file and starts a new log.
func (db *DB) Flush() error {
	if err := db.state(); err != nil {
		return err
	}
	v := db.cur.Load()
	var fresh *table
	if v.mem.root != nil {
		it := v.mem.seek("")
		t, err := db.writeTable(func() (item, bool, error) { return it.next() })
		if err != nil {
			return db.fail(err)
		}
		fresh = t
	}
	logNum := db.allocate()
	log, err := db.fs.Create(logName(logNum))
	if err != nil {
		return db.fail(err)
	}
	db.mu.Lock()
	m := db.man
	old := m.Log
	m.Log = logNum
	runs := db.cur.Load().runs
	if fresh != nil {
		runs = append([]*table{fresh}, runs...)
	}
	m.Runs = nums(runs)
	err = db.writeManifest(m)
	if err == nil {
		db.man = m
		db.cur.Store(&version{id: v.id, runs: runs})
	}
	db.mu.Unlock()
	if err != nil {
		return db.fail(err)
	}
	if db.log != nil {
		db.log.Close()
		db.fs.Remove(logName(old))
	}
	db.log, db.logSize = log, 0
	return nil
}

func nums(runs []*table) []uint64 {
	out := make([]uint64, len(runs))
	for i, r := range runs {
		out[i] = r.num
	}
	return out
}

func (db *DB) writeTable(next func() (item, bool, error)) (*table, error) {
	num := db.allocate()
	f, err := db.fs.Create(tableName(num))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	w := &tableWriter{file: f}
	for {
		it, ok, err := next()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if err := w.add(it); err != nil {
			return nil, err
		}
	}
	if err := w.finish(); err != nil {
		return nil, err
	}
	return openTable(db.fs, num, db.cache)
}

// Compaction is a merge of neighbouring runs, in two steps so that commits and
// flushes can happen in between.
type Compaction struct {
	db     *DB
	in     []*table
	oldest bool // nothing lies below the inputs, so tombstones can go
	out    *table
}

const maxRuns = 4

// PickCompaction returns the next merge worth doing, or nil. It merges the
// newest runs until each older run is at least twice the size of what is above
// it, which keeps the number of runs logarithmic.
func (db *DB) PickCompaction() *Compaction {
	runs := db.cur.Load().runs
	if len(runs) <= maxRuns {
		return nil
	}
	n, total := 1, runs[0].bytes
	for n < len(runs) && (runs[n].bytes < 2*total || n < 2) {
		total += runs[n].bytes
		n++
	}
	return &Compaction{db: db, in: runs[:n], oldest: n == len(runs)}
}

// Merge writes the merged run file. Nothing refers to it yet.
func (c *Compaction) Merge() error {
	m := &merge{}
	for _, t := range c.in {
		it, err := t.seek("")
		if err != nil {
			return c.db.fail(err)
		}
		if err := m.add(it); err != nil {
			return c.db.fail(err)
		}
	}
	out, err := c.db.writeTable(func() (item, bool, error) {
		for {
			it, ok, err := m.next()
			if err != nil || !ok || !it.dead || !c.oldest {
				return it, ok, err
			}
		}
	})
	if err != nil {
		return c.db.fail(err)
	}
	c.out = out
	return nil
}

// Install swaps the inputs for the merged run.
func (c *Compaction) Install() error {
	db := c.db
	if err := db.state(); err != nil {
		return err
	}
	db.mu.Lock()
	cur := db.cur.Load()
	at := slices.Index(cur.runs, c.in[0])
	runs := append(slices.Clone(cur.runs[:at]), c.out)
	runs = append(runs, cur.runs[at+len(c.in):]...)
	m := db.man
	m.Runs = nums(runs)
	err := db.writeManifest(m)
	if err == nil {
		db.man = m
		db.cur.Store(&version{id: cur.id, mem: cur.mem, runs: runs})
	}
	db.mu.Unlock()
	if err != nil {
		return db.fail(err)
	}
	for _, t := range c.in {
		// Snapshots may still read this table through its open file. The
		// garbage collector closes it after the last one is gone.
		db.fs.Remove(tableName(t.num))
	}
	return nil
}

// Compact runs one merge if one is due.
func (db *DB) Compact() error {
	db.compacting.Lock()
	defer db.compacting.Unlock()
	c := db.PickCompaction()
	if c == nil {
		return nil
	}
	if err := c.Merge(); err != nil {
		return err
	}
	return c.Install()
}

// Stats describes the files behind the store.
type Stats struct {
	MemtableBytes int
	LogBytes      int64
	Runs          []int64
}

// Stats must be called from the writer.
func (db *DB) Stats() Stats {
	v := db.cur.Load()
	s := Stats{MemtableBytes: v.mem.bytes, LogBytes: db.logSize}
	for _, r := range v.runs {
		s.Runs = append(s.Runs, r.bytes)
	}
	return s
}

// Close releases the log. Everything committed is already durable.
func (db *DB) Close() error {
	if db.log == nil {
		return nil
	}
	return db.log.Close()
}
