package sim

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

func (r *run) step() error {
	if r.chance(12) {
		r.disk.CrashAfter(1 + r.rng.IntN(40))
	}
	if r.chance(60) {
		r.disk.FailSyncAfter(1 + r.rng.IntN(10))
	}
	err := r.action()
	if err == nil {
		err = r.housekeeping()
	}
	if err == nil && r.chance(40) {
		err = vfs.ErrPowerLost
	}
	if err == nil {
		return nil
	}
	if !r.crashed(err) {
		return err
	}
	r.power(err)
	return r.start()
}

func (r *run) action() error {
	switch n := r.rng.IntN(100); {
	case n < 35:
		return r.statement()
	case n < 50:
		return r.transaction()
	case n < 60:
		return r.batch()
	case n < 75:
		return r.ingest()
	case n < 83:
		return r.createView()
	case n < 86:
		return r.dropView()
	case n < 90:
		return r.watch()
	case n < 95:
		return r.oneOff()
	}
	return r.verify()
}

// local tables take SQL writes. The last table follows the upstream.
var local = Tables[:2]
var followed = Tables[2]

// dml writes a random change as SQL and applies it to m.
func (r *run) dml(m model) string {
	name := pick(r.gen, local...)
	t := m.tables[name]
	ids := slices.Sorted(maps.Keys(t))
	switch n := r.rng.IntN(10); {
	case n < 4 || len(ids) == 0:
		var rows []string
		for range 1 + r.rng.IntN(5) {
			id := r.rng.IntN(40)
			if t[id] != nil {
				continue
			}
			t[id] = r.gen.Row(id)
			rows = append(rows, ValuesList(t[id]))
		}
		if len(rows) == 0 {
			return "delete from " + name + " where false"
		}
		return "insert into " + name + " values " + strings.Join(rows, ", ")
	case n < 8:
		id := pick(r.gen, ids...)
		t[id] = r.gen.Row(id)
		return fmt.Sprintf("update %s set %s where id = %d", name, SetList(t[id]), id)
	case n < 9:
		lo := r.rng.IntN(40)
		for _, id := range ids {
			if id >= lo && id < lo+4 {
				delete(t, id)
			}
		}
		return fmt.Sprintf("delete from %s where id between %d and %d", name, lo, lo+3)
	}
	col, x := 1+r.rng.IntN(2), int64(r.rng.IntN(5))
	for _, id := range ids {
		if v := t[id][col]; !v.IsNull() && v.I == x {
			row := slices.Clone(t[id])
			row[col] = value.OfInt(x + 1)
			t[id] = row
		}
	}
	c := baseColumns[col].name
	return fmt.Sprintf("update %s set %s = %s + 1 where %s = %d", name, c, c, c, x)
}

// change writes a random statement, the model after it, and the start of the
// error code if it must be refused.
func (r *run) change(m model) (text string, next model, refused string) {
	if r.chance(3) {
		return r.relative(m)
	}
	next = m.clone()
	return r.dml(next), next, ""
}

func (r *run) statement() error {
	text, next, refused := r.change(r.acked)
	if refused != "" {
		return r.refusal(text, r.exec(text), refused)
	}
	return r.commit(next, func() error { return r.exec(text) })
}

// transaction runs BEGIN ... COMMIT while another session may commit in between.
func (r *run) transaction() error {
	s := r.e.Session()
	script := func(text string) error {
		r.rep.Statements++
		r.log("sql", "[tx] %s", text)
		_, err := s.Run(text)
		return err
	}
	if err := script("begin"); err != nil {
		return err
	}
	next := r.acked.clone()
	for range 1 + r.rng.IntN(4) {
		text, after, refused := r.change(next)
		err := script(text)
		if refused != "" {
			if err := r.refusal(text, err, refused); err != nil {
				return err
			}
			return script("rollback")
		}
		if err != nil {
			return err
		}
		next = after
	}
	if r.chance(4) {
		return script("rollback")
	}
	if !r.chance(4) {
		return r.commit(next, func() error { return script("commit") })
	}
	old := r.acked.describe()
	if err := r.statement(); err != nil {
		return err
	}
	changed := r.acked.describe() != old
	var err error
	if changed {
		err = script("commit")
	} else { // it may still have written what was there
		err = r.commit(next, func() error { return script("commit") })
	}
	var e *sql.Error
	if errors.As(err, &e) && e.Code == sql.CodeSerialization {
		r.rep.Conflicts++
		return nil
	}
	if changed && err == nil && next.describe() != old {
		return errors.New("two conflicting transactions both committed")
	}
	return err
}

