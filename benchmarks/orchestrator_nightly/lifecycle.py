"""Exercise the automatic maintenance loop from a persisted continuation through lane restoration."""

import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "orchestrator_native_protocols"))
from compare import main  # noqa: E402

if __name__ == "__main__":
    main(workload=HERE / "lifecycle_client.py")
