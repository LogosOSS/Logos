import argparse
import os
import sys
from types import SimpleNamespace
from unittest.mock import Mock

import pytest

from logos_worker_node import auto_serve


@pytest.fixture
def selection(monkeypatch):
    monkeypatch.setenv(auto_serve.SELECTOR, "auto")
    monkeypatch.setenv(auto_serve.REDIRECTS, "0")
    api = Mock()
    api.lookup_model_facts.return_value = SimpleNamespace(
        runner_type="generate",
        model_config=SimpleNamespace(is_multimodal_model=False),
        supports_multimodal_inputs=False,
        supports_transcription=False,
    )
    api.requires_rust.return_value = None
    api.python_only_feature.return_value = None
    api.outside_rollout_scope.return_value = None
    api.rust_dry_run.return_value = None
    return api


def serve_args(**overrides):
    return argparse.Namespace(
        **{
            "language_model_only": False,
            "allowed_media_domains": ["media.example.com"],
            "allowed_local_media_path": "",
            "revision": "fixture-revision",
            "tensor_parallel_size": 2,
            **overrides,
        }
    )


def test_text_model_dry_run_keeps_model_settings_and_protects_the_python_configuration(selection):
    original = serve_args()
    facts = selection.lookup_model_facts.return_value

    def dry_run(candidate, model_facts):
        assert model_facts is facts
        assert os.environ[auto_serve.REDIRECTS] == "1"
        assert candidate.allowed_media_domains == [auto_serve.DENY_DOMAIN]
        assert candidate.language_model_only
        assert candidate.revision == original.revision
        assert candidate.tensor_parallel_size == original.tensor_parallel_size

    selection.rust_dry_run.side_effect = dry_run
    server, _, candidate = auto_serve.select_serve_args(original, selection)
    assert server == "rust" and candidate is not original
    selection.lookup_model_facts.assert_called_once_with(original)
    selection.python_only_feature.assert_called_once_with(original, facts)
    selection.outside_rollout_scope.assert_called_once_with(original, facts)
    selection.rust_dry_run.assert_called_once_with(candidate, facts)
    assert not original.language_model_only and original.allowed_media_domains == ["media.example.com"]
    assert os.environ[auto_serve.REDIRECTS] == "0"


@pytest.mark.parametrize(
    "fact,value",
    [
        ("architecture", True),
        ("architecture", None),
        ("supports_multimodal_inputs", True),
        ("supports_transcription", True),
        ("runner_type", "pooling"),
    ],
)
def test_uses_architecture_even_if_cli_disables_media(selection, fact, value):
    original = serve_args(language_model_only=True, limit_mm_per_prompt={"image": 0, "video": 0, "audio": 0})
    facts = selection.lookup_model_facts.return_value
    if fact == "architecture":
        facts.model_config.is_multimodal_model = value
    else:
        setattr(facts, fact, value)
    server, _, candidate = auto_serve.select_serve_args(original, selection)
    assert server == "python" and candidate is original
    assert candidate.allowed_media_domains == ["media.example.com"]
    selection.rust_dry_run.assert_not_called()
    assert os.environ[auto_serve.REDIRECTS] == "0"


@pytest.mark.parametrize("stage", ["requires_rust", "python_only_feature", "outside_rollout_scope", "rust_dry_run"])
def test_upstream_rejection_preserves_python_policy_and_omits_raw_reason(selection, stage):
    getattr(selection, stage).return_value = "sensitive argument"
    original = serve_args(allowed_media_domains=None)
    server, reason, candidate = auto_serve.select_serve_args(original, selection)
    assert server == "python" and "sensitive" not in reason
    assert candidate is original and candidate.allowed_media_domains is None
    assert os.environ[auto_serve.REDIRECTS] == "0"


@pytest.mark.parametrize("stage", ["lookup_model_facts", "rust_dry_run"])
def test_failed_discovery_cannot_enable_remote_redirects(selection, stage):
    getattr(selection, stage).side_effect = RuntimeError("sensitive argument")
    original = serve_args()
    server, reason, candidate = auto_serve.select_serve_args(original, selection)
    assert server == "python" and candidate is original and "sensitive" not in reason
    assert os.environ[auto_serve.REDIRECTS] == "0"


def test_local_media_policy_preserved(selection):
    original = serve_args(allowed_local_media_path="/fixture")
    server, _, args = auto_serve.select_serve_args(original, selection)
    assert server == "python" and args is original
    selection.rust_dry_run.assert_not_called()


@pytest.mark.parametrize("mode,engine_error", [("serve", False), ("serve", True), ("preflight", False)])
@pytest.mark.parametrize("server", ["rust", "python"])
def test_cli_validates_resolved_server_and_launches_only_in_serve_mode(
    monkeypatch, selection, capsys, mode, engine_error, server
):
    command = Mock()

    def subparser_init(subparsers):
        parser = subparsers.add_parser("serve")
        parser.add_argument("model_tag")
        parser.add_argument("--allowed-media-domains", nargs="+")
        parser.add_argument("--allowed-local-media-path", default="")
        parser.add_argument("--language-model-only", action="store_true")
        parser.add_argument("--revision")
        return parser

    command.subparser_init.side_effect = subparser_init
    validate = Mock()
    startup = Mock()
    logger = Mock()
    for path, obj in {
        "vllm.entrypoints.cli.serve": SimpleNamespace(ServeSubcommand=lambda: command, starts_headless=lambda _: False),
        "vllm.entrypoints.common.cli_args": SimpleNamespace(validate_parsed_serve_args=validate),
        "vllm.entrypoints.common.startup": SimpleNamespace(cli_env_setup=startup),
        "vllm.entrypoints.launchers": SimpleNamespace(frontend_selection=selection),
        "vllm.logger": SimpleNamespace(configure_logging_from_args=logger),
        "vllm.utils.argparse_utils": SimpleNamespace(FlexibleArgumentParser=argparse.ArgumentParser),
    }.items():
        monkeypatch.setitem(sys.modules, path, obj)

    if server == "python":
        selection.rust_dry_run.return_value = "sensitive"
    argv = [mode, "fixture/text", "--revision=fixed", "--allowed-media-domains", "one.example", "two.example"]
    if engine_error:
        command.cmd.side_effect = RuntimeError("engine failed")
        with pytest.raises(RuntimeError, match="engine failed"):
            auto_serve.main(argv)
    else:
        auto_serve.main(argv)
    startup.assert_called_once_with()
    logger.assert_called_once()
    validate.assert_called_once()
    args = validate.call_args.args[0]
    assert (args.model_tag, args.revision) == ("fixture/text", "fixed")
    assert args.allowed_media_domains == (
        [auto_serve.DENY_DOMAIN] if server == "rust" else ["one.example", "two.example"]
    )
    assert args.language_model_only == (server == "rust")
    assert os.environ[auto_serve.SELECTOR] == os.environ[auto_serve.REDIRECTS] == ("1" if server == "rust" else "0")
    captured = capsys.readouterr()
    assert server in captured.err and "sensitive" not in captured.err
    if mode == "preflight":
        command.cmd.assert_not_called()
        assert captured.out.strip() == server
    else:
        command.cmd.assert_called_once_with(args)


def test_rejects_unmanaged_arguments_and_environment_before_vllm_import(monkeypatch):
    with pytest.raises(SystemExit, match="usage"):
        auto_serve.main(["other"])
    monkeypatch.setenv(auto_serve.SELECTOR, "1")
    monkeypatch.setenv(auto_serve.REDIRECTS, "0")
    with pytest.raises(SystemExit, match="requires"):
        auto_serve.main(["serve", "fixture/text"])
