package engine

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

func TestPanicIsNotSuccess(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key)")
	insert := func(id int64) func(*Writer) error {
		return func(w *Writer) error { return w.Insert(w.cat.lookup("t"), value.Row{value.OfInt(id)}) }
	}
	errs := s.e.WriteBatch([]func(*Writer) error{
		insert(1),
		func(w *Writer) error { insert(9)(w); panic("boom") },
		insert(2),
	})
	if errs[0] != nil || errs[1] == nil || errs[2] != nil {
		t.Fatal(errs)
	}
	if got := run(t, s, "select * from t"); got != "1\n2" {
		t.Fatal(got)
	}
}

// TestConcurrent moves money between accounts from many goroutines while others
// read, subscribe and merge files. Money is conserved in every snapshot.
func TestConcurrent(t *testing.T) {
	const accounts, writers, moves = 20, 6, 150
	fs, err := vfs.Dir(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	opts := kv.Options{MemtableBytes: 64 << 10, CacheBytes: 256 << 10}
	e, err := Open(fs, opts)
	if err != nil {
		t.Fatal(err)
	}
	var upkeep sync.WaitGroup
	e.Background = func(f func()) { upkeep.Go(f) }
	s := e.Session()
	run(t, s, "create table acct (id int primary key, owner int, cents bigint)")
	for i := range accounts {
		run(t, s, fmt.Sprintf("insert into acct values (%d, %d, 1000)", i, i%4))
	}
	run(t, s, "create view total as select sum(cents) as cents from acct")
	run(t, s, "create view owners as select owner, sum(cents) as cents, min(cents) from acct group by owner")
	sub, err := e.Subscribe("total")
	if err != nil {
		t.Fatal(err)
	}

	stop := make(chan struct{})
	var readers, movers sync.WaitGroup
	for range 3 {
		readers.Go(func() {
			s := e.Session()
			for {
				select {
				case <-stop:
					return
				default:
				}
				for _, q := range []string{"select cents from total", "select sum(cents) from owners", "select sum(cents) from acct"} {
					if got := run(t, s, q); got != "20000" {
						t.Errorf("%s = %s", q, got)
						return
					}
				}
			}
		})
	}
	for w := range writers {
		movers.Go(func() {
			s := e.Session()
			for i := range moves {
				from, to := (w*7+i)%accounts, (w*3+i*5+1)%accounts
				if from == to {
					continue
				}
				q := fmt.Sprintf("update acct set cents = case when id = %d then cents - 5 else cents + 5 end where id in (%d, %d)", from, from, to)
				if got := run(t, s, q); got != "UPDATE 2" {
					t.Errorf("%s: %s", q, got)
					return
				}
			}
		})
	}
	movers.Wait()
	close(stop)
	readers.Wait()
	upkeep.Wait()
	for len(sub.Updates) > 0 {
		for _, c := range (<-sub.Updates).Rows {
			if value.Format(c.Row[0], value.Decimal(0)) != "20000" {
				t.Fatalf("the total moved: %v", c)
			}
		}
	}
	want := run(t, s, "select * from owners order by owner")
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if e, err = Open(fs, opts); err != nil {
		t.Fatal(err)
	}
	if got := run(t, e.Session(), "select * from owners order by owner"); got != want {
		t.Fatalf("after reopening:\n%s\nwant:\n%s", got, want)
	}
	if err := e.Write(func(*Writer) error { return errors.New("no") }); err == nil {
		t.Fatal("a failed write reported success")
	}
}
