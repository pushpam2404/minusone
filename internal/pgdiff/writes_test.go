package pgdiff

import (
	"strings"
	"testing"
)

// Statements run in order in both databases. Each must return the same rows or
// fail with the same code, and the tables must be equal after every one.
var writes = strings.TrimSpace(`
create table p (id int primary key, name text unique, n int default 7 check (n > 0), at timestamptz default '2026-01-01 00:00:00+00')
create table c (id int primary key, p int references p on delete cascade, q int, constraint fk foreign key (q) references p (id) on delete set null)
create table g (c int references c (id), note text)
create table two (a int, b int, v numeric(6,2) default 1.5, primary key (b, a), unique (v, a), check (a <> b))
create table kid (x int, y int, foreign key (x, y) references two (a, b))
create table d (id int primary key, a int references p on delete set null, b int references p on delete set null)
create table e (id int primary key, a int references p, b int references p on delete cascade)
create table tree (id int primary key, up int references tree)
create table bad (id int primary key, x int default 'abc')
create table bad (id int primary key, x int check (y > 0))
create table bad (id int primary key, x int references p (n))
create table bad (id int primary key, x text references p)
create table bad (id int primary key, x int references nothing)
create table bad (id int primary key, x int, unique (z))
insert into p values (1, 'one', 1) returning *
insert into p (id, name) values (2, 'two'), (3, null), (4, null) returning id, n + 1 as more, name
insert into p values (5, 'one')
insert into p values (5, 'five', 0)
insert into p values (5, 'five', null)
insert into p values (6, 'six', default, default)
insert into p default values
insert into p values (7), (8, 'x')
insert into p select id + 10, name || '!', n from p where id < 3 returning id, name
insert into p (id, n) select 1, 1
insert into p (id, n) select 1
insert into c values (1, 1, 2), (2, 1, null), (3, null, 1), (4, 2, 2)
insert into c values (5, 99, null)
insert into g values (1, 'a'), (1, 'a'), (2, 'b'), (null, 'c')
insert into p values (30, 'thirty')
insert into d values (1, 30, 30), (2, 30, 3)
insert into e values (1, 30, 30), (2, null, 30)
delete from p where id = 30
alter table e drop column a
alter table e add column a int references p default 30
delete from p where id = 30
delete from p where id = 1
update p set id = 50 where id = 1
update p set id = 100 where id = 2
update p set id = 101 where id = 11 returning id, name
update c set p = 55 where id = 4
delete from g where c = 1 returning note, c
delete from g where c = 2
delete from p where id = 1 returning id
delete from p where id = 2
delete from c where id = 4
insert into two values (1, 2), (2, 1, 3)
insert into two values (1, 3)
insert into two values (3, 3, 9)
insert into kid values (1, 2), (1, null)
insert into kid values (2, 2)
update two set a = 5 where a = 1
delete from two
insert into tree values (3, 2), (2, 1), (1, null)
insert into tree values (4, 5)
delete from tree where id = 1
delete from tree
insert into p values (3, 'again') on conflict do nothing
insert into p values (3, 'again') on conflict (id) do nothing returning id
insert into p values (20, 'six') on conflict (id) do nothing
insert into p values (20, 'six') on conflict (name) do update set n = excluded.n + p.n, name = 'six again' returning *
insert into p values (21, 'new', 3) on conflict (id) do update set n = 100 returning id, n
insert into p values (21, 'new', 3), (21, 'newer', 4) on conflict (id) do update set n = excluded.n
insert into p values (21, 'new', 3) on conflict (id) do update set n = 1 where p.n > 50 returning id
insert into p values (21, 'new', 3) on conflict (id) do update set n = -1
insert into p values (21, 'new', 3) on conflict (n) do nothing
insert into p values (21, 'new', 3) on conflict do update set n = 1
update p set n = default, at = default where id = 21 returning n, at
update p set name = 'same'
update p set nothing = 1
delete from p returning nothing
drop table p
drop table g
`)

