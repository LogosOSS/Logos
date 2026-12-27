#!/usr/bin/env python3
"""Check that a request's workflow tag reaches the queue tier of its step.

Checks against a running Logos, local or deployed:

  mapping    One request per tag. The request log must name the step and the SLO the tag stands for, and the
             queue tier must follow it (ux-critical high, ux-high-prio normal, anything else low).
  headers    Both header spellings, the precedence between them, and tags that must be ignored (unsafe
             characters, wrong case, too long).
  isolation  A second team that reuses a tag gets its own step, never the tier of the first team's step.
  queue      A burst of background requests fills the model's slots; critical and high requests sent after it
             must be scheduled before the background requests that were already waiting.
  rank       Inside one tier the caller decides: a production key before a test key before a development key.
  team       Inside one tier and caller rank the team with the higher priority goes first (two teams).
  review     Needs the web service: changing the SLO of a step there changes the tier of the next request.

Seed the steps first: docs/seed/queue-test.sql creates qt-critical, qt-high, qt-background and qt-unconfirmed
for one team (and, with -v collide=1, a second team that reuses the tags). A model on a THIRD_PARTY_HARDWARE
provider is not reachable with the default privacy threshold. The queue and rank checks only show anything
when requests wait, so the model must have few free slots (see --background and --tokens).

  LOGOS_API_KEY=... LOGOS_TEAM_ID=50 scripts/slo-queue-check.py mapping headers queue

Environment:
  LOGOS_URL               orchestrator base URL                       (default http://localhost:18080)
  LOGOS_API_KEY           key of the team that owns the steps; its environment type should be test (required)
  LOGOS_TEAM_ID           that team's id, to find its rows in log_entry (required)
  LOGOS_MODEL             model to call                               (default mlx-community/Qwen3.8-27B-4bit)
  LOGOS_API_KEY_PRODUCTION, LOGOS_API_KEY_DEVELOPMENT
                          more keys of the same team, for `rank`
  LOGOS_API_KEY_TEAM_B, LOGOS_TEAM_ID_B
                          a key of the second team, for `isolation`
  LOGOS_WEB_URL, LOGOS_ADMIN_TOKEN
                          web service base URL (e.g. http://localhost:4200/api) and an admin bearer token, for
                          `review`; LOGOS_REVIEW_REC_ID is the pending call of qt-unconfirmed
  LOGOS_PSQL              command that runs SQL from stdin and prints unaligned rows
                          (default: docker exec -i logos-db psql -U postgres -d logosdb -tA -F '|')
"""

from __future__ import annotations

import json
import os
import re
import shlex
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from dataclasses import dataclass

URL = os.environ.get("LOGOS_URL", "http://localhost:18080").rstrip("/")
KEY = os.environ.get("LOGOS_API_KEY", "")
MODEL = os.environ.get("LOGOS_MODEL", "mlx-community/Qwen3.8-27B-4bit")
TEAM_ID = os.environ.get("LOGOS_TEAM_ID", "")
KEY_PRODUCTION = os.environ.get("LOGOS_API_KEY_PRODUCTION", "")
KEY_DEVELOPMENT = os.environ.get("LOGOS_API_KEY_DEVELOPMENT", "")
KEY_B = os.environ.get("LOGOS_API_KEY_TEAM_B", "")
TEAM_ID_B = os.environ.get("LOGOS_TEAM_ID_B", "")
WEB_URL = os.environ.get("LOGOS_WEB_URL", "").rstrip("/")
ADMIN_TOKEN = os.environ.get("LOGOS_ADMIN_TOKEN", "")
REVIEW_REC_ID = os.environ.get("LOGOS_REVIEW_REC_ID", "")
PSQL = shlex.split(os.environ.get("LOGOS_PSQL", "docker exec -i logos-db psql -U postgres -d logosdb -tA -F '|'"))

