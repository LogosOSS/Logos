---
title: Operations and Troubleshooting
---

# Operations and Troubleshooting

To read the service logs, use these commands:

```bash
docker compose --env-file .env logs -f logos-orchestrator
docker compose --env-file .env logs -f logos-webservice
```

The UI, the Swagger API, and the completion API use the same HTTPS endpoint.
A `404` from `GET /v1` is normal. Use `/docs` for Swagger. If browser POST or
WebSocket requests fail but GET requests work, check
`LOGOS_CORS_ALLOWED_ORIGINS`.

If a worker cannot connect, make sure of these items:

- `LOGOS_URL` uses `https://`.
- The shared key is the same as the key of the registered provider.
- The worker can resolve the name of the orchestrator and can reach it.

If a model fails, check the provider permissions and the available lanes.
Also check the runtime status of the worker. Use the Logos UI, or use the
`POST /logosdb/providers/logosnode/status` endpoint of the orchestrator (see
the worker node guide).

The capacity planner runs in the orchestrator every 30 s. It puts idle lanes
to sleep, wakes lanes when requests arrive, and tunes the vLLM GPU memory
utilization. It is on by default (`LOGOS_CAPACITY_PLANNER_ENABLED: "true"`).

The worker nodes measure the VRAM profile of each model when it is loaded and
when it sleeps. Logos stores the profiles in its database. It sends the
profiles to each worker when the worker starts. The workers keep no profiles
on disk and need no configuration for this.

Disable the capacity planner only to find the cause of a scheduling problem.
Set the variable in the `environment` of `logos-orchestrator`:

```yaml
LOGOS_CAPACITY_PLANNER_ENABLED: "false"
```

## Operating System and GPU Driver Upgrades on Worker Hosts

A worker host that uses the prebuilt NVIDIA kernel module packages of Ubuntu
(`linux-modules-nvidia-<branch>-open-<kernel>`) has no DKMS rebuild. Each
kernel needs its own module package. `apt-get upgrade` installs no new
packages, so it can install a new kernel without the module package for it.
After the next restart `nvidia-smi` fails, and the worker container does not
start:

```text
nvidia-container-cli: initialization error: nvml error: driver not loaded
```

Upgrade a worker host in this order:

1. Stop the worker, so that the lanes shut down cleanly:

   ```bash
   cd /opt/logos-workernode && sudo docker compose down
   ```

2. Upgrade with new packages allowed. Do not use `apt-get upgrade`:

   ```bash
   sudo apt-get update && sudo apt-get full-upgrade -y
   ```

3. Before the restart, make sure that the newest kernel has a module package:

   ```bash
   ls -1 /lib/modules/ | sort -V | tail -3
   dpkg -l | grep linux-modules-nvidia
   ```

   The newest kernel version in `/lib/modules` must also appear in an
   installed `linux-modules-nvidia-*` package. If it does not, install that
   package first and do not restart the host.

4. Restart the host, then check the driver on the host and in a container:

   ```bash
   nvidia-smi
   sudo docker run --rm --gpus all ubuntu:24.04 nvidia-smi -L
   ```

5. Start the worker and check that it connects:

   ```bash
   cd /opt/logos-workernode && sudo docker compose up -d
   sudo docker logs --tail 200 logos-workernode | grep BRIDGE
   ```

If a host restarted without the module package, repair it without another
restart, as long as no NVIDIA module is loaded:

```bash
sudo apt-get install -y linux-modules-nvidia-<branch>-open-$(uname -r)
sudo modprobe nvidia && sudo modprobe nvidia_uvm && sudo modprobe nvidia_modeset
nvidia-smi
```

### Driver Branch and CUDA Toolchain of vLLM

The driver branch sets the newest CUDA version that the host accepts. An
upgrade inside one branch does not change it. A vLLM build that was compiled
with a newer CUDA toolchain than the driver supports loads the model and then
fails with this error:

```text
CUDA error: the provided PTX was compiled with an unsupported toolchain.
```

vLLM builds up to 0.34 use the CUDA 13.0 toolchain, later builds use
CUDA 13.2. The 580 driver branch accepts CUDA 13.0 only; the 620 branch runs
the CUDA 13.2 builds. To change the branch, install the driver and the
module metapackage of the new branch together after step 2, then continue
with step 3:

```bash
sudo apt-get install -y nvidia-driver-620-open linux-modules-nvidia-620-open-generic
```

All workers pull the same worker image. Upgrade the driver on every worker
host before the image moves to a vLLM build that needs it.

The first start of a model after a host restart is slow: the page cache is
empty, and the kernels that vLLM compiles at startup are compiled again.

## Load answers for answer reuse

Answer reuse sends only answers that are in the answer cache. A new
installation has no stored answers. Load the answers for each reuse context
with the seed command:

1. Write a JSON Lines file with one question on each line. Each line has the
   fields `question`, `intent` and `answer`.
2. Find the owner of the API keys that send the requests. Use the team ID if
   the API keys are in a team. Use the API key ID if the API key is not in a
   team.
3. Run the command in the orchestrator container. Use the same `--context`
   value as the `logos-context` header of the requests.

```json
{"question": "Where is my package?", "intent": "track_order", "answer": "Track your package here: {{Order Tracking URL}}."}
```

```bash
docker exec -i logos-orchestrator python -m logos.answer_reuse.seed --team-id 3 --context shop-a < answers.jsonl
```

The command can also read a file that you name as the last argument. This file
must be in the working directory of the container. Send all other files on
stdin, as in the example.

For an API key without a team, use `--key-id` and the API key ID. If the API
key is in a team, the command stops with an error. The requests of that API
key use the answers of the team.

The command shows the number of stored answers. If the context has a question
already, the command does not store it again. Thus, you can load the same file
again. The orchestrator uses new answers after a maximum of 30 s.

Logos sends a stored answer only if the 3 most similar stored questions have
the same intent. Thus, load a minimum of 3 questions for each intent.