var alters = strings.TrimSpace(`
create table p (id int primary key, a int unique, b int, c text default 'c', unique (a, b), check (b > 0), check (a < b))
create table q (id int primary key, p int references p on delete cascade, r int references p, x int)
create table g (a int, b text)
create table self (id int primary key, up int references self on delete cascade)
insert into p values (1, 1, 2), (2, 2, 3), (3, null, null)
insert into q values (1, 1, null, 5), (2, 2, 2, 6)
insert into g values (1, 'x'), (1, 'x'), (1, 'y'), (null, null)
insert into self values (1, null), (2, 1)
alter table p add column d int
alter table p add d int
alter table p add column if not exists d int
alter table p add e int default 5 not null, add f numeric(5,2) default 1.5, add column g timestamptz default '2026-01-01 00:00:00+00'
alter table p add h int not null
alter table p add h int unique default 1
alter table p add h int check (h > 5) default 1
alter table p add h int check (h > nope)
alter table p add h int references p default 9
alter table p add h int references p default 3
alter table p add h2 int primary key
delete from p where id = 3
update p set h = null
delete from p where id = 3
insert into p (id) values (4) returning *
alter table p drop column b
insert into p (id, a, c) values (5, 100, 'z')
insert into p (id, a) values (6, 1)
alter table p drop column a, drop nope
alter table p drop column a, drop column if exists nope, drop d restrict
insert into p values (6, 'x', 1, 2.5) returning *
insert into p values (1, 'x', 1, 2.5)
alter table p drop column id
alter table self drop column id
alter table self drop column up
insert into self values (7)
alter table nothing add column x int
alter table if exists nothing add column x int
insert into q values (3, 99, null, 1)
alter table q drop column p
insert into q values (3, null, 1), (4, 99, 1)
delete from p where id = 2
alter table q drop column r
delete from p where id = 2
insert into q values (3, 1), (5, 1)
alter table q drop column id
insert into q values (5), (5)
alter table q add id int primary key
alter table q add y int references p default 4
delete from p where id = 4
alter table g drop column b
alter table g add z int default 3, add unique_to_all int unique
insert into g values (1, 3, 1), (1, 3, 1)
alter table g drop z
update g set a = 2 where a = 1
drop table q
alter table p drop id
insert into p (c) values ('last'), ('last')
alter table p add again int default 1, drop c
`)

var viewedAlters = strings.TrimSpace(`
create table t (id int primary key, a int, b text, spare int)
create table u (id int primary key, a int, c int)
create table bare (x int, y int)
insert into t values (1, 10, 'x', 7), (2, 20, 'y', 8), (3, 20, 'y', 9)
insert into u values (1, 10, 5), (2, 30, 6)
insert into bare values (1, 1), (1, 2)
create materialized view star as select * from u
create materialized view stars as select t.a, u.* from t join u on t.id = u.id
create materialized view top as select a, count(*) as n from star group by a
create materialized view nat as select a, b, c from t natural join (select a, c from u) s
create materialized view natural_all as select count(*) as n from bare natural join u
create materialized view inside as select id from t where exists (select 1 from u where u.id = t.id and b = 'x')
create materialized view plain as select b, c from t join u on t.id = u.id
create materialized view uniq as select count(*) as n from (select distinct * from bare) s
create materialized view keyless as select x, count(*) as n from bare group by x
alter table u add b text default 'zzz'
alter table u add x int default 1
insert into u values (3, 20, 7, 'y', 2)
alter table u add spare int default 4, drop x
update u set c = c + 1
alter table t drop spare
alter table t add spare int default 0
insert into t values (4, 30, 'x', 1)
alter table t drop b
alter table t drop a
alter table t drop id
alter table u drop c
alter table u drop a
alter table u drop b, add b int default 3
insert into u values (4, 40, 1, 2, 3)
alter table bare add id int
alter table bare add k int default 1 not null
alter table bare drop k
alter table bare drop y
insert into bare values (2, 2, 2)
drop materialized view uniq
alter table bare drop y
insert into bare values (1, 9)
delete from u where id = 1
drop materialized view natural_all
alter table bare drop x
drop materialized view keyless
alter table bare drop x
alter table u drop a, drop b
drop materialized view top
drop materialized view star
drop materialized view stars
drop materialized view nat
alter table u drop a
delete from t where id = 2
create table keyed (id int primary key, a int)
insert into keyed values (1, 5), (2, 5), (3, 0)
create materialized view per as select a, count(*) as n from keyed group by a
create materialized view ratio as select 10 / a as q from keyed
create materialized view ratios as select count(*) as n from ratio
alter table keyed drop id
select * from ratio
insert into keyed values (5), (2)
delete from keyed where a = 0
select * from ratio
select * from ratios
select * from per
delete from keyed
alter table keyed add id int primary key
insert into keyed values (5, 1), (6, 2)
select * from ratio
select * from per
`)

