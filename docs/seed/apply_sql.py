#!/usr/bin/env python3
"""Apply one SQL file to the documentation database over TCP, without psql or docker.

    logos-agent/.venv/bin/python docs/seed/apply_sql.py docs/seed/fleet-security.sql

LOGOS_DB_URL overrides the default postgresql://postgres:root@127.0.0.1:15432/logosdb.
Use it only on the isolated documentation stack. The file runs as one script.
"""

import asyncio
import os
import sys

import asyncpg

DEFAULT_URL = "postgresql://postgres:root@127.0.0.1:15432/logosdb"


async def main(path: str) -> None:
    with open(path, encoding="utf-8") as handle:
        script = handle.read()
    conn = await asyncpg.connect(os.environ.get("LOGOS_DB_URL", DEFAULT_URL))
    try:
        await conn.execute(script)
    finally:
        await conn.close()
    print(f"applied {path}")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit("usage: apply_sql.py FILE.sql")
    asyncio.run(main(sys.argv[1]))
