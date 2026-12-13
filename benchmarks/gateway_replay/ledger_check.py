#!/usr/bin/env python3
"""Verify benchmark billing by comparing the complete multiset of ledger rows to fixture inputs.

Run "mark" immediately before and after each exclusive load window on the disposable test DB.
Pass those IDs to "verify" as --low and --high. Never share a measurement DB across simultaneous
variants. IDs mark inserted rows, and the grace period allows their asynchronous settlement.
"""

import argparse
import json
import os
import subprocess
import time
from collections import Counter
from pathlib import Path


def psql(sql):
    env = dict(
        os.environ,
        PGPASSWORD="bench",
        PGCONNECT_TIMEOUT="3",
        PGOPTIONS="-c default_transaction_read_only=on -c statement_timeout=5000",
    )
    args = [
        "psql",
        "-XqAtw",
        "-v",
        "ON_ERROR_STOP=1",
        "-h",
        "127.0.0.1",
        "-p",
        os.environ.get("GO_GATEWAY_BENCH_DB_PORT", "25439"),
        "-U",
        "postgres",
        "-d",
        "logosdb",
        "-c",
        sql,
    ]
    return subprocess.check_output(args, env=env, text=True).strip()


def mark():
    return int(psql("SELECT coalesce(max(id),0) FROM log_entry"))


def ledger(low, high):
    # Input is bounded to nonnegative decimal integers by the CLI.
    sql = f"""
      SELECT coalesce(json_agg(row_to_json(e)), '[]') FROM (
        SELECT le.id, le.api_key_id, le.team_id, le.user_id, le.provider_id, le.model_id,
               le.request_id LIKE 'gw-%' AS gateway_id,
               le.result_status::text AS status, le.cost_finalized AS finalized,
               le.settled_cost_micro_cents AS cost,
               le.timestamp_response IS NOT NULL AS ended,
               (SELECT jsonb_object_agg(tt.name, ut.token_count)
                  FROM usage_tokens ut JOIN token_types tt ON tt.id=ut.type_id
                 WHERE ut.log_entry_id=le.id) AS usage
          FROM log_entry le WHERE le.id>{int(low)} AND le.id<={int(high)}
      ) e
    """
    return json.loads(psql(sql))


def token_price(prompt, completion):
    # Independent oracle for ../gateway_concurrency/seed_budget.sql. Its fixture charges
    # 20,000 and 120,000 micro-cents per 1,000 tokens, respectively.
    return 20 * prompt + 120 * completion


def expected_rows(path, scenario=None, variant=None, round_number=None):
    expected = Counter()
    all_requests = 0
    failed_clients = 0
    ids = set()
    with path.open() as lines:
        for line in lines:
            if not line.strip():
                continue
            row = json.loads(line)
            if any(
                value is not None and str(row[name]) != str(value)
                for name, value in (("scenario", scenario), ("variant", variant), ("round", round_number))
            ):
                continue
            identity = tuple(row[name] for name in ("scenario", "variant", "round", "id"))
            if identity in ids:
                raise ValueError(f"Duplicate client sample {identity}")
            ids.add(identity)
            all_requests += 1
            if row["ok"] is not True or row["status"] != row["expected_status"]:
                failed_clients += 1
            if not isinstance(row["cloud"], bool):
                raise ValueError("A request must carry a boolean cloud field")
            if not row["cloud"] or row["variant"] == "direct":
                continue
            status = row["expected_status"]
            if 200 <= status < 300:
                prompt = row["input_tokens"]
                completion = row["output_tokens"]
                if any(type(n) is not int or n < 0 for n in (prompt, completion)):
                    raise ValueError("Fixture token counts must be nonnegative integers")
                # Embedding providers report input and total tokens only.
                recorded_completion = None if row.get("api") == "embeddings" else completion
                expected[
                    "success", prompt, recorded_completion, prompt + completion, token_price(prompt, completion)
                ] += 1
            elif status >= 400:
                # Synthetic failed provider replies contain no usage.
                expected["error", None, None, None, 0] += 1
            else:
                raise ValueError(f"Unaccountable cloud response {identity} with HTTP status {status}")
    if not all_requests:
        raise ValueError("No request samples match these filters")
    return all_requests, failed_clients, expected


def encode_counts(rows):
    return [
        {"status": k[0], "prompt": k[1], "completion": k[2], "total": k[3], "micro_cents": k[4], "count": n}
        for k, n in sorted(rows.items(), key=lambda item: repr(item[0]))
    ]


def compare(expected, records):
    actual = Counter()
    invalid = []
    pending = 0
    for row in records:
        if row["status"] is None or not row["ended"] or not row["finalized"]:
            pending += 1
        identifiers = [row[f] for f in ("api_key_id", "team_id", "user_id", "provider_id", "model_id")]
        u = row["usage"] or {}
        unexpected_usage = set(u) - {"prompt_tokens", "completion_tokens", "total_tokens"}
        if identifiers != [501] * 5 or not row["gateway_id"] or unexpected_usage:
            invalid.append(row["id"])
        key = (row["status"], u.get("prompt_tokens"), u.get("completion_tokens"), u.get("total_tokens"), row["cost"])
        actual[key] += 1

    return {
        "pass": actual == expected and not invalid and not pending,
        "expected_cloud_rows": expected.total(),
        "observed_rows": len(records),
        "distinct_expected_signatures": len(expected),
        "expected_micro_cents": sum(k[4] * n for k, n in expected.items()),
        "observed_micro_cents": sum((row["cost"] or 0) for row in records),
        "unsettled_rows": pending,
        "invalid_metadata_ids": invalid,
        "missing_signatures": encode_counts(expected - actual),
        "unexpected_signatures": encode_counts(actual - expected),
    }


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    sub = parser.add_subparsers(dest="command", required=True)
    sub.add_parser("mark", help="Print the last committed log_entry ID")
    verify = sub.add_parser("verify", help="Verify one isolated measurement window")
    verify.add_argument("--low", type=int, required=True, help="ID immediately before the run (exclusive)")
    verify.add_argument("--high", type=int, required=True, help="ID after the final client response (inclusive)")
    verify.add_argument("--requests", type=Path, required=True, help="Client request JSON lines")
    verify.add_argument("--scenario")
    verify.add_argument("--variant")
    verify.add_argument("--round", type=int)
    verify.add_argument("--wait", type=float, default=15.0, help="Seconds to allow pending settlements")
    args = parser.parse_args()
    if args.command == "mark":
        print(mark())
        return 0
    if not 0 <= args.low <= args.high or args.wait < 0:
        parser.error("Invalid bounds or wait time")
    count, failed_clients, expected = expected_rows(args.requests, args.scenario, args.variant, args.round)
    deadline = time.monotonic() + args.wait
    while True:
        result = compare(expected, ledger(args.low, args.high))
        if result["unsettled_rows"] == 0 or time.monotonic() >= deadline:
            break
        time.sleep(0.1)
    result["pass"] = result["pass"] and failed_clients == 0
    print(
        json.dumps(
            dict(
                low_exclusive=args.low,
                high_inclusive=args.high,
                client_requests=count,
                failed_client_checks=failed_clients,
                scenario=args.scenario,
                variant=args.variant,
                round=args.round,
                **result,
            )
        )
    )
    return 0 if result["pass"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
