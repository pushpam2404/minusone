import { createPlatter } from "./platter.js";

const $ = (id) => document.getElementById(id);
const pick = (xs) => xs[Math.floor(Math.random() * xs.length)];

const MENU = [
  ["Masala dosa", 60], ["Lime soda", 25], ["Egg roll", 45], ["Maggi", 40],
  ["Samosa", 15], ["Cold coffee", 50], ["Veg thali", 90], ["Bun omelette", 35],
];

const SETUP = `
create table items (id int primary key, name text not null, price numeric(8,2) not null);
create table orders (id int primary key, item int not null, qty int not null, table_no int, paid boolean not null, at timestamptz);
insert into items values ${MENU.map(([name, price], i) => `(${i + 1}, '${name}', ${price})`).join(", ")};
create materialized view board as
  select i.name as item, sum(o.qty) as sold, sum(o.qty * i.price) as revenue
  from orders o join items i on i.id = o.item
  where o.paid group by i.name;`;

const platter = createPlatter($("platter"));
const still = matchMedia("(prefers-reduced-motion: reduce)");

let db;
let nextOrder = 1;
let open = []; // orders that can still change: [id, paid]
let cuts = 0;
let paused = false;
let on = false;
let cutting = false;
let given = new Map(); // file name -> pieces the disk held when the power went

function newOrder() {
  const id = nextOrder++;
  const paid = Math.random() < 0.6;
  open.push([id, paid]);
  const at = new Date().toISOString();
  return `insert into orders values (${id}, ${pick(MENU.keys().toArray()) + 1}, ${1 + Math.floor(Math.random() * 3)}, ${1 + Math.floor(Math.random() * 12)}, ${paid}, '${at}')`;
}

function randomStatement() {
  const roll = Math.random();
  if (roll < 0.55 || open.length < 12) return newOrder();
  const i = Math.floor(Math.random() * open.length);
  const [id, paid] = open[i];
  if (!paid) {
    open[i][1] = true;
    return `update orders set paid = true where id = ${id}`;
  }
  if (roll < 0.8 && open.length < 60) return `update orders set qty = qty + 1 where id = ${id}`;
  open.splice(i, 1);
  return `delete from orders where id = ${id}`;
}

function cell(text, numeric) {
  const td = document.createElement("td");
  td.textContent = text ?? "null";
  if (numeric) td.className = "num";
  return td;
}

const isNumber = (v) => v !== undefined && v !== null && v !== "" && !Number.isNaN(Number(v));

function fill(table, columns, rows, touched = new Set()) {
  const numeric = columns.map((_, c) => rows.length > 0 && rows.every((r) => r[c] == null || isNumber(r[c])));
  const head = document.createElement("tr");
  columns.forEach((name, c) => {
    const th = document.createElement("th");
    th.textContent = name;
    if (numeric[c]) th.className = "num";
    head.append(th);
  });
  table.tHead.replaceChildren(head);
  table.tBodies[0].replaceChildren(...rows.map((r) => {
    const tr = document.createElement("tr");
    if (touched.has(r[0])) tr.className = "touched";
    tr.append(...r.map((v, c) => cell(v, numeric[c])));
    return tr;
  }));
}

function drawTables(changes = {}) {
  const touched = (name) => new Set((changes[name] ?? []).filter((c) => c.n > 0).map((c) => c.row[0]));
  const orders = db.exec("select o.id, i.name as item, o.qty, o.paid from orders o join items i on i.id = o.item order by o.id desc limit 12");
  fill($("orders"), ["id", "item", "qty", "paid"], orders.rows.map((r) => [r[0], r[1], r[2], r[3] === "t" ? "yes" : "no"]), touched("orders"));
  drawBoard(db.exec("select item, sold, revenue from board order by revenue desc, item").rows, touched("board"));
  const { rows: [[count]] } = db.exec("select count(*) from orders");
  $("orders-foot").textContent = `The latest of ${count}`;
}

