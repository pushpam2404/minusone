# minusone

A database where the views are never stale. You write a SQL view once, and from then on every insert, update and delete adjusts its result instead of running the query again.

The name is the idea. Inside the engine a change is a row with a weight: an insert is `+1`, a delete is the same row with `-1`, an update is one of each. Joins, groups and top-k lists take weighted rows in and pass weighted rows on, so the work depends on the size of the change and not on the size of the table.

It is about 6,000 lines of Go with no dependencies: the SQL parser, the planner, the storage engine and the crash simulator are all in this repo.

```sql
create table city   (id int primary key, name text not null);
create table orders (id int primary key, city int, amount numeric(10,2), status text);

create materialized view sales as
  select c.name, count(o.id) as orders, sum(o.amount) as total, max(o.amount) as largest
  from city c left join orders o on o.city = c.id and o.status = 'paid'
  group by c.name;

update orders set status = 'paid' where id = 3;   -- sales is already right when this returns
```

## Does it survive a crash?

That is the part I spent the most effort on. `minusone sim` runs the whole database on a simulated disk that behaves as badly as a real one may: power cuts in the middle of any write, half-written sectors, renames that never happened, fsyncs that fail, flipped bits. After every restart it checks that

- everything that was acknowledged is still there,
- every table and view equals what a slow, obvious implementation computes from scratch,
- everyone subscribed to a view has seen changes that add up to the view.

One number, the seed, decides everything in a run, so a failure can be replayed exactly:

```sh
go run ./cmd/minusone sim -runs 1500       # about 30 seconds on an M4 laptop
go run ./cmd/minusone sim -seed 15         # one run, with every statement and disk operation printed
```

1,500 seeds are about 137,000 commits, 10,000 power cuts and 149,000 comparisons.

To check that the simulator would notice a broken database, I broke it on purpose in nine ways, such as skipping an fsync, swapping the order inside a join, or saving the upstream position separately from the data. It caught all nine, eight of them within 10 seeds.

### What it found

- **A rename that overtook its files.** The manifest lists the files that make up the database and is replaced by a rename. After a power cut the rename could be on disk while a file it names was not, and the database would not open. The directory is now synced before the rename as well as after it. Take out that one `SyncDir` in `writeManifest` and seed 15 fails.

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

`SELECT` with inner and left joins, `WHERE`, `GROUP BY`, `HAVING`, `DISTINCT`, `UNION ALL`, `WITH`, subqueries in `FROM`, `ORDER BY ... LIMIT`, `count`, `sum`, `avg`, `min`, `max`, `count(distinct)`, `FILTER`, `CASE` and a small set of functions. Views can read other views. `INSERT`, `UPDATE`, `DELETE` and transactions work on tables.

Types: `int`, `bigint`, `numeric(p,s)`, `text`, `boolean`, `timestamptz`.

Known limits: every table needs a primary key, there are no window functions or subqueries inside expressions, text sorts by bytes, `avg` always has 16 decimals, time is always UTC, and creating a view reads its tables into memory once.

## Tests

```sh
go test ./...
```
