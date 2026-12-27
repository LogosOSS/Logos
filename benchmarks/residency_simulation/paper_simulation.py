"""Virtual-time, open-loop harness for the archived two-node capacity planner."""

from __future__ import annotations

import csv
import heapq
import itertools
import math
import statistics
from collections import Counter, deque
from dataclasses import dataclass, field
from pathlib import Path
from types import SimpleNamespace

from e2e.harness.paper_workload import PAPER_CONTEXT

GPU_MB = 49_152
DEADLINE = 3600.0


def warmup(path: Path):
    """Last complete snapshots *before* measured traffic, reduced to anonymous placements."""
    snapshots = {}
    with path.open(newline="") as source:
        for row in csv.DictReader(source):
            offset = float(row["t_offset_s"])
            if offset >= 0:
                break
            if offset < -3:
                continue
            node = int(row["provider_id"])
            if node not in snapshots or snapshots[node][0] < offset:
                snapshots[node] = (offset, [])
            state = row["runtime_state"]
            if state not in {"sleeping", "running", "loaded"}:
                raise ValueError(f"Unexpected warmup state {state}")
            devices = tuple(map(int, row["gpu_devices"].split(",")))
            snapshots[node][1].append((row["model"], devices, state != "sleeping"))
    if len(snapshots) != 2:
        raise ValueError("Missing pre-traffic worker snapshots")
    return [snapshots[node][1] for node in sorted(snapshots)]


