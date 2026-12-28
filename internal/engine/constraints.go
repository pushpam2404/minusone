package engine

import (
	"encoding/binary"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// constrain resolves the names in the constraints of s, whose columns are the last
// ones of r. r has its columns and primary key already.
func (w *Writer) constrain(r *flow.Relation, s *sql.CreateTable) error {
	first := len(r.Columns) - len(s.Columns)
	for i, c := range s.Columns {
		i += first
		r.Columns[i].Default = c.Default
		if c.Default == "" {
			continue
		}
		if _, err := defaultValue(r.Columns[i]); err != nil {
			return err
		}
	}
	for _, names := range s.Uniques {
		at, err := columnsNamed(r, names)
		if err != nil {
			return err
		}
		r.Indexes = append(r.Indexes, flow.Index{Columns: at, Unique: true})
	}
	r.Checks = append(r.Checks, s.Checks...)
	if err := prepareChecks(r); err != nil {
		return err
	}
	for _, f := range s.References {
		if err := w.reference(r, f); err != nil {
			return err
		}
	}
	return nil
}

func columnsNamed(r *flow.Relation, names []string) ([]int, error) {
	var at []int
	for _, name := range names {
		i, err := column(r, name)
		if err != nil {
			return nil, err
		}
		if slices.Contains(at, i) {
			return nil, sql.Errorf("42701", "column %q appears twice in a constraint", name)
		}
		at = append(at, i)
	}
	return at, nil
}

func (w *Writer) reference(r *flow.Relation, f sql.Reference) error {
	parent := r
	if f.Table != r.Name {
		var err error
		if parent, err = w.cat.need(f.Table); err != nil {
			return err
		}
	}
	if parent.IsView() || parent.Origin != "" {
		return sql.Errorf(sql.CodeUnsupported, "a foreign key can only point to an ordinary table, not to %q", f.Table)
	}
	key := parent.Key
	if f.Key != nil {
		var err error
		if key, err = columnsNamed(parent, f.Key); err != nil {
			return err
		}
	}
	if len(key) == 0 || len(key) != len(parent.Key) || slices.ContainsFunc(key, func(k int) bool { return !slices.Contains(parent.Key, k) }) {
		return sql.Errorf("42830", "a foreign key must point to the primary key of %q", f.Table)
	}
	at, err := columnsNamed(r, f.Columns)
	if err != nil {
		return err
	}
	if len(at) != len(key) {
		return sql.Errorf("42830", "number of referencing and referenced columns for foreign key disagree")
	}
	ordered := make([]int, len(key))
	for i, k := range parent.Key {
		ordered[i] = at[slices.Index(key, k)]
		// Keys are compared by their bytes, so the types have to be the same.
		have, want := r.Columns[ordered[i]].Type, parent.Columns[k].Type
		if have.Kind != want.Kind || have.Kind == value.Numeric && have.Mod != want.Mod {
			return sql.Errorf(sql.CodeTypeMismatch, "column %q is %s but the key it refers to is %s", r.Columns[ordered[i]].Name, have, want)
		}
	}
	r.References = append(r.References, flow.Reference{Table: parent.ID, Columns: ordered, OnDelete: f.OnDelete, Index: len(r.Indexes)})
	r.Indexes = append(r.Indexes, flow.Index{Columns: ordered})
	return nil
}

func scopeOf(r *flow.Relation) flow.Scope { return flow.Scope{Name: r.Name, Columns: r.Columns} }

func prepareChecks(r *flow.Relation) error {
	r.Conditions = nil
	for _, text := range r.Checks {
		x, err := sql.ParseExpr(text)
		if err != nil {
			return err
		}
		cond, err := flow.Condition(x, scopeOf(r))
		if err != nil {
			return err
		}
		r.Conditions = append(r.Conditions, cond)
	}
	return nil
}

func defaultValue(c flow.Column) (value.Value, error) {
	if c.Default == "" {
		return value.Value{}, nil
	}
	x, err := sql.ParseExprNow(c.Default)
	if err != nil {
		return value.Value{}, err
	}
	return flow.Constant(x, c.Type)
}

func names(r *flow.Relation, at []int) string {
	out := make([]string, len(at))
	for i, k := range at {
		out[i] = r.Columns[k].Name
	}
	return strings.Join(out, ", ")
}

func check(r *flow.Relation, row value.Row) error {
	for i, c := range r.Columns {
		if c.NotNull && row[i].IsNull() {
			return sql.Errorf(sql.CodeNotNull, "null value in column %q of relation %q violates not-null constraint", c.Name, r.Name)
		}
	}
	for i, cond := range r.Conditions {
		v, err := cond.Eval(row)
		if err != nil {
			return err
		}
		if !v.IsNull() && !v.True() {
			return sql.Errorf(sql.CodeCheck, "new row for relation %q violates check constraint (%s)", r.Name, r.Checks[i])
		}
	}
	return nil
}

// pick encodes some columns of a row. It returns false if one of them is NULL,
// which equals nothing.
func pick(row value.Row, at []int) (string, bool) {
	var b []byte
	for _, i := range at {
		if row[i].IsNull() {
			return "", false
		}
		b = value.Append(b, row[i])
	}
	return string(b), true
}

// indexPrefix is where the entries of an index are: columns, then the key of the
// row, to the number of copies.
func indexPrefix(r *flow.Relation, index int) string {
	return flow.StatePrefix(r.ID) + string(binary.BigEndian.AppendUint16(nil, uint16(index)))
}

// indexed returns the keys of the rows with the given column values.
func (w *Writer) indexed(r *flow.Relation, index int, columns string) ([]string, error) {
	prefix := indexPrefix(r, index) + columns
	var out []string
	for e, err := range w.tx.Scan(prefix) {
		if err != nil {
			return nil, err
		}
		out = append(out, e.Key[len(prefix):])
	}
	return out, nil
}

// reindex adds or removes the index entries of a row and notes what the foreign
// keys have to look at once the statement is over.
func (w *Writer) reindex(r *flow.Relation, key string, row value.Row, n int64) error {
	for i, index := range r.Indexes {
		columns, ok := pick(row, index.Columns)
		if !ok {
			continue
		}
		if index.Unique && n > 0 {
			taken, err := w.indexed(r, i, columns)
			if err != nil {
				return err
			}
			if len(taken) > 0 {
				return sql.Errorf(sql.CodeUnique, "duplicate key value violates unique constraint on %s of %q", names(r, index.Columns), r.Name)
			}
		}
		if err := flow.Count(w.tx, indexPrefix(r, i)+columns+key, n); err != nil {
			return err
		}
	}
	if n > 0 && len(r.References) > 0 {
		w.added = append(w.added, touched{r, key})
	}
	if n < 0 && w.cat.referenced(r) {
		w.removed = append(w.removed, touched{r, key})
	}
	return nil
}

// touched is a row that a foreign key may depend on.
type touched struct {
	r   *flow.Relation
	key string
}

func (c *catalog) referenced(r *flow.Relation) bool {
	for _, o := range c.byID {
		if slices.ContainsFunc(o.References, func(f flow.Reference) bool { return f.Table == r.ID }) {
			return true
		}
	}
	return false
}

// enforce checks the foreign keys of everything the statement touched. Following
// ON DELETE can touch more rows, which join the list. The keys are taken in the
// order they were made, as in Postgres: it matters when one row refers twice.
func (w *Writer) enforce(deletes bool) error {
	for len(w.removed) > 0 {
		t := w.removed[0]
		w.removed = w.removed[1:]
		if _, there, err := w.tx.Get(t.key); err != nil || there {
			if err != nil {
				return err
			}
			continue
		}
		for _, child := range w.cat.all() {
			for _, f := range child.References {
				if f.Table == t.r.ID {
					if err := w.orphans(t, child, f, deletes); err != nil {
						return err
					}
				}
			}
		}
	}
	for _, t := range w.added {
		if _, there, err := w.tx.Get(t.key); err != nil || !there {
			if err != nil {
				return err
			}
			continue // gone again before the statement ended
		}
		// ON DELETE SET NULL may have changed the row again since it was noted.
		row, _, err := w.stored(t.r, t.key)
		if err != nil {
			return err
		}
		for _, f := range t.r.References {
			columns, ok := pick(row, f.Columns)
			if !ok {
				continue
			}
			parent := w.cat.byID[f.Table]
			if _, there, err := w.tx.Get(flow.TablePrefix(parent.ID) + columns); err != nil {
				return err
			} else if !there {
				return sql.Errorf(sql.CodeForeignKey, "insert or update on table %q violates foreign key: %s is not in %q", t.r.Name, names(t.r, f.Columns), parent.Name)
			}
		}
	}
	w.added = nil
	return nil
}

// orphans deals with the rows of child that refer to the removed row t.
func (w *Writer) orphans(t touched, child *flow.Relation, f flow.Reference, deletes bool) error {
	columns := strings.TrimPrefix(t.key, flow.TablePrefix(t.r.ID))
	keys, err := w.indexed(child, f.Index, columns)
	if err != nil || len(keys) == 0 {
		return err
	}
	if f.OnDelete == "" || !deletes {
		return sql.Errorf(sql.CodeForeignKey, "update or delete on table %q violates a foreign key: rows of %q still refer to it", t.r.Name, child.Name)
	}
	for _, key := range keys {
		row, copies, err := w.stored(child, key)
		if err != nil {
			return err
		}
		for range copies {
			if err := w.Delete(child, row); err != nil {
				return err
			}
			if f.OnDelete == "cascade" {
				continue
			}
			next := slices.Clone(row)
			for _, i := range f.Columns {
				next[i] = value.Value{}
			}
			if err := w.Insert(child, next); err != nil {
				return err
			}
		}
	}
	return nil
}

// stored returns the row at key and how often it is there.
func (w *Writer) stored(r *flow.Relation, key string) (value.Row, int64, error) {
	if !r.Counted() {
		row, err := w.get(r, key)
		return row, 1, err
	}
	b, ok, err := w.tx.Get(key)
	if err != nil || !ok {
		return nil, 0, err
	}
	row, err := value.DecodeRow(strings.TrimPrefix(key, flow.ViewPrefix(r.ID)))
	n, _ := binary.Varint(b)
	return row, n, err
}
