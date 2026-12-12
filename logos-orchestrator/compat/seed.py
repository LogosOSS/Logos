"""Forward the former answer-cache seed command to the release binary."""

import os
import sys

if __name__ == "__main__":
    os.execv("/usr/local/bin/logos-orchestrator", ["logos-orchestrator", "seed-answers", *sys.argv[1:]])
