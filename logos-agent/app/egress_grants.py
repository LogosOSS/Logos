"""The runner's grant lookup on a Unix socket shared only with the egress proxy."""

from __future__ import annotations

import asyncio
import hmac
import json
import logging
import os
import re
from contextlib import asynccontextmanager
from pathlib import Path

import httpx

from . import worker_client

logger = logging.getLogger("logos-agent.egress-grants")
_REQUEST = re.compile(rb"([0-9]{1,12}) ([0-9a-f]{64})\n")


async def _reply(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
    try:
        async with asyncio.timeout(3):
            request = _REQUEST.fullmatch(await reader.readline())
            policy = None
            if request:
                grant = await worker_client.post("store/egress_grant", {"session_id": int(request[1])})
                if (
                    grant
                    and grant["status"] == "running"
                    and grant["token_hash"]
                    and hmac.compare_digest(grant["token_hash"], request[2].decode("ascii"))
                ):
                    policy = {"hosts": grant["hosts"], "unrestricted": grant.get("unrestricted") is True}
            writer.write(json.dumps(policy).encode("ascii") + b"\n")
            await writer.drain()
    except (TimeoutError, OSError, ValueError, httpx.HTTPError):
        pass
    except Exception:
        logger.exception("Could not look up egress grant")
    finally:
        writer.close()


@asynccontextmanager
async def listen():
    path = os.environ.get("LOGOS_AGENT_EGRESS_GRANT_SOCKET")
    if not path:
        yield
        return
    # Only the runner and proxy mount this directory. The production runner
    # runs as root and the proxy as 65534:65534; local processes share their gid.
    server = await asyncio.start_unix_server(_reply, path, limit=128, start_serving=False)
    async with server:
        if os.geteuid() == 0:
            os.chown(path, -1, 65534)
        Path(path).chmod(0o660)
        await server.start_serving()
        yield