// Rows are kept by item, so a dish that overtakes another one moves there.
function drawBoard(rows, touched) {
  const body = $("board").tBodies[0];
  const known = new Map([...body.rows].map((tr) => [tr.dataset.item, tr]));
  const from = new Map([...body.rows].map((tr) => [tr.dataset.item, tr.offsetTop]));
  const top = Number(rows[0]?.[2] ?? 1);
  body.replaceChildren(...rows.map(([item, sold, revenue]) => {
    const tr = known.get(item) ?? boardRow(item);
    tr.cells[1].textContent = sold;
    tr.cells[2].textContent = revenue;
    tr.style.setProperty("--share", Number(revenue) / top);
    return tr;
  }));
  if (still.matches) return;
  for (const tr of body.rows) {
    const moved = (from.get(tr.dataset.item) ?? tr.offsetTop) - tr.offsetTop;
    if (moved) tr.animate([{ transform: `translateY(${moved}px)` }, { transform: "none" }], { duration: 420, easing: "cubic-bezier(.2,.7,.2,1)" });
    if (touched.has(tr.dataset.item)) {
      const { color } = getComputedStyle(tr);
      tr.animate([{ color: "var(--plus)" }, { color }], { duration: 1100, easing: "ease-out" });
    }
  }
}

function boardRow(item) {
  const tr = document.createElement("tr");
  tr.dataset.item = item;
  tr.append(cell(item), cell("", true), cell("", true));
  return tr;
}

function drawChanges(changes) {
  const feed = $("changes");
  const lines = [
    ...(changes.orders ?? []).map((c) => ["orders", c, `#${c.row[0]}  ${MENU[c.row[1] - 1]?.[0] ?? "?"} × ${c.row[2]}${c.row[4] === "t" ? "" : ", unpaid"}`]),
    ...(changes.board ?? []).map((c) => ["board", c, `${c.row[0]}  ${c.row[1]} sold, ₹${c.row[2]}`]),
  ];
  for (const [relation, change, text] of lines) {
    const li = document.createElement("li");
    li.className = change.n > 0 ? "p" : "m";
    const weight = document.createElement("b");
    weight.textContent = change.n > 0 ? `+${change.n}` : `−${-change.n}`;
    const where = document.createElement("span");
    where.className = "in";
    where.textContent = relation;
    const row = document.createElement("span");
    row.textContent = text;
    li.append(weight, where, row);
    feed.prepend(li);
  }
  while (feed.children.length > 12) feed.lastChild.remove();
}

const LABELS = { log: "log", run: "run file" };

function label(name) {
  const [stem, kind] = name.split(".");
  return LABELS[kind] ? `${LABELS[kind]} ${Number(stem)}` : name.toLowerCase();
}

function drawDisk(files) {
  // While the power is off, what the disk was given but did not keep stays visible as lost.
  const seen = files.map((f) => ({ ...f, pieces: on ? f.pieces : f.pieces + "z".repeat(Math.max(0, (given.get(f.name)?.length ?? 0) - f.pieces.length)) }));
  platter.show(seen);
  $("files").replaceChildren(...seen.map((f) => {
    const li = document.createElement("li");
    const name = document.createElement("span");
    name.textContent = label(f.name);
    const size = document.createElement("span");
    size.textContent = f.size < 1024 ? `${f.size} B` : `${(f.size / 1024).toFixed(1)} KB`;
    li.append(name, size);
    li.addEventListener("pointerenter", () => platter.pick(f.name));
    return li;
  }));
}

function step(statement) {
  const result = db.exec(statement);
  if (result.error) return result;
  drawChanges(result.changes);
  drawTables(result.changes);
  drawDisk(db.disk());
  return result;
}

const readable = (op) => op.replace(/0+(\d+)\.log/g, "log $1").replace(/0+(\d+)\.run/g, "run file $1").toLowerCase();

// Bytes that were handed to the disk before the cut and are not there after it.
// An unsynced removal can also be undone, so files may come back too.
function forgotten(before, after) {
  const left = new Map(after.map((f) => [f.name, f.size]));
  return before.reduce((sum, f) => sum + Math.max(0, f.size - (left.get(f.name) ?? 0)), 0);
}

function cutPower() {
  if (cutting) return;
  cutting = true;
  db.arm(1 + Math.floor(Math.random() * 5));
  let result = {};
  while (!result.powerLost) result = db.exec(randomStatement());
  const during = readable(result.io.at(-1));
  on = false;
  document.body.classList.add("off");
  platter.power(false);
  const files = db.disk();
  given = new Map(files.map((f) => [f.name, f.pieces]));
  drawDisk(files);
  $("power").textContent = "Power on";
  $("dark").textContent = "Memory is gone. Only the disk is left.";
  $("status").textContent = `The power went during “${during}”. The amber marks were written but never synced, so they may not survive.`;
  cutting = false;
}

const wait = (ms) => new Promise((done) => { setTimeout(done, ms); });

