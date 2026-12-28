//go:build js && wasm

// Command lab runs the real engine on the simulated disk inside a web page.
package main

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"syscall/js"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sim"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

type lab struct {
	rng    *rand.Rand
	disk   *vfs.Faulty
	e      *engine.Engine
	watch  map[string]*engine.Subscription
	merge  *kv.Compaction
	events []any

	// witness is a second engine on a disk that never fails. It runs only what
	// the first one confirmed, so it knows what must be there after a crash.
	witness   *engine.Engine
	confirmed int
	inFlight  string
}

var watched = []string{"orders", "board"}

func main() {
	l := &lab{}
	api := map[string]func([]js.Value) any{
		"start":   func(a []js.Value) any { return l.start(uint64(a[0].Int())) },
		"exec":    func(a []js.Value) any { return l.exec(a[0].String()) },
		"disk":    func([]js.Value) any { return l.inspect() },
		"arm":     func(a []js.Value) any { l.disk.CrashAfter(a[0].Int()); return nil },
		"down":    func([]js.Value) any { return l.disk.Down() },
		"powerOn": func([]js.Value) any { l.disk.PowerOn(); return l.inspect() },
		"recover": func([]js.Value) any { return l.recover() },
	}
	out := js.Global().Get("Object").New()
	for name, fn := range api {
		out.Set(name, js.FuncOf(func(_ js.Value, args []js.Value) any { return fn(args) }))
	}
	js.Global().Set("minusone", out)
	js.Global().Call("dispatchEvent", js.Global().Get("Event").New("minusone-ready"))
	select {}
}

func (l *lab) start(seed uint64) any {
	l.rng = rand.New(rand.NewPCG(seed, 1))
	l.disk = vfs.NewFaulty(l.rng)
	l.disk.Trace = func(op string) { l.events = append(l.events, op) }
	witness, err := open(vfs.NewFaulty(rand.New(rand.NewPCG(seed, 2))))
	if err != nil {
		return failure(err)
	}
	l.witness, l.confirmed, l.inFlight = witness, 0, ""
	return l.recover()
}

func open(disk *vfs.Faulty) (*engine.Engine, error) {
	return engine.Open(disk, kv.Options{MemtableBytes: 14 << 10, CacheBytes: 1 << 20})
}

// recover opens the database from whatever the disk holds and reports whether
// it kept its promises.
func (l *lab) recover() any {
	l.watch, l.merge, l.events = map[string]*engine.Subscription{}, nil, nil
	e, err := open(l.disk)
	if err != nil {
		return failure(err)
	}
	l.e = e
	kept, err := l.judge()
	if err != nil {
		return failure(err)
	}
	views, err := sim.Check(e)
	if err != nil {
		return failure(err)
	}
	l.follow()
	return map[string]any{"views": views, "confirmed": l.confirmed, "inFlightKept": kept}
}

// judge compares the recovered tables with the witness. The statement that was
// cut off may have made it or not. Anything else is a broken promise.
func (l *lab) judge() (kept bool, err error) {
	got, err := tables(l.e)
	if err != nil {
		return false, err
	}
	want, err := tables(l.witness)
	if err != nil || got == want {
		return false, err
	}
	if _, err := l.witness.Session().Run(l.inFlight); err != nil {
		return false, err
	}
	if want, err = tables(l.witness); err != nil {
		return false, err
	}
	if got != want {
		return false, errors.New("the database lost confirmed data, which is a bug: please report it")
	}
	return true, nil
}

func (l *lab) follow() {
	for _, name := range watched {
		if l.watch[name] != nil {
			continue
		}
		if sub, err := l.e.Subscribe(name); err == nil {
			<-sub.Updates
			l.watch[name] = sub
		}
	}
}

func tables(e *engine.Engine) (string, error) {
	var sb strings.Builder
	for _, r := range e.Relations() {
		fmt.Fprintf(&sb, "%s %s\n", r.Name, r.Text)
		if r.IsView() {
			continue
		}
		d, err := e.Contents(r)
		if err != nil {
			return "", err
		}
		for _, c := range d.Rows {
			fmt.Fprintf(&sb, "%x\n", value.Key(c.Row))
		}
	}
	return sb.String(), nil
}

func failure(err error) map[string]any {
	out := map[string]any{"error": err.Error(), "powerLost": errors.Is(err, vfs.ErrPowerLost)}
	var e *sql.Error
	if errors.As(err, &e) && e.Pos > 0 {
		out["position"] = e.Pos
	}
	return out
}

func (l *lab) exec(text string) any {
	l.events, l.inFlight = nil, text
	res, err := l.e.Session().Run(text)
	if err == nil {
		if _, err := l.witness.Session().Run(text); err != nil {
			return failure(err)
		}
		if res != nil && res.Columns == nil {
			l.confirmed++
		}
		l.inFlight = ""
		err = l.upkeep()
	}
	if err != nil {
		out := failure(err)
		out["io"] = l.events
		return out
	}
	l.follow()
	out := map[string]any{"io": l.events, "changes": l.changes()}
	if res == nil {
		return out
	}
	out["tag"] = res.Tag
	if res.Columns != nil {
		out["columns"], out["rows"] = header(res.Columns), table(res.Rows, res.Columns)
	}
	return out
}

func (l *lab) upkeep() error {
	if l.e.NeedsFlush() {
		if err := l.e.Flush(); err != nil {
			return err
		}
	}
	if l.merge == nil {
		if l.merge = l.e.Compaction(); l.merge == nil {
			return nil
		}
		return l.merge.Merge()
	}
	err := l.merge.Install()
	l.merge = nil
	return err
}

func header(cols []flow.Column) []any {
	out := make([]any, len(cols))
	for i, c := range cols {
		out[i] = c.Name
	}
	return out
}

func cells(row value.Row, cols []flow.Column) []any {
	out := make([]any, len(cols))
	for i, c := range cols {
		if !row[i].IsNull() {
			out[i] = value.Format(row[i], c.Type)
		}
	}
	return out
}

func table(rows []value.Row, cols []flow.Column) []any {
	out := make([]any, len(rows))
	for i, r := range rows {
		out[i] = cells(r, cols)
	}
	return out
}

func (l *lab) changes() map[string]any {
	out := map[string]any{}
	for _, name := range watched {
		sub := l.watch[name]
		if sub == nil {
			continue
		}
		var rows []any
		for len(sub.Updates) > 0 {
			u := <-sub.Updates
			slices.SortStableFunc(u.Rows, func(a, b flow.Change) int { return int(a.N - b.N) })
			for _, c := range u.Rows {
				rows = append(rows, map[string]any{"n": c.N, "row": cells(c.Row, sub.Relation.Columns)})
			}
		}
		out[name] = rows
	}
	return out
}

func (l *lab) inspect() any {
	var out []any
	for _, f := range l.disk.Inspect(128) {
		out = append(out, map[string]any{"name": f.Name, "size": f.Size, "pieces": f.Pieces})
	}
	return out
}
