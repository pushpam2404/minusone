package cdc

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// table is one published table as Postgres describes it.
type table struct {
	stmt sql.CreateTable
	from string // the SELECT that copies it
}

// upstream is what the engine's own types do not say about the published columns.
type upstream struct {
	required map[column]bool // NOT NULL
	padded   map[column]bool // char(n), whose trailing spaces mean nothing
	enums    map[uint32]bool // type OIDs
}

func ident(s string) string   { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
func literal(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func text(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// columnType maps a Postgres type OID and modifier to an engine type.
//
// Types that are only stored and compared for equality arrive as text. Dates and
// lower case UUIDs even sort correctly that way.
func (u upstream) columnType(oid uint32, mod int32) (value.Type, error) {
	if u.enums[oid] {
		return value.TextType, nil
	}
	switch oid {
	case 16:
		return value.BoolType, nil
	case 21, 23:
		return value.Int4, nil
	case 20:
		return value.Int8, nil
	case 25, 1043, 1042, 114, 3802, 1082, 2950: // text, varchar, char, json, jsonb, date, uuid
		return value.TextType, nil
	case 1184, 1114: // a timestamp without time zone is read as UTC
		return value.TimeType, nil
	case 1700:
		if mod < 4 {
			return value.Type{}, errors.New("numeric needs a declared scale, like numeric(12,2)")
		}
		// The scale is an 11 bit signed number.
		scale := int((mod-4)&0x7ff^1024) - 1024
		if scale < 0 {
			return value.Type{}, errors.New("numeric with a negative scale is not supported")
		}
		return value.Type{Kind: value.Numeric, Mod: scale, Prec: int((mod - 4) >> 16)}, nil
	}
	return value.Type{}, fmt.Errorf("unsupported column type (OID %d): leave the column out with a column list, like CREATE PUBLICATION p FOR TABLE t (id, name)", oid)
}

// describe also records which columns upstream declares NOT NULL.
func (f *follower) describe(c *conn) ([]table, error) {
	tables, up, err := describe(c, f.c.Publication)
	f.up = up
	return tables, err
}

// describe reads the tables of a publication and rejects what cannot be followed.
func describe(c *conn, publication string) (out []table, up upstream, err error) {
	up = upstream{map[column]bool{}, map[column]bool{}, map[uint32]bool{}}
	pub, err := c.query("SELECT pubinsert AND pubupdate AND pubdelete AND pubtruncate FROM pg_publication WHERE pubname = " + literal(publication))
	if err != nil {
		return nil, up, err
	}
	if len(pub) == 0 {
		return nil, up, fmt.Errorf("publication %q does not exist", publication)
	}
	if text(pub[0][0]) != "t" {
		return nil, up, fmt.Errorf("publication %q must publish insert, update, delete and truncate", publication)
	}
	cols, err := c.query(`SELECT p.schemaname, p.tablename, r.relkind, r.relreplident, a.attname, a.atttypid, a.atttypmod,
		coalesce(array_position(i.indkey::int2[], a.attnum)::text, ''), coalesce(p.rowfilter, ''), a.attnotnull, y.typtype
		FROM pg_publication_tables p
		JOIN pg_namespace n ON n.nspname = p.schemaname
		JOIN pg_class r ON r.relnamespace = n.oid AND r.relname = p.tablename
		JOIN pg_attribute a ON a.attrelid = r.oid AND a.attnum > 0 AND NOT a.attisdropped
			AND a.attgenerated = '' AND a.attname = ANY(p.attnames)
		JOIN pg_type y ON y.oid = a.atttypid
		LEFT JOIN pg_index i ON i.indrelid = r.oid AND i.indisprimary AND i.indimmediate
		WHERE p.pubname = ` + literal(publication) + ` ORDER BY p.schemaname, p.tablename, a.attnum`)
	if err != nil {
		return nil, up, err
	}
	var keys []map[int]string // position in the primary key to column name
	last := ""
	for _, r := range cols {
		schema, name, col := text(r[0]), text(r[1]), text(r[4])
		full := ident(schema) + "." + ident(name)
		if full != last {
			last = full
			if slices.ContainsFunc(out, func(t table) bool { return t.stmt.Name == name }) {
				return nil, up, fmt.Errorf("publication has two tables named %q in different schemas", name)
			}
			if id := text(r[3]); id != "d" && id != "f" {
				return nil, up, fmt.Errorf("table %s: replica identity must be DEFAULT or FULL", full)
			}
			from := full
			if text(r[2]) == "r" {
				from = "ONLY " + full
			}
			if filter := text(r[8]); filter != "" {
				from += " WHERE " + filter
			}
			out = append(out, table{stmt: sql.CreateTable{Name: name}, from: from})
			keys = append(keys, map[int]string{})
		}
		t := &out[len(out)-1]
		oid, _ := strconv.ParseUint(text(r[5]), 10, 32)
		mod, _ := strconv.ParseInt(text(r[6]), 10, 32)
		if text(r[10]) == "e" {
			up.enums[uint32(oid)] = true
		}
		typ, err := up.columnType(uint32(oid), int32(mod))
		if err != nil {
			return nil, up, fmt.Errorf("table %s, column %q: %w", full, col, err)
		}
		t.stmt.Columns = append(t.stmt.Columns, sql.ColumnDef{Name: col, Type: typ})
		up.required[column{name, col}] = text(r[9]) == "t"
		up.padded[column{name, col}] = oid == 1042
		if at := text(r[7]); at != "" {
			n, _ := strconv.Atoi(at)
			keys[len(keys)-1][n] = col
		}
	}
	if len(out) == 0 {
		return nil, up, fmt.Errorf("publication %q publishes no tables", publication)
	}
	for i := range out {
		positions := make([]int, 0, len(keys[i]))
		for p := range keys[i] {
			positions = append(positions, p)
		}
		slices.Sort(positions)
		for _, p := range positions {
			out[i].stmt.Key = append(out[i].stmt.Key, keys[i][p])
		}
		if len(positions) == 0 {
			return nil, up, fmt.Errorf("table %q has no non-deferrable primary key (or the publication's column list leaves it out)", out[i].stmt.Name)
		}
	}
	return out, up, nil
}

// matches reports whether an engine table still has the shape Postgres has.
func matches(r *flow.Relation, s sql.CreateTable) bool {
	same := func(c flow.Column, d sql.ColumnDef) bool { return c.Name == d.Name && c.Type == d.Type }
	if !slices.EqualFunc(r.Columns, s.Columns, same) || len(r.Key) != len(s.Key) {
		return false
	}
	for i, k := range r.Key {
		if r.Columns[k].Name != s.Key[i] {
			return false
		}
	}
	return true
}

func owned(e *engine.Engine, origin string) map[string]*flow.Relation {
	out := map[string]*flow.Relation{}
	for _, r := range e.Relations() {
		if r.Origin == origin {
			out[r.Name] = r
		}
	}
	return out
}

func checkSchema(e *engine.Engine, origin string, tables []table) error {
	have := owned(e, origin)
	for _, t := range tables {
		r := have[t.stmt.Name]
		if r == nil || !matches(r, t.stmt) {
			return fmt.Errorf("schema changed: table %q in postgres no longer matches the copy here. Schema changes are not replicated, so sync again from an empty database", t.stmt.Name)
		}
		delete(have, t.stmt.Name)
	}
	for name := range have {
		return fmt.Errorf("schema changed: table %q is no longer published", name)
	}
	return nil
}
