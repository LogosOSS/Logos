"""Drive one completely local worker calibration over its deployment protocol."""

import asyncio
import json
import os
from pathlib import Path

from fastapi import FastAPI, Request, WebSocket

from peer import MODEL, PREFIX, worker

app = FastAPI()


@app.post(PREFIX + "/{action}")
async def bootstrap(action: str, req: Request):
    if action == "calibration-reservation":
        if (await req.json()).get("shared_key") != "benchmark-worker-key":
            raise ValueError("unexpected worker key")
        return {"profiles": {}}
    return await worker(action, req)


@app.websocket(PREFIX + "/session")
async def calibration(ws: WebSocket):
    await ws.accept()
    hello = await ws.receive_json()
    if ws.query_params.get("token") != "fixture" or hello.get("worker_id") != "benchmark-worker":
        raise ValueError("incorrect worker identity")
    events = []
    replies = {}
    active = asyncio.Event()
    finished = asyncio.Event()

    async def receive():
        while True:
            frame = await ws.receive_json()
            if frame["type"] == "command_result":
                future = replies.get(frame["cmd_id"])
                if future is not None:
                    future.set_result(frame)
            elif frame["type"] == "event":
                event = frame["event"]
                events.append(event)
                if event["event"] == "calibration_model_started":
                    active.set()
                if event["event"] in ("calibration_session_finished", "calibration_session_cancelled"):
                    finished.set()

    async def command(action, fields):
        cid = str(len(replies))
        future = replies[cid] = asyncio.get_running_loop().create_future()
        await ws.send_json({"type": "command", "cmd_id": cid, "action": action, "params": fields})
        reply = await asyncio.wait_for(future, 35)
        if not reply["success"] or reply.get("result", {}).get("ok") is False:
            raise ValueError(f"{action} failed {reply}")
        return reply["result"]

    reader = asyncio.create_task(receive())
    try:
        entry = {
            "model_name": MODEL,
            "capability": {"gpu_devices": "0", "calibration_kv_cache_memory_bytes": "1G", "enable_sleep_mode": False},
            "overrides": {},
        }
        await command("sync_node_config", {"entries": [entry], "revision": 2})
        check = await command("run_compatibility_precheck", {"model": MODEL})
        if check.get("unsupported_reason") or check["model"] != MODEL:
            raise ValueError(f"offline precheck {check}")
        await command("start_calibration_session", {"models": [MODEL], "sleep_level": 0})
        await asyncio.wait_for(active.wait(), 30)
        deferred = await command("sync_node_settings", {"revision": 2, "settings": {"gpu_poll_interval": 3}})
        if not deferred.get("deferred"):
            raise ValueError(f"settings were not deferred: {deferred}")
        await asyncio.wait_for(finished.wait(), 360)
        status = await command("get_calibration_status", {})
        runtime = await command("get_runtime", {})
        profile = runtime["model_profiles"].get(MODEL, {})
        if (
            status["calibrating"]
            or profile.get("residency_source") != "calibrated"
            or not profile.get("calibration_key")
        ):
            raise ValueError(f"calibration incomplete: {events}, {profile}")
        content = await command("get_calibration_log", {"model_name": MODEL})
        if not content["log_text"]:
            raise ValueError("missing probe log")
        applied = await command("sync_node_settings", {"revision": 2, "settings": {"gpu_poll_interval": 3}})
        if applied.get("revision") != 2 or applied.get("applied"):
            raise ValueError(f"deferred revision missing after session: {applied}")
        active.clear()
        finished.clear()
        await command(
            "sync_model_profiles",
            {
                "profiles": {
                    MODEL: {
                        **profile,
                        "sync_revision": 5,
                        "calibration_id": 4,
                        "calibration_origin": "local",
                        "calibration_stale": True,
                    }
                }
            },
        )
        await command("start_calibration_session", {"models": [MODEL], "sleep_level": 0})
        await asyncio.wait_for(active.wait(), 30)
        stop = await command("stop_calibration_session", {})
        await asyncio.wait_for(finished.wait(), 35)
        if not stop.get("was_active") or stop.get("current_model") != MODEL:
            raise ValueError(f"active probe wasn't cancelled: {stop}")
        if (await command("get_calibration_status", {})).get("calibrating"):
            raise ValueError("calibration remained active after stop")
        if events[-1]["event"] != "calibration_session_cancelled":
            raise ValueError(f"missing cancellation event: {events[-1]}")
        out = {
            "events": [e["event"] for e in events],
            "gpu_count": len(runtime["devices"]["devices"]),
            "measured_tp": profile["tensor_parallel_size"],
            "calibrated_footprint_mb": profile["calibrated_footprint_mb"],
        }
    except Exception as exc:
        out = {"error": str(exc), "events": events}
    finally:
        reader.cancel()
        await asyncio.gather(reader, return_exceptions=True)
    Path("/out/incomplete.json").write_text(json.dumps(out))
    os.replace("/out/incomplete.json", "/out/worker.json")
    await ws.close()