// batch commits several requests at once, one of which fails.
func (r *run) batch() error {
	next := r.acked.clone()
	var fns []func(*engine.Writer) error
	refusals := map[int]string{}
	add := func(text string) {
		r.rep.Statements++
		r.log("sql", "[batch] %s", text)
		stmts, err := sql.Parse(text)
		if err != nil {
			panic(err)
		}
		fns = append(fns, func(w *engine.Writer) error { _, err := w.Exec(stmts[0]); return err })
	}
	random := func() {
		var text, refused string
		if text, next, refused = r.change(next); refused != "" {
			refusals[len(fns)] = refused
		}
		add(text)
	}
	for range 1 + r.rng.IntN(3) {
		random()
	}
	refusals[len(fns)] = sql.CodeUnique
	row := r.gen.Row(1000)
	add("insert into t0 values " + ValuesList(row) + ", " + ValuesList(row))
	random()
	return r.commit(next, func() error {
		for i, err := range r.e.WriteBatch(fns) {
			if refusals[i] != "" {
				err = r.refusal(fmt.Sprintf("statement %d of the batch", i+1), err, refusals[i])
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}

// ingest plays an upstream database that sometimes sends again what was already
// applied, as Postgres does after a reconnect.
func (r *run) ingest() error {
	next := r.acked.clone()
	t := next.tables[followed]
	for range r.rng.IntN(3) {
		r.stream = append(r.stream, r.upstreamTx())
	}
	from, to := next.position, uint64(len(r.stream))
	if r.chance(3) {
		// A resend can stop short of what is already applied, so replaying it
		// blindly would take the table back in time.
		from -= min(from, uint64(1+r.rng.IntN(8)))
		to = from + uint64(r.rng.IntN(int(to-from)+1))
		r.rep.Redelivered += int(min(to, next.position) - from)
	}
	send := r.stream[from:to]
	for _, tx := range send {
		if tx.Position <= next.position {
			continue
		}
		next.position = tx.Position
		for _, op := range tx.Ops {
			if op.Truncate {
				clear(t)
			}
			if op.Old != nil {
				delete(t, int(op.Old[0].I))
			}
			if op.New != nil {
				t[int(op.New[0].I)] = op.New
			}
		}
	}
	if len(send) == 0 {
		return nil
	}
	r.log("ingest", "upstream transactions %d to %d, applied so far %d", from+1, to, r.acked.position)
	return r.commit(next, func() error { return r.e.Ingest(upstream, send) })
}

func (r *run) upstreamTx() engine.SourceTx {
	tx := engine.SourceTx{Position: uint64(len(r.stream) + 1)}
	for range 1 + r.rng.IntN(5) {
		id := r.rng.IntN(25)
		op := engine.SourceOp{Table: followed}
		key := make(value.Row, len(baseColumns))
		key[0] = value.OfInt(int64(id))
		switch n := r.rng.IntN(20); {
		case n == 0:
			op.Truncate = true
		case n < 5:
			op.Old = key
		case n < 8: // an update that moves the row to another key
			op.Old, op.New = key, r.gen.Row(r.rng.IntN(25))
		default:
			op.New = r.gen.Row(id)
		}
		tx.Ops = append(tx.Ops, op)
	}
	return tx
}

const maxViews = 6

func (r *run) createView() error {
	if len(r.acked.views) >= maxViews {
		return r.dropView()
	}
	var name, q string
	if r.chance(4) {
		name, q = r.familyView()
	} else {
		name, q = r.gen.View()
	}
	next := r.acked.clone()
	next.views[name] = q
	return r.commit(next, func() error { return r.exec("create materialized view " + name + " as " + q) })
}

func (r *run) dropView() error {
	names := slices.Sorted(maps.Keys(r.acked.views))
	if len(names) == 0 {
		return nil
	}
	name := pick(r.gen, names...)
	next := r.acked.clone()
	delete(next.views, name)
	err := r.commit(next, func() error { return r.exec("drop materialized view " + name) })
	var e *sql.Error
	if errors.As(err, &e) && e.Code == sql.CodeDependent {
		return nil
	}
	if err == nil {
		r.gen.Forget(name)
		r.subs = slices.DeleteFunc(r.subs, func(w *watcher) bool { return w.sub.Relation.Name == name })
	}
	return err
}

func (r *run) watch() error {
	rels := r.e.Relations()
	rel := rels[r.rng.IntN(len(rels))]
	sub, err := r.e.Subscribe(rel.Name)
	if err != nil {
		return err
	}
	r.log("watch", "subscribe to %s", rel.Name)
	r.subs = append(r.subs, &watcher{sub, map[string]int64{}})
	return nil
}

// oneOff compares a throwaway query with the oracle.
func (r *run) oneOff() error {
	q := r.gen.Query()
	r.rep.Statements++
	r.log("sql", "%s", q)
	stmts, err := sql.Parse(q)
	if err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	byName, o, err := r.stored()
	if err != nil {
		return err
	}
	plan, err := flow.PlanOnce(stmts[0].(*sql.Query), func(n string) *flow.Relation { return byName[n] })
	if err != nil {
		return fmt.Errorf("%s: %w", q, err)
	}
	want, err := o.eval(plan.Root)
	if err != nil {
		return err
	}
	res, err := r.e.Query(stmts[0].(*sql.Query))
	var e *sql.Error
	if errors.As(err, &e) {
		if want.errs[e.Code+e.Msg] == 0 {
			return fmt.Errorf("%s: unexpected error %w", q, err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	if len(want.errs) > 0 {
		return fmt.Errorf("%s: expected an error, got %d rows", q, len(res.Rows))
	}
	if plan.Limit >= 0 || plan.Offset > 0 {
		top := bag{}
		if err := topK(&top, &flow.TopK{Keys: plan.Order, Limit: plan.Limit, Offset: plan.Offset}, want.rows); err != nil {
			return err
		}
		want = top
	}
	return same(q, counts(res.Rows), counts(want.rows))
}
