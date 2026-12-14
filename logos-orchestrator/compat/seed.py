"""Keep the module entry point for operators using the answer-cache importer."""

import argparse
import os


def main():
    parser = argparse.ArgumentParser(allow_abbrev=False)
    owner = parser.add_mutually_exclusive_group(required=True)
    owner.add_argument("--team-id", type=int)
    owner.add_argument("--key-id", type=int)
    parser.add_argument("--context", required=True)
    parser.add_argument("file", nargs="?", default="-")
    args = parser.parse_args()
    if (args.team_id if args.team_id is not None else args.key_id) <= 0:
        parser.error("owner ID must be positive")
    selector = f"--team-id={args.team_id}" if args.team_id is not None else f"--key-id={args.key_id}"
    # Bind both strings to their options, including filenames that start with a dash.
    os.execv(
        "/usr/local/bin/logos-orchestrator",
        ["logos-orchestrator", "seed-answers", selector, f"--context={args.context}", f"--file={args.file}"],
    )


if __name__ == "__main__":
    main()
