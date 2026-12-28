package main

import (
	"context"
	"crypto/tls"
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
	listen := flags.String("listen", "127.0.0.1:5433", "address for Postgres clients; other than loopback needs MINUSONE_PASSWORD")
	cert := flags.String("tls-cert", "", "certificate file (PEM); with -tls-key, clients can use TLS")
	key := flags.String("tls-key", "", "private key file (PEM) of -tls-cert")
	maxConnections := flags.Int("max-connections", 100, "most clients logged in at once")
	follow := flags.String("follow", os.Getenv("MINUSONE_FOLLOW"), "URL of a Postgres database to follow, or set MINUSONE_FOLLOW to keep the password out of the process list")
	publication := flags.String("publication", "minusone", "publication to follow")
	slot := flags.String("slot", "minusone", "replication slot to create and use")
	flags.Parse(args)

	opts, err := serverOptions(*listen, *cert, *key, *maxConnections)
	if err != nil {
		return err
	}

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
	err = pgwire.Serve(ctx, l, e, opts)
	stop()
	following.Wait()
	if err := errors.Join(followErr, err); err != nil {
		return err
	}
	// Flush fails if the store has stopped, even if no client saw it happen.
	upkeep.Wait()
	return e.Flush()
}

// serverOptions reads the password from the environment, where it stays out of
// the process list, and refuses to offer an open database to the network.
func serverOptions(listen, cert, key string, maxConnections int) (pgwire.Options, error) {
	opts := pgwire.Options{Password: os.Getenv("MINUSONE_PASSWORD"), MaxConnections: maxConnections}
	if maxConnections < 1 {
		return opts, errors.New("-max-connections must be at least 1")
	}
	if opts.Password == "" {
		addr, err := net.ResolveTCPAddr("tcp", listen)
		if err != nil {
			return opts, err
		}
		if !addr.IP.IsLoopback() {
			return opts, fmt.Errorf("refusing to listen on %q without a password: set MINUSONE_PASSWORD, or listen on 127.0.0.1", listen)
		}
	}
	if (cert == "") != (key == "") {
		return opts, errors.New("-tls-cert and -tls-key go together")
	}
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return opts, err
		}
		opts.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	}
	return opts, nil
}
