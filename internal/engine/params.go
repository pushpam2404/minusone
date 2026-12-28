package engine

import (
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// ParamTypes works out what $1, $2 ... stand for from where they are used. Kind
// Null means the text does not say. Errors are left for the real run to report.
func (s *Session) ParamTypes(src string, count int) []value.Type {
	out := make([]value.Type, count)
	stmts, uses, err := sql.ParseUses(src)
	if err != nil || len(stmts) != 1 {
		return out
	}
	s.plan(stmts[0])
	for n, places := range uses {
		for _, lit := range places {
			if n <= count && out[n-1].Kind == value.Null {
				out[n-1] = lit.Want
			}
		}
	}
	return out
}

func (s *Session) plan(stmt sql.Statement) {
	cat := s.catalog()
	switch stmt := stmt.(type) {
	case *sql.Query:
		flow.PlanOnce(stmt, cat.lookup)
	case *sql.Insert:
		r := cat.lookup(stmt.Table)
		if r == nil {
			return
		}
		at, err := insertColumns(r, stmt.Columns)
		if err != nil {
			return
		}
		if stmt.Query != nil {
			flow.PlanOnce(stmt.Query, cat.lookup)
		}
		if stmt.Conflict != nil {
			(&Writer{cat: cat}).resolver(r, stmt.Conflict)
		}
		for _, row := range stmt.Rows {
			for i, x := range row[:min(len(row), len(at))] {
				if _, ok := x.(*sql.Default); ok {
					continue
				}
				flow.Constant(x, r.Columns[at[i]].Type)
			}
		}
	case *sql.Update:
		r := cat.lookup(stmt.Table)
		if r == nil {
			return
		}
		if _, values, err := assignments(r, stmt.Set); err == nil {
			flow.PlanOnce(matchingQuery(r, stmt.Where, values), cat.lookup)
		}
	case *sql.Delete:
		if r := cat.lookup(stmt.Table); r != nil {
			flow.PlanOnce(matchingQuery(r, stmt.Where, nil), cat.lookup)
		}
	}
}
