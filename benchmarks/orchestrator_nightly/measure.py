"""Run the Java-facing nightly operator replay using the pinned controller/worker pairs."""

import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "orchestrator_native_protocols"))
from compare import main  # noqa: E402

if __name__ == "__main__":
    main(workload=HERE / "operator_client.py")