var renames = strings.TrimSpace(`
create table t (id int primary key, a int default 1, b text, "Odd one" int, check (a > 0), check (t.a < 100 and T.A <> 50 or b = 'a'), check (a between 1 and 90))
create table kid (id int primary key, t int references t on delete cascade)
insert into t values (1, 10, 'x', 0), (2, 20, 'y', 0)
insert into kid values (1, 1), (2, 2)
create materialized view named as select a, b from t where t.a > 5
create materialized view star as select * from t
create materialized view self as select x.a, y.b from t x join t y using (id)
create materialized view over_view as select sum(a) as a from star
alter table t rename b to ""
alter table t rename "" to x
alter table t rename a to n
alter table t rename column n to "order"
alter table t rename "Odd one" to a
insert into t values (3, 30, 'z', 7)
insert into t values (4, 0, 'z', 7)
insert into t values (4, 50, 'z', 7)
insert into t values (4, 95, 'z', 7)
insert into t values (4, 50, 'a', 7)
alter table t rename nope to x
alter table t rename a to b
alter table t rename a to a
alter table t rename to kid
alter table t rename to t
alter table nope rename to x
alter table if exists nope rename a to b
alter table t rename to moved
select * from t
create table t (id int primary key, a int)
insert into t values (100, 100)
insert into moved values (5, 500, 'z', 7)
insert into moved values (5, 60, 'z', 7)
insert into kid values (5, 5), (6, 100)
insert into kid values (5, 5)
create materialized view late as select t.a, moved.a as odd, "order" from t, moved
alter table moved rename "order" to a2
alter table moved drop a2
alter table moved drop b
alter table moved add extra int default 3
alter table moved drop extra
alter table moved alter a2 set default 42
alter table moved alter column a drop default, alter b set default 'dd'
insert into moved (id) values (6)
insert into moved values (7, default, default)
alter table moved alter a2 set default 'word'
alter table moved alter nope set default 1
alter table moved alter a2 drop default, add more int default 5, alter b set default null
insert into moved (id) values (8) returning *
update moved set b = default, a2 = 11 where id = 6
delete from moved where id = 1
drop table t
drop materialized view late
drop table t
alter table moved rename to t
insert into t values (9, 1, 'b', 2, 3)
drop materialized view over_view
drop materialized view star
drop materialized view self
alter table t drop a2
drop materialized view named
alter table t drop a2
insert into t values (10, 'c')
`)

func TestRenames(t *testing.T) {
	compareScript(t, renames, "t", "moved", "kid", "named", "star", "self", "over_view", "late")
}

func TestAltersUnderViews(t *testing.T) {
	compareScript(t, viewedAlters, "t", "u", "bare", "star", "stars", "top", "nat", "natural_all", "inside", "plain", "uniq", "keyless")
}

func TestWrites(t *testing.T) {
	compareScript(t, writes, "p", "c", "g", "two", "kid", "tree", "d", "e")
}

func TestAlters(t *testing.T) { compareScript(t, alters, "p", "q", "g", "self") }

func compareScript(t *testing.T, script string, tables ...string) {
	t.Helper()
	srv, err := start()
	if err != nil {
		t.Skip(err)
	}
	defer srv.stop()
	pg, err := srv.connect("writes")
	if err != nil {
		t.Fatal(err)
	}
	defer pg.close()
	p, err := newPair(pg, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	for _, stmt := range strings.Split(script, "\n") {
		mine, theirs := p.ask(stmt)
		if v := judge(mine, theirs); v != same && (v != bothError && v != bothRejected || code(mine.err) != code(theirs.err)) {
			t.Errorf("%s\n  minusone: %v\n  postgres: %v", stmt, mine, theirs)
		}
		for _, table := range tables {
			if mine, theirs := p.ask("select * from " + table); judge(mine, theirs) != same && mine.err == nil {
				t.Fatalf("table %s after %s\n  minusone: %v\n  postgres: %v", table, stmt, mine, theirs)
			}
		}
	}
}
