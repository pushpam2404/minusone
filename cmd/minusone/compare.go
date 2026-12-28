package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"runtime"
	"syscall"

	"github.com/pushpam2404/minusone/internal/pgdiff"
)

func compare(args []string) error {
	fs := flag.NewFlagSet("compare", flag.ExitOnError)
	from := fs.Uint64("from", 0, "first seed")
	seeds := fs.Uint64("seeds", 100, "number of seeds to compare")
	seed := fs.Int64("seed", -1, "replay one seed and print every finding")
	workers := fs.Int("workers", runtime.NumCPU(), "seeds to compare at the same time")
	show := fs.Int("show", 3, "findings of each kind to print")
	fs.Parse(args)

	cfg := pgdiff.Config{From: *from, Seeds: *seeds, Workers: *workers}
	if *seed >= 0 {
		cfg = pgdiff.Config{From: uint64(*seed), Seeds: 1, Workers: 1}
		*show = 1000
		cfg.Log = func(stmt string) { fmt.Println(stmt + ";") }
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	r, err := pgdiff.Run(ctx, cfg)
	if r == nil {
		return err
	}
	for _, list := range []struct {
		title string
		found []string
	}{{"MISMATCH", r.Differs}, {"REJECTED BY ONE SIDE", r.Rejections}, {"ERROR ON ONE SIDE", r.OneErrs}} {
		for _, f := range list.found[:min(*show, len(list.found))] {
			fmt.Printf("== %s: %s\n\n", list.title, f)
		}
	}
	fmt.Printf("%d seeds, %d queries compared (%d with rows): %d mismatches, %d rejected by one side, %d errored on one side, %d on both, %d rejected by both\n",
		r.Seeds, r.Queries, r.NonEmpty, r.Differ, r.Refused, r.OneErr, r.BothError, r.BothRefused)
	if len(r.OneErrCodes) > 0 {
		fmt.Println("one-sided SQLSTATEs (minusone/postgres):", r.OneErrCodes)
	}
	if err != nil {
		return err
	}
	if r.Differ+r.Refused+r.BothRefused > 0 {
		return fmt.Errorf("minusone and postgres disagree")
	}
	return nil
}
