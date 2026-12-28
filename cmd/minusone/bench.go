package main

import (
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

const benchQuery = `select c.region, count(*) as orders, sum(o.amount) as total, max(o.amount) as largest
	from orders o join customers c on c.id = o.customer
	where o.paid group by c.region`

// bench answers two questions: does an update get slower as the table grows, and
// how many durable commits per second fit through one log.
func bench(args []string) error {
	fs := flag.NewFlagSet("bench", flag.ExitOnError)
	sizes := fs.String("rows", "10000,100000,1000000", "table sizes to compare")
	fs.Parse(args)

	fmt.Println("      rows   run the query   keep it current (one update, on disk)   without fsync")
	for _, s := range strings.Split(*sizes, ",") {
		n, err := strconv.Atoi(s)
		if err != nil {
			return err
		}
		if err := compareSizes(n); err != nil {
			return err
		}
	}
	fmt.Println("\n   writers   durable commits per second")
	for _, writers := range []int{1, 8, 64} {
		if err := commitRate(writers); err != nil {
			return err
		}
	}
	return nil
}

// noSync is a real directory that skips fsync, to separate our work from the disk's.
type noSync struct{ vfs.FS }

type noSyncFile struct{ vfs.File }

func (noSyncFile) Sync() error { return nil }
func (noSync) SyncDir() error  { return nil }
func (d noSync) Create(name string) (vfs.File, error) {
	f, err := d.FS.Create(name)
	return noSyncFile{f}, err
}

func withEngine(sync bool, f func(*engine.Engine) error) error {
	dir, err := os.MkdirTemp("", "minusone-bench")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	disk, err := vfs.Dir(dir)
	if err != nil {
		return err
	}
	if !sync {
		disk = noSync{disk}
	}
	e, err := engine.Open(disk, kv.Options{})
	if err != nil {
		return err
	}
	var upkeep syncGroup
	e.Background = upkeep.run
	defer upkeep.Wait()
	return f(e)
}

type syncGroup struct{ sync.WaitGroup }

func (g *syncGroup) run(f func()) { g.Go(f) }

func run(e *engine.Engine, text string) error {
	_, err := e.Session().Run(text)
	return err
}

func load(e *engine.Engine, rows int) error {
	err := run(e, `create table customers (id int primary key, region text not null);
		create table orders (id int primary key, customer int not null, amount numeric(12,2) not null, paid boolean not null)`)
	if err != nil {
		return err
	}
	rels := e.Relations()
	customers := max(rows/10, 1)
	insert := func(table, count int, row func(int) value.Row) error {
		for from := 0; from < count; from += 20000 {
			err := e.Write(func(w *engine.Writer) error {
				for i := from; i < min(from+20000, count); i++ {
					if err := w.Insert(rels[table], row(i)); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				return err
			}
		}
		return nil
	}
	if err := insert(0, customers, func(i int) value.Row {
		return value.Row{value.OfInt(int64(i)), value.OfText(fmt.Sprintf("region %02d", i%50))}
	}); err != nil {
		return err
	}
	return insert(1, rows, func(i int) value.Row {
		amount, _ := value.Parse(fmt.Sprintf("%d.%02d", i*7919%5000, i%100), value.Decimal(2))
		return value.Row{value.OfInt(int64(i)), value.OfInt(int64(i * 31 % customers)), amount, value.OfBool(i%4 != 0)}
	})
}

func compareSizes(rows int) error {
	var query, synced, unsynced time.Duration
	for _, sync := range []bool{true, false} {
		err := withEngine(sync, func(e *engine.Engine) error {
			if err := load(e, rows); err != nil {
				return err
			}
			if sync {
				var err error
				if query, err = median(3, func(int) error { return run(e, benchQuery) }); err != nil {
					return err
				}
			}
			if err := run(e, "create materialized view by_region as "+benchQuery); err != nil {
				return err
			}
			took, err := median(300, func(i int) error {
				return run(e, fmt.Sprintf("update orders set amount = amount + 1 where id = %d", i*7919%rows))
			})
			if sync {
				synced = took
			} else {
				unsynced = took
			}
			return err
		})
		if err != nil {
			return err
		}
	}
	fmt.Printf("%10d   %13s   %37s   %13s\n", rows, round(query), round(synced), round(unsynced))
	return nil
}

func round(d time.Duration) string {
	if d < time.Millisecond {
		return d.Round(time.Microsecond).String()
	}
	return d.Round(10 * time.Microsecond).String()
}

func median(n int, f func(int) error) (time.Duration, error) {
	times := make([]time.Duration, n)
	for i := range times {
		start := time.Now()
		if err := f(i); err != nil {
			return 0, err
		}
		times[i] = time.Since(start)
	}
	slices.Sort(times)
	return times[n/2], nil
}

func commitRate(writers int) error {
	return withEngine(true, func(e *engine.Engine) error {
		if err := load(e, 10000); err != nil {
			return err
		}
		if err := run(e, "create materialized view by_region as "+benchQuery); err != nil {
			return err
		}
		var done, failed atomic.Int64
		var wg sync.WaitGroup
		const span = 3 * time.Second
		stop := time.Now().Add(span)
		for w := range writers {
			wg.Go(func() {
				s := e.Session()
				for i := 0; time.Now().Before(stop); i++ {
					if _, err := s.Run(fmt.Sprintf("update orders set amount = amount + 1 where id = %d", (w*151+i*7)%10000)); err != nil {
						failed.Add(1)
						return
					}
					done.Add(1)
				}
			})
		}
		wg.Wait()
		if failed.Load() > 0 {
			return fmt.Errorf("%d writers failed", failed.Load())
		}
		fmt.Printf("%10d   %.0f\n", writers, float64(done.Load())/span.Seconds())
		return nil
	})
}
