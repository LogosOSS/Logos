"""Authenticated GPU session and management reads against a running orchestrator."""

import asyncio
import json
import os
import time
from datetime import datetime, timezone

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


async def serve_worker(socket, pushes):
    async for payload in socket:
        command = json.loads(payload)
        if command.get("type") == "command":
            result = {}
            if command.get("action") == "sync_model_profiles":
                await pushes.put(command["params"]["profiles"])
            if command.get("action") in ("apply_lanes", "sleep_lane", "wake_lane", "reconfigure_lane"):
                result = {"success": True, **command["params"]}
                if command["params"].get("lane_id") == "reserved":
                    result = {"ok": False, "error": "fixture is calibrating"}
            if command.get("action") == "get_calibration_log":
                if command["params"]["model_name"] != "fixture/probe":
                    raise ValueError("unexpected worker log request")
                result = {"log_text": "read from fixture worker"}
            await socket.send(
                json.dumps({"type": "command_result", "cmd_id": command["cmd_id"], "success": True, "result": result})
            )


async def check_lane_commands(client):
    lane = {"lane_id": "test", "model": "fixture/window", "gpu_devices": "0"}
    for action, request, expected in (
        ("apply", {"lanes": [lane]}, {"lanes": [lane]}),
        ("sleep", {"lane_id": "test"}, {"lane_id": "test", "mode": "wait", "level": 1}),
        ("wake", {"lane_id": "test"}, {"lane_id": "test"}),
        (
            "reconfigure",
            {"lane_id": "test", "updates": {"tensor_parallel_size": 2}},
            {"lane_id": "test", "updates": {"tensor_parallel_size": 2}},
        ),
    ):
        res = await client.post(PREFIX + "lanes/" + action, json=ADMIN | request)
        res.raise_for_status()
        if res.json() != {"success": True, **expected}:
            raise ValueError(f"{action} changed the nested worker command")
    for override, status in (
        ({"logos_key": "ordinary", "lane_id": "test"}, 403),
        ({"provider_id": -10, "lane_id": "test"}, 503),
        ({"lane_id": "reserved"}, 502),
        ({}, 422),
    ):
        res = await client.post(PREFIX + "lanes/sleep", json=ADMIN | override)
        if res.status_code != status:
            raise ValueError(f"invalid or declined lane operation returned {res.status_code} instead of {status}")


async def check_profiles(client, node):
    shared = {"shared_key": node["shared_key"]}
    model = "fixture/probe"
    key = f"synthetic-worker-profile-{node['provider_id']}"
    expected = {
        "tensor_parallel_size": 2,
        "residency_source": "calibrated",
        "calibrated_footprint_mb": 90,
        "calibration_max_model_len": 8192,
        "min_kv_cache_mb": 1024,
        "max_kv_cache_mb": 2048,
    }
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as connection, connection.cursor() as cursor:
        cursor.execute(
            """INSERT INTO model_calibrations(model_name,calibration_key_hash,source_provider_id,profile,calibrated_at)
            VALUES(%s,%s,%s,%s::jsonb,CURRENT_TIMESTAMP) RETURNING id""",
            (model, key, ADMIN["provider_id"], json.dumps(expected)),
        )
        snapshot = cursor.fetchone()[0]
        connection.commit()
        try:
            request = shared | {"calibration_key_hashes": {model: key}, "slice_gpu_counts": {model: 2}}
            response = await client.post(PREFIX + "model-profiles", json=request)
            response.raise_for_status()
            actual = response.json()["profiles"][model]
            if actual != expected | {
                "calibration_id": snapshot,
                "sync_revision": 1,
                "calibration_origin": "shared",
                "calibration_stale": False,
                "base_residency_mb": 90,
            }:
                raise ValueError(f"shared calibration mismatch: {actual}")
            reserved = await client.post(
                PREFIX + "calibration-reservation",
                json=shared | {"model_name": model, "calibration_key_hash": key, "slice_gpu_count": 2},
            )
            reserved.raise_for_status()
            if reserved.json()["profiles"] != {model: actual}:
                raise ValueError("reservation lost current model profile")
            smaller = await client.post(PREFIX + "model-profiles", json=request | {"slice_gpu_counts": {model: 1}})
            smaller.raise_for_status()
            if smaller.json()["profiles"][model] != {"sync_revision": 2}:
                raise ValueError("node kept a shared profile too large for its GPU count")
        finally:
            cursor.execute("DELETE FROM model_calibrations WHERE id=%s AND calibration_key_hash=%s", (snapshot, key))
            connection.commit()


