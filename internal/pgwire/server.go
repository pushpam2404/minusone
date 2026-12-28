// Package pgwire serves a database over version 3 of the Postgres protocol.
package pgwire

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/binary"
	"io"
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

type server struct {
	e    *engine.Engine
	stop context.CancelFunc

	mu      sync.Mutex
	conns   map[uint32]*conn
	nextPID uint32
	dead    error // why the store stopped
}

// Serve answers clients on l until ctx ends, which returns nil, or until the
// store stops after an I/O error, which returns that error. It closes l, and
// returns only when no connection is using the engine.
func Serve(ctx context.Context, l net.Listener, e *engine.Engine) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	s := &server{e: e, stop: stop, conns: map[uint32]*conn{}}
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
	defer nc.Close()
	defer context.AfterFunc(ctx, func() { nc.Close() })()

	c := &conn{
		srv: s, nc: nc, r: bufio.NewReader(nc), w: bufio.NewWriter(nc),
		in: make(chan message, 16), quit: make(chan struct{}), cancel: make(chan struct{}, 1),
		stmts: map[string]*prepared{}, portals: map[string]*portal{},
	}
	defer close(c.quit)
	defer func() {
		if p := recover(); p != nil {
			log.Printf("pgwire: connection from %s: panic: %v\n%s", nc.RemoteAddr(), p, debug.Stack())
			c.sendError("FATAL", sql.Errorf("XX000", "internal error: %v", p))
			c.w.Flush()
		}
	}()

	nc.SetDeadline(time.Now().Add(startupLimit))
	if !c.startup() {
		return
	}
	nc.SetDeadline(time.Time{})
	defer s.unregister(c)
	c.sess = s.e.Session()
	go c.read()
	c.serve()
}

func (s *server) register(c *conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextPID++
	c.pid = s.nextPID
	var b [4]byte
	rand.Read(b[:])
	c.secret = binary.BigEndian.Uint32(b[:])
	s.conns[c.pid] = c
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

// startup reports whether the client is now logged in. Anyone who can reach the
// port is trusted.
func (c *conn) startup() bool {
	// A client may ask for SSL and then GSS before it gives up on encryption.
	for range 3 {
		var head [8]byte
		if _, err := io.ReadFull(c.r, head[:]); err != nil {
			return false
		}
		size := binary.BigEndian.Uint32(head[:])
		code := binary.BigEndian.Uint32(head[4:])
		if size < 8 || size > maxStartup {
			return false
		}
		body := make([]byte, size-8)
		if _, err := io.ReadFull(c.r, body); err != nil {
			return false
		}
		switch {
		case code == sslRequest || code == gssRequest:
			c.w.WriteByte('N')
			if c.w.Flush() != nil {
				return false
			}
		case code == cancelRequest:
			if len(body) == 8 {
				c.srv.cancelConn(binary.BigEndian.Uint32(body), binary.BigEndian.Uint32(body[4:]))
			}
			return false
		case code>>16 != 3:
			c.sendError("FATAL", sql.Errorf(sql.CodeUnsupported, "unsupported protocol version"))
			c.w.Flush()
			return false
		default:
			return c.welcome(code, body)
		}
	}
	return false
}

func (c *conn) welcome(version uint32, body []byte) bool {
	var unknown []string
	fields := strings.Split(string(body), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		if strings.HasPrefix(fields[i], "_pq_.") {
			unknown = append(unknown, fields[i])
		}
	}
	if version != protocol3 || len(unknown) > 0 {
		m := buffer{}.int32(protocol3).int32(len(unknown))
		for _, name := range unknown {
			m = m.str(name)
		}
		c.send('v', m)
	}
	c.srv.register(c)
	c.send('R', buffer{}.int32(0))
	for _, p := range [][2]string{
		{"server_version", "17.0"}, {"server_encoding", "UTF8"}, {"client_encoding", "UTF8"},
		{"DateStyle", "ISO, MDY"}, {"TimeZone", "UTC"},
		{"integer_datetimes", "on"}, {"standard_conforming_strings", "on"},
	} {
		c.send('S', buffer{}.str(p[0]).str(p[1]))
	}
	c.send('K', buffer{}.int32(int(c.pid)).int32(int(c.secret)))
	c.ready()
	return true
}
