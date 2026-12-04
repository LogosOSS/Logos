"""Measure checked operator reads following a real worker bootstrap and live status publication."""

import argparse
import asyncio
import json
import time
from pathlib import Path

import httpx

ADMIN = {"logos_key": "lg-e2e-admin-key", "provider_id": 344503}
MODEL = "google/gemma-3-4b-it"
PREFIX = "/logosdb/providers/logosnode/"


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

        async def read():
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
    parser.add_argument("--blocks", type=int, default=4)
    parser.add_argument("--samples", type=int, default=100)
    parser.add_argument("--warmup", type=int, default=50)
    args = parser.parse_args()
    args.output.write_text(json.dumps(asyncio.run(run(args))) + "\n")
