"""Contract of the compatibility entry point in the release image."""

import runpy
from pathlib import Path
from unittest.mock import patch

import pytest

COMMAND = Path(__file__).resolve().parents[3] / "compat" / "seed.py"


def invoke(*args):
    with patch("sys.argv", ["seed", *args]), patch("os.execv") as launch:
        runpy.run_path(str(COMMAND), run_name="__main__")
        return launch


def test_file_and_context_cannot_add_owner_options():
    invoke("--team-id", "12", "--context=--key-id=10", "--", "--team-id=11").assert_called_once_with(
        "/usr/local/bin/logos-orchestrator",
        ["logos-orchestrator", "seed-answers", "--team-id=12", "--context=--key-id=10", "--", "--team-id=11"],
    )


def test_stdin_and_positional_file_before_flags():
    for path in ([], ["answers.jsonl"]):
        launch = invoke(*path, "--context", "shop", "--key-id", "14")
        assert launch.call_args.args[1] == [
            "logos-orchestrator",
            "seed-answers",
            "--key-id=14",
            "--context=shop",
            "--",
            path[0] if path else "-",
        ]


@pytest.mark.parametrize("args", [["--team-id", "0"], ["--key-id", "1", "--team-id", "2"], ["--team", "1"]])
def test_invalid_or_ambiguous_owner_is_rejected(args):
    with pytest.raises(SystemExit) as exc:
        invoke("--context", "shop", *args)
    assert exc.value.code == 2
