"""Authenticated GPU session and management reads against a running orchestrator."""

import asyncio
import json
import os
import time

import httpx
import websockets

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