async function restorePower() {
  $("power").disabled = true;
  $("power").textContent = "Checking";
  const held = db.disk();
  const kept = db.powerOn();
  const lost = forgotten(held, kept);
  drawDisk(kept);
  $("dark").textContent = "This is what the disk kept.";
  $("status").textContent = "Reading the log and checking every view";
  await wait(1400);
  const report = db.recover();
  cuts++;
  on = true;
  document.body.classList.remove("off");
  platter.power(true);
  $("power").disabled = false;
  $("power").textContent = "Cut the power";
  logCut(report, lost);
  resumeOrders();
  drawTables();
  $("changes").replaceChildren();
  drawDisk(db.disk());
  $("status").textContent = report.error ?? `All ${report.confirmed} confirmed statements are back. Try again, it lands somewhere else each time.`;
}

// After a crash the page asks the database what it still has.
function resumeOrders() {
  const { rows } = db.exec("select id, paid from orders");
  open = rows.map(([id, paid]) => [Number(id), paid === "t"]);
  nextOrder = Math.max(0, ...open.map(([id]) => id), nextOrder - 1) + 1;
}

function logCut(report, lost) {
  const li = document.createElement("li");
  const title = document.createElement("strong");
  title.textContent = `Cut ${cuts}. `;
  const gone = lost > 0 ? ` The disk forgot ${lost} bytes it had not synced.` : "";
  const fate = report.inFlightKept ? " The unfinished statement had made it to the disk, so it stays." : " The unfinished statement left no trace.";
  const views = report.views === 1 ? "The view equals" : `All ${report.views} views equal`;
  li.append(title, report.error ?? `${report.confirmed} statements confirmed, ${report.confirmed} back.${gone}${fate} ${views} a full recomputation.`);
  document.querySelector("#cuts .none")?.remove();
  $("cuts").prepend(li);
  while ($("cuts").children.length > 5) $("cuts").lastChild.remove();
}

function show(result) {
  const box = $("result");
  if (result.error || !result.columns) {
    const p = document.createElement("div");
    p.className = result.error ? "bad" : "";
    p.textContent = result.error ?? result.tag;
    box.replaceChildren(p);
    return;
  }
  const table = document.createElement("table");
  table.createTHead();
  table.createTBody();
  fill(table, result.columns, result.rows.slice(0, 200));
  if (result.tag === "EXPLAIN") {
    box.textContent = result.rows.map((r) => r[0]).join("\n");
    return;
  }
  box.replaceChildren(result.rows.length ? table : "No rows");
}

function runSql() {
  if (!on) return;
  if (/\bdrop\b.*\b(orders|items|board)\b/is.test($("sql").value)) {
    show({ error: "The page needs that one. Drop anything you made yourself." });
    return;
  }
  const result = db.exec($("sql").value);
  show(result);
  if (result.error) return;
  drawChanges(result.changes);
  resumeOrders();
  drawTables(result.changes);
  drawDisk(db.disk());
}

function wire() {
  $("power").addEventListener("click", () => (on ? cutPower() : restorePower()));
  $("form").addEventListener("submit", (e) => { e.preventDefault(); runSql(); });
  $("sql").addEventListener("keydown", (e) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) runSql();
  });
  document.querySelectorAll("[data-sql]").forEach((b) => b.addEventListener("click", () => {
    $("sql").value = b.dataset.sql;
    runSql();
  }));
  $("files").addEventListener("pointerleave", () => platter.pick(null));
  $("pause").addEventListener("click", () => {
    paused = !paused;
    $("pause").textContent = paused ? "Resume the orders" : "Pause the orders";
    $("pause").setAttribute("aria-pressed", String(paused));
  });
}

function begin() {
  db = globalThis.minusone;
  db.start(Math.floor(Math.random() * 2 ** 31));
  on = true;
  platter.power(true);
  db.exec(SETUP);
  for (let i = 0; i < 40; i++) step(newOrder());
  wire();
  document.querySelectorAll("button:disabled").forEach((b) => { b.disabled = false; });
  $("power").textContent = "Cut the power";
  $("status").textContent = "It goes out in the middle of a write, not at a polite moment";
  setInterval(() => {
    if (on && !paused && !document.hidden) step(randomStatement());
  }, 900);
}

addEventListener("minusone-ready", begin, { once: true });
const go = new globalThis.Go();
const { instance } = await WebAssembly.instantiateStreaming(fetch("minusone.wasm"), go.importObject);
go.run(instance);