# tag -> (SLO the request log must carry, queue tier the scheduler must record)
MAPPING_CASES = [
    ("qt-critical", "ux-critical", "high"),
    ("qt-high", "ux-high-prio", "normal"),
    ("qt-background", "ux-background", "low"),
    ("qt-unconfirmed", None, "low"),  # step without a confirmed SLO: no attribution, background
    ("qt-does-not-exist", None, "low"),
    (None, None, "low"),  # no tag at all
]


@dataclass
class Row:
    id: int
    tag: str
    slo: str
    initial_priority: str
    wait_ms: float | None
    depth: int | None
    arrived: float
    forwarded: float | None
    status: str
    key_id: int | None


def sql(query: str) -> list[list[str]]:
    out = subprocess.run(PSQL, input=query, capture_output=True, text=True, check=True).stdout
    return [line.split("|") for line in out.splitlines() if line.strip()]


def quote(value: str) -> str:
    """A SQL string literal; psql reads input with standard_conforming_strings on."""
    return "'" + value.replace("'", "''") + "'"


def key_id(key: str) -> int:
    rows = sql(f"select id from api_keys where key_value = {quote(key)};")
    if not rows:
        raise SystemExit("An API key from the environment is not in api_keys; check the LOGOS_API_KEY_* values.")
    return int(rows[0][0])


def newest_id(team: str) -> int:
    return int(sql(f"select coalesce(max(id), 0) from log_entry where team_id = {int(team)};")[0][0])


def rows_after(before: int, team: str) -> list[Row]:
    query = f"""
        select id, coalesce(workflow_tag, ''), coalesce(request_slo, ''), coalesce(initial_priority, ''),
               coalesce(queue_wait_ms::text, ''), coalesce(queue_depth_at_enqueue::text, ''),
               extract(epoch from timestamp_request), coalesce(extract(epoch from timestamp_forwarding)::text, ''),
               coalesce(result_status::text, ''), coalesce(api_key_id::text, '')
        from log_entry where team_id = {int(team)} and id > {int(before)} order by id;
    """
    return [
        Row(
            int(r[0]),
            r[1],
            r[2],
            r[3],
            float(r[4]) if r[4] else None,
            int(r[5]) if r[5] else None,
            float(r[6]),
            float(r[7]) if r[7] else None,
            r[8],
            int(r[9]) if r[9] else None,
        )
        for r in sql(query)
    ]


def send(
    tag: str | None,
    max_tokens: int,
    prompt: str = "Count from 1 to 5.",
    *,
    key: str | None = None,
    headers: dict[str, str] | None = None,
) -> int:
    """POST one chat completion. `tag` sets X-Logos-Workflow-Tag; `headers` adds raw headers."""
    request_headers = {"Content-Type": "application/json", "Authorization": f"Bearer {key or KEY}"}
    if tag is not None:
        request_headers["X-Logos-Workflow-Tag"] = tag
    request_headers.update(headers or {})
    body = json.dumps(
        {"model": MODEL, "messages": [{"role": "user", "content": prompt}], "max_tokens": max_tokens}
    ).encode()
    request = urllib.request.Request(f"{URL}/v1/chat/completions", data=body, headers=request_headers, method="POST")
    try:
        with urllib.request.urlopen(request, timeout=900) as response:
            response.read()
            return response.status
    except urllib.error.HTTPError as err:
        return err.code
    except OSError:  # connection refused or dropped; the caller sees it as a missing log row
        return 0


def wait_for_rows(before: int, count: int, team: str, timeout_s: float = 60.0) -> list[Row]:
    """The log row is written behind the response; wait until `count` rows are complete."""
    deadline = time.time() + timeout_s
    rows: list[Row] = []
    while time.time() < deadline:
        rows = [r for r in rows_after(before, team) if r.status]
        if len(rows) >= count:
            return rows
        time.sleep(1)
    return rows


