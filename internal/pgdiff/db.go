package pgdiff

import (
	"errors"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sim"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

// pair is the same database kept twice.
type pair struct {
	e  *engine.Engine
	s  *engine.Session
	pg *conn
}

func newPair(pg *conn, seed uint64) (*pair, error) {
	e, err := engine.Open(vfs.NewFaulty(rand.New(rand.NewPCG(seed, 0x6469736b))), kv.Options{})
	if err != nil {
		return nil, err
	}
	e.LoadChunk = 7
	p := &pair{e: e, s: e.Session(), pg: pg}
	if _, err := pg.exec("rollback; drop schema public cascade; create schema public"); err != nil {
		return nil, err
	}
	for _, stmt := range sim.Schema() {
		if err := p.both(stmt); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *pair) close() { _ = p.e.Close() }

func (p *pair) both(stmt string) error {
	if _, err := p.s.Run(stmt); err != nil {
		return err
	}
	_, err := p.pg.exec(stmt)
	return err
}

// answer is what one side said to one query.
type answer struct {
	rows []string // sorted
	err  error
}

func code(err error) string {
	var mine *sql.Error
	var theirs *pgError
	switch {
	case errors.As(err, &mine):
		return mine.Code
	case errors.As(err, &theirs):
		return theirs.code
	}
	return ""
}

// runtime says whether an error came from the data and not from the statement.
func runtime(err error) bool {
	return strings.HasPrefix(code(err), "22") || code(err) == "21000"
}

func (p *pair) ask(query string) (mine, theirs answer) {
	r, err := p.s.Run(query)
	mine.err = err
	numeric := map[int]bool{}
	if err == nil {
		for i, c := range r.Columns {
			numeric[i] = c.Type.Kind == value.Numeric
		}
		for _, row := range r.Rows {
			cells := make([]string, len(row))
			for i, v := range row {
				cells[i] = nullS
				if !v.IsNull() {
					cells[i] = value.Format(v, r.Columns[i].Type)
				}
			}
			mine.rows = append(mine.rows, join(cells, numeric))
		}
	}
	// Postgres does not keep materialized views current, but plain ones are.
	rows, err := p.pg.exec(strings.Replace(query, " materialized view", " view", 1))
	theirs.err = err
	for _, cells := range rows {
		theirs.rows = append(theirs.rows, join(cells, numeric))
	}
	slices.Sort(mine.rows)
	slices.Sort(theirs.rows)
	return mine, theirs
}

// join drops trailing zeros of numerics, whose scale is documented to differ.
func join(cells []string, numeric map[int]bool) string {
	for i, c := range cells {
		if numeric[i] && strings.Contains(c, ".") {
			cells[i] = strings.TrimSuffix(strings.TrimRight(c, "0"), ".")
		}
	}
	return strings.Join(cells, " | ")
}

type verdict int

const (
	same verdict = iota
	differ
	bothError
	oneError // only one side hit a runtime error
	rejected // one side refused the statement itself
	bothRejected
)

func judge(mine, theirs answer) verdict {
	switch {
	case mine.err != nil && theirs.err != nil && runtime(mine.err) && runtime(theirs.err):
		return bothError
	case mine.err != nil && theirs.err != nil && !runtime(mine.err) && !runtime(theirs.err):
		return bothRejected
	case mine.err != nil && !runtime(mine.err), theirs.err != nil && !runtime(theirs.err):
		return rejected
	case mine.err != nil || theirs.err != nil:
		return oneError
	case !slices.Equal(mine.rows, theirs.rows):
		return differ
	}
	return same
}

func (a answer) String() string {
	if a.err != nil {
		return "ERROR " + code(a.err) + " " + a.err.Error()
	}
	if len(a.rows) > 8 {
		return "[" + strings.Join(a.rows[:8], "; ") + "; …]"
	}
	return "[" + strings.Join(a.rows, "; ") + "]"
}
