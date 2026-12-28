package engine

import (
	"errors"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
)

// Session is one client connection. It is not safe for concurrent use.
type Session struct {
	e      *Engine
	w      *Writer // open transaction, or nil
	failed bool    // the transaction hit an error and can only roll back
	wrote  bool
}

// Session opens a session.
func (e *Engine) Session() *Session { return &Session{e: e} }

// Status is the transaction state in the letters of the Postgres protocol.
func (s *Session) Status() byte {
	switch {
	case s.w == nil:
		return 'I'
	case s.failed:
		return 'E'
	}
	return 'T'
}

// Exec runs one statement.
func (s *Session) Exec(stmt sql.Statement) (*Result, error) {
	if s.failed {
		switch stmt.(type) {
		case *sql.Commit, *sql.Rollback:
			s.w, s.failed = nil, false
			return &Result{Tag: "ROLLBACK"}, nil
		}
		return nil, sql.Errorf("25P02", "current transaction is aborted, commands ignored until end of transaction block")
	}
	r, err := s.exec(stmt)
	if err != nil && s.w != nil {
		s.failed = true
	}
	return r, err
}

func (s *Session) exec(stmt sql.Statement) (*Result, error) {
	switch stmt := stmt.(type) {
	case *sql.Query:
		return s.query(stmt)
	case *sql.Explain:
		plan, err := flow.PlanView(stmt.Query, s.catalog().lookup)
		if err != nil {
			return nil, err
		}
		var lines [][]string
		for _, l := range strings.Split(flow.Explain(plan.Root), "\n") {
			lines = append(lines, []string{l})
		}
		return textResult("EXPLAIN", []string{"operators"}, lines...), nil
	case *sql.Show:
		return s.show(stmt.What)
	case *sql.Set:
		return &Result{Tag: "SET"}, nil
	case *sql.Begin:
		if s.w == nil {
			s.e.writeMu.Lock()
			s.w, s.wrote = s.e.writer(s.e.state.Load().cat), false
			s.e.writeMu.Unlock()
		}
		return &Result{Tag: "BEGIN"}, nil
	case *sql.Rollback:
		s.w = nil
		return &Result{Tag: "ROLLBACK"}, nil
	case *sql.Commit:
		return s.commit()
	case *sql.Subscribe:
		return nil, sql.Errorf(sql.CodeUnsupported, "SUBSCRIBE needs a connection that can stream")
	}
	if s.w == nil {
		var r *Result
		err := s.e.Write(func(w *Writer) (err error) {
			r, err = w.Exec(stmt)
			return err
		})
		return r, err
	}
	r, err := s.w.Exec(stmt)
	if err == nil {
		s.wrote = true
		err = s.w.settle()
	}
	return r, err
}

// Exec runs INSERT, UPDATE, DELETE, CREATE, ALTER or DROP.
func (w *Writer) Exec(stmt sql.Statement) (*Result, error) {
	switch stmt := stmt.(type) {
	case *sql.Insert:
		return w.dml(false, func() (*Result, error) { return w.insert(stmt) })
	case *sql.Update:
		return w.dml(false, func() (*Result, error) { return w.update(stmt) })
	case *sql.Delete:
		return w.dml(true, func() (*Result, error) { return w.delete(stmt) })
	case *sql.CreateTable:
		return &Result{Tag: "CREATE TABLE"}, w.CreateTable(stmt, "")
	case *sql.AlterTable:
		return w.dml(false, func() (*Result, error) { return w.alter(stmt) })
	case *sql.CreateView:
		return &Result{Tag: "CREATE MATERIALIZED VIEW"}, w.CreateView(stmt.Name, stmt.Text, stmt.Query)
	case *sql.Drop:
		if stmt.View {
			return &Result{Tag: "DROP MATERIALIZED VIEW"}, w.Drop(stmt)
		}
		return &Result{Tag: "DROP TABLE"}, w.Drop(stmt)
	}
	panic("unreachable")
}

// dml runs one statement and then checks the foreign keys it may have broken.
// Only DELETE follows ON DELETE: a key that an UPDATE takes away is an error.
func (w *Writer) dml(deletes bool, run func() (*Result, error)) (*Result, error) {
	w.added, w.removed = nil, nil
	r, err := run()
	if err == nil {
		err = w.enforce(deletes)
	}
	return r, err
}

