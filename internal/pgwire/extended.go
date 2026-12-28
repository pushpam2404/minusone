package pgwire

import (
	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// maxNamed bounds what one client can make the server remember.
const maxNamed = 1000

type prepared struct {
	src  string
	stmt sql.Statement // nil for an empty query
	oids []int         // one per parameter
}

type portal struct {
	stmt    sql.Statement
	formats []int
	result  *engine.Result // set by the first Execute
	sent    int
}

func (c *conn) parse(d *decoder) error {
	name, src := d.str(), d.str()
	n := d.int16()
	var oids []int
	for i := 0; i < n && !d.bad; i++ {
		oids = append(oids, d.int32())
	}
	if err := d.done(); err != nil {
		return err
	}
	if _, ok := c.stmts[name]; ok && name != "" {
		return sql.Errorf("42P05", "prepared statement %q already exists", name)
	}
	if len(c.stmts) >= maxNamed {
		return sql.Errorf("54000", "too many prepared statements")
	}
	stmts, count, err := sql.ParseParams(src, nil)
	if err != nil {
		return err
	}
	if len(stmts) > 1 {
		return sql.Errorf("42601", "cannot insert multiple commands into a prepared statement")
	}
	// A view keeps its query text, where $1 would come back as NULL on restart.
	if count > 0 && len(stmts) == 1 {
		if _, ok := stmts[0].(*sql.CreateView); ok {
			return sql.Errorf("42P02", "a materialized view cannot use parameters")
		}
	}
	p := &prepared{src: src, oids: make([]int, max(count, len(oids)))}
	for i := range p.oids {
		if i < len(oids) {
			p.oids[i] = oids[i]
		}
		if p.oids[i] == 0 {
			p.oids[i] = oidText
		}
	}
	if len(stmts) == 1 {
		p.stmt = stmts[0]
	}
	c.stmts[name] = p
	c.send('1', nil)
	return nil
}

func (c *conn) statement(name string) (*prepared, error) {
	if p := c.stmts[name]; p != nil {
		return p, nil
	}
	return nil, sql.Errorf("26000", "prepared statement %q does not exist", name)
}

func (c *conn) portal(name string) (*portal, error) {
	if p := c.portals[name]; p != nil {
		return p, nil
	}
	return nil, sql.Errorf("34000", "portal %q does not exist", name)
}

func (c *conn) bind(d *decoder) error {
	name, from := d.str(), d.str()
	paramFormats := d.int16s()
	n := d.int16()
	var raw [][]byte // nil is NULL
	for i := 0; i < n && !d.bad; i++ {
		if size := d.int32(); size == -1 {
			raw = append(raw, nil)
		} else {
			raw = append(raw, d.take(size))
		}
	}
	formats := d.int16s()
	if err := d.done(); err != nil {
		return err
	}
	p, err := c.statement(from)
	if err != nil {
		return err
	}
	if _, ok := c.portals[name]; ok && name != "" {
		return sql.Errorf("42P03", "portal %q already exists", name)
	}
	if len(c.portals) >= maxNamed {
		return sql.Errorf("54000", "too many portals")
	}
	if len(raw) != len(p.oids) || len(paramFormats) > 1 && len(paramFormats) != len(raw) {
		return sql.Errorf("08P01", "bind supplies %d parameters, the statement needs %d", len(raw), len(p.oids))
	}
	binaryResults := false
	for _, f := range append(paramFormats, formats...) {
		if f != textFormat && f != binaryFormat {
			return sql.Errorf("08P01", "unknown format code %d", f)
		}
	}
	for _, f := range formats {
		binaryResults = binaryResults || f == binaryFormat
	}
	values := make([]value.Value, len(raw))
	for i, b := range raw {
		if b == nil {
			continue
		}
		if values[i], err = param(b, formatOf(paramFormats, i), p.oids[i]); err != nil {
			return err
		}
	}
	stmts, _, err := sql.ParseParams(p.src, values)
	if err != nil {
		return err
	}
	q := &portal{}
	if len(stmts) == 1 {
		q.stmt = stmts[0]
	}
	// Refuse a format we cannot produce before anything runs.
	if binaryResults {
		cols, err := c.columns(q.stmt)
		if err != nil {
			return err
		}
		if err := checkFormats(cols, formats); err != nil {
			return err
		}
		q.formats = formats
	}
	c.portals[name] = q
	c.send('2', nil)
	return nil
}

func (c *conn) columns(st sql.Statement) ([]flow.Column, error) {
	if st == nil {
		return nil, nil
	}
	return c.sess.Describe(st)
}

func (c *conn) describe(d *decoder) error {
	kind, name := d.byte(), d.str()
	if err := d.done(); err != nil {
		return err
	}
	var st sql.Statement
	var formats []int
	switch kind {
	case 'S':
		p, err := c.statement(name)
		if err != nil {
			return err
		}
		m := buffer{}.int16(len(p.oids))
		for _, oid := range p.oids {
			m = m.int32(oid)
		}
		c.send('t', m)
		st = p.stmt
	case 'P':
		p, err := c.portal(name)
		if err != nil {
			return err
		}
		st, formats = p.stmt, p.formats
	default:
		return sql.Errorf("08P01", "malformed Describe message")
	}
	cols, err := c.columns(st)
	if err != nil {
		return err
	}
	if cols == nil {
		c.send('n', nil)
		return nil
	}
	if err := checkFormats(cols, formats); err != nil {
		return err
	}
	c.send('T', rowDescription(cols, formats))
	return nil
}

func (c *conn) execute(d *decoder) error {
	name, limit := d.str(), d.int32()
	if err := d.done(); err != nil {
		return err
	}
	p, err := c.portal(name)
	if err != nil {
		return err
	}
	if p.stmt == nil {
		c.send('I', nil)
		return nil
	}
	if sub, ok := p.stmt.(*sql.Subscribe); ok {
		return c.subscribe(sub.Name)
	}
	if p.result == nil {
		if p.result, err = c.sess.Exec(p.stmt); err != nil {
			return err
		}
	}
	res := p.result
	if err := checkFormats(res.Columns, p.formats); err != nil {
		return err
	}
	rows := res.Rows[p.sent:]
	suspended := limit > 0 && len(rows) > limit
	if suspended {
		rows = rows[:limit]
	}
	for _, row := range rows {
		c.send('D', dataRow(res.Columns, row, p.formats))
	}
	p.sent += len(rows)
	if suspended {
		c.send('s', nil)
		return nil
	}
	c.send('C', buffer{}.str(res.Tag))
	return nil
}

func (c *conn) closeNamed(d *decoder) error {
	kind, name := d.byte(), d.str()
	if err := d.done(); err != nil {
		return err
	}
	switch kind {
	case 'S':
		delete(c.stmts, name)
	case 'P':
		delete(c.portals, name)
	default:
		return sql.Errorf("08P01", "malformed Close message")
	}
	c.send('3', nil)
	return nil
}