def one_request(tag: str | None, *, team: str | None = None, **kwargs) -> tuple[int, Row | None]:
    team = team or TEAM_ID
    before = newest_id(team)
    status = send(tag, 8, **kwargs)
    rows = wait_for_rows(before, 1, team)
    return status, (rows[0] if rows else None)


def report(ok: bool, label: str, detail: str) -> bool:
    print(f"  {'ok  ' if ok else 'FAIL'}  {label:<34} {detail}")
    return ok


def check_mapping() -> bool:
    print("== mapping: one request per tag")
    ok = True
    for tag, want_slo, want_tier in MAPPING_CASES:
        status, row = one_request(tag)
        if row is None:
            ok = report(False, str(tag), f"HTTP {status}, no log row") and ok
            continue
        good = (row.slo or None) == want_slo and row.initial_priority == want_tier and status == 200
        ok = (
            report(
                good,
                str(tag),
                f"HTTP {status} slo={row.slo or '-'} tier={row.initial_priority or '-'} "
                f"(want slo={want_slo or '-'}, tier={want_tier})",
            )
            and ok
        )
    return ok


def check_headers() -> bool:
    print("== headers: spellings, precedence and tags that must be ignored")
    cases = [
        # (label, tag for X-Logos-Workflow-Tag or None, extra headers, want slo, want tier)
        ("alternate header spelling", None, {"logos-workflow-tag": "qt-critical"}, "ux-critical", "high"),
        ("header name in other case", None, {"X-LOGOS-WORKFLOW-TAG": "qt-high"}, "ux-high-prio", "normal"),
        ("both spellings: X-Logos wins", "qt-high", {"logos-workflow-tag": "qt-critical"}, "ux-high-prio", "normal"),
        ("X-Logos unsafe: falls back", "qt critical!", {"logos-workflow-tag": "qt-critical"}, "ux-critical", "high"),
        ("surrounding blanks are trimmed", "  qt-critical  ", {}, "ux-critical", "high"),
        ("tag is case sensitive", "QT-CRITICAL", {}, None, "low"),
        ("tag with a space is ignored", "qt critical", {}, None, "low"),
        ("tag with a slash is ignored", "qt/critical", {}, None, "low"),
        ("tag longer than 128 is ignored", "q" * 129, {}, None, "low"),
        ("empty tag is ignored", "", {}, None, "low"),
    ]
    ok = True
    for label, tag, extra, want_slo, want_tier in cases:
        try:
            status, row = one_request(tag, headers=extra)
        except (ValueError, OSError) as err:  # a header the HTTP client itself refuses
            ok = report(False, label, f"request not sent: {err}") and ok
            continue
        if row is None:
            ok = report(False, label, f"HTTP {status}, no log row") and ok
            continue
        good = (row.slo or None) == want_slo and row.initial_priority == want_tier and status == 200
        ok = report(good, label, f"HTTP {status} slo={row.slo or '-'} tier={row.initial_priority or '-'}") and ok
    return ok


def check_isolation() -> bool:
    print("== isolation: a second team that reuses a tag gets its own step")
    if not (KEY_B and TEAM_ID_B):
        print("  skipped: set LOGOS_API_KEY_TEAM_B and LOGOS_TEAM_ID_B")
        return True
    ok = True
    # Team B confirmed qt-critical as ux-background (docs/seed/queue-test.sql -v collide=1).
    cases = [
        ("team B, qt-critical (its own: background)", "qt-critical", "ux-background", "low"),
        ("team B, qt-high (its own: high-prio)", "qt-high", "ux-high-prio", "normal"),
        ("team B, qt-unconfirmed", "qt-unconfirmed", None, "low"),
    ]
    for label, tag, want_slo, want_tier in cases:
        status, row = one_request(tag, team=TEAM_ID_B, key=KEY_B)
        if row is None:
            ok = report(False, label, f"HTTP {status}, no log row") and ok
            continue
        good = (row.slo or None) == want_slo and row.initial_priority == want_tier and status == 200
        ok = report(good, label, f"HTTP {status} slo={row.slo or '-'} tier={row.initial_priority or '-'}") and ok
    # The same tag from team A still resolves to team A's step.
    status, row = one_request("qt-critical")
    ok = (
        report(
            row is not None and row.slo == "ux-critical" and row.initial_priority == "high",
            "team A, qt-critical (still critical)",
            f"HTTP {status} slo={row.slo if row else '-'}",
        )
        and ok
    )
    return ok


