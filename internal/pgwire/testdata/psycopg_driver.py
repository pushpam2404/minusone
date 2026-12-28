import os
from datetime import datetime, timezone
from decimal import Decimal

import psycopg

url = os.environ["DATABASE_URL"]
try:
    psycopg.connect(url.replace("secret", "wrong"))
    raise SystemExit("a wrong password was accepted")
except psycopg.OperationalError as e:
    assert "password authentication failed" in str(e), e

db = psycopg.connect(url, autocommit=True)
db.execute("create table py (id int primary key, big bigint, n numeric(20,4), s text, b boolean, at timestamptz)")
row = (1, 2**40, Decimal("-12345.0100"), "héllo", True, datetime(2024, 3, 4, 5, 6, 7, 89000, timezone.utc))
none = (2, None, None, None, None, None)
# %s lets psycopg choose a format, %t forces text and %b binary.
for key, mark in enumerate(("%s", "%t", "%b")):
    insert = "insert into py values (" + ", ".join([mark] * 6) + ")"
    db.execute(insert, (10 + key,) + row[1:], prepare=True)
    db.execute(insert, (20 + key,) + none[1:])
for binary in (False, True):
    cur = db.cursor(binary=binary)
    for key in range(3):
        for base, want in ((10, row), (20, none)):
            got = cur.execute("select * from py where id = %s", (base + key,), prepare=True).fetchone()
            assert got == (base + key,) + want[1:], (binary, got)

# Prepared once and run often, as an application does.
for _ in range(20):
    assert db.execute("select count(*) from py where id >= %s", (0,)).fetchone() == (6,)

try:
    with db.transaction():
        db.execute("insert into py (id) values (%s)", (100,))
        raise KeyError
except KeyError:
    pass
assert db.execute("select count(*) from py").fetchone() == (6,)

try:
    db.execute("insert into py (id) values (%s)", (10,))
    raise SystemExit("a duplicate key was accepted")
except psycopg.errors.UniqueViolation:
    pass
assert db.execute("select count(*) from py").fetchone() == (6,)

db.cursor().executemany("insert into py (id, s) values (%s, %s)", [(i, "x") for i in range(30, 40)])
with db.pipeline():
    a = db.execute("select count(*) from py")
    b = db.execute("select s from py where id = %s", (30,))
assert (a.fetchone(), b.fetchone()) == ((16,), ("x",))

with psycopg.connect(url) as other:  # not autocommit: BEGIN and COMMIT are implied
    other.execute("delete from py where id >= %s", (30,))
assert db.execute("select count(*) from py").fetchone() == (6,)
print("ok")
