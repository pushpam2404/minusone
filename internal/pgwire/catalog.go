package pgwire

import (
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/pushpam2404/minusone/internal/engine"
	"github.com/pushpam2404/minusone/internal/flow"
	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// There is no system catalog. These are the questions psql 17 and common drivers
// ask, recognised by their text and answered from the list of relations.

const databaseName, schemaName = "minusone", "public"

var (
	namePattern  = regexp.MustCompile(`c\.relname OPERATOR\(pg_catalog\.~\) '\^\((.*)\)\$' COLLATE`)
	likePattern  = regexp.MustCompile(`\(c\.relname\) LIKE E?'([^']*)%'`)
	relationKind = regexp.MustCompile(`c\.relkind IN \(([^)]*)\)`)
	oidPattern   = regexp.MustCompile(`'(\d+)'`)
	catalogName  = regexp.MustCompile(`(?i)pg_catalog\.|information_schema\.|\bfrom\s+pg_`)
)

// catalog answers a query about the database itself. It returns neither a result
// nor an error for any other text.
func (c *conn) catalog(src string) (*engine.Result, error) {
	q := strings.TrimRight(strings.TrimSpace(src), "; \t\r\n")
	if len(q) < 6 || !strings.EqualFold(q[:6], "select") {
		return nil, nil
	}
	answer := c.functions(q[6:])
	if answer == nil {
		answer = c.psqlQuery(q)
	}
	if answer != nil && c.sess.Status() == 'E' {
		return nil, sql.Errorf("25P02", "current transaction is aborted, commands ignored until end of transaction block")
	}
	return answer, nil
}

// catalogError says plainly why a query on the catalog that is not recognised
// failed, instead of complaining about its syntax or a missing table.
func catalogError(src string, err error) error {
	var se *sql.Error
	if !errors.As(err, &se) || !catalogName.MatchString(src) {
		return err
	}
	switch se.Code {
	case sql.CodeSyntax, sql.CodeUnsupported, sql.CodeNoTable, sql.CodeNoColumn, sql.CodeNoFunction:
		return sql.Errorf(sql.CodeUnsupported,
			"there is no system catalog, only the queries of psql's \\d commands are answered (try SHOW TABLES or SHOW VIEWS)")
	}
	return err
}

// functions answers a SELECT of nothing but the functions drivers start with.
func (c *conn) functions(list string) *engine.Result {
	var names []string
	var row value.Row
	for _, item := range strings.Split(list, ",") {
		name := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(item)), "pg_catalog.")
		name = strings.TrimSuffix(name, "()")
		answer, ok := map[string]string{
			"version":          "PostgreSQL 17.0 (minusone)",
			"current_schema":   schemaName,
			"current_database": databaseName,
			"current_user":     c.user,
			"session_user":     c.user,
		}[name]
		if !ok {
			return nil
		}
		names, row = append(names, name), append(row, value.OfText(answer))
	}
	return table(names, row)
}

// table builds a result of text columns. psql reads them by position.
func table(names []string, rows ...value.Row) *engine.Result {
	cols := make([]flow.Column, len(names))
	for i, name := range names {
		cols[i] = flow.Column{Name: name, Type: value.TextType}
	}
	return &engine.Result{Columns: cols, Rows: rows, Tag: "SELECT " + itoa(len(rows))}
}

func texts(s ...string) value.Row {
	row := make(value.Row, len(s))
	for i, v := range s {
		row[i] = value.OfText(v)
	}
	return row
}

func (c *conn) psqlQuery(q string) *engine.Result {
	has := func(parts ...string) bool {
		return !slices.ContainsFunc(parts, func(p string) bool { return !strings.Contains(q, p) })
	}
	switch {
	case has("FROM pg_catalog.pg_database d", `as "Name"`):
		return table([]string{"Name", "Owner", "Encoding"}, texts(databaseName, c.user, "UTF8"))
	// Any tab completion: an error would abort the user's open transaction.
	case has("pg_catalog.", "LIKE ", "LIMIT 1000"):
		return c.completions(q)
	case has(`as "Schema"`, `as "Type"`, "FROM pg_catalog.pg_class c") && !has(`"Size"`) && !has("n.nspname OPERATOR"):
		return c.list(q)
	case has("SELECT c.oid,", "n.nspname,", "FROM pg_catalog.pg_class c") && !has("n.nspname OPERATOR"):
		var rows []value.Row
		for _, r := range c.matching(q) {
			rows = append(rows, texts(itoa(int(r.ID)), schemaName, r.Name))
		}
		return table([]string{"oid", "nspname", "relname"}, rows...)
	}

	m := oidPattern.FindStringSubmatch(q)
	if m == nil {
		return nil
	}
	// What psql also asks about a table and this database never has.
	for _, never := range []string{
		"FROM pg_catalog.pg_policy", "FROM pg_catalog.pg_statistic_ext", "FROM pg_catalog.pg_publication",
		"pg_catalog.pg_inherits", "FROM pg_catalog.pg_rewrite",
	} {
		if has(never) {
			return table([]string{"none"})
		}
	}
	id, _ := strconv.Atoi(m[1])
	rels := c.srv.e.Relations()
	i := slices.IndexFunc(rels, func(r *flow.Relation) bool { return int(r.ID) == id })
	if i < 0 {
		return nil
	}
	return describeRelation(q, rels[i])
}

