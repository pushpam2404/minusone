// Package cdc keeps engine tables equal to the tables of a Postgres publication
// through logical replication.
package cdc

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/pushpam2404/minusone/internal/engine"
)

// Config names what to follow.
type Config struct{ URL, Publication, Slot string }

var slotName = regexp.MustCompile(`^[a-z0-9_]{1,63}$`)

type follower struct {
	e      *engine.Engine
	c      Config
	d      dsn
	origin string // also the name the position is stored under
	log    func(string, ...any)

	required map[column]bool // NOT NULL upstream, as of the last describe
	warned   map[column]bool // columns already logged as holding NULL for NaN or infinity
}

// Follow copies the published tables on its first run and then applies every
// change until ctx ends. It reconnects after network errors and returns any
// error that trying again cannot fix.
func Follow(ctx context.Context, e *engine.Engine, c Config, log func(string, ...any)) error {
	d, err := parseURL(c.URL)
	if err != nil {
		return err
	}
	if !slotName.MatchString(c.Slot) {
		return fmt.Errorf("slot name %q may only hold a-z, 0-9 and _", c.Slot)
	}
	f := &follower{e: e, c: c, d: d, origin: "postgres publication " + c.Publication, log: log, warned: map[column]bool{}}
	const first, most = 100 * time.Millisecond, 30 * time.Second
	wait := first
	for {
		err := f.session(ctx, func() { wait = first })
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !retryable(err) {
			return err
		}
		log("cdc: %v, retrying in %v", err, wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, most)
	}
}

// session runs one connection until it fails.
func (f *follower) session(ctx context.Context, streaming func()) error {
	c, err := connect(ctx, f.d)
	if err != nil {
		return err
	}
	defer c.nc.Close()
	stop := context.AfterFunc(ctx, func() { c.nc.Close() })
	defer stop()

	pos, err := f.e.Position(f.origin)
	if err != nil {
		return err
	}
	slot, err := c.query("SELECT plugin, database = current_database(), confirmed_flush_lsn FROM pg_replication_slots WHERE slot_name = " + literal(f.c.Slot))
	if err != nil {
		return err
	}
	if len(slot) > 0 && (text(slot[0][0]) != "pgoutput" || text(slot[0][1]) != "t") {
		return fmt.Errorf("replication slot %q belongs to something else", f.c.Slot)
	}
	switch {
	case pos == 0:
		if len(slot) > 0 {
			f.log("cdc: the first copy was interrupted, dropping slot %s and starting over", f.c.Slot)
			if _, err := c.query("DROP_REPLICATION_SLOT " + f.c.Slot + " WAIT"); err != nil {
				return err
			}
		}
		if pos, err = f.snapshot(c); err != nil {
			return err
		}
	case len(slot) == 0:
		return fmt.Errorf("replication slot %q is gone, so changes may have been lost: sync again from an empty database", f.c.Slot)
	default:
		confirmed, err := parseLSN(text(slot[0][2]))
		if err != nil {
			return err
		}
		if confirmed > pos {
			return fmt.Errorf("replication slot %q is at %s, past the %s stored here, so changes may have been lost: sync again from an empty database", f.c.Slot, formatLSN(confirmed), formatLSN(pos))
		}
		tables, err := f.describe(c)
		if err != nil {
			return err
		}
		if err := checkSchema(f.e, f.origin, tables); err != nil {
			return err
		}
	}
	return f.stream(ctx, c, pos, streaming)
}

func parseLSN(s string) (uint64, error) {
	hi, lo, ok := strings.Cut(s, "/")
	h, err := strconv.ParseUint(hi, 16, 32)
	l, err2 := strconv.ParseUint(lo, 16, 32)
	if !ok || err != nil || err2 != nil {
		return 0, errors.New("bad LSN from postgres: " + s)
	}
	return h<<32 | l, nil
}

func formatLSN(n uint64) string { return fmt.Sprintf("%X/%X", n>>32, uint32(n)) }
