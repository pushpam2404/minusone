create table p (id int primary key, name text unique, n int default 7 check (n > 0));
create table c (id int primary key, p int references p on delete cascade, q int, constraint fk foreign key (q) references p (id) on delete set null);
create table g (c int references c (id), note text default 'a');
create materialized view mv as select count(*) as n from p;
\d public.p
\d c
\d+ g
\dt+
\d+ mv
\dt nope.*
begin;
create table fresh (id int primary key);
\d fresh
\dt fresh
rollback;