// matching returns the relations whose names fit the pattern psql made of the
// argument of \d, or all of them when there is none.
func (c *conn) matching(q string) []*flow.Relation {
	rels := slices.SortedFunc(slices.Values(c.srv.e.Relations()), func(a, b *flow.Relation) int {
		return strings.Compare(a.Name, b.Name)
	})
	m := namePattern.FindStringSubmatch(q)
	if m == nil {
		return rels
	}
	re, err := regexp.Compile("^(" + m[1] + ")$")
	if err != nil {
		return nil
	}
	return slices.DeleteFunc(rels, func(r *flow.Relation) bool { return !re.MatchString(r.Name) })
}

// kind is the letter pg_class.relkind would hold.
func kind(r *flow.Relation) string {
	if r.IsView() {
		return "m"
	}
	return "r"
}

func wanted(q string, r *flow.Relation) bool {
	m := relationKind.FindStringSubmatch(q)
	return m == nil || strings.Contains(m[1], "'"+kind(r)+"'")
}

// list answers \d, \dt, \dv and \dm.
func (c *conn) list(q string) *engine.Result {
	var rows []value.Row
	for _, r := range c.matching(q) {
		if !wanted(q, r) {
			continue
		}
		what := "table"
		if r.IsView() {
			what = "materialized view"
		}
		rows = append(rows, texts(schemaName, r.Name, what, c.user))
	}
	return table([]string{"Schema", "Name", "Type", "Owner"}, rows...)
}

func (c *conn) completions(q string) *engine.Result {
	var rows []value.Row
	if m := likePattern.FindStringSubmatch(q); m != nil {
		prefix := strings.ReplaceAll(m[1], `\`, "")
		for _, r := range c.matching(q) {
			if strings.HasPrefix(r.Name, prefix) && wanted(q, r) {
				rows = append(rows, value.Row{value.OfText(r.Name), {}})
			}
		}
	}
	return table([]string{"relname", "nspname"}, rows...)
}

// describeRelation answers the queries behind \d name about one relation.
func describeRelation(q string, r *flow.Relation) *engine.Result {
	no := value.OfText("f")
	yesNo := func(b bool) value.Value {
		if b {
			return value.OfText("t")
		}
		return no
	}
	switch {
	case strings.Contains(q, "SELECT c.relchecks"):
		return table([]string{"relchecks", "relkind", "relhasindex", "relhasrules", "relhastriggers",
			"relrowsecurity", "relforcerowsecurity", "relhasoids", "relispartition", "reloptions",
			"reltablespace", "reloftype", "relpersistence", "relreplident", "amname"},
			value.Row{value.OfText("0"), value.OfText(kind(r)), yesNo(!r.IsView()), no, no,
				no, no, no, no, value.OfText(""),
				value.OfText("0"), value.OfText(""), value.OfText("p"), value.OfText("d"), value.OfText("heap")})
	case strings.Contains(q, "FROM pg_catalog.pg_attribute a"):
		names := []string{"attname", "format_type", "default", "attnotnull", "attcollation", "attidentity", "attgenerated"}
		if strings.Contains(q, "a.attstorage") {
			names = append(names, "attstorage", "attcompression", "attstattarget", "description")
		}
		var rows []value.Row
		for i, col := range r.Columns {
			row := make(value.Row, len(names)) // NULL unless set below
			row[0], row[1] = value.OfText(col.Name), value.OfText(col.Type.String())
			row[3] = yesNo(col.NotNull || slices.Contains(r.Key, i))
			row[5], row[6] = value.OfText(""), value.OfText("")
			if len(names) > 7 {
				storage := "p"
				if col.Type.Kind == value.Text || col.Type.Kind == value.Numeric {
					storage = "x"
				}
				row[7], row[8] = value.OfText(storage), value.OfText("")
			}
			rows = append(rows, row)
		}
		return table(names, rows...)
	case strings.Contains(q, "pg_catalog.pg_index i"):
		names := []string{"relname", "indisprimary", "indisunique", "indisclustered", "indisvalid", "indexdef",
			"constraintdef", "contype", "condeferrable", "condeferred", "indisreplident", "reltablespace"}
		if r.IsView() {
			return table(names)
		}
		key := make([]string, len(r.Key))
		for i, k := range r.Key {
			key[i] = r.Columns[k].Name
		}
		index, on := r.Name+"_pkey", "("+strings.Join(key, ", ")+")"
		return table(names, texts(index, "t", "t", "f", "t",
			"CREATE UNIQUE INDEX "+index+" ON "+schemaName+"."+r.Name+" USING btree "+on,
			"PRIMARY KEY "+on, "p", "f", "f", "f", "0"))
	case strings.Contains(q, "pg_get_viewdef"):
		return table([]string{"pg_get_viewdef"}, texts(r.Text))
	}
	return nil
}
