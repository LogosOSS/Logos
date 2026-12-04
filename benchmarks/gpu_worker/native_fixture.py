"""Initialize nodesim's virtual GPU and execute the candidate as PID 1."""

import os
from pathlib import Path

from harness.gpusim import state
from harness.gpusim.scenario import VllmScript
from harness.nodesim.entrypoint import build_scenario, write_config

# Present the simulated driver at the same mount point as the NVIDIA runtime.
driver = Path("/usr/bin/nvidia-smi")
if not driver.exists():
    driver.symlink_to("/app/harness/gpusim/bin/nvidia-smi")

state_file = Path(os.environ[state.STATE_ENV_VAR])
state_file.parent.mkdir(parents=True, exist_ok=True)
state.save(build_scenario().to_state(), state_file)
script = Path(os.environ["LOGOS_GPUSIM_VLLM_SCRIPT"])
VllmScript(ready_after_s=0.2).write(script)
write_config(Path(os.environ["LOGOS_WORKER_NODE_CONFIG"]))
os.execv("/bench-worker", ["/bench-worker"])
