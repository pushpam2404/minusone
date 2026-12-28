package pgwire

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/vfs"
)

type client struct {
	t *testing.T
	conn
	key []byte
}

func dial(t *testing.T, addr string) *client {
	t.Helper()
	nc, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { nc.Close() })
	nc.SetDeadline(time.Now().Add(10 * time.Second))
	return &client{t: t, conn: conn{nc: nc, r: bufio.NewReader(nc), w: bufio.NewWriter(nc)}}
}

func login(t *testing.T, addr string) *client {
	t.Helper()
	c := dial(t, addr)
	c.raw(buffer{}.int32(8).int32(sslRequest))
	if b, _ := c.r.ReadByte(); b != 'N' {
		t.Fatalf("SSL answer %q", b)
	}
	body := buffer{}.str("user").str("t")
	body = append(body, 0)
	c.raw(append(buffer{}.int32(len(body)+8).int32(protocol3), body...))
	for {
		m := c.recv()
		if m.kind == 'K' {
			c.key = m.body
		}
		if m.kind == 'Z' {
			return c
		}
	}
}

func (c *client) raw(b []byte) {
	c.w.Write(b)
	if err := c.w.Flush(); err != nil {
		c.t.Fatal(err)
	}
}

func (c *client) recv() message {
	c.t.Helper()
	m, err := readMessage(c.r)
	if err != nil {
		c.t.Fatal(err)
	}
	return m
}

// until reads up to and including the next message of the given kind and
// writes each as a short string.
func (c *client) until(kind byte) []string {
	c.t.Helper()
	c.w.Flush()
	var out []string
	for {
		m := c.recv()
		s := string(m.kind)
		switch m.kind {
		case 'C':
			s += " " + strings.TrimSuffix(string(m.body), "\x00")
		case 'Z', 'd':
			s += " " + string(m.body)
		case 'E':
			for _, f := range strings.Split(string(m.body), "\x00") {
				if strings.HasPrefix(f, "C") {
					s += " " + f[1:]
				}
			}
		case 'D':
			d := &decoder{b: m.body}
			for range d.int16() {
				if n := d.int32(); n < 0 {
					s += " null"
				} else {
					s += " " + string(d.take(n))
				}
			}
		}
		out = append(out, s)
		if m.kind == kind {
			return out
		}
	}
}

func (c *client) query(sql string, want ...string) {
	c.t.Helper()
	c.send('Q', buffer{}.str(sql))
	c.expect('Z', want...)
}

func (c *client) expect(kind byte, want ...string) {
	c.t.Helper()
	if got := c.until(kind); !slices.Equal(got, want) {
		c.t.Fatalf("got  %q\nwant %q", got, want)
	}
}

