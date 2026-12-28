const assert = require("node:assert");
const { Client } = require("pg");

const connectionString = process.env.DATABASE_URL;

async function main() {
  await assert.rejects(new Client({ connectionString: connectionString.replace("secret", "wrong") }).connect(), { code: "28P01" });
  const db = new Client({ connectionString });
  await db.connect();
  await db.query("create table js (id int primary key, big bigint, n numeric(20,4), s text, b boolean, at timestamptz)");
  const insert = "insert into js values ($1, $2, $3, $4, $5, $6)";
  const at = new Date("2024-03-04T05:06:07.089Z");
  await db.query({ name: "insert", text: insert, values: [1, 2n ** 40n, "-12345.0100", "héllo", true, at] });
  await db.query({ name: "insert", text: insert, values: [2, null, null, null, null, null] });
  const rows = (await db.query("select * from js where id >= $1 order by id", [1])).rows;
  assert.deepStrictEqual(rows, [
    { id: 1, big: String(2 ** 40), n: "-12345.0100", s: "héllo", b: true, at },
    { id: 2, big: null, n: null, s: null, b: null, at: null },
  ]);

  await db.query("begin");
  await db.query("insert into js (id) values ($1)", [3]);
  await db.query("rollback");
  await assert.rejects(db.query("insert into js (id) values ($1)", [1]), { code: "23505" });
  await assert.rejects(db.query("insert into js (id) values (4); insert into js (id) values (1)"), { code: "23505" });
  const count = await db.query("select count(*) from js");
  assert.strictEqual(count.rows[0].count, "2");

  // Sent without waiting for one another.
  await Promise.all([5, 6, 7].map((id) => db.query("insert into js (id) values ($1)", [id])));
  assert.strictEqual((await db.query("select count(*) from js")).rows[0].count, "5");
  await db.end();
  console.log("ok");
}

main().catch((e) => {
  console.error(e);
  process.exit(1);
});
