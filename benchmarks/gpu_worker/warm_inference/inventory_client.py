"""Measure checked operator reads following a real worker bootstrap and live status publication."""

import argparse
import asyncio
import json
import os
import time
from contextlib import closing
from pathlib import Path

import httpx
import psycopg2

ADMIN = {"logos_key": "lg-e2e-admin-key", "provider_id": 344503}
MODEL = "google/gemma-3-4b-it"
PREFIX = "/logosdb/providers/logosnode/"


async def check_agent_grants(client):
    issued = await client.get("/internal/agent_credentials", headers={"Authorization": "Bearer warm-lane-replay"})
    issued.raise_for_status()
    agent = {"Authorization": "Bearer " + issued.headers["x-logos-agent-token"]}
    with closing(psycopg2.connect(os.environ["LOGOS_DB_URL"])) as connection:
        connection.autocommit = True
        with connection.cursor() as cur:
            cur.execute("SELECT current_database()")
            if not cur.fetchone()[0].startswith("logos_migration_inference_"):
                raise ValueError("use a disposable per-run database")
            cur.execute("""INSERT INTO models(name,weight_latency,weight_accuracy,weight_cost,weight_quality)
                VALUES('worker-only-grant',0,0,0,0) RETURNING id""")
            model_id = cur.fetchone()[0]
            cur.execute("""INSERT INTO providers(name,provider_type,privacy_level,auth_name,auth_format)
                VALUES ('catalog-agent-only','logosnode','LOCAL','','{}') RETURNING id""")
            provider_id = cur.fetchone()[0]
            cur.execute("INSERT INTO model_provider(model_id,provider_id) VALUES (%s,%s)", (model_id, provider_id))
            path = "/v1/models/worker-only-grant"
            allowed = await client.get(path, headers=agent)
            allowed.raise_for_status()
            if allowed.json().get("id") != "worker-only-grant":
                raise ValueError("scoped agent credential resolved an unrelated model")
            ordinary = await client.get(path, headers={"Authorization": "Bearer lg-e2e-developer-key"})
            if ordinary.status_code != 404:
                raise ValueError("developer could see the agent-only model")
            cur.execute("UPDATE providers SET reserved=true WHERE id=%s", (provider_id,))
            reserved = await client.get(path, headers=agent)
            if reserved.status_code != 404:
                raise ValueError("reserved worker was available through a scoped agent credential")
            cur.execute("UPDATE providers SET reserved=false WHERE id=%s", (provider_id,))
            cur.execute("UPDATE api_keys SET is_active=false WHERE internal_service='agent'")
            expired = await client.get("/v1/models", headers=agent)
            if expired.status_code != 401 or expired.json()["error"]["type"] != "authentication_error":
                raise ValueError("credential remained usable after its backing key was disabled")
            cur.execute("UPDATE api_keys SET is_active=true WHERE internal_service='agent'")
            cur.execute("DELETE FROM model_provider WHERE model_id=%s", (model_id,))
            cur.execute("DELETE FROM models WHERE id=%s", (model_id,))
            cur.execute("DELETE FROM providers WHERE id=%s", (provider_id,))


