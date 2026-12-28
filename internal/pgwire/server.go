// Package pgwire serves a database over version 3 of the Postgres protocol.
package pgwire

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/binary"
	"log"
	"net"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/sql"
)

const (
	protocol3     = 3 << 16
	cancelRequest = 80877102
	sslRequest    = 80877103
	gssRequest    = 80877104

	maxStartup   = 10_000
	startupLimit = 10 * time.Second
)

// Options are the ways a server can be restricted. The zero value trusts every
// client, in plain text, up to 100 at once.
type Options struct {
	Password       string      // if set, clients must log in with it (SCRAM-SHA-256)
	TLS            *tls.Config // if set, clients that ask for TLS get it
	MaxConnections int
}

type server struct {
	e     *engine.Engine
	stop  context.CancelFunc
	opts  Options
	scram *scram // nil without a password

	mu      sync.Mutex
	conns   map[uint32]*conn
	nextPID uint32
	dead    error // why the store stopped
}

// Serve answers clients on l until ctx ends, which returns nil, or until the
// store stops after an I/O error, which returns that error. It closes l, and
// returns only when no connection is using the engine.
func Serve(ctx context.Context, l net.Listener, e *engine.Engine, opts Options) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	if opts.MaxConnections <= 0 {
		opts.MaxConnections = 100
	}
	s := &server{e: e, stop: stop, opts: opts, conns: map[uint32]*conn{}}
	if opts.Password != "" {
		var err error
		if s.scram, err = newScram(opts.Password); err != nil {
			l.Close()
			return err
		}
	}
	defer context.AfterFunc(ctx, func() { l.Close() })()

	var wg sync.WaitGroup
	var failed error
	for ctx.Err() == nil {
		nc, err := l.Accept()
		if err == nil {
			wg.Go(func() { s.handle(ctx, nc) })
			continue
		}
		if ctx.Err() != nil {
			break
		}
		if ne, ok := err.(net.Error); !ok || !ne.Timeout() && !isTransient(err) {
			failed = err
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	wg.Wait()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dead != nil {
		return s.dead
	}
	return failed
}

// Running out of file descriptors must not take the server down.
func isTransient(err error) bool { return strings.Contains(err.Error(), "too many open files") }

// probe stops the server if the store can no longer write.
func (s *server) probe() {
	err := s.e.Flush()
	if err == nil {
		return
	}
	s.mu.Lock()
	s.dead = err
	s.mu.Unlock()
	s.stop()
}

func (s *server) handle(ctx context.Context, nc net.Conn) {
	defer context.AfterFunc(ctx, func() { nc.Close() })()

	c := &conn{
		srv: s, nc: nc, r: bufio.NewReader(nc), w: bufio.NewWriter(nc),
		in: make(chan message, 16), quit: make(chan struct{}), cancel: make(chan struct{}, 1),
		stmts: map[string]*prepared{}, portals: map[string]*portal{},
	}
	// c.nc, not nc: after a TLS upgrade closing it says goodbye properly.
	defer func() { c.nc.Close() }()
	defer close(c.quit)
	defer func() {
		if p := recover(); p != nil {
			log.Printf("pgwire: connection from %s: panic: %v\n%s", nc.RemoteAddr(), p, debug.Stack())
			c.sendError("FATAL", sql.Errorf("XX000", "internal error: %v", p))
			c.w.Flush()
		}
	}()

	defer s.unregister(c)
	nc.SetDeadline(time.Now().Add(startupLimit))
	if !c.startup() {
		return
	}
	nc.SetDeadline(time.Time{})
	c.sess = s.e.Session()
	go c.read()
	c.serve()
}

// register reports false when the server is full.
func (s *server) register(c *conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.conns) >= s.opts.MaxConnections {
		return false
	}
	s.nextPID++
	c.pid = s.nextPID
	var b [4]byte
	rand.Read(b[:])
	c.secret = binary.BigEndian.Uint32(b[:])
	s.conns[c.pid] = c
	return true
}

func (s *server) unregister(c *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.conns, c.pid)
}

func (s *server) cancelConn(pid, secret uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c := s.conns[pid]; c != nil && c.secret == secret {
		select {
		case c.cancel <- struct{}{}:
		default:
		}
	}
}
