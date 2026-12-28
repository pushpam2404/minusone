# minusone

A database where the views are never stale. You write a SQL view once, and from then on every insert, update and delete adjusts its result instead of running the query again.

![The page that runs the database, with a button to cut its power](docs/lab.png)

The name is the idea. Inside the engine a change is a row with a weight: an insert is `+1`, a delete is the same row with `-1`, an update is one of each. Joins, groups and top-k lists take weighted rows in and pass weighted rows on, so the work depends on the size of the change and not on the size of the table.

It can follow a real Postgres database and keep views over it, and you query it with `psql` or a normal Postgres driver. It is about 18,000 lines of Go, plus tests, with no dependencies: the SQL parser, the planner, the storage engine, both sides of the Postgres protocol and the crash simulator are all in this repo.

```sql
create table city   (id int primary key, name text not null);
create table orders (id int primary key, city int, amount numeric(10,2), status text);

create materialized view sales as
  select c.name, count(o.id) as orders, sum(o.amount) as total, max(o.amount) as largest
  from city c left join orders o on o.city = c.id and o.status = 'paid'
  group by c.name;

insert into city values (1, 'Pune');
insert into orders values (3, 1, 10.50, 'new');
update orders set status = 'paid' where id = 3;   -- sales is already right when this returns
```

## Try it

You need Go 1.27.

```sh
go run ./cmd/minusone serve          # in one terminal
psql -h localhost -p 5433            # in another
```

Paste the SQL above, then run `subscribe to sales;` and, from a second `psql`, `update orders set amount = 20 where id = 3;`. The change shows up as rows with `+1` and `-1`.

To follow a Postgres database, it needs `wal_level = logical` and a publication:

```sql
create publication minusone for table city, orders;
```

```sh
MINUSONE_FOLLOW=postgres://user:password@host/db go run ./cmd/minusone serve -data data/shop
```

It needs a data directory of its own, because the tables come from Postgres. The first start copies them, later ones continue where the last one stopped. Create your views in minusone as usual.

`serve` listens on your own machine only. To open it to others, set a password in `MINUSONE_PASSWORD` and pass an address with `-listen`; without the password it refuses. With `-tls-cert` and `-tls-key` clients can use TLS, but are not forced to.

