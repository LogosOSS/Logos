"""Compatibility entry point for installed worker Compose files."""

import os
import sys

if __name__ == "__main__":
    if sys.argv[1:] != ["--worker"]:
        raise SystemExit("usage: python -m app.egress_proxy --worker")
    os.execl("/usr/local/bin/logos-model-relay", "logos-model-relay", "egress")
