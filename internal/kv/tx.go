package kv

import (
	"errors"
	"iter"
)

// ErrConflict means another transaction committed after this one began.
var ErrConflict = errors.New("another transaction committed first")

// Snapshot is a consistent, read-only view of one version.
type Snapshot struct {
	base *version
	mem  btree
}

// Snapshot returns the latest committed state.
func (db *DB) Snapshot() *Snapshot {
	v := db.cur.Load()
	return &Snapshot{base: v, mem: v.mem}
}

// Get returns nil, false when the key is absent.
func (s *Snapshot) Get(key string) ([]byte, bool, error) {
	if it, ok := s.mem.get(key); ok {
		return it.val, !it.dead, nil
	}
	hash := hashKey(key)
	for _, t := range s.base.runs {
		it, ok, err := t.get(key, hash)
		if err != nil {
			return nil, false, err
		}
		if ok {
			return it.val, !it.dead, nil
		}
	}
	return nil, false, nil
}

// Entry is one key and its value. Key and Val must not be changed.
type Entry struct {
	Key string
	Val []byte
}

// Scan yields every key that starts with prefix, in order.
func (s *Snapshot) Scan(prefix string) iter.Seq2[Entry, error] {
	return func(yield func(Entry, error) bool) {
		m := &merge{}
		if err := m.add(s.mem.seek(prefix)); err != nil {
			yield(Entry{}, err)
			return
		}
		for _, t := range s.base.runs {
			it, err := t.seek(prefix)
			if err == nil {
				err = m.add(it)
			}
			if err != nil {
				yield(Entry{}, err)
				return
			}
		}
		for {
			it, ok, err := m.next()
			if err != nil {
				yield(Entry{}, err)
				return
			}
			if !ok || len(it.key) < len(prefix) || it.key[:len(prefix)] != prefix {
				return
			}
			if !it.dead && !yield(Entry{it.key, it.val}, nil) {
				return
			}
		}
	}
}

// Tx is a private overlay on a snapshot. It sees its own writes. Forgetting it
// is a rollback.
type Tx struct {
	Snapshot
	db    *DB
	owner uint64
	log   []byte
	fork  bool
}

// Begin starts a transaction on the latest version.
func (db *DB) Begin() *Tx {
	return &Tx{Snapshot: *db.Snapshot(), db: db, owner: db.owner.Add(1), log: make([]byte, recordHeader)}
}

// Fork starts a throwaway transaction on this snapshot. It can never commit,
// which makes it a scratch pad for queries.
func (db *DB) Fork(s *Snapshot) *Tx {
	return &Tx{Snapshot: *s, db: db, owner: db.owner.Add(1), fork: true}
}

// Fork is a scratch pad that starts from the state of this transaction.
func (tx *Tx) Fork() *Tx {
	tx.owner = tx.db.owner.Add(1)
	return tx.db.Fork(&tx.Snapshot)
}

// Put stores val, which the caller must not change afterwards.
func (tx *Tx) Put(key string, val []byte) { tx.write(item{key: key, val: val}) }

// Delete removes the key.
func (tx *Tx) Delete(key string) { tx.write(item{key: key, dead: true}) }

func (tx *Tx) write(it item) {
	if !tx.fork {
		tx.log = appendOp(tx.log, it)
	}
	tx.mem.set(it, tx.owner)
}

// Scan is Snapshot.Scan over the state right now: later writes in the same
// transaction do not disturb a scan that is under way.
func (tx *Tx) Scan(prefix string) iter.Seq2[Entry, error] {
	frozen := tx.Snapshot
	tx.owner = tx.db.owner.Add(1)
	return frozen.Scan(prefix)
}

// Savepoint marks a state Rollback can return to.
type Savepoint struct {
	mem btree
	log int
}

func (tx *Tx) Savepoint() Savepoint {
	tx.owner = tx.db.owner.Add(1)
	return Savepoint{tx.mem, len(tx.log)}
}

func (tx *Tx) Rollback(sp Savepoint) {
	tx.owner = tx.db.owner.Add(1)
	tx.mem, tx.log = sp.mem, tx.log[:sp.log]
}

type source interface {
	next() (item, bool, error)
}

// merge combines sorted sources. For equal keys the source added first wins.
// There are only a handful of sources, so a linear scan beats a heap.
type merge struct {
	heads []head
}

type head struct {
	src source
	cur item
}

func (m *merge) add(src source) error {
	it, ok, err := src.next()
	if ok {
		m.heads = append(m.heads, head{src, it})
	}
	return err
}

func (m *merge) next() (item, bool, error) {
	if len(m.heads) == 0 {
		return item{}, false, nil
	}
	best := 0
	for i := 1; i < len(m.heads); i++ {
		if m.heads[i].cur.key < m.heads[best].cur.key {
			best = i
		}
	}
	out := m.heads[best].cur
	for i := best; i < len(m.heads); {
		if m.heads[i].cur.key != out.key {
			i++
			continue
		}
		it, ok, err := m.heads[i].src.next()
		if err != nil {
			return item{}, false, err
		}
		if ok {
			m.heads[i].cur = it
			i++
		} else {
			m.heads = append(m.heads[:i], m.heads[i+1:]...)
		}
	}
	return out, true, nil
}
