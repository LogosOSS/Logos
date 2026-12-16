# AGENTS.md — logos-workernode

The Linux Docker image runs the Go control process in `control/`. It manages vLLM lanes, maintains the outbound WebSocket to Logos, reports runtime and device status, and calibrates model VRAM profiles. Python runs the vLLM engine, CUDA kernel warmup and individual vLLM measurements. The native macOS worker uses `logos_worker_node/`.

Sources of truth:

- `README.md` — overview, configuration split (`.env` credentials vs `config.yml` hardware — never mix them), chat templates.
- `LANES.md` — lane operations (vLLM lane lifecycle).
- `TESTING.md` — benchmark and runbook commands.
- `logos_worker_node/models.py` — exact request/response schemas (`admin_api.py` no longer exists; schemas live in `models.py` alone).

If any historical note conflicts with runtime behavior, follow the code and the docs above.

## Notes for agents

- The worker stores no model profiles. Logos' database is their only store: the worker fetches them at startup (`POST /logosdb/providers/logosnode/model-profiles`, before any lane starts — it waits while Logos is unreachable), Logos pushes central changes with the `sync_model_profiles` command, and every local change reaches Logos through the runtime status (`runtime.model_profiles`, keyed by `sync_revision`).
- Calibration keys (`profile_fingerprint.py`) tie a calibration to the hardware, vLLM version and config it was measured under; Logos marks a profile `calibration_stale` when the key changes, and the next calibration window re-measures it.
- Tests run through the shared `logos_test.yml` CI job together with the orchestrator suite; a change touching both needs both green.
- Run `go test -race ./...` in `control/` for the container implementation. CI also boots the release stage and runs the native worker against the NVIDIA and vLLM simulator. The tier-1 suite exercises the Python reference with the same simulated hardware. See [GPU-less test procedures](../e2e/AGENTS.md) and [the paired worker benchmark](../benchmarks/gpu_worker/README.md).
- **Host upgrades:** before an `apt` or GPU driver upgrade on a worker host, read [Operating System and GPU Driver Upgrades on Worker Hosts](../docs/admin/operations.md#operating-system-and-gpu-driver-upgrades-on-worker-hosts). The hosts use prebuilt NVIDIA kernel module packages without DKMS; a plain `apt-get upgrade` followed by a restart leaves the host without a GPU driver, and the driver branch limits which vLLM builds run.
- `requirements.txt` is only the input for the locks and is never installed directly. The vLLM image installs `requirements.lock`, the macOS worker and CI worker venvs `requirements-standalone.lock`, and the e2e suite `../e2e/requirements.lock` — always with `--no-deps --require-hashes`, so nothing is resolved at install time. After changing `requirements.txt`, `../e2e/pyproject.toml` or the `VLLM_PIP_SPEC` default in the `Dockerfile`, run `../scripts/lock-requirements.sh` and commit the locks; `logos_test.yml` fails on a stale lock.