def scheduled(row: Row) -> float:
    return row.forwarded if row.forwarded is not None else row.arrived


def burst(background: int, tokens: int, team: str) -> tuple[int, list[threading.Thread]]:
    """Start `background` background requests and return the log position before them."""
    before = newest_id(team)
    threads = [
        threading.Thread(target=send, args=("qt-background", tokens, "Write a long story.")) for _ in range(background)
    ]
    for t in threads:
        t.start()
        time.sleep(0.05)
    time.sleep(4)  # the burst has to be in the queue before the others arrive
    return before, threads


def check_queue(background: int, tokens: int) -> bool:
    print(f"== queue: {background} background requests, then critical and high")
    before, threads = burst(background, tokens, TEAM_ID)
    late = [("qt-critical", 32), ("qt-high", 32), ("qt-critical", 32), ("qt-high", 32)]
    late_threads = [threading.Thread(target=send, args=(tag, n)) for tag, n in late]
    for t in late_threads:
        t.start()
        time.sleep(0.05)
    for t in threads + late_threads:
        t.join()

    expected = background + len(late)
    rows = wait_for_rows(before, expected, TEAM_ID, timeout_s=120)
    if len(rows) < expected:
        return report(False, "all requests logged", f"only {len(rows)} of {expected}")

    waiting = [r for r in rows if r.slo == "ux-background" and (r.wait_ms or 0) > 500]
    if not waiting:
        print("  INCONCLUSIVE  no background request waited; raise --background or --tokens, or lower the slots")
        return True
    print(f"  max queue depth at enqueue: {max((r.depth or 0) for r in rows)}")
    for r in sorted(rows, key=scheduled):
        print(f"    {r.slo or '-':<14} tier={r.initial_priority or '-':<7} waited {r.wait_ms or 0:>9.0f} ms")
    ok = True
    for late_row in (r for r in rows if r.slo in ("ux-critical", "ux-high-prio")):
        overtaken = [b for b in waiting if b.arrived < late_row.arrived and scheduled(b) > late_row.arrived]
        if not overtaken:
            continue
        passed = all(scheduled(late_row) < scheduled(b) for b in overtaken)
        ok = report(passed, f"{late_row.slo} overtakes", f"{len(overtaken)} waiting background request(s)") and ok
    # Strict ordering between the tiers: every critical request is scheduled before every high one that
    # arrived with it (they were sent within a second of each other).
    critical = [r for r in rows if r.slo == "ux-critical"]
    high = [r for r in rows if r.slo == "ux-high-prio"]
    if critical and high:
        ok = (
            report(
                max(scheduled(r) for r in critical) <= min(scheduled(r) for r in high) + 0.5,
                "critical before high",
                "tiers are served in order",
            )
            and ok
        )
    return ok


