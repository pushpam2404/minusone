package kv

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"testing"

	"github.com/pushpam2404/minusone/internal/vfs"
)

// TestCrashes runs random transactions against a plain map while the disk loses
// power, fails fsyncs and gets killed. After every restart the store must equal
// the last acknowledged state, or that state plus the one commit in flight.
func TestCrashes(t *testing.T) {
	for seed := range uint64(3000) {
		if err := crashRun(seed); err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
	}
}

func contents(db *DB) (map[string]string, error) {
	out := map[string]string{}
	last := ""
	for e, err := range db.Snapshot().Scan("") {
		if err != nil {
			return nil, err
		}
		if e.Key <= last {
			return nil, fmt.Errorf("scan out of order: %q after %q", e.Key, last)
		}
		last = e.Key
		out[e.Key] = string(e.Val)
		if v, ok, err := db.Snapshot().Get(e.Key); err != nil || !ok || string(v) != string(e.Val) {
			return nil, fmt.Errorf("get %q = %q %v %v, scan says %q", e.Key, v, ok, err, e.Val)
		}
	}
	return out, nil
}

func crashRun(seed uint64) error {
	rng := rand.New(rand.NewPCG(seed, 1))
	disk := vfs.NewFaulty(rng)
	opts := Options{MemtableBytes: 4000, CacheBytes: 20000}
	acked := map[string]string{}
	var maybe map[string]string
	for range 6 {
		if rng.IntN(3) > 0 {
			disk.CrashAfter(1 + rng.IntN(250))
		}
		if rng.IntN(4) == 0 {
			disk.FailSyncAfter(1 + rng.IntN(150))
		}
		db, err := Open(disk, opts)
		if err == nil {
			got, err := contents(db)
			if errors.Is(err, vfs.ErrPowerLost) {
				disk.PowerOn()
				continue
			}
			if err != nil {
				return err
			}
			if !maps.Equal(got, acked) && (maybe == nil || !maps.Equal(got, maybe)) {
				return fmt.Errorf("recovered %d keys, acknowledged %d", len(got), len(acked))
			}
			acked, maybe = got, nil
			if maybe, err = work(db, rng, &acked); err != nil {
				return err
			}
		} else if errors.Is(err, ErrCorrupt) {
			return err
		}
		if disk.Down() || rng.IntN(2) == 0 {
			disk.PowerOn()
		} else {
			disk.Restart()
		}
	}
	return nil
}

func work(db *DB, rng *rand.Rand, acked *map[string]string) (maybe map[string]string, err error) {
	var merge *Compaction
	for range 60 {
		tx := db.Begin()
		next := maps.Clone(*acked)
		for range 1 + rng.IntN(20) {
			k := fmt.Sprintf("k%03d", rng.IntN(300))
			if rng.IntN(3) == 0 {
				tx.Delete(k)
				delete(next, k)
				continue
			}
			v := fmt.Sprint(rng.IntN(1e9))
			tx.Put(k, []byte(v))
			next[k] = v
		}
		sp := tx.Savepoint()
		tx.Put("k000", []byte("rolled back"))
		tx.Rollback(sp)
		if db.Commit(tx) != nil {
			return next, nil
		}
		*acked = next
		if db.NeedsFlush() && db.Flush() != nil {
			return nil, nil
		}
		if merge == nil {
			if merge = db.PickCompaction(); merge != nil && merge.Merge() != nil {
				return nil, nil
			}
		} else if rng.IntN(4) == 0 {
			if merge.Install() != nil {
				return nil, nil
			}
			merge = nil
		}
	}
	return nil, nil
}
