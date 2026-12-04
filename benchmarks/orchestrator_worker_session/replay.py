"""Authenticated GPU session and management reads against a running orchestrator."""

import asyncio
import json
import os
import time

import httpx
import psycopg2
import websockets

from logos.agent_credential import resolve_agent_credential
from logos.batch_credential import resolve_batch_credential

HOST = os.environ.get("REPLAY_HOST", "http://subject:8080")
PREFIX = "/logosdb/providers/logosnode/"
AUTH = {"shared_key": "worker-session-replay-key", "capabilities_models": [], "configured_models": []}
ADMIN = {"logos_key": "lg-e2e-admin-key", "provider_id": 344001}
RUNTIME = {"devices": {"gpu_count": 1}, "lanes": [], "max_lanes": 1}


async def serve_worker(socket):
    async for payload in socket:
        command = json.loads(payload)
        if command.get("type") == "command":
            await socket.send(
                json.dumps({"type": "command_result", "cmd_id": command["cmd_id"], "success": True, "result": {}})
            )


async def check_service_credentials(client):
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as connection, connection.cursor() as cursor:
        cursor.execute("SELECT id FROM api_keys WHERE internal_service='agent' AND is_active")
        agent_id = cursor.fetchone()[0]
        cursor.execute("SELECT id FROM api_keys WHERE key_value='lg-e2e-admin-key' AND is_active")
        batch_id = cursor.fetchone()[0]
    headers = {"Authorization": "Bearer " + os.environ["LOGOS_INTERNAL_SECRET"]}
    agent = await client.get("/internal/agent_credentials", headers=headers)
    agent.raise_for_status()
    token = agent.headers["X-Logos-Agent-Token"]
    if resolve_agent_credential(token) != agent_id or resolve_batch_credential(token) is not None:
        raise ValueError("agent credential is not scoped to the agent identity")
    batch = await client.post("/internal/batch_credentials", headers=headers, json={"api_key_id": batch_id})
    batch.raise_for_status()
    token = batch.json()["credential"]
    if resolve_batch_credential(token) != batch_id or resolve_agent_credential(token) is not None:
        raise ValueError("batch credential has the wrong identity or scope")
    for path in ("/internal/model_health", "/internal/agent_credentials"):
        if (await client.get(path)).status_code != 401:
            raise ValueError(f"{path} accepted an unauthenticated request")
    view = await client.get("/internal/model_health", headers=headers)
    if view.status_code not in (200, 503) or not isinstance(view.json()["models"], list):
        raise ValueError("internal model health view failed")


async def run():
    async with httpx.AsyncClient(base_url=HOST, timeout=5) as client:
        for i in range(240):
            try:
                auth = await client.post(PREFIX + "auth", json=AUTH)
                if auth.status_code == 200:
                    break
            except httpx.RequestError:
                pass
            await asyncio.sleep(0.5)
        else:
            raise RuntimeError("orchestrator failed to accept fixture worker key")
        ws_url = auth.json()["ws_url"]
        async with websockets.connect(ws_url) as socket:
            worker = asyncio.create_task(serve_worker(socket))
            await socket.send(
                json.dumps(
                    {"type": "hello", "worker_id": "worker-replay", "capabilities_models": [], "configured_models": []}
                )
            )
            await socket.send(json.dumps({"type": "status", "runtime": RUNTIME}))
            for _ in range(250):
                res = await client.post(PREFIX + "status", json=ADMIN)
                if res.status_code == 200 and res.json().get("first_status_received"):
                    break
                await asyncio.sleep(0.02)
            else:
                raise RuntimeError("missing first status")
            if (await client.post(PREFIX + "status", json=ADMIN | {"logos_key": "ordinary"})).status_code != 403:
                raise ValueError("unprivileged status request accepted")
            await check_service_credentials(client)
            measures = {}

            async def request(path):
                start = time.perf_counter_ns()
                res = await client.post(PREFIX + path, json=ADMIN)
                time_us = (time.perf_counter_ns() - start) // 1000
                res.raise_for_status()
                value = res.json()
                if path == "status":
                    if (value["provider_id"], value["worker_id"], value["runtime"], value["first_status_received"]) != (
                        344001,
                        "worker-replay",
                        RUNTIME,
                        True,
                    ):
                        raise ValueError(f"status mismatch: {value}")
                elif value != {path: RUNTIME[path]}:
                    raise ValueError(f"{path} state mismatch")
                return time_us

            for path in ("status", "devices", "lanes"):
                await socket.send(json.dumps({"type": "heartbeat"}))
                await asyncio.gather(*(request(path) for _ in range(8)))
                samples = []
                started = time.monotonic()
                for _ in range(32):
                    samples.extend(await asyncio.gather(*(request(path) for _ in range(8))))
                measures[path] = {
                    "samples_us": samples,
                    "requests_per_second": len(samples) / (time.monotonic() - started),
                }
            await socket.close()
            await worker
    return measures


if __name__ == "__main__":
    print(json.dumps(asyncio.run(run())))
