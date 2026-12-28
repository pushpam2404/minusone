package pgwire

import (
	"slices"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// maxNamed bounds what one client can make the server remember.
const maxNamed = 1000

type prepared struct {
	src    string
	stmt   sql.Statement  // nil for an empty query
	answer *engine.Result // a catalog query, answered without the engine
	oids   []int          // one per parameter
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
	answer, err := c.catalog(src)
	if err != nil {
		return err
	}
	if answer != nil {
		c.stmts[name] = &prepared{src: src, answer: answer}
		c.send('1', nil)
		return nil
	}
	stmts, count, err := sql.ParseParams(src, nil)
	if err != nil {
		return catalogError(src, err)
	}
	if len(stmts) > 1 {
		return sql.Errorf("42601", "cannot insert multiple commands into a prepared statement")
	}
	// These keep the text of a query, default or check, where $1 would later be NULL.
	if count > 0 && len(stmts) == 1 {
		switch stmts[0].(type) {
		case *sql.CreateView, *sql.CreateTable, *sql.AlterTable:
			return sql.Errorf("42P02", "a statement that defines a table or view cannot use parameters")
		}
	}
	p := &prepared{src: src, oids: c.paramOIDs(src, oids, count)}
	if len(stmts) == 1 {
		p.stmt = stmts[0]
	}
	c.stmts[name] = p
	c.send('1', nil)
	return nil
}

// paramOIDs keeps the types the client gave and infers the rest, so that the
// client is told, and sends, what the statement expects.
func (c *conn) paramOIDs(src string, given []int, count int) []int {
	oids := make([]int, max(count, len(given)))
	copy(oids, given)
	if !slices.Contains(oids, 0) {
		return oids
	}
	types := c.sess.ParamTypes(src, len(oids))
	for i := range oids {
		if oids[i] != 0 {
			continue
		}
		oids[i] = oidText
		if i < len(types) && types[i].Kind != value.Null {
			oids[i], _, _ = wireType(types[i])
		}
	}
	return oids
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
	for _, f := range slices.Concat(paramFormats, formats) {
		if f != textFormat && f != binaryFormat {
			return sql.Errorf("08P01", "unknown format code %d", f)
		}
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
	q := &portal{formats: formats}
	if p.answer != nil {
		// Asked again, so that a statement kept for later does not go stale.
		if q.result, err = c.catalog(p.src); err != nil {
			return err
		}
	} else {
		stmts, _, err := sql.ParseParams(p.src, values)
		if err != nil {
			return catalogError(p.src, err)
		}
		if len(stmts) == 1 {
			q.stmt = stmts[0]
		}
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
	var answer *engine.Result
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
		st, answer = p.stmt, p.answer
	case 'P':
		p, err := c.portal(name)
		if err != nil {
			return err
		}
		st, formats = p.stmt, p.formats
		if p.stmt == nil {
			answer = p.result
		}
	default:
		return sql.Errorf("08P01", "malformed Describe message")
	}
	cols, err := c.columns(st)
	if err != nil {
		return err
	}
	if answer != nil {
		cols = answer.Columns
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
	if p.stmt == nil && p.result == nil {
		c.send('I', nil)
		return nil
	}
	if sub, ok := p.stmt.(*sql.Subscribe); ok {
		return c.subscribe(sub.Name)
	}
	if p.result == nil {
		if err := c.startPipeline(p.stmt); err != nil {
			return err
		}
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

// startPipeline makes the statements a client sends before one Sync a single
// transaction, as Postgres does. A statement with its own Sync commits by itself.
func (c *conn) startPipeline(st sql.Statement) error {
	switch st.(type) {
	case *sql.Begin, *sql.Commit, *sql.Rollback:
		c.implicit = false
		return nil
	}
	if c.sess.Status() != 'I' || c.peek() == 'S' {
		return nil
	}
	_, err := c.sess.Exec(&sql.Begin{})
	c.implicit = err == nil
	return err
}

// endPipeline commits what startPipeline began, or rolls it back if it failed.
func (c *conn) endPipeline() error {
	if !c.implicit {
		return nil
	}
	c.implicit = false
	_, err := c.sess.Exec(&sql.Commit{})
	return err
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
