"""Keep the module entry point for operators using the answer-cache importer."""

import argparse
import json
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
    # Keep user data out of argv and leave stdin available for the JSONL stream.
    os.environ["LOGOS_SEED_REQUEST"] = json.dumps(vars(args))
    os.execv("/usr/local/bin/logos-orchestrator", ["logos-orchestrator", "seed-answers", "--compat"])


if __name__ == "__main__":
    main()
