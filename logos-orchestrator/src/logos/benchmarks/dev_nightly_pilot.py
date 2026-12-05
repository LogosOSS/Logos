"""Install the synthetic coding conversations on the Dev nightly schedule."""

import argparse
import json
from copy import deepcopy
from pathlib import Path

from sqlalchemy import text

from logos.benchmarks import nightly_store, recent_requests, workloads
from logos.benchmarks.coding_quality import CURSOR, PARTS, PROMPTS
from logos.dbutils.dbmanager import DBManager

MODEL_NAME = "Qwen/Qwen2.5-Coder-14B-Instruct-AWQ"
WORKER_NAME = "Hochbruegge VM2"
PREVIOUS_WORKLOAD_IDS = {
    "c42aaea0ddc7f578082cf43683fca8bd61b0b259492ad0070a47064b75517671",
    "c8ae56bf8f9d348214a9a7e993aa085f7ed113db7aed4824c55052c5b8260529",
    "5fe0f1924cff8ac2d7c585af59c66e829da7229a6bc8a9bc5c17f1bfe6cf3a9c",
}
NAME = "Qwen coding pilot · 50 realistic coding conversations · v3"
WORKLOAD_PATH = Path(__file__).with_name("dev_coding_workload.json")


def build_workload(model_id, *, functional_checks=False):
    """Freeze supplied code, incident context and follow-ups without real production data."""
    requests = json.loads(WORKLOAD_PATH.read_text(encoding="utf-8"))
    if functional_checks:
        by_id = {entry["id"]: entry for entry in requests}
        for source_id, new_id, task in ((13, 51, CURSOR), (35, 52, PARTS)):
            followup = deepcopy(by_id[source_id]["body"])
            followup["messages"][-1] = {"role": "user", "content": PROMPTS[task]}
            followup["seed"] = new_id
            requests.append({"id": new_id, "body": followup})
    rows = [
        {
            "id": request["id"],
            "model_id": model_id,
            "model_name": MODEL_NAME,
            "privacy_level": "FULL",
            "result_status": "success",
            "input_payload": request["body"],
        }
        for request in requests
    ]
    name = "Qwen coding pilot · 50 conversations + 2 SQL checks · v4" if functional_checks else NAME
    return workloads.build_snapshot(rows, name, "synthetic")


def _pilot_query(db):
    return db.session.execute(
        text(
            "SELECT mp.id AS pair_id, m.id AS model_id FROM model_provider mp "
            "JOIN models m ON m.id = mp.model_id JOIN providers p ON p.id = mp.provider_id "
            "WHERE m.name = :model AND p.name = :worker"
        ),
        {"model": MODEL_NAME, "worker": WORKER_NAME},
    )


def install():
    if recent_requests.username():
        raise RuntimeError("The Dev pilot requires manually selected nightly requests")
    with DBManager() as db:
        target = _pilot_query(db).one()
    pair_id = target.pair_id
    snapshot = build_workload(target.model_id)
    schedule = nightly_store.status(pair_id)
    if not schedule["enabled"] or schedule["workload_id"] not in PREVIOUS_WORKLOAD_IDS | {snapshot["id"]}:
        raise RuntimeError("The expected enabled Dev pilot schedule has changed")
    with DBManager() as db:
        workloads.save_snapshot(db, snapshot)
        db.session.commit()
    stored = workloads.load(snapshot["id"], target.model_id)
    if schedule["workload_id"] != snapshot["id"]:
        schedule = nightly_store.set_enabled(
            pair_id, True, expected=True, workload_id=snapshot["id"], expected_workload_id=schedule["workload_id"]
        )
    else:
        schedule = nightly_store.status(pair_id)
    if not schedule["enabled"] or schedule["workload_id"] != stored["id"]:
        raise RuntimeError("The natural-output workload is not selected on the Dev schedule")
    print(
        f"Dev nightly pair {pair_id}: {stored['request_count']} requests with natural output lengths; "
        f"workload {stored['id']} ({schedule['status']})"
    )


def save_quality_workload(*, upgrade=False):
    """Register v4 in the dataset picker."""
    with DBManager() as db:
        if upgrade:
            target = _pilot_query(db).one_or_none()
            if target is None:
                print("Skipped Dev pilot upgrade. No matching Qwen model and Hochbruegge worker pair.")
                return
            model_id = target.model_id
        else:
            model_id = db.session.execute(
                text("SELECT id FROM models WHERE name=:model"), {"model": MODEL_NAME}
            ).scalar_one()
        snapshot = build_workload(model_id, functional_checks=True)
        workloads.save_snapshot(db, snapshot)
        db.session.commit()
    print(f"Saved {snapshot['name']} ({snapshot['id']}, {snapshot['request_count']} requests).")
    if upgrade:
        saved = workloads.load(snapshot["id"], model_id)
        _upgrade_pilot(target.pair_id, build_workload(model_id), saved)


def _upgrade_pilot(pair_id, v3, v4):
    before = after = nightly_store.status(pair_id)
    current = before["workload_id"]
    enabled = before["enabled"]
    if recent_requests.username():
        result = "Skipped. This deployment selects recent requests."
    elif current == v4["id"]:
        result = "Already selected."
    elif current != v3["id"]:
        result = "Skipped. The selected dataset differs from the frozen v3."
    else:
        try:
            after = nightly_store.set_enabled(
                pair_id, enabled, expected=enabled, workload_id=v4["id"], expected_workload_id=v3["id"]
            )
        except ValueError:
            after = nightly_store.status(pair_id)
            result = "Skipped. The schedule changed or is busy."
        else:
            result = (
                "Updated."
                if after["workload_id"] == v4["id"] and after["enabled"] == enabled
                else "The schedule changed after the update."
            )

    def selection(state):
        workload = state["workload_id"]
        versions = {v3["id"]: f"v3 ({v3['request_count']} requests)", v4["id"]: f"v4 ({v4['request_count']} requests)"}
        name = versions.get(workload, "other dataset" if workload else "no dataset")
        return f"{name}, enabled={state['enabled']}"

    print(f"Dev pilot pair {pair_id}. {result} Before: {selection(before)}. After: {selection(after)}.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--save-quality-workload", action="store_true", help=save_quality_workload.__doc__)
    mode.add_argument("--upgrade-quality-workload", action="store_true", help="Select v4 only for the frozen v3 pilot.")
    args = parser.parse_args()
    if args.save_quality_workload or args.upgrade_quality_workload:
        save_quality_workload(upgrade=args.upgrade_quality_workload)
    else:
        install()