def check_rank(background: int, tokens: int) -> bool:
    print("== rank: inside one tier production before test before development")
    if not (KEY_PRODUCTION and KEY_DEVELOPMENT):
        print("  skipped: set LOGOS_API_KEY_PRODUCTION and LOGOS_API_KEY_DEVELOPMENT")
        return True
    before, threads = burst(background, tokens, TEAM_ID)
    # Same tag, same tier. They arrive in the worst order: development first, production last.
    arrivals = [("development", KEY_DEVELOPMENT), ("test", KEY), ("production", KEY_PRODUCTION)]
    late_threads = []
    for _, key in arrivals:
        t = threading.Thread(target=send, args=("qt-high", 32), kwargs={"key": key})
        late_threads.append(t)
        t.start()
        time.sleep(0.6)
    for t in threads + late_threads:
        t.join()
    rows = wait_for_rows(before, background + 3, TEAM_ID, timeout_s=120)
    key_ids = {name: key_id(key) for name, key in arrivals}
    by_name = {
        name: next((r for r in rows if r.key_id == key_ids[name] and r.slo == "ux-high-prio"), None) for name in key_ids
    }
    if any(v is None for v in by_name.values()):
        return report(False, "rows found", f"{[n for n, v in by_name.items() if v is None]} missing")
    if not any((r.wait_ms or 0) > 500 for r in by_name.values()):
        print("  INCONCLUSIVE  none of the three waited; raise --background or --tokens, or lower the slots")
        return True
    for name in ("production", "test", "development"):
        r = by_name[name]
        print(f"    {name:<12} waited {r.wait_ms or 0:>9.0f} ms")
    order = sorted(by_name, key=lambda n: scheduled(by_name[n]))
    return report(order == ["production", "test", "development"], "scheduled order", " -> ".join(order))


def web(method: str, path: str, body: dict | None = None) -> tuple[int, dict]:
    request = urllib.request.Request(
        f"{WEB_URL}{path}",
        data=json.dumps(body).encode() if body is not None else None,
        method=method,
        headers={"Authorization": f"Bearer {ADMIN_TOKEN}", "Content-Type": "application/json"},
    )
    try:
        with urllib.request.urlopen(request, timeout=60) as response:
            return response.status, json.loads(response.read() or b"{}")
    except urllib.error.HTTPError as err:
        return err.code, {}


def check_review() -> bool:
    print("== review: changing the SLO in the web service changes the next request's tier")
    if not (WEB_URL and ADMIN_TOKEN and REVIEW_REC_ID):
        print("  skipped: set LOGOS_WEB_URL, LOGOS_ADMIN_TOKEN and LOGOS_REVIEW_REC_ID")
        return True
    base = f"/admin/teams/{int(TEAM_ID)}/recommendations/{int(REVIEW_REC_ID)}/review"
    # Start from the pending state of the seed, so a repeated run behaves like the first.
    sql(f"""
        update ai_workflow_steps set confirmed_slo = null
         where id = (select step_id from ai_llm_call_recommendations where id = {int(REVIEW_REC_ID)});
        update ai_llm_call_recommendations
           set review_status = 'pending', confirmed_slo = null, confirmed_objective_priority = null,
               reviewed_by = null, reviewed_at = null
         where id = {int(REVIEW_REC_ID)};
    """)
    ok = True
    steps = [
        ("before any review", None, None, "low"),
        ("accept (proposal ux-critical)", {"action": "accept"}, "ux-critical", "high"),
        ("override to ux-high-prio", {"action": "override", "confirmed_slo": "ux-high-prio"}, "ux-high-prio", "normal"),
        ("override to ux-background", {"action": "override", "confirmed_slo": "ux-background"}, "ux-background", "low"),
        ("back to ux-critical", {"action": "override", "confirmed_slo": "ux-critical"}, "ux-critical", "high"),
    ]
    for label, payload, want_slo, want_tier in steps:
        if payload is not None:
            status, _ = web("POST", base, payload)
            if status != 200:
                ok = report(False, label, f"review answered HTTP {status}") and ok
                continue
        status, row = one_request("qt-unconfirmed")
        if row is None:
            ok = report(False, label, f"HTTP {status}, no log row") and ok
            continue
        good = (row.slo or None) == want_slo and row.initial_priority == want_tier and status == 200
        ok = report(good, label, f"HTTP {status} slo={row.slo or '-'} tier={row.initial_priority or '-'}") and ok
    status, _ = web("POST", base, {"action": "reject"})
    ok = report(status == 400, "reject is refused", f"HTTP {status}") and ok
    print("  the step now stays at ux-critical; the next run resets it first")
    return ok


