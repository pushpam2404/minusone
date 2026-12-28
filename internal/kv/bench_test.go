package kv

import (
	"fmt"
	"testing"

	"github.com/pushpam2404/minusone/internal/vfs"
)

func BenchmarkPut(b *testing.B) {
	fs, _ := vfs.Dir(b.TempDir())
	db, err := Open(fs, Options{})
	if err != nil {
		b.Fatal(err)
	}
	tx := db.Begin()
	i := 0
	for b.Loop() {
		i++
		tx.Put(fmt.Sprintf("%016x", hashKey(fmt.Sprint(i%2000000))), []byte("0123456789012345678901234567890"))
		if i%1000 == 0 {
			if err := db.Commit(tx); err != nil {
				b.Fatal(err)
			}
			if db.NeedsFlush() {
				db.Flush()
				db.Compact()
			}
			tx = db.Begin()
		}
	}
	b.ReportMetric(float64(len(db.Stats().Runs)), "runs")
}
