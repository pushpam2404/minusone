// Package sim runs the whole database on a disk that fails, driven by one seed.
// The same seed always gives the same run, down to the byte, so any failure can
// be replayed for as long as it takes to understand it.
package sim

import (
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

// Config shapes a run.
type Config struct {
	Seed  uint64
	Steps int                     // default 120
	Log   func(kind, text string) // optional: called for everything that happens
}

// Report counts what a run went through.
type Report struct {
	Commits, Statements   int
	PowerCuts, Kills      int
	FsyncErrors           int
	TornInFlight          int // crashes that hit a commit half way
	Redelivered           int // upstream transactions sent twice
	Conflicts             int
	ViewChecks, RowsRead  int
	Flushes, Compactions  int
	BitFlips, BitFlipsHit int // flips, and those that a checksum caught
	BitFlipsLost          int // flips that dropped the last commit, like a torn write
	Ops                   int
}

// Add sums two reports.
func (r *Report) Add(o Report) {
	r.Commits += o.Commits
	r.Statements += o.Statements
	r.PowerCuts += o.PowerCuts
	r.Kills += o.Kills
	r.FsyncErrors += o.FsyncErrors
	r.TornInFlight += o.TornInFlight
	r.Redelivered += o.Redelivered
	r.Conflicts += o.Conflicts
	r.ViewChecks += o.ViewChecks
	r.RowsRead += o.RowsRead
	r.Flushes += o.Flushes
	r.Compactions += o.Compactions
	r.BitFlips += o.BitFlips
	r.BitFlipsHit += o.BitFlipsHit
	r.BitFlipsLost += o.BitFlipsLost
	r.Ops += o.Ops
}

// model is what the database must contain, kept in plain maps.
type model struct {
	tables   map[string]map[int]value.Row
	views    map[string]string
	position uint64
}

func (m model) clone() model {
	c := model{tables: map[string]map[int]value.Row{}, views: maps.Clone(m.views), position: m.position}
	for name, rows := range m.tables {
		c.tables[name] = maps.Clone(rows)
	}
	return c
}

type run struct {
	cfg    Config
	rng    *rand.Rand
	gen    *Gen
	disk   *vfs.Faulty
	e      *engine.Engine
	acked  model
	flight *model // the state if the commit that crashed made it to disk
	before model  // the last state that differed, for a bit flip in the final log record
	merge  *kv.Compaction
	stream []engine.SourceTx // everything upstream ever committed
	subs   []*watcher
	rep    Report
}

// watcher adds up a subscription and must end up with the view itself.
type watcher struct {
	sub *engine.Subscription
	sum map[string]int64
}

const upstream = "upstream"

// Run plays one seed and returns an error if any promise was broken.
func Run(cfg Config) (rep Report, err error) {
	if cfg.Steps == 0 {
		cfg.Steps = 120
	}
	rng := rand.New(rand.NewPCG(cfg.Seed, 0x6d696e7573))
	r := &run{cfg: cfg, rng: rng, gen: NewGen(rng), disk: vfs.NewFaulty(rand.New(rand.NewPCG(cfg.Seed, 0x6469736b)))}
	if cfg.Log != nil {
		r.disk.Trace = func(op string) { cfg.Log("io", op) }
	}
	r.gen.Risky = rng.IntN(3) == 0
	r.acked = model{tables: map[string]map[int]value.Row{}, views: map[string]string{}}
	defer func() {
		rep = r.rep
		rep.Ops = r.disk.Ops()
		if p := recover(); p != nil {
			if cfg.Log == nil {
				err = fmt.Errorf("panic: %v", p)
				return
			}
			panic(p)
		}
	}()
	if err := r.start(); err != nil {
		return r.rep, err
	}
	for range cfg.Steps {
		if err := r.step(); err != nil {
			return r.rep, err
		}
	}
	if err := r.verify(); err != nil && !r.crashed(err) {
		return r.rep, err
	}
	return r.rep, r.rot()
}

func (r *run) log(kind, format string, args ...any) {
	if r.cfg.Log != nil {
		r.cfg.Log(kind, fmt.Sprintf(format, args...))
	}
}

func (r *run) chance(oneIn int) bool { return r.rng.IntN(oneIn) == 0 }

// crashed tells an injected failure from a real one.
func (r *run) crashed(err error) bool {
	return errors.Is(err, vfs.ErrPowerLost) || errors.Is(err, vfs.ErrIO)
}

func (r *run) options() kv.Options {
	return kv.Options{MemtableBytes: 24 << 10, CacheBytes: 64 << 10}
}

// start opens the database, retrying while the disk keeps failing, and checks
// that it came back with exactly what was acknowledged.
func (r *run) start() error {
	r.merge, r.subs = nil, nil
	for {
		if r.chance(3) {
			r.disk.CrashAfter(1 + r.rng.IntN(200))
		}
		if r.chance(6) {
			r.disk.FailSyncAfter(1 + r.rng.IntN(100))
		}
		e, err := engine.Open(r.disk, r.options())
		if err == nil {
			r.e = e
			if err = r.recovered(); err == nil {
				err = r.schema()
			}
		}
		if err == nil {
			return nil
		}
		if !r.crashed(err) {
			return fmt.Errorf("restart: %w", err)
		}
		r.power(err)
	}
}

func (r *run) schema() error {
	for i, ddl := range Schema() {
		if r.acked.tables[Tables[i]] != nil {
			continue
		}
		next := r.acked.clone()
		next.tables[Tables[i]] = map[int]value.Row{}
		if err := r.commit(next, func() error { return r.exec(ddl) }); err != nil {
			return err
		}
	}
	return nil
}

// power gets the machine running again after a failure.
func (r *run) power(cause error) {
	if errors.Is(cause, vfs.ErrIO) {
		r.rep.FsyncErrors++
	}
	if r.disk.Down() || r.chance(2) {
		r.rep.PowerCuts++
		r.log("crash", "power cut")
		r.disk.PowerOn()
		return
	}
	r.rep.Kills++
	r.log("crash", "process killed")
	r.disk.Restart()
}

// recovered compares the reopened database with the model.
func (r *run) recovered() error {
	got, err := r.read()
	if err != nil {
		return err
	}
	want := r.acked.describe()
	if text := got.describe(); text != want {
		if r.flight == nil || text != r.flight.describe() {
			return fmt.Errorf("recovered state differs from what was acknowledged\n got: %s\nwant: %s", text, want)
		}
		r.log("recover", "the commit in flight had reached the disk")
		r.acked = *r.flight
	}
	r.flight = nil
	r.log("recover", "%d tables, %d views, upstream position %d", len(r.acked.tables), len(r.acked.views), r.acked.position)
	r.gen.views = slices.DeleteFunc(r.gen.views, func(v relation) bool { return r.acked.views[v.name] == "" })
	return r.verify()
}

func (r *run) read() (model, error) {
	m := model{tables: map[string]map[int]value.Row{}, views: map[string]string{}}
	var err error
	if m.position, err = r.e.Position(upstream); err != nil {
		return m, err
	}
	for _, rel := range r.e.Relations() {
		if rel.IsView() {
			m.views[rel.Name] = rel.Text
			continue
		}
		d, err := r.e.Contents(rel)
		if err != nil {
			return m, err
		}
		rows := map[int]value.Row{}
		for _, c := range d.Rows {
			rows[int(c.Row[0].I)] = c.Row
		}
		m.tables[rel.Name] = rows
	}
	return m, nil
}

func (m model) describe() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "position %d", m.position)
	for _, name := range slices.Sorted(maps.Keys(m.tables)) {
		fmt.Fprintf(&sb, "; %s:", name)
		for _, id := range slices.Sorted(maps.Keys(m.tables[name])) {
			fmt.Fprintf(&sb, " %x", value.Key(m.tables[name][id]))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.views)) {
		fmt.Fprintf(&sb, "; %s = %s", name, m.views[name])
	}
	return sb.String()
}

