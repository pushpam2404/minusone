package pgwire

import (
	"bufio"
	"errors"
	"log"
	"net"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
)

// errGone ends a connection that the client has already abandoned.
var errGone = errors.New("client is gone")

type conn struct {
	srv  *server
	nc   net.Conn
	r    *bufio.Reader
	w    *bufio.Writer
	sess *engine.Session

	in      chan message // filled by read, closed when the client stops
	readErr error        // set before in is closed
	quit    chan struct{}
	pending []message // taken off in too early, by a subscription or by peek
	gone    bool

	user        string
	pid, secret uint32
	cancel      chan struct{}

	stmts    map[string]*prepared
	portals  map[string]*portal
	skipping bool // after an extended protocol error, until Sync
	implicit bool // the open transaction is a pipeline's and ends at its Sync
}

// read runs on its own goroutine so that a streaming subscription notices a
// client that hangs up.
func (c *conn) read() {
	defer close(c.in)
	for {
		m, err := readMessage(c.r)
		if err != nil {
			c.readErr = err
			return
		}
		select {
		case c.in <- m:
		case <-c.quit:
			return
		}
	}
}

func (c *conn) next() (message, bool) {
	if len(c.pending) > 0 {
		m := c.pending[0]
		c.pending = c.pending[1:]
		return m, true
	}
	m, ok := <-c.in
	return m, ok
}

// peek waits for the next message and leaves it there. 0 is the end.
func (c *conn) peek() byte {
	m, ok := c.next()
	if !ok {
		return 0
	}
	c.pending = slices.Insert(c.pending, 0, m)
	return m.kind
}

func (c *conn) serve() {
	for !c.gone {
		m, ok := c.next()
		if !ok {
			var bad *sql.Error
			if errors.As(c.readErr, &bad) {
				c.sendError("FATAL", bad)
				c.w.Flush()
			}
			return
		}
		if c.skipping && m.kind != 'S' && m.kind != 'X' {
			continue
		}
		d := &decoder{b: m.body}
		switch m.kind {
		case 'X':
			return
		case 'Q':
			c.simple(d)
		case 'P':
			c.extended(c.parse(d))
		case 'B':
			c.extended(c.bind(d))
		case 'D':
			c.extended(c.describe(d))
		case 'E':
			c.extended(c.execute(d))
		case 'C':
			c.extended(c.closeNamed(d))
		case 'H':
			c.w.Flush()
		case 'S':
			c.skipping = false
			if err := c.endPipeline(); err != nil {
				c.fail(err)
			}
			if c.sess.Status() == 'I' {
				clear(c.portals)
			}
			c.ready()
		case 'd', 'c', 'f': // stray COPY data is ignored, as Postgres does
		default:
			c.sendError("FATAL", sql.Errorf("08P01", "unsupported message type %q", m.kind))
			c.w.Flush()
			return
		}
	}
}

func (c *conn) extended(err error) {
	if err != nil {
		c.skipping = true
		c.fail(err)
	}
}

func (c *conn) simple(d *decoder) {
	src := d.str()
	clear(c.portals)
	delete(c.stmts, "")
	err := c.endPipeline()
	if err == nil {
		err = c.script(d, src)
	}
	if err != nil {
		c.fail(err)
	}
	c.ready()
}

func (c *conn) script(d *decoder, src string) error {
	if err := d.done(); err != nil {
		return err
	}
	if !utf8.ValidString(src) {
		return sql.Errorf("22021", "invalid byte sequence for encoding UTF8")
	}
	if answer, err := c.catalog(src); answer != nil || err != nil {
		if err == nil {
			c.sendResult(answer)
		}
		return err
	}
	stmts, params, err := sql.ParseParams(src, nil)
	if err != nil {
		return catalogError(src, err)
	}
	// ParseParams reads a missing parameter as NULL, which must never be run.
	if params > 0 {
		return sql.Errorf("42P02", "there is no parameter $1")
	}
	if len(stmts) == 0 {
		c.send('I', nil)
		return nil
	}
	if sub, ok := stmts[0].(*sql.Subscribe); ok && len(stmts) == 1 {
		return c.subscribe(sub.Name)
	}
	return catalogError(src, c.run(stmts))
}

// run executes the statements of one message. As in Postgres, several of them
// are one transaction unless the text itself says otherwise.
func (c *conn) run(stmts []sql.Statement) (err error) {
	if len(stmts) > 1 && slices.ContainsFunc(stmts, isSubscribe) {
		return sql.Errorf(sql.CodeUnsupported, "SUBSCRIBE must be the only statement in its message")
	}
	implicit := false // a transaction this message opened by itself
	defer func() {
		if err != nil && implicit {
			c.sess.Exec(&sql.Rollback{})
		}
	}()
	for i, st := range stmts {
		switch st.(type) {
		case *sql.Begin, *sql.Commit, *sql.Rollback:
			// BEGIN turns the implicit transaction into an ordinary one.
			implicit = false
		default:
			if len(stmts) > 1 && c.sess.Status() == 'I' {
				if _, err := c.sess.Exec(&sql.Begin{}); err != nil {
					return err
				}
				implicit = true
			}
		}
		res, err := c.sess.Exec(st)
		if err != nil {
			return err
		}
		// Commit first, so a failure replaces the last statement's success.
		if implicit && i == len(stmts)-1 {
			if _, err := c.sess.Exec(&sql.Commit{}); err != nil {
				return err
			}
		}
		c.sendResult(res)
	}
	return nil
}

func isSubscribe(st sql.Statement) bool {
	_, ok := st.(*sql.Subscribe)
	return ok
}

func (c *conn) sendResult(res *engine.Result) {
	if res.Columns != nil {
		c.send('T', rowDescription(res.Columns, nil))
		for _, row := range res.Rows {
			c.send('D', dataRow(res.Columns, row, nil))
		}
	}
	c.send('C', buffer{}.str(res.Tag))
}

// ready ends a request: the client may send the next one.
func (c *conn) ready() {
	c.send('Z', buffer{c.status()})
	c.w.Flush()
}

func (c *conn) status() byte {
	if c.sess == nil {
		return 'I'
	}
	return c.sess.Status()
}

// fail reports err and, inside a transaction block, aborts the transaction.
func (c *conn) fail(err error) {
	if errors.Is(err, errGone) {
		c.gone = true
		return
	}
	if c.sess.Status() == 'T' {
		// A session only marks itself failed for errors from Exec, and many
		// errors start here. SUBSCRIBE through Exec always fails.
		c.sess.Exec(&sql.Subscribe{})
	}
	c.sendError("ERROR", err)
	c.w.Flush()
	var expected *sql.Error
	if !errors.As(err, &expected) {
		c.srv.probe()
	}
}

func (c *conn) sendError(severity string, err error) {
	code, position := "XX000", 0
	var se *sql.Error
	switch {
	case errors.As(err, &se):
		code, position = se.Code, se.Pos
	case errors.Is(err, kv.ErrCorrupt):
		code = "XX001"
	}
	message := err.Error()
	if se == nil {
		// An engine panic carries its stack, which is for the log and not the client.
		log.Printf("pgwire: %s: %s", c.nc.RemoteAddr(), message)
		message, _, _ = strings.Cut(message, "\n")
	}
	field := func(m buffer, tag byte, v string) buffer {
		return append(m, tag).str(strings.ReplaceAll(v, "\x00", ""))
	}
	m := field(buffer{}, 'S', severity)
	m = field(m, 'V', severity)
	m = field(m, 'C', code)
	m = field(m, 'M', message)
	if position > 0 {
		m = field(m, 'P', itoa(position))
	}
	c.send('E', append(m, 0))
}
