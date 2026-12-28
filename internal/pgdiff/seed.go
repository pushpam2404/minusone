package pgdiff

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strconv"

	"github.com/pushpam2404/minusone/internal/sim"
	"github.com/pushpam2404/minusone/internal/value"
)

const (
	ids        = 30
	viewCount  = 5
	queryCount = 10
	steps      = 40
	checkEvery = 4
)

type view struct{ name, query string }

// tables mirrors the rows of the base tables, so a mismatch can be shrunk.
type tables map[string]map[int]value.Row

type trial struct {
	*pair
	seed  uint64
	rng   *rand.Rand
	gen   *sim.Gen
	rows  tables
	views []view
	seen  map[string]bool // queries already reported
	out   *Report
}

func playSeed(pg *conn, seed uint64, out *Report) (err error) {
	p, err := newPair(pg, seed)
	if err != nil {
		return err
	}
	defer p.close()
	rng := rand.New(rand.NewPCG(seed, 0x70676469))
	t := &trial{pair: p, seed: seed, rng: rng, gen: sim.NewGen(rng), rows: tables{}, seen: map[string]bool{}, out: out}
	t.gen.Risky = seed%3 == 0
	for _, name := range sim.Tables {
		t.rows[name] = map[int]value.Row{}
	}
	defer func() {
		if r := recover(); r != nil {
			out.add(rejected, fmt.Sprintf("seed %d: panic: %v\nlast: %s", seed, r, out.last))
		}
	}()
	for i := range viewCount {
		if i == viewCount/2 {
			for range ids * 2 {
				if err := t.change(); err != nil {
					return err
				}
			}
		}
		if err := t.createView(); err != nil {
			return err
		}
	}
	for step := range steps {
		if err := t.change(); err != nil {
			return err
		}
		if step%checkEvery == checkEvery-1 {
			for _, v := range t.views {
				t.check("select * from "+v.name, v.name)
			}
		}
	}
	for range queryCount {
		t.check(t.gen.Query(), "")
	}
	return nil
}

func (t *trial) createView() error {
	name, query := t.gen.View()
	create := "create materialized view " + name + " as " + query
	t.out.running(create)
	_, mine := t.s.Run(create)
	_, theirs := t.pg.exec("create view " + name + " as " + query)
	if theirs == nil {
		_, theirs = t.pg.exec("select * from " + name)
	}
	if mine == nil && (theirs == nil || runtime(theirs)) {
		t.views = append(t.views, view{name, query})
		t.check("select * from "+name, name)
		return nil
	}
	if v := judge(answer{err: mine}, answer{err: theirs}); v != same {
		t.out.add(v, t.describe(query, name, answer{err: mine}, answer{err: theirs}))
	}
	t.gen.Forget(name)
	if mine == nil {
		if _, err := t.s.Run("drop materialized view " + name); err != nil {
			return err
		}
	}
	_, err := t.pg.exec("drop view if exists " + name)
	return err
}

// change applies one insert, update or delete to both sides.
func (t *trial) change() error {
	name := sim.Tables[t.rng.IntN(len(sim.Tables))]
	rows := t.rows[name]
	id := 1 + t.rng.IntN(ids)
	row := t.gen.Row(id)
	var stmt string
	switch _, ok := rows[id]; {
	case !ok:
		stmt = "insert into " + name + " values " + sim.ValuesList(row)
	case t.rng.IntN(3) == 0:
		stmt, row = "delete from "+name+" where id = "+strconv.Itoa(id), nil
	default:
		stmt = "update " + name + " set " + sim.SetList(row) + " where id = " + strconv.Itoa(id)
	}
	t.out.running(stmt)
	if _, mine := t.s.Run(stmt); mine != nil {
		return t.refused(stmt, mine)
	}
	if _, err := t.pg.exec(stmt); err != nil {
		return fmt.Errorf("postgres: %s: %w", stmt, err)
	}
	if row == nil {
		delete(rows, id)
		return nil
	}
	rows[id] = row
	return nil
}

// refused handles a change that minusone turned down: Postgres tries it in a
// transaction to see whether any view would fail too, then both stay as before.
func (t *trial) refused(stmt string, mine error) error {
	if _, err := t.pg.exec("begin"); err != nil {
		return err
	}
	_, theirs := t.pg.exec(stmt)
	for _, v := range t.views {
		if theirs != nil {
			break
		}
		_, theirs = t.pg.exec("select * from " + v.name)
	}
	if _, err := t.pg.exec("rollback"); err != nil {
		return err
	}
	a, b := answer{err: mine}, answer{err: theirs}
	t.tally(a, b)
	switch v := judge(a, b); v {
	case bothError:
		t.out.add(v, "")
	default:
		t.out.add(v, fmt.Sprintf("seed %d: change refused\n  %s\n  minusone: %v\n  postgres: %v", t.seed, stmt, a, b))
	}
	return nil
}

func (t *trial) check(query, name string) {
	t.out.running(query)
	mine, theirs := t.ask(query)
	v := judge(mine, theirs)
	t.out.Queries++
	if v == same {
		if len(mine.rows) > 0 {
			t.out.NonEmpty++
		}
		return
	}
	if v == bothError {
		t.out.add(v, "")
		return
	}
	text := query
	if name != "" {
		text = t.views[slices.IndexFunc(t.views, func(v view) bool { return v.name == name })].query
	}
	t.tally(mine, theirs)
	key := strconv.Itoa(int(v)) + text
	if t.seen[key] {
		return
	}
	t.seen[key] = true
	t.out.add(v, t.describe(text, name, mine, theirs))
}

func (t *trial) tally(mine, theirs answer) {
	if judge(mine, theirs) == oneError {
		t.out.countCodes(code(mine.err)+"/"+code(theirs.err), 1)
	}
}

func (t *trial) snapshot() tables {
	s := tables{}
	for name, rows := range t.rows {
		s[name] = maps.Clone(rows)
	}
	return s
}