def check_team(background: int, tokens: int) -> bool:
    print("== team: inside one tier and caller rank the team with the higher priority goes first")
    if not (KEY_B and TEAM_ID_B):
        print("  skipped: set LOGOS_API_KEY_TEAM_B and LOGOS_TEAM_ID_B")
        return True
    ok = True
    original = {
        t: sql(f"select coalesce(priority::text, 'null') from teams where id = {int(t)};")[0][0]
        for t in (TEAM_ID, TEAM_ID_B)
    }
    if not all(re.fullmatch(r"null|-?\d+", value) for value in original.values()):
        raise SystemExit(f"Unexpected team priority {original}; refusing to write it back.")
    try:
        # Run twice with the priorities swapped, so the arrival order cannot explain the result.
        for high_team, low_team, high_key, low_key in (
            (TEAM_ID, TEAM_ID_B, KEY, KEY_B),
            (TEAM_ID_B, TEAM_ID, KEY_B, KEY),
        ):
            sql(f"update teams set priority = 9 where id = {int(high_team)};")
            sql(f"update teams set priority = 1 where id = {int(low_team)};")
            time.sleep(1)
            before, threads = burst(background, tokens, TEAM_ID)
            before_other = newest_id(TEAM_ID_B)
            # The low-priority team arrives first, the high-priority team last; same tag, same tier, same key type.
            late_threads = []
            for key in (low_key, high_key):
                t = threading.Thread(target=send, args=("qt-high", 32), kwargs={"key": key})
                late_threads.append(t)
                t.start()
                time.sleep(0.6)
            for t in threads + late_threads:
                t.join()
            rows_a = wait_for_rows(before, background + 1, TEAM_ID, timeout_s=120)
            rows_b = wait_for_rows(before_other, 1, TEAM_ID_B, timeout_s=120)
            first = next((r for r in (rows_a if str(low_team) == TEAM_ID else rows_b) if r.tag == "qt-high"), None)
            second = next((r for r in (rows_a if str(high_team) == TEAM_ID else rows_b) if r.tag == "qt-high"), None)
            if first is None or second is None:
                ok = report(False, f"team {high_team} (9) vs team {low_team} (1)", "a request was not logged") and ok
                continue
            print(
                f"    team {low_team} (1): waited {first.wait_ms or 0:>8.0f} ms   "
                f"team {high_team} (9): waited {second.wait_ms or 0:>8.0f} ms"
            )
            if (first.wait_ms or 0) < 500 and (second.wait_ms or 0) < 500:
                print("  INCONCLUSIVE  neither request waited; raise --background or --tokens, or lower the slots")
                continue
            ok = (
                report(
                    scheduled(second) < scheduled(first),
                    f"team {high_team} (9) before team {low_team} (1)",
                    "although it arrived later",
                )
                and ok
            )
    finally:
        for t, value in original.items():
            sql(f"update teams set priority = {value} where id = {int(t)};")
    return ok


def main(argv: list[str]) -> int:
    if not KEY or not TEAM_ID:
        print("Set LOGOS_API_KEY and LOGOS_TEAM_ID (see the header of this script).", file=sys.stderr)
        return 2
    names = ("mapping", "headers", "isolation", "queue", "rank", "team", "review")
    checks = [a for a in argv if a in names] or list(names)
    background = int(next((a.split("=")[1] for a in argv if a.startswith("--background=")), "10"))
    tokens = int(next((a.split("=")[1] for a in argv if a.startswith("--tokens=")), "300"))
    runners = {
        "mapping": check_mapping,
        "headers": check_headers,
        "isolation": check_isolation,
        "queue": lambda: check_queue(background, tokens),
        "rank": lambda: check_rank(background, tokens),
        "team": lambda: check_team(background, tokens),
        "review": check_review,
    }
    results = [runners[name]() for name in checks]
    print("PASS" if all(results) else "FAIL")
    return 0 if all(results) else 1


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