async def check_registration(client):
    payload = {
        "logos_key": ADMIN["logos_key"],
        "provider_name": " migration-registration-fixture ",
        "privacy_level": "THIRD_PARTY_HARDWARE",
    }
    denied = await client.post(PREFIX + "register", json=payload | {"logos_key": "lg-e2e-developer-key"})
    if denied.status_code != 403:
        raise ValueError(f"unprivileged registration returned {denied.status_code}")
    invalid = await client.post(PREFIX + "register", json=payload | {"privacy_level": "UNSPECIFIED"})
    if invalid.status_code != 422:
        raise ValueError("invalid privacy level accepted")
    registered = await client.post(PREFIX + "register", json=payload)
    registered.raise_for_status()
    provider = registered.json()
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as connection, connection.cursor() as cursor:
        try:
            cursor.execute(
                """SELECT p.name,p.privacy_level FROM providers p JOIN logosnode_provider_keys k
                           ON p.id=k.provider_id WHERE p.id=%s AND p.api_key=%s""",
                (provider["provider_id"], provider["shared_key"]),
            )
            if cursor.fetchone() != ("migration-registration-fixture", "THIRD_PARTY_HARDWARE"):
                raise ValueError("registration lost privacy or worker deployment inventory")
            authenticated = await client.post(PREFIX + "auth", json={"shared_key": provider["shared_key"]})
            authenticated.raise_for_status()
            worker_key = {"shared_key": provider["shared_key"]}
            entries = [
                {
                    "model_name": "fixture/probe",
                    "capability": {"max_model_len": 512},
                    "overrides": {"max_model_len": 1024},
                },
                {"model_name": "fixture/other", "capability": {}, "overrides": {}},
            ]
            virgin_config = await client.post(PREFIX + "node-config", json=worker_key)
            if virgin_config.json() != {"revision": 0, "entries": [], "yaml_imported": False}:
                raise ValueError("unexpected configuration on new node")
            repeated = await asyncio.gather(
                *[client.post(PREFIX + "node-config/import", json=worker_key | {"entries": entries}) for _ in range(4)]
            )
            claims = [reply.json() for reply in repeated]
            if sum(item["imported"] for item in claims) != 1:
                raise ValueError("concurrent model configuration imports need one winner")
            warnings = [line for item in claims for line in item["warnings"]]
            if warnings != ["fixture/probe: 'max_model_len' differs between capability (512) and overrides (1024)"]:
                raise ValueError("configuration conflict warning missing")
            config = await client.post(
                PREFIX + "node-config/get", json=ADMIN | {"provider_id": provider["provider_id"]}
            )
            if config.json() != {
                "provider_id": provider["provider_id"],
                "revision": 1,
                "yaml_imported": True,
                "entries": entries,
            }:
                raise ValueError("operator config snapshot did not preserve the submitted models")
            virgin = await client.post(PREFIX + "node-settings", json=worker_key)
            virgin.raise_for_status()
            if virgin.json() != {"revision": 0, "yaml_imported": False, "settings": {}}:
                raise ValueError("unexpected settings on newly registered worker")
            settings = {"gpu_devices": "0,1", "gpu_poll_interval": 2}
            imports = await asyncio.gather(
                *[
                    client.post(
                        PREFIX + "node-settings/import", json=worker_key | {"settings": settings | {"extra": "drop"}}
                    )
                    for _ in range(4)
                ]
            )
            if sorted(response.json()["imported"] for response in imports) != [False, False, False, True]:
                raise ValueError("concurrent YAML imports need a single winner")
            stored = await client.post(PREFIX + "node-settings", json=worker_key)
            if stored.json() != {"revision": 1, "yaml_imported": True, "settings": settings}:
                raise ValueError("settings import altered worker configuration or revision")
            await check_profiles(client, provider)
            if authenticated.json()["worker_id"] != "migration-registration-fixture":
                raise ValueError("registration issued an unusable shared key")
        finally:
            cursor.execute(
                "DELETE FROM providers WHERE id=%s AND name='migration-registration-fixture' AND api_key=%s",
                (provider["provider_id"], provider["shared_key"]),
            )
            connection.commit()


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


async def check_profile_echo(client, socket, pushes):
    model = "fixture/echo"
    provider = ADMIN["provider_id"]
    key = "session-replay-local-calibration"
    now = datetime.now(timezone.utc)
    echoed = {
        "calibration_key_hash": key,
        "calibration_key": {"device": "fixture"},
        "calibration_origin": "local",
        "residency_source": "calibrated",
        "sync_revision": 0,
        "calibrated_footprint_mb": 117,
        "last_measured_epoch": now.timestamp(),
        "calibration_max_model_len": 8192,
    }
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as connection, connection.cursor() as cursor:
        try:
            frame = RUNTIME | {
                "timestamp": now.isoformat(),
                "devices": {"gpu_count": 1, "total_memory_mb": 8192, "used_memory_mb": 117},
                "model_profiles": {model: echoed},
            }
            await socket.send(json.dumps({"type": "status", "runtime": frame}))
            async with asyncio.timeout(15):
                while True:
                    profiles = await pushes.get()
                    received = profiles.get(model)
                    if received and received.get("sync_revision") == 1:
                        break
            if (
                received["base_residency_mb"] != 117
                or received["calibration_origin"] != "local"
                or received["calibration_stale"]
            ):
                raise ValueError("the node did not receive its own saved measurement")
            cursor.execute(
                """SELECT count(*),max(profile->>'base_residency_mb') FROM model_calibrations
                        WHERE source_provider_id=%s AND model_name=%s AND calibration_key_hash=%s""",
                (provider, model, key),
            )
            if cursor.fetchone() != (1, "117"):
                raise ValueError("calibration was not recorded exactly once")
        finally:
            cursor.execute("DELETE FROM model_profiles WHERE provider_id=%s AND model_name=%s", (provider, model))
            cursor.execute(
                "DELETE FROM model_calibrations WHERE source_provider_id=%s AND model_name=%s "
                "AND calibration_key_hash=%s",
                (provider, model, key),
            )
            connection.commit()


