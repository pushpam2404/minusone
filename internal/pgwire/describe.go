package pgwire

import (
	"cmp"
	"slices"
	"strings"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/value"
)

func flag(b bool) string {
	if b {
		return "t"
	}
	return "f"
}

// describeRelation answers the queries behind \d name about one of rels.
func describeRelation(q string, r *flow.Relation, rels []*flow.Relation) *engine.Result {
	switch {
	case strings.Contains(q, "SELECT c.relchecks"):
		return table([]string{"relchecks", "relkind", "relhasindex", "relhasrules", "relhastriggers",
			"relrowsecurity", "relforcerowsecurity", "relhasoids", "relispartition", "reloptions",
			"reltablespace", "reloftype", "relpersistence", "relreplident", "amname"},
			// psql asks about foreign keys only when there are triggers.
			texts(itoa(len(r.Checks)), kind(r), flag(len(indexes(r)) > 0), "f", flag(!r.IsView()),
				"f", "f", "f", "f", "", "0", "", "p", "d", "heap"))
	case strings.Contains(q, "FROM pg_catalog.pg_attribute a"):
		return attributes(r, strings.Contains(q, "a.attstorage"))
	case strings.Contains(q, "pg_catalog.pg_index i"):
		return table([]string{"relname", "indisprimary", "indisunique", "indisclustered", "indisvalid", "indexdef",
			"constraintdef", "contype", "condeferrable", "condeferred", "indisreplident", "reltablespace"}, indexes(r)...)
	case strings.Contains(q, "r.contype = 'c'"):
		var rows []value.Row
		for i, check := range r.Checks {
			name := r.Name + "_check"
			if i > 0 {
				name += itoa(i)
			}
			rows = append(rows, texts(name, "CHECK ("+check+")"))
		}
		return table([]string{"conname", "condef"}, rows...)
	case strings.Contains(q, "r.contype = 'f'"):
		var rows []value.Row
		for _, f := range foreignKeys([]*flow.Relation{r}, rels) {
			rows = append(rows, texts("t", f.name, f.definition, r.Name))
		}
		return table([]string{"sametable", "conname", "condef", "ontable"}, rows...)
	case strings.Contains(q, "confrelid"):
		var rows []value.Row
		for _, f := range foreignKeys(rels, rels) {
			if f.parent == r {
				rows = append(rows, texts(f.name, f.child.Name, f.definition))
			}
		}
		return table([]string{"conname", "ontable", "condef"}, rows...)
	case strings.Contains(q, "pg_get_viewdef"):
		return table([]string{"pg_get_viewdef"}, texts(r.Text))
	}
	return nil
}

func attributes(r *flow.Relation, verbose bool) *engine.Result {
	names := []string{"attname", "format_type", "default", "attnotnull", "attcollation", "attidentity", "attgenerated"}
	if verbose {
		names = append(names, "attstorage", "attcompression", "attstattarget", "description")
	}
	var rows []value.Row
	for i, col := range r.Columns {
		row := make(value.Row, len(names)) // NULL unless set below
		row[0], row[1] = value.OfText(col.Name), value.OfText(col.Type.String())
		if col.Default != "" {
			row[2] = value.OfText(col.Default)
		}
		row[3] = value.OfText(flag(col.NotNull || slices.Contains(r.Key, i)))
		row[5], row[6] = value.OfText(""), value.OfText("")
		if verbose {
			storage := "p"
			if col.Type.Kind == value.Text || col.Type.Kind == value.Numeric {
				storage = "x"
			}
			row[7], row[8] = value.OfText(storage), value.OfText("")
		}
		rows = append(rows, row)
	}
	return table(names, rows...)
}

func columnNames(r *flow.Relation, at []int) []string {
	names := make([]string, len(at))
	for i, k := range at {
		names[i] = r.Columns[k].Name
	}
	return names
}

// indexes lists the primary key and the unique constraints. The indexes behind
// foreign keys are left out, as Postgres has none there.
func indexes(r *flow.Relation) []value.Row {
	var rows []value.Row
	add := func(primary bool, name, constraint, letter string, at []int) {
		on := "(" + strings.Join(columnNames(r, at), ", ") + ")"
		rows = append(rows, texts(name, flag(primary), "t", "f", "t",
			"CREATE UNIQUE INDEX "+name+" ON "+schemaName+"."+r.Name+" USING btree "+on,
			constraint+" "+on, letter, "f", "f", "f", "0"))
	}
	if len(r.Key) > 0 {
		add(true, r.Name+"_pkey", "PRIMARY KEY", "p", r.Key)
	}
	for _, index := range r.Indexes {
		if index.Unique {
			add(false, r.Name+"_"+strings.Join(columnNames(r, index.Columns), "_")+"_key", "UNIQUE", "u", index.Columns)
		}
	}
	return rows
}

type foreignKey struct {
	child, parent    *flow.Relation
	name, definition string
}

func foreignKeys(children, rels []*flow.Relation) []foreignKey {
	var keys []foreignKey
	for _, child := range children {
		for _, f := range child.References {
			parent := rels[slices.IndexFunc(rels, func(r *flow.Relation) bool { return r.ID == f.Table })]
			names := columnNames(child, f.Columns)
			definition := "FOREIGN KEY (" + strings.Join(names, ", ") + ") REFERENCES " +
				parent.Name + "(" + strings.Join(columnNames(parent, parent.Key), ", ") + ")"
			if f.OnDelete != "" {
				definition += " ON DELETE " + strings.ToUpper(f.OnDelete)
			}
			keys = append(keys, foreignKey{child, parent, child.Name + "_" + strings.Join(names, "_") + "_fkey", definition})
		}
	}
	slices.SortFunc(keys, func(a, b foreignKey) int { return cmp.Compare(a.name, b.name) })
	return keys
}