@dataclass
class Lane:
    node: int
    model: str
    devices: tuple[int, ...]
    config: dict
    awake: bool = False
    draining: bool = False
    active: list = field(default_factory=list)
    parked: deque = field(default_factory=deque)
    recent: deque = field(default_factory=lambda: deque(maxlen=32))
    last_activity: float | None = None
    lane_id: str = ""
    forwarded: int = 0
    last_step: float = 0.0
    revision: int = 0

    @property
    def memory(self):
        return self.config["loaded_vram_mb" if self.awake else "sleeping_residual_mb"]

    @property
    def parallel(self):
        return max(1, self.config["kv_tokens"] // PAPER_CONTEXT[self.model])

    @property
    def usage(self):
        return sum(job["prompt_tokens"] + job["output_tokens"] - job["remaining"] for job in self.active)

    def decode_step(self):
        n = len(self.active)
        return self.config["decode_s"][0 if n <= 1 else 1 if n <= 4 else 2 if n <= 16 else 3]

    def advance(self, now):
        """Integrate the shared decode rate between changes in batch membership."""
        step = self.decode_step()
        for job in self.active:
            dt = max(0, now - max(self.last_step, job["ready"]))
            job["remaining"] = max(0.0, job["remaining"] - dt / step)
        self.last_step = now
        if self.usage > self.config["kv_tokens"] + 1e-5:
            raise RuntimeError("KV overcommit")


class Simulation:
    """Expose simulated telemetry and execute the historical planner's validated actions."""

    def __init__(self, runtime, profile, policy, initial, *, report_s=0.1, sleep_s=1.0):
        self.runtime = runtime
        if not (0 < report_s < math.inf and 0 < sleep_s < math.inf):
            raise ValueError("Invalid worker timing")
        if policy not in runtime.planner.RESIDENCY_POLICIES:
            raise ValueError("Invalid policy")
        self.policy = policy
        self.report_s = report_s
        self.sleep_s = sleep_s
        self.now = 10_000.0
        self.events = []
        self.sequence = itertools.count()
        self.reporting = set()
        self.pending = {model: deque() for model in PAPER_CONTEXT}
        self.queue_manager = self
        self.lanes = {}
        self.profiles = {}
        self.config = profile["models"]
        self.counts = Counter()
        self.planning = False
        self.hinted = False
        self.tick_at = math.inf
        self.command_queue = deque()
        for model in PAPER_CONTEXT:
            config = profile["models"][model]
            fields = {k: v for k, v in config.items() if k in runtime.models.ModelProfile.__dataclass_fields__}
            self.profiles[model] = runtime.models.ModelProfile(
                model_name=model,
                engine="vllm",
                base_residency_mb=config["loaded_vram_mb"],
                residency_source="calibrated",
                **fields,
            )
        for node, lanes in zip(self.provider_ids(), initial, strict=True):
            for i, (model, devices, awake) in enumerate(lanes):
                cfg = self.config[model]
                if (
                    len(devices) != cfg["tensor_parallel_size"]
                    or not set(devices) <= {0, 1}
                    or len(set(devices)) != len(devices)
                ):
                    raise ValueError("Inconsistent warmup topology")
                lane_id = f"warm-{i}"
                self.lanes[node, lane_id] = Lane(node, model, devices, cfg, awake, lane_id=lane_id)
            if min(self.free(node)) < 0:
                raise ValueError("Infeasible pre-traffic placement")

        if set(self.profiles) != {lane.model for lane in self.lanes.values()}:
            raise ValueError("Incomplete initial fleet")
        # The runtime is isolated to one serial simulation per process.
        clock = SimpleNamespace(time=lambda: self.now, monotonic=lambda: self.now)
        runtime.planner.time = runtime.demand.time = clock
        self.demand = runtime.demand.DemandTracker()
        planner = runtime.planner.CapacityPlanner(self, self, self.demand)
        planner._residency_policy = policy
        planner.IDLE_SLEEP_L1 = 60.0
        planner._execute_action_with_confirmation = self._enqueue
        planner._start_demand_drain = self._drain
        planner._log_cluster_summary = planner._log_action_plan = planner._refresh_engine_cache_metrics = (
            lambda *_: None
        )
        self.planner = planner
        self.tick(self.now + planner._cycle_seconds)

    def provider_ids(self):
        return (1, 2)

    def get_provider_name(self, node):
        return f"node-{node}"

    def has_received_first_status(self, node):
        return True

    def is_calibrating(self, node):
        return False

    def get_worker_capabilities(self, node):
        return self.profiles.keys()

    def get_model_profiles(self, node):
        return self.profiles

    def get_model_last_activity(self, node, model):
        return max(
            (
                lane.last_activity
                for lane in self.lanes.values()
                if lane.node == node and lane.model == model and lane.last_activity is not None
            ),
            default=None,
        )

    def get_inflight_request_count_by_model_name(self, model, node):
        return sum(
            len(lane.active) + len(lane.parked)
            for lane in self.lanes.values()
            if lane.node == node and lane.model == model
        )

    def get_scheduler_queue_depth_by_model_name(self, model, node):
        return len(self.pending[model])

    def get_total_depth_by_provider(self, node):
        return sum(map(len, self.pending.values()))

    def get_oldest_queued_at_by_model_name(self, model, node):
        queue = self.pending[model]
        return queue[0]["sent"] if queue else None

    def has_cold_queued_entries_by_model_name(self, model, node):
        return any(job["cold"] for job in self.pending[model])

    def free(self, node):
        free = [GPU_MB, GPU_MB]
        for lane in self.lanes.values():
            if lane.node != node:
                continue
            for device in lane.devices:
                free[device] -= lane.memory / len(lane.devices)
        return free

    def get_capacity_info(self, node):
        loaded = [lane.model for lane in self.lanes.values() if lane.node == node and lane.awake]
        return self.runtime.models.WorkerCapacity(sum(self.free(node)), 2 * GPU_MB, loaded)

    def peek_runtime_snapshot(self, node):
        devices = [
            {"device_id": i, "memory_total_mb": GPU_MB, "memory_free_mb": v, "memory_used_mb": GPU_MB - v}
            for i, v in enumerate(self.free(node))
        ]
        return {"runtime": {"devices": {"devices": devices}}}

    def signal(self, lane):
        n = len(lane.active)
        return self.runtime.models.LaneSchedulerSignals(
            lane_id=lane.lane_id,
            model_name=lane.model,
            runtime_state="running" if n else "loaded" if lane.awake else "sleeping",
            sleep_state="awake" if lane.awake else "sleeping",
            active_requests=n + len(lane.parked),
            requests_running=n,
            queue_waiting=len(lane.parked),
            gpu_cache_usage_percent=100 * lane.usage / lane.config["kv_tokens"],
            ttft_p95_seconds=0,
            e2e_latency_p50_seconds=statistics.median(lane.recent) if lane.recent else 0,
            effective_vram_mb=lane.memory,
            num_parallel=lane.parallel,
            tensor_parallel_size=len(lane.devices),
            gpu_devices=",".join(map(str, lane.devices)),
        )

    def get_all_provider_lane_signals(self, node):
        return [self.signal(lane) for lane in self.lanes.values() if lane.node == node]

    def at(self, when, callback, *args):
        heapq.heappush(self.events, (when, next(self.sequence), callback, args))

    def tick(self, when):
        if self.planning:
            self.hinted = True
        elif when < self.tick_at:
            self.tick_at = when
            self.at(when, self._plan)

    async def _enqueue(self, action):
        self.command_queue.append(action)

    def _plan(self):
        if self.now != self.tick_at:
            return
        self.tick_at = math.inf
        self.planning = True
        self.counts["cycles"] += 1
        self.planner._cycle_count += 1
        for lane in self.lanes.values():
            lane.advance(self.now)
        # All planner I/O is redirected to synchronous snapshots and a command
        # FIFO. An unexpected suspension would leak wall time into the experiment.
        cycle = self.planner._run_cycle()
        try:
            cycle.send(None)
        except StopIteration:
            self._next_command()
        else:
            cycle.close()
            raise RuntimeError("Planner attempted asynchronous I/O")

    def _next_command(self):
        while self.command_queue:
            action = self.command_queue.popleft()
            key = (action.provider_id, action.lane_id)
            if action.action == "load":
                config = self.config[action.model_name]
                free = self.free(action.provider_id)
                if action.params.get("gpu_devices"):
                    devices = tuple(map(int, action.params["gpu_devices"].split(",")))
                else:
                    devices = tuple(
                        sorted(range(2), key=free.__getitem__, reverse=True)[: config["tensor_parallel_size"]]
                    )
                if len(devices) != config["tensor_parallel_size"]:
                    raise ValueError("Incorrect number of devices for a load")
                if key in self.lanes or any(free[g] < config["loaded_vram_mb"] / len(devices) for g in devices):
                    self.counts["rejected_load"] += 1
                    continue
                self.lanes[key] = Lane(action.provider_id, action.model_name, devices, config, lane_id=action.lane_id)
                self.at(self.now + config["cold_load_time_s"], self._confirmed, action, False)
                return
            if key not in self.lanes:
                continue
            lane = self.lanes[key]
            if action.action == "wake":
                if lane.awake:
                    continue
                need = (lane.config["loaded_vram_mb"] - lane.memory) / len(lane.devices)
                free = self.free(lane.node)
                if any(free[g] < need for g in lane.devices):
                    self.counts["rejected_wake"] += 1
                    continue
                self.at(self.now + lane.config["wake_from_sleep_time_s"], self._confirmed, action, False)
            elif action.action in ("sleep_l1", "stop"):
                if lane.draining or (not lane.awake and action.action == "sleep_l1"):
                    continue
                if lane.active and self.policy == "simple":
                    self.counts["stale_actions"] += 1
                    continue
                lane.draining = True
                self._sleep(action, False, self.now + 60)
            else:
                raise RuntimeError(f"Unexpected operation in warmed fleet: {action}")
            return
        self.planning = False
        self.tick(self.now if self.hinted else self.now + self.planner._cycle_seconds)
        self.hinted = False

    def _drain(self, action):
        lane = self.lanes[action.provider_id, action.lane_id]
        if lane.draining:
            return False
        if action.action not in ("sleep_l1", "stop"):
            raise RuntimeError("Unexpected drain operation")
        lane.draining = True
        self.planner._demand_drain_tasks[action.provider_id, action.lane_id] = True
        self._sleep(action, True, self.now + DEADLINE)
        return True

    def _sleep(self, action, background, deadline):
        key = (action.provider_id, action.lane_id)
        lane = self.lanes[key]
        if lane.active and self.now < deadline:
            self.at(self.now + 2, self._sleep, action, background, deadline)
            return
        target = action.params.get("_drain_target_model")
        if self.now >= deadline or (
            target
            and not self.planner._get_queue_depth_for_model(
                lane.node, target, self.get_all_provider_lane_signals(lane.node)
            )
        ):
            self.counts["cancelled_drain"] += 1
            lane.draining = False
            self.dispatch(lane.model)
            self._resume_plan(key, background)
            return
        self.at(self.now + self.sleep_s, self._confirmed, action, background)

    def _confirmed(self, action, background):
        lane = self.lanes[action.provider_id, action.lane_id]
        lane.awake = action.action in ("wake", "load")
        lane.draining = False
        if action.action == "stop":
            del self.lanes[action.provider_id, action.lane_id]
        if min(self.free(lane.node)) < 0:
            raise RuntimeError("GPU memory overcommit")
        self.counts[action.action] += 1
        self.planner._record_confirmed_action_state(action, self.now)
        if lane.awake:
            self.dispatch(lane.model)
        self._resume_plan((action.provider_id, action.lane_id), background)

    def _resume_plan(self, key, background):
        if background:
            self.planner._demand_drain_tasks.pop(key)
            self.tick(self.now)
        else:
            self._next_command()

    def rank(self, lane):
        s = self.signal(lane)
        view = self.runtime.models.ModelSchedulerView(
            1,
            lane.model,
            lane.node,
            True,
            s.runtime_state,
            s.sleep_state,
            s.active_requests,
            0,
            0,
            s.e2e_latency_p50_seconds,
            s.gpu_cache_usage_percent,
            [s],
        )
        return self.runtime.estimator.estimate_ettft_local(
            view,
            effective_parallel=200,
            observed_e2e_p50_s=s.e2e_latency_p50_seconds,
            scheduler_queue_depth=max(0, len(self.pending[lane.model]) - 1),
        ).expected_wait_s

    def arrive(self, job):
        job["sent"] = self.now
        job["cold"] = not any(lane.model == job["model"] for lane in self.lanes.values())
        self.demand.record_request(job["model"])
        queue = self.pending[job["model"]]
        queue.append(job)
        self.at(self.now + DEADLINE, self.timeout, job)
        self.dispatch(job["model"])
        if queue:
            self.counts["queued"] += 1
            self.tick(self.now)

    def dispatch(self, model):
        queue = self.pending[model]
        if not queue:
            return
        peers = [lane for lane in self.lanes.values() if lane.model == model]
        ready = [lane for lane in peers if lane.awake and not lane.draining]
        if len(ready) > 1:
            if self.policy == "simple":
                ready.sort(key=lambda lane: (lane.node, len(lane.active)))
            else:
                ready.sort(key=self.rank)
        for lane in ready:
            lane.advance(self.now)
            while queue:
                # The worker may admit more short sequences than it guarantees
                # at full context. Every report replenishes its dispatch budget.
                fill = lane.usage / lane.config["kv_tokens"]
                budget = max(1, int(lane.parallel * (1 - fill)))
                if (
                    lane.parked
                    or fill >= 0.90
                    or lane.forwarded >= budget
                    or len(lane.active) >= (99 if len(lane.devices) == 2 else 200)
                ):
                    break
                job = queue.popleft()
                job["start"] = self.now
                job["first"] = self.now + job["prompt_tokens"] / lane.config["prefill_tokens_s"]
                job["ready"] = job["first"]
                job["remaining"] = job["output_tokens"] - 1
                job["node"] = lane.node
                job["lane_id"] = lane.lane_id
                lane.active.append(job)
                lane.last_activity = self.now
                lane.forwarded += 1
                self.notify_worker_change(lane.node)
                self.reschedule(lane)

    def notify_worker_change(self, node):
        if node not in self.reporting:
            self.reporting.add(node)
            self.at(self.now + self.report_s, self.report, node)

    def report(self, node):
        self.reporting.remove(node)
        models = {}
        for lane in self.lanes.values():
            if lane.node == node:
                lane.forwarded = 0
                if lane.awake:
                    models[lane.model] = None
        for model in models:
            self.dispatch(model)

    def reschedule(self, lane):
        lane.revision += 1
        if lane.active:
            step = lane.decode_step()
            due = min(max(self.now, j["ready"]) + step * j["remaining"] for j in lane.active)
            # Bound progress until either a completion or an exhausted KV cache.
            # Prefill can leave more free blocks than this conservative step.
            room = max(0, lane.config["kv_tokens"] - lane.usage)
            if len(lane.active) > 1 and self.now + room * step / len(lane.active) < due - 1e-9:
                self.at(self.now + room * step / len(lane.active), self.pressure, lane, lane.revision)
            else:
                self.at(due, self.complete, lane, lane.revision)

    def pressure(self, lane, revision):
        if revision != lane.revision:
            return
        lane.advance(self.now)
        if lane.usage >= lane.config["kv_tokens"] - 1e-5:
            victim = lane.active.pop()
            if victim["first"] > self.now:
                victim["first"] = math.inf
            lane.parked.appendleft(victim)
            self.counts["preempt"] += 1
        self.reschedule(lane)

    def _release(self, lane):
        # Recompute the evicted prefix before resuming the interrupted stream.
        while lane.parked:
            job = lane.parked[0]
            prefix = job["prompt_tokens"] + job["output_tokens"] - job["remaining"]
            if lane.active and prefix + lane.usage > lane.config["kv_tokens"] * 0.9:
                break
            job["ready"] = self.now + prefix / lane.config["prefill_tokens_s"]
            job["first"] = min(job["ready"], job["first"])
            lane.active.append(lane.parked.popleft())
        lane.last_activity = self.now
        self.notify_worker_change(lane.node)
        self.reschedule(lane)
        self.dispatch(lane.model)

    def complete(self, lane, revision):
        if revision != lane.revision:
            return
        lane.advance(self.now)
        finished = [j for j in lane.active if j["remaining"] < 1e-6 and j["ready"] <= self.now]
        if not finished:
            raise RuntimeError("No decode progress")
        for job in finished:
            lane.recent.append(self.now - job["start"])
            self.finish(job, not job["context_limit"])
            lane.active.remove(job)
        self._release(lane)

    def timeout(self, job):
        if "ok" in job:
            return
        self.counts["timeout"] += 1
        if "node" not in job:
            self.pending[job["model"]].remove(job)
        else:
            lane = self.lanes[job["node"], job["lane_id"]]
            lane.advance(self.now)
            if job in lane.parked:
                lane.parked.remove(job)
            else:
                lane.active.remove(job)
            self._release(lane)
        self.finish(job, False)

    def finish(self, job, ok):
        job["ok"] = ok
        job["ttlt_s"] = self.now - job["sent"]
        job["ttft_s"] = job["first"] - job["sent"] if job.get("first", math.inf) <= self.now else None
        self.unfinished -= 1

    def idle(self, seconds):
        """Keep the planner running during the measurement gap between profiles."""
        until = self.now + seconds
        while self.events and self.events[0][0] <= until:
            self.now, _, callback, args = heapq.heappop(self.events)
            callback(*args)
        self.now = until

    def run(self, schedule):
        jobs = [dict(row) for row in schedule]
        self.unfinished = len(jobs)
        before = self.counts.copy()
        for job in jobs:
            self.at(self.now + job["arrival_s"], self.arrive, job)
        while self.unfinished:
            self.now, _, callback, args = heapq.heappop(self.events)
            callback(*args)
        return jobs, dict(self.counts - before)