async def check_context_windows(client, socket):
    headers = {"Authorization": "Bearer " + os.environ["LOGOS_INTERNAL_SECRET"]}
    model = "fixture/window"
    reported = RUNTIME | {
        "model_profiles": {model: {"max_context_length": 32768, "calibration_max_model_len": 8192}},
        "lanes": [
            {"lane_id": "default", "model": model, "context_length": 4096},
            {"lane_id": "small", "model": model, "backend_metrics": {"max_model_len": 2048}},
        ],
    }
    await socket.send(json.dumps({"type": "status", "runtime": reported}))
    for _ in range(100):
        window = await client.get("/internal/model_context_windows", headers=headers)
        window.raise_for_status()
        value = window.json()
        if value["stats"].get(model) == {"current_min": 2048, "current_max": 8192, "overall": 32768}:
            if value["windows"].get(model) != 2048:
                raise ValueError("the legacy catalog lost the smallest active model window")
            break
        await asyncio.sleep(0.02)
    else:
        raise ValueError("served context limits missing from GPU inventory")
    await socket.send(json.dumps({"type": "status", "runtime": RUNTIME}))
    for _ in range(100):
        if (await client.post(PREFIX + "status", json=ADMIN)).json().get("runtime") == RUNTIME:
            return
        await asyncio.sleep(0.02)
    raise ValueError("worker runtime did not return to its initial state")


async def check_diagnostics(client, socket):
    headers = {"Authorization": "Bearer " + os.environ["LOGOS_INTERNAL_SECRET"]}
    provider_status = await client.get("/internal/provider_status", headers=headers)
    provider_status.raise_for_status()
    nodes = [node for node in provider_status.json()["providers"] if node["provider_id"] == ADMIN["provider_id"]]
    if (
        len(nodes) != 1
        or not nodes[0]["connected"]
        or nodes[0]["connection_state"] != "online"
        or not nodes[0]["connected_at"]
    ):
        raise ValueError("online worker missing in internal inventory")
    observed_at = datetime.now(timezone.utc).isoformat()
    marker = "recorded details " + observed_at
    await socket.send(
        json.dumps(
            {
                "type": "event",
                "event": {
                    "event": "calibration_probe_log",
                    "model": "fixture/probe",
                    "timestamp": observed_at,
                    "details": json.dumps(
                        {"success": False, "stages": ["load"], "error": "probe failed", "log_text": marker}
                    ),
                },
            }
        )
    )
    for _ in range(100):
        logs = await client.get(
            "/internal/calibration_probe_logs", params={"model_name": "fixture/probe"}, headers=headers
        )
        logs.raise_for_status()
        matching = [row for row in logs.json()["logs"] if row["provider_id"] == ADMIN["provider_id"]]
        if matching and matching[0]["log_text"] == marker:
            if matching[0]["stages"] != ["load"] or "log_text" in matching[0]["summary"]:
                raise ValueError("calibration log metadata mismatch")
            break
        await asyncio.sleep(0.02)
    else:
        raise ValueError("worker event was not persisted")
    live = await client.get(
        "/internal/calibration_probe_logs/fetch",
        params={"provider_id": ADMIN["provider_id"], "model_name": "fixture/probe"},
        headers=headers,
    )
    if live.status_code != 200 or live.json() != {"log_text": "read from fixture worker"}:
        raise ValueError(f"reading a log from the active worker failed with {live.status_code}")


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
            pushes = asyncio.Queue()
            worker = asyncio.create_task(serve_worker(socket, pushes))
            await socket.send(
                json.dumps(
                    {
                        "type": "hello",
                        "actions": ["sync_model_profiles"],
                        "worker_id": "worker-replay",
                        "capabilities_models": [],
                        "configured_models": [],
                    }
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
            await check_registration(client)
            await check_service_credentials(client)
            await check_diagnostics(client, socket)
            await check_profile_echo(client, socket, pushes)
            await check_context_windows(client, socket)
            await check_lane_commands(client)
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
