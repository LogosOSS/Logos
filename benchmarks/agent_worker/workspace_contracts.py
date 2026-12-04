"""Check Git publication, retry and isolation contracts on the native and original workspace commands."""

import json
import os
import pathlib
import shlex
import shutil
import subprocess
import sys

from workspace_replay import ARTIFACTS, BRANCH, CREDENTIAL, FIXTURE, REPO, STATE, git, prepare_peer

CHECKOUT = pathlib.Path("/workspace/repo")


def main(command):
    def execute(phase, expected=0, **extra):
        env = {
            **os.environ,
            "LOGOS_SESSION_PHASE": phase,
            "LOGOS_SESSION_BRANCH": BRANCH,
            "LOGOS_SESSION_TASK": "Write an offline fixture note.",
            "LOGOS_REPO_URL": REPO.as_uri(),
            "LOGOS_SESSION_REPOSITORY_BRANCH": "main",
            "PATH": str(FIXTURE) + os.pathsep + os.environ["PATH"],
            "HOME": "/workspace/.home",
            "LOGOS_ARTIFACT_DIR": str(ARTIFACTS),
            "LOGOS_STATE_DIR": str(STATE),
            "GIT_CONFIG_NOSYSTEM": "1",
            "GIT_CONFIG_GLOBAL": "/dev/null",
            "SSL_CERT_FILE": str(FIXTURE / "cert.pem"),
            **extra,
        }
        res = subprocess.run(
            [*command], env=env, stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=40, check=False
        )
        if res.returncode != expected:
            raise AssertionError((phase, res.stdout.decode(errors="replace")[-2000:]))
        return json.loads((ARTIFACTS / "result.json").read_text())

    ARTIFACTS.mkdir(parents=True)
    STATE.mkdir(parents=True)
    with prepare_peer():
        empty = execute("prepare", LOGOS_SESSION_NO_CHECKOUT="1")
        assert empty["checkout_sha"] == empty["checkout_comparison_sha"] and git("-C", CHECKOUT, "remote") == ""
        sha = git("--git-dir", REPO, "rev-parse", "main")
        pinned = execute("prepare", LOGOS_SESSION_ANALYSIS_TARGET_SHA=sha)
        assert pinned["checkout_sha"] == sha
        (CHECKOUT / "README.md").write_text("Local edit\n")
        params = {
            "GITHUB_TOKEN": CREDENTIAL,
            "LOGOS_SESSION_BRANCH_SHA": "",
            "LOGOS_SESSION_CHECKOUT_SHA": sha,
            "LOGOS_SESSION_COMPARISON_SHA": sha,
        }
        snap = execute("snapshot", **params)
        assert snap["candidate_paths"] == ["README.md"]
        bad = execute("snapshot", expected=1, **{**params, "GITHUB_TOKEN": "wrong-fixture-identity"})
        assert bad["error"]
        publish = {
            **params,
            "LOGOS_SESSION_VERIFIED_TREE": snap["candidate_tree"],
            "LOGOS_SESSION_VERIFICATION": "passed",
            "LOGOS_SESSION_PR_BASE_BRANCH": "main",
        }
        (CHECKOUT / "README.md").write_text("Other local edit\n")
        assert execute("finalize", expected=1, **publish)["error"]
        assert not git("--git-dir", REPO, "for-each-ref", "refs/heads/" + BRANCH)
        (CHECKOUT / "README.md").write_text("Local edit\n")
        git("--git-dir", REPO, "update-ref", "refs/heads/" + BRANCH, sha)
        assert execute("finalize", expected=1, **publish)["error"]
        git("--git-dir", REPO, "update-ref", "-d", "refs/heads/" + BRANCH)
        finished = execute("finalize", **publish)
        retry = execute("finalize", **publish)
        assert finished["pushed_sha"] == retry["pushed_sha"] and not retry["committed"]
        assert git("--git-dir", REPO, "rev-parse", BRANCH + "^") == sha
        git("--git-dir", REPO, "update-ref", "-d", "refs/heads/" + BRANCH)
        checkout = execute("prepare")
        assert checkout["checkout_sha"] == sha
        folder = CHECKOUT / ".github/workflows"
        folder.mkdir(parents=True)
        (folder / "checks.yml").write_text("# file-path guard fixture; no code\n")
        staged = execute("snapshot", **params)
        denied = execute("finalize", expected=1, **{**publish, "LOGOS_SESSION_VERIFIED_TREE": staged["candidate_tree"]})
        assert denied["error"] and not git("--git-dir", REPO, "for-each-ref", "refs/heads/" + BRANCH)
        shutil.rmtree(folder.parent)
        no_token = execute("finalize")
        assert no_token["committed"] is False
        return {
            "passed": True,
            "checks": [
                "empty checkout",
                "pinned checkout",
                "account check",
                "verified tree",
                "branch lease",
                "published parent",
                "finalizer replay",
                "workflow guard",
                "no-token mode",
            ],
        }


if __name__ == "__main__":
    print(json.dumps(main(shlex.split(sys.argv[1]))))
