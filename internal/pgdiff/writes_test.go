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
