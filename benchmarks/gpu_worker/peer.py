"""Measure the control and inference RPCs of a worker running against nodesim."""

import asyncio
import json
import os
import time
from pathlib import Path

from fastapi import FastAPI, HTTPException, Request, WebSocket

from logos_worker_node.models import LaneStatus, WorkerRuntimeStatus

app = FastAPI()
PREFIX = "/logosdb/providers/logosnode"
MODEL = "fixture/benchmark"
LANE = "bench"
TEXT = "Simulated response from the Logos E2E vLLM stub."


@app.post(PREFIX + "/{action}")
async def worker(action: str, req: Request):
    body = await req.json()
    if body.get("shared_key") != "benchmark-worker-key":
        raise HTTPException(403)
    if action == "auth":
        return {"worker_id": "benchmark-worker", "session_token": "fixture"}
    if action == "node-config":
        return {"revision": 1, "yaml_imported": True, "entries": []}
    if action == "node-settings":
        return {"revision": 1, "yaml_imported": True, "settings": {}}
    if action == "model-profiles":
        return {"profiles": {}}
    raise HTTPException(404)


@app.websocket(PREFIX + "/session")
async def session(ws: WebSocket):
    if ws.query_params.get("token") != "fixture":
        await ws.close(code=1008)
        return
    await ws.accept()
    hello = await ws.receive_json()
    if hello.get("type") != "hello" or hello.get("worker_id") != "benchmark-worker":
        raise ValueError(f"unexpected hello: {hello}")
    samples = []
    windows = []
    call_id = 0
    validated = set()

    async def batch(action, args, concurrency, repetitions, warmup=False, loaded=False):
        nonlocal call_id
        case = action + "_loaded" if loaded else action
        for _ in range(repetitions):
            outstanding = {}
            batch_start = time.monotonic_ns()
            for _ in range(concurrency):
                call_id += 1
                cid = str(call_id)
                outstanding[cid] = time.monotonic_ns()
                await ws.send_json({"type": "command", "cmd_id": cid, "action": action, "params": args})
            while outstanding:
                msg = await asyncio.wait_for(ws.receive_json(), 60)
                cid = msg.get("cmd_id")
                if cid not in outstanding:
                    continue
                elapsed = time.monotonic_ns() - outstanding.pop(cid)
                if msg.get("type") != "command_result" or msg.get("success") is not True:
                    raise ValueError(f"{action} failed: {msg}")
                result = msg["result"]
                if warmup and (case, action) not in validated:
                    if action == "get_runtime":
                        WorkerRuntimeStatus.model_validate(result)
                    elif action == "get_lanes":
                        for row in result["lanes"]:
                            LaneStatus.model_validate(row)
                    validated.add((case, action))
                if action == "get_runtime" and result["worker_id"] != "benchmark-worker":
                    raise ValueError("wrong runtime identity")
                if action == "get_lanes":
                    expected = [LANE] if loaded else []
                    if [row["lane_id"] for row in result["lanes"]] != expected:
                        raise ValueError("unexpected lane inventory")
                if action == "add_lane" and (result.get("lane_id") != LANE or result.get("model") != MODEL):
                    raise ValueError(f"wrong lane: {result}")
                if action == "infer":
                    if result["status_code"] != 200 or result["body"]["choices"][0]["message"]["content"] != TEXT:
                        raise ValueError(f"wrong inference response: {result}")
                if action == "delete_lane" and result.get("ok") is not True:
                    raise ValueError(f"lane was not deleted: {result}")
                if not warmup:
                    samples.append({"action": case, "concurrency": concurrency, "id": cid, "us": round(elapsed / 1000)})
            if not warmup:
                windows.append(
                    {
                        "action": case,
                        "concurrency": concurrency,
                        "us": round((time.monotonic_ns() - batch_start) / 1000),
                    }
                )

    try:
        for action in ("get_runtime", "get_lanes"):
            for concurrency in (1, 8):
                await batch(action, {}, concurrency, 3, warmup=True)
                # At n=80 nearest-rank p99 is the single slowest measurement.
                # A longer serial live-driver run resolves p99 independently of the maximum.
                count = 800 if action == "get_runtime" and concurrency == 1 else 80
                await batch(action, {}, concurrency, count // concurrency)
        await batch(
            "add_lane",
            {"lane_id": LANE, "model": MODEL, "gpu_devices": "0", "vllm_config": {"kv_cache_memory_bytes": "1G"}},
            1,
            1,
        )
        for action in ("get_runtime", "get_lanes"):
            for concurrency in (1, 8):
                await batch(action, {}, concurrency, 3, warmup=True, loaded=True)
                await batch(action, {}, concurrency, 80 // concurrency, loaded=True)
        inference = {"lane_id": LANE, "payload": {"model": MODEL, "messages": [{"role": "user", "content": "fixture"}]}}
        for concurrency in (1, 8):
            await batch("infer", inference, concurrency, 3, warmup=True)
            await batch("infer", inference, concurrency, 160 // concurrency)
        await batch("delete_lane", {"lane_id": LANE, "expected_model": MODEL}, 1, 1)
        out = {"actions": hello["actions"], "samples": samples, "windows": windows}
    except Exception as exc:
        out = {"error": str(exc)}
    Path("/out/incomplete.json").write_text(json.dumps(out))
    os.replace("/out/incomplete.json", "/out/worker.json")
    await ws.close()
