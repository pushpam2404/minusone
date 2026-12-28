package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/pushpam2404/minusone/internal/cdc"
	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/pgwire"
	"github.com/pushpam2404/minusone/internal/vfs"
)

func serve(args []string) (err error) {
	flags := flag.NewFlagSet("serve", flag.ExitOnError)
	data := flags.String("data", "./data", "directory that holds the database")
	listen := flags.String("listen", "127.0.0.1:5433", "address for Postgres clients; there is no password")
	follow := flags.String("follow", os.Getenv("MINUSONE_FOLLOW"), "URL of a Postgres database to follow, or set MINUSONE_FOLLOW to keep the password out of the process list")
	publication := flags.String("publication", "minusone", "publication to follow")
	slot := flags.String("slot", "minusone", "replication slot to create and use")
	flags.Parse(args)

	fs, err := vfs.Dir(*data)
	if err != nil {
		return err
	}
	// The lock is on the directory itself, so there is no lock file to clean up.
	// It is taken before Open because recovery changes files.
	lock, err := os.Open(*data)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("cannot lock %s, is another minusone using it? %w", *data, err)
	}

	e, err := engine.Open(fs, kv.Options{})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, e.Close()) }()
	var upkeep sync.WaitGroup
	e.Background = upkeep.Go
	defer upkeep.Wait()

	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	fmt.Fprintf(os.Stderr, "minusone: listening on %s, data in %s\n", l.Addr(), *data)
	var following sync.WaitGroup
	var followErr error
	if *follow != "" {
		following.Go(func() {
			c := cdc.Config{URL: *follow, Publication: *publication, Slot: *slot}
			err := cdc.Follow(ctx, e, c, func(format string, args ...any) {
				fmt.Fprintf(os.Stderr, "minusone: "+format+"\n", args...)
			})
			if ctx.Err() == nil {
				followErr = fmt.Errorf("following postgres: %w", err)
				stop()
			}
		})
	}
	err = pgwire.Serve(ctx, l, e)
	stop()
	following.Wait()
	if err := errors.Join(followErr, err); err != nil {
		return err
	}
	// Flush fails if the store has stopped, even if no client saw it happen.
	upkeep.Wait()
	return e.Flush()
}
