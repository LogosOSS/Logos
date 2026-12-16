"""Check operator, worker and administrator contracts against one disposable GPU node."""

import argparse
import json
import time
from pathlib import Path

import httpx
from client import ADMIN, MODEL, PROVIDER, wait_for_lane

NODE = "/logosdb/providers/logosnode/"
OPS = "/internal/logosnode/"
AUTH = {"Authorization": "Bearer warm-lane-replay"}
WORKER = {"shared_key": "migration-inference-fixture"}


def exercise(client):
    node = {"provider_id": PROVIDER}
    samples = []

    def post(path, body, expected=200):
        start = time.monotonic_ns()
        response = client.post(path, headers=AUTH if path.startswith("/internal/") else {}, json=body)
        samples.append([0, time.monotonic_ns() - start])
        if response.status_code != expected:
            raise ValueError((path, response.status_code, response.text[:300]))
        return response.json()

    assert client.post(OPS + "node_config/insights", json=node).status_code == 401
    info = post(OPS + "node_config/insights", {**node, "lane_model": MODEL})
    assert info["provider_id"] == PROVIDER and info["worker"]["online"]
    assert info["models"] and "gpus" in info
    for route in ("node_config/get", "node_settings/get"):
        current = post(OPS + route, node)
        assert current["provider_id"] == PROVIDER and current["revision"] >= 0
    assert "profiles" in post(NODE + "model-profiles", WORKER)
    assert "shared_profiles" in post(NODE + "calibration-sharing", ADMIN)
    post(NODE + "calibration-sharing", {"logos_key": "lg-e2e-developer-key"}, 403)
    post(NODE + "model-profiles/clear-unsupported", {**ADMIN, "model_name": "fixture/absent"}, 404)
    assert post(NODE + "model-profiles/reset", {**ADMIN, "model_names": ["fixture/absent"]})["reset"] in ([], None)
    for route in ("provider_status", "calibration_probe_logs", "compatibility_precheck", "maintenance/status"):
        response = client.get("/internal/" + route, headers=AUTH, params={"provider_id": PROVIDER, "model_name": MODEL})
        response.raise_for_status()
        assert isinstance(response.json(), dict)
        if route == "compatibility_precheck":
            assert response.json()["results"][0]["provider_id"] == PROVIDER

    post(OPS + "lanes/sleep", {**node, "lane_id": "absent"}, 404)
    post(OPS + "lanes/drain", {**node, "lane_id": "absent"}, 404)
    post(OPS + "lanes/add", {**node, "lane": {}}, 400)
    post(OPS + "lanes/load_status", {**node, "model": MODEL})
    post(OPS + "node_settings/replace", {**node, "settings": {"unknown": True}, "expected_revision": 0}, 400)
    post(OPS + "node_config/replace", {**node, "entries": [], "expected_revision": 1000000}, 409)

    maintenance = NODE + "node-maintenance/"
    lease = {**WORKER, "deployment_id": "fixture-lease"}
    post(maintenance + "status", {**lease, "shared_key": "invalid"}, 404)
    post(maintenance + "report", {**lease, "outcome": "invalid"}, 422)
    assert post(maintenance + "status", lease)["status"] == "no_lease"
    assert post(maintenance + "cordon", lease)["status"] == "granted"
    assert post(maintenance + "cordon", lease)["status"] == "granted"
    assert post(maintenance + "status", lease)["status"] == "leased"
    assert post(maintenance + "admin/status", ADMIN)["node_maintenance"]
    assert post(maintenance + "release", lease)["status"] == "released"
    assert post(maintenance + "release", lease)["status"] == "no_lease"
    assert post(maintenance + "status", lease)["status"] == "no_lease"
    return samples


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--orchestrator", required=True)
    parser.add_argument("--output", type=Path, required=True)
    for option in ("worker-host", "clients", "samples", "warmup", "blocks"):
        parser.add_argument("--" + option)
    args = parser.parse_args()
    with httpx.Client(base_url=args.orchestrator, timeout=60) as client:
        wait_for_lane(client, args.orchestrator)
        timings = exercise(client)
    result = {
        "samples_ns": {"operator": timings},
        "elapsed_ns": {"operator": sum(row[1] for row in timings)},
        "settled_requests": len(timings),
    }
    args.output.write_text(json.dumps(result) + "\n")