// commit runs fn and moves the model to next if it was acknowledged. If the
// disk fails instead, either outcome is allowed until recovery tells.
func (r *run) commit(next model, fn func() error) error {
	if err := fn(); err != nil {
		if r.crashed(err) {
			r.rep.TornInFlight++
			r.flight = &next
		}
		return err
	}
	r.rep.Commits++
	if next.describe() != r.acked.describe() {
		r.before = r.acked
	}
	r.acked = next
	return nil
}

func (r *run) exec(text string) error {
	r.rep.Statements++
	r.log("sql", "%s", text)
	_, err := r.e.Session().Run(text)
	return err
}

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

func (r *run) statement() error {
	next := r.acked.clone()
	text := r.dml(next)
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
		if err := script(r.dml(next)); err != nil {
			return err
		}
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
	if r.acked.describe() == old { // it touched nothing, so there is no conflict
		return r.commit(next, func() error { return script("commit") })
	}
	err := script("commit")
	var e *sql.Error
	if errors.As(err, &e) && e.Code == sql.CodeSerialization {
		r.rep.Conflicts++
		return nil
	}
	if err == nil && next.describe() != old {
		return errors.New("two conflicting transactions both committed")
	}
	return err
}

// batch commits several requests at once, one of which fails.
func (r *run) batch() error {
	next := r.acked.clone()
	var fns []func(*engine.Writer) error
	add := func(text string) {
		r.rep.Statements++
		r.log("sql", "[batch] %s", text)
		stmts, err := sql.Parse(text)
		if err != nil {
			panic(err)
		}
		fns = append(fns, func(w *engine.Writer) error { _, err := w.Exec(stmts[0]); return err })
	}
	for range 1 + r.rng.IntN(3) {
		add(r.dml(next))
	}
	bad := len(fns)
	row := r.gen.Row(1000)
	add("insert into t0 values " + ValuesList(row) + ", " + ValuesList(row))
	add(r.dml(next))
	return r.commit(next, func() error {
		for i, err := range r.e.WriteBatch(fns) {
			if i == bad {
				if err == nil {
					return errors.New("a duplicate key was accepted")
				}
			} else if err != nil {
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
	name, q := r.gen.View()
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

func same(what string, got, want map[string]int64) error {
	if maps.Equal(got, want) {
		return nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "%s is wrong", what)
	for _, k := range slices.Sorted(maps.Keys(got)) {
		if got[k] != want[k] {
			row, _ := value.DecodeRow(k)
			fmt.Fprintf(&sb, "\n  has %d of %s, should have %d", got[k], show(row), want[k])
		}
	}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if _, ok := got[k]; !ok {
			row, _ := value.DecodeRow(k)
			fmt.Fprintf(&sb, "\n  is missing %d of %s", want[k], show(row))
		}
	}
	return errors.New(sb.String())
}

func show(row value.Row) string {
	parts := make([]string, len(row))
	for i, v := range row {
		switch v.Kind {
		case value.Null:
			parts[i] = "null"
		case value.Text:
			parts[i] = fmt.Sprintf("%q", v.S)
		case value.Numeric:
			parts[i] = v.N.String() + "n"
		default:
			parts[i] = fmt.Sprint(v.I)
		}
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// stored loads the base tables from the engine for the oracle, and computes
// every view from them.
func (r *run) stored() (map[string]*flow.Relation, oracle, error) {
	o := oracle{map[uint32]bag{}}
	byName := map[string]*flow.Relation{}
	for _, rel := range r.e.Relations() {
		byName[rel.Name] = rel
		if rel.IsView() {
			b, err := o.eval(rel.Plan.Root)
			if err != nil {
				return nil, o, err
			}
			o.relations[rel.ID] = b
			continue
		}
		b := bag{}
		for _, id := range slices.Sorted(maps.Keys(r.acked.tables[rel.Name])) {
			b.rows = append(b.rows, r.acked.tables[rel.Name][id])
		}
		o.relations[rel.ID] = b
	}
	return byName, o, nil
}

// verify is the promise under test: every table and every view equals what the
// oracle computes from scratch, and every subscriber has seen the same.
func (r *run) verify() error {
	_, o, err := r.stored()
	if err != nil {
		return err
	}
	for _, rel := range r.e.Relations() {
		d, err := r.e.Contents(rel)
		if err != nil {
			return err
		}
		want := o.relations[rel.ID]
		got := map[string]int64{}
		for _, c := range d.Rows {
			got[value.Key(c.Row)] += c.N
			r.rep.RowsRead++
		}
		what := rel.Name
		if rel.IsView() {
			what += " as " + rel.Text + "\n" + flow.Explain(rel.Plan.Root) + "\n"
		}
		if err := same(what, got, counts(want.rows)); err != nil {
			return err
		}
		errs := map[string]int64{}
		for _, e := range d.Errs {
			errs[e.Err.Code+e.Err.Msg] += e.N
		}
		if !maps.Equal(errs, want.errs) {
			return fmt.Errorf("%s carries errors %v, should carry %v", what, errs, want.errs)
		}
		r.rep.ViewChecks++
	}
	for _, w := range r.subs {
		for len(w.sub.Updates) > 0 {
			for _, c := range (<-w.sub.Updates).Rows {
				k := value.Key(c.Row)
				if w.sum[k] += c.N; w.sum[k] == 0 {
					delete(w.sum, k)
				}
			}
		}
		if err := same("subscription to "+w.sub.Relation.Name, w.sum, counts(o.relations[w.sub.Relation.ID].rows)); err != nil {
			return err
		}
	}
	r.log("check", "%d tables and views match a full recompute", len(o.relations))
	return nil
}

// housekeeping does the work a server does in the background, one piece at a
// time, so that crashes and commits fall between the pieces.
func (r *run) housekeeping() error {
	if r.e.NeedsFlush() || r.chance(25) {
		r.log("disk", "flush the memtable")
		if err := r.e.Flush(); err != nil {
			return err
		}
		r.rep.Flushes++
	}
	if r.merge == nil {
		if r.merge = r.e.Compaction(); r.merge == nil {
			return nil
		}
		r.log("disk", "merge runs")
		return r.merge.Merge()
	}
	if r.chance(3) {
		return nil
	}
	r.log("disk", "install the merged run")
	err := r.merge.Install()
	r.merge = nil
	r.rep.Compactions++
	return err
}

// rot flips one bit on disk after the last clean stop. The database may refuse
// to open or refuse to read. It must not answer as if nothing had happened,
// unless the answer is right.
func (r *run) rot() error {
	if r.flight != nil || r.disk.Down() {
		return nil
	}
	r.disk.Restart()
	where, ok := r.disk.Rot(pick(r.gen, ".run", ".log", "MANIFEST"))
	if !ok {
		return nil
	}
	r.rep.BitFlips++
	r.log("disk", "flip a bit in %s", where)
	e, err := engine.Open(r.disk, r.options())
	if err == nil {
		r.e, r.subs = e, nil
		var got model
		if got, err = r.read(); err == nil {
			// A flip in the final log record looks the same as a torn write.
			if text := got.describe(); text != r.acked.describe() {
				if !strings.Contains(where, ".log") || text != r.before.describe() {
					return fmt.Errorf("a flipped bit in %s changed data silently", where)
				}
				r.acked = r.before
				r.rep.BitFlipsLost++
			}
			err = r.verify()
		}
	}
	if err == nil {
		return nil
	}
	if !errors.Is(err, kv.ErrCorrupt) {
		return fmt.Errorf("after a flipped bit in %s: %w", where, err)
	}
	r.rep.BitFlipsHit++
	return nil
}
