package pgdiff

import (
	"errors"
	"strings"
	"testing"
)

// Queries worth asking by name. Each is run as a one-off query and as a view
// that was there before the data, and must give what Postgres gives.
var cases = strings.Split(strings.TrimSpace(`
select 100::numeric(3,1)
select '99.96'::numeric(3,1)
select 99.94::numeric(3,1)
select s.n::numeric(3,2) from s
select -(-2147483648), -2147483648, -(-9223372036854775808)
select timestamptz '2026-01-02 03:04:05 UTC', timestamptz '2026-01-02 03:04Z', timestamptz '2026-01-02T03:04:05.5+05:30'
select E'a\tb\'c\x41\u00e9\101'
select 1 union select 1 union all select 1
select 1 union all select 1 union select 1
select a, b from r union select a, a from s order by 1 nulls first, 2 limit 5
select null union select 1
select id from r join s using (id)
select * from r join s using (id)
select * from r left join s using (id, a)
select r.*, id from r left join s using (id)
select id, count(*) from r join s using (id) group by id
select * from r left join s using (id) left join k using (a)
select id from r join s on r.id = s.id
select r.id, s.id from r left join s on s.a <> 0 and 10 / s.a = r.id
select r.id, r.t, count(s.id) from r left join s on r.a = s.a group by r.id
select r.id, s.t, count(*) from r left join s on r.a = s.a group by r.id
select id, t, sum(a) from r group by id having t is not null order by t, id limit 3
select sum(distinct a), avg(distinct a)::numeric(20,6), count(distinct a), sum(distinct n) from r
select t, sum(distinct a) from r group by t
select a, count(*) from k group by a
select * from k
select * from k where a = 1
select distinct a from k
select k.a, x.a from k, k x where k.a = x.a
select id from r where a in (select a from s)
select id from r where a not in (select a from s)
select id from r where a not in (select a from s where a is not null)
select id, a in (select a from s), a in (select a from s where id > 100), a not in (select a from s where a > 0) from r
select id from r where exists (select 1 from s where s.a = r.a)
select id from r where not exists (select 1 from s where s.a = r.a)
select id from r where not exists (select 1 from s) or a = 1
select id, exists (select 1 from s where s.a > r.a and s.t = r.t) from r
select id, exists (select 1 from s where s.a is null and r.a is null) from r
select id, (select count(*) from s where s.a = r.a) from r
select id, (select count(*) + 1 from s where s.a = r.a) from r
select id, (select coalesce(sum(a), -1) from s where s.a = r.a) from r
select id, (select max(n) from s where s.a < r.a) from r
select id, (select count(*) from s where s.a = r.a having count(*) = 0) from r
select id, (select r.a + count(*) from s where s.t = r.t) from r
select id, (select t from s where s.id = r.id) from r
select id, (select id from s where s.a = r.a) from r
select id, (select id from s) from r
select id, (select id from s where s.a = r.a order by id desc limit 1) from r
select id, (select id from s where s.a = r.a order by id limit 1 offset 1) from r
select id, (select r.a) from r
select id, (select r.a + s.a from s where s.id = 1) from r
select id, (select max(a) from s) - a from r
select id from r where n > (select avg(n) from r)
select t, count(*) from r group by t having count(*) >= (select count(*) from s) - 5
select t, (select count(*) from s where s.t = r.t) from r group by t
select t, sum((select count(*) from s where s.a = r.a)) from r group by t
select (select a from s where s.id = r.id) as x, count(*) from r group by 1
select (select a from s where s.id = r.id) as x, count(*) from r group by x
select id from r where a = (select min(a) from s where exists (select 1 from k where k.a = s.a and k.b <= r.b))
select id from r where exists (select 1 from s where s.id = r.id and exists (select 1 from k where k.a = r.a))
select id, case when a in (select a from s) then 'in' else 'out' end from r
select id from r where a in (select r.b from s)
select id from r where a in (select a, b from s)
select id from r where 'x' in (select t from s where s.a = r.a)
select x.id from (select id, a from r where a in (select a from s)) x where x.a > 0
with w as (select a from s) select id from r where a in (select a from w)
select id from r join s using (id) where r.a in (select a from k) and s.b > 0
select r.id, s.id from r join s on r.id = s.id and r.a in (select a from k)
select id from r where a in (select a from s union all select b from s)
select id from r where a in (select a from s where s.id = r.id union all select 1)
select id, row_number() over (order by id) from r
select id, row_number() over (partition by t order by a, id) as n from r
select id, rank() over (order by a), dense_rank() over (order by a) from r
select id, rank() over (partition by t order by a desc nulls last) from r
select id, lag(a) over (order by id), lead(a, 2) over (order by id), lag(a, 1, 0) over (order by id desc) from r
select id, first_value(n) over (partition by a order by id), last_value(n) over (partition by a order by id) from r
select id, sum(a) over (order by id), count(*) over (), avg(a) over (partition by t)::numeric(20,6) from r
select id, sum(a) over (order by a) from r
select id, sum(n) over (order by id rows between 1 preceding and 1 following) from r
select id, max(a) over (order by id rows 2 preceding), min(a) over (order by id rows between current row and unbounded following) from r
select id, count(a) over (order by id rows between 3 preceding and 2 preceding) from r
select id, last_value(a) over (order by id rows between 5 following and 6 following) from r
select t, sum(count(*)) over (order by t) from r group by t
select t, rank() over (order by count(*) desc) from r group by t
select a, count(*) over (partition by a), row_number() over (partition by a order by b) from k
select * from (select id, t, row_number() over (partition by t order by n desc, id) as pos from r) x where pos <= 2
select distinct count(*) over (partition by t) from r
select id, row_number() over (order by a, id) as p from r order by p limit 3
select id, sum(a) over (partition by t order by id) - a from r order by sum(a) over (partition by t order by id), id limit 4
select id from r where row_number() over () = 1
select id, (select sum(s.a) over (order by s.id desc) from s where s.t = r.t order by s.id limit 1) from r
select id, count(*) filter (where a > 1) over (order by id) from r
select id, a in (select a from s) and row_number() over (order by id) > 2 from r
select extract(second from at), extract(epoch from at), extract(milliseconds from at), extract(microseconds from at), extract(week from at), extract(isoyear from at), extract(decade from at), extract(century from at) from r
select trim('  a '), ltrim('xxa', 'x'), rtrim('abab', 'b'), btrim('xyaxy', 'xy'), replace('aXbX', 'X', '--'), left('héllo', 2), right('héllo', -2), left('abc', -5), right('abc', 2)
select substring('héllo', 2), substring('héllo', 2, 3), substr('hello', -1, 4), substring('hello' from 2 for 2), substr('hello', 9)
select strpos('hello', 'l'), strpos('hello', ''), strpos('é1', '1'), starts_with('hello', 'he'), split_part('a,b,c', ',', 2), split_part('a,b,c', ',', -1), split_part('a,b', ',', 5)
select concat('a', null, 1, true, 2.50), concat(null), sign(-3), sign(2.5), sign(-0.0), mod(7, -3), mod(7.5, 2), trunc(-2.7), trunc(2.789, 2)
select substring('a', 1, -1)
select id, concat(t, '-', id, '-', n) from r
select r.id, s.id from r right join s on r.a = s.a
select r.id, s.id from r full join s on r.a = s.a
select r.id, s.id from r right join s on r.a = s.a and r.b > 1
select r.id, s.id from r right join s on r.a = s.a where r.id is null
select r.id, s.id from r right join s on r.a = s.a where s.b > 1 and r.b is null
select r.id, s.id, k.b from r join k on r.a = k.a full join s on s.id = k.b
select r.id, s.id, k.b from r right join s on r.id = s.id left join k on k.a = r.a
select r.id, s.id, k.b from r left join s on r.id = s.id right join k on k.a = s.a
select r.id, s.id, k.b from r right join s on r.id = s.id join k on k.a = r.a
select id from r right join s using (id)
select * from r right join s using (id, a)
select * from r full join s using (id)
select * from r full join s using (a, id)
select id, r.id, s.id from r full join s using (id) where id > 1
select id, count(*) from r full join s using (id) group by id
select id, a, b from r full join s using (id, a, b) full join k using (a, b)
select * from r natural join s
select * from r natural left join s
select * from r natural right join k
select * from r natural full join k
select * from (select id as x from r) x natural join s
select r.t, count(s.id), count(*) from r full join s on r.t = s.t group by r.t
select id from r where exists (select 1 from s full join k on s.a = k.a where s.id = 1)
select a from r except select a from s
select a from r except all select a from s
select a from r intersect select a from s
select a from k intersect all select a from r
select a from r union select a from s except select a from k
select a from r union all select a from s intersect select a from k
select a from r except (select a from s union select a from k)
(select a from r order by id limit 2) union all (select a from s order by id limit 1)
select a, t from r except select a, null from s order by 1 nulls first, 2
select id from r where a in (select a from s intersect select a from k)
select distinct on (t) t, id from r order by t, id
select distinct on (t) id, a from r order by t, a desc nulls last, id
select distinct on (t, a) id from r order by a, t, id desc
select distinct on (1) t, id from r order by 1, id limit 2
select distinct on (x) a + 1 as x, id from r order by x desc, id
select distinct on (t) t, count(*) from r group by t, a order by t, count(*), a
select distinct on (t) id from r order by id
select id, sum(a) over w, rank() over (w order by a) from r window w as (partition by t)
select id, sum(a) over w from r window v as (partition by t), w as (v order by id)
select id, row_number() over w from r window w as (order by id) order by sum(a) over w, id
select id, sum(a) over nope from r
select id, sum(a) over (order by a range between unbounded preceding and current row) from r
select id, sum(a) over (order by a range between current row and unbounded following) from r
select id, sum(b) over (order by a range between 1 preceding and 1 following) from r
select id, sum(b) over (order by a desc range between 1 preceding and 1 following) from r
select id, count(*) over (order by a nulls first range between 1 preceding and unbounded following) from r
select id, count(*) over (order by a range between unbounded preceding and 1 preceding) from r
select id, count(*) over (order by n range between 2 following and 8 following) from r
select id, first_value(a) over (order by a groups between 1 preceding and 1 following) from r
select id, count(*) over (order by a groups 1 preceding), sum(b) over (partition by t order by a groups between 1 following and unbounded following) from r
select id, at + interval '1 day', at - interval '1 month', at + interval '1 year 2 hours 30 minutes' from r
select timestamptz '2026-01-31 10:00:00+00' + interval '1 month', timestamptz '2024-02-29 00:00:00+00' - interval '1 year', timestamptz '2026-03-31 00:00:00+00' - interval '1 mon 12:30:00'
select now() > timestamptz '2026-01-01 00:00:00+00', now() - interval '1 day' < now()
select id from r where at < now() - interval '1 day'
`), "\n")

