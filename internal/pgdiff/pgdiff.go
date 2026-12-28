package pgdiff

import (
	"context"
	"fmt"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"
)

// Config says which seeds to compare.
type Config struct {
	From, Seeds uint64
	Workers     int
	Log         func(string) // optional: called with every statement
}

// Report counts what was compared and keeps the first few surprises.
type Report struct {
	Seeds, Queries, NonEmpty           int
	Differ, BothError, OneErr, Refused int
	BothRefused                        int
	OneErrCodes                        map[string]int // "minusone/postgres" SQLSTATEs
	Differs, OneErrs, Rejections       []string
	last                               string // statement in flight, for panics
	log                                func(string)
}

func (r *Report) running(stmt string) {
	r.last = stmt
	if r.log != nil {
		r.log(stmt)
	}
}

const keep = 40

func (r *Report) add(v verdict, detail string) {
	switch v {
	case differ:
		r.Differ++
		r.Differs = appendSome(r.Differs, detail)
	case bothError:
		r.BothError++
	case oneError:
		r.OneErr++
		r.OneErrs = appendSome(r.OneErrs, detail)
	case bothRejected:
		r.BothRefused++
		r.Rejections = appendSome(r.Rejections, detail)
	default:
		r.Refused++
		r.Rejections = appendSome(r.Rejections, detail)
	}
}

func (r *Report) countCodes(pair string, n int) {
	if r.OneErrCodes == nil {
		r.OneErrCodes = map[string]int{}
	}
	r.OneErrCodes[pair] += n
}

func appendSome(list []string, more ...string) []string {
	return append(list, more[:min(len(more), keep-len(list))]...)
}

func (r *Report) merge(o *Report) {
	r.Seeds += o.Seeds
	r.Queries += o.Queries
	r.NonEmpty += o.NonEmpty
	r.Differ += o.Differ
	r.BothError += o.BothError
	r.OneErr += o.OneErr
	r.Refused += o.Refused
	r.BothRefused += o.BothRefused
	for k, n := range o.OneErrCodes {
		r.countCodes(k, n)
	}
	r.Differs = appendSome(r.Differs, o.Differs...)
	r.OneErrs = appendSome(r.OneErrs, o.OneErrs...)
	r.Rejections = appendSome(r.Rejections, o.Rejections...)
}

// Run compares the seeds on a Postgres of its own, which it removes afterwards.
func Run(ctx context.Context, cfg Config) (*Report, error) {
	srv, err := start()
	if err != nil {
		return nil, err
	}
	defer srv.stop()

	var (
		next  atomic.Uint64
		mu    sync.Mutex
		wg    sync.WaitGroup
		total Report
		first error
	)
	for w := range cfg.Workers {
		wg.Go(func() {
			mine := Report{log: cfg.Log}
			err := func() (err error) {
				defer func() {
					if p := recover(); p != nil {
						err = fmt.Errorf("panic: %v\n%s", p, debug.Stack())
					}
				}()
				pg, err := srv.connect("w" + strconv.Itoa(w))
				if err != nil {
					return err
				}
				defer pg.close()
				for ctx.Err() == nil {
					i := next.Add(1) - 1
					if i >= cfg.Seeds {
						return nil
					}
					if err := playSeed(pg, cfg.From+i, &mine); err != nil {
						return fmt.Errorf("seed %d: %w", cfg.From+i, err)
					}
					mine.Seeds++
				}
				return nil
			}()
			mu.Lock()
			defer mu.Unlock()
			total.merge(&mine)
			if first == nil {
				first = err
			}
		})
	}
	wg.Wait()
	return &total, first
}
