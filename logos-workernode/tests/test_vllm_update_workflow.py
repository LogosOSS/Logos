"""Run the vLLM update decision with synthetic GitHub responses and no remote branch."""

import json
import os
import subprocess
from pathlib import Path

import pytest
import yaml

WORKFLOW = Path(__file__).resolve().parents[2] / ".github/workflows/logos_update-vllm.yml"
WHEEL = "vllm-0.35.0rc1.dev9%2Bgabc1234.pr42-cp38-abi3-linux.whl"
BUILD = "compare/abc1234...v0.36.0"
SQUASH = "compare/def5678...v0.36.0"
PATCH = "compare/aaa1111...v0.36.0"


@pytest.fixture
def upstream():
    return {
        BUILD: {"status": "diverged"},
        "commits/abc1234/pulls": [
            {
                "number": 17,
                "merged_at": "2026-01-02",
                "merge_commit_sha": "def5678",
                "base": {"repo": {"full_name": "vllm-project/vllm"}, "ref": "main"},
            }
        ],
        "pulls/17/commits?per_page=100": [{"sha": "abc1234" + "0" * 33}, {"sha": "b" * 40}],
        SQUASH: {"status": "ahead"},
        "pulls/42": {"merged_at": "2026-01-03", "merge_commit_sha": "aaa1111"},
        PATCH: {"status": "ahead"},
    }


def check_update(tmp_path, upstream):
    steps = yaml.safe_load(WORKFLOW.read_text())["jobs"]["update-vllm"]["steps"]
    check = next(step["run"] for step in steps if step.get("id") == "check")
    dockerfile = tmp_path / "Dockerfile"
    dockerfile.write_text(f'ARG VLLM_PIP_SPEC="vllm[audio] @ https://example.org/{WHEEL}"\n')
    output = tmp_path / "output"
    stubs = """
    gh() { jq -ce --arg path "${2#repos/vllm-project/vllm/}" '.[$path] // error($path)' <<< "$UPSTREAM"; }
    git() { return 2; }
    """
    subprocess.run(
        ["bash", "-e", "-c", stubs + check],
        env=dict(
            os.environ,
            DOCKERFILE=str(dockerfile),
            VERSION="0.36.0",
            BRANCH="logos/vllm-0.36.0",
            GITHUB_OUTPUT=str(output),
            UPSTREAM=json.dumps(upstream),
        ),
        check=True,
    )
    return output.read_text().strip()


def test_release_contains_squash_of_branch_build_and_carried_patch(tmp_path, upstream):
    assert check_update(tmp_path, upstream) == "needed=true"


@pytest.mark.parametrize("missing", ["merge", "membership", "squash", "patch"])
def test_wheel_is_kept_until_every_change_is_in_the_release(tmp_path, upstream, missing):
    if missing == "merge":
        upstream["commits/abc1234/pulls"][0]["merged_at"] = None
    elif missing == "membership":
        upstream["pulls/17/commits?per_page=100"] = [{"sha": "b" * 40}]
    elif missing == "squash":
        upstream[SQUASH] = {"status": "diverged"}
    else:
        upstream[PATCH] = {"status": "diverged", "commits": []}
    assert check_update(tmp_path, upstream) == "needed=false"


def test_direct_ancestor_and_cherry_picked_patch_need_no_build_pr(tmp_path, upstream):
    upstream[BUILD] = {"status": "ahead"}
    del upstream["commits/abc1234/pulls"]
    upstream[PATCH] = {"status": "diverged", "commits": [{"commit": {"message": "Fix (#42)"}}]}
    assert check_update(tmp_path, upstream) == "needed=true"


def test_failed_comparison_fails_the_run(tmp_path, upstream):
    del upstream[BUILD]
    with pytest.raises(subprocess.CalledProcessError):
        check_update(tmp_path, upstream)
    assert not (tmp_path / "output").exists()