async def check_public_catalog(client, models):
    await check_agent_grants(client)
    headers = {"Authorization": "Bearer lg-e2e-developer-key"}
    alias = "catalog-replay-alias"
    hidden = "claude-" + MODEL
    with psycopg2.connect(os.environ["LOGOS_DB_URL"]) as connection, connection.cursor() as cursor:
        cursor.execute("SELECT current_database()")
        if not cursor.fetchone()[0].startswith("logos_migration_inference_"):
            raise ValueError("use a disposable per-run database")
        cursor.execute(
            "INSERT INTO model_aliases(model_id,alias) SELECT id,%s FROM models WHERE name=%s",
            (alias, MODEL),
        )
        cursor.execute(
            "INSERT INTO models(name,weight_latency,weight_accuracy,weight_cost,weight_quality) VALUES(%s,0,0,0,0)",
            (hidden,),
        )
    for key in ("", "invalid-catalog-key"):
        res = await client.get("/v1/models", headers={"Authorization": key})
        if res.status_code != 401:
            raise ValueError("public model catalog accepted a missing or invalid credential")
    for path in ("/v1/models/", "/openai/models/"):
        for name in (alias, MODEL, "planner-" + MODEL.replace("/", "_") + "-2"):
            res = await client.get(path + name, headers=headers)
            res.raise_for_status()
            if res.json()["id"] != MODEL:
                raise ValueError("catalog alias resolved to another model")
    anthropic = headers | {"anthropic-version": "2023-06-01"}
    page = await client.get("/v1/models", headers=anthropic, params={"limit": 1})
    page.raise_for_status()
    first = page.json()
    next_page = await client.get("/openai/models", headers=anthropic, params={"after_id": first["last_id"]})
    next_page.raise_for_status()
    records = first["data"] + next_page.json()["data"]
    if (
        not first["has_more"]
        or first["first_id"] != first["last_id"]
        or hidden not in [m["id"] for m in records]
        or len(records) != len(models)
    ):
        raise ValueError("Anthropic pagination lost a visible model or exposed a hidden assignment")
    admin = await client.get("/v1/models", headers=anthropic | {"Authorization": "Bearer lg-e2e-admin-key"})
    admin.raise_for_status()
    if hidden in [m["id"] for m in admin.json()["data"]]:
        raise ValueError("prefixed name from an inaccessible model was advertised to an admin")
    missing = await client.get("/v1/models/unassigned-catalog-replay", headers=headers)
    if missing.status_code != 404:
        raise ValueError("unknown model was discoverable")
    expected = set(models) | {alias}

    async def read():
        start = time.monotonic_ns()
        response = await client.get("/v1/models", headers=headers)
        elapsed = time.monotonic_ns() - start
        response.raise_for_status()
        value = response.json()
        if value["object"] != "list" or {m["id"] for m in value["data"]} != expected:
            raise ValueError("caller saw unexpected canonical models or aliases")
        for model in value["data"]:
            if model["object"] != "model" or model["owned_by"] != "logos" or model["created"] <= 0:
                raise ValueError("invalid OpenAI model metadata")
        return elapsed

    return read


async def run(args):
    async with httpx.AsyncClient(base_url=args.orchestrator, timeout=10) as client:
        for _ in range(240):
            try:
                status = await client.post(PREFIX + "status", json=ADMIN)
                if status.is_success and MODEL in status.json()["capabilities_models"]:
                    data = status.json()
                    if data.get("first_status_received") and data["runtime"].get("model_profiles", {}).get(MODEL):
                        break
            except httpx.RequestError:
                pass
            await asyncio.sleep(0.5)
        else:
            raise TimeoutError("worker failed to bootstrap and announce its measured profiles")
        node = data["worker_id"]
        if not node or data["provider_id"] != ADMIN["provider_id"]:
            raise ValueError("unexpected worker identity")
        profiles = data["runtime"]["model_profiles"]
        if not all(name in profiles for name in data["capabilities_models"]):
            raise ValueError("worker advertised a model without its central profile")
        if (
            await client.post(PREFIX + "status", json=ADMIN | {"logos_key": "lg-e2e-developer-key"})
        ).status_code != 403:
            raise ValueError("ordinary developer read operator inventory")

        async def read_inventory():
            start = time.monotonic_ns()
            response = await client.post(PREFIX + "status", json=ADMIN)
            response.raise_for_status()
            elapsed = time.monotonic_ns() - start
            view = response.json()
            if (
                view["provider_id"] != ADMIN["provider_id"]
                or view["worker_id"] != node
                or MODEL not in view["capabilities_models"]
                or MODEL not in view["runtime"]["model_profiles"]
            ):
                raise ValueError("live inventory changed worker identity or lost its model")
            return elapsed

        read = await check_public_catalog(client, data["capabilities_models"]) if args.catalog else read_inventory
        for _ in range(args.warmup):
            await read()
        durations = []
        start = time.monotonic_ns()
        for _ in range(args.blocks):
            for i in range(0, args.samples, 8):
                durations.extend(await asyncio.gather(*(read() for _ in range(min(8, args.samples - i)))))
        return {
            "latency_ns": durations,
            "checked_requests": len(durations),
            "elapsed_ns": time.monotonic_ns() - start,
            "worker": node,
            "models": sorted(data["capabilities_models"]),
        }


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--worker-host", required=True)
    parser.add_argument("--output", required=True, type=Path)
    parser.add_argument("--catalog", action="store_true")
    parser.add_argument("--blocks", type=int, default=4)
    parser.add_argument("--samples", type=int, default=100)
    parser.add_argument("--warmup", type=int, default=50)
    args = parser.parse_args()
    args.output.write_text(json.dumps(asyncio.run(run(args))) + "\n")
