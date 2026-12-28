package pgdiff

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/sim"
)

var viewName = regexp.MustCompile(`\bv[0-9]+\b`)

// needs returns the views that query reads, in creation order.
func (t *trial) needs(query string) []view {
	used := map[string]bool{}
	mark := func(q string) {
		for _, n := range viewName.FindAllString(q, -1) {
			used[n] = true
		}
	}
	mark(query)
	var out []view
	for _, v := range slices.Backward(t.views) {
		if used[v.name] {
			mark(v.query)
			out = append(out, v)
		}
	}
	slices.Reverse(out)
	return out
}

// replay loads rows into fresh databases and asks the query again.
func (t *trial) replay(views []view, query string, rows tables) (mine, theirs answer, err error) {
	p, err := newPair(t.pg, t.seed)
	if err != nil {
		return mine, theirs, err
	}
	defer p.close()
	for _, name := range sim.Tables {
		for _, id := range slices.Sorted(maps.Keys(rows[name])) {
			if err := p.both("insert into " + name + " values " + sim.ValuesList(rows[name][id])); err != nil {
				return mine, theirs, err
			}
		}
	}
	for _, v := range views {
		if _, err := p.s.Run("create materialized view " + v.name + " as " + v.query); err != nil {
			return answer{err: err}, theirs, err
		}
		if _, err := p.pg.exec("create view " + v.name + " as " + v.query); err != nil {
			return mine, answer{err: err}, err
		}
	}
	mine, theirs = p.ask(query)
	return mine, theirs, nil
}

// describe writes a mismatch down with the fewest rows that still show it.
func (t *trial) describe(query, name string, mine, theirs answer) string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d", t.seed)
	if name != "" {
		fmt.Fprintf(&b, " view %s", name)
	}
	want := judge(mine, theirs)
	views, rows := t.needs(query), t.snapshot()
	fails := func(r tables) (answer, answer, bool) {
		a, c, err := t.replay(views, query, r)
		return a, c, err == nil && judge(a, c) == want
	}
	// replay drops the Postgres schema, so put the live one back afterwards.
	defer t.restore()
	if a, c, ok := fails(rows); ok {
		mine, theirs = a, c
		for _, table := range sim.Tables {
			for _, id := range slices.Sorted(maps.Keys(rows[table])) {
				row := rows[table][id]
				delete(rows[table], id)
				if a, c, ok := fails(rows); ok {
					mine, theirs = a, c
					continue
				}
				rows[table][id] = row
			}
		}
	} else {
		b.WriteString(" (does not reproduce from a one-off query on the final rows: depends on history or on the view)")
	}
	for _, table := range sim.Tables {
		for _, id := range slices.Sorted(maps.Keys(rows[table])) {
			fmt.Fprintf(&b, "\n  insert into %s values %s;", table, sim.ValuesList(rows[table][id]))
		}
	}
	for _, v := range views {
		fmt.Fprintf(&b, "\n  create view %s as %s;", v.name, v.query)
	}
	fmt.Fprintf(&b, "\n  %s;\n  minusone: %v\n  postgres: %v", query, mine, theirs)
	return b.String()
}

func (t *trial) restore() {
	stmts := []string{"rollback; drop schema public cascade; create schema public"}
	stmts = append(stmts, sim.Schema()...)
	for _, name := range sim.Tables {
		for _, row := range t.rows[name] {
			stmts = append(stmts, "insert into "+name+" values "+sim.ValuesList(row))
		}
	}
	for _, v := range t.views {
		stmts = append(stmts, "create view "+v.name+" as "+v.query)
	}
	for _, s := range stmts {
		if _, err := t.pg.exec(s); err != nil {
			panic(fmt.Sprintf("restoring postgres: %s: %v", s, err))
		}
	}
}
