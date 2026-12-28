package engine

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/sql"
)

// Keys under 0x00 hold everything that is not data.
const (
	catalogPrefix = "\x00relation/"
	nextIDKey     = "\x00next-id"
	sourcePrefix  = "\x00source/"
	layoutKey     = "\x00layout"
)

// layout changes when the stored form of a view's memory does. Reading old state
// with new operators would give wrong answers without any error.
const layout = "2"

// catalog is immutable: a change makes a new one.
type catalog struct {
	byName map[string]*flow.Relation
	byID   map[uint32]*flow.Relation
	views  []*flow.Relation // by id, so a view comes after everything it reads
}

func newCatalog(rels []*flow.Relation) *catalog {
	c := &catalog{byName: map[string]*flow.Relation{}, byID: map[uint32]*flow.Relation{}}
	slices.SortFunc(rels, func(a, b *flow.Relation) int { return int(a.ID) - int(b.ID) })
	for _, r := range rels {
		c.byName[r.Name], c.byID[r.ID] = r, r
		if r.IsView() {
			c.views = append(c.views, r)
		}
	}
	return c
}

func (c *catalog) all() []*flow.Relation {
	return slices.SortedFunc(maps.Values(c.byID), func(a, b *flow.Relation) int { return int(a.ID) - int(b.ID) })
}

func (c *catalog) with(r *flow.Relation) *catalog { return newCatalog(append(c.all(), r)) }

func (c *catalog) without(r *flow.Relation) *catalog {
	return newCatalog(slices.DeleteFunc(c.all(), func(o *flow.Relation) bool { return o == r }))
}

func (c *catalog) lookup(name string) *flow.Relation { return c.byName[name] }

func (c *catalog) need(name string) (*flow.Relation, error) {
	if r := c.byName[name]; r != nil {
		return r, nil
	}
	return nil, sql.Errorf(sql.CodeNoTable, "relation %q does not exist", name)
}

func catalogKey(id uint32) string {
	return string(binary.BigEndian.AppendUint32([]byte(catalogPrefix), id))
}

func loadCatalog(s flow.Reader) (*catalog, error) {
	c := newCatalog(nil)
	for e, err := range s.Scan(catalogPrefix) {
		if err != nil {
			return nil, err
		}
		r := &flow.Relation{}
		if err := json.Unmarshal(e.Val, r); err != nil {
			return nil, err
		}
		if r.IsView() {
			if err := r.Replan(c.lookup); err != nil {
				return nil, err
			}
		}
		if err := prepareChecks(r); err != nil {
			return nil, err
		}
		c = c.with(r)
	}
	if b, _, err := s.Get(layoutKey); err != nil || len(c.byID) > 0 && string(b) != layout {
		return nil, errors.Join(err, errors.New("this database was made by another version of minusone: load the data into a new directory"))
	}
	return c, nil
}

func nextID(tx *kv.Tx) (uint32, error) {
	b, ok, err := tx.Get(nextIDKey)
	if err != nil {
		return 0, err
	}
	id := uint32(1)
	if ok {
		id = binary.BigEndian.Uint32(b)
	}
	tx.Put(nextIDKey, binary.BigEndian.AppendUint32(nil, id+1))
	return id, nil
}

func (w *Writer) register(r *flow.Relation) error {
	if w.cat.lookup(r.Name) != nil {
		return sql.Errorf(sql.CodeDuplicate, "relation %q already exists", r.Name)
	}
	if strings.HasPrefix(r.Name, "pg_") {
		return sql.Errorf("42939", "names starting with pg_ are reserved")
	}
	seen := map[string]bool{}
	for _, c := range r.Columns {
		if seen[c.Name] {
			return sql.Errorf("42701", "column %q specified more than once", c.Name)
		}
		seen[c.Name] = true
	}
	def, err := json.Marshal(r)
	if err != nil {
		return err
	}
	w.tx.Put(catalogKey(r.ID), def)
	w.tx.Put(layoutKey, []byte(layout))
	w.cat = w.cat.with(r)
	return nil
}

