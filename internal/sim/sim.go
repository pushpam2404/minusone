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
	"github.com/pushpam2404/minusone/internal/kv"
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
	Refused, Alters       int // statements that break a constraint, columns added, dropped, renamed or given a default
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
	r.Refused += o.Refused
	r.Alters += o.Alters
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
	shapes   map[string]shape // of the family
	views    map[string]string
	position uint64
}

func newModel() model {
	return model{tables: map[string]map[int]value.Row{}, shapes: map[string]shape{}, views: map[string]string{}}
}

func (m model) clone() model {
	c := model{tables: map[string]map[int]value.Row{}, shapes: maps.Clone(m.shapes), views: maps.Clone(m.views), position: m.position}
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
	r.acked = newModel()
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
			e.LoadChunk = 1 + r.rng.IntN(20)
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
	for _, name := range familyTables {
		if r.acked.tables[name] != nil {
			continue
		}
		next := r.acked.clone()
		next.tables[name], next.shapes[name] = map[int]value.Row{}, familyShapes[name]
		if err := r.commit(next, func() error { return r.exec(familySchema[name]) }); err != nil {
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
	m := newModel()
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
		if slices.Contains(familyTables, rel.Name) {
			m.shapes[rel.Name] = shapeOf(rel)
		}
	}
	return m, nil
}

func (m model) describe() string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "position %d", m.position)
	for _, name := range slices.Sorted(maps.Keys(m.tables)) {
		fmt.Fprintf(&sb, "; %s%s:", name, m.shapes[name].describe())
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
	altered := map[string]bool{}
	for name, s := range next.shapes {
		altered[name] = r.acked.shapes[name].fields != nil && s.describe() != r.acked.shapes[name].describe()
		if altered[name] {
			r.rep.Alters++
		}
	}
	r.acked = next
	// An altered table lets go of its subscribers.
	r.subs = slices.DeleteFunc(r.subs, func(w *watcher) bool { return w.sub.Err != nil })
	for _, w := range r.subs {
		if altered[w.sub.Relation.Name] {
			return fmt.Errorf("a subscription to %s outlived its columns", w.sub.Relation.Name)
		}
	}
	return nil
}

func (r *run) exec(text string) error {
	r.rep.Statements++
	r.log("sql", "%s", text)
	_, err := r.e.Session().Run(text)
	return err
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