There is also [a page that runs the whole engine in your browser](https://pushpam2404.github.io/minusone/), with a button that cuts the power. To run it yourself:

```sh
sh web/build.sh && python3 -m http.server -d web 8765
```

## How much does it save?

One row changes in a table of orders, and a grouped view over it has to be right again. Measured on an M4 laptop with `go run ./cmd/minusone bench`. Both sides are minusone: this compares running its own query with updating its own view, not minusone with Postgres.

| Rows in the table | Run the query again | Update the view, saved to disk | The same without waiting for the disk |
|---:|---:|---:|---:|
| 10,000 | 11.5 ms | 4.98 ms | 24 µs |
| 100,000 | 114 ms | 4.98 ms | 19 µs |
| 1,000,000 | 1,627 ms | 4.88 ms | 24 µs |

The query gets slower as the table grows and the update does not. Nearly all of the 5 ms is the disk confirming the write. Writers that arrive together share that wait: one writer gets 200 commits per second, 64 writers get 3,484.

## Does it survive a crash?

That is the part I spent the most effort on. `minusone sim` runs the whole database on a simulated disk that behaves as badly as a real one may: power cuts in the middle of any write, half-written sectors, renames that never happened, fsyncs that fail, flipped bits. After every restart it checks that

- everything that was acknowledged is still there,
- every table and view equals what a slow, obvious implementation computes from scratch,
- everyone subscribed to a view has seen changes that add up to the view.

One number, the seed, decides everything in a run, so a failure can be replayed exactly:

```sh
go run ./cmd/minusone sim -runs 1500       # 10 to 30 seconds on an M4 laptop
go run ./cmd/minusone sim -seed 22         # one run, with every statement and disk operation printed
```

1,500 seeds are about 128,000 commits, 9,700 power cuts and 192,000 comparisons. Two of the tables are full of constraints, and columns are added to them and dropped as the run goes on. A plain model of the rules predicts which statements must be refused, about 38,000 of them, and the database has to agree every time.

To check that the simulator would notice a broken database, I broke it on purpose in fifteen ways, such as skipping an fsync, swapping the order inside a join, saving the upstream position separately from the data, or leaving an old index entry behind. It caught fourteen within the first 10 seeds and the last one at seed 155.

### What it found

- **A rename that overtook its files.** The manifest lists the files that make up the database and is replaced by a rename. After a power cut the rename could be on disk while a file it names was not, and the database would not open. The directory is now synced before the rename as well as after it. Take out that one `SyncDir` in `writeManifest` and seed 22 fails.

The simulator covers power cuts. For the real program, `TestKill` covers sudden death of the process: it starts minusone against a real Postgres, kills it with `kill -9` 25 times while Postgres keeps taking writes, and checks that the view ends up equal to the same query run in Postgres.

## Are the answers right?

`minusone compare` writes random tables, queries and views, runs them here and in a throwaway Postgres 17, and compares the results:

```sh
go run ./cmd/minusone compare -seeds 2000    # about 30 seconds
```

That is 130,000 comparisons with no wrong result. Counted separately: 197 times only one side reported a division by zero (158 times minusone, 39 times Postgres). In the ones I looked at, the two had evaluated the parts of a query in a different order. The queries include every kind of join, subqueries, set operations and window functions. Separate tests run a list of hand-written queries, and a script of writes against tables full of constraints, the same way.

Building this turned up differences in how SQL is read. I fixed eight: `'a' || 1 + 2` grouped the wrong way, `a < b = c` was accepted, `LIMIT ALL` was not, and a few casts and types did not match.

### What it cannot promise

A flipped bit in the very last log record looks exactly like a write that was cut short, so that one commit is dropped. Flips anywhere else are caught by checksums and reported.

## How it works

```
SQL text ─ parser ─ planner ─ operators ─┐
                                         ├─ one transaction ─ log ─ memtable ─ run files
table changes (+1 / -1) ─────────────────┘
```

- **Everything commits together.** Tables, views, the memory of each join and group, and the position in an upstream stream live in one key-value store. A change and all its consequences are one log record, so a crash leaves either all of it or none.
- **Storage** is a log-structured merge tree. The in-memory part is a copy-on-write B-tree, which makes a snapshot a single pointer: readers never wait for the writer.
- **Values are stored so that comparing bytes compares values.** One ordered store then serves key lookups, join lookups and `MIN`: the next smallest value is simply the first key.
- **A one-off query is a view that lives for a moment.** `SELECT` runs through the same operators on a scratch copy.
- **Errors are weighted rows too.** If a view divides by a column and someone inserts a zero, reading the view reports the error. Delete the row and the view works again.
- **Writers share the disk.** Commits that arrive together go out in one log record with one fsync.

`explain` shows the operators of a query.

## What it speaks

Queries: every join including `FULL` and `NATURAL`, `GROUP BY`, `HAVING`, `DISTINCT`, `DISTINCT ON`, `UNION`, `INTERSECT`, `EXCEPT`, `WITH`, subqueries anywhere (`EXISTS`, `IN`, scalar, correlated), window functions (`row_number`, `rank`, `dense_rank`, `lag`, `lead`, `first_value`, `last_value` and the aggregates, with `ROWS`, `RANGE` and `GROUPS` frames), `ORDER BY ... LIMIT`, `FILTER`, `CASE` and the common text, number and date functions. All of it works in a view that stays current, and views can read other views. `now()` works everywhere except in a view, which could not stay right as time passes.

Writes: `INSERT` (also from a `SELECT`), `UPDATE`, `DELETE`, `RETURNING`, `ON CONFLICT` and transactions. Tables can have defaults, `CHECK`, `UNIQUE` and foreign keys with `ON DELETE CASCADE` or `SET NULL`, and do not need a primary key. `ALTER TABLE` can add a column, with its constraints, drop or rename one, change its default, and rename the table. Views that read the table stay current and keep the columns they were created with, as in Postgres.

Types: `int`, `bigint`, `numeric(p,s)`, `text`, `boolean`, `timestamptz`. Dates, UUIDs, JSON and enums from a Postgres you follow arrive as text.

Clients: `psql` with `\d`, and the drivers psycopg 3, asyncpg and node `pg`. The tests run all of them. Statements a driver sends as one batch succeed or fail together.

### What it does not do

- **SQL:** no recursive queries, `UPDATE ... FROM`, `ON UPDATE CASCADE` or deferred constraints, and no `RIGHT` or `FULL JOIN` inside a correlated subquery. These are errors, never a wrong answer.
- **Different from Postgres:** text sorts by bytes, time is always UTC, and `avg` always has 16 decimals. Constraints get generated names. A foreign key can only point to a primary key, with exactly the same types.
- **`ALTER TABLE`:** no change of a column's type or `NOT NULL`, and no constraints without their column. A column that a view uses cannot be dropped before the view is. After a rename, `\d` still shows the view's query with the old names.
- **Cost:** a change to a window function recomputes its whole partition. Creating a view needs memory for its result, and `ALTER TABLE` for the whole table and the views that read it.
- **Writers that overlap:** if someone else commits while your transaction is open, yours fails with 40001 and has to run again. That includes a driver's batch.
- **Following Postgres:** a table cannot be read until its first copy is done. It needs a primary key, and `float` columns or `numeric` without a scale have to be left out of the publication. One upstream transaction can be 512 MB at most.
- **One machine:** there is no replication and no failover.

A data directory made before windows and subqueries were added has an older layout and is refused. Delete it and start again.

## Tests

```sh
go test ./...
```

The tests that need Postgres start their own throwaway one and are skipped if Postgres 17 is not installed.
