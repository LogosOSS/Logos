"""Model/engine acceptance task using the release's real checkout, verifier and Git publication."""

import json
import os
import socket
import subprocess
import sys
import time
import uuid
from pathlib import Path
from urllib.request import Request, urlopen

ARTIFACTS = Path("/artifacts")


def agent():
    assert not Path("/var/run/docker.sock").exists()
    assert not any(
        name.startswith("DB_") or name in {"LOGOS_INTERNAL_SECRET", "LOGOS_AGENT_WORKER_KEY_FILE"}
        for name in os.environ
    )
    with (ARTIFACTS / "fixture-executions").open("a") as out:
        print(uuid.uuid4(), file=out)
    model = os.environ["ANTHROPIC_MODEL"]
    request = Request(
        os.environ["ANTHROPIC_BASE_URL"] + "/v1/messages",
        data=json.dumps(
            {
                "model": model,
                "max_tokens": 32,
                "messages": [{"role": "user", "content": "Reply with a short greeting."}],
            }
        ).encode(),
        headers={
            "Content-Type": "application/json",
            "Anthropic-Version": "2023-06-01",
            "Authorization": "Bearer " + os.environ["ANTHROPIC_AUTH_TOKEN"],
        },
    )
    with urlopen(request, timeout=180) as response:
        answer = json.load(response)
    if not answer or "error" in answer:
        raise RuntimeError("The fixture model call did not return an answer")
    message = json.dumps(answer, ensure_ascii=False)[:2000]
    (ARTIFACTS / "messages.json").write_text(
        json.dumps({"messages": [{"id": uuid.uuid4().hex, "actor": "main", "text": message}]})
    )
    Path("/workspace/repo/README.md").write_text("The remote worker received the model reply.\n")
    print("Remote model answered", flush=True)
    deadline = time.monotonic() + 900
    while not (ARTIFACTS / "allow-finish").exists():
        if time.monotonic() > deadline:
            raise RuntimeError("Timed out waiting for the restart check")
        time.sleep(1)
    (ARTIFACTS / "result.json").write_text(
        json.dumps(
            {
                "branch": os.getenv("LOGOS_SESSION_BRANCH", ""),
                "pr_url": None,
                "committed": False,
                "files_changed": 0,
                "tokens_in": 0,
                "tokens_out": 0,
                "cost_usd": 0.0,
                "error": None,
            }
        )
    )
    return 0


def main():
    phase = os.getenv("LOGOS_SESSION_PHASE", "agent")
    if phase == "agent":
        return agent()
    if phase in {"prepare", "snapshot", "finalize"}:
        if os.environ.get("LOGOS_REPO_URL") != "git://fixture-git/acceptance.git":
            raise RuntimeError("Smoke helpers require the disposable Git daemon")
        if os.environ.get("LOGOS_SESSION_OPEN_PR") == "1":
            raise RuntimeError("Smoke sessions publish only to the fixture Git daemon")
    if phase in {"snapshot", "finalize"}:
        os.environ["GITHUB_TOKEN"] = "fixture-only"
        if socket.gethostbyname("api.github.com") != socket.gethostbyname("fixture-git"):
            raise RuntimeError("The fixed token identity endpoint must resolve to the private fixture")
        os.environ["SSL_CERT_FILE"] = "/usr/local/share/worker-smoke/cert.pem"
    status = subprocess.run(["/usr/local/bin/logos-agent-workspace"], check=False).returncode
    if status or phase != "finalize":
        return status
    marker = ARTIFACTS / "fixture-finalizations"
    with marker.open("a") as out:
        print("finalizer returned after publication", file=out)
    if len(marker.read_text().splitlines()) == 1:
        # Docker has a successful Git push but the worker still awaits the
        # helper's exit. A crash here loses the ACK while preserving the tree.
        time.sleep(900)
    return 0


if __name__ == "__main__":
    sys.exit(main())