func TestCases(t *testing.T) {
	srv, err := start()
	if err != nil {
		t.Skip(err)
	}
	defer srv.stop()
	pg, err := srv.connect("cases")
	if err != nil {
		t.Fatal(err)
	}
	defer pg.close()
	p, err := newPair(pg, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	run := func(stmts string) {
		t.Helper()
		for _, stmt := range strings.Split(strings.TrimSpace(stmts), "\n") {
			if err := p.both(stmt); err != nil {
				t.Fatal(stmt, err)
			}
		}
	}
	run(`
create table r (id int primary key, a int, b bigint, t text, n numeric(10,2), at timestamptz)
create table s (id int primary key, a int, b bigint, t text, n numeric(10,2))
create table k (a int, b bigint)`)
	views := map[string]string{}
	for i, q := range cases {
		name := "c" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		if _, err := p.s.Run("create materialized view " + name + " as " + q); err == nil {
			views[q] = "select * from " + name
		}
	}
	compare := func(step string) {
		t.Helper()
		for _, q := range cases {
			mine, theirs := p.ask(q)
			// A UNION in a correlated subquery is refused with a clear message.
			if code(mine.err) == "0A000" {
				if !strings.Contains(q, "union all select 1)") && !strings.Contains(q, "exists (select 1 from s full join") {
					t.Errorf("%s: %s\n  refused: %v", step, q, mine)
				}
				continue
			}
			if v := judge(mine, theirs); v != same && v != bothError && v != bothRejected {
				t.Errorf("%s: %s\n  minusone: %v\n  postgres: %v", step, q, mine, theirs)
				continue
			}
			view, ok := views[q]
			if !ok {
				continue
			}
			kept, _ := p.ask(view)
			theirs.err = errors.Join(theirs.err)
			if (kept.err == nil) != (theirs.err == nil) || kept.err == nil && judge(kept, theirs) != same {
				t.Errorf("%s: view of %s\n  minusone: %v\n  postgres: %v", step, q, kept, theirs)
			}
		}
	}
	compare("empty")
	run(`
insert into r values (1, 1, 1, 'x', 1.50, '2026-01-02 03:04:05.678901'), (2, 2, 5, 'x', 2.50, '2024-12-30 00:00:00'), (3, 0, 0, 'y', null, null), (4, null, 2, null, -3.25, '1999-12-31 23:59:59.5'), (5, 2, 2, 'y', 9.99, '2000-01-01 00:00:00'), (6, 10, 1, 'z', 0, '2026-06-30 12:00:00')
insert into s values (1, 1, 1, 'x', 1), (2, 2, 2, 'x', 2.25), (3, 2, 0, 'z', 3), (5, 0, 4, null, null), (7, null, 1, 'y', 7)
insert into k values (1, 1), (1, 1), (2, 5), (null, 3), (1, 2)`)
	compare("filled")
	run(`
update s set a = 1 where id = 7
update r set a = 1, t = 'x' where id in (3, 4)
delete from k where b = 1
insert into k values (0, 0), (0, 0), (10, 1)
delete from s where id = 3
update r set n = n + 1 where a = 2`)
	compare("changed")
	run(`
delete from s
update r set a = null where id = 1
update k set b = b + 1`)
	compare("emptied")
	run(`
insert into s values (9, 1, 1, 'x', 5), (10, 1, 1, 'x', 5), (11, null, 1, 'x', 5)
delete from r where id > 4`)
	compare("refilled")
}