func (s *Session) commit() (*Result, error) {
	w := s.w
	s.w = nil
	if w == nil || !s.wrote {
		return &Result{Tag: "COMMIT"}, nil
	}
	s.e.writeMu.Lock()
	defer s.e.writeMu.Unlock()
	err := s.e.commit(w)
	if errors.Is(err, kv.ErrConflict) {
		return nil, sql.Errorf(sql.CodeSerialization, "could not serialize access: %s, run the transaction again", err)
	}
	return &Result{Tag: "COMMIT"}, err
}

func (s *Session) catalog() *catalog {
	if s.w != nil {
		return s.w.cat
	}
	return s.e.state.Load().cat
}

func (s *Session) query(q *sql.Query) (*Result, error) {
	if s.w != nil {
		return query(s.w.tx.Fork(), s.w.cat, q)
	}
	return s.e.Query(q)
}

// Describe returns the columns a statement will produce, without running it.
func (s *Session) Describe(stmt sql.Statement) ([]flow.Column, error) {
	switch stmt := stmt.(type) {
	case *sql.Query:
		plan, err := flow.PlanOnce(stmt, s.catalog().lookup)
		if err != nil {
			return nil, err
		}
		return plan.Columns, nil
	case *sql.Show, *sql.Explain:
		r, err := s.exec(stmt)
		if err != nil {
			return nil, err
		}
		return r.Columns, nil
	case *sql.Insert:
		return s.returning(stmt.Table, stmt.Returning)
	case *sql.Update:
		return s.returning(stmt.Table, stmt.Returning)
	case *sql.Delete:
		return s.returning(stmt.Table, stmt.Returning)
	}
	return nil, nil
}

func (s *Session) returning(table string, items []sql.SelectItem) ([]flow.Column, error) {
	if items == nil {
		return nil, nil
	}
	r, err := s.catalog().target(table)
	if err != nil {
		return nil, err
	}
	cols, _, err := flow.Compile(items, scopeOf(r))
	return cols, err
}

// Relations lists the tables and views this session can see, in creation order.
func (s *Session) Relations() []*flow.Relation { return s.catalog().all() }

var settings = map[string]string{
	"server_version":                "17.0",
	"server_encoding":               "UTF8",
	"client_encoding":               "UTF8",
	"timezone":                      "UTC",
	"time zone":                     "UTC",
	"datestyle":                     "ISO, MDY",
	"integer_datetimes":             "on",
	"standard_conforming_strings":   "on",
	"transaction isolation level":   "serializable",
	"transaction_isolation":         "serializable",
	"default_transaction_isolation": "serializable",
}

func (s *Session) show(what string) (*Result, error) {
	var rows [][]string
	switch what {
	case "tables":
		for _, r := range s.catalog().all() {
			if !r.IsView() {
				rows = append(rows, []string{r.Name, describeColumns(r), r.Origin})
			}
		}
		return textResult("SHOW", []string{"table", "columns", "follows"}, rows...), nil
	case "views", "materialized views":
		for _, r := range s.catalog().views {
			rows = append(rows, []string{r.Name, describeColumns(r), r.Text})
		}
		return textResult("SHOW", []string{"view", "columns", "query"}, rows...), nil
	}
	if v, ok := settings[what]; ok {
		return textResult("SHOW", []string{what}, []string{v}), nil
	}
	return nil, sql.Errorf("42704", "unrecognized configuration parameter %q (try SHOW TABLES or SHOW VIEWS)", what)
}

func describeColumns(r *flow.Relation) string {
	parts := make([]string, len(r.Columns))
	for i, c := range r.Columns {
		parts[i] = c.Name + " " + c.Type.String()
		if slices.Contains(r.Key, i) {
			parts[i] += " key"
		}
	}
	return strings.Join(parts, ", ")
}

// Run parses and executes a script and returns the last result.
func (s *Session) Run(text string) (*Result, error) {
	stmts, err := sql.Parse(text)
	if err != nil {
		return nil, err
	}
	var r *Result
	for _, stmt := range stmts {
		if r, err = s.Exec(stmt); err != nil {
			return nil, err
		}
	}
	return r, nil
}
