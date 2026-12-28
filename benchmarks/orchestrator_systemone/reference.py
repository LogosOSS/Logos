"""Measure the original decision pipeline against fixed model logprobs and write its exact contract."""

import argparse
import asyncio
import gzip
import json
import statistics
import sys
import time
import types
from pathlib import Path

REQUEST = {
    "model": "autotrust/JEV-27B-VL",
    "state": {"ticket": ["überprüfen", {"priority": 2, "tag": "<billing>"}], "new": True},
    "questions": {
        "team": {"type": "choice", "instructions": "Who?", "criteria": {"technical": None, "billing": "Refund"}},
        "urgent": {"type": "noul", "instructions": "Urgent?", "criteria": {"true": "Broken", "false": "Later"}},
        "amount": {"type": "score", "criteria": ["low", {"weight": 1}, "high"]},
    },
}


def completion(ids):
    return {
        "choices": [{"logprobs": {"top_logprobs": [{f"token_id:{token}": -(i + 0.1) for i, token in enumerate(ids)}]}}],
        "usage": {"prompt_tokens": 13, "completion_tokens": 1},
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument("--golden", type=Path)
    parser.add_argument("--samples", type=int, default=300)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    # Import the real validators and decision functions without starting the
    # ASGI server or allocating an unrelated sentence model during this CPU replay.
    root = types.ModuleType("logos")
    root.__path__ = [str(args.source / "logos")]
    sys.modules["logos"] = root
    from logos import decision
    from logos.dbutils.dbrequest import SystemOneRequest

    payload = json.dumps(REQUEST, ensure_ascii=False).encode()
    turns = {}

    async def turn(path, p):
        assert path == "v1/completions" and decision.lane_model_override.get() == "jev-decision"
        turns[p["allowed_token_ids"][0]] = p
        return 200, completion(p["allowed_token_ids"])

    async def one():
        return await decision.answer_system_one(SystemOneRequest.model_validate_json(payload), turn)

    async def run():
        for _ in range(10):
            await one()
        data = []
        for _ in range(args.samples):
            since = time.perf_counter_ns()
            reply = await one()
            data.append(time.perf_counter_ns() - since)
        assert reply["usage"] == {"input_tokens": 39, "output_tokens": 3}
        return reply, data

    reply, samples = asyncio.run(run())
    if args.golden:
        args.golden.write_text(
            json.dumps({"request": REQUEST, "turns": turns, "response": reply}, ensure_ascii=False, indent=2) + "\n"
        )
    with gzip.open(args.output, "wt") as f:
        json.dump({"arm": "python", "samples_ns": samples}, f)
    print("python p50 us", round(statistics.median(samples) / 1000, 3), "samples", len(samples))


if __name__ == "__main__":
    main()
