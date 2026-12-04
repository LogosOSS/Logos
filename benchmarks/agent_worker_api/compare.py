"""Compare the Core worker API on the same fixtures, alternating order across rounds."""

import argparse
import json
import os
import statistics
import subprocess
import uuid
from pathlib import Path

DIRECTORY = Path(__file__).resolve().parent


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--baseline", required=True, help="Pre-migration Python Agent image")
    parser.add_argument("--candidate", required=True, help="Native Agent Core image")
    parser.add_argument(
        "--scenarios",
        nargs="+",
        choices=(
            "grant",
            "local",
            "cloud",
            "heartbeat",
            "events",
            "sessions",
            "write_replay",
            "capacity",
            "controls",
            "triggers",
        ),
        default=("grant", "local", "cloud"),
    )
    parser.add_argument(
        "--pinned", action="store_true", help="Run the API on core 2, Postgres on 3-4 and the client on 5"
    )
    parser.add_argument("--delayed-acks", action="store_true", help="Leave Nagle enabled on the scheduler HTTP fixture")
    parser.add_argument("--per-client", type=int, default=64)
    parser.add_argument("--rounds", type=int, default=3)
    parser.add_argument("--output", type=Path, required=True)
    args = parser.parse_args()
    if args.per_client < 1:
        parser.error("--per-client must be positive")
    if args.rounds < 1:
        parser.error("--rounds must be positive")
    env = dict(os.environ, BASELINE_IMAGE=args.baseline, CANDIDATE_IMAGE=args.candidate)
    env["FIXTURE_TCP_NODELAY"] = "0" if args.delayed_acks else "1"
    compose = [
        "docker",
        "compose",
        "-p",
        f"agent-worker-api-{uuid.uuid4().hex[:12]}",
        "-f",
        str(DIRECTORY / "compose.yaml"),
    ]
    if args.pinned:
        compose.extend(["-f", str(DIRECTORY / "affinity.yaml")])
    results = []

    def run(*command, capture=False):
        return subprocess.run(
            [*compose, *command], check=True, env=env, text=True, stdout=subprocess.PIPE if capture else None
        ).stdout

    try:
        for index in range(args.rounds):
            order = ("baseline", "candidate") if index % 2 == 0 else ("candidate", "baseline")
            for arm in order:
                run("--profile", arm, "up", "-d", arm)
                try:
                    output = run(
                        "--profile",
                        "bench",
                        "run",
                        "--rm",
                        "-T",
                        "-e",
                        f"PER_CLIENT={args.per_client}",
                        "replay",
                        *args.scenarios,
                        capture=True,
                    )
                    for line in output.splitlines():
                        value = json.loads(line)
                        results.append({"round": index + 1, "arm": arm, **value})
                finally:
                    run("--profile", arm, "stop", arm)
    finally:
        run("--profile", "*", "down", "-v")
    medians = {}
    regressions = []
    for scenario in args.scenarios:
        arms = {}
        for arm in ("baseline", "candidate"):
            matches = [r for r in results if r["arm"] == arm and r["scenario"] == scenario]
            if len(matches) != args.rounds:
                raise RuntimeError(f"Missing measurements for {scenario} ({arm})")
            arms[arm] = {
                key: statistics.median(row[key] for row in matches) for key in ("p50_ms", "p95_ms", "p99_ms", "rps")
            }
        ref, now = arms["baseline"], arms["candidate"]
        for metric in ("p95_ms", "p99_ms"):
            if now[metric] > ref[metric] * 1.10 and now[metric] - ref[metric] > 1:
                regressions.append(f"{scenario} {metric}")
        if now["rps"] < ref["rps"] * 0.9:
            regressions.append(f"{scenario} throughput")
        medians[scenario] = arms
    result = {
        "baseline": args.baseline,
        "pinned": args.pinned,
        "fixture_tcp_nodelay": not args.delayed_acks,
        "per_client": args.per_client,
        "candidate": args.candidate,
        "rounds": results,
        "medians": medians,
        "regressions": regressions,
    }
    args.output.write_text(json.dumps(result, indent=2) + "\n")
    print(json.dumps(medians, indent=2))
    if regressions:
        raise SystemExit("Regressions: " + ", ".join(regressions))


if __name__ == "__main__":
    main()
