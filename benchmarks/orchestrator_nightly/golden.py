"""Generate workload checksums and safe replay bodies directly from the reference service."""

import argparse
import json
import sys
import types
from pathlib import Path


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path, required=True)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    root = types.ModuleType("logos")
    root.__path__ = [str(args.source / "logos")]
    sys.modules["logos"] = root
    from logos.benchmarks import workloads

    payloads = [
        {
            "model": "demo",
            "headers": {"authorization": "private"},
            "stream": True,
            "messages": [{"role": "user", "content": "ö\n<test>\u2028"}],
            "temperature": 1.0,
            "top_p": 0.0000999,
        },
        {
            "model": "demo",
            "api_key": "private",
            "messages": [
                {"role": "assistant", "content": None, "tool_calls": [{"id": "a", "type": "function"}]},
                {"role": "tool", "content": "result"},
            ],
            "tools": [{"type": "function", "function": {"name": "f", "parameters": {}}}],
        },
    ]
    rows = [
        {
            "id": i + 1,
            "model_id": 7,
            "model_name": "demo",
            "privacy_level": "FULL",
            "result_status": "success",
            "environment": "prod",
            "input_payload": p,
        }
        for i, p in enumerate(payloads)
    ]
    snap = workloads.build_snapshot(rows, " Workload ", "synthetic")
    native = {
        "system": "greet",
        "thinking": {"type": "enabled"},
        "messages": [
            {"role": "user", "content": [{"type": "tool_result", "content": [{"type": "text", "text": "ok"}]}]}
        ],
        "tools": [{"name": "f", "input_schema": {}}],
        "authorization": "private",
    }
    args.output.write_text(
        json.dumps(
            {"input": payloads, "snapshot": snap, "native": native, "replayed": workloads.replay_request(native)},
            indent=2,
            ensure_ascii=False,
        )
        + "\n"
    )


if __name__ == "__main__":
    main()
