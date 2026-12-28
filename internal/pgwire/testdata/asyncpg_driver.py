import asyncio
import os

import asyncpg


async def main():
    db = await asyncpg.connect(os.environ["DATABASE_URL"])
    await db.execute("create table apg (id int primary key, s text)")
    await db.executemany("insert into apg values ($1, $2)", [(i, "x") for i in range(100)])
    assert await db.fetchval("select count(*) from apg") == 100

    # executemany is one pipeline, so one bad row undoes the batch.
    try:
        await db.executemany("insert into apg values ($1, $2)", [(100, "y"), (101, "y"), (5, "y")])
        raise SystemExit("a duplicate key was accepted")
    except asyncpg.UniqueViolationError:
        pass
    assert await db.fetchval("select count(*) from apg") == 100

    async with db.transaction():
        rows = [r["id"] async for r in db.cursor("select id from apg order by id", prefetch=7)]
    assert rows == list(range(100))
    row = await db.fetchrow("insert into apg values ($1, $2) returning *", 200, None)
    assert tuple(row) == (200, None)
    await db.close()


asyncio.run(main())