// CreateTable adds a table.
func (w *Writer) CreateTable(s *sql.CreateTable, origin string) error {
	r := &flow.Relation{Name: s.Name, Origin: origin, Key: []int{}}
	for _, c := range s.Columns {
		r.Columns = append(r.Columns, flow.Column{Name: c.Name, Type: c.Type, NotNull: c.NotNull})
	}
	for _, k := range s.Key {
		i := slices.IndexFunc(r.Columns, func(c flow.Column) bool { return c.Name == k })
		if i < 0 {
			return sql.Errorf(sql.CodeNoColumn, "column %q named in key does not exist", k)
		}
		if slices.Contains(r.Key, i) {
			return sql.Errorf("42701", "column %q appears twice in the primary key", k)
		}
		r.Columns[i].NotNull = true
		r.Key = append(r.Key, i)
	}
	id, err := nextID(w.tx)
	if err != nil {
		return err
	}
	r.ID = id // known before the constraints, which may point back here
	if err := w.constrain(r, s); err != nil {
		return err
	}
	return w.register(r)
}

// CreateView plans a query, computes it once and keeps it up to date from then on.
//
// shortcut: the result and the view's memory are one transaction and must fit in
// RAM, load them in several commits once they do not.
func (w *Writer) CreateView(name, text string, q *sql.Query) error {
	plan, err := flow.PlanView(q, w.cat.lookup)
	if err != nil {
		return err
	}
	r := &flow.Relation{Name: name, Text: text, Columns: plan.Columns, Plan: plan}
	if err := w.settle(); err != nil {
		return err
	}
	if r.ID, err = nextID(w.tx); err != nil {
		return err
	}
	return w.fill(r)
}

// fill registers a view and computes it.
func (w *Writer) fill(r *flow.Relation) error {
	if err := w.register(r); err != nil {
		return err
	}
	var reads []*flow.Relation
	for _, id := range r.Plan.Reads {
		reads = append(reads, w.cat.byID[id])
	}
	return r.Plan.Load(w.tx, flow.StatePrefix(r.ID), reads, w.loadChunk, func(d flow.Delta) error {
		_, err := flow.Apply(w.tx, r.ID, d)
		return err
	})
}

// Drop removes a table or view that nothing else reads.
func (w *Writer) Drop(s *sql.Drop) error {
	r := w.cat.lookup(s.Name)
	if r == nil && s.IfExists {
		return nil
	}
	if r == nil {
		_, err := w.cat.need(s.Name)
		return err
	}
	if r.IsView() != s.View {
		kind := map[bool]string{true: "materialized view", false: "table"}
		return sql.Errorf(sql.CodeWrongObject, "%q is a %s", s.Name, kind[r.IsView()])
	}
	for _, v := range w.cat.views {
		if slices.Contains(v.Plan.Reads, r.ID) {
			return sql.Errorf(sql.CodeDependent, "cannot drop %q because view %q reads it", r.Name, v.Name)
		}
	}
	for _, o := range w.cat.all() {
		if o != r && slices.ContainsFunc(o.References, func(f flow.Reference) bool { return f.Table == r.ID }) {
			return sql.Errorf(sql.CodeDependent, "cannot drop %q because table %q refers to it", r.Name, o.Name)
		}
	}
	if err := w.settle(); err != nil {
		return err
	}
	w.cat = w.cat.without(r)
	return w.wipe(r)
}

// wipe removes everything stored for a relation, its definition included.
func (w *Writer) wipe(r *flow.Relation) error {
	for _, prefix := range []string{
		flow.TablePrefix(r.ID), flow.ViewPrefix(r.ID), flow.StatePrefix(r.ID), flow.ErrPrefix(r.ID), catalogKey(r.ID),
	} {
		for e, err := range w.tx.Scan(prefix) {
			if err != nil {
				return err
			}
			w.tx.Delete(e.Key)
		}
	}
	return nil
}
