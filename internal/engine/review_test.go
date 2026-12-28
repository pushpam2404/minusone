package engine

import (
	"fmt"
	"strings"
	"testing"

	"github.com/pushpam2404/minusone/internal/sql"
	"github.com/pushpam2404/minusone/internal/value"
)

// Constants that print alike but differ in type are different expressions.
func TestConstantsKeepTheirType(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key)")
	run(t, s, "insert into t values (1)")
	run(t, s, "create view v as select sum('1'::int4) as a, sum('1'::int8) as b from t")
	for q, want := range map[string]string{
		"select b + 0 from v": "1",
		"select min('1'::int4) as a, min('1'::numeric(10,0)) + 0.5 as b from t":          "1 1.5",
		"select '1'::int4 as a, '1'::numeric(10,0) + 0.5 as b from t group by '1'::int4": "1 1.5",
	} {
		if got := run(t, s, q); got != want {
			t.Errorf("%s = %s, want %s", q, got, want)
		}
	}
}

func TestTooManyAggregates(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key, x int)")
	run(t, s, "insert into t values (1, 10), (2, 20)")
	list := func(n int) string {
		var parts []string
		for i := range n {
			parts = append(parts, fmt.Sprintf("min(x + %d) as a%d", i, i))
		}
		return strings.Join(parts, ", ")
	}
	if got := run(t, s, "create view v as select "+list(256)+" from t"); !strings.Contains(got, "at most 255") {
		t.Fatal(got)
	}
	run(t, s, "create view v as select "+list(255)+" from t")
	run(t, s, "delete from t where id = 1")
	if got := run(t, s, "select a0, a254 from v"); got != "20 274" {
		t.Fatal(got)
	}
}

func TestIngestRefusesViews(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key)")
	run(t, s, "create view v as select id from t")
	err := s.e.Ingest("src", []SourceTx{{Position: 1, Ops: []SourceOp{{Table: "v", New: value.Row{value.OfInt(1)}}}}})
	if pos, _ := s.e.Position("src"); err == nil || pos != 0 {
		t.Fatal(err, pos)
	}
}

func TestNoEmptyUpdates(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key)")
	run(t, s, "create view v as select id from t")
	sub, err := s.e.Subscribe("v")
	if err != nil {
		t.Fatal(err)
	}
	<-sub.Updates
	var fns []func(*Writer) error
	for _, q := range []string{"insert into t values (1)", "create view w as select count(*) from t", "delete from t where id = 1"} {
		stmts, err := sql.Parse(q)
		if err != nil {
			t.Fatal(err)
		}
		fns = append(fns, func(w *Writer) error { _, err := w.Exec(stmts[0]); return err })
	}
	for _, err := range s.e.WriteBatch(fns) {
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(sub.Updates) != 0 {
		t.Fatalf("got %v", <-sub.Updates)
	}
}
