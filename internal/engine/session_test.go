package engine

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

func TestSchemaChangesInTransactions(t *testing.T) {
	a := open(t)
	b := a.e.Session()
	for _, end := range []string{"rollback", "commit"} {
		run(t, a, "begin")
		run(t, a, "create table t (id int primary key)")
		run(t, a, "insert into t values (1)")
		run(t, a, "create materialized view v as select count(*) as n from t")
		run(t, a, "insert into t values (2)")
		if got := run(t, a, "select n from v"); got != "2" {
			t.Fatal("inside:", got)
		}
		if got := run(t, b, "select n from v"); !strings.Contains(got, "does not exist") {
			t.Fatal("outside:", got)
		}
		run(t, a, end)
	}
	if got := run(t, b, "select n from v"); got != "2" {
		t.Fatal("after commit:", got)
	}

	// A view made meanwhile would miss the row, so the transaction must give way.
	run(t, a, "begin")
	run(t, a, "insert into t values (3)")
	run(t, b, "create materialized view w as select count(*) as n from t")
	if got := run(t, a, "commit"); !strings.Contains(got, "could not serialize") {
		t.Fatal(got)
	}
	if got := run(t, b, "select n from w"); got != "2" {
		t.Fatal(got)
	}
}

func TestParamTypes(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key, b bigint, n numeric(10,2), at timestamptz, s text)")
	for q, want := range map[string]string{
		"insert into t (id, n) values ($1, $2)":             "integer numeric(10,2)",
		"update t set at = $1, s = $3 where b = $2":         "timestamptz bigint text",
		"delete from t where id in ($1, $2)":                "integer integer",
		"select * from t where s = $1 order by id limit $2": "text bigint",
		"select $1":           "text",
		"select $1::int + $2": "integer integer",
		"select id from t where b = (select max(b) from t where n>$1)": "numeric(38,2)",
		"select id from t where nothing = $1":                          "unknown",
	} {
		var got []string
		for _, typ := range s.ParamTypes(q, strings.Count(q, "$")) {
			got = append(got, typ.String())
		}
		if strings.Join(got, " ") != want {
			t.Errorf("%s: %v, want %s", q, got, want)
		}
	}
	if s.ParamTypes("not sql", 1)[0] != (value.Type{}) {
		t.Error("a syntax error must leave the type open")
	}
}

func TestAlterRebuildsViews(t *testing.T) {
	disk := vfs.NewFaulty(rand.New(rand.NewPCG(1, 1)))
	e, err := Open(disk, kv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	s := e.Session()
	run(t, s, "create table t (tie int, id int primary key, p int); insert into t values (2, 1, 0), (1, 2, 0)")
	run(t, s, "create materialized view v as select id, p, row_number() over (order by p) as n from t")
	run(t, s, "create materialized view first as select * from v where n = 1")
	sub, err := e.Subscribe("first")
	if err != nil {
		t.Fatal(err)
	}
	<-sub.Updates
	run(t, s, "alter table t add x int default 5, drop tie")
	run(t, s, "insert into t values (0, 0, 9)")
	for _, want := range []string{"row 2 replaced by row 1", "row 1 replaced by row 0"} {
		if u := <-sub.Updates; len(u.Rows) != 2 {
			t.Fatalf("the subscriber saw %v, want %s", u.Rows, want)
		}
	}
	if got := run(t, s, "alter table t drop p"); !strings.Contains(got, `view "v" uses it`) {
		t.Fatal(got)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if e, err = Open(disk, kv.Options{}); err != nil {
		t.Fatal(err)
	}
	s = e.Session()
	run(t, s, "insert into t values (-1, 0, 9)")
	run(t, s, "alter table t rename p to id2; alter table t rename id to p; alter table t rename to old; create table t (id int, p int)")
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if e, err = Open(disk, kv.Options{}); err != nil {
		t.Fatal(err)
	}
	s = e.Session()
	run(t, s, "alter table old add y int; delete from old where p = 0")
	if got := run(t, s, "alter table old drop id2"); !strings.Contains(got, `view "v" uses it`) {
		t.Fatal(got)
	}
	if got := run(t, s, "select id from first"); got != "-1" {
		t.Fatal(got)
	}
}

func TestAlterReleasesReaders(t *testing.T) {
	s := open(t)
	run(t, s, "create table t (id int primary key); insert into t values (1)")
	run(t, s, "create materialized view v as select * from t")
	subscribe := func(name string) *Subscription {
		sub, err := s.e.Subscribe(name)
		if err != nil {
			t.Fatal(err)
		}
		<-sub.Updates
		return sub
	}
	sub := subscribe("v")
	run(t, s, "drop materialized view v")
	if _, open := <-sub.Updates; open || sub.Err == nil {
		t.Fatal("a subscriber was left waiting for a view that is gone")
	}
	sub = subscribe("t")
	run(t, s, "begin; insert into t values (2); alter table t add column x int default 5; insert into t values (3, 6); commit")
	if _, open := <-sub.Updates; open || sub.Err == nil {
		t.Fatal("a subscriber was sent rows of another shape")
	}
	run(t, s, "create materialized view v as select * from t")
	run(t, s, "insert into t values (4)")
	if got := run(t, s, "select sum(id * x) from v"); got != "53" {
		t.Fatal(got)
	}
}
