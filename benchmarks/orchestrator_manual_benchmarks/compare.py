"""Compare the manual benchmark lifecycle over the live worker WebSocket and PostgreSQL."""

import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE.parent / "orchestrator_native_protocols"))
from compare import main  # noqa: E402

if __name__ == "__main__":
    main(workload=HERE / "manual_client.py")
