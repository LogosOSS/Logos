"""Choose the vLLM HTTP server before a calibration probe starts its engine."""

import os
import sys
from argparse import Namespace
from copy import copy

SELECTOR = "VLLM_USE_RUST_FRONTEND"
REDIRECTS = "VLLM_MEDIA_URL_ALLOW_REDIRECTS"
DENY_DOMAIN = "logos-media-disabled.invalid"


def select_serve_args(args: Namespace, selection) -> tuple[str, str, Namespace]:
    """Return the server, a log-safe reason and the arguments for that server."""
    try:
        facts = selection.lookup_model_facts(args)
        # This is the model architecture, even when CLI limits disable all media.
        if facts.model_config.is_multimodal_model is not False or facts.supports_multimodal_inputs is not False:
            return "python", "multimodal or unknown architecture", args
        if facts.runner_type != "generate" or facts.supports_transcription is not False:
            return "python", "model requires another serving task", args
        if args.allowed_local_media_path:
            return "python", "local media configured", args
        if selection.requires_rust(args, facts) or selection.python_only_feature(args, facts):
            return "python", "configuration outside managed text serving", args
        if selection.outside_rollout_scope(args, facts):
            return "python", "configuration outside upstream Rust rollout", args

        rust_args = copy(args)
        rust_args.allowed_media_domains = [DENY_DOMAIN]
        rust_args.language_model_only = True
        # The Rust binary reads the redirect policy from its environment during its dry run.
        os.environ[REDIRECTS] = "1"
        try:
            unsupported = selection.rust_dry_run(rust_args, facts)
        finally:
            os.environ[REDIRECTS] = "0"
        if unsupported is not None:
            return "python", "Rust dry run rejected the configuration", args
        return "rust", "text generation and Rust dry run verified", rust_args
    except Exception:
        # Third-party model configs, a missing binary or a changed upstream API can fail discovery.
        # An exception message can contain the CLI arguments, including Hugging Face credentials.
        return "python", "model or Rust compatibility could not be verified", args


def main(argv=None):
    argv = sys.argv[1:] if argv is None else argv
    if not argv or argv[0] not in ("serve", "preflight"):
        raise SystemExit("usage: auto_serve {serve,preflight} MODEL [vLLM serve options]")
    if os.environ.get(SELECTOR) != "auto" or os.environ.get(REDIRECTS) != "0":
        raise SystemExit(f"managed automatic selection requires {SELECTOR}=auto and {REDIRECTS}=0")

    from vllm.entrypoints.cli.serve import ServeSubcommand, starts_headless
    from vllm.entrypoints.common.cli_args import validate_parsed_serve_args
    from vllm.entrypoints.common.startup import cli_env_setup
    from vllm.entrypoints.launchers import frontend_selection
    from vllm.logger import configure_logging_from_args
    from vllm.utils.argparse_utils import FlexibleArgumentParser

    cli_env_setup()
    parser = FlexibleArgumentParser(prog="vllm")
    serve = ServeSubcommand()
    serve.subparser_init(parser.add_subparsers(dest="subparser", required=True))
    args = parser.parse_args(["serve", *argv[1:]])
    configure_logging_from_args(args)
    if starts_headless(args):
        raise SystemExit("managed automatic selection requires an HTTP server")
    server, reason, args = select_serve_args(args, frontend_selection)
    os.environ[SELECTOR] = "1" if server == "rust" else "0"
    os.environ[REDIRECTS] = "1" if server == "rust" else "0"
    validate_parsed_serve_args(args)
    print(f"Logos vLLM server selection: {server} ({reason})", file=sys.stderr, flush=True)
    if argv[0] == "preflight":
        print(server, flush=True)
        return
    serve.cmd(args)


if __name__ == "__main__":
    main()
