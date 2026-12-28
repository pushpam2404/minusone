package main

import (
	"errors"
	"flag"
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pushpam2404/minusone/internal/sim"
)

func simulate(args []string) error {
	fs := flag.NewFlagSet("sim", flag.ExitOnError)
	from := fs.Uint64("from", 0, "first seed")
	runs := fs.Uint64("runs", 1000, "number of seeds to play")
	steps := fs.Int("steps", 120, "actions per seed")
	seed := fs.Int64("seed", -1, "replay one seed and print everything it does")
	workers := fs.Int("workers", runtime.NumCPU(), "seeds to play at the same time")
	keep := fs.Int("keep-going", 1, "stop after this many failures")
	fs.Parse(args)

	if *seed >= 0 {
		rep, err := sim.Run(sim.Config{Seed: uint64(*seed), Steps: *steps, Log: func(kind, text string) {
			fmt.Printf("%-8s %s\n", kind, text)
		}})
		if err != nil {
			return fmt.Errorf("seed %d: %w", *seed, err)
		}
		summary(rep)
		return nil
	}

	var (
		next   atomic.Uint64
		mu     sync.Mutex
		total  sim.Report
		failed int
		wg     sync.WaitGroup
	)
	start := time.Now()
	for range *workers {
		wg.Go(func() {
			for {
				s := next.Add(1) - 1
				mu.Lock()
				stop := s >= *runs || failed >= *keep
				mu.Unlock()
				if stop {
					return
				}
				rep, err := sim.Run(sim.Config{Seed: *from + s, Steps: *steps})
				mu.Lock()
				total.Add(rep)
				if err != nil {
					failed++
					fmt.Printf("FAILED seed %d: %v\nreplay it with: minusone sim -steps %d -seed %d\n\n", *from+s, err, *steps, *from+s)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	summary(total)
	fmt.Printf("%d seeds in %s\n", min(next.Load(), *runs), time.Since(start).Round(time.Second/10))
	if failed > 0 {
		return errors.New("some seeds failed")
	}
	return nil
}

func summary(r sim.Report) {
	fmt.Printf(`%8d commits from %d SQL statements
%8d power cuts, %d kills, %d failed fsyncs; %d of them in the middle of a commit
%8d upstream transactions delivered again after a reconnect
%8d write conflicts refused
%8d statements refused for breaking a constraint, %d columns added or dropped
%8d flushes and %d merges
%8d bit flips: %d caught by a checksum, %d in the last log record (looks like a torn write, drops that commit), %d with no effect
%8d tables and views compared with a full recompute
`, r.Commits, r.Statements, r.PowerCuts, r.Kills, r.FsyncErrors, r.TornInFlight, r.Redelivered, r.Conflicts, r.Refused, r.Alters,
		r.Flushes, r.Compactions, r.BitFlips, r.BitFlipsHit, r.BitFlipsLost, r.BitFlips-r.BitFlipsHit-r.BitFlipsLost, r.ViewChecks)
}
