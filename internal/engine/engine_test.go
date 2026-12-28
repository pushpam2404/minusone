package engine

import (
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/pushpam2404/minusone/internal/kv"
	"github.com/pushpam2404/minusone/internal/value"
	"github.com/pushpam2404/minusone/internal/vfs"
)

func open(t *testing.T) *Session {
	t.Helper()
	e, err := Open(vfs.NewFaulty(rand.New(rand.NewPCG(1, 1))), kv.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return e.Session()
}

func run(t *testing.T, s *Session, q string) string {
	t.Helper()
	r, err := s.Run(q)
	if err != nil {
		return "ERROR " + err.Error()
	}
	if r.Columns == nil {
		return r.Tag
	}
	var lines []string
	for _, row := range r.Rows {
		var cells []string
		for i, v := range row {
			if v.IsNull() {
				cells = append(cells, "-")
			} else {
				cells = append(cells, value.Format(v, r.Columns[i].Type))
			}
		}
		lines = append(lines, strings.Join(cells, " "))
	}
	return strings.Join(lines, "\n")
}

// Each case is a script of statement => expected output.
func TestScripts(t *testing.T) {
	for name, script := range map[string]string{
		"views follow their tables": `
create table city (id int primary key, name text not null) => CREATE TABLE
create table orders (id int primary key, city int, amount numeric(10,2), status text) => CREATE TABLE
insert into city values (1,'Pune'),(2,'Delhi'),(3,'Leh') => INSERT 0 3
insert into orders values (1,1,'10.50','paid'),(2,1,4.25,'paid'),(3,2,7,'open'),(4,9,1,'paid') => INSERT 0 4
create materialized view sales as select c.name, count(o.id) as n, sum(o.amount) as total, min(o.amount), max(o.amount) from city c left join orders o on o.city = c.id and o.status = 'paid' group by c.name => CREATE MATERIALIZED VIEW
select * from sales order by name => Delhi 0 - - -|Leh 0 - - -|Pune 2 14.75 4.25 10.50
create view big as select name from sales where total > 14 => CREATE MATERIALIZED VIEW
select * from big => Pune
update orders set status = 'paid' where id = 3 => UPDATE 1
delete from orders where id = 1 => DELETE 1
select * from sales order by 1 => Delhi 1 7.00 7.00 7.00|Leh 0 - - -|Pune 1 4.25 4.25 4.25
select * from big => 
update orders set city = 3 => UPDATE 3
select name, total from sales order by total desc nulls last, name => Leh 12.25|Delhi -|Pune -
drop table city => ERROR cannot drop "city" because view "sales" reads it
drop materialized view big => DROP MATERIALIZED VIEW
delete from city where name = 'Leh' => DELETE 1
select count(*) from sales => 2`,
		"errors heal": `
create table t (id int primary key, d int) => CREATE TABLE
create view v as select id, 100 / d as q from t => CREATE MATERIALIZED VIEW
insert into t values (1, 5), (2, 0) => INSERT 0 2
select * from v => ERROR division by zero
create view w as select count(*) from v => CREATE MATERIALIZED VIEW
select * from w => ERROR division by zero
update t set d = 10 where id = 2 => UPDATE 1
select * from v => 1 20|2 10
select * from w => 2`,
		"global aggregates, top-k, distinct, union": `
create table t (id int primary key, g text, x bigint) => CREATE TABLE
create view totals as select count(*), sum(x), avg(x), count(distinct g) as gs from t => CREATE MATERIALIZED VIEW
select * from totals => 0 - - 0
create view top as select id, x from t order by x desc limit 2 => CREATE MATERIALIZED VIEW
create view gs as select distinct g from t => CREATE MATERIALIZED VIEW
create view both as select g from t where x > 2 union all select 'z' => CREATE MATERIALIZED VIEW
insert into t values (1,'a',1),(2,'a',2),(3,'b',4) => INSERT 0 3
select * from totals => 3 7 2.3333333333333333 2
select * from top order by x => 2 2|3 4
delete from t where id = 3 => DELETE 1
select * from totals => 2 3 1.5000000000000000 1
select * from top order by x => 1 1|2 2
select * from gs => a
select * from both => z`,
		"transactions": `
create table t (id int primary key, x int) => CREATE TABLE
create view s as select sum(x) from t => CREATE MATERIALIZED VIEW
begin => BEGIN
insert into t values (1, 5) => INSERT 0 1
select * from s => 5
rollback => ROLLBACK
select * from s => -
begin => BEGIN
insert into t values (1, 5) => INSERT 0 1
insert into t values (1, 6) => ERROR duplicate key value violates the primary key of "t"
select 1 => ERROR current transaction is aborted, commands ignored until end of transaction block
commit => ROLLBACK
insert into t values (1, 5), (2, 6) => INSERT 0 2
update t set id = id + 1 => UPDATE 2
select * from t => 2 5|3 6`,
		"group by expressions": `
create table e (id int primary key, at timestamptz, kind text, n int) => CREATE TABLE
insert into e values (1,'2026-01-01 10:05:00+00','a',1),(2,'2026-01-01 10:55:00+00','A',2),(3,'2026-01-01 11:00:00+00','b',3) => INSERT 0 3
create view h as select date_trunc('hour', at) as hour, lower(kind) as kind, sum(n) filter (where n > 1) as big, count(*) * 10 as c from e group by 1, lower(kind) having count(*) > 0 => CREATE MATERIALIZED VIEW
select * from h => 2026-01-01 10:00:00+00 a 2 20|2026-01-01 11:00:00+00 b 3 10
select kind from e group by at => ERROR column "e.kind" must appear in the GROUP BY clause or be used in an aggregate function
select case when n > 2 then 'big' else 'small' end, count(*) from e group by 1 order by 2 => big 1|small 2
with x as (select * from e where n < 3) select max(n) from x => 2
select id from e where kind like 'a%' or kind ilike 'B' order by id desc => 3|1
select n from e where n in (1, 3) and n not in (3) and at between '2026-01-01' and '2026-01-02' => 1
select round(avg(n), 2), -n % 2 from e group by n order by n limit 1 offset 1 => 2.00 0`,
	} {
		t.Run(name, func(t *testing.T) {
			s := open(t)
			for _, line := range strings.Split(strings.TrimSpace(script), "\n") {
				q, want, _ := strings.Cut(line, " =>")
				want = strings.ReplaceAll(strings.TrimSpace(want), "|", "\n")
				if got := run(t, s, q); got != want {
					t.Fatalf("%s\n got: %s\nwant: %s", q, got, want)
				}
			}
		})
	}
}

func TestConflict(t *testing.T) {
	a := open(t)
	b := a.e.Session()
	run(t, a, "create table t (id int primary key)")
	run(t, a, "begin")
	run(t, a, "insert into t values (1)")
	run(t, b, "insert into t values (2)")
	if got := run(t, a, "commit"); !strings.Contains(got, "could not serialize") {
		t.Fatal(got)
	}
	if got := run(t, a, "select * from t"); got != "2" {
		t.Fatal(got)
	}
}