func TestProtocol(t *testing.T) {
	e, err := engine.Open(vfs.NewFaulty(rand.New(rand.NewPCG(1, 1))), kv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	served := make(chan error)
	go func() { served <- Serve(ctx, l, e, Options{}) }()
	defer func() {
		stop()
		if err := <-served; err != nil {
			t.Error(err)
		}
	}()
	addr := l.Addr().String()
	c := login(t, addr)

	c.query("create table t (id int primary key, name text); insert into t values (1, 'a')",
		"C CREATE TABLE", "C INSERT 0 1", "Z I")
	c.query("select id, name from t", "T", "D 1 a", "C SELECT 1", "Z I")
	c.query("", "I", "Z I")
	c.query("select nope from t", "E 42703", "Z I")

	// Extended: a binary int4 parameter, a NULL, and a row limit.
	c.send('P', append(buffer{}.str("ins").str("insert into t values ($1, $2)").int16(1), buffer{}.int32(oidInt4)...))
	c.send('B', buffer{}.str("").str("ins").int16(2).int16(1).int16(0).int16(2).int32(4).int32(2).int32(-1).int16(0))
	c.send('E', buffer{}.str("").int32(0))
	c.send('S', nil)
	c.expect('Z', "1", "2", "C INSERT 0 1", "Z I")
	c.send('P', buffer{}.str("").str("select id, name from t where id >= $1 order by id").int16(0))
	c.send('D', append(buffer{'S'}, 0))
	c.send('B', append(buffer{}.str("").str("").int16(0).int16(1).int32(1), '1', 0, 0))
	c.send('E', buffer{}.str("").int32(1))
	c.send('E', buffer{}.str("").int32(0))
	c.send('S', nil)
	c.expect('Z', "1", "t", "T", "2", "D 1 a", "s", "D 2 null", "C SELECT 2", "Z I")

	// An error skips everything up to Sync and aborts an open transaction.
	c.query("begin; insert into t values (3, 'c')", "C BEGIN", "C INSERT 0 1", "Z T")
	c.send('P', buffer{}.str("").str("selec").int16(0))
	c.send('E', buffer{}.str("").int32(0))
	c.send('S', nil)
	c.expect('Z', "E 42601", "Z E")
	c.query("commit", "C ROLLBACK", "Z I")
	c.query("select count(*) from t", "T", "D 2", "C SELECT 1", "Z I")

	c.query("insert into t values (9, $1)", "E 42P02", "Z I")
	// These keep their text, where a parameter would have no value later.
	for _, s := range []string{
		"create table u (a int default $1)", "create table u (a int check (a > $1))",
		"alter table t add x int default $1", "create materialized view u as select $1 from t",
	} {
		c.send('P', buffer{}.str("").str(s).int16(0))
		c.send('S', nil)
		c.expect('Z', "E 42P02", "Z I")
	}

	// A pipeline is one transaction: its error undoes what came before it.
	pipeline := func(stmts ...string) {
		for _, s := range stmts {
			c.send('P', buffer{}.str("").str(s).int16(0))
			c.send('B', buffer{}.str("").str("").int16(0).int16(0).int16(0))
			c.send('E', buffer{}.str("").int32(0))
		}
		c.send('S', nil)
	}
	pipeline("insert into t values (4, 'd')", "insert into t values (1, 'again')", "insert into t values (5, 'e')")
	c.expect('Z', "1", "2", "C INSERT 0 1", "1", "2", "E 23505", "Z I")
	pipeline("insert into t values (4, 'd')", "delete from t where id = 4")
	c.expect('Z', "1", "2", "C INSERT 0 1", "1", "2", "C DELETE 1", "Z I")
	pipeline("insert into t values (4, 'd')", "begin")
	c.expect('Z', "1", "2", "C INSERT 0 1", "1", "2", "C BEGIN", "Z T")
	pipeline("insert into t values (5, 'e')", "rollback", "select count(*) from t")
	c.expect('Z', "1", "2", "C INSERT 0 1", "1", "2", "C ROLLBACK", "1", "2", "D 2", "C SELECT 1", "Z I")

	// Subscribe: current rows, then commits, until cancelled.
	s := login(t, addr)
	s.send('Q', buffer{}.str("subscribe t"))
	s.expect('H', "H")
	s.expect('d', "d 3\t+1\t1\ta\n")
	s.expect('d', "d 3\t+1\t2\t\\N\n")
	c.query("delete from t where id = 1", "C DELETE 1", "Z I")
	got := s.until('d')[0]
	if !strings.HasSuffix(got, "\t-1\t1\ta\n") {
		t.Fatalf("change %q", got)
	}
	canceller := dial(t, addr)
	canceller.raw(append(buffer{}.int32(16).int32(cancelRequest), s.key...))
	s.expect('Z', "E 57014", "Z I")
	s.query("select count(*) from t", "T", "D 1", "C SELECT 1", "Z I")

	// The extended protocol sends Sync behind Execute; it waits for the stream.
	x := login(t, addr)
	x.send('P', buffer{}.str("").str("subscribe t").int16(0))
	x.send('B', buffer{}.str("").str("").int16(0).int16(0).int16(0))
	x.send('E', buffer{}.str("").int32(0))
	x.send('S', nil)
	x.expect('d', "1", "2", "H", "d 4\t+1\t2\t\\N\n")
	dial(t, addr).raw(append(buffer{}.int32(16).int32(cancelRequest), x.key...))
	x.expect('Z', "E 57014", "Z I")

	// An oversized message ends only that connection.
	big := login(t, addr)
	big.raw(binary.BigEndian.AppendUint32([]byte{'Q'}, maxMessage+1))
	big.expect('E', "E 54000")
	if _, err := big.r.ReadByte(); err != io.EOF {
		t.Fatalf("connection stayed open: %v", err)
	}
	// A client that hangs up mid-stream must not block shutdown.
	gone := login(t, addr)
	gone.send('Q', buffer{}.str("subscribe t"))
	gone.expect('H', "H")
	gone.nc.Close()
}
