package cdc

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
)

const maxMessage = 1 << 30

// pgError is an ErrorResponse from the server.
type pgError struct{ code, message, detail string }

func (e *pgError) Error() string {
	s := fmt.Sprintf("postgres: %s (SQLSTATE %s)", e.message, e.code)
	if e.detail != "" {
		s += ": " + e.detail
	}
	return s
}

// netError marks a failure of the connection itself, which is worth retrying.
type netError struct{ err error }

func (e netError) Error() string { return "postgres connection: " + e.err.Error() }
func (e netError) Unwrap() error { return e.err }

func retryable(err error) bool {
	if pe, ok := errors.AsType[*pgError](err); ok {
		switch pe.code {
		case "57P01", "57P02", "57P03", "53300", "55006":
			return true
		}
		return false
	}
	_, ok := errors.AsType[netError](err)
	return ok
}

type dsn struct {
	network, address, host string
	user, password, db     string
	sslmode                string
	roots                  *x509.CertPool // nil means the system roots
}

func parseURL(raw string) (dsn, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// url.Error repeats the input, password included.
		return dsn{}, errors.New("cannot parse the postgres URL (percent-encode special characters in the password)")
	}
	if u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return dsn{}, fmt.Errorf("postgres URL must start with postgres://")
	}
	q := u.Query()
	d := dsn{network: "tcp", host: u.Hostname(), db: path.Base("/" + u.Path), user: u.User.Username()}
	d.password, _ = u.User.Password()
	port := u.Port()
	if h := q.Get("host"); h != "" {
		d.host = h
	}
	if p := q.Get("port"); p != "" {
		port = p
	}
	if port == "" {
		port = "5432"
	}
	if d.host == "" {
		d.host = "localhost"
	}
	if d.user == "" {
		d.user = "postgres"
	}
	if d.db == "/" {
		d.db = d.user
	}
	d.address = net.JoinHostPort(d.host, port)
	if strings.HasPrefix(d.host, "/") {
		d.network, d.address = "unix", d.host+"/.s.PGSQL."+port
	}
	err = d.parseTLS(q)
	return d, err
}

type conn struct {
	nc  net.Conn
	r   *bufio.Reader
	wmu sync.Mutex
}

// connect opens a logical replication connection, which also runs plain SQL.
func connect(ctx context.Context, d dsn) (*conn, error) {
	c, err := dial(ctx, d)
	// 28000 is pg_hba.conf turning the TLS connection away, before any password.
	pe, _ := errors.AsType[*pgError](err)
	if d.sslmode == "prefer" && (errors.Is(err, errHandshake) || pe != nil && pe.code == "28000") {
		d.sslmode = "disable"
		return dial(ctx, d)
	}
	return c, err
}

func dial(ctx context.Context, d dsn) (*conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	nc, err := (&net.Dialer{}).DialContext(ctx, d.network, d.address)
	if err != nil {
		return nil, netError{err}
	}
	stop := context.AfterFunc(ctx, func() { nc.Close() })
	defer stop()
	raw := nc
	if d.sslmode != "disable" {
		if nc, err = startTLS(nc, d); err != nil {
			raw.Close()
			return nil, err
		}
	}
	c := &conn{nc: nc, r: bufio.NewReaderSize(nc, 1<<16)}
	if err := c.startup(d); err != nil {
		nc.Close()
		return nil, err
	}
	return c, nil
}

func (c *conn) startup(d dsn) error {
	body := binary.BigEndian.AppendUint32(nil, 3<<16)
	for _, kv := range [][2]string{
		{"user", d.user}, {"database", d.db}, {"replication", "database"}, {"application_name", "minusone"},
		// The text form of values depends on these.
		{"client_encoding", "UTF8"}, {"DateStyle", "ISO"}, {"TimeZone", "UTC"},
		// Fail rather than copy only the rows a policy lets through.
		{"row_security", "off"},
		// A large copy waits on this side between batches.
		{"statement_timeout", "0"}, {"idle_in_transaction_session_timeout", "0"},
	} {
		body = append(append(append(append(body, kv[0]...), 0), kv[1]...), 0)
	}
	body = append(body, 0)
	if err := c.write(append(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4)), body...)); err != nil {
		return err
	}
	if err := c.authenticate(d); err != nil {
		return err
	}
	for {
		typ, msg, err := c.read()
		if err != nil {
			return err
		}
		switch typ {
		case 'Z':
			return nil
		case 'E':
			return serverError(msg)
		}
	}
}

func (c *conn) write(b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.nc.SetWriteDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.nc.Write(b); err != nil {
		return netError{err}
	}
	return nil
}

func (c *conn) send(typ byte, body []byte) error {
	head := binary.BigEndian.AppendUint32([]byte{typ}, uint32(len(body)+4))
	return c.write(append(head, body...))
}

func (c *conn) read() (byte, []byte, error) {
	var head [5]byte
	if _, err := io.ReadFull(c.r, head[:]); err != nil {
		return 0, nil, netError{err}
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n < 4 || n > maxMessage {
		return 0, nil, fmt.Errorf("postgres sent a message of %d bytes", n)
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(c.r, body); err != nil {
		return 0, nil, netError{err}
	}
	return head[0], body, nil
}

func serverError(b []byte) error {
	e := &pgError{}
	for _, f := range strings.Split(string(b), "\x00") {
		if f == "" {
			continue
		}
		switch f[0] {
		case 'C':
			e.code = f[1:]
		case 'M':
			e.message = f[1:]
		case 'D':
			e.detail = f[1:]
		}
	}
	return e
}

// query runs one statement. A nil field is NULL.
func (c *conn) query(sql string) (rows [][]*string, err error) {
	err = c.each(sql, func(row []*string) error {
		rows = append(rows, row)
		return nil
	})
	return rows, err
}

// each runs one statement and hands over its rows as they arrive. After an error
// from fn the rest are read and dropped, so that the connection stays usable.
func (c *conn) each(sql string, fn func([]*string) error) error {
	if err := c.send('Q', append([]byte(sql), 0)); err != nil {
		return err
	}
	var failed error
	for {
		typ, msg, err := c.read()
		if err != nil {
			return err
		}
		switch typ {
		case 'D':
			d := &decoder{b: msg}
			row := make([]*string, d.uint16())
			for i := range row {
				if n := int32(d.uint32()); n >= 0 {
					s := string(d.take(int(n)))
					row[i] = &s
				}
			}
			if d.bad {
				return errMalformed
			}
			if failed == nil {
				failed = fn(row)
			}
		case 'E':
			failed = serverError(msg)
		case 'Z':
			return failed
		}
	}
}
