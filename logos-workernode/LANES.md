# Lane Guide

Each lane is one model-serving process.

## Lane shape
```yaml
lanes:
  - lane_id: qwen3-8b-v1
    model: Qwen/Qwen3-8B
    context_length: 8192
    gpu_devices: "0"
    vllm_config:
      tensor_parallel_size: 1
      gpu_memory_utilization: 0.9
      enable_prefix_caching: true
      enable_sleep_mode: true
```

Notes:
- Every lane runs vLLM. The `vllm` lane field defaults to `true`; explicitly setting it to `false` is rejected (the Ollama engine was removed).
- vLLM lanes use continuous batching, so runtime status reports `num_parallel: 0` until the worker parses the lane's startup log.
- The saved lane config `num_parallel` is still used by Logos as a scheduling-capacity hint.
- Every lane requires a working `nvidia-smi`. If it is unavailable, worker startup and lane apply/reconfigure fail immediately.
- Derived-device mode is not accepted.

## Runtime states
- `cold`: process exists but the model is not warm
- `starting`: process spawn or preload in progress
- `loaded`: warm and idle
- `running`: serving at least one request
- `sleeping`: vLLM sleep mode engaged
- `stopped`: process not running
- `error`: unhealthy lane

## Local admin API
- `GET /health`
- `GET /admin/runtime`
- `GET /admin/lanes`
- `GET /admin/lanes/events`
- `GET /admin/lanes/{lane_id}`
- `POST /admin/lanes/apply`
- `PATCH /admin/lanes/{lane_id}`
- `POST /admin/lanes/{lane_id}/sleep`
- `POST /admin/lanes/{lane_id}/wake`
- `DELETE /admin/lanes/{lane_id}`

## Apply lanes
```bash
curl -X POST http://localhost:8444/admin/lanes/apply \
  -H 'Authorization: Bearer <worker_api_key>' \
  -H 'Content-Type: application/json' \
  -d '{"lanes":[{"lane_id":"qwen3-8b-v1","model":"Qwen/Qwen3-8B","vllm":true}]}'
```

## Sleep and wake
Only vLLM lanes with `vllm_config.enable_sleep_mode=true` support sleep.

Sleep requests take a JSON body:
```bash
curl -X POST http://localhost:8444/admin/lanes/qwen3-8b-v1/sleep \
  -H 'Authorization: Bearer <worker_api_key>' \
  -H 'Content-Type: application/json' \
  -d '{"level":1,"mode":"wait"}'
```

### Automatic sleep/wake (Capacity Planner)

When `LOGOS_CAPACITY_PLANNER_ENABLED=true` (default) on the Logos server, sleep and wake are managed automatically:

| Idle duration | Action | Scope |
|--------------|--------|-------|
| 30 min (`LOGOS_IDLE_SLEEP_L1_S`, default 1800 s) | Sleep level 1 | vLLM lanes with sleep mode enabled |
| 24 h in L1 sleep (effectively off) | Sleep level 2 | vLLM lanes already at level 1 |

If another model needs the VRAM, the planner sleeps or stops an idle lane at once, without these timers.

Lanes are woken automatically when demand is detected (exponential-decay demand score >= 1.0). New lanes can also be loaded preemptively when demand score >= 2.0, subject to the worker's VRAM and host RAM budgets.

When copies of a model have already slept, the idle timer keeps the last copy that has never slept awake. A wake can leave substantial allocations in host RAM. The Linux worker requires a current host memory reading before each sleep transfer and each additional lane launch, even for a different model. Overlapping sleep requests wait for the previous transfer to finish.

If **Sleep** would exceed the host RAM budget, the request fails and the lane stays awake. Use **Unload** to free the GPU or **Drain** to let active requests finish first. Drain and automatic reclaim can unload a removable lane when sleeping it would exceed the budget.

For vLLM lanes, the planner also auto-tunes `gpu_memory_utilization`:
- Increases by 0.05 when KV cache usage > 85%
- Decreases by 0.05 when KV cache usage < 40% and another model needs VRAM

## Model profiles

CUDA calibration measures the warmed vLLM process before testing sleep. Each successful tensor-parallel size has its own entry in `calibrations_by_tp`. Memory values below are in MiB for the whole lane.

| Field | What it measures |
|---|---|
| `base_residency_mb` | Calibrated VRAM including the KV cache used by the probe |
| `loaded_vram_mb` | Observed VRAM while awake |
| `sleeping_residual_mb` | VRAM retained during sleep |
| `host_ram_mb` | Awake host RAM across the process tree, using proportional set size (PSS) when available and resident set size (RSS) as a fallback |

The worker keeps the highest awake host RAM it observes locally. Other workers can reuse the probe readings independently of that local history. The first probe uses the size of known host-resident checkpoint shards when available. Before each launch, the worker checks the known requirement against Linux `MemAvailable` after any tmpfs copy. Insufficient RAM defers the probe. A missing measurement or unavailable memory counters leave the probe eligible.

The orchestrator checks host RAM separately from VRAM before starting a new lane. It reserves host RAM for concurrent starts and leaves a safety margin. Running lanes already reduce `MemAvailable`. On Metal, the existing unified memory budget covers both uses.

Logos stores profiles in `model_profiles` and calibration snapshots in `model_calibrations`. Workers fetch their profiles at startup and send updates in their runtime status. Older CUDA profiles remain usable until the next calibration window refreshes them.

Example profiles as the worker reports them:
```yaml
model_profiles:
  Qwen/Qwen2.5-1.5B-Instruct:
    loaded_vram_mb: 2048.5
    sleeping_residual_mb: 256.0
    disk_size_bytes: 1629516544
    base_residency_mb: 1700.0
    measurement_count: 12
  meta-llama/Llama-3.1-8B-Instruct:
    loaded_vram_mb: 4812.3
    base_residency_mb: 4300.0
    kv_budget_mb: 512.0
    measurement_count: 3
```
