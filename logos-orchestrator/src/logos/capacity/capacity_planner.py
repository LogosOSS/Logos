# src/logos/capacity/capacity_planner.py
"""
Background capacity planner that monitors demand patterns
and proactively manages worker node lane configurations.

Runs on a configurable cycle (default 30s). Independently ablatable
via LOGOS_CAPACITY_PLANNER_ENABLED=false.
"""

import asyncio
import contextlib
import copy
import logging
import os
import time
from collections.abc import Iterator
from contextvars import ContextVar
from datetime import datetime, timezone
from itertools import combinations
from typing import Any, Callable, Dict, List, Optional

from logos.asyncio_tasks import cancel_and_wait
from logos.background_refresh import BackgroundRefreshedValue
from logos.benchmarks.nightly import NIGHTLY_CONTEXT
from logos.benchmarks.reservations import benchmark_reservations
from logos.calibrated_context import minimum_context_tokens, parse_kv_context_pairs
from logos.logosnode_registry import LogosNodeCommandError, LogosNodeRuntimeRegistry
from logos.logosnode_snapshot import _lane_served_context_window, engine_metric
from logos.monitoring import prometheus_metrics as prom
from logos.pipeline.latency_store import LatencyStore
from logos.residency_policy import DEFAULT_RESIDENCY_POLICY, RESIDENCY_POLICIES, parse_residency_policy
from logos.sdi.logosnode_facade import LogosNodeSchedulingDataFacade
from logos.sdi.models import CapacityPlanAction, LaneSchedulerSignals, ModelProfile
from logos.terminal_logging import (
    BOLD,
    CYAN,
    DIM,
    GREEN,
    RED,
    YELLOW,
    format_bytes,
    format_memory_usage,
    format_state,
    lane_metric_float,
    lane_ttft_p95_seconds,
    paint,
    render_section,
    wrap_plain,
)
from logos.timeouts import _LOGOSNODE_STREAM_TIMEOUT_SECONDS

from .demand_tracker import DemandTracker
from .host_ram_ledger import HostRamLedger, profile_host_ram_mb
from .lane_comparator import best_lane
from .lane_restore import (
    RESLEEP,
    UNLOADING,
    WORKER_LOCK_ID,
    missing_lanes,
    observed_lanes,
    unload_attempts,
    unloading_lanes,
    updated_record,
)
from .simple_replication import LaneLoad, PressureWindow, activation_seconds, observed_at
from .vram_ledger import VRAMLedger

# Lane locks per (provider_id, lane_id): (locked, revision of the last change,
# restore record). The lane id WORKER_LOCK_ID locks the whole worker. The
# restore record is what lane_restore puts back after a worker restart.
LaneLockState = Dict[tuple[int, str], tuple[bool, int, Optional[dict]]]
# apply_lane_lock without a record from the push: keep the one held.
_KEEP_RECORD = object()
# Set while a nightly benchmark that already ran puts its worker back the way
# it was: that cleanup must finish on a worker locked meanwhile.
MAINTENANCE_RECOVERY: ContextVar[bool] = ContextVar("maintenance_recovery", default=False)

logger = logging.getLogger(__name__)

# How long a worker may stay excluded from lane placement before the planner
# says so. A calibration session over a handful of models runs well past ten
# minutes, so this sits above any plausible session; anything longer means the
# worker is holding lanes it will never get back.
_UNPLANNABLE_WARN_AFTER_SECONDS = 45 * 60.0
_UNPLANNABLE_WARN_EVERY_SECONDS = 15 * 60.0


class RestoreRecordError(RuntimeError):
    """A lock's restore record could not be updated."""


class CapacityPlanner:
    """
    Background planner running every cycle_seconds.

    Per-cycle decision pipeline:
    1. Decay demand scores
    2. Read current lane states from all connected providers
    3. Track idle durations per lane
    4. Compute idle tier actions (sleep only)
    5. Compute demand-based actions (wake/load)
    6. Compute GPU utilization tuning actions (for vLLM lanes)
    7. Validate VRAM budget for all actions
    8. Execute validated actions with confirmation
    """

    # Idle tier thresholds (seconds of no activity)
    # An awake lane with no requests for this long goes to sleep level 1.
    # Sleeping frees VRAM on a shared GPU, but every request that then arrives
    # pays a wake, and a request that lands while a lane is going to sleep
    # used to wait for a wake that nobody triggered. Demand-driven eviction
    # still sleeps an idle lane at once when another model needs its VRAM, so
    # the timer only covers the case without contention: 30 minutes keeps
    # lanes warm through normal gaps in traffic.
    IDLE_SLEEP_L1 = 1800  # 30 min
    # L1→L2 deepening was previously a 10-min timer that fired unconditionally,
    # dropping the residual cache (~1.5 GB/lane) even when the GPU had ample
    # headroom. Result: idle lanes silently lost their fast-wake state and were
    # later evicted as `stop` (since L2 had already discarded the residual),
    # leaving the lane cold and forcing a full ~50 s cold-load on the next
    # request to that model.
    #
    # Set to ~24 h so the timer effectively never fires in normal operation.
    # Demand-driven eviction (capacity_planner._next_eviction_action) still
    # correctly demotes / stops L1 lanes when another model genuinely needs
    # the residual reclaimed — that path is the one source of truth for
    # "absolutely necessary" residual reclaim. The behaviour is now
    # deterministic: residuals stay cached unless contention demands they go.
    IDLE_SLEEP_L2 = 86_400  # 24h — effectively disabled; see comment above
    # Demand floors: minimum score to act at all (noise filter).
    # Applied only when VRAM is freely available and no eviction is required.
    DEMAND_WAKE_FLOOR = 0.5  # one partial-demand signal is enough to wake
    DEMAND_LOAD_FLOOR = 1.0  # one real request is enough to load on empty VRAM

    # How long an announced upcoming use (POST /v1/models/{id}/warmup) keeps
    # counting as a reason to cold-load on free VRAM. Long enough for a load to
    # actually get planned across a few cycles, short enough that a session the
    # developer abandoned before sending anything stops holding a lane open.
    ANNOUNCED_USE_TTL_SECONDS = 300.0

    # Balance wake: when the best-first winner is under queue pressure for a
    # model (>= this many active+queued requests on it), the planner wakes a
    # sleeping replica on a NON-winning worker (no eviction, no cold load, at
    # most one per model per cycle). Without it, a hot model with N-1 awake
    # replicas and one sleeping standby stays at N-1 capacity forever: the
    # ranker always prefers the 0.0s awake lanes over the 2.0s wake and the
    # standby just idle-sleeps (observed in production: Qwen3.8-27B on
    # deimama/deipapa saturated with queue 2-8 while the deioma replica slept
    # for 7h with GPU 2 fully free).
    # The floor keeps single-request blips from flapping the lane against the
    # 120s idle tier: at >=4 concurrent the next arrival would wait a full
    # request duration (60-120s for long-context completions), which a ~2s
    # wake + VRAM reservation pays back.
    BALANCE_WAKE_QUEUE_FLOOR = 4

    # Competitive ratios: applied when eviction IS required.
    # target_effective_demand > sum(non-self victim effective demands) * RATIO
    # to proceed. Explicit queued demand may bypass the historical ratio when
    # victims are idle (see wake/load contention branches) — that exception is
    # not the same rule as the sum-ratio gate.
    WAKE_COMPETITIVE_RATIO = 1.5  # target must beat eviction-set sum by 50%
    LOAD_COMPETITIVE_RATIO = 2.0  # target must beat eviction-set sum by 2×
    DRAIN_COMPETITIVE_RATIO = 3.0  # target must 3× outweigh victim (prevents flip-flop)

    # Speculative replication: when a hot model is already loaded, the planner
    # can opportunistically load another copy — a second lane on the SAME
    # worker (intra-node scale-out in the demand pass, e.g. two 8B instances
    # sharing VRAM) or a lane on another worker (the cross-provider pass) —
    # without eviction. On by default — opt out with
    # LOGOS_REPLICATE_ON_FREE_VRAM=false; the only other gate is the
    # sustained-demand floor below.
    # There is deliberately no hard copy cap: the no-eviction rule bounds each
    # copy to genuinely free VRAM, growth is at most one lane per worker plus
    # one cross-provider replica per cycle, and idle replicas are reaped by the
    # idle path when demand subsides — VRAM is the real limit, not a magic N.
    DEMAND_REPLICATION_FLOOR = 2.0  # twice DEMAND_LOAD_FLOOR — sustained hot

    # Cross-provider best-first ranking: rough seconds-to-serve cost model.
    # Used by _rank_providers_for_demanded_models to pick the cheapest worker
    # for each demanded model in a cycle. Values are intentionally coarse —
    # the ordering (wake ≪ load; sleep_l1 ≪ stop) is what matters, not the
    # absolute numbers.
    #   wake on a sleeping lane: ~2s
    #   cold-load of a 90 GB model: ~90s
    #   sleep_l1 of victim: ~1s execute, victim recoverable in ~2s
    #   sleep_l2 of victim: slightly more (KV-cache discard)
    #   stop of victim: ~5s execute, victim recovery costs a 30-90s cold-load
    TARGET_ACTION_COST_S = {"wake": 2.0, "load": 90.0}
    VICTIM_ACTION_COST_S = {
        "sleep_l1": 1.0,
        "sleep_l2": 1.5,
        "stop": 30.0,
    }

    # Queue depth contribution to effective demand at decision time.
    # Bumped 0.25 → 0.5: a model with several queued-but-unschedulable
    # requests needs to actually compete with idle awake lanes in the
    # competitive-ratio check. At 0.25 a 5-request queue only counted
    # for 1.25 demand units, which couldn't beat decayed-but-still-warm
    # incumbents at LOAD_COMPETITIVE_RATIO=2.0.
    QUEUE_WEIGHT = 0.5  # score += QUEUE_WEIGHT * lane.queue_waiting

    # Backward-compat aliases used by tests and external callers
    DEMAND_WAKE_THRESHOLD = DEMAND_WAKE_FLOOR
    DEMAND_LOAD_THRESHOLD = DEMAND_LOAD_FLOOR

    # Demand-preemptive drain: graceful swap of busy lanes for starving models
    DRAIN_TIMEOUT_SECONDS = 60.0  # Max wait for active requests to finish

    # The manual drain's whole endpoint call — the strict wait above plus the
    # terminal step's own drain, command and confirmation — must answer before
    # the webservice's 130 s read timeout cuts it. 115 s leaves headroom for
    # the HTTP hop, and the remainder is carried into the executor as a shared
    # deadline so the terminal step's steps spend one pot instead of stacking
    # their individual budgets on top of the first wait (which alone can run
    # the full DRAIN_TIMEOUT_SECONDS).
    DRAIN_ENDPOINT_BUDGET_SECONDS = 115.0

    # Floor for the add_lane/apply_lanes worker-command timeout. Cold loads
    # of large models legitimately take many minutes (weight copy into the
    # RAM cache + torch.compile + CUDA graph capture — Qwen3.6-35B tp=2 was
    # measured at ~6 min, longer right after a worker restart). A timeout
    # below the real load time makes the planner declare a load failed while
    # the worker still completes it, leading to duplicate loads on other
    # workers and spurious load-failure cooldowns.
    LANE_LOAD_COMMAND_TIMEOUT_S = 1800

    # How long the outcome of a manual load stays queryable by the UI. Must
    # outlive the whole attempt with margin: the _lane_lock wait, the
    # LANE_LOAD_COMMAND_TIMEOUT_S command budget, the confirmation polling of
    # the same length that follows it, plus polling/processing overhead. A
    # TTL that only covered 1800 s + 1800 s could expire the "running" entry
    # before the terminal outcome is written, and the UI would read an
    # unknown (and keep polling) on a slow-but-healthy load.
    MANUAL_LOAD_OUTCOME_TTL_SECONDS = 7200.0

    # Minimum tenure: after a model wakes/loads, give it at least this
    # long to serve its queue before it can be drained for another model.
    # Without this, a freshly-woken model has 0 active requests, making
    # it an easy drain target — causing thrashing cascades where models
    # wake and immediately sleep without serving anything.
    LANE_MIN_TENURE_SECONDS = 5.0
    # Extended tenure when a freshly-loaded lane has a queued waiter that
    # was flagged is_cold_at_queue (the request that triggered the wake is
    # still inside the queue; sleeping the lane within the standard 5s
    # window would bounce it).
    LANE_COLD_WAITER_TENURE_SECONDS = 15.0
    # Backward-compat aliases (tests / external callers)
    DRAIN_MIN_COLD_LOADED_SECONDS = 0.0
    DRAIN_MIN_WOKEN_SECONDS = 0.0
    DRAIN_DEMAND_SCORE_THRESHOLD = DRAIN_COMPETITIVE_RATIO

    # GPU utilization tuning
    GPU_UTIL_MIN = 0.50
    GPU_UTIL_MAX = 0.95
    GPU_CACHE_HIGH = 85.0
    GPU_CACHE_LOW = 40.0

    # ─── VRAM headroom model ────────────────────────────────────────────────
    # Two independent concerns kept separate, each with one knob:
    #
    #   PER_GPU_COLD_START_MB — additive per-GPU headroom for cold-start runtime
    #     overhead (CUDA context, NCCL ring buffers, vLLM allocator warm-up).
    #     Constant per GPU, independent of model size. Same number is used
    #     wherever per-GPU feasibility is checked — there is exactly one
    #     correct answer for "how much room must I leave on a GPU at boot."
    #
    #   ESTIMATION_SLACK_RATIO — multiplicative slack on disk-size → memory
    #     estimates for non-calibrated profiles. Applied at the *size estimation*
    #     site, not the gate. Calibrated profiles skip it because their
    #     base_residency was observed empirically.
    #
    #   VRAM_SAFETY_MARGIN — aggregate (whole-provider) multiplier; left at 1.0
    #     because calibrated profiles already include KV+TP and per-GPU headroom
    #     is enforced by the additive constant above. Kept as a knob in case a
    #     future operator wants global aggregate padding.
    #
    # The previous code had three multiplicative margins (1.0 / 1.05 / 1.15) and
    # picked between them based on (calibrated, action_kind). Different call
    # sites picked different ones, producing silent stalls (placement said
    # "feasible, no eviction needed" while feasibility rejected). One physical
    # quantity → one constant.
    VRAM_SAFETY_MARGIN = 1.0
    PER_GPU_COLD_START_MB = 500.0

    # Auto-derive clamp floor on the worker (GMU_AUTO_FLOOR). Used only when
    # deriving from a calibrated footprint locally as a last resort — prefer
    # worker-published startup_gmu_by_model.
    VLLM_GMU_FLOOR = 0.5
    # The worker's FALLBACK_GMU: the --gpu-memory-utilization it passes for a
    # lane without an override or calibrated profile.
    FALLBACK_GMU = 0.9

    # ─── Host-RAM headroom model ────────────────────────────────────────────
    #
    # The planner treats host RAM as a first-class resource axis parallel to
    # VRAM because vLLM sleep_l1/sleep_l2 free VRAM but retain weights in host
    # RAM. Without this gate the planner happily issues `sleep_l1` to free
    # VRAM for a cold load, only for the new lane's mmap of the safetensors
    # checkpoint to thrash into swap because the sleeping lane's weights
    # still occupy host RAM.
    #
    # Additive margin (MB), not multiplicative — host RAM is a single pool
    # that needs a fixed absolute buffer (OS file cache, malloc fragmentation,
    # mm processor cache) regardless of model size.
    HOST_RAM_SAFETY_MARGIN_MB = 4096.0
    # Additional host-RAM headroom required *on top of* the safety margin
    # before issuing sleep_l1/sleep_l2. vLLM's sleep op needs transient
    # anonymous allocations (KV cache export, state migration); without this
    # cushion a system with full swap will fail the sleep and kill EngineCore.
    HOST_RAM_SLEEP_HEADROOM_MB = 4096.0
    ESTIMATION_SLACK_RATIO = 1.10
    # Tensor-parallel overhead: NCCL buffers + duplicated embedding/output layers
    TP_OVERHEAD_RATIO = 0.10  # 10% overhead per GPU for TP > 1

    # Slow-path request preparation
    REQUEST_WAKE_TIMEOUT_SECONDS = 30.0
    WAKE_FAILURE_COOLDOWN_SECONDS = 15.0
    # Structural load failures (e.g. worker rejects add_lane because no GPU
    # subset fits) won't be fixed by an immediate retry; suppress new load
    # attempts for this long so we don't block the planner cycle on the same
    # lane every 10s.
    LOAD_FAILURE_COOLDOWN_SECONDS = 120.0
    # Extra margin after tenure / failure-cooldown / drain waits in ensure_capacity.
    COOLDOWN_WAIT_BUFFER_SECONDS = 2.0
    BUSY_DRAIN_POLL_SECONDS = 5.0  # poll interval while waiting for a busy lane to drain
    TP_RANK0_VRAM_FRACTION = 0.62  # rank 0 hosts API server, tokenizer, sampling, embedding
    # layers — empirically ~60% of total VRAM for TP=2;
    # use 0.62 for safety margin

    def __init__(
        self,
        logosnode_facade: LogosNodeSchedulingDataFacade,
        logosnode_registry: LogosNodeRuntimeRegistry,
        demand_tracker: DemandTracker,
        cycle_seconds: float = 10.0,
        enabled: bool = True,
        on_state_change: Optional[Any] = None,
        latency_store: Optional[LatencyStore] = None,
        lane_lock_reader: Optional[Callable[[], Optional[List[tuple]]]] = None,
        lane_restore_writer: Optional[Callable[[list[tuple[int, str, int, dict]]], bool]] = None,
    ) -> None:
        self._facade = logosnode_facade
        self._registry = logosnode_registry
        self._demand = demand_tracker
        self._cycle_seconds = cycle_seconds
        self._enabled = enabled
        self._on_state_change = on_state_change
        self._latency_store = latency_store
        # Returns the operator lane locks as (provider_id, lane_id) pairs, or
        # None when they could not be read. Wired to the database at startup;
        # without one no lane is ever locked.
        self._lane_lock_reader = lane_lock_reader
        # Writes locks' restore records, all or none: a list of (provider_id,
        # lane_id, revision, record) -> whether every lock still held its revision.
        self._lane_restore_writer = lane_restore_writer
        # Journal of lanes a calibration stopped; set by the application.
        self.lane_restore = None
        self._lane_idle_since: dict[tuple[int, str], float] = {}
        self._simple_pressure: dict[str, PressureWindow] = {}
        self._simple_latency = latency_store or LatencyStore()
        # Simple removes scheduling strategy, while ledgers, placement, pinned KV,
        # failure cooldowns and tenure retain the same correctness guarantees.
        self._residency_policy = self._parse_residency_policy(os.environ.get("LOGOS_RESIDENCY_POLICY"))
        self._lane_sleep_since: dict[tuple[int, str], float] = {}
        self._lane_sleep_level: dict[tuple[int, str], int] = {}
        self._lane_loaded_at: dict[tuple[int, str], float] = {}
        self._lane_wake_failure_until: dict[tuple[int, str], float] = {}
        # Per-(provider, model) locks for cold-load deduplication.
        # Two requests for different models on the same provider can proceed
        # concurrently; two requests for the same model are serialized so only
        # one triggers the cold load.
        self._model_prepare_locks: dict[tuple[int, str], asyncio.Lock] = {}
        self._task: Optional[asyncio.Task] = None
        self._cycle_count = 0
        # Event-driven cycle wake-up. The background loop waits on
        # _tick_event OR _cycle_seconds, whichever fires first. A request
        # for an unloaded model can call hint_capacity_needed() to wake
        # the cycle immediately instead of running its own parallel
        # capacity-preparation path. asyncio.Event.set() is idempotent,
        # so a burst of N requests coalesces into one extra cycle.
        self._tick_event: Optional[asyncio.Event] = None
        # Optional hint payload — does not gate cycle behaviour, but is
        # surfaced in logs so we can see which request woke the cycle.
        self._tick_hints: list[tuple[int, str]] = []
        # model -> time.time() of the last announced upcoming use (the /warmup
        # endpoint). Read only by the cold-load path, and only when nothing has
        # to be evicted for it; see _has_announced_use.
        self._announced_use: dict[str, float] = {}
        self._use_additive_loads = os.environ.get("LOGOS_USE_ADDITIVE_LOADS", "true").strip().lower() not in (
            "0",
            "false",
            "no",
        )
        # Phase 1.2: allow stopping non-chosen sleeping siblings of a model that
        # has real queued demand. Default off until staging confirms.
        self._stop_dedup_siblings = os.environ.get("LOGOS_STOP_DEDUP_SIBLINGS", "false").strip().lower() in (
            "1",
            "true",
            "yes",
        )
        # Phase 1.3: cycle-scoped dedup of planned cold-loads across providers.
        self._cross_provider_dedup = os.environ.get(
            "LOGOS_PLANNER_CROSS_PROVIDER_DEDUP", "true"
        ).strip().lower() not in ("0", "false", "no")
        # Phase 3: split Gate 1 (drop scheduler queue from pre-filter), tighten
        # branch A of the proceed check, and gate the per-lane VRAM ledger.
        # Default ON: production confirmed the deimama/7B-starvation symptom
        # unblocks without surprising eviction patterns. Set
        # LOGOS_EVICTION_GATE_V2=false to fall back to the legacy v1 gate.
        self._eviction_gate_v2 = os.environ.get("LOGOS_EVICTION_GATE_V2", "true").strip().lower() in (
            "1",
            "true",
            "yes",
        )
        # Cross-provider best-first ranking: before iterating providers in a
        # cycle, pre-score every (provider, model) candidate by action cost
        # (wake ≪ cold-load, sleep-evict ≪ stop-evict) and let only the
        # lowest-cost provider plan that model. Replaces the legacy
        # first-evaluated-wins behaviour that caused fast wakes to lose to
        # slow cold-loads merely because the cold worker had a lower
        # provider_id. Tie-breaks by free-VRAM descending.
        self._cross_provider_best_first = os.environ.get(
            "LOGOS_CROSS_PROVIDER_BEST_FIRST", "true"
        ).strip().lower() not in ("0", "false", "no")
        # Replicas-first eviction: when freeing VRAM for a load/wake, first
        # try to cover the deficit by evicting only lanes whose model has
        # another loaded copy elsewhere in the cluster. If that succeeds,
        # the primary (last) copy of each model is preserved. If replicas
        # alone can't cover the deficit, fall back to the global eviction
        # pool (current behaviour). The picker decrements the working
        # replica count as it selects, so the last copy of a model is never
        # taken in the replicas-only pass.
        self._replica_first_eviction = os.environ.get("LOGOS_REPLICA_FIRST_EVICTION", "true").strip().lower() not in (
            "0",
            "false",
            "no",
        )
        # Speculative replication: after the main demand pass, emit
        # additional load actions for hot models onto workers with free
        # VRAM (no eviction). One replica per cycle per model. On by
        # default — it consumes extra VRAM on hot models, so operators who
        # want to cap it opt out by setting the flag to false.
        self._replicate_on_free_vram = os.environ.get("LOGOS_REPLICATE_ON_FREE_VRAM", "true").strip().lower() not in (
            "0",
            "false",
            "no",
        )

        # ── Tunable switching/anti-starvation knobs (env-overridable) ──────────
        # Under sustained load every model has a queue, so the demand-preemptive
        # drain's competitive ratios + idle-sleep timer decide how aggressively
        # the planner SWITCHES the resident set among queued models. Defaults are
        # conservative (anti-thrash); lower them to make a starving model preempt
        # a busy resident sooner / free room faster → fairer rotation, fewer
        # starved-tail requests. Instance attrs shadow the class constants so all
        # call sites (which use self.X) pick them up. Tune live via the
        # orchestrator env + container restart (no image rebuild).
        def _envf(name: str, default: float) -> float:
            try:
                v = os.environ.get(name)
                return float(v) if v is not None and str(v).strip() != "" else float(default)
            except (TypeError, ValueError):
                return float(default)

        self._cycle_seconds = _envf("LOGOS_CAPACITY_CYCLE_S", self._cycle_seconds)
        self.LANE_COLD_WAITER_TENURE_SECONDS = _envf(
            "LOGOS_LANE_COLD_WAITER_TENURE_S", type(self).LANE_COLD_WAITER_TENURE_SECONDS
        )
        self.WAKE_FAILURE_COOLDOWN_SECONDS = _envf(
            "LOGOS_WAKE_FAILURE_COOLDOWN_S", type(self).WAKE_FAILURE_COOLDOWN_SECONDS
        )
        self.LOAD_FAILURE_COOLDOWN_SECONDS = _envf(
            "LOGOS_LOAD_FAILURE_COOLDOWN_S", type(self).LOAD_FAILURE_COOLDOWN_SECONDS
        )
        self.IDLE_SLEEP_L1 = _envf("LOGOS_IDLE_SLEEP_L1_S", type(self).IDLE_SLEEP_L1)
        self.DRAIN_COMPETITIVE_RATIO = _envf("LOGOS_DRAIN_COMPETITIVE_RATIO", type(self).DRAIN_COMPETITIVE_RATIO)
        self.WAKE_COMPETITIVE_RATIO = _envf("LOGOS_WAKE_COMPETITIVE_RATIO", type(self).WAKE_COMPETITIVE_RATIO)
        self.LOAD_COMPETITIVE_RATIO = _envf("LOGOS_LOAD_COMPETITIVE_RATIO", type(self).LOAD_COMPETITIVE_RATIO)
        self.LANE_MIN_TENURE_SECONDS = _envf("LOGOS_LANE_MIN_TENURE_S", type(self).LANE_MIN_TENURE_SECONDS)

        # Phase 1a: Track inflight desired-state mutations so rapid sequential
        # apply_lanes calls don't build from stale registry data.
        # Key: provider_id -> {lane_id -> lane_config_dict}
        self._inflight_desired: dict[int, dict[str, dict[str, Any]]] = {}
        # Track inflight removals separately: provider_id -> set of lane_ids
        self._inflight_removals: dict[int, set[str]] = {}

        # Provider-wide in-flight lane-id reservation, shared by every load
        # path: provider_id -> {lane_id -> (model_name, claiming task)}.
        # The replica suffix scheme is not unique across models
        # (planner-foo-2 is replica 2 of foo and replica 1 of foo-2), so two
        # concurrent loads for different models can derive the same id from
        # the same report. The manual path claims at pick time, the planner
        # and request-time paths claim at dispatch time; the claim is what
        # makes the second of them take the next suffix or skip, instead of
        # dispatching over the lane the first is bringing up. Released when
        # the load completes (or is dropped).
        self._inflight_load_lane_ids: dict[int, dict[str, tuple[str, "asyncio.Task | None"]]] = {}

        # Phase 1b: Per-lane action locks to serialize operations on the same
        # lane without blocking unrelated lanes.
        self._lane_action_locks: dict[tuple[int, str], asyncio.Lock] = {}

        # Phase 3a: Lanes pre-marked as cold — excluded from scheduling before
        # physical removal so new requests don't route to dying lanes.
        self._marked_cold_lanes: set[tuple[int, str]] = set()
        # The worker's answer to the sleep or stop command the running action
        # sent for a lane; see _execute_action_with_confirmation.
        self._lifecycle_commands_sent: dict[tuple[int, str], asyncio.Future] = {}
        # How many sleeps or stops need a lane kept cold: one per action still
        # running and one per command still waiting for the worker's answer
        # (see _settle_cold_mark). The mark is cleared when none is left.
        self._cold_mark_holds: dict[tuple[int, str], int] = {}
        self._cold_mark_settlers: set[asyncio.Task] = set()
        self._demand_drain_tasks: dict[tuple[int, str], asyncio.Task] = {}

        # Track how a lane was loaded: True = cold load, False = wake from sleep
        self._lane_was_cold_loaded: dict[tuple[int, str], bool] = {}

        # Drain suppression: prevent fire-and-forget from reloading recently drained models
        self._drain_timestamps: dict[tuple[int, str], float] = {}  # (provider_id, model_name) → drain time

        # Pending capacity: models whose fire-and-forget capacity trigger failed.
        # Re-attempted when any reclaim action confirms (freed VRAM may suffice).
        # Key: model_name → (provider_id, registered_at)
        self._pending_capacity: dict[str, tuple[int, float]] = {}

        # Requests that hold a reservation for a model on a provider but found
        # no ready lane there (the lane went to sleep, or is still waking).
        # They are not in the scheduler queue any more, so without this the
        # planner would see no queued demand and never wake a lane for them.
        # Key: request_id → (provider_id, model_name, registered_at).
        self._lane_waiters: dict[str, tuple[int, str, float]] = {}

        # Lanes an operator locked warm: never idle-slept, never evicted for
        # another model, and woken when found asleep. Key: (provider_id,
        # lane_id). Served from memory: the webservice pushes every lock change
        # (apply_lane_lock), and the ``lane_locks`` table is only re-read in
        # the background to catch a push that was lost.
        self._lane_locks = self._new_lane_lock_cache()

        # Structural load-failure cooldown: lanes whose add_lane was rejected
        # by the worker for a non-transient reason (e.g. no feasible GPU
        # subset). Suppresses new load actions on the lane until expiry.
        self._lane_load_failure_until: dict[tuple[int, str], float] = {}

        # Persistent load-failure markers: lanes whose load the worker
        # accepted but that never reached a serving state (timed out in
        # ``starting``, landed in ``error``). Unlike the cooldown above these
        # do not expire on a timer — a stuck lane keeps holding its id, so it
        # must keep blocking allocation until the lane serves or leaves the
        # worker. Reconciled every cycle in _reconcile_load_failures.
        self._load_failed_lane_ids: set[tuple[int, str]] = set()

        # Outcome of the most recent manual load per (provider_id, model_name),
        # for the statistics UI: the "Load lane" endpoint answers 202 and the
        # load runs in the background, so without this the UI could never tell
        # a slow load from a denied one. Entries expire after
        # MANUAL_LOAD_OUTCOME_TTL_SECONDS (a load gets LANE_LOAD_COMMAND_TIMEOUT_S
        # plus confirmation polling, so the window covers the whole attempt).
        self._manual_load_outcomes: dict[tuple[int, str], Dict[str, Any]] = {}

        # Workers the cycle is currently skipping, and when the skipping began.
        # Backs the stuck-worker warning in _note_unplannable: a worker no
        # lane can be placed on is otherwise invisible in the logs.
        self._unplannable_since: dict[int, float] = {}
        self._unplannable_warned_at: dict[int, float] = {}

        # Phase 4b: Atomic VRAM reservation ledger — prevents double-booking
        # when concurrent load/wake/sleep/stop operations overlap.
        self._vram_ledger = VRAMLedger()

        # Cold loads reserve against the worker's host_memory.available_mb.
        # Sleeping lanes may still hold weights on the host. A reclaim
        # only counts when the worker reports the additional free RAM.
        self._host_ram_ledger = HostRamLedger()

        # Per-provider capacity lock: serializes _ensure_request_capacity calls
        # so concurrent reclaim plans can't deadlock by competing for the same
        # freed VRAM.  Only one capacity operation (drain/sleep/stop → load/wake)
        # runs at a time per provider.  Fast-path checks (model already running)
        # still happen inside the lock but return immediately.
        self._provider_capacity_locks: dict[int, asyncio.Lock] = {}

        # Phase 2: KV cache pressure history and rebalance timing
        self._kv_cache_pressure_history: dict[tuple[int, str], list[tuple[float, float]]] = {}
        # Initialize to now so the first rebalance waits the full interval
        # (prevents immediate sleep of freshly loaded lanes for KV resizing)
        self._last_kv_rebalance_time: float = time.time()
        # Deferred KV reconfigurations waiting for lane to go idle
        self._deferred_kv_reconfigs: dict[tuple[int, str], CapacityPlanAction] = {}

    def _model_prepare_lock(self, provider_id: int, model_name: str) -> asyncio.Lock:
        """Get or create a per-(provider, model) lock for cold-load serialization."""
        key = (int(provider_id), model_name)
        lock = self._model_prepare_locks.get(key)
        if lock is None:
            lock = asyncio.Lock()
            self._model_prepare_locks[key] = lock
        return lock

    def _provider_capacity_lock(self, provider_id: int) -> asyncio.Lock:
        """Get or create a per-provider lock for capacity operations."""
        lock = self._provider_capacity_locks.get(provider_id)
        if lock is None:
            lock = asyncio.Lock()
            self._provider_capacity_locks[provider_id] = lock
        return lock

    RESIDENCY_POLICIES = RESIDENCY_POLICIES

    @classmethod
    def _parse_residency_policy(cls, raw: Optional[str]) -> str:
        """Normalize the shared residency policy."""
        return parse_residency_policy(raw)

    @property
    def residency_policy(self) -> str:
        # getattr default keeps planners built via __new__ (unit tests) on the
        # production policy without having to set the attribute explicitly.
        return getattr(self, "_residency_policy", DEFAULT_RESIDENCY_POLICY)

    def _lru_policy_active(self) -> bool:
        return self.residency_policy in {"lru", "simple"}

    def _uses_demand_ordering(self) -> bool:
        return self.residency_policy != "simple"

    def _drains_before_sleep(self) -> bool:
        return self.residency_policy != "simple"

    def _first_waiting_at(self, provider_id: int, model_name: str) -> float:
        """Oldest live queued request or reserved-lane waiter, independent of priority."""
        at = self._facade.get_oldest_queued_at_by_model_name(model_name, provider_id)
        times = [at] if at is not None else []
        cutoff = time.time() - self.LANE_WAITER_TTL_SECONDS
        times.extend(
            t
            for pid, model, t in self._waiters().values()
            if pid == provider_id and model == model_name and t >= cutoff
        )
        return min(times, default=float("inf"))

    async def start(self) -> None:
        """Start the planner background loop."""
        if self._enabled:
            # Event must be created in the running loop, not at __init__ time.
            self._tick_event = asyncio.Event()
            self._task = asyncio.create_task(self._run_loop(), name="capacity-planner")
            logger.info(
                "Capacity planner started (cycle=%ss, residency_policy=%s)",
                self._cycle_seconds,
                self.residency_policy,
            )

    def hint_capacity_needed(
        self,
        model_name: str,
        provider_id: Optional[int] = None,
    ) -> None:
        """Wake the planner cycle ahead of schedule for ``model_name``.

        Called by the scheduler when a request gets queued for a model whose
        lane isn't ready on any provider (cold or sleeping). The planner
        decides which provider to wake using the unified comparator.

        ``provider_id`` is accepted for backward compatibility but treated
        only as a logging breadcrumb — the planner picks the actual provider.

        Idempotent: a burst of N hints coalesces into one extra cycle.
        """
        if not self._enabled or self._tick_event is None:
            return
        if not self._tick_event.is_set():
            if provider_id is not None:
                logger.info(
                    "Capacity hint received: model=%s (originating worker=%s; waking cycle)",
                    model_name,
                    self._facade.get_provider_name(provider_id) or provider_id,
                )
            else:
                logger.info(
                    "Capacity hint received: model=%s (waking cycle)",
                    model_name,
                )
        # Provider id retained as a breadcrumb (-1 sentinel when unspecified).
        self._tick_hints.append((provider_id if provider_id is not None else -1, model_name))
        # Trim hint log so it doesn't grow unboundedly under heavy load.
        if len(self._tick_hints) > 64:
            del self._tick_hints[: len(self._tick_hints) - 64]
        self._tick_event.set()

    def announce_upcoming_use(self, model_name: str) -> None:
        """Record that a caller is about to use ``model_name``, and wake the cycle.

        Backs the ``/warmup`` endpoint. The demand score alone cannot carry this
        signal: it is decayed once per cycle *before* the demand evaluation runs,
        so any single increment is already multiplied by DECAY_FACTOR (0.7) by
        the time it is compared against DEMAND_LOAD_FLOOR (1.0) — a lone hint can
        never clear the floor, whatever weight it is given. Real traffic does not
        hit this because a queued request bypasses the floor outright; an
        announcement has no queue entry to be found by. So it is recorded as its
        own fact and read next to ``has_queued``.

        What it deliberately does not do is compete: the bypass applies only on
        free VRAM, so an announcement can never displace a lane that is serving
        someone. Against contention it stays exactly what it was — a hint.
        """
        self._announced_use[model_name] = time.time()
        # Trim expired entries here rather than on a timer: the dict only ever
        # holds models someone asked for, and this runs per announcement.
        cutoff = time.time() - self.ANNOUNCED_USE_TTL_SECONDS
        for model in [m for m, at in self._announced_use.items() if at < cutoff]:
            del self._announced_use[model]
        self.hint_capacity_needed(model_name)

    def _has_announced_use(self, model_name: str) -> bool:
        """Whether an unexpired announcement is on file for ``model_name``."""
        announced_at = self._announced_use.get(model_name)
        return announced_at is not None and (time.time() - announced_at) < self.ANNOUNCED_USE_TTL_SECONDS

    def _consume_announced_use(self, model_name: str) -> None:
        """Drop the announcement once it has produced a planned load.

        One announcement is one load. Without this the same hint would satisfy
        the floor again on the next cycle and, if the first load is still coming
        up, argue for a second lane nobody asked for.
        """
        self._announced_use.pop(model_name, None)

    # A waiter older than this is treated as gone: the request resolves within
    # its own context timeout, so an entry this old was leaked by a caller that
    # never cleared it.
    LANE_WAITER_TTL_SECONDS = 900.0

    def register_lane_waiter(self, request_id: str, provider_id: int, model_name: str) -> None:
        """Record that ``request_id`` waits for a ready lane of ``model_name``.

        The request already holds a reservation, so it is not in the scheduler
        queue that the demand pass reads. Registering it makes it count as
        queued demand for the model on this provider: the wake gate's queued
        bypass applies, and the idle pass does not sleep the model's lanes
        while it waits. Also wakes the cycle at once.
        """
        if not request_id or not model_name:
            return
        self._waiters()[request_id] = (int(provider_id), model_name, time.time())
        self.hint_capacity_needed(model_name, provider_id=provider_id)

    def clear_lane_waiter(self, request_id: str) -> None:
        """Forget a waiter once its request has a lane, moved elsewhere, or ended."""
        self._waiters().pop(request_id, None)

    def _waiters(self) -> dict[str, tuple[int, str, float]]:
        # Tolerates a planner built without __init__ (several tests do that).
        waiters = getattr(self, "_lane_waiters", None)
        if waiters is None:
            waiters = self._lane_waiters = {}
        return waiters

    def _lane_waiter_count(self, provider_id: int, model_name: str) -> int:
        """Live waiters for ``model_name`` on ``provider_id`` (expired ones are dropped)."""
        waiters = self._waiters()
        if not waiters:
            return 0
        cutoff = time.time() - self.LANE_WAITER_TTL_SECONDS
        expired = [rid for rid, (_, _, at) in waiters.items() if at < cutoff]
        for rid in expired:
            waiters.pop(rid, None)
        return sum(1 for pid, model, _ in waiters.values() if pid == provider_id and model == model_name)

    def _lane_waiter_models(self, provider_id: int) -> set[str]:
        """Models with a live waiter on ``provider_id`` (expired ones are dropped)."""
        waiters = self._waiters()
        if not waiters:
            return set()
        cutoff = time.time() - self.LANE_WAITER_TTL_SECONDS
        return {model for pid, model, at in waiters.values() if pid == provider_id and at >= cutoff}

    # How long the in-memory lane locks are trusted before they are re-read
    # in the background, and how soon a failed read is retried. Every change
    # made through the webservice is pushed at once, so the re-read only
    # catches a lost push.
    LANE_LOCK_REFRESH_S = 300.0
    LANE_LOCK_RETRY_S = 10.0

    def _new_lane_lock_cache(self) -> BackgroundRefreshedValue[LaneLockState]:
        return BackgroundRefreshedValue(
            self._read_lane_locks,
            initial={},
            refresh_after_s=self.LANE_LOCK_REFRESH_S,
            retry_after_s=self.LANE_LOCK_RETRY_S,
            name="lane locks",
        )

    def _lock_cache(self) -> BackgroundRefreshedValue[LaneLockState]:
        # Tolerates a planner built without __init__ (several tests do that).
        cache = getattr(self, "_lane_locks", None)
        if cache is None:
            cache = self._lane_locks = self._new_lane_lock_cache()
        return cache

    def _read_lane_locks(self) -> Optional[LaneLockState]:
        """The ``lane_locks`` table as {(provider_id, lane_id): (locked, revision, record)}; ``None`` when unreadable.

        A reader row is ``(provider_id, lane_id, locked, revision[, restore record])``;
        a bare ``(provider_id, lane_id)`` pair counts as locked at revision 0.
        """
        reader = getattr(self, "_lane_lock_reader", None)
        if reader is None:
            return None
        rows = reader()
        if rows is None:
            return None
        state: LaneLockState = {}
        for row in rows:
            locked, revision = (bool(row[2]), int(row[3])) if len(row) >= 4 else (True, 0)
            record = row[4] if len(row) >= 5 and isinstance(row[4], dict) else None
            state[(int(row[0]), str(row[1]))] = (locked, revision, record)
        return state

    def is_lane_locked(self, provider_id: int, lane_id: str) -> bool:
        """Whether an operator locked this lane warm (from memory; never waits for the database)."""
        cache = self._lock_cache()
        # Without a reader there is nothing to refresh from; only pushed changes count.
        locks = cache.get() if getattr(self, "_lane_lock_reader", None) is not None else cache.peek()
        entry = locks.get((int(provider_id), lane_id))
        return entry is not None and entry[0]

    def is_worker_locked(self, provider_id: int) -> bool:
        """Whether an operator locked the whole worker: no automatic load, wake, sleep or unload there."""
        return self.is_lane_locked(provider_id, WORKER_LOCK_ID)

    def apply_lane_lock(
        self, provider_id: int, lane_id: str, locked: bool, revision: int, record: Any = _KEEP_RECORD
    ) -> None:
        """Apply a lock change the webservice just committed, without waiting for a re-read.

        The pushes can arrive out of order: a change older than the one held
        for the lane (by push or by the last read) is ignored.
        """
        key = (int(provider_id), str(lane_id))

        def apply(locks: LaneLockState) -> LaneLockState:
            held = locks.get(key)
            if held is not None and held[1] >= revision:
                return locks
            # The push carries the record as committed. Without it, locking a
            # locked lane again keeps the held record; a new lock starts
            # without one, as the webservice clears it in the table.
            if record is not _KEEP_RECORD:
                kept = record if locked else None
            else:
                kept = held[2] if held is not None and held[0] and locked else None
            return {**locks, key: (bool(locked), int(revision), kept)}

        applied = self._lock_cache().update(apply).get(key, (None, None))[:2] == (bool(locked), int(revision))
        logger.info(
            "%s on worker=%s %s (revision %d)%s",
            "Worker" if lane_id == WORKER_LOCK_ID else f"Lane {lane_id}",
            self._facade.get_provider_name(provider_id) or provider_id,
            ("locked" if lane_id == WORKER_LOCK_ID else "locked warm") if locked else "unlocked",
            revision,
            "" if applied else "; ignored, a newer change is already held",
        )

    def forget_restore_records(self, changed: Dict[tuple[int, str], dict]) -> None:
        """Hold in memory the records the table now has after a model was deleted (see forget_model_restore_records)."""
        if not changed:
            return

        def apply(locks: LaneLockState) -> LaneLockState:
            updated = dict(locks)
            for key, record in changed.items():
                held = updated.get(key)
                if held is not None:
                    updated[key] = (held[0], held[1], record)
            return updated

        self._lock_cache().update(apply)

    async def _ensure_lane_locks_loaded(self) -> None:
        """Load the locks once before the first cycle plans with them; later reads refresh in the background."""
        if getattr(self, "_lane_lock_reader", None) is None:
            return
        cache = self._lock_cache()
        if not cache.loaded:
            await cache.refresh_async()

    def _refresh_lane_locks(self) -> None:
        """Re-read the locks now (startup and tests). A failed read keeps the previous set."""
        self._lock_cache().refresh()

    # ------------------------------------------------------------------
    # Restoring locked lanes after a worker restart (see lane_restore)
    # ------------------------------------------------------------------

    def _restore_record_lock(self, provider_id: int) -> asyncio.Lock:
        """Serializes every change to one worker's restore records.

        A record is rewritten whole, so two changes that read it at the same
        time would each drop what the other wrote.
        """
        locks = self.__dict__.setdefault("_restore_record_locks", {})
        return locks.setdefault(int(provider_id), asyncio.Lock())

    @contextlib.asynccontextmanager
    async def restore_records_held(self):
        """Hold the restore records of every worker still, for a change that rewrites them from outside.

        Every writer prepares a whole record and stores it under the lock of its worker. A change made without the
        locks could therefore be overwritten by a record that was prepared before it, in the table and in the cache.
        The locks are taken in worker order.
        """
        provider_ids = {pid for pid, _ in self._lock_cache().peek()}
        registry = getattr(self, "_registry", None)
        if registry is not None:
            provider_ids.update(int(pid) for pid in registry.active_provider_ids())
        async with contextlib.AsyncExitStack() as stack:
            for provider_id in sorted(provider_ids):
                await stack.enter_async_context(self._restore_record_lock(provider_id))
            yield

    def _restore_sleep_pending(self) -> set[tuple[int, str]]:
        """Lanes of locked workers put back awake that slept before the restart."""
        pending = self.__dict__.get("_restore_sleep_pending_lanes")
        if pending is None:
            pending = self._restore_sleep_pending_lanes = set()
        return pending

    async def _compute_restore_actions(
        self,
        provider_id: int,
        cycle_reserved_lane_ids: Optional[dict[int, set[str]]] = None,
    ) -> List[CapacityPlanAction]:
        """Record the locked lanes of a worker and put back the ones it no longer reports.

        Runs first for every plannable worker, locked or not. A lane put back
        loads with its recorded config, so it lands on the same GPUs with the
        same settings. A lane of a locked worker that slept before is put to
        sleep again once it runs.
        """
        if not any(pid == provider_id and entry[0] for (pid, _), entry in self._lock_cache().peek().items()):
            return []
        await self._retry_unsettled_refusals(provider_id)
        pending = self._restore_sleep_pending()
        async with self._restore_record_lock(provider_id):
            registry = self._registry
            snapshot = registry.peek_runtime_snapshot(provider_id) if registry is not None else None
            if snapshot is None:
                return []
            runtime_lanes = (snapshot.get("runtime") or {}).get("lanes") or []
            if not isinstance(runtime_lanes, list):
                return []
            present = {str(lane.get("lane_id")) for lane in runtime_lanes if isinstance(lane, dict)}
            # Read under the lock: a change waited for may have rewritten a record.
            locks = [
                (lane_id, revision, record)
                for (pid, lane_id), (locked, revision, record) in self._lock_cache().peek().items()
                if pid == provider_id and locked
            ]
            unloading: dict[str, list[float]] = {}
            # The re-sleeps due are those the current worker lock marks, also
            # after an orchestrator restart; an earlier lock's do not carry over.
            pending.difference_update({key for key in pending if key[0] == provider_id})
            for lock_id, _revision, record in locks:
                unloading.update(unloading_lanes(record))
                if lock_id == WORKER_LOCK_ID:
                    pending.update(
                        (provider_id, lid)
                        for lid, entry in (record or {}).items()
                        if isinstance(entry, dict) and entry.get(RESLEEP)
                    )
            # An unload is done once the lane is gone. It may wait behind
            # other commands for a long time, so only a definite failure
            # (unload_refused) brings the lane back into the records.
            done = {lane_id for lane_id in unloading if lane_id not in present}
            # Nightly owns recovery for its model. Keep its last serving
            # config in the lock record until Nightly settles and releases it.
            observed = {
                lane_id: entry
                for lane_id, entry in observed_lanes(runtime_lanes).items()
                if lane_id not in unloading
                and not benchmark_reservations.is_nightly_reserved(provider_id, entry["lane_config"]["model"])
            }
            records = []
            for lock_id, revision, record in locks:
                cleaned = {lane_id: entry for lane_id, entry in (record or {}).items() if lane_id not in done}
                new_record = updated_record(cleaned, observed, lock_id, self._kept_asleep(provider_id))
                if new_record != (record or {}):
                    await self._save_restore_record(provider_id, lock_id, revision, new_record)
                records.append((lock_id, new_record))
        ready = {
            str(lane.get("lane_id"))
            for lane in runtime_lanes
            if isinstance(lane, dict) and str(lane.get("runtime_state") or "") in {"loaded", "running"}
        }
        before = self._kept_asleep(provider_id)
        revisions = {lock_id: revision for lock_id, revision, _record in locks}
        actions = self._plan_restore(provider_id, records, observed, present, cycle_reserved_lane_ids, ready)
        for action in actions:
            # The lock the action serves: checked again right before dispatch.
            lock_id = WORKER_LOCK_ID if action.action != "load" else action.restore_lock
            action.restore_lock = (lock_id, revisions.get(lock_id))
        after = self._kept_asleep(provider_id)
        planned_sleeps = {a.lane_id for a in actions if a.action == "sleep_l1"}
        # A planned sleep keeps its mark until it is attempted (see the executor).
        set_on, set_off = after - before, before - after - planned_sleeps
        if (set_on or set_off) and not await self._mark_resleep(provider_id, set_on=set_on, set_off=set_off):
            # Without the mark, a restart would leave the sleeper awake: do not
            # load it yet, and try again next cycle.
            for lane_id in set_on:
                pending.discard((provider_id, lane_id))
            actions = [a for a in actions if not (a.action == "load" and a.lane_id in set_on)]
        return actions

    async def _mark_resleep(self, provider_id: int, set_on: set[str], set_off: set[str]) -> bool:
        """Persist which lanes of a locked worker still go back to sleep, before their loads go out.

        Returns whether the record holds the marks now.
        """
        async with self._restore_record_lock(provider_id):
            entry = self._lock_cache().peek().get((int(provider_id), WORKER_LOCK_ID))
            if entry is None or not entry[0] or not entry[2]:
                return not set_on
            record = {lane_id: dict(value) for lane_id, value in entry[2].items() if isinstance(value, dict)}
            for lane_id in set_on & set(record):
                record[lane_id][RESLEEP] = True
            for lane_id in set_off & set(record):
                record[lane_id].pop(RESLEEP, None)
            if record == entry[2]:
                return True
            return await self._save_restore_record(provider_id, WORKER_LOCK_ID, entry[1], record)

    def _restore_lock_holds(self, action: CapacityPlanAction) -> bool:
        """Whether a restore action is still wanted: its lock unchanged, and its record still asking for it.

        An operator may unload the lane, or a sleep may settle, while the
        action waits behind others in the cycle.
        """
        if not isinstance(action.restore_lock, tuple):
            return True
        lock_id, revision = action.restore_lock
        held = self._lock_cache().peek().get((int(action.provider_id), lock_id))
        if held is None or not held[0] or held[1] != revision:
            return False
        entry = (held[2] or {}).get(action.lane_id)
        if not isinstance(entry, dict) or UNLOADING in entry:
            return False
        return bool(entry.get(RESLEEP)) if action.action == "sleep_l1" else True

    def _kept_asleep(self, provider_id: int) -> set[str]:
        return {lane_id for pid, lane_id in self._restore_sleep_pending() if pid == provider_id}

    def _plan_restore(
        self,
        provider_id: int,
        records: list[tuple[str, dict]],
        observed: dict[str, dict],
        present: set[str],
        cycle_reserved_lane_ids: Optional[dict[int, set[str]]],
        ready: Optional[set[str]] = None,
    ) -> List[CapacityPlanAction]:
        """Loads for recorded lanes the worker does not report, then sleeps for those put back that slept."""
        pending = self._restore_sleep_pending()
        busy = self._claimed_load_lane_ids(provider_id)
        journal = getattr(self, "lane_restore", None)

        def journaled(lane_id: str) -> bool:
            """The calibration journal brings this lane back: one owner, so the planner does not."""
            return journal is not None and journal.owns(provider_id, lane_id)

        actions: List[CapacityPlanAction] = []
        planned: set[str] = set()
        worker = self._facade.get_provider_name(provider_id) or provider_id
        # Lanes that slept go first, and awake lanes on their GPUs wait until
        # they sleep again: before the restart they fit side by side only
        # because the sleepers held little memory, and an awake lane loaded
        # first could leave no room for a sleeper's full start.
        unsettled_gpus: set[int] | None = set()
        for lock_id, new_record in records:
            if lock_id != WORKER_LOCK_ID:
                continue
            for lane_id, entry in new_record.items():
                if not entry.get("sleeping"):
                    continue
                if lane_id in present and (provider_id, lane_id) not in pending:
                    continue  # back and asleep, or awake for good
                if (
                    lane_id not in present
                    and not journaled(lane_id)
                    and self._lane_is_in_load_failure_cooldown(provider_id, lane_id)
                ):
                    continue  # its load failed: do not hold the awake lanes back for it
                gpus = self._parse_restore_gpus(entry)
                unsettled_gpus = None if gpus is None or unsettled_gpus is None else unsettled_gpus | gpus
        for lock_id, new_record in sorted(records, key=lambda item: item[0] != WORKER_LOCK_ID):
            missing = sorted(missing_lanes(new_record, present), key=lambda item: not item[1].get("sleeping"))
            for lane_id, entry in missing:
                if lane_id in planned or lane_id in busy or journaled(lane_id):
                    continue
                lane_config = dict(entry["lane_config"])
                model_name = str(lane_config["model"])
                if benchmark_reservations.is_nightly_reserved(provider_id, model_name):
                    continue
                if not entry.get("sleeping") and self._overlaps(self._parse_restore_gpus(entry), unsettled_gpus):
                    continue
                if self._lane_is_in_load_failure_cooldown(provider_id, lane_id):
                    continue
                planned.add(lane_id)
                if cycle_reserved_lane_ids is not None:
                    cycle_reserved_lane_ids.setdefault(provider_id, set()).add(lane_id)
                actions.append(
                    CapacityPlanAction(
                        action="load",
                        provider_id=provider_id,
                        lane_id=lane_id,
                        model_name=model_name,
                        params=lane_config,
                        reason="Restoring a locked lane as it was before the worker restarted",
                        restore=True,
                        restore_lock=lock_id,
                    )
                )
                logger.info(
                    "Restoring lane %s (%s) on worker=%s on GPU(s) %s",
                    lane_id,
                    lane_config["model"],
                    worker,
                    lane_config.get("gpu_devices") or "chosen by the worker",
                )
                if lock_id == WORKER_LOCK_ID and entry.get("sleeping"):
                    pending.add((provider_id, lane_id))
        for key in [key for key in pending if key[0] == provider_id]:
            lane = observed.get(key[1])
            if key[1] in planned or lane is None:
                if key[1] not in present and key[1] not in planned:
                    pending.discard(key)  # neither running nor being put back
                continue
            if ready is not None and key[1] not in ready:
                continue  # still starting: sleep it once it serves
            # One attempt: a sleep that fails leaves the lane awake, which the
            # next report then records.
            pending.discard(key)
            if lane["sleeping"]:
                continue
            actions.append(
                CapacityPlanAction(
                    action="sleep_l1",
                    provider_id=provider_id,
                    lane_id=key[1],
                    model_name=str(lane["lane_config"]["model"]),
                    params={"level": 1},
                    reason="Restoring a locked worker: the lane slept before the worker restarted",
                    restore=True,
                )
            )
        return actions

    @staticmethod
    def _parse_restore_gpus(entry: dict) -> Optional[set[int]]:
        """GPUs of a recorded lane; None when it may use every GPU."""
        lane_config = entry.get("lane_config") or {}
        overrides = (lane_config.get("vllm_config") or {}).get("env_overrides") or {}
        raw = str(lane_config.get("gpu_devices") or "").replace(" ", "")
        remapped = (
            "CUDA_VISIBLE_DEVICES" in overrides or overrides.get("CUDA_DEVICE_ORDER", "PCI_BUS_ID") != "PCI_BUS_ID"
        )
        if remapped or raw.lower() in {"", "all"}:
            return None
        return {int(part) for part in raw.split(",") if part.isdigit()}

    @staticmethod
    def _overlaps(gpus: Optional[set[int]], others: Optional[set[int]]) -> bool:
        if others is not None and not others:
            return False
        return gpus is None or others is None or bool(gpus & others)

    async def _save_restore_record(self, provider_id: int, lock_id: str, revision: int, record: dict) -> bool:
        """Store a lock's record, in the table and then in memory, unless the lock changed meanwhile.

        Returns whether it was stored.
        """
        return await self._save_restore_records(provider_id, [(lock_id, revision, record)])

    async def _save_restore_records(self, provider_id: int, changes: list[tuple[str, int, dict]]) -> bool:
        """Store several locks' records of one worker, all or none. Returns whether they were stored."""
        if not changes:
            return True
        writer = getattr(self, "_lane_restore_writer", None)
        if writer is not None:
            try:
                rows = [(int(provider_id), lock_id, revision, record) for lock_id, revision, record in changes]
                if not await asyncio.to_thread(writer, rows):
                    return False  # unlocked or locked again since: the next read brings the new state
            except Exception:
                logger.warning("Could not store the restore records of worker=%s", provider_id, exc_info=True)
                return False

        def apply(locks: LaneLockState) -> LaneLockState:
            updated = dict(locks)
            for lock_id, revision, record in changes:
                key = (int(provider_id), lock_id)
                held = updated.get(key)
                if held is not None and held[0] and held[1] == revision:
                    updated[key] = (True, revision, record)
            return updated

        self._lock_cache().update(apply)
        return True

    async def unload_refused(self, provider_id: int, lane_id: str, attempt: float) -> None:
        """The worker refused the unload *attempt*: the lane stays, so record it again.

        Only that attempt's mark is cleared: a later unload of the lane keeps its own.
        A write that fails is retried every cycle until it lands.
        """
        key = (int(provider_id), lane_id, attempt)
        if await self._set_unloading(provider_id, lane_id, None, attempt=attempt):
            self._unsettled_refusals().discard(key)
        else:
            self._unsettled_refusals().add(key)

    def _unsettled_refusals(self) -> set[tuple[int, str, float]]:
        """Refused unload attempts whose mark could not be cleared yet."""
        return self.__dict__.setdefault("_unsettled_refusal_keys", set())

    async def _retry_unsettled_refusals(self, provider_id: int) -> None:
        for pid, lane_id, attempt in [key for key in self._unsettled_refusals() if key[0] == int(provider_id)]:
            await self.unload_refused(pid, lane_id, attempt)

    def _restoring_gpu_claims(self) -> dict[int, set[int]]:
        """GPUs of locked lanes a calibration stopped; no load takes them."""
        restore = getattr(self, "lane_restore", None)
        return restore.reserved_gpus() if restore is not None else {}

    async def forget_restored_lane(self, provider_id: int, lane_id: str) -> float:
        """Mark a lane an operator unloads on purpose: it is not put back.

        Called before the unload goes out, so no cycle puts the lane back in
        between. The mark is kept in the restore records, so it survives an
        orchestrator restart, and the lane leaves the records once the worker
        no longer reports it. Raises RestoreRecordError when a record could
        not be updated: the caller must not unload then, or the lane would be
        put back. Returns the attempt, which names this unload to unload_refused.
        The calibration journal entry goes after the record is written.
        """
        self._restore_sleep_pending().discard((int(provider_id), lane_id))
        attempt = time.time()
        # The write runs to its end even when the caller is cancelled: it may
        # already be committing, and a mark nobody knows of would keep the
        # live lane out of the records. A cancelled caller sends no unload,
        # so its attempt is cleared again before the cancellation goes on.
        marking = asyncio.ensure_future(self._set_unloading(provider_id, lane_id, attempt))
        try:
            marked = await asyncio.shield(marking)
        except asyncio.CancelledError:
            if await marking:
                await asyncio.shield(self.unload_refused(provider_id, lane_id, attempt))
            raise
        if not marked:
            raise RestoreRecordError(
                f"Lane {lane_id} is recorded to be restored after a restart, and the record could not "
                "be updated; it was not unloaded. Try again."
            )
        restore = getattr(self, "lane_restore", None)
        if restore is not None:
            # Like the mark: the journal cleanup runs to its end, and an unload that
            # does not go out (cancelled or failed) clears its mark again.
            cleanup = asyncio.ensure_future(asyncio.to_thread(restore.forget, int(provider_id), lane_id))
            try:
                await asyncio.shield(cleanup)
            except BaseException:
                await asyncio.gather(cleanup, return_exceptions=True)
                await asyncio.shield(self.unload_refused(provider_id, lane_id, attempt))
                raise
        return attempt

    async def _set_unloading(
        self, provider_id: int, lane_id: str, since: Optional[float], attempt: Optional[float] = None
    ) -> bool:
        """Set (or, with None, clear) the unloading mark of a lane in every lock that records it.

        Setting adds *since* as one more attempt; clearing removes *attempt*
        and keeps the mark while another attempt may still unload the lane.
        """
        changes: list[tuple[str, int, dict]] = []
        async with self._restore_record_lock(provider_id):
            for (pid, lock_id), (locked, revision, record) in list(self._lock_cache().peek().items()):
                if pid != int(provider_id) or not locked:
                    continue
                # A lock marks the lane it would record even before it has:
                # a worker lock every lane, a lane lock its own.
                if lane_id not in (record or {}) and (since is None or lock_id not in (WORKER_LOCK_ID, lane_id)):
                    continue
                current = (record or {}).get(lane_id, {})
                attempts = unload_attempts(current)
                if since is not None:
                    attempts = [*attempts, since]
                elif attempt is not None:
                    if attempt not in attempts:
                        continue  # that attempt was settled already
                    attempts = [a for a in attempts if a != attempt]
                else:
                    attempts = []
                entry = {k: v for k, v in current.items() if k != UNLOADING}
                if attempts:
                    entry[UNLOADING] = attempts
                if entry:
                    new_record = {**(record or {}), lane_id: entry}
                else:
                    # Only the mark was there: drop the entry, so the lane is recorded again.
                    new_record = {k: v for k, v in (record or {}).items() if k != lane_id}
                if new_record != record:
                    changes.append((lock_id, revision, new_record))
            # One write for every lock: an unload marked in some of them only
            # would keep the lane out of the records although none went out.
            return await self._save_restore_records(provider_id, changes)

    def _compute_lock_wake_actions(
        self,
        provider_id: int,
        lanes: List[LaneSchedulerSignals],
        cycle_planned_models: Optional[set[str]] = None,
    ) -> List[CapacityPlanAction]:
        """Wake locked lanes that are asleep.

        A lock means the lane stays warm, so one found asleep (it was asleep
        when it was locked, or an operator slept it on purpose) is woken. The
        wake goes through VRAM validation like any other; it never evicts.

        Every locked lane is considered on its own: the model-wide cycle set is
        only written here, never read. Reading it would let a locked copy on
        one worker whose wake fails VRAM validation suppress the wake of a
        locked copy on another worker that has the memory, every cycle.
        Writing it still keeps the demand pass from planning a second wake for
        the same model in this cycle, but only for a wake that fits the free
        VRAM now. One that does not fit is left to the demand pass: a request
        waiting for the model can still reclaim an idle unlocked lane and wake
        the locked one, instead of the standalone wake failing validation every
        cycle. The caller drops this wake when the demand pass plans the same.
        """
        actions: List[CapacityPlanAction] = []
        profiles = None
        capacity = None
        for lane in lanes:
            if not self.is_lane_locked(provider_id, lane.lane_id):
                continue
            if lane.sleep_state != "sleeping" and lane.runtime_state != "sleeping":
                continue
            if self._lane_is_in_wake_failure_cooldown(provider_id, lane.lane_id):
                continue
            actions.append(
                CapacityPlanAction(
                    action="wake",
                    provider_id=provider_id,
                    lane_id=lane.lane_id,
                    model_name=lane.model_name,
                    reason="Lane is locked warm",
                )
            )
            if cycle_planned_models is None:
                continue
            if profiles is None:
                profiles = self._safe_get_profiles(provider_id)
                capacity = self._safe_get_capacity(provider_id)
            if self._lock_wake_fits(provider_id, lane, profiles, capacity):
                cycle_planned_models.add(lane.model_name)
        return actions

    async def _locked_since_planning(self, action: CapacityPlanAction) -> bool:
        """Whether an operator locked the lane of this automatic sleep or stop.

        Read right before the command goes out: the drain ahead of it can wait
        up to a minute, long enough for an operator to lock the lane.
        """
        if action.operator_initiated:
            return False
        if action.restore and not self._restore_lock_holds(action):
            logger.info(
                "Aborting %s of lane %s on worker=%s: the lock that planned it changed while the lane drained",
                action.action,
                action.lane_id,
                self._facade.get_provider_name(action.provider_id) or action.provider_id,
            )
            return True
        if self.is_worker_locked(action.provider_id) and not (action.restore or MAINTENANCE_RECOVERY.get()):
            logger.info(
                "Aborting %s of lane %s on worker=%s: the worker was locked while the lane drained",
                action.action,
                action.lane_id,
                self._facade.get_provider_name(action.provider_id) or action.provider_id,
            )
            return True
        if not self.is_lane_locked(action.provider_id, action.lane_id):
            return False
        logger.info(
            "Aborting %s of lane %s on worker=%s: the lane was locked warm while it drained",
            action.action,
            action.lane_id,
            self._facade.get_provider_name(action.provider_id) or action.provider_id,
        )
        return True

    @staticmethod
    def _merge_lock_wakes(
        lock_wakes: List[CapacityPlanAction],
        demand_actions: List[CapacityPlanAction],
    ) -> List[CapacityPlanAction]:
        """One worker's lock wakes followed by its demand plan, each lane woken once.

        A locked lane the demand pass also wakes (after reclaiming room for it)
        keeps only the demand plan's wake, which runs after its victims.
        """
        demand_wakes = {a.lane_id for a in demand_actions if a.action == "wake"}
        return [a for a in lock_wakes if a.lane_id not in demand_wakes] + list(demand_actions)

    def _lock_wake_fits(self, provider_id: int, lane: LaneSchedulerSignals, profiles: dict, capacity) -> bool:
        """Whether waking this sleeping lane fits the free VRAM now.

        Checked on the lane's own GPUs when the snapshot reports them, since
        the wake reserves memory per GPU: free memory on another GPU does not
        help. Rough like the ranking otherwise: without a profile or a
        capacity reading the wake is assumed to fit, as before.
        """
        profile = profiles.get(lane.model_name) if profiles else None
        if profile is None or capacity is None:
            return True
        needed_mb = max(
            self._estimate_model_loaded_vram(profile) - float(profile.sleeping_residual_mb or 0.0),
            0.0,
        )
        gpu_ids = []
        for part in str(lane.gpu_devices or "").split(","):
            try:
                gpu_ids.append(int(part.strip()))
            except ValueError:
                continue
        per_gpu_free = self._get_per_gpu_free(provider_id) if gpu_ids else None
        if gpu_ids and per_gpu_free:
            per_gpu_needed = needed_mb / len(gpu_ids)
            return all(per_gpu_free.get(gpu, 0.0) >= per_gpu_needed for gpu in gpu_ids)
        return needed_mb <= float(getattr(capacity, "available_vram_mb", 0) or 0)

    def _model_inflight_without_other_lane(self, provider_id: int, model_name: str, lane_id: str) -> bool:
        """Whether taking ``lane_id`` away would strand requests reserved for its model.

        A request reserved for the model on this provider but not yet at the
        worker does not show in the lane's active_requests. If no other awake
        lane of the model on the provider can take it, sleeping ``lane_id``
        leaves it waiting for a wake.
        """
        try:
            reported = self._facade.get_inflight_request_count_by_model_name(model_name, provider_id)
        except Exception:  # noqa: BLE001
            reported = 0
        # Only a real count is trusted; a facade that cannot tell must not
        # keep lanes awake.
        inflight = reported if isinstance(reported, int) and not isinstance(reported, bool) else 0
        inflight += self._lane_waiter_count(provider_id, model_name)
        if inflight <= 0:
            return False
        for other in self._safe_get_lanes(provider_id):
            if other.lane_id == lane_id or other.model_name != model_name:
                continue
            if self.is_lane_marked_cold(provider_id, other.lane_id):
                continue
            if other.runtime_state in ("loaded", "running") and other.sleep_state != "sleeping":
                return False
        return True

    def _start_demand_drain(self, action: CapacityPlanAction) -> bool:
        """Drain one busy victim without blocking unrelated planner actions.

        The admission mark remains held for the configured stream budget,
        instead of being removed and retaken every short planner attempt.
        Existing requests are never killed to reclaim their GPU memory.
        """
        tasks = getattr(self, "_demand_drain_tasks", None)
        if tasks is None:
            tasks = self._demand_drain_tasks = {}
        key = (action.provider_id, action.lane_id)
        if key in tasks:
            return False
        budget = max(self.DRAIN_TIMEOUT_SECONDS, float(_LOGOSNODE_STREAM_TIMEOUT_SECONDS))
        action = copy.copy(action)
        action.params = {**(action.params or {}), "_drain_budget_s": budget}

        async def run() -> None:
            try:
                deadline = time.monotonic() + budget
                async with asyncio.timeout(budget):
                    async with self._lane_lock(*key):
                        if not self._is_plannable(action.provider_id):
                            return
                        await self._execute_action_with_confirmation(action, deadline=deadline)
            except TimeoutError:
                logger.warning("Demand drain reached its request budget: lane=%s", action.lane_id)
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("Demand drain failed for lane=%s", action.lane_id)
            finally:
                tasks.pop(key, None)
                if self._tick_event is not None:
                    self._tick_event.set()

        tasks[key] = asyncio.create_task(run())
        return True

    async def stop(self) -> None:
        """Stop the planner."""
        if self._task and not self._task.done():
            await cancel_and_wait(self._task)
            logger.info("Capacity planner stopped")
        drains = list(getattr(self, "_demand_drain_tasks", {}).values())
        for task in drains:
            task.cancel()
        if drains:
            await asyncio.gather(*drains, return_exceptions=True)
            self._demand_drain_tasks.clear()

    async def _run_loop(self) -> None:
        # Initial delay to let system settle.
        await asyncio.sleep(self._cycle_seconds)
        while True:
            try:
                await self._run_cycle()
                self._cycle_count += 1
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("Capacity planner cycle failed")

            # Wait for either the periodic timeout or an external tickle.
            # The tickle path lets a queued request wake us immediately
            # rather than wait the full cycle, which previously left a
            # request stuck for up to _cycle_seconds. asyncio.Event.set()
            # is idempotent, so multiple tickles between cycles coalesce
            # into one extra run.
            if self._tick_event is None:
                # Defensive: should never happen post-start(), but fall
                # back to plain sleep if it does.
                await asyncio.sleep(self._cycle_seconds)
                continue
            try:
                await asyncio.wait_for(
                    self._tick_event.wait(),
                    timeout=self._cycle_seconds,
                )
            except asyncio.TimeoutError:
                pass  # Periodic tick — normal path.
            self._tick_event.clear()

    def _is_plannable(self, provider_id: int) -> bool:
        """Return True when this cycle may act on *provider_id*.

        Three exclusions, all about acting on state that is transient by
        design:

        * No first status since connect — we don't know which lanes are
          already loaded, and acting on empty state can destroy them.
        * A calibration session is running — the worker frees all VRAM for
          its probes, so its idle lanes and large free VRAM are reserved,
          not available. A lane placed here would take the memory the
          probes need and make them fail.
        * The worker is cordoned — its container is about to be replaced, so
          a lane placed or woken here would be lost, and the requests it
          drains must not be disturbed. A peer takes the load meanwhile.
        """
        if benchmark_reservations.owner(provider_id, "*") is not None:
            return False
        if self._registry is None:
            return True
        if not self._registry.has_received_first_status(provider_id):
            return False
        if self._registry.is_cordoned(provider_id):
            return False
        return not self._registry.is_calibrating(provider_id)

    def _note_unplannable(self, provider_id: int) -> None:
        """Log a worker that has been skipped long enough to be a fault.

        Being unplannable is normal and short-lived — the seconds before a
        first status, the minutes of a calibration session. *Staying*
        unplannable is not: the worker's lanes were stopped and nothing is
        putting them back, which no other log line reports because the skip
        itself is the expected path. Say it out loud once it stops being
        plausible, then repeat on a cooldown so the outage is visible for as
        long as it lasts.

        A worker with no live session is excluded too, but that is reported
        everywhere already — the cycle panel prints it offline and the
        connected count is short. Warning about it would fire forever for any
        node that is simply switched off, and the point of this line is to
        surface the case nothing else names: a *connected* worker that no lane
        can be placed on. Its clock is reset so a reconnect starts fresh
        rather than inheriting the downtime.
        """
        registry = self._registry
        if registry is not None and not registry.is_provider_online(provider_id):
            self._clear_unplannable(provider_id)
            logger.debug("Skipping worker=%s: offline this cycle", provider_id)
            return
        if registry is not None and registry.is_cordoned(provider_id):
            # Expected for as long as the node manager takes to replace the container; it ends the cordon itself.
            self._clear_unplannable(provider_id)
            logger.debug("Skipping worker=%s: cordoned for a container replacement", provider_id)
            return
        now = time.time()
        first_seen = self._unplannable_since.setdefault(provider_id, now)
        worker = self._facade.get_provider_name(provider_id) or provider_id
        stuck_for = now - first_seen
        if stuck_for < _UNPLANNABLE_WARN_AFTER_SECONDS:
            logger.debug("Skipping worker=%s: not plannable this cycle", worker)
            return
        if now - self._unplannable_warned_at.get(provider_id, 0.0) < _UNPLANNABLE_WARN_EVERY_SECONDS:
            return
        self._unplannable_warned_at[provider_id] = now
        logger.warning(
            "worker=%s is connected but has been excluded from lane placement "
            "for %.0f min (calibrating=%s, first_status_received=%s) — no lane "
            "can be placed on it while this holds",
            worker,
            stuck_for / 60.0,
            registry.is_calibrating(provider_id) if registry else "n/a",
            registry.has_received_first_status(provider_id) if registry else "n/a",
        )

    def _clear_unplannable(self, provider_id: int) -> None:
        self._unplannable_since.pop(provider_id, None)
        self._unplannable_warned_at.pop(provider_id, None)

    async def _run_cycle(self) -> None:
        """Execute one planner cycle."""
        cycle_start = time.time()

        # Safety net: clean up any VRAM reservations leaked by crashed operations
        stale_count = self._vram_ledger.cleanup_stale(max_age_seconds=120.0)
        if stale_count > 0:
            logger.warning("Cleaned %d stale VRAM reservations", stale_count)
        # A load can spend a full command timeout starting and another
        # waiting for confirmation. Keep its reservation throughout both.
        stale_host_ram = self._host_ram_ledger.cleanup_stale(max_age_seconds=2 * self.LANE_LOAD_COMMAND_TIMEOUT_S + 60)
        if stale_host_ram > 0:
            logger.warning("Cleaned %d stale host-RAM reservations", stale_host_ram)

        self._demand.decay_all()
        await self._ensure_lane_locks_loaded()

        # Keep pending-capacity models alive in the demand signal. A model lands
        # in _pending_capacity when a request is actively waiting but its lane
        # couldn't be brought up on first try (no lane / needs eviction). The
        # planner is demand-driven (loads/wakes only when eff > floor), but the
        # original request's demand decays toward 0 while it waits, and the
        # pending-capacity retry only RE-HINTS the cycle (wakes it) without
        # adding demand — so a model that can't be placed immediately is hinted
        # forever yet never loaded, and the request starves in the context
        # resolver ("No logosnode lane available after retries"). Re-assert a
        # latent-demand tick each cycle so a pending model accumulates eff
        # (steady state LATENT_DEMAND_WEIGHT/(1-DECAY_FACTOR) ≈ 1.67 > load floor)
        # and actually gets loaded/woken. It leaves _pending_capacity once its
        # lane is ready, after which the demand decays away normally.
        for _pending_model in list(self._pending_capacity.keys()):
            self._demand.record_latent_demand(_pending_model)

        # Update demand gauges
        for model_name, score in self._demand.get_ranked_models():
            prom.DEMAND_SCORE.labels(model=model_name).set(score)
            prom.DEMAND_RAW_COUNT.labels(model=model_name).set(self._demand.get_raw_count(model_name))

        all_actions: List[CapacityPlanAction] = []
        # Phase 1.3: cycle-scoped tracking of planned cold-loads/wakes across
        # providers, so two providers don't independently agree to load the
        # same model in the same cycle.
        cycle_planned_models: set[str] = set()
        # The subset of that which was a *speculative additional lane* — not
        # a first lane serving demand. A first lane planned elsewhere must
        # suppress a second first lane, but an extra copy must not suppress
        # the demand-driven one on a worker without the model.
        cycle_planned_additional_models: set[str] = set()
        # Balance-wake tracking: at most one balance-wake per model per cycle,
        # so a saturated winner doesn't fan out wakes to every sleeping
        # replica at once (one extra replica per cycle is the escalation step;
        # the next cycle re-evaluates with the updated queues).
        cycle_balance_wake_models: set[str] = set()
        # Lane ids reserved per provider for this cycle: every id the worker
        # reports plus every id a load planned earlier in the same cycle
        # claimed. The replica suffix scheme is not unique across models
        # (planner-foo-2 is foo's replica 2 and foo-2's replica 1), so two
        # loads planned in one batch must never be handed the same id — the
        # demand and replication passes draw on this set instead of the
        # reported snapshot, which cannot show lanes that don't exist yet.
        cycle_reserved_lane_ids: dict[int, set[str]] = {}
        # GPUs claimed by queued first-lane wake/load planned earlier this cycle,
        # keyed by provider. Demand, capability-seed, and replication passes
        # share this so later free-VRAM speculation cannot treat the pre-plan
        # snapshot as still available on those devices.
        cycle_claimed_gpus_by_provider = self._restoring_gpu_claims()

        provider_ids = list(self._facade.provider_ids())
        # Sort providers by current queue pressure so the worker most under
        # load gets first crack at the cycle's planning budget. Without this
        # the iteration order is whatever provider_ids() returns (typically
        # registration order), which is arbitrary under contention.
        if self._cross_provider_dedup and self._uses_demand_ordering():

            def _provider_pressure(pid: int) -> int:
                try:
                    return self._facade.queue_manager.get_total_depth_by_provider(pid)
                except Exception:
                    return 0

            provider_ids.sort(key=_provider_pressure, reverse=True)
        self._log_cluster_summary(provider_ids)
        self._refresh_engine_cache_metrics(provider_ids)
        self._refresh_latency_store_metrics()

        # Cross-provider best-first ranking: pre-score every (provider,
        # model) candidate so the cheapest worker for each model wins,
        # regardless of iteration order. Without this, a worker that needs
        # a 90s cold-load can beat a worker that only needs a 2s wake just
        # because it was iterated first.
        best_provider_for_model: Optional[dict[str, int]] = None
        if self._cross_provider_best_first and self._uses_demand_ordering():
            ready_provider_ids = [
                pid for pid in provider_ids if self._is_plannable(pid) and not self.is_worker_locked(pid)
            ]
            best_provider_for_model = self._rank_providers_for_demanded_models(
                ready_provider_ids,
                self._demand.get_ranked_models(),
            )

        # Count loaded lanes per model across the entire cluster, once per
        # cycle. Consumed by:
        #   - replicas-first eviction (Pass 1 in the eviction picker),
        #   - speculative replication (skip models not loaded anywhere yet).
        # Only built when at least one consumer is enabled. It is never
        # mutated within the cycle: loads planned mid-cycle are not loaded
        # lanes — VRAM validation or dispatch can still drop them — and
        # counting them would let the eviction pass treat a model's only
        # live copy as a dispensable replica.
        cluster_lanes_by_model = (
            self._count_loaded_lanes_per_model()
            if (self._replica_first_eviction or self._replicate_on_free_vram)
            else None
        )

        for provider_id in provider_ids:
            # Skip providers that haven't sent their first status yet —
            # we don't know what lanes are already loaded and acting on
            # stale/empty state can destroy existing lanes.
            if not self._is_plannable(provider_id):
                self._note_unplannable(provider_id)
                continue
            self._clear_unplannable(provider_id)

            try:
                lanes = self._facade.get_all_provider_lane_signals(provider_id)
            except Exception:
                continue

            cycle_reserved_lane_ids.setdefault(provider_id, set()).update(lane.lane_id for lane in lanes)
            self._reconcile_load_failures(provider_id, lanes)
            self._update_idle_tracking(provider_id, lanes)
            self._record_kv_pressure_history(provider_id, lanes)
            restore_actions = await self._compute_restore_actions(provider_id, cycle_reserved_lane_ids)
            all_actions.extend(restore_actions)
            # A model being put back is planned here: no other pass loads it again.
            restored_models = {a.model_name for a in restore_actions if a.action == "load"}
            cycle_planned_models |= restored_models
            if self.is_worker_locked(provider_id):
                # An operator locked the worker: nothing loads, wakes, sleeps
                # or unloads there on its own, apart from putting it back the
                # way it was after a restart.
                continue
            all_actions.extend(self._compute_idle_actions(provider_id, lanes))
            lock_wakes = self._compute_lock_wake_actions(provider_id, lanes, cycle_planned_models)
            if self._uses_demand_ordering():
                demand_actions = self._compute_demand_actions(
                    provider_id,
                    lanes,
                    cycle_planned_models=cycle_planned_models,
                    cycle_planned_additional_models=cycle_planned_additional_models,
                    best_provider_for_model=best_provider_for_model,
                    cluster_lanes_by_model=cluster_lanes_by_model,
                    cycle_balance_wake_models=cycle_balance_wake_models,
                    cycle_reserved_lane_ids=cycle_reserved_lane_ids,
                    cycle_claimed_gpus_by_provider=cycle_claimed_gpus_by_provider,
                )
                if restored_models:
                    demand_actions = [
                        a for a in demand_actions if not (a.action == "load" and a.model_name in restored_models)
                    ]
                all_actions.extend(self._merge_lock_wakes(lock_wakes, demand_actions))
                all_actions.extend(self._compute_demand_drain_actions(provider_id, lanes))
            else:
                all_actions.extend(lock_wakes)
            # TODO: KV fleet rebalancing disabled — was computing budgets from total
            # worker VRAM instead of per-lane GPU VRAM, causing OOM on reconfigure.
            # Re-enable after the per-GPU fix is verified in production.
            # all_actions.extend(self._compute_fleet_kv_allocation(provider_id, lanes))
            # Execute any deferred KV reconfigs for lanes that have gone idle
            # all_actions.extend(self._flush_deferred_kv_reconfigs(provider_id, lanes))

        if not self._uses_demand_ordering():
            all_actions.extend(
                self._compute_simple_cycle_actions(
                    provider_ids,
                    cycle_planned_models,
                    cycle_reserved_lane_ids,
                    cycle_claimed_gpus_by_provider,
                    prior_activations={a.provider_id for a in all_actions if a.action in {"load", "wake"}},
                )
            )

        # Speculative replication: after the per-provider demand pass, look
        # for hot models that have a single (or few) loaded copy and idle
        # workers with capability + free VRAM. Emits one replica load per
        # model per cycle, no eviction. On by default; opt out via
        # LOGOS_REPLICATE_ON_FREE_VRAM=false.
        if self._uses_demand_ordering() and self._replicate_on_free_vram and cluster_lanes_by_model is not None:
            all_actions.extend(
                self._compute_replication_actions(
                    [pid for pid in provider_ids if not self.is_worker_locked(pid)],
                    self._demand.get_ranked_models(),
                    cluster_lanes_by_model,
                    cycle_planned_models,
                    cycle_planned_additional_models,
                    cycle_reserved_lane_ids,
                    cycle_claimed_gpus_by_provider,
                )
            )

        if all_actions:
            self._log_action_plan(all_actions)

        validated = self._validate_vram_budget(all_actions)
        if not self._uses_demand_ordering():
            # A rejected restore releases the model for FIFO placement on other
            # eligible workers. Never allocate a second lane around a local pin.
            serving = {a.model_name for a in validated if a.action in {"load", "wake"}}
            refused: dict[str, set[int]] = {}
            for action in all_actions:
                if action.restore and action.action == "load" and action.model_name not in serving:
                    refused.setdefault(action.model_name, set()).add(action.provider_id)
            if refused:
                used = {a.provider_id for a in validated}
                fallback = self._compute_simple_cycle_actions(
                    provider_ids,
                    serving,
                    cycle_reserved_lane_ids,
                    cycle_claimed_gpus_by_provider,
                    refused_restores=refused,
                    used_providers=used,
                )
                admitted = self._validate_vram_budget(fallback)
                placed = {a.provider_id for a in admitted if a.action in {"load", "wake"}}
                validated.extend(a for a in admitted if a.provider_id in placed)

        for action in validated:
            key = (action.provider_id, action.lane_id)
            if key in getattr(self, "_demand_drain_tasks", {}):
                continue
            if (action.params or {}).get("_drain_target_model"):
                self._start_demand_drain(action)
                continue
            try:
                # Acquire per-lane lock so concurrent operations on the same
                # lane are serialized, but unrelated lanes remain unblocked.
                async with self._lane_lock(action.provider_id, action.lane_id):
                    # Re-check under the lock: actions execute sequentially and
                    # a cold load takes ~90s, so a calibration session can start
                    # after this action was planned. Acting on the stale verdict
                    # would place the very lane the guard exists to prevent.
                    if benchmark_reservations.owner(action.provider_id, action.model_name) is not None:
                        continue
                    if not self._is_plannable(action.provider_id):
                        logger.info(
                            "Dropping planned %s on worker=%s model=%s lane=%s: "
                            "provider became unplannable after planning",
                            action.action,
                            self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            action.model_name,
                            action.lane_id,
                        )
                        continue
                    await self._execute_action_with_confirmation(action)
                prom.CAPACITY_PLANNER_ACTIONS_TOTAL.labels(action=action.action).inc()
            except Exception:
                logger.exception(
                    "Failed to execute capacity action: %s on worker=%s model=%s lane=%s",
                    action.action,
                    self._facade.get_provider_name(action.provider_id) or action.provider_id,
                    action.model_name,
                    action.lane_id,
                )

        prom.CAPACITY_PLANNER_CYCLE_DURATION_SECONDS.observe(time.time() - cycle_start)

    def _refresh_engine_cache_metrics(self, provider_ids: List[int]) -> None:
        """Publish per-(provider, model) prefix-cache and MTP-acceptance rates.

        Feeds the ``logos_prefix_cache_hit_rate`` / ``logos_mtp_acceptance_rate``
        gauges from the workers' lane backend metrics. Aggregation mirrors the
        live-statistics payload: the prefix hit rate is the plain mean across
        the model's lanes, while the MTP acceptance rate is token-weighted
        (sum of accepted / sum of draft tokens), because an unweighted mean of
        per-lane rates misstates the model rate when lanes see different
        draft volumes. Pairs with no lanes this cycle are retired by the
        publish helper.
        """
        entries: list[tuple[str, str, float | None, float | None]] = []
        for pid in provider_ids:
            snap = self._registry.peek_runtime_snapshot(pid) if self._registry else None
            if snap is None:
                continue
            provider_name = self._facade.get_provider_name(pid) or str(pid)
            runtime = snap.get("runtime") or {}
            lanes = runtime.get("lanes")
            per_model: dict[str, dict[str, float]] = {}
            for lane in lanes if isinstance(lanes, list) else []:
                if not isinstance(lane, dict):
                    continue
                model = str(lane.get("model") or "").strip()
                if not model:
                    continue
                backend_metrics = lane.get("backend_metrics") if isinstance(lane.get("backend_metrics"), dict) else {}
                agg = per_model.setdefault(
                    model, {"prefix_sum": 0.0, "prefix_count": 0.0, "mtp_draft": 0.0, "mtp_accepted": 0.0}
                )
                prefix_rate = lane_metric_float(backend_metrics.get("prefix_cache_hit_rate"))
                if prefix_rate is not None:
                    agg["prefix_sum"] += prefix_rate
                    agg["prefix_count"] += 1
                mtp_draft = lane_metric_float(backend_metrics.get("mtp_draft_tokens_total")) or 0.0
                mtp_accepted = lane_metric_float(backend_metrics.get("mtp_accepted_tokens_total")) or 0.0
                agg["mtp_draft"] += mtp_draft
                agg["mtp_accepted"] += mtp_accepted
            for model, agg in per_model.items():
                prefix_rate = agg["prefix_sum"] / agg["prefix_count"] if agg["prefix_count"] > 0 else None
                mtp_rate = agg["mtp_accepted"] / agg["mtp_draft"] if agg["mtp_draft"] > 0 else None
                entries.append((model, provider_name, prefix_rate, mtp_rate))
        prom.update_engine_cache_metrics(entries)

    def _refresh_latency_store_metrics(self) -> None:
        """Publish EWMA learned-latency gauges from the latency store."""
        if getattr(self, "_latency_store", None) is None:
            return
        try:
            rows = self._latency_store.snapshot_metrics(
                get_provider_name=lambda pid: self._facade.get_provider_name(pid)
            )
            prom.update_latency_store_metrics(rows)
        except Exception:
            logger.debug("Failed to refresh latency store metrics", exc_info=True)

    def _log_cluster_summary(self, provider_ids: List[int]) -> None:
        """Print a colored cluster overview for the current planner cycle."""
        lines: list[str] = []
        connected = 0
        total_used_vram = 0.0
        total_free_vram = 0.0
        state_counts: dict[str, int] = {}
        for pid in provider_ids:
            snap = self._registry.peek_runtime_snapshot(pid) if self._registry else None
            if snap is None:
                name = self._facade.get_provider_name(pid) or "?"
                lines.append(f"{paint('⊘', RED)} provider={paint(name, BOLD)} {paint('offline', DIM)}")
                continue

            connected += 1
            rt = snap.get("runtime") or {}
            worker_id = snap.get("worker_id", "?")
            caps = sorted(snap.get("capabilities_models") or [])
            cap = rt.get("capacity") or {}
            lanes_list = rt.get("lanes") or []
            total_vram = (rt.get("devices") or {}).get("total_memory_mb", 0)
            free_vram = cap.get("free_memory_mb", 0)
            total_used_vram += total_vram - free_vram
            total_free_vram += free_vram
            host_mem = rt.get("host_memory") or {}
            host_total_mb = float(host_mem.get("total_mb") or 0.0)
            host_used_mb = float(host_mem.get("used_mb") or 0.0)
            for lane in lanes_list if isinstance(lanes_list, list) else []:
                if isinstance(lane, dict):
                    rs = str(lane.get("runtime_state") or "unknown")
                    state_counts[rs] = state_counts.get(rs, 0) + 1
            heartbeat_age_s = self._heartbeat_age_seconds(snap.get("last_heartbeat"))
            worker_color = GREEN if heartbeat_age_s <= 15 else YELLOW if heartbeat_age_s <= 30 else RED

            header = (
                f"{paint('●', worker_color)} provider={paint(str(worker_id), BOLD)} "
                f"status={paint('active', worker_color)} hb={heartbeat_age_s:.0f}s "
                f"vram={paint(format_memory_usage(total_vram - free_vram, total_vram), BOLD)}"
            )
            if host_total_mb > 0:
                header += f" ram={paint(format_memory_usage(host_used_mb, host_total_mb), BOLD)}"
            lines.append(header)
            capabilities_text = ", ".join(caps) if caps else "none"
            lines.extend(wrap_plain(f"capabilities: {capabilities_text}", indent="    "))

            lane_count = int(cap.get("lane_count", len(lanes_list)) or len(lanes_list))
            loaded_count = int(cap.get("loaded_lane_count", 0) or 0)
            sleeping_count = int(cap.get("sleeping_lane_count", 0) or 0)
            active_requests = int(cap.get("active_requests", 0) or 0)
            lines.append(
                f"    lanes={lane_count} loaded={loaded_count} sleeping={sleeping_count} active_requests={active_requests}"  # noqa: E501
            )

            if not isinstance(lanes_list, list) or not lanes_list:
                lines.append(f"    {paint('no lanes reported', DIM)}")
                continue

            for lane in sorted(lanes_list, key=self._lane_log_sort_key):
                if not isinstance(lane, dict):
                    continue
                lines.extend(self._format_runtime_lane_lines(lane, indent="    "))

        lines.append(paint(f"Workers connected: {connected}/{len(provider_ids)}", DIM))
        logger.info(
            render_section(
                f"Planner Cycle {self._cycle_count}",
                lines,
                accent=CYAN,
            )
        )

        # Update Prometheus gauges
        prom.WORKER_NODES_CONNECTED.set(connected)
        prom.WORKER_VRAM_USED_MB.set(total_used_vram)
        prom.WORKER_VRAM_FREE_MB.set(total_free_vram)
        for state in (
            "cold",
            "starting",
            "loaded",
            "running",
            "sleeping",
            "stopped",
            "error",
        ):
            prom.WORKER_LANES_BY_STATE.labels(state=state).set(state_counts.get(state, 0))

    @staticmethod
    def _heartbeat_age_seconds(last_heartbeat: Any) -> float:
        """Return heartbeat age in seconds from an ISO timestamp."""
        if not isinstance(last_heartbeat, str) or not last_heartbeat.strip():
            return 0.0
        try:
            parsed = datetime.fromisoformat(last_heartbeat.replace("Z", "+00:00"))
        except ValueError:
            return 0.0
        if parsed.tzinfo is None:
            parsed = parsed.replace(tzinfo=timezone.utc)
        return max(0.0, time.time() - parsed.timestamp())

    @staticmethod
    def _lane_log_sort_key(lane: dict[str, Any]) -> tuple[int, str]:
        """Prefer warmer lanes first in cycle summaries."""
        runtime_state = str(lane.get("runtime_state") or "")
        order = {
            "running": 0,
            "loaded": 1,
            "sleeping": 2,
            "starting": 3,
            "cold": 4,
            "stopped": 5,
            "error": 6,
        }
        return (order.get(runtime_state, 99), str(lane.get("lane_id") or ""))

    def _format_runtime_lane_lines(self, lane: dict[str, Any], *, indent: str) -> list[str]:
        """Render a single runtime lane into concise, wrapped log lines."""
        lane_id = str(lane.get("lane_id") or "?")
        model = str(lane.get("model") or "?")
        runtime_state = str(lane.get("runtime_state") or "?")
        sleep_state = str(lane.get("sleep_state") or "?")
        active_requests = int(lane.get("active_requests", 0) or 0)
        effective_vram_mb = float(lane.get("effective_vram_mb", 0.0) or 0.0)
        backend_metrics = lane.get("backend_metrics") if isinstance(lane.get("backend_metrics"), dict) else {}
        lane_config = lane.get("lane_config") if isinstance(lane.get("lane_config"), dict) else {}

        queue_waiting = lane_metric_float(backend_metrics.get("queue_waiting"))
        requests_running = lane_metric_float(backend_metrics.get("requests_running"))
        if requests_running is None:
            requests_running = float(active_requests)
        cache_pressure = lane_metric_float(
            backend_metrics.get("gpu_cache_usage_percent", backend_metrics.get("gpu_cache_usage_perc"))
        )
        ttft_p95 = lane_ttft_p95_seconds(backend_metrics)
        prefix_hit = lane_metric_float(backend_metrics.get("prefix_cache_hit_rate"))
        gpu_devices = (
            lane_config.get("gpu_devices") or lane.get("gpu_devices") or lane.get("effective_gpu_devices") or "-"
        )

        queue_text = f"{queue_waiting:.1f}" if queue_waiting is not None else "--"
        running_text = f"{requests_running:.1f}" if requests_running is not None else "--"
        cache_text = f"{cache_pressure:.0f}%" if cache_pressure is not None else "--"
        ttft_text = f"{ttft_p95:.2f}s" if ttft_p95 is not None else "--"
        prefix_text = f"{prefix_hit:.0%}" if prefix_hit is not None else "--"

        lines = [f"{indent}{paint('▸', GREEN if runtime_state in {'loaded', 'running'} else YELLOW)} {lane_id}"]
        lines.extend(wrap_plain(f"model: {model}", indent=f"{indent}  "))
        lines.append(
            f"{indent}  state={format_state(runtime_state, sleep_state)} "
            f"mem={format_bytes(effective_vram_mb)} gpus={gpu_devices}"
        )
        demand_score = self._demand.get_score(model)
        demand_text = f"{demand_score:.2f}" if demand_score > 0 else "0"
        lines.append(
            f"{indent}  active={active_requests} run={running_text} "
            f"queue={queue_text} kv_cache={cache_text} ttft_p95={ttft_text} "
            f"prefix_hit={prefix_text} demand={demand_text}"
        )
        return lines

    def _log_action_plan(self, actions: list[CapacityPlanAction]) -> None:
        """Render pending planner actions as a separate log section."""
        lines: list[str] = []
        action_colors = {
            "load": GREEN,
            "wake": GREEN,
            "sleep_l1": YELLOW,
            "sleep_l2": YELLOW,
            "stop": RED,
            "reconfigure_kv_cache": CYAN,
        }
        for action in actions:
            color = action_colors.get(action.action, CYAN)
            pname = self._facade.get_provider_name(action.provider_id) or str(action.provider_id)
            lines.append(
                f"{paint('→', color)} {paint(action.action, color, BOLD)} " f"provider={pname} lane={action.lane_id}"
            )
            lines.extend(wrap_plain(f"model: {action.model_name}", indent="    "))
            lines.extend(wrap_plain(f"reason: {action.reason}", indent="    "))
        logger.info(
            render_section(
                f"Planner Actions · cycle {self._cycle_count} · {len(actions)} change(s)",
                lines,
                accent=CYAN,
            )
        )

    async def prepare_lane_for_request(
        self,
        provider_id: int,
        model_name: str,
        timeout_seconds: float = 180.0,
    ) -> dict[str, Any] | None:
        """Signal the planner that a request is queued for this model.

        Previously this method ran a parallel capacity-preparation pipeline
        (wake, cold-load, reclaim) racing the periodic cycle for the
        provider lock. That second path bypassed the cycle's competitive-
        ratio fairness rule, so a request for a low-demand model could win
        the lock against a high-demand one waiting in the cycle, causing
        starvation under load.

        The unified design uses the periodic cycle as the single
        decision-maker. This method now just tickles the cycle so it
        acts on the freshly-queued demand within milliseconds, and
        returns immediately — the queued request future is resolved by
        `_dispatch_next_queued_request` once the lane comes up.

        timeout_seconds is preserved for signature compatibility but no
        longer used; the request itself enforces its own timeout via
        `_queue_and_wait`.
        """
        if self._registry and not self._registry.has_received_first_status(provider_id):
            logger.info(
                "Deferring capacity hint for worker=%s model=%s: " "waiting for first status report after connect",
                self._facade.get_provider_name(provider_id) or provider_id,
                model_name,
            )
            return None
        self.hint_capacity_needed(model_name, provider_id=provider_id)
        return None

    async def prepare_benchmark_lane(
        self,
        provider_id: int,
        model_name: str,
        timeout_seconds: float = 600.0,
    ) -> bool:
        """Prepare a benchmark model and drain existing traffic before measurement."""
        self._refuse_benchmark_on_locked_worker(provider_id)
        if self._registry and not self._registry.has_received_first_status(provider_id):
            raise RuntimeError(f"Worker {provider_id} has not reported its status yet. Retry after it connects.")

        pinned = self._require_benchmark_lane_pin(provider_id, model_name)
        target = self._pick_request_target_lane(provider_id, model_name)
        if target is not None and self._benchmark_lane_is_ready(target):
            await self._drain_benchmark_lane(provider_id, model_name, target.lane_id, timeout_seconds)
            self._require_benchmark_lane_pin(provider_id, model_name, pinned)
            return True
        if target is not None and target.runtime_state == "starting":
            await self._wait_for_benchmark_lane_ready(provider_id, model_name, timeout_seconds, lane_id=pinned)
        elif pinned is not None:
            raise RuntimeError(f"Nightly benchmark lane '{pinned}' on worker {provider_id} is no longer ready.")
        elif target is not None and target.runtime_state in {"sleeping", "cold"}:
            await self._prepare_existing_lane(provider_id, model_name, target, timeout_seconds, raise_on_failure=True)
        else:
            await self._cold_load_for_request(provider_id, model_name, timeout_seconds, raise_on_failure=True)

        self._require_benchmark_lane_pin(provider_id, model_name, pinned)
        target = self._pick_request_target_lane(provider_id, model_name)
        if target is None or not self._benchmark_lane_is_ready(target):
            state = target.runtime_state if target is not None else "missing"
            raise RuntimeError(f"Benchmark model '{model_name}' on worker {provider_id} is not ready (state: {state}).")
        await self._drain_benchmark_lane(provider_id, model_name, target.lane_id, timeout_seconds)
        self._require_benchmark_lane_pin(provider_id, model_name, pinned)
        return True

    @staticmethod
    def _require_benchmark_lane_pin(provider_id: int, model_name: str, expected: str | None = None) -> str | None:
        pinned = benchmark_reservations.pinned_lane(provider_id, model_name)
        if (NIGHTLY_CONTEXT.get() and pinned is None) or (expected is not None and pinned != expected):
            raise RuntimeError(
                f"Nightly benchmark for '{model_name}' on worker {provider_id} no longer owns its pinned lane"
            )
        return pinned

    def _refuse_benchmark_on_locked_worker(self, provider_id: int) -> None:
        """A benchmark wakes, loads, reconfigures and drains lanes, which a locked worker does not allow."""
        if self.is_worker_locked(provider_id) and not MAINTENANCE_RECOVERY.get():
            worker = self._facade.get_provider_name(provider_id) or provider_id
            raise RuntimeError(f"Worker {worker} is locked. Unlock it to run a benchmark there.")

    async def _drain_benchmark_lane(
        self, provider_id: int, model_name: str, lane_id: str, timeout_seconds: float
    ) -> None:
        if benchmark_reservations.owner(provider_id, model_name) is None:
            return
        deadline = time.monotonic() + timeout_seconds
        # A recovery restores production settings; the requests it waits for are
        # the worker's, and _drain_lane reads those. The local counter can stay
        # above zero after a request ended and would hold the recovery forever.
        while not MAINTENANCE_RECOVERY.get() and self._facade.model_inflight_requests(provider_id, model_name) > 0:
            if time.monotonic() >= deadline:
                raise RuntimeError("Timed out waiting for existing requests on the benchmark lane to finish")
            await asyncio.sleep(0.2)
        if not await self._drain_lane(provider_id, lane_id, max(0, deadline - time.monotonic())):
            raise RuntimeError("Timed out waiting for existing requests on the benchmark lane to finish")

    async def prepare_configured_benchmark_lane(
        self,
        provider_id: int,
        model_name: str,
        overrides,
        timeout_seconds: float = 600.0,
        progress_callback: Callable[[str], None] | None = None,
        *,
        baseline_config: dict | None = None,
    ) -> bool:
        """Reuse an idle vLLM lane when it already matches, or reload and confirm the requested settings."""
        self._refuse_benchmark_on_locked_worker(provider_id)
        from logos.benchmarks.guidellm_runner import (
            apply_serving_overrides,
            benchmark_model_lane,
            lane_serving_configuration,
        )
        from logos.benchmarks.worker_limits import validate_worker_overrides, worker_limits

        pinned = self._require_benchmark_lane_pin(provider_id, model_name)
        validate_worker_overrides(
            overrides,
            worker_limits(
                self._registry.peek_runtime_snapshot(provider_id),
                model_name,
                lane_id=pinned,
                baseline_config=baseline_config,
            ),
            nightly=baseline_config is not None,
        )

        target = self._pick_request_target_lane(provider_id, model_name)
        recovering = False
        if target is None:
            target = next(
                (
                    lane
                    for lane in self._safe_get_lanes(provider_id)
                    if lane.model_name == model_name
                    and lane.runtime_state in {"error", "stopped"}
                    and (pinned is None or lane.lane_id == pinned)
                ),
                None,
            )
            recovering = target is not None
        # A failed lane must receive the corrected configuration before another
        # startup attempt; starting the old configuration can fail indefinitely.
        if not recovering:
            if not await self.prepare_benchmark_lane(provider_id, model_name, timeout_seconds):
                return False
            self._require_benchmark_lane_pin(provider_id, model_name, pinned)
            target = self._pick_request_target_lane(provider_id, model_name)
        if target is None:
            raise RuntimeError(
                f"Benchmark model '{model_name}' disappeared from worker {provider_id} before reconfiguration."
            )
        if recovering:
            await self._drain_benchmark_lane(provider_id, model_name, target.lane_id, timeout_seconds)
        async with self._lane_lock(provider_id, target.lane_id):
            self._require_benchmark_lane_pin(provider_id, model_name, pinned)
            snapshot = self._registry.peek_runtime_snapshot(provider_id) or {}
            lane = (
                benchmark_model_lane(snapshot, model_name, lane_id=pinned)
                if pinned is not None
                else next(
                    (
                        lane
                        for lane in (snapshot.get("runtime") or {}).get("lanes", [])
                        if lane.get("lane_id") == target.lane_id
                    ),
                    None,
                )
            )
            config = (lane or {}).get("lane_config") or {}
            if not config.get("vllm"):
                raise RuntimeError("Serving overrides require an existing vLLM lane on this worker")
            validate_worker_overrides(
                overrides,
                worker_limits(snapshot, model_name, lane=lane, baseline_config=baseline_config),
                nightly=baseline_config is not None,
            )
            current = config.get("vllm_config") or {}
            if pinned is not None and not recovering and baseline_config is None:
                requested = overrides.model_dump(exclude_none=True)
                live = lane_serving_configuration(lane)
                # Batching flags may use a different spelling in the saved lane
                # config. A matching Nightly baseline should keep this process.
                if requested.keys() <= {"max_num_seqs", "max_num_batched_tokens"} and all(
                    live.get(key) == value for key, value in requested.items()
                ):
                    return True
            # Nightly candidates are relative to the original lane, including omitted automatic values.
            updated = apply_serving_overrides(current if baseline_config is None else baseline_config, overrides)
            if updated == current and not recovering:
                return True
            self._hold_lane_cold(provider_id, target.lane_id)
            try:
                if progress_callback is not None:
                    progress_callback("reconfiguring_worker")
                result = await self._registry.send_command(
                    provider_id,
                    "reconfigure_lane",
                    {
                        "lane_id": target.lane_id,
                        "updates": {"vllm_config": updated},
                        "require_idle": True,
                        **({"force_restart": True} if recovering else {}),
                        **({"nightly_gpu_budget": True} if pinned is not None else {}),
                    },
                    timeout_seconds=int(timeout_seconds),
                )
                reported = (result.get("lane_config") or {}).get("vllm_config")
                if not isinstance(reported, dict):
                    raise RuntimeError("Worker did not return its vLLM configuration after the model restart.")
                differences = [
                    f"{key}: requested {value!r}, reported {reported.get(key)!r}"
                    for key, value in updated.items()
                    if reported.get(key) != value
                ]
                if differences:
                    raise RuntimeError("Worker did not apply the requested vLLM settings: " + "; ".join(differences))
                if progress_callback is not None:
                    progress_callback("waiting_for_model")
                # The command already returned the applied configuration. Only
                # wait for the next status report here, not another full startup timeout.
                confirmation_timeout = min(timeout_seconds, 30.0)
                deadline = time.monotonic() + confirmation_timeout
                while time.monotonic() < deadline:
                    self._require_benchmark_lane_pin(provider_id, model_name, pinned)
                    snapshot = self._registry.peek_runtime_snapshot(provider_id) or {}
                    lanes = (snapshot.get("runtime") or {}).get("lanes", [])
                    lane = next(
                        (
                            item
                            for item in lanes
                            if item.get("lane_id") == target.lane_id
                            and (pinned is None or item.get("model") == model_name)
                        ),
                        {},
                    )
                    actual = (lane.get("lane_config") or {}).get("vllm_config") or {}
                    if all(actual.get(key) == value for key, value in updated.items()):
                        break
                    await asyncio.sleep(1)
                else:
                    raise RuntimeError(
                        f"Worker {provider_id} applied the vLLM settings but did not report them "
                        f"within {confirmation_timeout:g} seconds. Check its connection."
                    )
            finally:
                self._release_lane_cold(provider_id, target.lane_id)
        self._require_benchmark_lane_pin(provider_id, model_name, pinned)
        return await self.prepare_benchmark_lane(provider_id, model_name, timeout_seconds)

    @staticmethod
    def _benchmark_lane_is_ready(target: LaneSchedulerSignals) -> bool:
        return target.runtime_state in {"loaded", "running"} and target.sleep_state != "sleeping"

    async def _wait_for_benchmark_lane_ready(
        self,
        provider_id: int,
        model_name: str,
        timeout_seconds: float,
        *,
        lane_id: str | None = None,
    ) -> bool:
        """Wait for an already-starting lane instead of issuing a duplicate load."""
        deadline = time.monotonic() + timeout_seconds
        while True:
            matching_lanes = [
                lane
                for lane in self._safe_get_lanes(provider_id)
                if lane.model_name == model_name and (lane_id is None or lane.lane_id == lane_id)
            ]
            target = best_lane([lane for lane in matching_lanes if lane.runtime_state not in {"stopped", "error"}])
            if target is not None:
                if target.runtime_state in {"loaded", "running"} and target.sleep_state != "sleeping":
                    return True
                if target.runtime_state in {"cold", "sleeping"}:
                    raise RuntimeError(
                        f"Benchmark model '{model_name}' on worker {provider_id} stopped starting "
                        f"and entered state '{target.runtime_state}'."
                    )
            elif any(lane.runtime_state in {"stopped", "error"} for lane in matching_lanes):
                raise RuntimeError(
                    f"Benchmark model '{model_name}' failed to start on worker {provider_id}. Check its model logs."
                )

            remaining = deadline - time.monotonic()
            if remaining <= 0:
                raise RuntimeError(
                    f"Benchmark model '{model_name}' on worker {provider_id} did not become ready "
                    f"within {timeout_seconds:g} seconds."
                )
            await asyncio.sleep(min(1.0, remaining))

    async def _prepare_existing_lane(
        self,
        provider_id: int,
        model_name: str,
        target: LaneSchedulerSignals,
        timeout_seconds: float,
        allow_reclaim: bool = True,
        *,
        raise_on_failure: bool = False,
    ) -> dict[str, Any] | None:
        """Wake or prepare an existing lane for a request."""

        def failed(reason: str) -> None:
            if raise_on_failure:
                raise RuntimeError(f"Benchmark model '{model_name}' on worker {provider_id}: {reason}")
            return None

        profile = self._safe_get_profiles(provider_id).get(model_name)
        if target.runtime_state == "sleeping" and self._lane_is_in_wake_failure_cooldown(provider_id, target.lane_id):
            logger.info(
                "Skipping wake retry for lane %s on worker=%s: recent wake failure cooldown active",
                target.lane_id,
                self._facade.get_provider_name(provider_id) or provider_id,
            )
            return failed("A recent wake attempt failed; wait for the retry cooldown to expire.")
        if target.runtime_state in {"sleeping", "cold"}:
            ok = await self._ensure_request_capacity(
                provider_id=provider_id,
                target=target,
                profile=profile,
                timeout_seconds=timeout_seconds,
                allow_reclaim=allow_reclaim,
            )
            if not ok:
                if allow_reclaim and not raise_on_failure:
                    self._pending_capacity[model_name] = (provider_id, time.time())
                return failed("Could not make enough GPU capacity available to wake the model.")

        if target.runtime_state == "sleeping":
            async with self._lane_lock(provider_id, target.lane_id):
                # Re-check lane state after acquiring lock — a concurrent task
                # may have already woken this lane while we waited for the lock.
                current_lanes = self._safe_get_lanes(provider_id)
                current_target = next(
                    (lane for lane in current_lanes if lane.lane_id == target.lane_id),
                    None,
                )
                if current_target is not None and current_target.runtime_state not in (
                    "sleeping",
                    "cold",
                ):
                    logger.info(
                        "Lane %s already awake (state=%s) after acquiring lock, skipping wake",
                        target.lane_id,
                        current_target.runtime_state,
                    )
                else:
                    woke = await self._execute_action_with_confirmation(
                        CapacityPlanAction(
                            action="wake",
                            provider_id=provider_id,
                            lane_id=target.lane_id,
                            model_name=model_name,
                            reason="Request-time wake for selected sleeping lane",
                        ),
                        timeout_seconds=max(timeout_seconds, self.REQUEST_WAKE_TIMEOUT_SECONDS),
                    )
                    if not woke:
                        return failed(
                            "The worker did not confirm that the model woke successfully. Check its model logs."
                        )

        try:
            return await self._registry.select_lane_for_model(provider_id, model_name)
        except Exception:
            logger.debug(
                "Failed to re-select prepared lane for worker=%s model=%s",
                self._facade.get_provider_name(provider_id) or provider_id,
                model_name,
                exc_info=True,
            )
            return failed(
                "The prepared model is no longer available for requests. Check the worker connection and model logs."
            )

    def _check_host_ram_headroom_for_cold_load(
        self,
        provider_id: int,
        loading_model: str,
        projected_host_ram_mb: float,
    ) -> tuple[bool, float, float]:
        """Pure precheck: does the worker have enough host RAM for a cold load?

        Returns ``(ok, effective_available_mb, deficit_mb)``. Effective
        available is ``available − committed − safety_margin``. *ok* is True
        when *projected_host_ram_mb* ≤ effective available, False otherwise.

        When the worker has no host-RAM telemetry (pre-upgrade worker, host
        without /proc/meminfo), this fails open: ``ok=True, deficit=0``.

        Deliberately does NOT proactively stop lanes. Sleep remains the
        planner's default eviction action because waking from sleep_l1 is
        ~2s vs. a 30-90s cold reload. The gate only blocks the *runaway
        retry loop* that fires when a model's load is structurally
        impossible (e.g. checkpoint exceeds free host RAM). If an operator
        wants the new model to win against an existing sleeping lane, they
        delete the sleeping lane explicitly — the planner does not make
        that policy call on their behalf.
        """
        available = self._get_host_ram_available_mb(provider_id)
        if available is None:
            return True, 0.0, 0.0
        effective_available = (
            available - self._host_ram_ledger.get_committed_mb(provider_id) - self.HOST_RAM_SAFETY_MARGIN_MB
        )
        deficit = projected_host_ram_mb - effective_available
        return deficit <= 0, effective_available, max(deficit, 0.0)

    def _check_host_ram_headroom_for_sleep(
        self,
        provider_id: int,
        sleep_level: int,
        profile: ModelProfile | None,
        lane_id: str | None = None,
    ) -> tuple[bool, float, float]:
        """Is there enough host RAM to safely sleep a lane?

        Returns ``(ok, effective_available_mb, required_mb)``. *ok* is True
        when ``effective_available_mb >= required_mb``.

        ``required_mb`` = ``HOST_RAM_SAFETY_MARGIN_MB`` + the larger of two
        costs, because host RAM has to cover both and they overlap:

          * the *transient* peak while the sleep runs, from the calibrated
            ``sleep_l{level}_transient_host_ram_mb``; for sleep_l2 a rough
            estimate from ``disk_size_bytes`` when that is missing (the
            weight transfer dominates l2), and a flat
            ``HOST_RAM_SLEEP_HEADROOM_MB`` for pre-calibration profiles.
          * the *incremental* residency sleep will add on top of what the
            lane already holds on the host. Lasting post-sleep footprint is
            ``max(host_ram_residual_mb, live PSS)`` — sticky EngineCore shm
            survives sleep→wake, and sleep_l1 also relocates weights to the
            host. Live PSS is already reflected in ``MemAvailable``, so only
            ``max(0, lasting − live)`` is charged here (not the full lasting
            footprint, which would double-count).

        Only the transient used to be counted, which asks "can this sleep
        complete" and never "what does it leave behind". A worker could pass
        the check for every lane in turn and still end up with its RAM spoken
        for, because each sleep quietly kept what the check had treated as
        borrowed. Failing here escalates the action to a stop, which is the
        honest trade when the host cannot afford a resident sleeper.

        Fails open if the worker has no host-RAM telemetry.
        """
        available = self._get_host_ram_available_mb(provider_id)
        if available is None:
            return True, 0.0, 0.0
        effective_available = available - self._host_ram_ledger.get_committed_mb(provider_id)

        transient_mb: float | None = None
        if profile is not None:
            if sleep_level == 1:
                transient_mb = profile.sleep_l1_transient_host_ram_mb
            elif sleep_level == 2:
                transient_mb = profile.sleep_l2_transient_host_ram_mb

        if transient_mb is None and sleep_level == 2 and profile is not None:
            # sleep_l2 transient is dominated by weight transfer to host RAM;
            # disk size is a tight lower bound on weight footprint.
            disk_bytes = profile.disk_size_bytes
            if disk_bytes and disk_bytes > 0:
                transient_mb = float(disk_bytes) / (1024.0 * 1024.0)

        if transient_mb is None:
            transient_mb = self.HOST_RAM_SLEEP_HEADROOM_MB

        live_mb = 0.0
        if lane_id:
            live_mb = max(self._lane_host_ram_from_snapshot(provider_id, lane_id), 0.0)

        lasting_mb = 0.0
        if profile is not None and profile.host_ram_residual_mb:
            lasting_mb = max(float(profile.host_ram_residual_mb), 0.0)
        if live_mb > lasting_mb:
            lasting_mb = live_mb

        # MemAvailable already subtracts live PSS; only the growth sleep adds
        # (weight relocation beyond current host hold) is incremental demand.
        incremental_mb = max(0.0, lasting_mb - live_mb)

        required = self.HOST_RAM_SAFETY_MARGIN_MB + max(transient_mb, incremental_mb)
        return effective_available >= required, effective_available, required

    async def _stop_sleeping_lanes_for_headroom(
        self,
        provider_id: int,
        loading_model: str,
        timeout_seconds: float,
    ) -> None:
        """Stop all sleeping lanes on a provider to free residual VRAM.

        Called before a cold load when the post-load headroom would be tight.
        Sleeping lanes hold ~1-2 GB of residual VRAM each; stopping them
        releases that memory so vLLM has maximum CUDA free space for startup.
        """
        lanes = self._facade.get_all_provider_lane_signals(provider_id)
        for lane in lanes:
            if lane.model_name == loading_model:
                continue
            if lane.sleep_state != "sleeping":
                continue
            if self.is_lane_locked(provider_id, lane.lane_id):
                continue
            stop_action = CapacityPlanAction(
                action="stop",
                provider_id=provider_id,
                lane_id=lane.lane_id,
                model_name=lane.model_name,
                reason=f"Headroom reclaim for cold load of {loading_model}",
            )
            logger.info(
                "Stopping sleeping lane %s (model=%s, vram=%.0fMB) " "to free headroom for cold load of %s",
                lane.lane_id,
                lane.model_name,
                lane.effective_vram_mb or 0,
                loading_model,
            )
            self._hold_lane_cold(provider_id, lane.lane_id)
            try:
                async with self._lane_lock(provider_id, lane.lane_id):
                    await self._execute_action_with_confirmation(
                        stop_action,
                        timeout_seconds=min(timeout_seconds, 30.0),
                    )
            finally:
                self._release_lane_cold(provider_id, lane.lane_id)

    async def _cold_load_for_request(
        self,
        provider_id: int,
        model_name: str,
        timeout_seconds: float,
        allow_reclaim: bool = True,
        *,
        raise_on_failure: bool = False,
    ) -> dict[str, Any] | None:
        """Load a model that has no lane at all (request-time cold load)."""

        def failed(reason: str) -> None:
            if raise_on_failure:
                raise RuntimeError(f"Benchmark model '{model_name}' on worker {provider_id}: {reason}")
            return None

        profile = self._safe_get_profiles(provider_id).get(model_name)
        capacity = self._safe_get_capacity(provider_id)
        if capacity is None:
            logger.debug(
                "No capacity info for worker=%s, cannot cold-load %s",
                self._facade.get_provider_name(provider_id) or provider_id,
                model_name,
            )
            return failed("Worker capacity information is unavailable; wait for its next status report.")

        # No early feasibility bail-out here — the reclaim loop below will
        # sleep/stop idle lanes to free VRAM.  The feasibility check against
        # current available VRAM would reject loads that are perfectly viable
        # after reclaiming.  If the model truly can't fit (misconfiguration),
        # the reclaim loop will exhaust candidates and return None.

        # The demand path's model-level backoff, applied here as well: a
        # lane of this model that errored (or failed to confirm) still holds
        # its id, so the allocation below would answer with the next free
        # suffix — under sustained request traffic that leaves a fresh
        # failed lane (planner-X-2, planner-X-3, ...) per request, and the
        # per-lane cooldown check on the fresh id further down cannot see
        # the broken sibling.
        model_lanes = [lane for lane in self._safe_get_lanes(provider_id) if lane.model_name == model_name]
        blocked_reason = self._model_cold_load_blocked_reason(provider_id, model_name, model_lanes)
        if blocked_reason is not None:
            logger.info(
                "Skipping cold load of %s on worker=%s: %s",
                model_name,
                self._facade.get_provider_name(provider_id) or provider_id,
                blocked_reason,
            )
            return None

        # Reserved against every lane on the worker and every id an in-flight
        # load already claims: another model may hold this one's replica-1 id
        # (the suffix scheme is not unique across models), and the claim
        # keeps the pick out of ids a concurrent load is about to take.
        lane_id = self._next_lane_id_for_model(
            provider_id,
            model_name,
            None,
            reserved_ids=self._claimed_load_lane_ids(provider_id),
        )
        load_action = CapacityPlanAction(
            action="load",
            provider_id=provider_id,
            lane_id=lane_id,
            model_name=model_name,
            params=self._build_load_params(model_name, lane_id, profile, capacity, provider_id),
            reason="Request-time cold load",
        )

        if self._lane_is_in_load_failure_cooldown(provider_id, lane_id):
            logger.info(
                "Skipping cold load of %s on worker=%s: lane %s in load-failure cooldown",
                model_name,
                self._facade.get_provider_name(provider_id) or provider_id,
                lane_id,
            )
            return failed("A recent model load failed; wait for the retry cooldown to expire.")

        estimated = self._estimate_action_vram(load_action, profile, capacity)
        available = float(capacity.available_vram_mb)

        residency_src = getattr(profile, "residency_source", None) if profile else None
        logger.info(
            "Cold-load VRAM check for %s on worker=%s: "
            "estimated=%.0f MB, available=%.0f MB, "
            "base_residency=%s MB (%s), engine=%s, total_vram=%s",
            model_name,
            self._facade.get_provider_name(provider_id) or provider_id,
            estimated,
            available,
            getattr(profile, "base_residency_mb", None) if profile else None,
            residency_src or "no-profile",
            getattr(profile, "engine", None),
            getattr(capacity, "total_vram_mb", None),
        )

        # Host-RAM headroom precheck. vLLM sleep_l1/sleep_l2 free VRAM but
        # retain weights in host RAM, so a load that's VRAM-feasible can
        # still OOM the host when sleeping lanes are using it up.
        # _ensure_request_capacity below cannot see host RAM — gate it here.
        #
        # Deliberately a *pure precheck*: we do not auto-stop sleeping
        # lanes. Sleep remains the planner's default eviction action because
        # it preserves a fast (~2s) wake. The gate's only job is to break
        # the runaway retry loop when a load is structurally impossible
        # (deioma incident: 48 GiB checkpoint vs. ~15 GiB available host RAM
        # → vLLM startup thrashes into swap → readiness timeout → planner
        # retries every ~5 minutes forever).
        projected_host_ram_mb = self._estimate_lane_host_ram_mb(
            provider_id,
            lane_id,
            model_name,
            profile,
            runtime_state="cold",
        )
        if projected_host_ram_mb > 0:
            host_ram_ok, eff_avail, deficit = self._check_host_ram_headroom_for_cold_load(
                provider_id,
                model_name,
                projected_host_ram_mb,
            )
            logger.info(
                "Cold-load host-RAM check for %s on worker=%s: "
                "projected=%.0fMB, effective_available=%.0fMB, margin=%.0fMB → %s",
                model_name,
                self._facade.get_provider_name(provider_id) or provider_id,
                projected_host_ram_mb,
                eff_avail,
                self.HOST_RAM_SAFETY_MARGIN_MB,
                "OK" if host_ram_ok else f"DENY (deficit={deficit:.0f}MB)",
            )
            if not host_ram_ok:
                # Defer the load and let _pending_capacity retry it. When
                # the operator (or another planner cycle) frees enough host
                # RAM — e.g. by stopping an unused lane — the retry will
                # pass the gate naturally. We do NOT stop lanes here.
                if allow_reclaim and not raise_on_failure:
                    self._pending_capacity[model_name] = (provider_id, time.time())
                return failed(
                    f"Not enough host RAM to load the model: {projected_host_ram_mb:.0f} MiB required, "
                    f"{eff_avail:.0f} MiB available after reservations."
                )

        # Use the same reclaim engine as wake — it checks aggregate + per-GPU
        # VRAM with ledger awareness, and returns True immediately if sufficient.
        # If not, it runs the full reclaim loop (sleep loaded lanes, drain busy
        # lanes, stop other lanes) with provider capacity lock serialization.
        synthetic_target = LaneSchedulerSignals(
            lane_id=lane_id,
            model_name=model_name,
            runtime_state="cold",
            sleep_state="unsupported",
            active_requests=0,
            queue_waiting=0.0,
            requests_running=0.0,
            gpu_cache_usage_percent=None,
            ttft_p95_seconds=0.0,
            e2e_latency_p50_seconds=0.0,
            effective_vram_mb=0.0,
            num_parallel=0,
        )
        ok = await self._ensure_request_capacity(
            provider_id=provider_id,
            target=synthetic_target,
            profile=profile,
            timeout_seconds=timeout_seconds,
            allow_reclaim=allow_reclaim,
        )
        if not ok:
            logger.info(
                "Cannot reclaim enough VRAM for cold load of %s on provider %s",
                model_name,
                self._facade.get_provider_name(provider_id) or provider_id,
            )
            if allow_reclaim and not raise_on_failure:
                self._pending_capacity[model_name] = (provider_id, time.time())
            return failed("Could not make enough GPU capacity available to load the model.")

        logger.info(
            "Cold-loading %s on worker=%s (lane=%s)",
            model_name,
            self._facade.get_provider_name(provider_id) or provider_id,
            lane_id,
        )
        # Keep the request path's disk-size fallback for older profiles.
        # The executor rechecks after reclaim and reserves once under the lock.
        load_action.projected_host_ram_mb = projected_host_ram_mb
        async with self._lane_lock(provider_id, lane_id):
            loaded = await self._execute_action_with_confirmation(
                load_action,
                timeout_seconds=max(timeout_seconds, 300.0),
            )
        if not loaded:
            return failed("The worker did not confirm that the model loaded successfully. Check its model logs.")

        try:
            return await self._registry.select_lane_for_model(provider_id, model_name)
        except Exception:
            logger.debug(
                "Failed to select cold-loaded lane for worker=%s model=%s",
                self._facade.get_provider_name(provider_id) or provider_id,
                model_name,
                exc_info=True,
            )
            return failed(
                "The loaded model is no longer available for requests. Check the worker connection and model logs."
            )

    # ------------------------------------------------------------------
    # Idle tracking
    # ------------------------------------------------------------------

    @staticmethod
    def _lane_key(provider_id: int, lane_id: str) -> tuple[int, str]:
        return (provider_id, lane_id)

    def _clear_lane_tracking(self, key: tuple[int, str]) -> None:
        self._lane_idle_since.pop(key, None)
        self._lane_sleep_since.pop(key, None)
        self._lane_sleep_level.pop(key, None)
        self._lane_wake_failure_until.pop(key, None)
        self._lane_load_failure_until.pop(key, None)

    def _mark_wake_failure(
        self,
        provider_id: int,
        lane_id: str,
        *,
        details: str | None = None,
        now: float | None = None,
    ) -> None:
        key = self._lane_key(provider_id, lane_id)
        current_time = time.time() if now is None else now
        self._lane_wake_failure_until[key] = current_time + self.WAKE_FAILURE_COOLDOWN_SECONDS
        logger.warning(
            "Marked lane %s on worker=%s as wake-failed for %.0fs%s",
            lane_id,
            self._facade.get_provider_name(provider_id) or provider_id,
            self.WAKE_FAILURE_COOLDOWN_SECONDS,
            f": {details}" if details else "",
        )

    def _clear_wake_failure(self, provider_id: int, lane_id: str) -> None:
        self._lane_wake_failure_until.pop(self._lane_key(provider_id, lane_id), None)

    def _lane_is_in_wake_failure_cooldown(
        self,
        provider_id: int,
        lane_id: str,
        *,
        now: float | None = None,
    ) -> bool:
        key = self._lane_key(provider_id, lane_id)
        retry_at = self._lane_wake_failure_until.get(key)
        if retry_at is None:
            return False
        current_time = time.time() if now is None else now
        if current_time >= retry_at:
            self._lane_wake_failure_until.pop(key, None)
            return False
        return True

    def _mark_load_failure(
        self,
        provider_id: int,
        lane_id: str,
        *,
        details: str | None = None,
        now: float | None = None,
    ) -> None:
        key = self._lane_key(provider_id, lane_id)
        current_time = time.time() if now is None else now
        self._lane_load_failure_until[key] = current_time + self.LOAD_FAILURE_COOLDOWN_SECONDS
        logger.warning(
            "Marked lane %s on worker=%s as load-failed for %.0fs%s",
            lane_id,
            self._facade.get_provider_name(provider_id) or provider_id,
            self.LOAD_FAILURE_COOLDOWN_SECONDS,
            f": {details}" if details else "",
        )
        # The cooldown expires on a timer; the marker does not. A lane that
        # was just marked may still be sitting in ``starting`` long after the
        # cooldown runs out, and it keeps holding its id meanwhile.
        self._load_failed_ids().add(key)

    def _clear_load_failure(self, provider_id: int, lane_id: str) -> None:
        self._lane_load_failure_until.pop(self._lane_key(provider_id, lane_id), None)

    def _load_failed_ids(self) -> set[tuple[int, str]]:
        """Lanes with a load failure that has not been reconciled away yet.

        Lazily initialised so planner instances built in tests without the
        full ``__init__`` keep working: the markers only matter to the cycle
        reconciliation and the cold-load gate.
        """
        ids = self.__dict__.get("_load_failed_lane_ids")
        if ids is None:
            ids = set()
            self._load_failed_lane_ids = ids
        return ids

    def _lane_is_in_load_failure_cooldown(
        self,
        provider_id: int,
        lane_id: str,
        *,
        now: float | None = None,
    ) -> bool:
        key = self._lane_key(provider_id, lane_id)
        retry_at = self._lane_load_failure_until.get(key)
        if retry_at is None:
            return False
        current_time = time.time() if now is None else now
        if current_time >= retry_at:
            self._lane_load_failure_until.pop(key, None)
            return False
        return True

    # ------------------------------------------------------------------
    # Manual-load outcomes — the "Load lane" button answers 202 and the
    # load runs in the background, so the UI can only learn the outcome by
    # asking. Without this, a denied load (no room on the worker) looks
    # identical to a slow one: the lane simply never appears, and the
    # operator's only trace is a W line in the orchestrator log.
    # ------------------------------------------------------------------

    def record_manual_load_outcome(
        self,
        provider_id: int,
        model_name: str,
        status: str,
        *,
        lane_id: str | None = None,
        reason: str | None = None,
    ) -> None:
        """Record the state of the most recent manual load of *model_name*.

        *status* is one of ``"running"``, ``"succeeded"``, ``"failed"``;
        *reason* is a human-readable explanation, meant for the operator who
        clicked "Load lane" (e.g. which GPUs lacked how much VRAM). The entry
        replaces any previous one for the (provider, model) pair — a retry
        supersedes the attempt it retries.
        """
        entry: Dict[str, Any] = {"status": status, "updated_at": time.time()}
        if lane_id is not None:
            entry["lane_id"] = lane_id
        if reason is not None:
            entry["reason"] = reason
        self._manual_load_outcome_store()[(provider_id, model_name)] = entry
        self._purge_manual_load_outcomes()

    def get_manual_load_outcome(self, provider_id: int, model_name: str) -> Dict[str, Any] | None:
        """The most recent manual-load outcome for (provider, model), or None.

        None means "no manual load of this model is known" — the caller must
        not render it as a failure. Expired entries are dropped on read so
        the store cannot grow unbounded.
        """
        store = self._manual_load_outcome_store()
        entry = store.get((provider_id, model_name))
        if entry is None:
            return None
        if time.time() - float(entry.get("updated_at") or 0.0) > self.MANUAL_LOAD_OUTCOME_TTL_SECONDS:
            store.pop((provider_id, model_name), None)
            return None
        return dict(entry)

    def _manual_load_outcome_store(self) -> Dict[tuple[int, str], Dict[str, Any]]:
        """The outcome map, created on demand so harness planners that skip
        __init__ work unchanged."""
        store = self.__dict__.get("_manual_load_outcomes")
        if store is None:
            store = self._manual_load_outcomes = {}
        return store

    def _purge_manual_load_outcomes(self) -> None:
        """Drop expired entries; bounded work, called on every record."""
        now = time.time()
        store = self._manual_load_outcome_store()
        expired = [
            key
            for key, entry in store.items()
            if now - float(entry.get("updated_at") or 0.0) > self.MANUAL_LOAD_OUTCOME_TTL_SECONDS
        ]
        for key in expired:
            store.pop(key, None)

    # The executor (_execute_action_with_confirmation) fails for reasons the
    # manual-load path cannot know on its own — a denied VRAM reservation, a
    # worker rejection, a confirmation timeout. It records a per-lane
    # human-readable reason here; load_lane_manually picks it up for the
    # outcome it records.
    def record_lane_action_failure(self, provider_id: int, lane_id: str, reason: str) -> None:
        self.__dict__.setdefault("_lane_action_failure", {})[self._lane_key(provider_id, lane_id)] = reason

    def get_lane_action_failure(self, provider_id: int, lane_id: str) -> str | None:
        return self.__dict__.get("_lane_action_failure", {}).get(self._lane_key(provider_id, lane_id))

    def clear_lane_action_failure(self, provider_id: int, lane_id: str) -> None:
        """Drop a recorded reason before a new attempt starts.

        The map is per lane id, and the planner reuses lane ids across
        attempts of the same model — without this, a new attempt that fails
        without recording a fresh reason would report the previous attempt's
        failure to the operator. Every executor failure path records a new
        reason, so clearing here cannot hide information.
        """
        self.__dict__.get("_lane_action_failure", {}).pop(self._lane_key(provider_id, lane_id), None)

    def manual_load_admission_rejection(self, provider_id: int, model_name: str) -> Optional[str]:
        """Why a manual load must not be admitted now, or None if it may run.

        The claim, not just the check, is what makes this atomic on the event
        loop: the endpoint asks before it answers 202, and the marker it sets
        when it answers None is what a second click for the same model meets —
        a 409 the operator reads now, instead of a 202 whose background task
        no-ops minutes later. ``load_lane_manually`` releases the marker when
        the attempt settles, so a retry after a finished attempt is admitted
        again.

        A same-model load the planner is already bringing up is refused the
        same way: the operator's click is redundant while it is minutes from
        serving, and answering 202 for it would leave the operator's poll
        waiting on an outcome the planner's run owns.
        """
        store = self.__dict__.setdefault("_manual_load_admission", {})
        if (provider_id, model_name) in store:
            return "A load of this model is already in flight on this worker"
        if any(model.lower() == model_name.lower() for model in self._inflight_load_models(provider_id).values()):
            return "A load of this model is already in flight on this worker"
        store[(provider_id, model_name)] = True
        return None

    def _release_manual_load_admission(self, provider_id: int, model_name: str) -> None:
        """Give up the admission marker when an attempt settles.

        The marker blocks every other admission of the same model while it
        lasts, so exactly one attempt runs per marker — a blind pop cannot
        drop a newer attempt's marker. A release without an admission (a
        direct call) is a no-op.
        """
        self.__dict__.get("_manual_load_admission", {}).pop((provider_id, model_name), None)

    def _settle_manual_load_outcome(self, provider_id: int, model_name: str, lane_id: str, confirmed: bool) -> None:
        """Publish the terminal state of a manual load whose outcome rides on
        this lane.

        The manual path records "running" before dispatch — against its own
        lane, or against the lane of a same-model load already in flight when
        the operator's click was a no-op (see ``_load_lane_manually``). The
        entry belongs to the lane it names, so this only settles it when that
        lane's outcome is in: a load of the same model on another lane must
        not close it (the planner's failure must not pre-empt the operator's
        own load, which may still be waiting for the lane lock). Only
        lane-named entries are touched — the endpoint's lane-less "running"
        placeholder is replaced with the attempt's own lane before dispatch —
        and only "running" ones, so the manual path and the executor (which
        settles every load outcome, planner's included) may both call this:
        the second is a no-op.
        """
        entry = self.get_manual_load_outcome(provider_id, model_name)
        if entry is None or entry.get("status") != "running":
            return
        if entry.get("lane_id") != lane_id:
            return
        if confirmed:
            self.record_manual_load_outcome(provider_id, model_name, "succeeded", lane_id=lane_id)
            return
        # The executor recorded a human-readable reason for every failure mode
        # it knows; fall back to a generic one if this one did not (a new
        # branch that forgot it).
        reason = self.get_lane_action_failure(provider_id, lane_id)
        if reason is None:
            reason = "the load was not confirmed by the worker"
        self.record_manual_load_outcome(provider_id, model_name, "failed", lane_id=lane_id, reason=reason)

    def _reconcile_load_failures(self, provider_id: int, lanes: List[LaneSchedulerSignals]) -> None:
        """Keep the load-failure state in step with the lanes a worker reports.

        The load-failure cooldown expires on a timer, but the lane it marks
        does not: a load that timed out leaves its lane stuck in ``starting``
        and holding its id long after the cooldown ran out, at which point the
        allocator would hand out a fresh suffix for the model. The persistent
        marker therefore follows the lane, not the clock — it is dropped only
        when the lane reaches a serving state (the load finished after all) or
        leaves the worker. Lanes still ``starting`` with a marker are the
        timed-out ones; they keep the per-lane cooldown alive as well, so every
        cooldown reader (cold-load gate, ranker, pre-pass) sees the failure.
        Marking is throttled to the cooldown window, so a persistently broken
        lane logs once per window rather than once per planner cycle.
        """
        failed = self._load_failed_ids()
        present = {lane.lane_id for lane in lanes}
        for key in [k for k in failed if k[0] == provider_id and k[1] not in present]:
            failed.discard(key)
        for lane in lanes:
            key = (provider_id, lane.lane_id)
            if lane.runtime_state in ("loaded", "running"):
                # A marked lane is serving again — the load finished, healthy.
                failed.discard(key)
                self._clear_load_failure(provider_id, lane.lane_id)
            elif lane.runtime_state == "error":
                failed.add(key)
                if not self._lane_is_in_load_failure_cooldown(provider_id, lane.lane_id):
                    self._mark_load_failure(provider_id, lane.lane_id, details="lane in error state")
            elif lane.runtime_state == "starting" and key in failed:
                # Timed out in starting — the worker never confirmed the load.
                if not self._lane_is_in_load_failure_cooldown(provider_id, lane.lane_id):
                    self._mark_load_failure(provider_id, lane.lane_id, details="still starting after load failure")

    def _record_confirmed_action_state(self, action: CapacityPlanAction, confirmed_at: float) -> None:
        key = self._lane_key(action.provider_id, action.lane_id)

        if action.action == "sleep_l1":
            self._lane_sleep_since.setdefault(key, confirmed_at)
            self._lane_sleep_level[key] = 1
            self._lane_idle_since.setdefault(key, confirmed_at)
            # Record drain timestamp only on successful drain-sleep so
            # fire-and-forget doesn't immediately reload this model.
            if action.reason and "drain" in action.reason.lower():
                self._drain_timestamps[(action.provider_id, action.model_name)] = confirmed_at
            return

        if action.action == "sleep_l2":
            self._lane_sleep_since.setdefault(key, confirmed_at)
            self._lane_sleep_level[key] = 2
            self._lane_idle_since.setdefault(key, confirmed_at)
            return

        if action.action in {"wake", "load"}:
            self._clear_wake_failure(action.provider_id, action.lane_id)
            self._clear_load_failure(action.provider_id, action.lane_id)
            # The lane confirmed healthy — any earlier failure mark on it is
            # stale, whatever the cycle reconciliation would do later.
            self._load_failed_ids().discard(key)
            self._lane_sleep_since.pop(key, None)
            self._lane_sleep_level.pop(key, None)
            self._lane_idle_since[key] = confirmed_at
            self._lane_loaded_at[key] = confirmed_at
            self._lane_was_cold_loaded[key] = action.action == "load"
            try:
                from logos.monitoring import prometheus_metrics as prom

                prom.CAPACITY_PLANNER_SWITCHES_TOTAL.inc()
            except Exception:
                pass
            return

        if action.action == "stop":
            self._clear_lane_tracking(key)
            self._lane_loaded_at.pop(key, None)
            self._lane_was_cold_loaded.pop(key, None)

    def _model_has_cold_queued_waiter(self, provider_id: int, model_name: str) -> bool:
        """Return True if any queued entry for this model on this provider was
        flagged is_cold_at_queue at enqueue. Drives extended lane tenure so a
        freshly-woken lane isn't put back to sleep before serving the request
        that triggered its wake.
        """
        try:
            return self._facade.has_cold_queued_entries_by_model_name(model_name, provider_id)
        except Exception:
            return False

    def _time_until_idle_tenure_unblocked(
        self,
        *,
        provider_id: int,
        target: LaneSchedulerSignals,
        lanes: list[LaneSchedulerSignals],
        profiles: dict[str, ModelProfile],
        now: float,
    ) -> Optional[float]:
        """Return seconds until the earliest tenure-blocked idle lane becomes
        sleepable, or None if no such candidate exists.

        Tenure is waived (returns None for that lane) when the loaded model has
        zero pending work and the target has queued requests — there is no point
        keeping a totally idle model loaded while another model's queue grows.
        """
        target_queue = self._get_queue_depth_for_model(
            provider_id,
            target.model_name,
            lanes,
        )
        min_wait: Optional[float] = None

        for lane in lanes:
            if benchmark_reservations.owner(provider_id, lane.model_name) is not None:
                continue
            if self.is_lane_locked(provider_id, lane.lane_id):
                continue  # never reclaimable, so never worth waiting for
            if lane.lane_id == target.lane_id or lane.model_name == target.model_name:
                continue
            if lane.active_requests > 0 or lane.queue_waiting > 0:
                continue
            if lane.runtime_state in {"stopped", "error", "cold", "starting"}:
                continue
            if not (lane.runtime_state in {"loaded", "running"} and lane.sleep_state == "awake"):
                continue

            # Check if this lane is actually blocked by tenure
            key = self._lane_key(provider_id, lane.lane_id)
            loaded_at = self._lane_loaded_at.get(key)
            if loaded_at is None:
                continue  # no timestamp — not blocked
            was_cold = self._lane_was_cold_loaded.get(key, True)
            min_tenure = self._get_effective_tenure(
                was_cold,
                provider_id=provider_id,
                model_name=lane.model_name,
            )
            remaining_tenure = min_tenure - (now - loaded_at)
            if remaining_tenure <= 0:
                continue  # not actually blocked

            # Would tenure be waived?  If model is idle (checked above via
            # active_requests/queue_waiting) and has no scheduler queue, and
            # target has queued work, the waiver applies — don't count this
            # lane as tenure-blocked.
            lane_queue = self._get_queue_depth_for_model(
                provider_id,
                lane.model_name,
                lanes,
            )
            if lane_queue == 0 and target_queue > 0:
                continue  # tenure would be waived

            if min_wait is None or remaining_tenure < min_wait:
                min_wait = remaining_tenure

        return min_wait

    def _has_blocking_busy_lanes(
        self,
        *,
        provider_id: int,
        target: LaneSchedulerSignals,
        lanes: list[LaneSchedulerSignals],
        profiles: dict[str, ModelProfile],
        required_free_mb: float,
    ) -> bool:
        """Return True if there are busy lanes that would be valid stop candidates
        once their active requests finish.

        Unlike _should_initiate_drain (which preempts running requests immediately),
        this helper identifies lanes where waiting for current requests to complete
        would unlock a clean stop — no demand-ratio check is needed because once
        a lane is idle it is eligible for a normal stop regardless of demand.

        A busy lane qualifies when ALL of:
          - Not the target lane / model
          - Has active_requests > 0 or queue_waiting > 0 (currently busy)
          - Runtime state is serviceable (not stopped/error/cold/starting)
          - GPU overlap with target (stopping it would free the right GPUs)
          - Sufficient VRAM to satisfy the shortfall alone
        """
        target_gpu_ids = self._parse_gpu_device_ids(target.gpu_devices)

        for lane in lanes:
            if benchmark_reservations.owner(provider_id, lane.model_name) is not None:
                continue
            if self.is_lane_locked(provider_id, lane.lane_id):
                continue  # never reclaimable, so never worth waiting for
            if lane.lane_id == target.lane_id or lane.model_name == target.model_name:
                continue
            if lane.active_requests <= 0 and lane.queue_waiting <= 0:
                continue  # not busy — irrelevant to this check
            if lane.runtime_state in {"stopped", "error", "cold", "starting"}:
                continue

            # GPU overlap: if we know target GPUs and the lane's GPUs, they must overlap.
            # Unknown placement (empty string) is treated optimistically.
            if target_gpu_ids:
                busy_gpu_ids = self._parse_gpu_device_ids(lane.gpu_devices)
                if busy_gpu_ids and not (set(target_gpu_ids) & set(busy_gpu_ids)):
                    continue  # wrong GPUs — waiting for drain won't help

            # VRAM: this lane alone must be able to satisfy the shortfall.
            # For TP>1 models, check per-GPU feasibility — a lane's total VRAM
            # is split across its GPUs, and the target's shortfall is per-GPU.
            profile = profiles.get(lane.model_name)
            current_vram = float(lane.effective_vram_mb or 0.0)
            if current_vram <= 0 and profile is not None:
                current_vram = self._estimate_model_loaded_vram(profile)
            if current_vram <= 0:
                continue
            if required_free_mb > 0:
                lane_tp = int(lane.tensor_parallel_size or 0) or 1
                if lane_tp <= 1 and profile is not None:
                    lane_tp = max(int(profile.tensor_parallel_size or 0), 1)
                target_tp = int(target.tensor_parallel_size or 0) or 1
                if target_tp <= 1:
                    target_profile = profiles.get(target.model_name)
                    if target_profile is not None:
                        target_tp = max(int(target_profile.tensor_parallel_size or 0), 1)
                per_gpu_freed = current_vram / lane_tp
                per_gpu_needed = required_free_mb / target_tp
                logger.debug(
                    "_has_blocking_busy_lanes: lane=%s vram=%.0f lane_tp=%d "
                    "target_tp=%d per_gpu_freed=%.0f per_gpu_needed=%.0f "
                    "passes=%s",
                    lane.lane_id,
                    current_vram,
                    lane_tp,
                    target_tp,
                    per_gpu_freed,
                    per_gpu_needed,
                    per_gpu_freed >= per_gpu_needed,
                )
                if per_gpu_freed < per_gpu_needed:
                    continue

            return True

        return False

    def _time_until_drain_cooldown_unblocked(
        self,
        *,
        provider_id: int,
        target: LaneSchedulerSignals,
        lanes: list[LaneSchedulerSignals],
        profiles: dict[str, ModelProfile],
        required_free_mb: float,
        now: float,
    ) -> Optional[float]:
        """Return seconds until a drain-cooldown-blocked busy lane becomes drainable.

        Checks busy lanes that would pass ``_should_initiate_drain`` on all criteria
        EXCEPT the adaptive tenure cooldown.  Returns the shortest remaining
        cooldown, or ``None`` when no such lane exists.
        """
        min_wait: Optional[float] = None
        target_gpu_ids = self._parse_gpu_device_ids(target.gpu_devices)
        target_eff = self._effective_demand(target.model_name, provider_id, lanes)

        for lane in lanes:
            if benchmark_reservations.owner(provider_id, lane.model_name) is not None:
                continue
            if self.is_lane_locked(provider_id, lane.lane_id):
                continue  # never reclaimable, so never worth waiting for
            if lane.lane_id == target.lane_id or lane.model_name == target.model_name:
                continue
            if lane.active_requests <= 0 and lane.queue_waiting <= 0:
                continue  # not busy
            if lane.runtime_state in {"stopped", "error", "cold", "starting"}:
                continue

            # 1. Demand ratio check (must pass unless both near-zero)
            busy_eff = self._effective_demand(lane.model_name, provider_id, lanes, lane)
            both_near_zero = target_eff < 0.1 and busy_eff < 0.1
            if not both_near_zero and target_eff <= busy_eff * self.DRAIN_COMPETITIVE_RATIO:
                continue

            # 2. Drain cooldown check — compute remaining time
            key = self._lane_key(provider_id, lane.lane_id)
            loaded_at = self._lane_loaded_at.get(key)
            if loaded_at is None:
                continue  # unknown load time — not blocked by cooldown
            was_cold = self._lane_was_cold_loaded.get(key, True)
            min_seconds = self._get_effective_tenure(
                was_cold,
                provider_id=provider_id,
                model_name=lane.model_name,
            )
            drain_remaining = min_seconds - (now - loaded_at)
            if drain_remaining <= 0:
                continue  # cooldown already expired — not what we're looking for

            # 3. GPU overlap (must pass)
            if target_gpu_ids:
                busy_gpu_ids = self._parse_gpu_device_ids(lane.gpu_devices)
                if busy_gpu_ids and not (set(target_gpu_ids) & set(busy_gpu_ids)):
                    continue

            # 4. VRAM feasibility with per-GPU check (must pass)
            profile = profiles.get(lane.model_name)
            current_vram = float(lane.effective_vram_mb or 0.0)
            if current_vram <= 0 and profile is not None:
                current_vram = self._estimate_model_loaded_vram(profile)
            if current_vram <= 0:
                continue
            if required_free_mb > 0:
                lane_tp = int(lane.tensor_parallel_size or 0) or 1
                if lane_tp <= 1 and profile is not None:
                    lane_tp = max(int(profile.tensor_parallel_size or 0), 1)
                target_tp = int(target.tensor_parallel_size or 0) or 1
                if target_tp <= 1:
                    target_profile = profiles.get(target.model_name)
                    if target_profile is not None:
                        target_tp = max(int(target_profile.tensor_parallel_size or 0), 1)
                per_gpu_freed = current_vram / lane_tp
                per_gpu_needed = required_free_mb / target_tp
                if per_gpu_freed < per_gpu_needed:
                    continue

            if min_wait is None or drain_remaining < min_wait:
                min_wait = drain_remaining

        return min_wait

    def _lane_exists_in_runtime(self, provider_id: int, lane_id: str) -> bool:
        if self._registry is not None:
            snap = self._registry.peek_runtime_snapshot(provider_id)
            lanes = ((snap or {}).get("runtime") or {}).get("lanes") or []
            if isinstance(lanes, list):
                for lane in lanes:
                    if isinstance(lane, dict) and str(lane.get("lane_id") or "") == lane_id:
                        return True
        return any(lane.lane_id == lane_id for lane in self._safe_get_lanes(provider_id))

    def _runtime_lane_model(self, provider_id: int, lane_id: str) -> Optional[str]:
        """The model the worker (or the newest report) holds under this lane
        id, or None when no lane exists there or the record that names it
        carries no model. The manual load path uses this to tell "the id I
        would take already runs my model's lane (no-op)" apart from "another
        model's load raced me to the id (take the next suffix)".
        """
        if self._registry is not None:
            snap = self._registry.peek_runtime_snapshot(provider_id)
            lanes = ((snap or {}).get("runtime") or {}).get("lanes") or []
            if isinstance(lanes, list):
                for lane in lanes:
                    if isinstance(lane, dict) and str(lane.get("lane_id") or "") == lane_id:
                        model = str(lane.get("model") or "").strip()
                        return model or None
        for lane in self._safe_get_lanes(provider_id):
            if lane.lane_id == lane_id:
                return lane.model_name
        return None

    # ------------------------------------------------------------------
    # GPU-aware eviction helpers
    # ------------------------------------------------------------------

    def _effective_demand(
        self,
        model_name: str,
        provider_id: int | None = None,
        lanes: list | None = None,
        lane: Optional[LaneSchedulerSignals] = None,
    ) -> float:
        """Demand score + QUEUE_WEIGHT × queue depth.

        Uses scheduler queue depth (via _get_queue_depth_for_model) when
        provider_id and lanes are available — this captures requests waiting
        in the Logos scheduler queue, critical for sleeping/cold models where
        lane queue_waiting is 0.  Falls back to lane.queue_waiting for callers
        that don't have provider context.
        """
        base = self._demand.get_score(model_name)
        if provider_id is not None and lanes is not None:
            queue = float(
                self._get_queue_depth_for_model(
                    provider_id,
                    model_name,
                    lanes,
                )
            )
        elif lane is not None:
            queue = float(lane.queue_waiting)
        else:
            queue = 0.0
        return base + self.QUEUE_WEIGHT * queue

    def _estimate_queued_waiter_needed_gpus(
        self,
        provider_id: int,
        model_name: str,
        lanes: list[LaneSchedulerSignals],
        profiles: dict[str, "ModelProfile"],
        worker_gpus: frozenset[int],
    ) -> frozenset[int]:
        """GPUs a queued first-lane waiter still needs on this worker.

        Prefer a concrete sleeping/loaded lane's ``gpu_devices``. Cold models
        with TP covering the whole worker need every GPU. When placement is
        otherwise unknown (e.g. TP=1 cold with no lane yet), return
        ``worker_gpus`` — conservative so a speculative free-VRAM action cannot
        steal a subset a later placement may require. Tradeoff: can defer
        speculative proactivity on truly spare GPUs until the waiter is placed
        or cleared; safer than delaying real queued work.
        """
        for lane in lanes:
            if lane.model_name != model_name:
                continue
            if lane.runtime_state in {"stopped", "error", "cold", "starting"}:
                continue
            gpus = frozenset(self._parse_gpu_device_ids(lane.gpu_devices))
            if gpus:
                return gpus
            if worker_gpus:
                return worker_gpus
        profile = profiles.get(model_name)
        tp = 1
        if profile is not None and profile.tensor_parallel_size and int(profile.tensor_parallel_size) > 1:
            tp = int(profile.tensor_parallel_size)
        if worker_gpus and tp >= len(worker_gpus):
            return worker_gpus
        # Unknown cold placement (TP < worker GPU count): reserve all known GPUs.
        return worker_gpus

    def _speculative_conflicts_queued_capacity(
        self,
        provider_id: int,
        lanes: list[LaneSchedulerSignals],
        candidates: list[tuple[str, float]],
        profiles: dict[str, "ModelProfile"],
        *,
        exclude: str,
        candidate_gpus: frozenset[int],
        cycle_claimed_gpus: set[int],
    ) -> bool:
        """True if a speculative residency action would consume GPUs still
        needed by a queued cold/wake waiter.

        Shared by demand wake/load (free-VRAM and eviction), balance-wake,
        capability seeding, and cross-provider replication. Already-planned
        queued first-lane footprints live in ``cycle_claimed_gpus`` (threaded
        across the cycle) so later speculation cannot treat the pre-plan free
        snapshot as still available. Awake serving lanes are not waiters.
        """
        claimed = frozenset(cycle_claimed_gpus)
        if candidate_gpus and (candidate_gpus & claimed):
            return True
        if not candidate_gpus and claimed:
            # Unknown speculative footprint vs reserved queued capacity.
            return True

        per_gpu_free = self._get_per_gpu_free(provider_id)
        worker_gpus = frozenset(per_gpu_free.keys()) if per_gpu_free else frozenset()
        lanes_by_model: dict[str, list[LaneSchedulerSignals]] = {}
        for lane in lanes:
            lanes_by_model.setdefault(lane.model_name, []).append(lane)

        for other_name, _ in candidates:
            if other_name == exclude:
                continue
            if self._get_queue_depth_for_model(provider_id, other_name, lanes) <= 0:
                continue
            has_awake = any(
                lane.runtime_state in ("loaded", "running") and lane.sleep_state != "sleeping"
                for lane in lanes_by_model.get(other_name, [])
            )
            if has_awake:
                continue
            needed = self._estimate_queued_waiter_needed_gpus(provider_id, other_name, lanes, profiles, worker_gpus)
            if not needed:
                # No GPU map at all — be conservative.
                return True
            if not candidate_gpus or (candidate_gpus & needed):
                return True
        return False

    def _speculative_residency_needs_gpu_guard(
        self,
        *,
        has_queued: bool,
        first_lane: bool,
        is_additional_lane: bool = False,
    ) -> bool:
        """Whether a residency action must yield to other models' queued GPUs.

        A first lane that serves actual queued work is real demand and skips
        the guard (but still claims GPUs). Additional copies, empty-queue
        speculation, seeding without a local queue, and replication are gated.
        Balance-wake always consults the guard against *other* models' needs
        (exclude=self): helping a saturated winner is real for this model, but
        must not steal GPUs a different queued waiter still needs.
        """
        if is_additional_lane:
            return True
        if first_lane and has_queued:
            return False
        return True

    # ------------------------------------------------------------------
    # Anti-thrashing helpers
    # ------------------------------------------------------------------

    def _get_effective_tenure(
        self,
        was_cold_loaded: bool = False,
        *,
        provider_id: Optional[int] = None,
        model_name: Optional[str] = None,
    ) -> float:
        """Return minimum lane tenure for reclaim / drain decisions.

        Defaults to ``LANE_MIN_TENURE_SECONDS`` (5 s).  When ``provider_id`` and
        ``model_name`` are supplied AND the model has a queued waiter that was
        flagged cold-at-queue, returns the extended
        ``LANE_COLD_WAITER_TENURE_SECONDS`` (15 s) so a freshly woken lane is
        not reclaimed before its triggering request gets to dispatch.  Mirrors
        the gate inside ``_find_eviction_set``; threading the same helper here
        means every tenure decision (idle reclaim, drain, request-time sleep)
        honors cold-waiter protection consistently.
        """
        if provider_id is not None and model_name and self._model_has_cold_queued_waiter(provider_id, model_name):
            return self.LANE_COLD_WAITER_TENURE_SECONDS
        return self.LANE_MIN_TENURE_SECONDS

    def _get_queue_depth_for_model(
        self,
        provider_id: int,
        model_name: str,
        lanes: list,
    ) -> int:
        """Total demand for a model: lane active/queued + scheduler queue.

        Combines three populations:
        - active_requests: currently being processed by the backend
        - queue_waiting: queued inside vLLM's batching system
        - scheduler queue: requests waiting in the Logos scheduler queue
          (critical for sleeping models where active/queue_waiting are both 0)
        """
        lane_total = 0
        for lane in lanes:
            if lane.model_name == model_name:
                lane_total += lane.active_requests + int(lane.queue_waiting)
        scheduler_queue = self._facade.get_scheduler_queue_depth_by_model_name(
            model_name,
            provider_id,
        )
        return lane_total + scheduler_queue + self._lane_waiter_count(provider_id, model_name)

    def _get_queue_depth_across_deployments(self, model_name: str) -> int:
        """Sum scheduler queue depth across every provider serving this model.

        Logging-only diagnostic: lets us see at a glance whether queued
        demand for a model is concentrated on one deployment versus spread
        across all of them.  Compare with the per-provider `queue_here`
        in the Demand eval line.
        """
        total = 0
        for pid in self._facade.provider_ids():
            try:
                total += int(self._facade.get_scheduler_queue_depth_by_model_name(model_name, pid))
            except Exception:
                continue
        return total

    def _retry_pending_capacity(self, provider_id: int) -> None:
        """Re-attempt capacity preparation for models whose earlier trigger failed.

        Called after any successful reclaim action confirms — freed VRAM may
        now be sufficient for a previously-blocked wake/load.
        """
        now = time.time()
        to_retry: list[str] = []
        stale: list[str] = []

        for model_name, (pid, registered_at) in list(self._pending_capacity.items()):
            if pid != provider_id:
                continue
            # Expire after 60s — the planner cycle will handle it
            if now - registered_at > 60.0:
                stale.append(model_name)
                continue
            # Already resolved — lane is now available
            lanes = self._safe_get_lanes(provider_id)
            has_ready_lane = any(
                lane.model_name == model_name
                and lane.runtime_state in ("loaded", "running")
                and lane.sleep_state != "sleeping"
                for lane in lanes
            )
            if has_ready_lane:
                stale.append(model_name)
                continue
            to_retry.append(model_name)

        for m in stale:
            self._pending_capacity.pop(m, None)

        for m in to_retry:
            self._pending_capacity.pop(m, None)
            logger.info(
                "Retrying pending capacity for %s on worker=%s",
                m,
                self._facade.get_provider_name(provider_id) or provider_id,
            )
            # Hold the task until it finishes: the event loop keeps only a weak
            # reference, so an untracked retry could be collected mid-run.
            task = asyncio.create_task(self.prepare_lane_for_request(provider_id, m, timeout_seconds=30.0))
            retries = self.__dict__.setdefault("_pending_capacity_retries", set())
            retries.add(task)
            task.add_done_callback(retries.discard)

    def _find_eviction_set(
        self,
        provider_id: int,
        required_gpus: frozenset[int],
        per_gpu_deficit: dict[int, float],
        lanes: List[LaneSchedulerSignals],
        profiles: dict[str, "ModelProfile"],
        target_model_name: Optional[str] = None,
        *,
        target_lane_id: Optional[str] = None,
        replicas_only: bool = False,
        cluster_lanes_by_model: Optional[dict[str, int]] = None,
    ) -> Optional[list[tuple[LaneSchedulerSignals, str, float]]]:
        """Find the minimum-score set of lanes to evict to cover per_gpu_deficit.

        Returns a list of (lane, action, effective_demand) tuples, or None if
        the deficit cannot be covered even evicting all eligible candidates.

        Each entry's action is "sleep_l1" (preferred, KV freed) or "stop"
        (when sleeping won't free enough or model has no sleep support).

        GPU-aware: each candidate only contributes freed VRAM to the GPUs it
        occupies that overlap with required_gpus.  The constraint is satisfied
        when every GPU in required_gpus has had its deficit covered.

        Algorithm: greedy by effective_demand ascending (evict cheapest first).

        Replicas-first pass: when ``replicas_only=True`` and
        ``cluster_lanes_by_model`` is provided, candidates are restricted to
        lanes whose model has another loaded copy elsewhere in the cluster
        (replica count > 1). As selections are made, a working copy of the
        count is decremented so the *last* remaining copy of any model is
        never picked in this pass. Callers should fall back to a normal
        (non-replicas-only) call when this pass cannot cover the deficit.

        The count must reflect confirmed loaded lanes only: loads planned
        earlier in the same cycle are not counted, because VRAM validation
        or dispatch can still drop them, and this pass must not evict a
        last live copy on the assumption of a sibling that may never
        materialise.

        ``target_lane_id`` is the lane_id of the lane about to be woken (wake
        path only; cold load has no existing wakee and passes ``None``). That
        lane is hard-excluded from the candidate set — it cannot evict itself
        to make room for itself.
        """
        # Nothing to do if deficit is already met
        if all(d <= 0 for d in per_gpu_deficit.values()):
            return []

        # Build candidate list: idle/sleeping lanes on overlapping GPUs
        now = time.time()

        class _Cand:
            __slots__ = ("lane", "action", "eff_demand", "freed_per_gpu")

            def __init__(self, lane, action, eff_demand, freed_per_gpu):
                self.lane = lane
                self.action = action
                self.eff_demand = eff_demand
                self.freed_per_gpu: dict[int, float] = freed_per_gpu

        candidates: list[_Cand] = []
        # Phase 1.5: track per-candidate skip reasons so the existing
        # "Eviction candidates ... [none]" log line explains *why* the set is
        # empty. Each entry is (lane_id, model_name, reason).
        skipped: list[tuple[str, str, str]] = []
        for lane in lanes:
            if benchmark_reservations.owner(provider_id, lane.model_name) is not None:
                continue
            # The lane being woken can never be its own eviction victim:
            # `stop` destroys the wakee (the follow-up wake then fails with
            # "Lane '<id>' not found" and the model goes permanently absent),
            # and `sleep_l1` is a no-op on an already-sleeping lane. Sibling
            # replicas — the same model_name on a *different* lane_id — are
            # still valid victims, so filter strictly on lane_id and never on
            # model_name (the Phase 3.3 self-eviction branches below
            # intentionally allow same-model siblings through).
            if target_lane_id is not None and lane.lane_id == target_lane_id:
                skipped.append((lane.lane_id, lane.model_name, "is-wake-target"))
                continue
            if self.is_lane_locked(provider_id, lane.lane_id):
                skipped.append((lane.lane_id, lane.model_name, "locked"))
                continue
            total_demand = self._get_queue_depth_for_model(provider_id, lane.model_name, lanes)
            # Phase 3.1: under LOGOS_EVICTION_GATE_V2, hard-block only on
            # vLLM-internal busyness (active_requests / queue_waiting). The
            # Logos-external scheduler queue is no longer a hard pre-filter
            # — it contributes to victim eff at the competitive-ratio site
            # below. Drain (lines 2330+) handles vLLM-busy lanes; eviction
            # handles vLLM-idle lanes whose model has external demand.
            if self._eviction_gate_v2:
                if lane.active_requests > 0 or lane.queue_waiting > 0:
                    skipped.append(
                        (
                            lane.lane_id,
                            lane.model_name,
                            f"busy(active={lane.active_requests}," f"vllm_q={int(lane.queue_waiting)})",
                        )
                    )
                    continue
            else:
                if lane.active_requests > 0 or lane.queue_waiting > 0 or total_demand > 0:
                    skipped.append(
                        (
                            lane.lane_id,
                            lane.model_name,
                            f"busy/queued(active={lane.active_requests},"
                            f"vllm_q={int(lane.queue_waiting)},sched_q={total_demand})",
                        )
                    )
                    continue
            # Tenure-based gate: a freshly-woken/loaded lane needs a short
            # window to actually serve its initial request batch before being
            # preempted. Without this, the scheduler can dispatch a request to
            # a lane the cycle has already decided to sleep, hitting it with
            # "not routable (state=sleeping)" errors. Destructive stop uses the
            # same tenure window (plus failure cooldowns elsewhere); there is
            # no additional healthy-success hold after wake/load.
            lane_loaded_at = self._lane_loaded_at.get(self._lane_key(provider_id, lane.lane_id))
            tenure_seconds = self._get_effective_tenure(
                provider_id=provider_id,
                model_name=lane.model_name,
            )
            in_min_tenure = lane_loaded_at is not None and (now - lane_loaded_at) < tenure_seconds

            lane_gpus = frozenset(self._parse_gpu_device_ids(lane.gpu_devices))
            # An empty/"all" gpu_devices string parses to (), but semantically
            # the lane uses every GPU on the worker. Without this expansion,
            # the lane gets filtered as "disjoint" against any specific
            # required_gpus set and the eviction picker silently loses the
            # candidate — which is the root cause of the Mistral-disappears
            # starvation pattern. Use required_gpus as a sensible fallback.
            if not lane_gpus and required_gpus:
                lane_gpus = required_gpus
            # Determine GPU overlap with required set
            if required_gpus:
                overlap = lane_gpus & required_gpus
            else:
                overlap = lane_gpus  # no constraint → all GPUs count

            if not overlap and required_gpus:
                skipped.append((lane.lane_id, lane.model_name, "gpu_disjoint"))
                continue  # This lane is on disjoint GPUs — useless

            profile = profiles.get(lane.model_name)
            tp = max(len(lane_gpus), 1)

            # Prefer sleep (less disruptive); fall back to stop
            if lane.runtime_state in ("loaded", "running") and lane.sleep_state == "awake":
                # Sleep_l1 is reversible but the scheduler needs time to
                # finish dispatching any request it routed in the moment
                # before the cycle decided to sleep. LANE_MIN_TENURE_SECONDS
                # (~5s) is enough to absorb dispatch races and let the lane
                # serve its first batch.
                if in_min_tenure:
                    age = (now - lane_loaded_at) if lane_loaded_at else 0.0
                    skipped.append(
                        (
                            lane.lane_id,
                            lane.model_name,
                            f"tenure({age:.1f}s/{tenure_seconds:.1f}s)",
                        )
                    )
                    continue
                action = "sleep_l1"
                current_mb = float(lane.effective_vram_mb or 0.0)
                if current_mb <= 0 and profile:
                    current_mb = self._estimate_model_loaded_vram(profile)
                residual_mb = float(profile.sleeping_residual_mb or 0.0) if profile else 0.0
                freed_total = max(current_mb - residual_mb, 0.0)
            elif lane.runtime_state in ("sleeping",) and lane.sleep_state == "sleeping":
                # Stopping a sleeping lane destroys the process; recovery
                # requires a 30-60s cold-load. Default behaviour: protect any
                # sleeping lane whose model has queued demand or score above
                # the load floor. With LOGOS_STOP_DEDUP_SIBLINGS enabled we
                # only protect the *chosen* lane (per lane_comparator) for
                # the model — extra sleeping siblings can be stopped to
                # reclaim residual without losing the wake target.
                has_real_queue = self._get_queue_depth_for_model(provider_id, lane.model_name, lanes) > 0
                has_speculative_demand = (
                    self._uses_demand_ordering() and self._demand.get_score(lane.model_name) >= self.DEMAND_LOAD_FLOOR
                )
                # Phase 3.3: self-eviction (this sleeping lane is the same
                # model as the wake/load target) is degenerate — stopping it
                # to make room for itself is always safe.
                is_self_eviction = (
                    self._eviction_gate_v2 and target_model_name is not None and lane.model_name == target_model_name
                )
                if is_self_eviction:
                    pass  # bypass demand checks below
                elif self._stop_dedup_siblings:
                    chosen = self._pick_request_target_lane(provider_id, lane.model_name)
                    is_chosen_sibling = chosen is not None and chosen.lane_id == lane.lane_id
                    if has_real_queue and is_chosen_sibling:
                        skipped.append(
                            (
                                lane.lane_id,
                                lane.model_name,
                                "chosen-sibling-with-queue",
                            )
                        )
                        continue
                    # has_speculative_demand alone no longer blocks stop:
                    # if the model is needed we'd rather cold-load fresh
                    # than hoard residuals on every provider.
                else:
                    if has_real_queue or has_speculative_demand:
                        skipped.append(
                            (
                                lane.lane_id,
                                lane.model_name,
                                f"model-demanded(real_q={has_real_queue},"
                                f"score>={self.DEMAND_LOAD_FLOOR}={has_speculative_demand})",
                            )
                        )
                        continue
                action = "stop"
                # Stopping a sleeping vLLM lane frees only the small residual
                # that CuMemAllocator + sleep_l1 leaves on the GPU — typically
                # ~750 MB per GPU for a 7-14B AWQ model.  Earlier versions of
                # this function floored freed_total at base_residency_mb (full
                # awake VRAM) on the assumption that PyTorch's caching pool
                # retained model weights invisible to --query-compute-apps.
                # Verified empirically on vLLM 0.20.0: --query-compute-apps and
                # --query-gpu=memory.used agree within ~30 MB per GPU after
                # sleep_l1, so the per-process measurement is trustworthy and
                # the floor was a 10× over-estimate that made `stop` look
                # attractive for tiny deficits.  Trust effective_vram_mb (or
                # the calibrated sleeping_residual_mb when no measurement is
                # available yet).
                residual_mb = float(lane.effective_vram_mb or 0.0)
                if residual_mb <= 0 and profile:
                    residual_mb = float(profile.sleeping_residual_mb or 0.0)
                freed_total = residual_mb
            elif lane.runtime_state in ("loaded", "running") and lane.sleep_state == "unsupported":
                # Lane was started with enable_sleep_mode=False (static
                # operator config). Sleep is impossible — the only way to
                # reclaim its VRAM is a destructive cold stop. Apply the
                # same protections used for the sleeping-lane stop branch:
                # demand checks and minimum tenure. Supported awake lanes
                # still take the sleep_l1 branch above; the sort at the end
                # of this function still prefers sleep over stop, so a
                # sibling supported lane will be picked first when one is
                # available.
                has_real_queue = self._get_queue_depth_for_model(provider_id, lane.model_name, lanes) > 0
                has_speculative_demand = (
                    self._uses_demand_ordering() and self._demand.get_score(lane.model_name) >= self.DEMAND_LOAD_FLOOR
                )
                is_self_eviction = (
                    self._eviction_gate_v2 and target_model_name is not None and lane.model_name == target_model_name
                )
                if is_self_eviction:
                    pass
                elif self._stop_dedup_siblings:
                    chosen = self._pick_request_target_lane(provider_id, lane.model_name)
                    is_chosen_sibling = chosen is not None and chosen.lane_id == lane.lane_id
                    if has_real_queue and is_chosen_sibling:
                        skipped.append(
                            (
                                lane.lane_id,
                                lane.model_name,
                                "chosen-sibling-with-queue",
                            )
                        )
                        continue
                else:
                    if has_real_queue or has_speculative_demand:
                        skipped.append(
                            (
                                lane.lane_id,
                                lane.model_name,
                                f"model-demanded(real_q={has_real_queue},"
                                f"score>={self.DEMAND_LOAD_FLOOR}={has_speculative_demand})",
                            )
                        )
                        continue
                if in_min_tenure:
                    age = (now - lane_loaded_at) if lane_loaded_at else 0.0
                    skipped.append(
                        (
                            lane.lane_id,
                            lane.model_name,
                            f"tenure({age:.1f}s/{tenure_seconds:.1f}s)",
                        )
                    )
                    continue
                action = "stop"
                current_mb = float(lane.effective_vram_mb or 0.0)
                if current_mb <= 0 and profile:
                    current_mb = self._estimate_model_loaded_vram(profile)
                freed_total = current_mb
            else:
                skipped.append(
                    (
                        lane.lane_id,
                        lane.model_name,
                        f"wrong-state(runtime={lane.runtime_state},sleep={lane.sleep_state})",
                    )
                )
                continue  # busy, cold, stopped, or starting — not evictable

            if freed_total <= 0:
                skipped.append((lane.lane_id, lane.model_name, "no-freed-vram"))
                continue

            # Distribute freed VRAM across the GPUs this lane occupies
            freed_per_gpu_val = freed_total / tp
            freed_per_gpu: dict[int, float] = {g: freed_per_gpu_val for g in (overlap if required_gpus else lane_gpus)}

            eff = self._effective_demand(lane.model_name, provider_id, lanes, lane)
            candidates.append(_Cand(lane, action, eff, freed_per_gpu))

        # Sort by (action_cost, effective_demand) ascending: prefer sleep over
        # stop at any demand level, then sacrifice least-valued models first.
        # Stopping a sleeping lane is destructive (requires cold load to recover),
        # while sleeping a loaded lane is cheap (fast wake, ~2-3s).
        _action_cost = {"sleep_l1": 0, "sleep_l2": 0, "stop": 1}
        if self._lru_policy_active():
            # LRU: same sleep-before-stop preference, but victims are ordered by
            # idle age (oldest idle start first) instead of effective demand.
            candidates.sort(
                key=lambda c: (
                    _action_cost.get(c.action, 2),
                    self._lane_idle_since.get(self._lane_key(provider_id, c.lane.lane_id), now),
                )
            )
        else:
            candidates.sort(key=lambda c: (_action_cost.get(c.action, 2), c.eff_demand))

        skipped_str = "; ".join(f"{lid}[{mn}]:{reason}" for lid, mn, reason in skipped) if skipped else "none"
        logger.info(
            "Eviction candidates for worker=%s gpus=%s deficit=%s: [%s]" " | skipped: [%s]",
            self._facade.get_provider_name(provider_id) or provider_id,
            sorted(required_gpus) if required_gpus else "any",
            {g: f"{d:.0f}MB" for g, d in per_gpu_deficit.items()},
            (
                ", ".join(
                    f"{c.lane.lane_id}(eff={c.eff_demand:.2f}, action={c.action}, "
                    f"free={sum(c.freed_per_gpu.values()):.0f}MB)"
                    for c in candidates
                )
                if candidates
                else "none"
            ),
            skipped_str,
        )

        # Greedy covering: pick candidates until all per-GPU deficits are met
        remaining: dict[int, float] = dict(per_gpu_deficit)
        chosen: list[tuple[LaneSchedulerSignals, str, float]] = []
        # Working copy of per-model loaded-lane counts. Decremented every time
        # we pick a lane in replicas-only mode so the *last* loaded copy of a
        # model is never selected. Only consulted when replicas_only is True.
        working_counts: dict[str, int] = dict(cluster_lanes_by_model or {}) if replicas_only else {}

        for cand in candidates:
            if all(v <= 0 for v in remaining.values()):
                break
            # Replicas-only gate: skip lanes whose model has only one
            # remaining loaded copy in the cluster. The "remaining" count
            # is decremented as siblings get selected earlier in this loop,
            # so we never pick the final copy of a model in this pass.
            if replicas_only:
                model_count = working_counts.get(cand.lane.model_name, 0)
                if model_count <= 1:
                    skipped.append(
                        (
                            cand.lane.lane_id,
                            cand.lane.model_name,
                            "primary (last loaded copy in cluster)",
                        )
                    )
                    continue
            # Only include if it helps at least one still-deficient GPU
            useful = any(remaining.get(g, 0) > 0 for g in cand.freed_per_gpu)
            if not useful:
                continue
            chosen.append((cand.lane, cand.action, cand.eff_demand))
            for g, freed in cand.freed_per_gpu.items():
                if g in remaining:
                    remaining[g] = max(0.0, remaining[g] - freed)
            if replicas_only:
                working_counts[cand.lane.model_name] = working_counts.get(cand.lane.model_name, 0) - 1

        if all(v <= 0 for v in remaining.values()):
            return chosen
        logger.info(
            "Eviction set INSUFFICIENT for worker=%s%s: remaining deficit=%s " "after %d candidates",
            self._facade.get_provider_name(provider_id) or provider_id,
            " (replicas-only)" if replicas_only else "",
            {g: f"{d:.0f}MB" for g, d in remaining.items() if d > 0},
            len(chosen),
        )
        return None  # couldn't cover the deficit

    def _pick_cold_load_placement(
        self,
        provider_id: int,
        load_cost_mb: float,
        tp: int,
        lanes: List[LaneSchedulerSignals],
        profiles: dict[str, "ModelProfile"],
        target_model_name: Optional[str] = None,
        *,
        cluster_lanes_by_model: Optional[dict[str, int]] = None,
    ) -> Optional[tuple[frozenset[int], list[tuple[LaneSchedulerSignals, str, float]]]]:
        """Find the best GPU set for a cold load and its required eviction set.

        Tries every combination of `tp` GPUs. For each combination, computes
        the per-GPU deficit using the cold-start free check (resident footprint
        or startup GMU reservation, plus ``PER_GPU_COLD_START_MB``)
        and calls ``_find_eviction_set``. Returns the placement whose eviction
        set has the lowest maximum effective-demand score (sacrifice
        least-valued models first).

        Replicas-first: when ``self._replica_first_eviction`` is on AND
        ``cluster_lanes_by_model`` is provided, runs a Pass 1 over all GPU
        combos restricted to replica victims (lanes whose model has another
        loaded copy elsewhere). If any combo can cover the deficit with
        replicas alone, the cheapest such placement is returned. Pass 2 is
        the legacy global eviction, used only when Pass 1 yields nothing.

        Returns (gpu_set, eviction_set) or None if no feasible placement exists.
        """
        footprint_per_gpu = load_cost_mb / max(tp, 1)
        target_profile = profiles.get(target_model_name) if target_model_name else None
        per_gpu_free = self._get_per_gpu_free(provider_id)

        if not per_gpu_free:
            # No per-GPU info — fall back to aggregate check with no GPU constraint.
            # Add per-GPU cold-start headroom (×tp) so the aggregate path is as
            # conservative as the per-GPU path; otherwise tight aggregate fits
            # silently bypass the runtime overhead allowance.
            capacity = self._safe_get_capacity(provider_id)
            available = float(capacity.available_vram_mb) if capacity else 0.0
            needed = load_cost_mb + tp * self.PER_GPU_COLD_START_MB
            deficit = max(0.0, needed - available)
            if deficit <= 0:
                return frozenset(), []
            # Replicas-first pass for the aggregate path
            if self._replica_first_eviction and cluster_lanes_by_model is not None:
                eviction_set = self._find_eviction_set(
                    provider_id,
                    frozenset(),
                    {},
                    lanes,
                    profiles,
                    target_model_name=target_model_name,
                    replicas_only=True,
                    cluster_lanes_by_model=cluster_lanes_by_model,
                )
                if eviction_set is not None:
                    return frozenset(), eviction_set
            eviction_set = self._find_eviction_set(
                provider_id,
                frozenset(),
                {},
                lanes,
                profiles,
                target_model_name=target_model_name,
            )
            if eviction_set is None:
                return None
            return frozenset(), eviction_set

        all_gpu_ids = sorted(per_gpu_free.keys())
        if len(all_gpu_ids) < tp:
            return None  # Not enough GPUs

        # Cold EngineCore init needs max(footprint, startup-GMU × total) free per
        # rank — see _cold_start_per_gpu_need_mb. Raise the deficit against that
        # bound so eviction is planned when residual free would pass the smaller
        # weights+KV estimate but fail vLLM's request_memory gate.
        per_gpu_total = self._get_per_gpu_total(provider_id) or {}

        def _try(replicas_only: bool):
            """Iterate GPU combos, return cheapest placement found in this mode."""
            best_local: Optional[tuple[frozenset[int], list, float]] = None
            for gpu_combo in combinations(all_gpu_ids, tp):
                gpu_set = frozenset(gpu_combo)
                per_gpu_deficit: dict[int, float] = {}
                for g in gpu_set:
                    free = per_gpu_free.get(g, 0.0)
                    need_g = self._cold_start_per_gpu_need_mb(
                        footprint_per_gpu,
                        per_gpu_total.get(g, 0.0),
                        target_profile,
                        provider_id=provider_id,
                        model_name=target_model_name,
                    )
                    deficit = max(0.0, need_g - free)
                    if deficit > 0:
                        per_gpu_deficit[g] = deficit
                eviction_set = self._find_eviction_set(
                    provider_id,
                    gpu_set,
                    per_gpu_deficit,
                    lanes,
                    profiles,
                    target_model_name=target_model_name,
                    replicas_only=replicas_only,
                    cluster_lanes_by_model=cluster_lanes_by_model,
                )
                if eviction_set is None:
                    continue
                max_score = max((s for _, _, s in eviction_set), default=0.0)
                if best_local is None or max_score < best_local[2]:
                    best_local = (gpu_set, eviction_set, max_score)
            return best_local

        # Pass 1: replicas-only — preserves the last loaded copy of each model.
        if self._replica_first_eviction and cluster_lanes_by_model is not None:
            best_replicas = _try(replicas_only=True)
            if best_replicas is not None:
                return best_replicas[0], best_replicas[1]

        # Pass 2: global eviction (legacy behaviour). Reached when replicas
        # alone can't cover the deficit, or when the feature is disabled.
        best = _try(replicas_only=False)
        if best is None:
            return None
        return best[0], best[1]

    @staticmethod
    def _parse_gpu_device_ids(gpu_devices: str | None) -> tuple[int, ...]:
        if not gpu_devices:
            return ()
        result: set[int] = set()
        for part in str(gpu_devices).split(","):
            part = part.strip()
            if part.isdigit():
                result.add(int(part))
        return tuple(sorted(result))

    def _update_idle_tracking(self, provider_id: int, lanes: List[LaneSchedulerSignals]) -> None:
        """Track idle durations per lane."""
        now = time.time()
        active_keys = set()
        for lane in lanes:
            key = self._lane_key(provider_id, lane.lane_id)
            active_keys.add(key)
            is_active = (
                lane.active_requests > 0
                or lane.queue_waiting > 0
                or self._lane_waiter_count(provider_id, lane.model_name) > 0
            )
            is_sleeping = lane.sleep_state == "sleeping"
            was_sleeping = key in self._lane_sleep_since or self._lane_sleep_level.get(key, 0) > 0

            if is_active:
                self._lane_idle_since[key] = now
            elif was_sleeping and not is_sleeping:
                self._lane_idle_since[key] = now
            elif key not in self._lane_idle_since:
                self._lane_idle_since[key] = now

            # A request that began or finished since the last poll is activity
            # the instantaneous concurrency sample above cannot see: a blocking
            # action (e.g. a long cold load) can stall the cycle long enough that
            # a short request starts and completes entirely between two polls. The
            # facade records a monotonic last-activity timestamp fed by request
            # events; a lane cannot have been idle since before it last did work,
            # so push the idle start forward to that point.
            last_activity = self._facade.get_model_last_activity(provider_id, lane.model_name)
            if last_activity is not None:
                current = self._lane_idle_since.get(key)
                if current is None or last_activity > current:
                    self._lane_idle_since[key] = last_activity

            if is_sleeping:
                self._lane_sleep_since.setdefault(key, now)
                self._lane_sleep_level[key] = max(self._lane_sleep_level.get(key, 0), 1)
            else:
                self._lane_sleep_since.pop(key, None)
                self._lane_sleep_level.pop(key, None)

        # Clean up lanes that no longer exist
        tracked_keys = {
            key
            for key in (set(self._lane_idle_since) | set(self._lane_sleep_since) | set(self._lane_sleep_level))
            if key[0] == provider_id
        }
        stale = [k for k in tracked_keys if k not in active_keys]
        for k in stale:
            self._clear_lane_tracking(k)

    def _compute_idle_actions(self, provider_id: int, lanes: List[LaneSchedulerSignals]) -> List[CapacityPlanAction]:
        """Compute background sleep actions for idle lanes.

        The background planner never stops lanes just because they have been idle.
        Lane removal is only done by explicit reclaim when another request/load
        actually needs the VRAM.
        """
        now = time.time()
        actions = []

        # Never sleep the only usable lane on a worker — it would leave
        # the worker with zero serving capacity.
        active_lanes = [lane for lane in lanes if lane.runtime_state not in ("stopped", "error", "cold")]
        if len(active_lanes) <= 1:
            if active_lanes:
                logger.info(
                    "Skipping idle sleep for provider %s: only 1 active lane (%s)",
                    self._facade.get_provider_name(provider_id) or provider_id,
                    active_lanes[0].lane_id,
                )
            return []

        for lane in lanes:
            key = self._lane_key(provider_id, lane.lane_id)
            idle_start = self._lane_idle_since.get(key)
            sleep_start = self._lane_sleep_since.get(key)
            sleep_level = self._lane_sleep_level.get(key, 0)
            idle_seconds = (now - idle_start) if idle_start is not None else None
            sleep_seconds = (now - sleep_start) if sleep_start is not None else None

            if idle_seconds is not None or sleep_seconds is not None:
                logger.info(
                    "Idle check lane=%s model=%s state=%s/%s idle=%.0fs sleep=%.0fs sleep_level=%d",
                    lane.lane_id,
                    lane.model_name,
                    lane.runtime_state,
                    lane.sleep_state,
                    idle_seconds or 0.0,
                    sleep_seconds or 0.0,
                    sleep_level,
                )

            # Skip lanes that are already stopped/error
            if lane.runtime_state in ("stopped", "error", "cold"):
                continue

            # A lane an operator locked warm never goes to sleep on a timer.
            if self.is_lane_locked(provider_id, lane.lane_id):
                continue

            # Requests already reserved for this model that have not reached
            # the worker yet do not show in active_requests. Sleeping the only
            # lane that could serve them strands them until a wake.
            if self._model_inflight_without_other_lane(provider_id, lane.model_name, lane.lane_id):
                continue

            # Sleep L2 after 10 minutes of observed L1 sleep
            if (
                lane.sleep_state == "sleeping"
                and lane.active_requests == 0
                and self._get_queue_depth_for_model(provider_id, lane.model_name, lanes) == 0
                and sleep_level < 2
                and sleep_seconds is not None
                and sleep_seconds >= self.IDLE_SLEEP_L2
            ):
                actions.append(
                    CapacityPlanAction(
                        action="sleep_l2",
                        provider_id=provider_id,
                        lane_id=lane.lane_id,
                        model_name=lane.model_name,
                        params={"level": 2},
                        reason=f"Sleeping L1 for {sleep_seconds:.0f}s, deepening to L2",
                    )
                )
                continue

            # Sleep L1 after 5 minutes idle (awake or unknown state, no active requests)
            if (
                lane.sleep_state in ("awake", "unknown")
                and lane.runtime_state in ("loaded", "running")
                and lane.active_requests == 0
                and self._get_queue_depth_for_model(provider_id, lane.model_name, lanes) == 0
                and sleep_level < 1
                and idle_seconds is not None
                and idle_seconds >= self.IDLE_SLEEP_L1
            ):
                actions.append(
                    CapacityPlanAction(
                        action="sleep_l1",
                        provider_id=provider_id,
                        lane_id=lane.lane_id,
                        model_name=lane.model_name,
                        params={"level": 1},
                        reason=f"Idle for {idle_seconds:.0f}s, sleeping L1",
                    )
                )

        return actions

    def _has_vram_pressure(self, provider_id: int, exclude_model: str) -> bool:
        """Check if other models need VRAM on this provider.

        Returns True when:
        - Another model has demand but no lane (needs load), OR
        - Available VRAM is below 20% and there's any other model demand
        """
        ranked = self._demand.get_ranked_models()
        other_demand = [(name, score) for name, score in ranked if name != exclude_model and score > 0]
        if not other_demand:
            return False

        # Check if any demanded model has no lane (would need a cold load)
        try:
            lanes = self._facade.get_all_provider_lane_signals(provider_id)
        except Exception:
            return False
        active_models = {lane.model_name for lane in lanes}
        for name, score in other_demand:
            if name not in active_models and score >= self.DEMAND_LOAD_THRESHOLD:
                return True

        # Check if VRAM is tight: less than 20 % of total free.
        capacity = self._safe_get_capacity(provider_id)
        if capacity is not None:
            total = float(capacity.total_vram_mb)
            available = float(capacity.available_vram_mb)
            if total > 0 and available / total < 0.20:
                return True

        return False

    # ------------------------------------------------------------------
    # Cluster-wide aggregation helpers
    # ------------------------------------------------------------------

    def _count_loaded_lanes_per_model(self) -> dict[str, int]:
        """Count loaded/running lanes across the whole cluster, keyed by model.

        Used by the replicas-first eviction pass to identify lanes that have
        siblings (count > 1) vs lanes that are the last loaded copy of their
        model (count == 1). Sleeping lanes are not counted — a sleeping
        replica isn't a serving replica.
        """
        counts: dict[str, int] = {}
        for pid in self._facade.provider_ids():
            try:
                lanes = self._facade.get_all_provider_lane_signals(pid)
            except Exception:
                continue
            for lane in lanes:
                if lane.runtime_state in ("loaded", "running"):
                    counts[lane.model_name] = counts.get(lane.model_name, 0) + 1
        return counts

    # ------------------------------------------------------------------
    # Cross-provider best-first ranking
    # ------------------------------------------------------------------

    def _estimate_demand_action_cost(
        self,
        provider_id: int,
        model_name: str,
        lanes: List[LaneSchedulerSignals],
        profiles: dict[str, "ModelProfile"],
        capacity,
    ) -> Optional[tuple[float, float]]:
        """Heuristic cost (seconds) to serve `model_name` on this provider.

        Returns ``(target_cost + victim_cost, free_vram_mb)`` for ranking, or
        ``None`` if the model is not feasibly servable on this provider.

        Used by :meth:`_rank_providers_for_demanded_models` to pick the
        cheapest worker per demanded model in a cycle. The number is rough
        on purpose — the planner re-derives the actual eviction set inside
        :meth:`_compute_demand_actions`. What we need here is just the
        relative ordering so a fast wake on one worker can outrank a slow
        cold-load on another regardless of iteration order.

        Cost model:
          - Awake usable lane already exists  → 0  (nothing to do)
          - Sleeping lane exists              → TARGET_ACTION_COST_S["wake"]
          - No lane                           → TARGET_ACTION_COST_S["load"]
          - Plus the cheapest available victim cost if the action needs
            eviction (i.e. estimated load/wake MB exceeds current free VRAM).
        """
        model_lanes = [lane for lane in lanes if lane.model_name == model_name]
        awake_lanes = [
            lane
            for lane in model_lanes
            if lane.runtime_state in ("loaded", "running") and lane.sleep_state != "sleeping"
        ]
        sleeping_lanes = [
            lane
            for lane in model_lanes
            if lane.sleep_state == "sleeping" and not self._lane_is_in_wake_failure_cooldown(provider_id, lane.lane_id)
        ]

        free_vram = float(getattr(capacity, "available_vram_mb", 0) or 0) if capacity else 0.0

        # Already loaded and serving — no planner action needed, cost 0.
        # Returned so ties between providers (e.g. two workers each with a
        # loaded lane) tie-break on free VRAM downstream rather than this
        # provider always claiming the model.
        if awake_lanes:
            return (0.0, free_vram)

        # A cold load this worker just failed cannot serve the model, so it
        # must not win the ranking either. The execution pass drops a load in
        # cooldown (see the pre-pass in _validate_vram_budget), but the ranker runs
        # first: leaving the failed worker as winner makes every other worker
        # skip the model with "best-first ranker picked worker=X", and then X's
        # own action is thrown away — nothing is placed anywhere until the
        # cooldown expires. Observed in production on 2026-08-21, where a
        # worker whose vLLM died during startup kept winning the ranking for
        # the next two minutes while the other worker that could have served
        # the model sat idle.
        #
        # Only the cold-load path is gated: a sleeping lane is a wake, which
        # has its own cooldown and is already filtered above. The gate covers
        # more than the replica-1 cooldown: an errored replica of the model
        # holds its lane id, and loading another copy under a fresh suffix
        # would just produce another errored lane — so the worker is
        # infeasible while any of the model's lanes is errored or cooling
        # down.
        if not sleeping_lanes:
            blocked_reason = self._model_cold_load_blocked_reason(provider_id, model_name, model_lanes)
            if blocked_reason is not None:
                return None

        profile = profiles.get(model_name)

        if sleeping_lanes:
            target_cost = self.TARGET_ACTION_COST_S["wake"]
            # Wake VRAM need = loaded_vram - residual (the lane already holds
            # residual, so we only need to re-allocate the KV pool).
            if profile is not None:
                loaded_mb = self._estimate_model_loaded_vram(profile)
                residual_mb = float(profile.sleeping_residual_mb or 0.0)
                needed_mb = max(loaded_mb - residual_mb, 0.0)
            else:
                needed_mb = 0.0
        else:
            # A model never calibrated here can't actually load
            # (see _load_requires_calibration) — mark infeasible before
            # it wins the ranking on a falsely cheap 4096 MB guess, leaving
            # every provider that could serve it deferring to a dead end.
            if self._load_requires_calibration(profile) or not self._fits_host_ram(provider_id, model_name, profile):
                return None
            target_cost = self.TARGET_ACTION_COST_S["load"]
            # Cold-load VRAM need = full base_residency (with KV+TP if profile knows).
            if profile is not None:
                needed_mb = self._estimate_model_loaded_vram(profile)
            else:
                # Unknown model — assume something modest so we don't unfairly
                # rule out providers; the real placement check will catch
                # infeasibility later.
                needed_mb = 4096.0

        victim_cost = 0.0
        if needed_mb > free_vram:
            # Eviction will be needed. Pick the cheapest available victim type:
            # sleep_l1 if any non-target lane can sleep, otherwise stop.
            # A locked lane is never evicted, so it is no victim here either:
            # counting it would let a worker that cannot make room outrank one
            # that can, and the planning pass would then place nothing.
            victims = [
                lane
                for lane in lanes
                if lane.model_name != model_name and not self.is_lane_locked(provider_id, lane.lane_id)
            ]
            if self._locked_lanes_hold_needed_room(provider_id, model_name, lanes, needed_mb, free_vram):
                return None
            other_can_sleep = any(
                lane.runtime_state in ("loaded", "running") and lane.sleep_state == "awake" for lane in victims
            )
            other_has_any_lane = bool(victims)
            if other_can_sleep:
                victim_cost = self.VICTIM_ACTION_COST_S["sleep_l1"]
            elif other_has_any_lane:
                victim_cost = self.VICTIM_ACTION_COST_S["stop"]
            else:
                # No eviction candidates at all — this provider cannot satisfy
                # the deficit. Mark infeasible.
                return None

        return (target_cost + victim_cost, free_vram)

    def _locked_lanes_hold_needed_room(
        self,
        provider_id: int,
        model_name: str,
        lanes: List[LaneSchedulerSignals],
        needed_mb: float,
        free_vram: float,
        wake_target_lane_id: Optional[str] = None,
    ) -> bool:
        """Whether ``needed_mb`` stays out of reach because locked lanes keep the VRAM.

        True only when a locked lane is in the way: free VRAM plus everything
        the unlocked lanes could give back is still short. Lanes of other
        models can always give room; with ``wake_target_lane_id`` set, so can
        the model's own sleeping replicas other than the one being woken,
        since a wake may stop a sleeping sibling.
        """
        others = [
            lane
            for lane in lanes
            if lane.model_name != model_name
            or (
                wake_target_lane_id is not None
                and lane.lane_id != wake_target_lane_id
                and lane.sleep_state == "sleeping"
            )
        ]
        victims = [lane for lane in others if not self.is_lane_locked(provider_id, lane.lane_id)]
        if len(victims) == len(others):
            return False
        freeable_mb = sum(float(lane.effective_vram_mb or 0.0) for lane in victims)
        return free_vram + freeable_mb < needed_mb

    def locked_lanes_block_model(self, provider_id: int, model_name: str) -> bool:
        """Whether locked lanes leave no room to load or wake ``model_name`` on this worker.

        A locked lane is never slept or stopped to make room, so a request
        queued for such a worker would wait for a lane that cannot appear. The
        scheduler asks this before it ranks a worker that has no awake lane of
        the model. Answers False whenever the worker's state or the model's
        footprint is unknown: only a known shortfall rules a worker out.

        Args:
            provider_id: The worker to check.
            model_name: The model a request wants served there.

        Returns:
            True when the model's VRAM need exceeds what the worker has free
            plus what its unlocked lanes could release.
        """
        try:
            lanes = self._facade.get_all_provider_lane_signals(provider_id)
            profile = self._facade.get_model_profiles(provider_id).get(model_name)
            capacity = self._facade.get_capacity_info(provider_id)
        except Exception:
            return False
        if profile is None or capacity is None:
            return False

        model_lanes = [lane for lane in lanes if lane.model_name == model_name]
        # A lane that serves, or one whose start or wake is already under way,
        # needs no further room: its VRAM is taken out of the free figure
        # already.
        if any(
            lane.runtime_state == "starting"
            or (lane.runtime_state in ("loaded", "running") and lane.sleep_state != "sleeping")
            for lane in model_lanes
        ):
            return False
        if self._model_wake_in_progress(provider_id, model_name):
            return False

        needed_mb = self._estimate_model_loaded_vram(profile)
        wake_target = next((lane for lane in model_lanes if lane.sleep_state == "sleeping"), None)
        if wake_target is not None:
            # A wake only re-allocates what the sleeping lane gave up.
            needed_mb = max(needed_mb - float(profile.sleeping_residual_mb or 0.0), 0.0)
        free_vram = float(getattr(capacity, "available_vram_mb", 0) or 0)
        return self._locked_lanes_hold_needed_room(
            provider_id,
            model_name,
            lanes,
            needed_mb,
            free_vram,
            wake_target_lane_id=wake_target.lane_id if wake_target is not None else None,
        )

    def _model_wake_in_progress(self, provider_id: int, model_name: str) -> bool:
        """Whether the worker reports a lane of ``model_name`` in the middle of waking.

        A waking lane keeps reporting itself as sleeping until the wake has
        finished, while the VRAM it allocates is already missing from the
        worker's free figure.
        """
        if self._registry is None:
            return False
        snap = self._registry.peek_runtime_snapshot(provider_id)
        lanes = ((snap or {}).get("runtime") or {}).get("lanes") or []
        if not isinstance(lanes, list):
            return False
        return any(
            isinstance(lane, dict) and lane.get("model") == model_name and lane.get("transition") == "waking"
            for lane in lanes
        )

    def _rank_providers_for_demanded_models(
        self,
        provider_ids: list[int],
        ranked: list[tuple[str, float]],
    ) -> dict[str, int]:
        """Pre-cycle pass: pick the cheapest worker for each demanded model.

        Iterates every (provider, model) pair, estimates the per-pair cost
        via :meth:`_estimate_demand_action_cost`, and returns a mapping
        ``{model_name: winning_provider_id}``. Tie-breaks by free-VRAM
        descending, then provider_id ascending for determinism.

        Models with no feasible provider are simply omitted from the result;
        the per-provider planning loop will naturally produce no action for
        them.

        Logs one line per model showing the candidate scores.
        """
        # best[model] = (provider_id, cost, free_vram)
        best: dict[str, tuple[int, float, float]] = {}
        # For per-model logging
        scored_by_model: dict[str, list[tuple[int, float, float]]] = {}

        for provider_id in provider_ids:
            try:
                lanes = self._facade.get_all_provider_lane_signals(provider_id)
            except Exception:
                continue
            try:
                profiles = self._facade.get_model_profiles(provider_id)
            except Exception:
                profiles = {}
            try:
                capabilities = set(self._facade.get_worker_capabilities(provider_id))
            except Exception:
                capabilities = set()
            try:
                capacity = self._facade.get_capacity_info(provider_id)
            except Exception:
                capacity = None

            for model_name, _score in ranked:
                if capabilities and model_name not in capabilities:
                    continue
                scored = self._estimate_demand_action_cost(
                    provider_id,
                    model_name,
                    lanes,
                    profiles,
                    capacity,
                )
                if scored is None:
                    continue
                cost, free_vram = scored
                scored_by_model.setdefault(model_name, []).append((provider_id, cost, free_vram))
                current = best.get(model_name)
                if (
                    current is None
                    or cost < current[1]
                    or (cost == current[1] and free_vram > current[2])
                    or (cost == current[1] and free_vram == current[2] and provider_id < current[0])
                ):
                    best[model_name] = (provider_id, cost, free_vram)

        for model_name, scores in scored_by_model.items():
            winner_pid, winner_cost, _ = best[model_name]
            ranked_str = ", ".join(
                f"{self._facade.get_provider_name(pid) or pid}={cost:.1f}s"
                for pid, cost, _ in sorted(scores, key=lambda x: x[1])
            )
            logger.info(
                "Best-first ranking: model=%s winner=%s cost=%.1fs candidates=[%s]",
                model_name,
                self._facade.get_provider_name(winner_pid) or winner_pid,
                winner_cost,
                ranked_str,
            )

        return {m: pid for m, (pid, _, _) in best.items()}

    # ------------------------------------------------------------------
    # Demand-based actions
    # ------------------------------------------------------------------

    def _balance_wake_reason(
        self,
        provider_id: int,
        model_name: str,
        lanes: List[LaneSchedulerSignals],
        winner_pid: int,
        cycle_balance_wake_models: Optional[set[str]],
    ) -> Optional[str]:
        """Decide whether this NON-winning provider should balance-wake.

        Called from the demand loop when the best-first ranker picked a
        different (cheaper) worker for the model. Returns the planned
        action's reason when a balance-wake is warranted, else None.

        Eligibility (all required):
          - the model was not already balance-woken elsewhere this cycle
            (one extra replica per cycle is the escalation step),
          - the winner is AWAKE for the model (it is the saturated incumbent,
            not a replica that also needs waking itself),
          - the winner's combined demand for the model (active + vLLM queue
            + scheduler queue) is >= BALANCE_WAKE_QUEUE_FLOOR,
          - this provider has a sleeping lane for the model (wake path only —
            a cold load is a replication decision, not a balance one).

        Balance-wake is always on (no flag): it only spends VRAM an
        idle-slept replica already parked, and the guardrails above keep it
        from evicting, cold-loading, or fanning out.

        VRAM feasibility and the no-eviction rule are enforced by the caller:
        the WAKE branch only proceeds with the pre-computed reason when the
        eviction set is empty.
        """
        if cycle_balance_wake_models is not None and model_name in cycle_balance_wake_models:
            logger.info(
                "Skipping balance-wake of %s on worker=%s: already balance-woken this cycle",
                model_name,
                self._facade.get_provider_name(provider_id) or provider_id,
            )
            return None
        # Local check first — the common skip case (this worker has no
        # sleeping lane for the model) exits before touching the winner.
        sleeping = [
            lane
            for lane in lanes
            if lane.model_name == model_name
            and lane.sleep_state == "sleeping"
            and not self._lane_is_in_wake_failure_cooldown(provider_id, lane.lane_id)
        ]
        if not sleeping:
            return None
        try:
            winner_lanes = self._facade.get_all_provider_lane_signals(winner_pid)
        except Exception:
            return None
        winner_awake = any(
            lane.model_name == model_name
            and lane.runtime_state in ("loaded", "running")
            and lane.sleep_state != "sleeping"
            for lane in winner_lanes
        )
        if not winner_awake:
            return None
        winner_queue = self._get_queue_depth_for_model(winner_pid, model_name, winner_lanes)
        if winner_queue < self.BALANCE_WAKE_QUEUE_FLOOR:
            logger.info(
                "Skipping balance-wake of %s on worker=%s: winner queue=%d < floor=%d",
                model_name,
                self._facade.get_provider_name(provider_id) or provider_id,
                winner_queue,
                self.BALANCE_WAKE_QUEUE_FLOOR,
            )
            return None
        winner_name = self._facade.get_provider_name(winner_pid) or winner_pid
        return (
            f"Balance-wake: winner={winner_name} queue_depth={winner_queue} "
            f"≥ floor={self.BALANCE_WAKE_QUEUE_FLOOR}; VRAM free"
        )

    def _provider_serves_model(self, provider_id: int, model_name: str) -> bool:
        """True while the provider holds an awake lane for the model.

        Same "active" predicate the demand pass applies to the worker it is
        planning for: loaded/running and not asleep. The best-first gate
        uses it to tell a winner that only wants a speculative additional
        lane (scale-out) from one that still needs its first — an awake
        winner can only plan scale-out for the model, a non-awake winner
        plans a first lane of its own and best-first keeps deciding between
        the two.
        """
        try:
            provider_lanes = self._facade.get_all_provider_lane_signals(provider_id)
        except Exception:
            return False
        return any(
            lane.model_name == model_name
            and lane.runtime_state in ("loaded", "running")
            and lane.sleep_state != "sleeping"
            for lane in provider_lanes
        )

    def _compute_demand_actions(
        self,
        provider_id: int,
        lanes: List[LaneSchedulerSignals],
        *,
        cycle_planned_models: Optional[set[str]] = None,
        cycle_planned_additional_models: Optional[set[str]] = None,
        best_provider_for_model: Optional[dict[str, int]] = None,
        cluster_lanes_by_model: Optional[dict[str, int]] = None,
        cycle_balance_wake_models: Optional[set[str]] = None,
        cycle_reserved_lane_ids: Optional[dict[int, set[str]]] = None,
        cycle_claimed_gpus_by_provider: Optional[dict[int, set[int]]] = None,
        only_model: Optional[str] = None,
    ) -> List[CapacityPlanAction]:
        """Compute wake/load actions based on demand patterns.

        Decision tree for both wake and load:

        1.  Compute effective_demand = score + QUEUE_WEIGHT × queue_waiting and
            consider candidates in that order (not historical score alone).
        2.  Find the minimum-score eviction set needed to free enough GPU memory.
        3a. Eviction set is EMPTY  → resources freely available; act on any demand
            above the floor (DEMAND_WAKE_FLOOR / DEMAND_LOAD_FLOOR).  This covers
            the common cases: plenty of VRAM, sleeping lane, or a cold empty worker.
        3b. Eviction set is NON-EMPTY → resources are contested; only act when
            effective_demand(target) > sum(non-self victim demands) × RATIO.
            Explicit queued demand may bypass that historical ratio when victims
            are idle — an exception for real waiters, not a claim that queue
            priority equals the sum-ratio rule everywhere.
        3c. Eviction set is None     → can't make room at all; skip this model.

        Speculative residency (empty-queue wake/load, additional copies,
        balance-wake vs other waiters, capability seed without local queue) —
        free-VRAM or eviction-requiring — yields when its GPUs overlap capacity
        still needed by a queued cold/wake waiter (including footprints claimed
        earlier this cycle via ``cycle_claimed_gpus_by_provider``). Genuinely
        spare/disjoint free-VRAM proactivity and drain stay enabled.

        When an eviction set is non-empty, the sleep/stop actions for the victims
        are prepended to the batch so _validate_vram_budget sees freed VRAM before
        the load/wake consumes it.
        """
        if self._registry.peek_runtime_snapshot(provider_id) is None:
            logger.info(
                "Skipping demand actions for worker=%s: no active logosnode runtime snapshot",
                self._facade.get_provider_name(provider_id) or provider_id,
            )
            return []

        # If the request-time path has an in-flight VRAM reservation (cold load,
        # wake) for this provider, back off entirely.  The VRAM ledger subtracts
        # reserved memory from available-VRAM, causing the planner to see
        # artificially low free VRAM and emit spurious evictions (e.g. stopping a
        # sleeping lane that has plenty of room to coexist with the incoming model).
        # The planner will retry next cycle once the reservation clears.
        #
        # We check both the ledger (covers the load/wake phase after the capacity
        # lock is released) and the lock itself (covers the reclaim phase before
        # the reservation is created).
        # Phase 3.4: under LOGOS_EVICTION_GATE_V2 the ledger check moves into
        # the per-model loop so disjoint-GPU planning isn't blocked by an
        # unrelated in-flight reservation. The capacity-lock check stays at
        # function-level — that lock serializes reclaim+commit on the provider
        # and dropping it would race the ledger update.
        committed = self._vram_ledger.get_committed_mb(provider_id)
        capacity_locked = self._provider_capacity_lock(provider_id).locked()
        if capacity_locked:
            logger.info(
                "Skipping demand planning for worker=%s: provider capacity lock" " held (committed=%.0fMB)",
                self._facade.get_provider_name(provider_id) or provider_id,
                committed,
            )
            return []
        if committed > 0 and not self._eviction_gate_v2:
            logger.info(
                "Skipping demand planning for worker=%s: " "in-flight VRAM reservation (committed=%.0fMB)",
                self._facade.get_provider_name(provider_id) or provider_id,
                committed,
            )
            return []

        actions = []
        ranked = self._demand.get_ranked_models()
        try:
            profiles = self._facade.get_model_profiles(provider_id)
        except Exception:
            profiles = {}
        try:
            capabilities = set(self._facade.get_worker_capabilities(provider_id))
        except Exception:
            capabilities = set()
        try:
            capacity = self._facade.get_capacity_info(provider_id)
        except Exception:
            capacity = None

        lanes_by_model: dict[str, List[LaneSchedulerSignals]] = {}
        for lane in lanes:
            lanes_by_model.setdefault(lane.model_name, []).append(lane)

        planned_models: set[str] = set()
        # Which of those were speculative additional lanes — lifted into the
        # cycle-wide set at the end so the dedup check and the replication
        # pass can tell an extra copy apart from a demand-driven first lane.
        planned_additional_models: set[str] = set()
        # Every lane id this worker holds (seeded by the cycle) plus every
        # id a load planned earlier this cycle claimed: the suffix scheme is
        # not unique across models, so each new load must claim its id here
        # before the next model's allocation runs. (An explicit None check:
        # `or {}` would replace a caller's empty dict with a throwaway one
        # and silently drop the claims.)
        if cycle_reserved_lane_ids is None:
            cycle_reserved_lane_ids = {}
        reserved_lane_ids = cycle_reserved_lane_ids.setdefault(provider_id, set())
        # Track which lanes have already been claimed as eviction victims this
        # cycle so we don't evict the same lane twice for two different loads.
        claimed_victims: set[str] = set()
        # GPUs claimed by queued first-lane wake/load (this provider). Shared
        # across the cycle when the caller threads the dict; otherwise a local
        # set keeps unit-test call sites working without new required kwargs.
        if cycle_claimed_gpus_by_provider is None:
            cycle_claimed_gpus_by_provider = {}
        cycle_claimed_gpus = cycle_claimed_gpus_by_provider.setdefault(provider_id, set())

        # Build candidate list: ranked demand models + any capability model
        # with queued scheduler requests (covers cold models whose demand
        # decayed but still have requests waiting in the scheduler queue)
        # + any model with a request waiting for a lane here. A waiter can
        # have no demand score at all: demand is recorded only for the top
        # classification choice, and a score decays while the request waits.
        candidates: list[tuple[str, float]] = list(ranked)
        ranked_names = {m for m, _ in ranked}
        for cap_model in capabilities - ranked_names:
            sq = self._facade.get_scheduler_queue_depth_by_model_name(cap_model, provider_id)
            if sq > 0:
                candidates.append((cap_model, 0.0))
        if not self._uses_demand_ordering():
            candidates.extend((model, 0.0) for model in self._announced_use if model not in {m for m, _ in candidates})
        listed = {m for m, _ in candidates}
        for waiter_model in sorted(self._lane_waiter_models(provider_id) - listed):
            candidates.append((waiter_model, 0.0))

        # Rank by actual effective demand (historical score + queue weight),
        # not historical score alone. Deterministic ties: higher queue first,
        # then model name.
        if self._uses_demand_ordering():
            candidates = sorted(
                candidates,
                key=lambda item: (
                    -self._effective_demand(item[0], provider_id, lanes),
                    -self._get_queue_depth_for_model(provider_id, item[0], lanes),
                    item[0],
                ),
            )
        else:
            candidates = sorted(
                (
                    (model, score)
                    for model, score in candidates
                    if self._get_queue_depth_for_model(provider_id, model, lanes) > 0 or self._has_announced_use(model)
                ),
                key=lambda item: (self._first_waiting_at(provider_id, item[0]), item[0]),
            )
        if only_model is not None:
            candidates = [item for item in candidates if item[0] == only_model]

        for model_name, score in candidates:
            if capabilities and model_name not in capabilities:
                continue
            # An awake, live lane for this model on this worker — i.e. the
            # model is already served here. The negation (a first lane) is
            # what both suppression exceptions below compare against: a
            # first lane is demand-driven — it is the difference between
            # serving and queueing — while a plan on a worker that already
            # serves the model is only speculative scale-out.
            first_lane_here = not any(
                lane.model_name == model_name
                and lane.runtime_state in ("loaded", "running")
                and lane.sleep_state != "sleeping"
                for lane in lanes_by_model.get(model_name, [])
            )
            if not self._uses_demand_ordering() and not first_lane_here:
                continue
            # Phase 1.3: skip a model that another provider already planned a
            # wake/load for in this same cycle. Prevents two providers from
            # racing to cold-load the same model when both have capability.
            #
            # Exception: what was planned elsewhere was only a speculative
            # *additional* lane. A first lane on this worker is demand-driven
            # — it is the difference between serving and queueing — while the
            # extra copy is opportunistic, so the necessary action must not
            # be displaced by the optional one.
            if self._cross_provider_dedup and cycle_planned_models is not None and model_name in cycle_planned_models:
                if not (
                    first_lane_here
                    and cycle_planned_additional_models is not None
                    and model_name in cycle_planned_additional_models
                ):
                    logger.info(
                        "Skipping demand action for worker=%s model=%s: already planned"
                        " for another worker this cycle",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        model_name,
                    )
                    continue
            # Cross-provider best-first: if a pre-cycle ranking picked a
            # different worker as the cheapest for this model, skip here so
            # the winner can serve it (wake on a sleeping lane beats a cold
            # load on a different worker even when both have capability).
            #
            # Exception 1: balance wake. The ranker's cost model answers
            # "which worker is cheapest to make able to serve" — an awake
            # lane costs 0.0s and always wins over a 2.0s wake, so a
            # sleeping standby replica of a hot model is skipped forever
            # while the awake incumbent's queue grows. When the winner is
            # saturated, fall through so the WAKE branch can spread the
            # load (wake path only, never evicts — enforced below).
            #
            # Exception 2: a queued first lane against a serving winner.
            # An awake winner costs 0.0, so it always wins the ranking —
            # but a winner that already serves the model can only plan a
            # speculative *additional* lane this cycle (scale-out), while
            # this worker's first lane is the demand-driven action:
            # requests are queued for it here and the replication pass
            # cannot compensate (it never evicts, and it needs sustained
            # demand the queued request may not yet produce). The optional
            # copy must not veto the necessary one. Queued demand is the
            # deliberate trigger: a mere speculative score keeps the
            # ranker's decision (a cold load for score alone is a
            # replication decision, not a demand one). The inverse stays
            # suppressed: a winner without an awake lane plans a first
            # lane of its own (wake or cold load), and best-first keeps
            # deciding between two first lanes.
            balance_wake_reason: Optional[str] = None
            if (
                self._cross_provider_best_first
                and best_provider_for_model is not None
                and best_provider_for_model.get(model_name, provider_id) != provider_id
            ):
                winner_pid = best_provider_for_model[model_name]
                balance_wake_reason = self._balance_wake_reason(
                    provider_id,
                    model_name,
                    lanes,
                    winner_pid,
                    cycle_balance_wake_models,
                )
                if balance_wake_reason is None:
                    queued_here = self._get_queue_depth_for_model(provider_id, model_name, lanes)
                    if first_lane_here and queued_here > 0 and self._provider_serves_model(winner_pid, model_name):
                        logger.info(
                            "Allowing first lane for worker=%s model=%s: best-first"
                            " winner worker=%s already serves the model (it only plans an"
                            " additional lane) and %d request(s) are queued here",
                            self._facade.get_provider_name(provider_id) or provider_id,
                            model_name,
                            self._facade.get_provider_name(winner_pid) or winner_pid,
                            queued_here,
                        )
                    else:
                        logger.info(
                            "Skipping demand action for worker=%s model=%s: best-first" " ranker picked worker=%s",
                            self._facade.get_provider_name(provider_id) or provider_id,
                            model_name,
                            self._facade.get_provider_name(winner_pid) or winner_pid,
                        )
                        continue
            model_lanes = lanes_by_model.get(model_name, [])
            # Phase 3.4: per-lane VRAM ledger gate — under v2, only skip this
            # model when an in-flight reservation overlaps the GPUs its target
            # lane(s) would use. Models targeting disjoint GPUs proceed.
            #
            # For COLD models with no existing lane the GPU set is unknown
            # here (model_lanes is empty), and the empty frozenset would be
            # treated by has_overlapping_reservation as "match anything" —
            # which would incorrectly block every cold seed/load whenever
            # any unrelated reservation is in flight. Defer that check to
            # the cold-load branch below where we have a concrete placement
            # GPU set from _pick_cold_load_placement.
            if self._eviction_gate_v2 and committed > 0 and model_lanes:
                target_gpus: frozenset[int] = frozenset()
                for lane in model_lanes:
                    target_gpus = target_gpus | frozenset(self._parse_gpu_device_ids(lane.gpu_devices))
                if target_gpus and self._vram_ledger.has_overlapping_reservation(
                    provider_id,
                    target_gpus,
                ):
                    logger.info(
                        "Skipping demand action for worker=%s model=%s: in-flight"
                        " VRAM reservation overlaps target GPUs %s",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        model_name,
                        sorted(target_gpus),
                    )
                    continue
            eff = self._effective_demand(model_name, provider_id, lanes)
            here_queue = self._get_queue_depth_for_model(provider_id, model_name, lanes)
            cross_queue = self._get_queue_depth_across_deployments(model_name)
            logger.info(
                "Demand eval worker=%s model=%s score=%.2f eff=%.2f caps=%s lanes=%d "
                "queue_here=%d queue_cross_deployment=%d",
                self._facade.get_provider_name(provider_id) or provider_id,
                model_name,
                score,
                eff,
                "yes" if (not capabilities or model_name in capabilities) else "NO-cap",
                len(model_lanes),
                here_queue,
                cross_queue,
            )

            # Awake, live lanes — the model's currently active set on this
            # worker. The cold-load path reads it to tell a first lane (full
            # load semantics) apart from an additional one (replication
            # semantics: sustained demand, no eviction, replication flag).
            # A lane whose load failed is not "active" even while it sits in
            # ``starting``: it does not serve, and counting it would let the
            # model look already-covered after the cooldown expires.
            failed = self._load_failed_ids()
            active_lanes = [
                lane
                for lane in model_lanes
                if lane.runtime_state not in {"stopped", "error"}
                and lane.sleep_state != "sleeping"  # sleeping handled in the wake branch
                and (provider_id, lane.lane_id) not in failed
            ]

            # ── WAKE: sleeping lane exists ────────────────────────────────────
            sleeping_lanes = [
                lane
                for lane in model_lanes
                if lane.sleep_state == "sleeping"
                and not self._lane_is_in_wake_failure_cooldown(provider_id, lane.lane_id)
            ]
            if sleeping_lanes:
                target = (
                    best_lane(sleeping_lanes)
                    if self._uses_demand_ordering()
                    else min(sleeping_lanes, key=lambda lane: lane.lane_id)
                )
                profile = profiles.get(model_name)

                # Per-GPU deficit on the GPUs the sleeping lane occupies.
                # When gpu_devices is "all" or unparseable, _parse_gpu_device_ids
                # returns () — fall back to all known per_gpu_free keys so
                # the deficit is keyed by real GPU ids and _find_eviction_set
                # can match candidates' freed_per_gpu (which is also keyed
                # by real ids). Without this fallback the deficit landed on
                # sentinel -1 and no candidate ever satisfied "useful" check.
                target_gpus = frozenset(self._parse_gpu_device_ids(target.gpu_devices))
                tp = max(len(target_gpus), 1)
                loaded_mb = self._estimate_model_loaded_vram(profile) if profile else 4096.0
                residual_mb = float(profile.sleeping_residual_mb or 0.0) if profile else 0.0
                wake_cost_per_gpu = max(loaded_mb - residual_mb, 0.0) / tp

                per_gpu_free = self._get_per_gpu_free(provider_id)
                # If the target's gpu_devices was "all" / empty, fan the
                # deficit out across every device the worker reports.
                effective_target_gpus = target_gpus
                if not effective_target_gpus and per_gpu_free:
                    effective_target_gpus = frozenset(per_gpu_free.keys())
                    tp = max(len(effective_target_gpus), 1)
                    wake_cost_per_gpu = max(loaded_mb - residual_mb, 0.0) / tp

                per_gpu_deficit: dict[int, float] = {}
                if effective_target_gpus and per_gpu_free:
                    for g in effective_target_gpus:
                        free = per_gpu_free.get(g, 0.0)
                        # Add fixed cold-start headroom (CUDA context, NCCL,
                        # allocator pools) per GPU so the wake check matches
                        # _passes_minimum_load_feasibility / _check_per_gpu_feasibility.
                        # Without this, an awake-on-GPU0 sibling can leave just
                        # enough raw free for the model footprint but not the
                        # ~500 MB runtime overhead → OOM at wake time.
                        per_gpu_needed = wake_cost_per_gpu + self.PER_GPU_COLD_START_MB
                        deficit = max(0.0, per_gpu_needed - free)
                        if deficit > 0:
                            per_gpu_deficit[g] = deficit
                else:
                    # No per-GPU info at all: fall back to aggregate sentinel.
                    # Same +cold-start headroom applied per GPU we'd touch (tp).
                    avail = float(capacity.available_vram_mb) if capacity else 0.0
                    needed = (loaded_mb - residual_mb) + tp * self.PER_GPU_COLD_START_MB
                    deficit = max(0.0, needed - avail)
                    if deficit > 0:
                        per_gpu_deficit[-1] = deficit  # sentinel for aggregate
                target_gpus = effective_target_gpus

                logger.info(
                    "Wake candidate model=%s lane=%s gpus=%s loaded_mb=%.0f residual_mb=%.0f "
                    "wake_cost_per_gpu=%.0f deficit=%s eviction_needed=%s",
                    model_name,
                    target.lane_id,
                    target.gpu_devices,
                    loaded_mb,
                    residual_mb,
                    wake_cost_per_gpu,
                    ({g: f"{d:.0f}MB" for g, d in per_gpu_deficit.items()} if per_gpu_deficit else "none"),
                    "yes" if per_gpu_deficit else "no",
                )

                # Remove already-claimed victims from eviction candidates
                available_lanes = [lane for lane in lanes if lane.lane_id not in claimed_victims]
                # Pass 1: try evicting replicas only — preserves the last
                # loaded copy of every other model. If that can't cover the
                # per-GPU deficit, Pass 2 falls back to the global pool.
                eviction_set = None
                if self._replica_first_eviction and cluster_lanes_by_model is not None:
                    eviction_set = self._find_eviction_set(
                        provider_id,
                        target_gpus,
                        per_gpu_deficit,
                        available_lanes,
                        profiles,
                        target_model_name=model_name,
                        target_lane_id=target.lane_id,
                        replicas_only=True,
                        cluster_lanes_by_model=cluster_lanes_by_model,
                    )
                if eviction_set is None:
                    eviction_set = self._find_eviction_set(
                        provider_id,
                        target_gpus,
                        per_gpu_deficit,
                        available_lanes,
                        profiles,
                        target_model_name=model_name,
                        target_lane_id=target.lane_id,
                    )

                if balance_wake_reason is not None:
                    # Balance wakes only spend free VRAM: the action spreads
                    # load for the saturated winner, but no request is waiting
                    # on this lane — evicting another model's lane for it
                    # would be speculative preemption. Infeasible or
                    # eviction-needing wakes are simply retried next cycle.
                    # Helping a saturated winner is real for *this* model, but
                    # still yields to a different model's queued GPU needs.
                    if eviction_set is None:
                        logger.info(
                            "Skipping balance-wake of %s on worker=%s: " "needed VRAM not available",
                            model_name,
                            self._facade.get_provider_name(provider_id) or provider_id,
                        )
                    elif eviction_set:
                        logger.info(
                            "Skipping balance-wake of %s on worker=%s: "
                            "would evict other models' lanes "
                            "(balance-wake is eviction-free)",
                            model_name,
                            self._facade.get_provider_name(provider_id) or provider_id,
                        )
                    elif self._speculative_conflicts_queued_capacity(
                        provider_id,
                        lanes,
                        candidates,
                        profiles,
                        exclude=model_name,
                        candidate_gpus=frozenset(target_gpus),
                        cycle_claimed_gpus=cycle_claimed_gpus,
                    ):
                        logger.info(
                            "Skipping balance-wake of %s on worker=%s: "
                            "GPUs %s still needed by another queued waiter",
                            model_name,
                            self._facade.get_provider_name(provider_id) or provider_id,
                            sorted(target_gpus) if target_gpus else "unknown",
                        )
                    else:
                        actions.append(
                            CapacityPlanAction(
                                action="wake",
                                provider_id=provider_id,
                                lane_id=target.lane_id,
                                model_name=model_name,
                                reason=balance_wake_reason,
                            )
                        )
                        planned_models.add(model_name)
                        if cycle_balance_wake_models is not None:
                            cycle_balance_wake_models.add(model_name)
                    continue

                if eviction_set is None:
                    logger.info(
                        "Skipping wake of %s on worker=%s: cannot free enough GPU memory",
                        model_name,
                        self._facade.get_provider_name(provider_id) or provider_id,
                    )
                elif not eviction_set:
                    # Plenty of VRAM — act on floor score.
                    # Bypass floor when there are actual requests in scheduler queue.
                    has_queued = self._get_queue_depth_for_model(provider_id, model_name, lanes) > 0
                    if self._speculative_residency_needs_gpu_guard(
                        has_queued=has_queued, first_lane=first_lane_here
                    ) and self._speculative_conflicts_queued_capacity(
                        provider_id,
                        lanes,
                        candidates,
                        profiles,
                        exclude=model_name,
                        candidate_gpus=frozenset(target_gpus),
                        cycle_claimed_gpus=cycle_claimed_gpus,
                    ):
                        logger.info(
                            "Skipping speculative free-VRAM wake of %s on worker=%s: "
                            "GPUs %s still needed by queued waiter (eff=%.2f)",
                            model_name,
                            self._facade.get_provider_name(provider_id) or provider_id,
                            sorted(target_gpus) if target_gpus else "unknown",
                            eff,
                        )
                        continue
                    if eff >= self.DEMAND_WAKE_FLOOR or has_queued:
                        actions.append(
                            CapacityPlanAction(
                                action="wake",
                                provider_id=provider_id,
                                lane_id=target.lane_id,
                                model_name=model_name,
                                reason=f"Demand score={score:.2f}, eff={eff:.2f} ≥ floor={self.DEMAND_WAKE_FLOOR}; VRAM free",  # noqa: E501
                            )
                        )
                        planned_models.add(model_name)
                        if has_queued and target_gpus:
                            cycle_claimed_gpus.update(target_gpus)
                else:
                    # Contention. Two regimes:
                    # (a) Target has real queued requests waiting on it
                    #     → bypass the ratio. _find_eviction_set already
                    #     restricts victims to currently-idle lanes (no
                    #     active_requests, no queue, no scheduler-side
                    #     pending), so reclaiming them can't preempt any
                    #     real work. The ratio was preventing legitimate
                    #     rotation under pressure (a 32 GB GPU + 3 models
                    #     CAN'T coexist; one must yield to a queued model).
                    # (b) Target has only speculative score, no queue
                    #     → keep the ratio gate so a model that *might*
                    #     be popular doesn't preempt a recently-warm one
                    #     on speculation alone.
                    #
                    # has_queued alone is the real-demand signal in branch (a) —
                    # do NOT stack an eff >= FLOOR requirement on top of it.
                    # A single queued request contributes QUEUE_WEIGHT to eff
                    # and its base score decays (DECAY_FACTOR per cycle) within
                    # a couple of cycles, so a lone waiting request can never
                    # clear the floor and the bypass deadlocked the sequential
                    # switchover: model A's benchmark ends, model B is requested
                    # one at a time, B's request waits until it times out, and
                    # A's lane sticks. Victims are idle by construction,
                    # so reclaiming them preempts no real work.
                    #
                    # Phase 3.2: under v2, branch (a) only fires when the
                    # victim is genuinely idle (eff < floor). Otherwise
                    # both target and victim have queue and we must use
                    # the ratio comparison — which, after base demand
                    # decays, reduces to fair queue-size ranking.
                    # Phase 3.3: self-eviction (target_model == victim_model)
                    # is degenerate — sleeping a loaded copy of the model
                    # to wake another lane for the same model is always
                    # safe; bypass the ratio in that case.
                    has_queued = self._get_queue_depth_for_model(provider_id, model_name, lanes) > 0
                    non_self_victims = [s for vlane, _, s in eviction_set if vlane.model_name != model_name]
                    self_only = not non_self_victims
                    # Idle classification still uses the max victim score;
                    # the competitive gate compares against the SUM.
                    max_victim_for_idle = max(non_self_victims) if non_self_victims else 0.0
                    sum_victim_demand = sum(non_self_victims)
                    if self._speculative_residency_needs_gpu_guard(
                        has_queued=has_queued, first_lane=first_lane_here
                    ) and self._speculative_conflicts_queued_capacity(
                        provider_id,
                        lanes,
                        candidates,
                        profiles,
                        exclude=model_name,
                        candidate_gpus=frozenset(target_gpus),
                        cycle_claimed_gpus=cycle_claimed_gpus,
                    ):
                        logger.info(
                            "Skipping speculative wake of %s on worker=%s: "
                            "GPUs %s still needed by queued waiter "
                            "(eff=%.2f, victim_sum=%.2f)",
                            model_name,
                            self._facade.get_provider_name(provider_id) or provider_id,
                            sorted(target_gpus) if target_gpus else "unknown",
                            eff,
                            sum_victim_demand,
                        )
                        continue
                    if self._eviction_gate_v2:
                        victim_below_floor = max_victim_for_idle < self.DEMAND_WAKE_FLOOR
                        proceed = (
                            self_only
                            or (has_queued and victim_below_floor)
                            or eff > sum_victim_demand * self.WAKE_COMPETITIVE_RATIO
                        )
                        if self_only:
                            gate_reason = "self-eviction (same model as target)"
                        elif has_queued and victim_below_floor:
                            gate_reason = (
                                f"queued_demand & victims_idle → bypass ratio "
                                f"(eff={eff:.2f}, victim_max_idle={max_victim_for_idle:.2f})"
                            )
                        else:
                            gate_reason = (
                                f"target_eff={eff:.2f} > victim_sum={sum_victim_demand:.2f}"
                                f"×{self.WAKE_COMPETITIVE_RATIO}"
                            )
                    else:
                        proceed = has_queued or eff > sum_victim_demand * self.WAKE_COMPETITIVE_RATIO
                        gate_reason = (
                            f"queued_demand → bypass ratio (eff={eff:.2f}, victim_sum={sum_victim_demand:.2f})"
                            if has_queued and eff <= sum_victim_demand * self.WAKE_COMPETITIVE_RATIO
                            else (
                                f"target_eff={eff:.2f} > victim_sum={sum_victim_demand:.2f}"
                                f"×{self.WAKE_COMPETITIVE_RATIO}"
                            )
                        )
                    if self._lru_policy_active() and not proceed:
                        proceed = True
                        gate_reason = f"{self.residency_policy} policy: demand-ratio gate disabled (eff={eff:.2f})"
                    if proceed:
                        target_lane_destroyed = False
                        for vlane, vaction, _ in eviction_set:
                            if vlane.lane_id in claimed_victims:
                                continue
                            claimed_victims.add(vlane.lane_id)
                            if vaction == "stop" and vlane.lane_id == target.lane_id:
                                target_lane_destroyed = True
                            actions.append(
                                CapacityPlanAction(
                                    action=vaction,
                                    provider_id=provider_id,
                                    lane_id=vlane.lane_id,
                                    model_name=vlane.model_name,
                                    reason=f"Evicted for {model_name} wake ({gate_reason})",
                                )
                            )
                        # The is-wake-target pre-filter in _find_eviction_set
                        # makes this impossible on the wake path, but if any
                        # other code path ever lets a `stop` of the wakee
                        # itself slip through, a `wake` would fail with
                        # "Lane '<id>' not found" — the destroyed lane needs a
                        # fresh `load`, not a `wake`.
                        if target_lane_destroyed:
                            actions.append(
                                CapacityPlanAction(
                                    action="load",
                                    provider_id=provider_id,
                                    lane_id=target.lane_id,
                                    model_name=model_name,
                                    params=self._build_load_params(
                                        model_name,
                                        target.lane_id,
                                        profile,
                                        capacity,
                                        provider_id,
                                    ),
                                    reason=f"Load {model_name} (wakee stopped): {gate_reason}",
                                )
                            )
                        else:
                            actions.append(
                                CapacityPlanAction(
                                    action="wake",
                                    provider_id=provider_id,
                                    lane_id=target.lane_id,
                                    model_name=model_name,
                                    reason=f"Wake {model_name}: {gate_reason}",
                                )
                            )
                        planned_models.add(model_name)
                        if has_queued and target_gpus:
                            cycle_claimed_gpus.update(target_gpus)
                    else:
                        logger.info(
                            "Skipping wake of %s on worker=%s: eff=%.2f not competitive vs victim_sum=%.2f×%.1f, no queued demand",  # noqa: E501
                            model_name,
                            self._facade.get_provider_name(provider_id) or provider_id,
                            eff,
                            sum_victim_demand,
                            self.WAKE_COMPETITIVE_RATIO,
                        )
                continue  # sleeping lane found; don't also try cold load

            # ── COLD LOAD ────────────────────────────────────────────────────
            # An additional lane — the model already runs awake on this
            # worker — is speculative scale-out and gets the same deal as the
            # cross-provider replication pass: sustained demand and the
            # replication flag. The no-eviction rule is enforced once the
            # placement is known (an extra copy must never push out another
            # model's lane). A first lane keeps the full load semantics below.
            # A copy of this model on this worker that errored — or just
            # failed to confirm — still holds its lane id, and the allocator
            # would answer with the next free suffix: under sustained demand
            # that leaves a fresh errored lane behind every cycle. Back off
            # instead, until the broken lane goes away or the cooldown runs
            # out.
            blocked_reason = self._model_cold_load_blocked_reason(provider_id, model_name, model_lanes)
            if blocked_reason is not None:
                logger.info(
                    "Skipping cold load of %s on worker=%s: %s",
                    model_name,
                    self._facade.get_provider_name(provider_id) or provider_id,
                    blocked_reason,
                )
                continue
            is_additional_lane = bool(active_lanes)
            if is_additional_lane and (not self._replicate_on_free_vram or eff < self.DEMAND_REPLICATION_FLOOR):
                logger.info(
                    "Skipping additional lane of %s on worker=%s: extra copies need "
                    "LOGOS_REPLICATE_ON_FREE_VRAM and eff=%.2f ≥ replication floor=%.1f",
                    model_name,
                    self._facade.get_provider_name(provider_id) or provider_id,
                    eff,
                    self.DEMAND_REPLICATION_FLOOR,
                )
                continue

            profile = profiles.get(model_name)
            tp = 1
            if profile and profile.tensor_parallel_size and int(profile.tensor_parallel_size) > 1:
                tp = int(profile.tensor_parallel_size)
            load_cost = self._estimate_model_loaded_vram(profile) if profile else 4096.0
            is_calibrated = profile is not None and profile.residency_source == "calibrated"
            if tp > 1 and not is_calibrated:
                # Calibrated base_residency already includes TP overhead from
                # the actual measured run.  Only add the estimate for unknown models.
                load_cost *= 1.0 + self.TP_OVERHEAD_RATIO

            available_lanes = [lane for lane in lanes if lane.lane_id not in claimed_victims]
            placement = self._pick_cold_load_placement(
                provider_id,
                load_cost,
                tp,
                available_lanes,
                profiles,
                target_model_name=model_name,
                cluster_lanes_by_model=cluster_lanes_by_model,
            )

            if placement is None:
                logger.info(
                    "Skipping load of %s on worker=%s: cannot find feasible GPU placement",
                    model_name,
                    self._facade.get_provider_name(provider_id) or provider_id,
                )
                continue

            placement_gpus, eviction_set = placement
            # Phase 3.4 (post-placement): now that we have a concrete GPU set
            # for this cold model, enforce the per-lane VRAM-ledger gate that
            # was deferred above (model_lanes was empty for cold candidates).
            # An in-flight reservation overlapping these specific GPUs would
            # collide with this load.
            if (
                self._eviction_gate_v2
                and committed > 0
                and placement_gpus
                and self._vram_ledger.has_overlapping_reservation(
                    provider_id,
                    placement_gpus,
                )
            ):
                logger.info(
                    "Skipping load of %s on worker=%s: in-flight VRAM " "reservation overlaps planned GPUs %s",
                    model_name,
                    self._facade.get_provider_name(provider_id) or provider_id,
                    sorted(placement_gpus),
                )
                continue
            if is_additional_lane and eviction_set:
                logger.info(
                    "Skipping additional lane of %s on worker=%s: no free VRAM without "
                    "eviction — extra copies never evict",
                    model_name,
                    self._facade.get_provider_name(provider_id) or provider_id,
                )
                continue
            logger.info(
                "Load candidate model=%s tp=%d load_cost=%.0fMB placement=%s eviction_needed=%s",
                model_name,
                tp,
                load_cost,
                "feasible" if placement is not None else "INFEASIBLE",
                (("yes: " + ", ".join(f"{v.lane_id}({a})" for v, a, _ in eviction_set)) if eviction_set else "no"),
            )

            # Bypass floor / competitive ratio when there are actual requests
            # waiting in the scheduler queue: a queued request IS real demand
            # even if the DemandTracker score has decayed. Computed before the
            # if/else split because BOTH branches reference it (the contention
            # branch would otherwise hit UnboundLocalError on the first cold
            # load that needs eviction, deadlocking the planner cycle).
            has_queued = self._get_queue_depth_for_model(provider_id, model_name, lanes) > 0

            # The contention branch below skips _passes_minimum_load_
            # feasibility entirely (see its own comment), so gate
            # calibration here instead, before the if/else split.
            if self._load_requires_calibration(profile):
                logger.info(
                    "Skipping load of %s on worker=%s: never calibrated here",
                    model_name,
                    self._facade.get_provider_name(provider_id) or provider_id,
                )
                continue

            # A contention load bypasses the free-VRAM feasibility check.
            # Avoid evicting its victims if the new lane cannot fit in host RAM.
            if eviction_set and not self._fits_host_ram(provider_id, model_name, profile):
                continue
            if not eviction_set:
                # Resources freely available — act on floor score. An announced
                # upcoming use counts alongside a queued request: nothing has to
                # be given up for this load, and the caller has said the traffic
                # is coming. Restricted to this branch on purpose — see
                # announce_upcoming_use.
                announced = self._has_announced_use(model_name)
                if eff < self.DEMAND_LOAD_FLOOR and not has_queued and not announced:
                    continue
                if self._speculative_residency_needs_gpu_guard(
                    has_queued=has_queued,
                    first_lane=not is_additional_lane,
                    is_additional_lane=is_additional_lane,
                ) and self._speculative_conflicts_queued_capacity(
                    provider_id,
                    lanes,
                    candidates,
                    profiles,
                    exclude=model_name,
                    candidate_gpus=frozenset(placement_gpus),
                    cycle_claimed_gpus=cycle_claimed_gpus,
                ):
                    logger.info(
                        "Skipping speculative free-VRAM load of %s on worker=%s: "
                        "GPUs %s still needed by queued waiter (eff=%.2f)",
                        model_name,
                        self._facade.get_provider_name(provider_id) or provider_id,
                        sorted(placement_gpus) if placement_gpus else "unknown",
                        eff,
                    )
                    continue
                if not self._passes_minimum_load_feasibility(model_name, profile, capacity, provider_id=provider_id):
                    continue
                # Replica 1's id when still free, else the next free index —
                # an extra copy of an already-loaded model needs its own lane id.
                # Reserved against every lane on the worker, not just this
                # model's: the suffix scheme is not unique across models
                # (planner-foo-2 is foo's replica 2 and foo-2's replica 1).
                lane_id = self._next_lane_id_for_model(provider_id, model_name, lanes, reserved_ids=reserved_lane_ids)
                # Claim the id for the rest of the cycle: the reported snapshot
                # the other models' allocations read from cannot show it yet.
                reserved_lane_ids.add(lane_id)
                if is_additional_lane:
                    reason = (
                        f"Additional lane: sustained demand eff={eff:.2f} ≥ "
                        f"replication floor={self.DEMAND_REPLICATION_FLOOR}; VRAM free, no eviction"
                    )
                elif eff >= self.DEMAND_LOAD_FLOOR or has_queued:
                    reason = f"Demand eff={eff:.2f} ≥ floor={self.DEMAND_LOAD_FLOOR}; VRAM free"
                else:
                    reason = f"Announced upcoming use (eff={eff:.2f} below floor); VRAM free"
                    logger.info(
                        "Cold-loading %s on worker=%s for an announced upcoming use "
                        "(eff=%.2f below floor=%.2f, no eviction needed)",
                        model_name,
                        self._facade.get_provider_name(provider_id) or provider_id,
                        eff,
                        self.DEMAND_LOAD_FLOOR,
                    )
                self._consume_announced_use(model_name)
                actions.append(
                    CapacityPlanAction(
                        action="load",
                        provider_id=provider_id,
                        lane_id=lane_id,
                        model_name=model_name,
                        params=self._build_load_params(model_name, lane_id, profile, capacity, provider_id),
                        reason=reason,
                    )
                )
                planned_models.add(model_name)
                if is_additional_lane:
                    planned_additional_models.add(model_name)
                if has_queued and placement_gpus:
                    cycle_claimed_gpus.update(placement_gpus)
            else:
                # Contention. Same two-regime logic as the wake path (see the
                # regime comment there, including why has_queued alone is the
                # real-demand signal — ): real queued requests bypass the
                # ratio (victims are already idle by construction); speculative
                # score is gated by LOAD_COMPETITIVE_RATIO to avoid thrashing
                # on a model that *might* become popular.
                # Phase 3.2/3.3: under v2, branch (a) requires victim_below_floor
                # and self-eviction is degenerate.
                non_self_victims = [s for vlane, _, s in eviction_set if vlane.model_name != model_name]
                self_only = not non_self_victims
                max_victim_for_idle = max(non_self_victims) if non_self_victims else 0.0
                sum_victim_demand = sum(non_self_victims)
                if self._speculative_residency_needs_gpu_guard(
                    has_queued=has_queued,
                    first_lane=not is_additional_lane,
                    is_additional_lane=is_additional_lane,
                ) and self._speculative_conflicts_queued_capacity(
                    provider_id,
                    lanes,
                    candidates,
                    profiles,
                    exclude=model_name,
                    candidate_gpus=frozenset(placement_gpus),
                    cycle_claimed_gpus=cycle_claimed_gpus,
                ):
                    logger.info(
                        "Skipping speculative load of %s on worker=%s: "
                        "GPUs %s still needed by queued waiter "
                        "(eff=%.2f, victim_sum=%.2f)",
                        model_name,
                        self._facade.get_provider_name(provider_id) or provider_id,
                        sorted(placement_gpus) if placement_gpus else "unknown",
                        eff,
                        sum_victim_demand,
                    )
                    continue
                if self._eviction_gate_v2:
                    victim_below_floor = max_victim_for_idle < self.DEMAND_LOAD_FLOOR
                    proceed = (
                        self_only
                        or (has_queued and victim_below_floor)
                        or eff > sum_victim_demand * self.LOAD_COMPETITIVE_RATIO
                    )
                    if self_only:
                        gate_reason = "self-eviction (same model as target)"
                    elif has_queued and victim_below_floor:
                        gate_reason = (
                            f"queued_demand & victims_idle → bypass ratio "
                            f"(eff={eff:.2f}, victim_max_idle={max_victim_for_idle:.2f})"
                        )
                    else:
                        gate_reason = (
                            f"target_eff={eff:.2f} > victim_sum={sum_victim_demand:.2f}"
                            f"×{self.LOAD_COMPETITIVE_RATIO}"
                        )
                else:
                    proceed = has_queued or eff > sum_victim_demand * self.LOAD_COMPETITIVE_RATIO
                    gate_reason = (
                        f"queued_demand → bypass ratio (eff={eff:.2f}, victim_sum={sum_victim_demand:.2f})"
                        if has_queued and eff <= sum_victim_demand * self.LOAD_COMPETITIVE_RATIO
                        else (
                            f"target_eff={eff:.2f} > victim_sum={sum_victim_demand:.2f}"
                            f"×{self.LOAD_COMPETITIVE_RATIO}"
                        )
                    )
                if self._lru_policy_active() and not proceed:
                    proceed = True
                    gate_reason = f"{self.residency_policy} policy: demand-ratio gate disabled (eff={eff:.2f})"
                if proceed:
                    # _pick_cold_load_placement already verified eviction-aware
                    # feasibility (total VRAM + per-GPU, with the eviction set's
                    # freed VRAM added back). _passes_minimum_load_feasibility is
                    # NOT eviction-aware (reads capacity.available_vram_mb at
                    # `now`, ignores the sleep/stop actions we're about to emit),
                    # so calling it here orphans evictions: the victim sleeps,
                    # the load gets rejected for "insufficient VRAM" that the
                    # planner itself is about to free in the same cycle. Trust
                    # the placement decision.
                    lane_id = self._next_lane_id_for_model(
                        provider_id, model_name, lanes, reserved_ids=reserved_lane_ids
                    )
                    # Claim the id for the rest of the cycle: the reported snapshot
                    # the other models' allocations read from cannot show it yet.
                    reserved_lane_ids.add(lane_id)
                    for vlane, vaction, _ in eviction_set:
                        if vlane.lane_id in claimed_victims:
                            continue
                        claimed_victims.add(vlane.lane_id)
                        actions.append(
                            CapacityPlanAction(
                                action=vaction,
                                provider_id=provider_id,
                                lane_id=vlane.lane_id,
                                model_name=vlane.model_name,
                                reclaim_for_lane=lane_id,
                                reason=f"Evicted for {model_name} load ({gate_reason})",
                            )
                        )
                    actions.append(
                        CapacityPlanAction(
                            action="load",
                            provider_id=provider_id,
                            lane_id=lane_id,
                            model_name=model_name,
                            params=self._build_load_params(model_name, lane_id, profile, capacity, provider_id),
                            reason=f"Load {model_name}: {gate_reason}",
                        )
                    )
                    planned_models.add(model_name)
                    if is_additional_lane:
                        planned_additional_models.add(model_name)
                    if has_queued and placement_gpus:
                        cycle_claimed_gpus.update(placement_gpus)
                else:
                    logger.info(
                        "Skipping load of %s on worker=%s: eff=%.2f not competitive vs victim_sum=%.2f×%.1f, no queued demand",  # noqa: E501
                        model_name,
                        self._facade.get_provider_name(provider_id) or provider_id,
                        eff,
                        sum_victim_demand,
                        self.LOAD_COMPETITIVE_RATIO,
                    )

        # ── CAPABILITY SEEDING: empty worker ─────────────────────────────────
        # Cold worker with zero lanes but declared capabilities: load any in-demand
        # model immediately (eviction_set will always be empty → floor check only).
        if not lanes and self._uses_demand_ordering():
            for model_name in capabilities:
                if model_name in planned_models:
                    continue
                # Same cycle-wide dedup as the main loop: an empty worker's
                # seed is a first lane, so only a first lane planned elsewhere
                # suppresses it (a speculative additional lane does not).
                if (
                    self._cross_provider_dedup
                    and cycle_planned_models is not None
                    and model_name in cycle_planned_models
                    and not (
                        cycle_planned_additional_models is not None and model_name in cycle_planned_additional_models
                    )
                ):
                    continue
                blocked_reason = self._model_cold_load_blocked_reason(provider_id, model_name, lanes)
                if blocked_reason is not None:
                    logger.info(
                        "Skipping capability seed of %s on worker=%s: %s",
                        model_name,
                        self._facade.get_provider_name(provider_id) or provider_id,
                        blocked_reason,
                    )
                    continue
                eff = self._effective_demand(model_name, provider_id, lanes)
                seed_queued = self._get_queue_depth_for_model(provider_id, model_name, lanes) > 0
                if eff < self.DEMAND_LOAD_FLOOR and not seed_queued:
                    continue
                profile = profiles.get(model_name)
                per_gpu_free = self._get_per_gpu_free(provider_id)
                worker_gpus = frozenset(per_gpu_free.keys()) if per_gpu_free else frozenset()
                seed_gpus = self._estimate_queued_waiter_needed_gpus(
                    provider_id, model_name, lanes, profiles, worker_gpus
                )
                # Historical-only seed is speculative; a queued first lane on an
                # empty worker is real demand and must not be skipped for GPU
                # conflict with itself (exclude=model_name).
                if self._speculative_residency_needs_gpu_guard(
                    has_queued=seed_queued, first_lane=True
                ) and self._speculative_conflicts_queued_capacity(
                    provider_id,
                    lanes,
                    candidates,
                    profiles,
                    exclude=model_name,
                    candidate_gpus=frozenset(seed_gpus),
                    cycle_claimed_gpus=cycle_claimed_gpus,
                ):
                    logger.info(
                        "Skipping speculative capability seed of %s on worker=%s: "
                        "GPUs still needed by another queued waiter",
                        model_name,
                        self._facade.get_provider_name(provider_id) or provider_id,
                    )
                    continue
                if not self._passes_minimum_load_feasibility(model_name, profile, capacity, provider_id=provider_id):
                    continue
                lane_id = self._next_lane_id_for_model(provider_id, model_name, lanes, reserved_ids=reserved_lane_ids)
                reserved_lane_ids.add(lane_id)
                actions.append(
                    CapacityPlanAction(
                        action="load",
                        provider_id=provider_id,
                        lane_id=lane_id,
                        model_name=model_name,
                        params=self._build_load_params(model_name, lane_id, profile, capacity, provider_id),
                        reason=f"Capability seeding: worker declares {model_name}, eff={eff:.2f}",
                    )
                )
                # Phase 1.3: capability-seed must also feed cycle dedup so a
                # second provider doesn't seed the same model in the same cycle.
                planned_models.add(model_name)
                if seed_queued and seed_gpus:
                    cycle_claimed_gpus.update(seed_gpus)

        # Phase 1.3: lift this provider's planned models into the cycle-wide
        # set so subsequent providers in the iteration order skip them.
        if cycle_planned_models is not None:
            cycle_planned_models |= planned_models
        if cycle_planned_additional_models is not None:
            cycle_planned_additional_models |= planned_additional_models
            # A first lane planned this pass ends the model's "additional
            # only" status: a further first lane must dedupe against it
            # again, so a cycle gets one demand-driven first lane per model
            # — not one per worker without the model.
            cycle_planned_additional_models -= planned_models - planned_additional_models

        return actions

    # ------------------------------------------------------------------
    # Speculative replication (Part A)
    # ------------------------------------------------------------------

    def _compute_replication_actions(
        self,
        provider_ids: list[int],
        ranked_models: list[tuple[str, float]],
        cluster_lanes_by_model: dict[str, int],
        cycle_planned_models: set[str],
        cycle_planned_additional_models: Optional[set[str]] = None,
        cycle_reserved_lane_ids: Optional[dict[int, set[str]]] = None,
        cycle_claimed_gpus_by_provider: Optional[dict[int, set[int]]] = None,
    ) -> list[CapacityPlanAction]:
        """Cross-provider replication pass — runs once per cycle.

        For each demanded model that is *already* loaded on at least one
        worker and whose demand score meets ``DEMAND_REPLICATION_FLOOR``,
        find one additional worker that:
          - declares capability for the model,
          - does not already host it,
          - has enough free VRAM to load it *without* eviction
            (``loaded_vram_mb + tp × PER_GPU_COLD_START_MB``), and
          - passes the per-GPU feasibility gate,
          - does not consume GPUs still needed by a queued first-lane waiter
            on that worker (shared speculative GPU guard).
        Emit a single ``load`` action onto that worker — at most one new
        replica per model per cycle, onto a worker that does not already
        host it (the cross-worker distribution; the demand pass owns
        intra-node additional lanes).

        Skipped when ``LOGOS_REPLICATE_ON_FREE_VRAM`` is set to false.

        Candidate workers pass through ``_is_plannable`` for the same
        reasons the main demand pass does — a replica is a plain ``load``,
        so it would take the VRAM a calibration session reserved for its
        probes just as readily.

        Models for which the main demand pass already emitted a *first*
        lane this cycle are skipped. A speculative *additional* lane
        (tracked in ``cycle_planned_additional_models``) does not
        suppress this pass — a first lane on a worker without the model
        is the cross-worker distribution this pass exists to provide.
        """
        if not self._replicate_on_free_vram:
            return []

        if cycle_claimed_gpus_by_provider is None:
            cycle_claimed_gpus_by_provider = {}
        actions: list[CapacityPlanAction] = []

        for model_name, score in ranked_models:
            if score < self.DEMAND_REPLICATION_FLOOR:
                continue
            # A demand-driven first lane planned this cycle means the model is
            # being served; skip. But a *speculative additional* lane planned
            # on a worker that already hosts the model must NOT suppress a
            # first lane on a worker without it — that is exactly the
            # cross-worker distribution this pass exists to provide.
            if model_name in cycle_planned_models and model_name not in (cycle_planned_additional_models or set()):
                continue  # main demand pass already planned a first lane for it
            current_replicas = cluster_lanes_by_model.get(model_name, 0)
            if current_replicas == 0:
                continue  # not loaded anywhere yet → main demand pass owns first load

            for pid in provider_ids:
                if not self._is_plannable(pid):
                    continue
                try:
                    lanes = self._facade.get_all_provider_lane_signals(pid)
                except Exception:
                    continue
                # The cycle seeds this set with the reported ids; the replica
                # load about to be claimed must be visible to any further
                # allocation on this worker in the same cycle. (None, not
                # falsy: a caller's empty dict must keep receiving the claims.)
                if cycle_reserved_lane_ids is None:
                    cycle_reserved_lane_ids = {}
                reserved_lane_ids = cycle_reserved_lane_ids.setdefault(pid, set())
                # Skip workers that already host the model in any non-terminal
                # state — including sleeping (would wake instead of replicate),
                # starting (an in-flight load is in progress), and error (the
                # broken lane still holds replica 1's id, and a worker whose
                # copy failed is not a target for a fresh replica).
                if any(
                    lane.model_name == model_name
                    and lane.runtime_state in ("loaded", "running", "sleeping", "starting", "error")
                    for lane in lanes
                ):
                    continue
                try:
                    capabilities = set(self._facade.get_worker_capabilities(pid))
                except Exception:
                    capabilities = set()
                if model_name not in capabilities:
                    continue
                try:
                    capacity = self._facade.get_capacity_info(pid)
                except Exception:
                    continue
                try:
                    profiles = self._facade.get_model_profiles(pid)
                except Exception:
                    profiles = {}
                profile = profiles.get(model_name)
                if profile is None:
                    continue
                # Replication NEVER evicts — only proceed if free VRAM
                # covers the loaded footprint plus per-GPU cold-start
                # headroom (mirrors the no-eviction branch of the placement
                # picker).
                needed_mb = self._estimate_model_loaded_vram(profile)
                tp = 1
                if profile.tensor_parallel_size and int(profile.tensor_parallel_size) > 1:
                    tp = int(profile.tensor_parallel_size)
                free_mb = float(getattr(capacity, "available_vram_mb", 0) or 0)
                budget_mb = needed_mb + tp * self.PER_GPU_COLD_START_MB
                if free_mb < budget_mb:
                    continue
                # Defer to the standard pre-emission gate (per-GPU + ledger).
                if not self._passes_minimum_load_feasibility(
                    model_name,
                    profile,
                    capacity,
                    provider_id=pid,
                ):
                    continue

                claimed = cycle_claimed_gpus_by_provider.setdefault(pid, set())
                per_gpu_free = self._get_per_gpu_free(pid)
                worker_gpus = frozenset(per_gpu_free.keys()) if per_gpu_free else frozenset()
                replica_gpus = self._estimate_queued_waiter_needed_gpus(pid, model_name, lanes, profiles, worker_gpus)
                # Replication is always speculative scale-out. Build candidates
                # from ranked + any model with a local scheduler queue so a
                # blocked cold TP2 waiter on this worker is visible.
                repl_candidates: list[tuple[str, float]] = list(ranked_models)
                ranked_names = {m for m, _ in ranked_models}
                try:
                    caps = set(self._facade.get_worker_capabilities(pid))
                except Exception:
                    caps = set()
                for cap_model in caps - ranked_names:
                    if self._facade.get_scheduler_queue_depth_by_model_name(cap_model, pid) > 0:
                        repl_candidates.append((cap_model, 0.0))
                if self._speculative_conflicts_queued_capacity(
                    pid,
                    lanes,
                    repl_candidates,
                    profiles,
                    exclude=model_name,
                    candidate_gpus=frozenset(replica_gpus),
                    cycle_claimed_gpus=claimed,
                ):
                    logger.info(
                        "Skipping speculative replica of %s on worker=%s: " "GPUs still needed by a queued waiter",
                        model_name,
                        self._facade.get_provider_name(pid) or pid,
                    )
                    continue

                # Worker-wide reservation, not replica 1's id: the target
                # does not host this model, but another model may hold this
                # one's replica-1 id (the suffix scheme is not unique
                # across models).
                lane_id = self._next_lane_id_for_model(pid, model_name, lanes, reserved_ids=reserved_lane_ids)
                reserved_lane_ids.add(lane_id)
                actions.append(
                    CapacityPlanAction(
                        action="load",
                        provider_id=pid,
                        lane_id=lane_id,
                        model_name=model_name,
                        params=self._build_load_params(model_name, lane_id, profile, capacity, pid),
                        reason=(
                            f"Speculative replica: demand eff={score:.2f} ≥ "
                            f"floor={self.DEMAND_REPLICATION_FLOOR}, "
                            f"current_replicas={current_replicas}"
                        ),
                    )
                )
                cycle_planned_models.add(model_name)
                logger.info(
                    "Speculative replica for model=%s onto worker=%s "
                    "(current replicas=%d, free_vram=%.0fMB, needed=%.0fMB)",
                    model_name,
                    self._facade.get_provider_name(pid) or pid,
                    current_replicas,
                    free_mb,
                    budget_mb,
                )
                break  # one replica per cycle per model

        return actions

    def _compute_simple_cycle_actions(
        self,
        provider_ids: list[int],
        planned: set[str],
        reserved_ids: dict[int, set[str]],
        claimed_gpus: dict[int, set[int]],
        *,
        prior_activations: Optional[set[int]] = None,
        refused_restores: Optional[dict[str, set[int]]] = None,
        used_providers: Optional[set[int]] = None,
    ) -> list[CapacityPlanAction]:
        """Plan feasible models globally in FIFO order, with stable worker selection."""
        providers = [pid for pid in sorted(provider_ids) if self._is_plannable(pid) and not self.is_worker_locked(pid)]
        snapshots = {pid: self._safe_get_lanes(pid) for pid in providers}
        models: set[str] = set(getattr(self, "_announced_use", {}))
        for pid in providers:
            models.update(self._facade.get_worker_capabilities(pid))
            models.update(self._lane_waiter_models(pid))
        if refused_restores is not None:
            models.intersection_update(refused_restores)
        ordered = sorted(
            models,
            key=lambda model: (
                min((self._first_waiting_at(pid, model) for pid in providers), default=float("inf")),
                model,
            ),
        )
        actions: list[CapacityPlanAction] = []
        used_providers = set(used_providers or ())
        for model in ordered:
            if model in planned:
                continue
            # Finish FIFO placement for first lanes before considering additional copies.
            if any(
                lane.model_name == model
                and lane.runtime_state in {"loaded", "running", "starting"}
                and lane.sleep_state != "sleeping"
                for lanes in snapshots.values()
                for lane in lanes
            ):
                continue
            for pid in providers:
                if pid in used_providers or (refused_restores and pid in refused_restores[model]):
                    continue
                result = self._compute_demand_actions(
                    pid,
                    snapshots[pid],
                    only_model=model,
                    cycle_planned_models=planned,
                    cycle_reserved_lane_ids=reserved_ids,
                    cycle_claimed_gpus_by_provider=claimed_gpus,
                )
                if any(a.action in {"load", "wake"} for a in result):
                    actions.extend(result)
                    # Re-read telemetry next cycle before reusing this worker's victims.
                    used_providers.add(pid)
                    break
        if refused_restores is None and self._replicate_on_free_vram:
            # Warm lanes on locked workers can take requests but cannot be changed.
            for pid in set(provider_ids) - set(providers):
                if self.is_worker_locked(pid) and self._is_plannable(pid):
                    snapshots[pid] = self._safe_get_lanes(pid)
            # Restore and lock actions may already need the reported free memory.
            targets = set(providers) - used_providers - (prior_activations or set())
            for model, costs in self._simple_replica_pressure(snapshots, planned):
                options = []
                for pid in sorted(targets.intersection(costs)):
                    options.extend(
                        self._simple_replica_options(
                            pid,
                            model,
                            costs[pid],
                            snapshots[pid],
                            reserved_ids.setdefault(pid, set()),
                            claimed_gpus.get(pid, set()),
                        )
                    )
                if options:
                    # Re-evaluate the effect of this activation before adding more copies.
                    _, action = min(options, key=lambda option: option[0])
                    actions.append(action)
                    targets.remove(action.provider_id)
                    planned.add(model)
                    self._simple_pressure.pop(model, None)
                    if action.action == "load":
                        reserved_ids[action.provider_id].add(action.lane_id)
        return actions

    def _simple_replica_pressure(
        self, snapshots: dict[int, list[LaneSchedulerSignals]], planned: set[str]
    ) -> list[tuple[str, dict[int, float]]]:
        """Aggregate load across ready copies, with access and context limits from live requests."""
        blocked = set(planned)
        by_model: dict[str, list[LaneLoad]] = {}
        reports = {}
        for pid, lanes in snapshots.items():
            blocked.update(self._inflight_load_models(pid).values())
            report = self._registry.peek_runtime_revision(pid)
            runtime = self._runtime_dict_for_provider(pid)
            stamp = observed_at(runtime, time.time())
            headroom = {}
            raw = {lane.get("lane_id"): lane for lane in runtime.get("lanes") or [] if isinstance(lane, dict)}
            bookings = self._registry.lane_workloads(pid)
            for lane in lanes:
                model = lane.model_name
                if lane.runtime_state == "starting" or (
                    lane.sleep_state == "sleeping" and self._model_wake_in_progress(pid, model)
                ):
                    blocked.add(model)
                if lane.runtime_state not in {"running", "loaded"} or lane.sleep_state == "sleeping":
                    continue
                item = raw.get(lane.lane_id, {})
                metrics = item.get("backend_metrics") or {}
                if (
                    not report
                    or stamp is None
                    or not self._registry.is_provider_online(pid)
                    or self.is_lane_marked_cold(pid, lane.lane_id)
                    or benchmark_reservations.owner(pid, model) is not None
                    or not isinstance(metrics, dict)
                    or engine_metric(metrics.get("requests_running")) is None
                    or engine_metric(metrics.get("queue_waiting")) is None
                ):
                    # Unknown lanes are neither evidence of load nor spare capacity.
                    continue
                reports[pid] = (report[0], stamp)
                if model not in headroom:
                    headroom[model] = self._facade.dispatch_headroom(pid, model)
                window = _lane_served_context_window(item, runtime.get("model_profiles") or {})
                by_model.setdefault(model, []).append(
                    LaneLoad(
                        pid,
                        lane,
                        window,
                        bookings.get(lane.lane_id, []),
                        metrics.get("tpot_histogram"),
                        headroom[model],
                    )
                )

        previous = self._simple_pressure
        self._simple_pressure = {}
        candidates = []
        for model in sorted(by_model.keys() - blocked):
            loads = by_model[model]
            observation = previous.get(model) or PressureWindow()
            revisions = {load.worker: reports[load.worker] for load in loads}
            costs = observation.observe(revisions, loads, self._facade.queued_workloads(model))
            self._simple_pressure[model] = observation
            if costs:
                candidates.append((model, costs))
        return sorted(candidates, key=lambda item: -max(item[1].values()))

    def _simple_replica_options(
        self,
        pid: int,
        model: str,
        pressure_s: float,
        lanes: list[LaneSchedulerSignals],
        reserved_ids: set[str],
        claimed_gpus: set[int],
    ) -> Iterator[tuple[float, CapacityPlanAction]]:
        """Compare eligible, eviction-free placements by startup time relative to contention."""
        if (
            not self._registry.is_provider_online(pid)
            or observed_at(self._runtime_dict_for_provider(pid), time.time()) is None
        ):
            return
        if self._provider_capacity_lock(pid).locked() or self._vram_ledger.get_committed_mb(pid) > 0:
            return
        if benchmark_reservations.owner(pid, model) is not None or self._model_cold_load_blocked_reason(
            pid, model, lanes
        ):
            return
        capabilities = set(self._facade.get_worker_capabilities(pid))
        if model not in capabilities:
            return
        profiles = self._safe_get_profiles(pid)
        profile = profiles.get(model)
        capacity = self._safe_get_capacity(pid)
        if self._load_requires_calibration(profile) or capacity is None:
            return
        context = self._simple_pressure[model].contexts[pid]
        unavailable = set(claimed_gpus)
        for lane in lanes:
            if lane.runtime_state in {"loaded", "running", "starting"} and lane.sleep_state != "sleeping":
                devices = self._parse_gpu_device_ids(lane.gpu_devices)
                if not devices:
                    return
                unavailable.update(devices)
        free = self._get_per_gpu_free(pid) or {}
        spare = {gpu: mb for gpu, mb in free.items() if gpu not in unavailable}
        if not spare:
            return

        waiters = [(name, 0.0) for name in capabilities | self._lane_waiter_models(pid)]

        def contested(gpus):
            return self._speculative_conflicts_queued_capacity(
                pid,
                lanes,
                waiters,
                profiles,
                exclude=model,
                candidate_gpus=frozenset(gpus),
                cycle_claimed_gpus=claimed_gpus,
            )

        def option(action, seconds):
            action.reason = (
                f"Simple replica for {pressure_s:.1f} request-seconds of contention, "
                f"estimated {seconds:.1f}s to {action.action}"
            )
            return seconds / pressure_s, action

        runtime = self._runtime_dict_for_provider(pid)
        raw = {lane.get("lane_id"): lane for lane in runtime.get("lanes") or [] if isinstance(lane, dict)}
        for standby in lanes:
            if standby.model_name != model or standby.sleep_state != "sleeping":
                continue
            gpus = self._parse_gpu_device_ids(standby.gpu_devices)
            if not gpus or not set(gpus).issubset(spare) or contested(gpus):
                continue
            if self._lane_is_in_wake_failure_cooldown(pid, standby.lane_id):
                for gpu in gpus:
                    spare.pop(gpu, None)
                continue
            window = _lane_served_context_window(raw.get(standby.lane_id, {}), runtime.get("model_profiles") or {})
            if window and window < context:
                continue
            wake_s = activation_seconds(self._simple_latency, model, pid, profile, wake=True)
            if wake_s <= pressure_s and self._lock_wake_fits(pid, standby, profiles, capacity):
                yield option(CapacityPlanAction("wake", pid, standby.lane_id, model), wake_s)

        load_s = activation_seconds(self._simple_latency, model, pid, profile, wake=False)
        if load_s > pressure_s or not spare:
            return
        gpus = self._select_cold_load_gpus(
            pid,
            profile,
            self._estimate_model_loaded_vram(profile),
            tp=self._profile_tp(profile),
            per_gpu_free=spare,
            model_name=model,
        )
        if not gpus or contested(gpus):
            return
        if not self._passes_minimum_load_feasibility(model, profile, capacity, provider_id=pid):
            return
        lane_id = self._next_lane_id_for_model(pid, model, lanes, reserved_ids=reserved_ids)
        if self._lane_is_in_load_failure_cooldown(pid, lane_id):
            return
        projected = self._estimate_lane_host_ram_mb(pid, lane_id, model, profile, runtime_state="cold")
        if not self._check_host_ram_headroom_for_cold_load(pid, model, projected)[0]:
            return
        params = self._build_load_params(model, lane_id, profile, capacity, pid)
        window = (params.get("vllm_config") or {}).get("max_model_len") or profile.max_context_length
        if window and window < context:
            return
        params["gpu_devices"] = ",".join(map(str, gpus))
        yield option(
            CapacityPlanAction("load", pid, lane_id, model, params=params, projected_host_ram_mb=projected), load_s
        )

    def _compute_demand_drain_actions(
        self,
        provider_id: int,
        lanes: List[LaneSchedulerSignals],
    ) -> List[CapacityPlanAction]:
        """Return stop actions to evict busy lanes for starving high-demand models.

        Runs in the background planner cycle. Detects when a model has
        accumulated demand but cannot be served because VRAM is held by a
        lower-demand model with active requests. Returns a committed stop action
        so _execute_action drains and stops the lane atomically.
        """
        if not self._drains_before_sleep():
            return []
        ranked = self._demand.get_ranked_models()
        profiles = self._safe_get_profiles(provider_id)
        actions: list[CapacityPlanAction] = []
        try:
            capabilities = set(self._facade.get_worker_capabilities(provider_id))
        except Exception:
            capabilities = set()

        lanes_by_model: dict[str, list[LaneSchedulerSignals]] = {}
        for lane in lanes:
            lanes_by_model.setdefault(lane.model_name, []).append(lane)

        for model_name, score in ranked:
            if score < self.DRAIN_DEMAND_SCORE_THRESHOLD:
                continue
            # Skip models not served by this provider — demand from unknown/
            # misconfigured model names (e.g. provider-type strings) would
            # otherwise trigger spurious drain evaluations every cycle.
            if capabilities and model_name not in capabilities:
                continue
            model_lanes = lanes_by_model.get(model_name, [])
            has_usable = any(
                lane.runtime_state in ("loaded", "running") and lane.sleep_state != "sleeping" for lane in model_lanes
            )
            logger.info(
                "Drain eval model=%s score=%.2f has_usable_lane=%s",
                model_name,
                score,
                has_usable,
            )
            if has_usable:
                continue  # Model already has a serving lane

            # This model needs VRAM — check if any busy lane should be stopped
            # Build a synthetic target for the eviction check
            synthetic_target = LaneSchedulerSignals(
                lane_id=self._planner_lane_id(model_name),
                model_name=model_name,
                runtime_state="cold",
                sleep_state="unsupported",
                active_requests=0,
                queue_waiting=0.0,
                requests_running=0.0,
                gpu_cache_usage_percent=None,
                ttft_p95_seconds=0.0,
                e2e_latency_p50_seconds=0.0,
                effective_vram_mb=0.0,
                num_parallel=0,
                gpu_devices=None,
            )
            # Inherit GPU placement from sleeping lane of same model if exists
            sleeping_lane = next(
                (lane for lane in model_lanes if lane.sleep_state == "sleeping"),
                None,
            )
            if sleeping_lane is None and not self._fits_host_ram(provider_id, model_name, profiles.get(model_name)):
                continue
            if sleeping_lane and sleeping_lane.gpu_devices:
                synthetic_target = LaneSchedulerSignals(
                    lane_id=synthetic_target.lane_id,
                    model_name=model_name,
                    runtime_state="cold",
                    sleep_state="unsupported",
                    active_requests=0,
                    queue_waiting=0.0,
                    requests_running=0.0,
                    gpu_cache_usage_percent=None,
                    ttft_p95_seconds=0.0,
                    e2e_latency_p50_seconds=0.0,
                    effective_vram_mb=0.0,
                    num_parallel=0,
                    gpu_devices=sleeping_lane.gpu_devices,
                )

            for lane in lanes:
                if lane.model_name == model_name:
                    continue
                if lane.active_requests == 0 and lane.queue_waiting == 0:
                    continue  # Already idle — normal reclaim handles this
                if self.is_lane_locked(provider_id, lane.lane_id):
                    # A locked lane is never a victim. Skipping it here, not
                    # only in the executor, lets the next busy lane be drained
                    # instead of a rejected drain blocking the starving model
                    # every cycle (and counting as freed VRAM in validation).
                    continue
                if self._should_initiate_drain(
                    provider_id,
                    lane,
                    synthetic_target,
                    profiles,
                ):
                    current_vram = float(lane.effective_vram_mb or 0.0)
                    if current_vram <= 0:
                        profile = profiles.get(lane.model_name)
                        if profile is not None:
                            current_vram = self._estimate_model_loaded_vram(profile)
                    if current_vram > 0:
                        # Prefer sleep over stop: keeps model warm for fast wake.
                        # `sleeping_residual_mb` is per-model on the profile, so a
                        # sibling sleep-enabled lane can populate it for a model
                        # whose current lane has enable_sleep_mode=False — never
                        # emit sleep_l1 unless this specific lane reports a
                        # non-unsupported sleep_state (otherwise the worker would
                        # raise in _ensure_sleep_mode_ready and the action fails).
                        lane_profile = profiles.get(lane.model_name)
                        sleeping_residual = (
                            float(getattr(lane_profile, "sleeping_residual_mb", 0) or 0) if lane_profile else 0.0
                        )
                        lane_can_sleep = lane.sleep_state != "unsupported"
                        if sleeping_residual > 0 and lane_can_sleep:
                            drain_action = "sleep_l1"
                            drain_reason = f"Demand drain: sleep for {model_name}"
                            drain_params = {}
                        else:
                            drain_action = "stop"
                            drain_reason = f"Demand drain: stop for {model_name}"
                            drain_params = {"_stop_penalty": 1}
                        drain_params["_drain_target_model"] = model_name
                        actions.append(
                            CapacityPlanAction(
                                action=drain_action,
                                provider_id=provider_id,
                                lane_id=lane.lane_id,
                                model_name=lane.model_name,
                                params=drain_params,
                                reason=drain_reason,
                            )
                        )
                        logger.info(
                            "Drain initiated: %s lane=%s model=%s (vram=%.0fMB) for starving model=%s score=%.2f",
                            drain_action,
                            lane.lane_id,
                            lane.model_name,
                            current_vram,
                            model_name,
                            score,
                        )
                    break  # Only one lane at a time per cycle

        return actions

    def _safe_get_profiles(self, provider_id: int) -> dict[str, ModelProfile]:
        try:
            return self._facade.get_model_profiles(provider_id)
        except Exception:
            return {}

    def _safe_get_capacity(self, provider_id: int):
        try:
            return self._facade.get_capacity_info(provider_id)
        except Exception:
            return None

    async def _wait_for_provider(self, provider_id: int, deadline: float):
        """Wait for a provider to become available after a transient disconnect.

        Returns the CapacitySnapshot once available, or None if deadline exceeded.
        WebSocket keepalive timeouts cause brief (~3-5s) windows where the provider
        appears offline.  Instead of immediately failing all queued requests, poll
        until the provider reconnects or the deadline passes.
        """
        while True:
            remaining = deadline - time.time()
            if remaining <= self.PROVIDER_RECONNECT_POLL_SECONDS:
                logger.info(
                    "ensure_capacity worker=%s: worker offline, " "%.1fs remaining — giving up",
                    self._facade.get_provider_name(provider_id) or provider_id,
                    remaining,
                )
                return None
            logger.info(
                "ensure_capacity worker=%s: worker offline (transient disconnect?) "
                "— waiting %.1fs then retrying (%.0fs budget remaining)",
                self._facade.get_provider_name(provider_id) or provider_id,
                self.PROVIDER_RECONNECT_POLL_SECONDS,
                remaining,
            )
            await asyncio.sleep(self.PROVIDER_RECONNECT_POLL_SECONDS)
            capacity = self._safe_get_capacity(provider_id)
            if capacity is not None:
                logger.info(
                    "ensure_capacity worker=%s: worker back online " "(available=%.0fMB)",
                    self._facade.get_provider_name(provider_id) or provider_id,
                    float(capacity.available_vram_mb),
                )
                return capacity

    def _safe_get_lanes(self, provider_id: int) -> list[LaneSchedulerSignals]:
        try:
            return self._facade.get_all_provider_lane_signals(provider_id)
        except Exception:
            return []

    def _pick_request_target_lane(
        self,
        provider_id: int,
        model_name: str,
    ) -> Optional[LaneSchedulerSignals]:
        pinned = benchmark_reservations.pinned_lane(provider_id, model_name)
        lanes = [
            lane
            for lane in self._safe_get_lanes(provider_id)
            if lane.model_name == model_name
            and lane.runtime_state not in {"stopped", "error"}
            and (pinned is None or lane.lane_id == pinned)
        ]
        return best_lane(lanes)

    PROVIDER_RECONNECT_POLL_SECONDS = 2.0

    async def _ensure_request_capacity(
        self,
        *,
        provider_id: int,
        target: LaneSchedulerSignals,
        profile: Optional[ModelProfile],
        timeout_seconds: float,
        allow_reclaim: bool = True,
    ) -> bool:
        # Convert to an absolute deadline once so accumulated sleeps reduce the
        # remaining budget correctly on every subsequent loop iteration.
        deadline = time.time() + timeout_seconds

        # Wait for provider to be available (handles transient WebSocket disconnects).
        capacity = self._safe_get_capacity(provider_id)
        if capacity is None:
            capacity = await self._wait_for_provider(provider_id, deadline)
            if capacity is None:
                return False

        if self._load_requires_calibration(profile):
            logger.info(
                "ensure_capacity worker=%s model=%s: refusing — never calibrated here",
                self._facade.get_provider_name(provider_id) or provider_id,
                target.model_name,
            )
            return False

        target_action = CapacityPlanAction(
            action="wake" if target.runtime_state == "sleeping" else "load",
            provider_id=provider_id,
            lane_id=target.lane_id,
            model_name=target.model_name,
            params=self._build_load_params(target.model_name, target.lane_id, profile, capacity, provider_id),
            reason="Request-time lane preparation",
        )

        # Serialize capacity operations per provider.  Without this, concurrent
        # ensure_capacity calls for different models create competing VRAM
        # reservations that deadlock: each sees the other's in-flight reservation
        # as committed, driving available VRAM negative.  The lock ensures only
        # one capacity reclaim (drain → sleep/stop → load/wake) runs at a time
        # per provider, eliminating the race where freed VRAM from one drain is
        # "stolen" by a concurrent operation before the next drain step.
        lock = self._provider_capacity_lock(provider_id)
        remaining_for_lock = deadline - time.time()
        if remaining_for_lock <= 0:
            return False
        try:
            await asyncio.wait_for(lock.acquire(), timeout=remaining_for_lock)
        except asyncio.TimeoutError:
            logger.info(
                "ensure_capacity worker=%s model=%s: timed out waiting for " "worker capacity lock (%.1fs)",
                self._facade.get_provider_name(provider_id) or provider_id,
                target.model_name,
                remaining_for_lock,
            )
            return False

        # Tracks when we first detected phantom VRAM (lanes=0, VRAM still occupied
        # by a recently-killed process whose CUDA context hasn't been freed yet).
        _phantom_wait_started: Optional[float] = None

        try:
            while True:
                now = time.time()
                remaining = deadline - now
                if remaining <= 0:
                    logger.info(
                        "ensure_capacity worker=%s model=%s: deadline exceeded, giving up",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                    )
                    return False

                capacity = self._safe_get_capacity(provider_id)
                if capacity is None:
                    capacity = await self._wait_for_provider(provider_id, deadline)
                    if capacity is None:
                        return False

                needed = self._estimate_action_vram(target_action, profile, capacity) * self.VRAM_SAFETY_MARGIN
                # Use ledger-aware available VRAM (subtracts in-flight reservations)
                raw_available = float(capacity.available_vram_mb)
                available = self._vram_ledger.get_effective_available_mb(
                    provider_id,
                    raw_available,
                )
                provider_ready = available >= needed
                shortfall = max(needed - available, 0.0)

                logger.info(
                    "ensure_capacity worker=%s model=%s action=%s: "
                    "needed=%.0fMB available=%.0fMB(raw=%.0fMB) provider_ready=%s shortfall=%.0fMB",
                    self._facade.get_provider_name(provider_id) or provider_id,
                    target.model_name,
                    target_action.action,
                    needed,
                    available,
                    raw_available,
                    provider_ready,
                    shortfall,
                )

                target_gpu_devices = target.gpu_devices
                if not target_gpu_devices and target_action.params:
                    target_gpu_devices = target_action.params.get("gpu_devices")
                target_gpu_ids = self._parse_gpu_device_ids(target_gpu_devices)
                per_gpu_free = self._get_per_gpu_free(provider_id)
                per_gpu_total = self._get_per_gpu_total(provider_id) or {}
                if target_gpu_ids and per_gpu_free is not None and all(dev in per_gpu_free for dev in target_gpu_ids):
                    tp = len(target_gpu_ids)
                    is_calibrated = profile is not None and profile.residency_source == "calibrated"
                    if tp > 1:
                        if is_calibrated:
                            # Calibrated base_residency is the measured total across
                            # all TP ranks — even split is accurate.
                            footprint_per_gpu = needed / tp
                        else:
                            # Unknown model: TP rank 0 hosts API server, tokenizer,
                            # sampling, embedding — ~60% of total VRAM.  Require
                            # every GPU to have room for the worst case (rank 0).
                            footprint_per_gpu = needed * self.TP_RANK0_VRAM_FRACTION
                    else:
                        footprint_per_gpu = needed
                    # Cold loads raise the per-GPU need to the startup GMU
                    # reservation. Wakes keep footprint + headroom only — the
                    # sleeping lane already holds the allocator pool.
                    if target_action.action == "load":
                        per_gpu_needed_by_dev = {
                            dev: self._cold_start_per_gpu_need_mb(
                                footprint_per_gpu,
                                per_gpu_total.get(dev, 0.0),
                                profile,
                                provider_id=provider_id,
                                model_name=target.model_name,
                            )
                            for dev in target_gpu_ids
                        }
                    else:
                        wake_need = footprint_per_gpu + self.PER_GPU_COLD_START_MB
                        per_gpu_needed_by_dev = {dev: wake_need for dev in target_gpu_ids}
                    per_gpu_needed = max(per_gpu_needed_by_dev.values()) if per_gpu_needed_by_dev else 0.0
                    # per_gpu_free is already ledger-adjusted via _get_per_gpu_free.
                    gpu_effective = [float(per_gpu_free[dev]) for dev in target_gpu_ids]
                    per_gpu_ready = all(
                        free_mb >= per_gpu_needed_by_dev[dev] for free_mb, dev in zip(gpu_effective, target_gpu_ids)
                    )
                    logger.info(
                        "ensure_capacity worker=%s model=%s: known-GPU path "
                        "target_gpus=%s per_gpu_needed=%.0fMB gpu_effective=%s per_gpu_ready=%s",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                        list(target_gpu_ids),
                        per_gpu_needed,
                        [f"{v:.0f}MB" for v in gpu_effective],
                        per_gpu_ready,
                    )
                    if provider_ready and per_gpu_ready:
                        return True
                    # For wake operations the model weights are already resident on
                    # these GPUs (sleeping in the CUDA allocator pool).  The per-GPU
                    # check uses a conservative TP_RANK0_VRAM_FRACTION × WAKE_SAFETY
                    # margin that can over-estimate.  If provider-level VRAM is
                    # sufficient, trust it — the wake just re-activates memory that's
                    # already allocated on the correct devices.
                    if provider_ready and target_action.action == "wake":
                        logger.info(
                            "ensure_capacity worker=%s model=%s: per-GPU shortfall but "
                            "provider_ready=True for wake (weights already on GPUs) → proceed",
                            self._facade.get_provider_name(provider_id) or provider_id,
                            target.model_name,
                        )
                        return True
                    gpu_shortfall = max(
                        per_gpu_needed - min(gpu_effective),
                        0.0,
                    ) * len(target_gpu_ids)
                    shortfall = max(shortfall, gpu_shortfall)
                    logger.info(
                        "ensure_capacity worker=%s model=%s: GPU shortfall=%.0fMB → reclaim needed",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                        shortfall,
                    )
                elif per_gpu_free and not target_gpu_ids:
                    # GPU placement unknown — infer TP from profile so TP>1 models
                    # are not incorrectly required to fit on a single GPU.
                    # tp=1: model lands on best GPU → check best GPU against full need.
                    # tp>1: model spreads across tp GPUs → check tp-th best GPU against
                    #        need/tp (same logic as _cold_load_for_request).
                    tp = 1
                    if profile is not None and profile.tensor_parallel_size and int(profile.tensor_parallel_size) > 1:
                        tp = int(profile.tensor_parallel_size)
                    elif profile is not None and capacity is not None:
                        inferred = self._infer_tensor_parallel(profile, capacity, provider_id)
                        if inferred and inferred > 1:
                            tp = inferred
                    is_calibrated_tp = profile is not None and profile.residency_source == "calibrated"
                    if tp > 1:
                        if is_calibrated_tp:
                            footprint_per_gpu = needed / tp
                        else:
                            footprint_per_gpu = needed * self.TP_RANK0_VRAM_FRACTION
                    else:
                        footprint_per_gpu = needed
                    # per_gpu_free is already ledger-adjusted. Filter-then-choose
                    # (mixed cards: each physical total has its own gmu×total
                    # need — do not pick absolute-free top-TP then check).
                    effective_free = {dev: float(free_mb) for dev, free_mb in per_gpu_free.items()}
                    sorted_free = sorted(effective_free.values(), reverse=True)
                    if target_action.action == "load":
                        selected = self._select_cold_load_gpus(
                            provider_id,
                            profile,
                            needed,
                            tp=tp,
                            per_gpu_free=effective_free,
                            model_name=target.model_name,
                        )
                        fits = selected is not None
                        if selected:
                            per_gpu_needed = max(
                                self._cold_start_per_gpu_need_mb(
                                    footprint_per_gpu,
                                    per_gpu_total.get(dev, 0.0),
                                    profile,
                                    provider_id=provider_id,
                                    model_name=target.model_name,
                                )
                                for dev in selected
                            )
                        else:
                            per_gpu_needed = footprint_per_gpu + self.PER_GPU_COLD_START_MB
                    else:
                        per_gpu_needed = footprint_per_gpu + self.PER_GPU_COLD_START_MB
                        fits = (sorted_free[tp - 1] if len(sorted_free) >= tp else 0.0) >= per_gpu_needed
                    nth_gpu_free = sorted_free[tp - 1] if len(sorted_free) >= tp else 0.0
                    logger.info(
                        "ensure_capacity worker=%s model=%s: unknown-GPU path "
                        "tp=%d per_gpu_needed=%.0fMB sorted_free=%s nth_gpu_free=%.0fMB fits=%s",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                        tp,
                        per_gpu_needed,
                        [f"{v:.0f}MB" for v in sorted_free],
                        nth_gpu_free,
                        fits,
                    )
                    if fits:
                        return True
                    shortfall = max(shortfall, (per_gpu_needed - nth_gpu_free) * tp)
                    logger.info(
                        "ensure_capacity worker=%s model=%s: per-GPU shortfall → total shortfall=%.0fMB",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                        shortfall,
                    )
                    # Per-GPU check failed but provider-level VRAM is sufficient.
                    # For wake: trust provider-level — weights already on GPUs,
                    # TP_RANK0_VRAM_FRACTION is conservative, wake re-activates
                    # existing memory.  For load: per-GPU matters — new allocation.
                    if provider_ready and target_action.action == "wake":
                        logger.info(
                            "ensure_capacity worker=%s model=%s: per-GPU shortfall but "
                            "provider_ready=True for wake (weights already on GPUs) → proceed",
                            self._facade.get_provider_name(provider_id) or provider_id,
                            target.model_name,
                        )
                        return True
                elif provider_ready:
                    logger.info(
                        "ensure_capacity worker=%s model=%s: no per-GPU data, provider_ready → proceed",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                    )
                    return True

                if not allow_reclaim:
                    logger.info(
                        "Cannot prepare benchmark lane for worker=%s model=%s " "without reclaiming existing capacity",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                    )
                    return False

                lanes = self._safe_get_lanes(provider_id)
                profiles = self._safe_get_profiles(provider_id)

                reclaim = self._next_request_reclaim_action(
                    provider_id=provider_id,
                    target=target,
                    lanes=lanes,
                    profiles=profiles,
                    required_free_mb=shortfall,
                )
                if reclaim is None:
                    # Phantom-VRAM path: no lanes exist but VRAM is still occupied
                    # by a recently-killed process whose CUDA context hasn't been
                    # released by the driver yet.  Wait up to 60 s for the driver
                    # to free memory before giving up — the worker will re-report
                    # fresh VRAM numbers on each heartbeat cycle.
                    #
                    # Metal/MLX is excluded: with unified memory the
                    # total-minus-free figure is the systemwide wired baseline
                    # (kernel, window server, …), which is permanent. There is
                    # no driver context to wait for, so the wait can only add
                    # 60 s of latency before the same refusal.
                    total_vram = float(getattr(capacity, "total_vram_mb", 0) or 0)
                    phantom_mb = total_vram - available
                    if (
                        not lanes
                        and total_vram > 0
                        and phantom_mb > needed * 0.5
                        and not self._provider_is_metal(provider_id)
                    ):
                        if _phantom_wait_started is None:
                            _phantom_wait_started = time.monotonic()
                            logger.info(
                                "ensure_capacity worker=%s model=%s: "
                                "phantom VRAM detected (%.0f MB occupied, 0 lanes) — "
                                "waiting up to 60 s for CUDA driver to release contexts",
                                self._facade.get_provider_name(provider_id) or provider_id,
                                target.model_name,
                                phantom_mb,
                            )
                        elapsed = time.monotonic() - _phantom_wait_started
                        if elapsed < 60.0:
                            await asyncio.sleep(2.0)
                            capacity = self._safe_get_capacity(provider_id)
                            if capacity is None:
                                return False
                            continue
                        logger.info(
                            "ensure_capacity worker=%s model=%s: "
                            "phantom VRAM still present after %.0f s — giving up",
                            self._facade.get_provider_name(provider_id) or provider_id,
                            target.model_name,
                            elapsed,
                        )
                        return False

                    # No immediately actionable reclaim candidate.
                    #
                    # Check 1: idle loaded lanes blocked only by tenure protection.
                    # These become valid once their minimum tenure expires.
                    tenure_wait = self._time_until_idle_tenure_unblocked(
                        provider_id=provider_id,
                        target=target,
                        lanes=lanes,
                        profiles=profiles,
                        now=now,
                    )
                    if tenure_wait is not None:
                        wait_total = tenure_wait + self.COOLDOWN_WAIT_BUFFER_SECONDS
                        if wait_total < remaining:
                            logger.info(
                                "ensure_capacity worker=%s model=%s: no action now but "
                                "idle lane tenure expires in %.1fs — waiting %.1fs then retrying "
                                "(%.0fs budget remaining)",
                                self._facade.get_provider_name(provider_id) or provider_id,
                                target.model_name,
                                tenure_wait,
                                wait_total,
                                remaining,
                            )
                            await asyncio.sleep(wait_total)
                            continue
                        logger.info(
                            "ensure_capacity worker=%s model=%s: tenure-blocked idle lane "
                            "exists but wait=%.1fs exceeds remaining budget=%.1fs — giving up",
                            self._facade.get_provider_name(provider_id) or provider_id,
                            target.model_name,
                            wait_total,
                            remaining,
                        )
                        return False

                    # Check 2: busy lanes — either drain-cooldown-blocked (deterministic
                    # wait) or waiting for active requests to finish (poll).
                    drain_cd_wait = self._time_until_drain_cooldown_unblocked(
                        provider_id=provider_id,
                        target=target,
                        lanes=lanes,
                        profiles=profiles,
                        required_free_mb=shortfall,
                        now=now,
                    )
                    has_busy = self._has_blocking_busy_lanes(
                        provider_id=provider_id,
                        target=target,
                        lanes=lanes,
                        profiles=profiles,
                        required_free_mb=shortfall,
                    )
                    if drain_cd_wait is not None or has_busy:
                        if drain_cd_wait is not None:
                            # Drain cooldown expires soon — wait precisely then retry
                            wait = drain_cd_wait + self.COOLDOWN_WAIT_BUFFER_SECONDS
                        else:
                            # No drain cooldown, just busy — poll for request completion
                            wait = self.BUSY_DRAIN_POLL_SECONDS
                        if wait < remaining:
                            logger.info(
                                "ensure_capacity worker=%s model=%s: busy lane holds "
                                "needed memory — waiting %.1fs (%s) then retrying "
                                "(%.0fs budget remaining)",
                                self._facade.get_provider_name(provider_id) or provider_id,
                                target.model_name,
                                wait,
                                ("drain cooldown" if drain_cd_wait is not None else "poll"),
                                remaining,
                            )
                            await asyncio.sleep(wait)
                            continue
                        logger.info(
                            "ensure_capacity worker=%s model=%s: busy lane blocks reclaim "
                            "but wait=%.1fs exceeds remaining budget=%.1fs — giving up",
                            self._facade.get_provider_name(provider_id) or provider_id,
                            target.model_name,
                            wait,
                            remaining,
                        )
                        return False

                    committed = self.get_pending_vram_mb(provider_id)
                    logger.info(
                        "No idle reclaim action available for worker=%s model=%s "
                        "(need=%.0fMB available=%.0fMB committed=%.0fMB)",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                        needed,
                        available,
                        committed,
                    )
                    # If there are in-flight VRAM reservations (another load/wake
                    # in progress), wait for them to complete rather than giving up.
                    # Once the in-flight operation finishes, the reserved VRAM
                    # becomes available and we may be able to proceed.
                    if committed > 0 and remaining > 5:
                        wait = min(5.0, remaining - 1)
                        logger.info(
                            "ensure_capacity worker=%s model=%s: in-flight reservation "
                            "(committed=%.0fMB) — waiting %.1fs for it to clear "
                            "(%.0fs budget remaining)",
                            self._facade.get_provider_name(provider_id) or provider_id,
                            target.model_name,
                            committed,
                            wait,
                            remaining,
                        )
                        await asyncio.sleep(wait)
                        continue
                    return False

                # Re-check tenure before executing: between candidate selection
                # and execution, a concurrent ensure_capacity may have woken
                # this lane.  Don't immediately sleep a freshly-woken lane.
                if reclaim.action == "sleep_l1":
                    lane_key = (reclaim.provider_id, reclaim.lane_id)
                    loaded_at = self._lane_loaded_at.get(lane_key)
                    min_tenure = self._get_effective_tenure(
                        provider_id=reclaim.provider_id,
                        model_name=reclaim.model_name,
                    )
                    if min_tenure > 0:
                        if self._vram_ledger.has_active_reservation(
                            reclaim.provider_id,
                            reclaim.lane_id,
                        ):
                            logger.info(
                                "Tenure protection at execution: skip sleep lane=%s " "(in-flight VRAM reservation)",
                                reclaim.lane_id,
                            )
                            continue
                        if loaded_at is not None:
                            tenure_elapsed = time.time() - loaded_at
                            if tenure_elapsed < min_tenure:
                                logger.info(
                                    "Tenure protection at execution: skip sleep lane=%s " "(%.1f/%.1fs since wake)",
                                    reclaim.lane_id,
                                    tenure_elapsed,
                                    min_tenure,
                                )
                                continue  # re-enter loop, re-evaluate

                # Keep admission closed while finite active generations finish.
                # Reopening the victim every 60 seconds lets fresh work defeat
                # each retry even though this request still has capacity budget.
                # The same deadline bounds the lane-lock wait, drain and command.
                remaining = deadline - time.time()
                if remaining <= 0:
                    return False
                try:
                    async with asyncio.timeout(remaining):
                        async with self._lane_lock(reclaim.provider_id, reclaim.lane_id):
                            remaining = max(0.0, deadline - time.time())
                            reclaim.params = {**(reclaim.params or {}), "_drain_budget_s": remaining}
                            ok = await self._execute_action_with_confirmation(
                                reclaim,
                                timeout_seconds=min(remaining, 45.0),
                                deadline=time.monotonic() + remaining,
                            )
                except TimeoutError:
                    logger.info(
                        "Request reclaim deadline expired for worker=%s model=%s lane=%s",
                        provider_id,
                        target.model_name,
                        reclaim.lane_id,
                    )
                    return False
                if not ok:
                    # Execution failed (cooldown race, drain timeout, or worker error).
                    # Re-enter the loop so the deadline guard and updated lane state
                    # decide whether another attempt is viable.  The deadline at the
                    # top of each iteration prevents infinite retries.
                    logger.info(
                        "ensure_capacity worker=%s model=%s: reclaim action failed "
                        "(lane=%s action=%s) — re-checking with %.0fs remaining",
                        self._facade.get_provider_name(provider_id) or provider_id,
                        target.model_name,
                        reclaim.lane_id,
                        reclaim.action,
                        remaining,
                    )
                    # Back off briefly to prevent a tight spin loop when the same
                    # action keeps failing (e.g. stop on an already-stopped lane).
                    await asyncio.sleep(min(2.0, max(0.5, remaining * 0.1)))
                    continue
        finally:
            lock.release()

    @staticmethod
    def _gpu_overlap(gpu_a: Optional[str], gpu_b: Optional[str]) -> int:
        """Count overlapping GPU device indices between two lanes."""
        set_a = set(CapacityPlanner._parse_gpu_device_ids(gpu_a))
        set_b = set(CapacityPlanner._parse_gpu_device_ids(gpu_b))
        return len(set_a & set_b)

    def _next_request_reclaim_action(
        self,
        *,
        provider_id: int,
        target: LaneSchedulerSignals,
        lanes: list[LaneSchedulerSignals],
        profiles: dict[str, ModelProfile],
        required_free_mb: float = 0.0,
    ) -> Optional[CapacityPlanAction]:
        lanes = [lane for lane in lanes if benchmark_reservations.owner(provider_id, lane.model_name) is None]
        sleep_candidates: list[tuple[float, CapacityPlanAction]] = []
        stop_candidates: list[tuple[float, CapacityPlanAction]] = []
        time.time()

        for lane in lanes:
            if lane.lane_id == target.lane_id or lane.model_name == target.model_name:
                continue
            if self.is_lane_locked(provider_id, lane.lane_id):
                continue
            if lane.active_requests > 0 or lane.queue_waiting > 0:
                # Lane is busy — add as reclaim candidate if it qualifies for eviction.
                # Prefer sleep_l1 over stop: sleeping frees most VRAM while keeping
                # the model ready for fast wake (~2-3s vs 30-60s cold-load).
                # Only use stop if sleeping wouldn't free enough VRAM.
                if self._should_initiate_drain(provider_id, lane, target, profiles):
                    current_vram = float(lane.effective_vram_mb or 0.0)
                    lane_profile = profiles.get(lane.model_name)
                    if current_vram <= 0 and lane_profile is not None:
                        current_vram = self._estimate_model_loaded_vram(lane_profile)
                    if current_vram > 0:
                        sleeping_residual = (
                            float(getattr(lane_profile, "sleeping_residual_mb", 0) or 0) if lane_profile else 0.0
                        )
                        freed_by_sleep = max(0.0, current_vram - sleeping_residual)
                        # `sleeping_residual_mb` is keyed on model name in the
                        # profile, so a sibling sleep-enabled lane can populate
                        # it for a model whose current lane has
                        # enable_sleep_mode=False. Always require the lane's
                        # own sleep_state to differ from "unsupported" before
                        # emitting sleep_l1 — otherwise the worker would raise
                        # in _ensure_sleep_mode_ready and the action fails.
                        lane_can_sleep = lane.sleep_state != "unsupported"
                        if sleeping_residual > 0 and lane_can_sleep:
                            # ALWAYS prefer sleep over stop: sleeping frees
                            # 14-18 GB (loaded - residual) while keeping the
                            # model warm for a 2-3s wake, vs. a 30-60s cold
                            # reload after a stop. Even if freed_by_sleep <
                            # required_free_mb, sleep is still the right
                            # choice — a second lane can be slept, or the
                            # residual alone may suffice.
                            sleep_candidates.append(
                                (
                                    freed_by_sleep,
                                    CapacityPlanAction(
                                        action="sleep_l1",
                                        provider_id=provider_id,
                                        lane_id=lane.lane_id,
                                        model_name=lane.model_name,
                                        reason=f"Request-time reclaim (drain+sleep) for {target.model_name}",
                                    ),
                                )
                            )
                        else:
                            # No sleep residual, or sleep disabled: must
                            # fully stop. Minimum tenure still protects
                            # freshly loaded lanes elsewhere in this path.
                            stop_candidates.append(
                                (
                                    current_vram,
                                    CapacityPlanAction(
                                        action="stop",
                                        provider_id=provider_id,
                                        lane_id=lane.lane_id,
                                        model_name=lane.model_name,
                                        params={"_stop_penalty": 1},
                                        reason=f"Request-time reclaim (drain+stop) for {target.model_name}",
                                    ),
                                )
                            )
                continue
            if lane.runtime_state in {"stopped", "error", "cold", "starting"}:
                continue
            # Block reclaim if the victim lane is actively processing requests
            # — drain will handle in-flight work safely.
            if lane.active_requests > 0 or lane.queue_waiting > 0:
                logger.info(
                    "Idle reclaim skip: victim %s lane=%s still busy " "(active=%d, queue=%.0f)",
                    lane.model_name,
                    lane.lane_id,
                    lane.active_requests,
                    lane.queue_waiting,
                )
                continue
            # Queue-aware fairness: if the victim model has MORE pending
            # requests in the scheduler queue than the target, keep serving
            # the victim — it has higher demand right now.  This naturally
            # gives more GPU time to heavily loaded models (skewed workloads)
            # while still switching for evenly distributed traffic.
            # Only raw scheduler queue is used, not DemandTracker history,
            # to avoid the self-reinforcing score asymmetry.
            victim_sched_queue = self._facade.get_scheduler_queue_depth_by_model_name(
                lane.model_name,
                provider_id,
            )
            target_sched_queue = self._facade.get_scheduler_queue_depth_by_model_name(
                target.model_name,
                provider_id,
            )
            if self._uses_demand_ordering() and victim_sched_queue > 0 and victim_sched_queue > target_sched_queue:
                logger.info(
                    "Idle reclaim skip: victim %s scheduler_queue=%d > "
                    "target %s scheduler_queue=%d — serving higher demand first",
                    lane.model_name,
                    victim_sched_queue,
                    target.model_name,
                    target_sched_queue,
                )
                continue
            profile = profiles.get(lane.model_name)
            current_vram = float(lane.effective_vram_mb or 0.0)
            if current_vram <= 0 and profile is not None:
                current_vram = self._estimate_model_loaded_vram(profile)
            residual_vram = float(profile.sleeping_residual_mb or 0.0) if profile is not None else 0.0

            # Sleeping vLLM lanes hold their residual (~0.7-1.5 GB) in actual
            # device memory.  Stopping a sleeping lane frees that residual but
            # destroys the fast-wake benefit (~2-3s vs 30-60s cold load).
            # Add as last-resort stop candidates (high penalty) — only chosen
            # when sleeping awake lanes can't free enough VRAM AND the model
            # has nothing pending that would benefit from the fast wake.
            if lane.runtime_state == "sleeping":
                pending_demand = self._get_queue_depth_for_model(provider_id, lane.model_name, lanes) > 0 or (
                    self._uses_demand_ordering() and self._demand.get_score(lane.model_name) >= self.DEMAND_LOAD_FLOOR
                )
                if residual_vram > 0 and not pending_demand:
                    stop_candidates.append(
                        (
                            residual_vram,
                            CapacityPlanAction(
                                action="stop",
                                provider_id=provider_id,
                                lane_id=lane.lane_id,
                                model_name=lane.model_name,
                                params={"_stop_penalty": 2},
                                reason=f"Request-time reclaim (stop sleeping) for {target.model_name}",
                            ),
                        )
                    )
                continue

            if lane.runtime_state in {"loaded", "running"} and lane.sleep_state == "awake":
                # Idle loaded vLLM lane — candidate for sleep.
                # Tenure gate: a freshly-woken/loaded model has 0 active
                # requests and looks "idle", but its queued requests haven't
                # started processing yet.  Without tenure, it gets immediately
                # slept for another model → thrashing cascades where models
                # wake and sleep without serving anything.
                lane_key = (provider_id, lane.lane_id)
                loaded_at = self._lane_loaded_at.get(lane_key)
                min_tenure = self._get_effective_tenure(
                    provider_id=provider_id,
                    model_name=lane.model_name,
                )
                if min_tenure > 0:
                    # Block 1: in-flight VRAM reservation means a concurrent
                    # ensure_capacity is loading/waking this lane right now.
                    # The runtime snapshot may already show "loaded" but the
                    # operation hasn't finished — never sleep it.
                    if self._vram_ledger.has_active_reservation(provider_id, lane.lane_id):
                        logger.info(
                            "Tenure protection: skip idle sleep lane=%s " "(in-flight VRAM reservation) for %s",
                            lane.lane_id,
                            target.model_name,
                        )
                        continue
                    # Block 2: loaded_at tracks when we confirmed the lane
                    # available.  If None, the lane appeared in the runtime
                    # snapshot without going through our wake/load flow (e.g.
                    # initial sync after server restart).  Seed it now so that
                    # tenure expires after min_tenure seconds — the lane has
                    # clearly been loaded for a while if it survived a restart.
                    if loaded_at is None:
                        loaded_at = time.time() - min_tenure
                        self._lane_loaded_at[lane_key] = loaded_at
                        logger.info(
                            "Tenure: seeded loaded_at for untracked lane=%s " "(will be reclaimable immediately)",
                            lane.lane_id,
                        )
                    tenure_elapsed = time.time() - loaded_at
                    if tenure_elapsed < min_tenure:
                        logger.info(
                            "Tenure protection: skip idle sleep lane=%s " "(%.1f/%.1fs since wake) for %s",
                            lane.lane_id,
                            tenure_elapsed,
                            min_tenure,
                            target.model_name,
                        )
                        continue
                freed = max(current_vram - residual_vram, 0.0)
                if freed > 0:
                    sleep_candidates.append(
                        (
                            freed,
                            CapacityPlanAction(
                                action="sleep_l1",
                                provider_id=provider_id,
                                lane_id=lane.lane_id,
                                model_name=lane.model_name,
                                reason=f"Request-time reclaim for {target.model_name}",
                            ),
                        )
                    )
                # Never go loaded → stopped directly for vLLM lanes.
                continue

            if current_vram > 0:
                stop_candidates.append(
                    (
                        current_vram,
                        CapacityPlanAction(
                            action="stop",
                            provider_id=provider_id,
                            lane_id=lane.lane_id,
                            model_name=lane.model_name,
                            params={
                                "_stop_penalty": 1,
                            },
                            reason=f"Request-time reclaim for {target.model_name}",
                        ),
                    )
                )

        # Phase 3d: Build GPU overlap map for correlated freeing.
        # When target has known GPU placement, prefer freeing lanes on the same GPUs.
        target_gpus = target.gpu_devices
        gpu_overlap_by_lane: dict[str, int] = {}
        if target_gpus:
            for lane in lanes:
                if lane.lane_id != target.lane_id:
                    gpu_overlap_by_lane[lane.lane_id] = self._gpu_overlap(target_gpus, lane.gpu_devices)

        if not self._uses_demand_ordering():
            eligible = [
                item
                for item in sleep_candidates + stop_candidates
                if not target_gpus or gpu_overlap_by_lane.get(item[1].lane_id, 0) > 0
            ]
            return (
                min(
                    eligible,
                    key=lambda item: (
                        item[1].action == "stop",
                        self._lane_idle_since.get((provider_id, item[1].lane_id), time.time()),
                        item[1].lane_id,
                    ),
                )[1]
                if eligible
                else None
            )

        has_low_penalty_stop = any(
            (candidate[1].params or {}).get("_stop_penalty", 1) <= 0 for candidate in stop_candidates
        )

        # Combined: merge sleep and stop candidates into a unified list.
        # For lanes that appear in both, the planner will naturally prefer sleep
        # unless the stop is an already-sleeping lane with zero stop penalty.
        combined = list(sleep_candidates) + list(stop_candidates)
        if combined and has_low_penalty_stop:
            combined_plan = self._best_reclaim_plan_combined(
                combined,
                required_free_mb=required_free_mb,
            )
            if combined_plan:
                return self._pick_next_reclaim_action_from_plan(combined_plan, gpu_overlap_by_lane)

        # Phase 3c: Try sleep-only first when there is no cheap sleeping-lane stop.
        if sleep_candidates:
            sleep_plan = self._best_reclaim_plan(
                sleep_candidates,
                required_free_mb=required_free_mb,
            )
            if sleep_plan:
                return self._pick_next_reclaim_action_from_plan(sleep_plan, gpu_overlap_by_lane)

        if combined:
            combined_plan = self._best_reclaim_plan_combined(
                combined,
                required_free_mb=required_free_mb,
            )
            if combined_plan:
                return self._pick_next_reclaim_action_from_plan(combined_plan, gpu_overlap_by_lane)
            # Fallback: pick the single largest action (prefer sleep over stop, prefer GPU overlap)
            combined.sort(
                key=lambda item: (
                    (item[1].params or {}).get(
                        "_stop_penalty",
                        0 if item[1].action != "stop" else 1,
                    ),
                    -gpu_overlap_by_lane.get(item[1].lane_id, 0),
                    -item[0],
                    item[1].lane_id,
                )
            )
            return combined[0][1]
        return None

    @staticmethod
    def _best_reclaim_plan(
        candidates: list[tuple[float, CapacityPlanAction]],
        *,
        required_free_mb: float,
    ) -> list[tuple[float, CapacityPlanAction]]:
        """Find the least-destructive reclaim set that satisfies the shortfall.

        Preference order:
        1. Lowest total freed VRAM that still satisfies the request
        2. Lowest single-lane impact within that set
        3. Fewer actions
        4. Stable lane-id ordering

        Request-time lane counts are small, so an exact subset search is fine.
        """
        if required_free_mb <= 0:
            return []
        if not candidates:
            return []

        best_combo: tuple[int, ...] | None = None
        best_score: tuple[float, float, int, tuple[str, ...]] | None = None

        for size in range(1, len(candidates) + 1):
            for combo in combinations(range(len(candidates)), size):
                total_freed = sum(candidates[i][0] for i in combo)
                if total_freed + 1e-6 < required_free_mb:
                    continue
                max_single_freed = max(candidates[i][0] for i in combo)
                lane_ids = tuple(sorted(candidates[i][1].lane_id for i in combo))
                score = (total_freed, max_single_freed, size, lane_ids)
                if best_score is None or score < best_score:
                    best_score = score
                    best_combo = combo

        if best_combo is None:
            return []
        return [candidates[i] for i in best_combo]

    @staticmethod
    def _best_reclaim_plan_combined(
        candidates: list[tuple[float, CapacityPlanAction]],
        *,
        required_free_mb: float,
    ) -> list[tuple[float, CapacityPlanAction]]:
        """Find the least-destructive reclaim set from mixed sleep+stop candidates.

        Unlike _best_reclaim_plan, this handles candidates where the same lane
        may appear as both sleep and stop. Deduplicates per lane (picks sleep
        over stop when both are in the combo). Scoring penalizes stop actions
        to prefer sleep-heavy plans.
        """
        if required_free_mb <= 0 or not candidates:
            return []

        # Deduplicate: for each lane, only consider the combo entry that actually
        # appears. We filter combos that pick both sleep and stop for the same lane.
        best_combo: tuple[int, ...] | None = None
        best_score: tuple[int, float, float, int, tuple[str, ...]] | None = None

        for size in range(1, min(len(candidates) + 1, 6)):  # cap at 5 to avoid explosion
            for combo in combinations(range(len(candidates)), size):
                # Check for duplicate lanes (same lane as both sleep and stop)
                lane_ids_in_combo = [candidates[i][1].lane_id for i in combo]
                if len(lane_ids_in_combo) != len(set(lane_ids_in_combo)):
                    continue

                total_freed = sum(candidates[i][0] for i in combo)
                if total_freed + 1e-6 < required_free_mb:
                    continue

                stop_penalty = sum(
                    int((candidates[i][1].params or {}).get("_stop_penalty", 1))
                    for i in combo
                    if candidates[i][1].action == "stop"
                )
                max_single_freed = max(candidates[i][0] for i in combo)
                lane_ids = tuple(sorted(candidates[i][1].lane_id for i in combo))
                score = (stop_penalty, total_freed, max_single_freed, size, lane_ids)
                if best_score is None or score < best_score:
                    best_score = score
                    best_combo = combo

        if best_combo is None:
            return []
        return [candidates[i] for i in best_combo]

    @staticmethod
    def _pick_next_reclaim_action_from_plan(
        plan: list[tuple[float, CapacityPlanAction]],
        gpu_overlap_by_lane: Optional[dict[str, int]] = None,
    ) -> CapacityPlanAction:
        """Execute the best step inside the chosen low-damage reclaim plan first.

        Prefers actions with GPU overlap (frees memory where it's needed),
        then largest freed VRAM, then stable lane ordering.
        """
        overlap = gpu_overlap_by_lane or {}
        plan = sorted(
            plan,
            key=lambda item: (
                -overlap.get(item[1].lane_id, 0),
                -item[0],
                item[1].lane_id,
            ),
        )
        return plan[0][1]

    # ------------------------------------------------------------------
    # GPU utilization tuning (vLLM only)
    # ------------------------------------------------------------------

    # Minimum KV cache: 512 MB (below this, model can barely serve requests)
    KV_CACHE_MIN_MB = 512.0
    # Fleet KV rebalance interval (seconds)
    KV_CACHE_REBALANCE_INTERVAL_SECONDS = 1800  # 30 minutes
    # Dampening: only reconfigure if delta > 20% of current KV budget
    KV_CACHE_REBALANCE_DAMPENING = 0.20
    # Emergency threshold: bypass interval if sustained pressure this high
    KV_CACHE_EMERGENCY_THRESHOLD = 95.0
    KV_CACHE_EMERGENCY_MIN_READINGS = 5
    # Pressure history window (number of readings to keep)
    KV_PRESSURE_HISTORY_SIZE = 60  # ~30 min at 30s cycles

    def _record_kv_pressure_history(
        self,
        provider_id: int,
        lanes: List[LaneSchedulerSignals],
    ) -> None:
        """Record per-lane KV cache pressure every cycle (cheap, no actions)."""
        now = time.time()
        for lane in lanes:
            if lane.gpu_cache_usage_percent is None:
                continue
            if lane.runtime_state not in ("loaded", "running"):
                continue
            key = self._lane_key(provider_id, lane.lane_id)
            history = self._kv_cache_pressure_history.setdefault(key, [])
            history.append((now, lane.gpu_cache_usage_percent))
            # Trim old entries
            if len(history) > self.KV_PRESSURE_HISTORY_SIZE:
                self._kv_cache_pressure_history[key] = history[-self.KV_PRESSURE_HISTORY_SIZE :]

    def _avg_kv_pressure(self, provider_id: int, lane_id: str) -> float:
        """Return average KV cache pressure from history (0.0 if no history)."""
        key = self._lane_key(provider_id, lane_id)
        history = self._kv_cache_pressure_history.get(key, [])
        if not history:
            return 0.0
        return sum(pct for _, pct in history) / len(history)

    def _is_kv_emergency(self, provider_id: int, lane_id: str) -> bool:
        """Check if lane has sustained emergency-level KV pressure."""
        key = self._lane_key(provider_id, lane_id)
        history = self._kv_cache_pressure_history.get(key, [])
        if len(history) < self.KV_CACHE_EMERGENCY_MIN_READINGS:
            return False
        recent = history[-self.KV_CACHE_EMERGENCY_MIN_READINGS :]
        return all(pct >= self.KV_CACHE_EMERGENCY_THRESHOLD for _, pct in recent)

    def _compute_fleet_kv_allocation(
        self, provider_id: int, lanes: List[LaneSchedulerSignals]
    ) -> List[CapacityPlanAction]:
        """Fleet-level KV budget allocation across all vLLM lanes on a provider.

        Replaces per-lane reactive tuning. Runs every KV_CACHE_REBALANCE_INTERVAL_SECONDS
        (30 min) unless an emergency is detected. Each lane's KV budget is computed from
        the VRAM of the GPUs it actually occupies (TP size), not the whole worker's total.
        """
        now = time.time()

        # Check if any lane has an emergency (bypasses interval)
        has_emergency = any(self._is_kv_emergency(provider_id, lane.lane_id) for lane in lanes)
        if not has_emergency and (now - self._last_kv_rebalance_time) < self.KV_CACHE_REBALANCE_INTERVAL_SECONDS:
            return []

        try:
            profiles = self._facade.get_model_profiles(provider_id)
        except Exception:
            return []

        capacity = self._safe_get_capacity(provider_id)
        if capacity is None:
            return []

        # Determine per-GPU VRAM from runtime snapshot
        total_vram = float(capacity.total_vram_mb)
        snap = self._registry.peek_runtime_snapshot(provider_id) if self._registry else None
        devices_info = ((snap.get("runtime") or {}).get("devices") or {}) if snap else {}
        device_list = devices_info.get("devices") or []
        gpu_count = len(device_list) if isinstance(device_list, list) else 1
        per_gpu_vram = total_vram / max(gpu_count, 1)

        # Collect vLLM lanes with their profiles and per-lane GPU count
        vllm_lanes: list[tuple[LaneSchedulerSignals, ModelProfile, int]] = []
        for lane in lanes:
            if lane.runtime_state not in ("loaded", "running", "sleeping"):
                continue
            profile = profiles.get(lane.model_name)
            if profile is None:
                continue
            base = float(profile.estimate_base_residency_mb() or 0.0)
            if base <= 0:
                continue
            # Determine how many GPUs this lane occupies
            lane_gpu_count = 1
            if lane.tensor_parallel_size and int(lane.tensor_parallel_size) > 1:
                lane_gpu_count = int(lane.tensor_parallel_size)
            elif lane.gpu_devices:
                devs = [d.strip() for d in lane.gpu_devices.split(",") if d.strip().isdigit()]
                if devs:
                    lane_gpu_count = len(devs)
            vllm_lanes.append((lane, profile, lane_gpu_count))

        if not vllm_lanes:
            return []

        # Compute per-lane KV pool based on the GPUs each lane uses
        # Each lane's KV budget is: (lane_gpu_count * per_gpu_vram) - base_residency - safety_margin
        lane_kv_pools: list[float] = []
        for lane, profile, lane_gpu_count in vllm_lanes:
            lane_vram = per_gpu_vram * lane_gpu_count
            base = float(profile.estimate_base_residency_mb() or 0.0)
            safety_margin_mb = lane_vram * (1 - self.GPU_UTIL_MAX)
            lane_kv_pool = max(0.0, lane_vram - base - safety_margin_mb)
            lane_kv_pools.append(lane_kv_pool)

        actions: list[CapacityPlanAction] = []

        for i, (lane, profile, lane_gpu_count) in enumerate(vllm_lanes):
            # lane_kv_pools[i] is the lane's total KV pool across all its
            # GPUs; kv_cache_memory_bytes (like _current_lane_kv_mb below)
            # is per-rank — divide by lane_gpu_count or a TP>1 lane gets
            # its whole-lane pool reapplied on every GPU (~tp too much).
            kv_share = lane_kv_pools[i] / lane_gpu_count
            kv_share = max(kv_share, self.KV_CACHE_MIN_MB)

            # Determine current KV budget
            current_kv_mb = self._current_lane_kv_mb(profile, lane_gpu_count)
            if current_kv_mb <= 0:
                continue

            delta_pct = abs(kv_share - current_kv_mb) / current_kv_mb if current_kv_mb > 0 else 1.0

            # Dampening: skip if change is < 20% (avoid thrashing)
            if delta_pct < self.KV_CACHE_REBALANCE_DAMPENING:
                continue

            # Don't reconfigure lanes that don't need it:
            # - Low cache usage (< HIGH) means the lane has enough KV cache
            # - Healthy band (LOW..HIGH) with good TTFT means it's working fine
            # Only reconfigure when cache is consistently saturated (> HIGH)
            # or there's a KV emergency
            ttft = lane.ttft_p95_seconds or 0.0
            cache_pct = lane.gpu_cache_usage_percent or 0.0
            if not self._is_kv_emergency(provider_id, lane.lane_id):
                if cache_pct <= self.GPU_CACHE_HIGH and ttft < 2.0:
                    continue

            new_kv_str = self._format_bytes_human(int(kv_share * 1024 * 1024))
            demand_score = self._demand.get_score(lane.model_name)
            avg_pressure = self._avg_kv_pressure(provider_id, lane.lane_id)

            action = CapacityPlanAction(
                action="reconfigure_kv_cache",
                provider_id=provider_id,
                lane_id=lane.lane_id,
                model_name=lane.model_name,
                params={
                    "updates": {
                        "vllm_config": {
                            "kv_cache_memory_bytes": new_kv_str,
                        }
                    }
                },
                reason=(
                    f"Fleet KV rebalance: {current_kv_mb:.0f}MB → {kv_share:.0f}MB "
                    f"(demand={demand_score:.2f}, avg_pressure={avg_pressure:.1f}%, "
                    f"delta={delta_pct:.0%})"
                ),
            )

            # Skip lanes that already have a deferred reconfig pending (avoid duplicates)
            key = self._lane_key(provider_id, lane.lane_id)
            if key in self._deferred_kv_reconfigs:
                # Update the deferred action with the latest allocation
                self._deferred_kv_reconfigs[key] = action
                continue

            # Never reconfigure a lane with active requests — defer instead
            if lane.active_requests > 0 or lane.queue_waiting > 0:
                self._deferred_kv_reconfigs[key] = action
                logger.info(
                    "Deferring KV reconfig for busy lane %s (active=%d, queue=%.1f)",
                    lane.lane_id,
                    lane.active_requests,
                    lane.queue_waiting,
                )
                continue

            # Skip sleeping lanes — leave them as-is
            if lane.runtime_state == "sleeping":
                continue

            actions.append(action)

        if actions or has_emergency:
            self._last_kv_rebalance_time = now

        return actions

    def _current_lane_kv_mb(self, profile: ModelProfile, tp: int = 1) -> float:
        """KV cache budget in MB for an active lane — delegates to the shared estimation chain."""
        return self._estimate_kv_mb(profile, tp)

    def _flush_deferred_kv_reconfigs(
        self, provider_id: int, lanes: List[LaneSchedulerSignals]
    ) -> List[CapacityPlanAction]:
        """Execute deferred KV reconfigs for lanes that have gone idle."""
        actions = []
        active_lanes = {lane.lane_id: lane for lane in lanes}

        keys_to_flush = [key for key in list(self._deferred_kv_reconfigs) if key[0] == provider_id]
        for key in keys_to_flush:
            lane = active_lanes.get(key[1])
            if lane is None:
                # Lane no longer exists — discard deferred action
                del self._deferred_kv_reconfigs[key]
                continue
            if lane.active_requests > 0 or lane.queue_waiting > 0:
                continue  # Still busy, keep deferred
            if lane.runtime_state == "sleeping":
                del self._deferred_kv_reconfigs[key]
                continue  # Don't reconfigure sleeping lanes

            action = self._deferred_kv_reconfigs.pop(key)
            actions.append(action)
            logger.info(
                "Flushing deferred KV reconfig for now-idle lane %s",
                lane.lane_id,
            )

        return actions

    # ------------------------------------------------------------------
    # VRAM budget validation
    # ------------------------------------------------------------------

    def _provider_is_metal(self, provider_id: Optional[int]) -> bool:
        """True when this provider's devices report the Metal backend.

        Metal/MLX providers run on unified memory: the "device" VRAM figure is
        a wired-memory budget of the host RAM, and their host memory is
        reported with a different source than /proc/meminfo — both of which
        the capacity gates below key off.
        """
        if provider_id is None or self._registry is None:
            return False
        snap = self._registry.peek_runtime_snapshot(provider_id)
        if not snap:
            return False
        runtime = snap.get("runtime")
        devices = runtime.get("devices") if isinstance(runtime, dict) else None
        return isinstance(devices, dict) and devices.get("mode") == "metal"

    @staticmethod
    def _load_requires_calibration(profile: Optional[ModelProfile]) -> bool:
        """True unless the profile is a calibration."""
        return profile is None or profile.residency_source != "calibrated"

    def _passes_minimum_load_feasibility(
        self,
        model_name: str,
        profile: Optional[ModelProfile],
        capacity,
        kv_cache_bytes_str: Optional[str] = None,
        provider_id: Optional[int] = None,
    ) -> bool:
        """Quick gate before emitting a planner-initiated load action.

        Refuses outright when the model has never been calibrated on this
        node, and a missing profile too — see
        _load_requires_calibration. Past that gate, base_residency comes
        from the profile itself, never guessed at from the model's name.

        Checks base_residency + KV cache ≤ available_vram (with safety
        margin). For TP > 1 models, also checks per-GPU feasibility from
        runtime snapshot device info, since total free VRAM can be
        misleading on heterogeneous or unevenly loaded multi-GPU nodes
        (e.g. 20 GB total free but split 18+2).
        """
        if capacity is None:
            return False
        available_mb = float(getattr(capacity, "available_vram_mb", 0) or 0)
        # Subtract VRAM reserved by in-flight operations
        if provider_id is not None:
            available_mb -= self.get_pending_vram_mb(provider_id)
        if available_mb <= 0:
            return False

        if self._load_requires_calibration(profile):
            logger.info(
                "Feasibility FAILED for %s: never calibrated on worker=%s — calibrate it before loading",
                model_name,
                provider_id,
            )
            return False

        if provider_id is not None and not self._fits_host_ram(provider_id, model_name, profile):
            return False

        # profile is guaranteed non-None here: _load_requires_calibration
        # above already rejects a missing profile on every provider.
        base_mb = profile.estimate_base_residency_mb()
        if base_mb is None:
            # Defensive: a profile can pass the gate above yet still have
            # no usable size (base_residency_mb, disk_size_bytes and the
            # name heuristic all unset) — not a case to guess from the name.
            logger.info(
                "Feasibility FAILED for %s: no usable size data on " "worker=%s to estimate from",
                model_name,
                provider_id,
            )
            return False

        is_calibrated = profile is not None and profile.residency_source == "calibrated"

        if is_calibrated:
            # Use the realistic loaded footprint — min(base_residency, observed
            # loaded_vram) via _estimate_model_loaded_vram. base_residency alone is
            # the inflated calibration full-GPU reservation; using it here rejects
            # placements that _pick_cold_load_placement already approved (which uses
            # the same realistic figure), so the planner loops forever logging
            # "placement=feasible" while this gate silently fails the load.
            minimum_needed = self._estimate_model_loaded_vram(profile)
            kv_mb = 0.0
            # Preserve actual TP for per-GPU check (even split, no RANK0 inflation).
            tp = 1
            if profile is not None and profile.tensor_parallel_size and int(profile.tensor_parallel_size) > 1:
                tp = int(profile.tensor_parallel_size)
            # Don't propose a load when not even the smallest calibrated KV pair
            # fits the estimated per-GPU KV headroom — spawning it would only
            # yield a doomed vLLM start (the budget can't serve one request at
            # any calibrated context). Better to defer until VRAM frees up.
            #
            # The same check also enforces the context floor: pairs below
            # _min_context_tokens are not counted as viable, so a node with
            # room for a narrow lane but not a useful one defers instead of
            # placing the lane that would drag the model's advertised window
            # down cluster-wide.
            if profile is not None and profile.residency_source == "calibrated":
                pairs = self._parse_kv_max_model_len_pairs(profile)
                min_context = self._min_context_tokens(profile)
                viable = [pkv for pkv, pmml in pairs if pmml and pmml >= max(1, min_context)]
                if viable:
                    avail_kv = self._estimate_available_for_kv_mb(profile, capacity, provider_id, tp)
                    if avail_kv is not None and avail_kv < min(viable):
                        logger.info(
                            "Feasibility FAILED for %s: smallest calibrated KV pair serving >=%d "
                            "context tokens needs %.0fMB > available-for-KV %.0fMB/GPU — not spawning",
                            model_name,
                            max(1, min_context),
                            min(viable),
                            avail_kv,
                        )
                        return False
                elif min_context > 0 and pairs:
                    # No calibrated point on this node reaches the floor at any
                    # KV size. Nothing will free up that changes it, so say so
                    # once per cycle and leave the model alone here.
                    logger.info(
                        "Feasibility FAILED for %s: no calibrated KV point serves the required "
                        "minimum of %d context tokens (widest is %d) — not spawning. Lower "
                        "min_context_fraction for this model in the worker's config.yml "
                        "(logos.capabilities_models) to allow it",
                        model_name,
                        min_context,
                        max((pmml for _pkv, pmml in pairs), default=0),
                    )
                    return False
        else:
            # Determine TP size for this model first — the KV estimate below
            # needs it to shard a whole-model kv_per_token_bytes figure down
            # to the per-rank budget vLLM's --kv-cache-memory-bytes expects.
            tp = 1
            if profile is not None and profile.tensor_parallel_size and int(profile.tensor_parallel_size) > 1:
                tp = int(profile.tensor_parallel_size)
            elif provider_id is not None and base_mb is not None:
                inferred = self._infer_tensor_parallel(profile, capacity, provider_id) if profile else None
                if inferred and inferred > 1:
                    tp = inferred

            if kv_cache_bytes_str:
                kv_mb = self._parse_kv_cache_to_mb(kv_cache_bytes_str)
            elif profile is not None:
                kv_mb = self._estimate_kv_mb(profile, tp)
            else:
                kv_mb = base_mb * self.KV_CACHE_HEADROOM_RATIO

            # kv_mb above is a PER-RANK budget (vLLM applies it on each of
            # the tp GPUs); multiply by tp to get the whole-lane total that
            # is comparable to available_mb (summed across the node's GPUs).
            kv_total_mb = kv_mb * tp

            # Apply estimation slack to the disk → memory size estimate so
            # the gate matches what _estimate_model_loaded_vram returns.
            minimum_needed = (base_mb + kv_total_mb) * self.ESTIMATION_SLACK_RATIO

            if tp > 1:
                # Add TP overhead: NCCL buffers, duplicated embedding/output layers
                minimum_needed *= 1.0 + self.TP_OVERHEAD_RATIO

        # Total VRAM check
        feasible = available_mb >= minimum_needed * self.VRAM_SAFETY_MARGIN
        if not feasible:
            logger.info(
                "Feasibility FAILED for %s: need %.0fMB%s × %.2f margin, have %.0fMB",
                model_name,
                minimum_needed,
                (
                    " (calibrated, KV+TP included)"
                    if is_calibrated
                    else f" (base={base_mb:.0f}MB + kv={kv_total_mb:.0f}MB)"
                ),
                self.VRAM_SAFETY_MARGIN,
                available_mb,
            )
            return False

        # Per-GPU feasibility (TP≥1). Aggregate free can look fine while every
        # card is below the cold-start free need (footprint + GMU reservation).
        # Must match _ensure_request_capacity and _pick_cold_load_placement.
        if provider_id is not None:
            per_gpu_ok = self._check_per_gpu_feasibility(
                provider_id,
                minimum_needed,
                tp,
                model_name,
                profile=profile,
            )
            if not per_gpu_ok:
                return False

        return True

    def _check_per_gpu_feasibility(
        self,
        provider_id: int,
        total_needed_mb: float,
        tp: int,
        model_name: str,
        profile: Optional["ModelProfile"] = None,
    ) -> bool:
        """Check if a model fits on tp individual GPUs given per-GPU free VRAM.

        Total free VRAM can be misleading for multi-GPU systems. A 2×16GB system
        with 18GB+2GB free shows 20GB total free, but a TP=2 model needing
        10GB/GPU would fail on GPU1. TP=1 uses the same gate so a cold start
        cannot land on residual free that is below vLLM's startup GMU check.

        Delegates to ``_gpus_can_admit_cold_load`` so unit tests and the
        placement picker share one physical free-memory rule.
        """
        ok = self._gpus_can_admit_cold_load(
            provider_id,
            profile,
            total_needed_mb,
            tp=tp,
            model_name=model_name,
        )
        if not ok:
            gmu = self._startup_gmu_for_model(provider_id, model_name, profile)
            logger.info(
                "Per-GPU feasibility FAILED for %s (TP=%d): no GPU set clears "
                "cold-start free need (footprint=%.0fMB, startup_gmu=%s)",
                model_name,
                tp,
                total_needed_mb,
                f"{gmu:.2f}" if gmu is not None else "unknown",
            )
        return ok

    def _validate_vram_budget(self, actions: List[CapacityPlanAction]) -> List[CapacityPlanAction]:
        """Filter out actions that would exceed available VRAM or host RAM.

        For load/wake actions, checks estimated VRAM against available capacity
        with a safety margin. Tracks cumulative consumption per provider,
        including VRAM freed by sleep/stop actions in the same batch and
        VRAM reserved by in-flight operations.
        """
        # Reserved lanes cannot contribute memory to a load plan.
        actions = [
            action
            for action in actions
            if action.action not in {"sleep_l1", "sleep_l2", "stop", "reconfigure_kv_cache"}
            or benchmark_reservations.owner(action.provider_id, action.model_name) is None
        ]
        # Pre-pass: drop load actions in load-failure cooldown AND any reclaim
        # actions paired with them. Without this the planner sleeps/stops a
        # victim to make room for a load that the cooldown will refuse —
        # eviction-only churn with no benefit. Paired reclaims are identified
        # by the convention that reclaim-action reason strings contain the
        # target's model_name (e.g. "Evicted for {model} load (...)");
        # idle/drain sleeps don't reference a model name, so they're not
        # affected.
        cooldowned_targets: set[tuple[int, str]] = set()
        for action in actions:
            if action.action == "load" and self._lane_is_in_load_failure_cooldown(action.provider_id, action.lane_id):
                cooldowned_targets.add((action.provider_id, action.model_name))

        if cooldowned_targets:
            kept_actions: List[CapacityPlanAction] = []
            for action in actions:
                if (action.action == "load") and (
                    action.provider_id,
                    action.model_name,
                ) in cooldowned_targets:
                    logger.debug(
                        "Dropping load of %s on worker=%s: lane %s in load-failure cooldown",
                        action.model_name,
                        self._facade.get_provider_name(action.provider_id) or action.provider_id,
                        action.lane_id,
                    )
                    continue
                if action.action in ("sleep_l1", "sleep_l2", "stop") and action.reason:
                    paired = any(
                        action.provider_id == pid and mname in action.reason for pid, mname in cooldowned_targets
                    )
                    if paired:
                        logger.debug(
                            "Dropping paired reclaim %s on worker=%s lane=%s: target in load-failure cooldown (%s)",
                            action.action,
                            self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            action.lane_id,
                            action.reason,
                        )
                        continue
                kept_actions.append(action)
            actions = kept_actions

        cumulative_host: dict[int, float] = {}
        validated_ids: set[int] = set()
        cumulative_vram: dict[int, float] = {}
        # Working per-GPU free after known same-batch eviction credits and after
        # debits from accepted load/wake actions. Starts from physical free
        # minus in-flight ledger commitments.
        working_free: dict[int, dict[int, float]] = {}

        def _ensure_working(pid: int) -> Optional[dict[int, float]]:
            if pid in working_free:
                return working_free[pid] or None
            # _get_per_gpu_free already subtracts in-flight ledger reservations —
            # copy once; do not apply get_gpu_effective_available_mb again.
            raw = self._get_per_gpu_free(pid)
            if not raw:
                working_free[pid] = {}
                return None
            working_free[pid] = dict(raw)
            return working_free[pid]

        # Process sleep/stop first (they free VRAM)
        free_actions = [a for a in actions if a.action in ("sleep_l1", "sleep_l2", "stop")]
        consume_actions = [a for a in actions if a.action in ("wake", "load")]
        other_actions = [a for a in actions if a.action not in ("sleep_l1", "sleep_l2", "stop", "wake", "load")]

        # An eviction paired with a load is provisional. No other action may
        # spend its credit until the target passes both host and VRAM checks.
        paired: dict[tuple[int, str], list[CapacityPlanAction]] = {}
        validated_ids.update(id(action) for action in other_actions)

        def credit_vram(victim: CapacityPlanAction, free_map: dict[int, float] | None) -> float:
            pid = victim.provider_id
            profile = self._safe_get_profiles(pid).get(victim.model_name)
            freed = self._estimate_freed_vram(victim, profile)
            if freed <= 0:
                return 0.0
            # Unknown placement contributes only to the aggregate.
            if free_map is not None:
                gpu_ids = self._parse_gpu_device_ids(self._lane_gpu_devices_str(pid, victim.lane_id))
                for gpu_id in gpu_ids or ():
                    free_map[gpu_id] = free_map.get(gpu_id, 0.0) + freed / len(gpu_ids)
            return freed

        for action in free_actions:
            pid = action.provider_id
            if action.reclaim_for_lane:
                paired.setdefault((pid, action.reclaim_for_lane), []).append(action)
                continue
            validated_ids.add(id(action))
            freed = credit_vram(action, _ensure_working(pid))
            cumulative_vram[pid] = cumulative_vram.get(pid, 0.0) - freed

        for action in consume_actions:
            provider_id = action.provider_id
            profile = self._safe_get_profiles(provider_id).get(action.model_name)
            host_mb = self._load_host_ram_mb(action, profile) if action.action == "load" else 0.0
            total_host = cumulative_host.get(provider_id, 0.0) + host_mb
            if (
                host_mb > 0
                and not self._check_host_ram_headroom_for_cold_load(provider_id, action.model_name, total_host)[0]
            ):
                continue

            victims = paired.get((provider_id, action.lane_id), []) if action.action == "load" else []
            free_map = _ensure_working(provider_id)
            if victims and free_map is not None:
                free_map = free_map.copy()
            freed = sum(credit_vram(victim, free_map) for victim in victims)
            try:
                capacity = self._facade.get_capacity_info(provider_id)
                available = (
                    float(capacity.available_vram_mb)
                    + freed
                    - cumulative_vram.get(provider_id, 0.0)
                    - self.get_pending_vram_mb(provider_id)
                )
            except Exception:
                logger.debug(
                    "Cannot check VRAM for worker=%s, rejecting %s",
                    self._facade.get_provider_name(provider_id) or provider_id,
                    action.action,
                )
                continue

            estimated_vram = self._estimate_action_vram(action, profile, capacity)

            if available < estimated_vram * self.VRAM_SAFETY_MARGIN:
                logger.warning(
                    "VRAM budget check failed for %s on %s: available=%.0fMB, " "estimated=%.0fMB (with margin=%.0fMB)",
                    action.action,
                    action.model_name,
                    available,
                    estimated_vram,
                    estimated_vram * self.VRAM_SAFETY_MARGIN,
                )
                continue

            tp = self._profile_tp(profile)
            params = action.params if isinstance(action.params, dict) else {}
            pinned = self._parse_gpu_device_ids(params.get("gpu_devices") if params else None)
            required_gpus: Optional[tuple[int, ...]] = pinned if pinned else None
            if action.restore and required_gpus:
                # The saved selector is the width of the lane being restored. A
                # newer calibration may describe a different parallel topology.
                tp = len(required_gpus)

            if free_map is not None:
                if action.action == "load":
                    selected = self._select_cold_load_gpus(
                        provider_id,
                        profile,
                        estimated_vram,
                        tp=tp,
                        per_gpu_free=free_map,
                        required_gpus=required_gpus,
                        model_name=action.model_name,
                    )
                    if selected is None and action.restore and required_gpus:
                        alternate = self._restore_gpu_candidates(action, required_gpus, free_map)
                        selected = self._select_cold_load_gpus(
                            provider_id,
                            profile,
                            estimated_vram,
                            tp=tp,
                            per_gpu_free=alternate,
                            model_name=action.model_name,
                        )
                    if selected is None:
                        gmu = self._startup_gmu_for_model(provider_id, action.model_name, profile)
                        logger.warning(
                            "VRAM budget check failed for load on %s: no GPU set clears "
                            "cold-start free need (footprint=%.0fMB, startup_gmu=%s, pinned=%s)",
                            action.model_name,
                            estimated_vram,
                            f"{gmu:.2f}" if gmu is not None else "unknown",
                            list(required_gpus) if required_gpus else None,
                        )
                        continue
                    # Communicate auto-chosen placement so later accounting and the
                    # worker share one concrete set. Pinned sets stay unchanged.
                    if selected != required_gpus:
                        if action.params is None:
                            action.params = {}
                        if isinstance(action.params, dict):
                            action.params["gpu_devices"] = ",".join(str(g) for g in selected)
                    # Conservatively reserve cold-start free headroom
                    # (max footprint, gmu×total) until live telemetry updates
                    # working free. With an explicit KV pin this matches the
                    # EngineCore request_memory startup check, not a long-lived
                    # GMU allocator lock — batch peers must still see the debit.
                    per_gpu_total = self._get_per_gpu_total(provider_id) or {}
                    footprint_per_gpu = float(estimated_vram) / float(len(selected))
                    for gpu_id in selected:
                        debit = self._cold_start_per_gpu_need_mb(
                            footprint_per_gpu,
                            per_gpu_total.get(gpu_id, 0.0),
                            profile,
                            provider_id=provider_id,
                            model_name=action.model_name,
                        )
                        free_map[gpu_id] = float(free_map.get(gpu_id, 0.0)) - debit
                else:
                    # Wake: no GMU threshold, but the wake footprint still consumes
                    # VRAM on the lane's GPUs (or the pinned set when provided).
                    wake_gpus = required_gpus
                    if wake_gpus is None:
                        wake_gpus = self._parse_gpu_device_ids(self._lane_gpu_devices_str(provider_id, action.lane_id))
                    if wake_gpus:
                        if any(gpu_id not in free_map for gpu_id in wake_gpus):
                            logger.warning(
                                "VRAM budget check failed for wake on %s: target GPUs %s " "unavailable in free map",
                                action.model_name,
                                list(wake_gpus),
                            )
                            continue
                        per_gpu_cost = float(estimated_vram) / float(len(wake_gpus))
                        if any(free_map[gpu_id] < per_gpu_cost for gpu_id in wake_gpus):
                            logger.warning(
                                "VRAM budget check failed for wake on %s: insufficient "
                                "free on GPUs %s for footprint=%.0fMB",
                                action.model_name,
                                list(wake_gpus),
                                estimated_vram,
                            )
                            continue
                        for gpu_id in wake_gpus:
                            free_map[gpu_id] = float(free_map.get(gpu_id, 0.0)) - per_gpu_cost

            logger.info(
                "VRAM budget OK for %s on worker=%s: available=%.0fMB estimated=%.0fMB (margin=%.0fMB) cumulative=%.0fMB",  # noqa: E501
                action.model_name,
                self._facade.get_provider_name(provider_id) or provider_id,
                available,
                estimated_vram,
                estimated_vram * self.VRAM_SAFETY_MARGIN,
                cumulative_vram.get(provider_id, 0.0),
            )

            cumulative_host[provider_id] = total_host
            cumulative_vram[provider_id] = cumulative_vram.get(provider_id, 0.0) + estimated_vram - freed
            if free_map is not None:
                working_free[provider_id] = free_map
            validated_ids.update(id(victim) for victim in victims)
            validated_ids.add(id(action))

        return [action for action in actions if id(action) in validated_ids]

    def _planner_lane_id(self, model_name: str, replica_index: int = 1) -> str:
        """Planner-owned lane id for one replica of a model.

        Replica 1 keeps the historical id (``planner-<sanitized>``) so lanes
        placed before per-model replica counts existed stay addressable
        unchanged. Replicas from two on append ``-<index>`` — the worker keys
        lanes by lane id only, so a second copy of the same model needs an id
        the worker does not hold yet.
        """
        sanitized = model_name.replace("/", "_").replace(":", "_").replace(" ", "_")
        base = f"planner-{sanitized}"
        if replica_index <= 1:
            return base
        return f"{base}-{replica_index}"

    def _model_cold_load_blocked_reason(
        self,
        provider_id: int,
        model_name: str,
        lanes: List[LaneSchedulerSignals],
    ) -> Optional[str]:
        """Why a new cold load of ``model_name`` must back off on this worker.

        Returns a reason string, or ``None`` when a cold load may proceed.

        A replica load the worker accepted can still fail afterwards: the
        lane lands in ``error`` — or the confirmation times out with the lane
        stuck — and it keeps holding its lane id for as long as it exists.
        Left unchecked, ``_next_lane_id_for_model`` skips that id and answers
        with the next free suffix, and the per-lane load-failure cooldown
        never covers the new id — so sustained demand would allocate a fresh
        errored lane every cycle. Back off while any lane of the model is in
        error state or load-failure cooldown, or the replica-1 id is cooling
        down after its lane already left the worker.
        """
        if self._lane_is_in_load_failure_cooldown(provider_id, self._planner_lane_id(model_name)):
            return "replica lane in load-failure cooldown"
        failed = self._load_failed_ids()
        for lane in lanes:
            if lane.model_name != model_name:
                continue
            if lane.runtime_state == "error":
                return f"lane {lane.lane_id} is in error state"
            if (provider_id, lane.lane_id) in failed:
                # Follows the lane, not the cooldown timer: a load that timed
                # out in starting keeps its id and must keep blocking until it
                # serves again or leaves the worker.
                return f"lane {lane.lane_id} failed to load and is not serving"
        for lane in lanes:
            if lane.model_name == model_name and self._lane_is_in_load_failure_cooldown(provider_id, lane.lane_id):
                return f"lane {lane.lane_id} is in load-failure cooldown"
        return None

    def _next_lane_id_for_model(
        self,
        provider_id: int,
        model_name: str,
        lanes: Optional[List[LaneSchedulerSignals]] = None,
        reserved_ids: Optional[set[str]] = None,
    ) -> str:
        """The lowest replica lane id no lane on the worker holds.

        Every lane id the provider currently reports — in any runtime state,
        an errored or stopping lane still holds its id on the worker, and in
        *any model* — is off limits; the worker keys lanes by id alone and
        refuses ``add_lane`` for an existing id. The reservation is
        worker-wide rather than per-model because the replica suffix scheme
        is not unique across models: ``planner-foo-2`` is both replica 2 of
        ``foo`` and replica 1 of ``foo-2``, so a worker hosting one form
        must not be handed a load for the other under the same id.
        ``reserved_ids`` extends the reservation to ids claimed by loads
        planned earlier in the same planning cycle — the reported snapshot
        does not show those lanes yet, so without them two loads in one
        batch would be handed the same id. With nothing held, replica 1's
        id wins so a first load lands exactly where it always did.
        """
        if lanes is None:
            lanes = self._safe_get_lanes(provider_id)
        taken = {lane.lane_id for lane in lanes}
        if reserved_ids:
            taken |= reserved_ids
        if self._planner_lane_id(model_name) not in taken:
            return self._planner_lane_id(model_name)
        index = 2
        while self._planner_lane_id(model_name, index) in taken:
            index += 1
        return self._planner_lane_id(model_name, index)

    # ------------------------------------------------------------------
    # Provider-wide in-flight lane-id reservation
    #
    # Every load path — the manual "Load lane", the planner cycle, and the
    # request-time cold load — allocates lane ids from the same report, and
    # the replica suffix scheme is not unique across models (replica 2 of
    # "foo" and replica 1 of "foo-2" both want "planner-foo-2"). The
    # reservation below is the shared answer: a load claims the id it is
    # about to take, other loads allocate around the claim, and the claim is
    # released when the load completes.
    # ------------------------------------------------------------------

    def _inflight_load_owners(self, provider_id: int) -> dict[str, tuple[str, "asyncio.Task | None"]]:
        """The provider's lane_id -> (model, claiming task) map, created on
        demand so harness planners that skip __init__ work unchanged."""
        owners = self.__dict__.get("_inflight_load_lane_ids")
        if owners is None:
            owners = self._inflight_load_lane_ids = {}
        return owners.setdefault(provider_id, {})

    def _claimed_load_lane_ids(self, provider_id: int) -> set[str]:
        """Lane ids claimed by loads still in flight on this provider.

        Stale entries (claiming task gone) do not count: they no longer gate
        a dispatch, so letting them pin an id would only push future loads
        onto ever higher suffixes.
        """
        return {
            lane_id
            for lane_id, (_model, owner) in self._inflight_load_owners(provider_id).items()
            if owner is None or not owner.done()
        }

    def _inflight_load_models(self, provider_id: int) -> dict[str, str]:
        """lane_id -> model for the loads in flight on this provider (live claims only)."""
        return {
            lane_id: model
            for lane_id, (model, owner) in self._inflight_load_owners(provider_id).items()
            if owner is None or not owner.done()
        }

    def _claim_load_lane_id(self, provider_id: int, lane_id: str, model_name: str) -> bool:
        """Claim a lane id for an in-flight load.

        Check-and-set with no await in between, so it is atomic on the event
        loop: no other load can take the id between the reader's snapshot and
        the claim. The claiming task may claim the same id again (the manual
        path claims at pick time and the execution path re-claims at dispatch
        time); a claim held by a live task elsewhere fails, which is the
        collision signal.
        """
        owners = self._inflight_load_owners(provider_id)
        task = asyncio.current_task()
        entry = owners.get(lane_id)
        if entry is not None:
            _model, owner = entry
            if owner is not None and owner is not task and not owner.done():
                return False
        owners[lane_id] = (model_name, task)
        return True

    def _release_load_lane_id(self, provider_id: int, lane_id: str) -> None:
        """Give up a claimed lane id.

        Owner-checked, so a release by someone else — or a second release of
        a claim already gone — is a no-op.
        """
        owners = self._inflight_load_owners(provider_id)
        entry = owners.get(lane_id)
        if entry is None:
            return
        task = asyncio.current_task()
        _model, owner = entry
        if owner is not None and owner is not task:
            return
        owners.pop(lane_id, None)

    def manual_load_rejection_reason(
        self,
        provider_id: int,
        model_name: Optional[str] = None,
    ) -> Optional[str]:
        """Why a manual load must not be attempted now, or None if it may run.

        The message is meant for the operator who clicked "Load lane", so the
        API layer calls this before it accepts the request: the load itself runs
        as a background task, and a refusal raised in there has nobody left to
        report to.

        Passing ``model_name`` also rejects a model never calibrated here
        (see _load_requires_calibration); omit it to skip that check.
        """
        if not self._is_plannable(provider_id):
            if self._registry is not None and self._registry.is_calibrating(provider_id):
                return "Provider is calibrating; its VRAM is reserved for the calibration probes."
            return "Provider has not reported its lanes yet; try again once it has connected."
        if self._safe_get_capacity(provider_id) is None:
            # Without a snapshot the executor falls back to an unconditional VRAM
            # reservation, i.e. it would place the lane without checking whether
            # it fits. Request-time cold loads bail out here for the same reason.
            return "No capacity information for this provider yet; its free VRAM is unknown."
        if model_name is not None:
            profile = self._safe_get_profiles(provider_id).get(model_name)
            if self._load_requires_calibration(profile):
                return (
                    f"Model {model_name!r} has never been calibrated on this " "provider; calibrate it before loading."
                )
        return None

    def manual_lane_default(self, provider_id: int, model_name: str) -> dict[str, Any]:
        """Preview the same sizing path as a manual load without a KV override."""
        capacity = self._safe_get_capacity(provider_id)
        if capacity is None:
            return {}
        profile = self._safe_get_profiles(provider_id).get(model_name)
        params = self._build_load_params(model_name, "", profile, capacity, provider_id, preview=True)
        return params.get("vllm_config", {})

    def manual_kv_context(self, provider_id: int, model_name: str, kv_cache_mib: int) -> Optional[int]:
        """Use a real calibrated point, never interpolate a deployment setting."""
        profile = self._safe_get_profiles(provider_id).get(model_name)
        if (
            profile is None
            or profile.engine != "vllm"
            or profile.residency_source != "calibrated"
            or profile.calibration_stale
            or profile.calibration_unsupported
        ):
            return None
        floor = self._min_context_tokens(profile)
        return max(
            (ctx for kv, ctx in self._parse_kv_max_model_len_pairs(profile) if kv == kv_cache_mib and ctx >= floor),
            default=None,
        )

    async def load_lane_manually(
        self, provider_id: int, model_name: str, *, kv_cache_mib: Optional[int] = None
    ) -> bool:
        """The endpoint-facing wrapper: releases the admission marker when the
        attempt settles, whatever its outcome, so a retry is admitted again.
        The marker is what a second click for the same model meets while this
        runs (see manual_load_admission_rejection).
        """
        try:
            options = {} if kv_cache_mib is None else {"kv_cache_mib": kv_cache_mib}
            return await self._load_lane_manually(provider_id, model_name, **options)
        finally:
            self._release_manual_load_admission(provider_id, model_name)

    async def _load_lane_manually(
        self, provider_id: int, model_name: str, *, kv_cache_mib: Optional[int] = None
    ) -> bool:
        """Operator-initiated load ("Load lane" in the statistics UI).

        Runs on the planner's own execution path rather than dispatching
        ``add_lane`` directly, because everything that path does around the
        command matters just as much for a manual load:

        * the profile lookup — a bare ``{"model": ...}`` makes the worker build
          a LaneConfig with ``vllm=False`` and default context/KV, starting a
          vLLM-calibrated model on the wrong backend;
        * the VRAM reservation, so a concurrent planner load does not hand out
          the same memory twice;
        * the configured additive-load mode (``add_lane`` vs a full
          ``apply_lanes`` reconcile);
        * ``update_desired_lane_add``, without which the registry's desired set
          never learns about the lane and the next ``apply_lanes`` removes it
          again.

        Returns False without acting when the provider is not in a state where a
        lane may be placed — while it is calibrating, since the worker has freed
        its VRAM for the probes and a lane would take the memory they need, or
        with no capacity snapshot to check the lane against. A caller that can
        still answer its client should ask `manual_load_rejection_reason` first
        and report what it says; this re-checks anyway, because the snapshot can
        go away between that call and this one.

        A model may hold more than one lane on a worker, so two copies of an
        8B model can share a node's VRAM for extra parallelism. A manual load
        adds one such lane with no count to enforce — the plannability and
        capacity-snapshot checks above are the gate, and the worker's own
        VRAM is the final word.

        The lane id it takes is the next free replica id: replica 1's id
        while that is free, the lowest unused index once it is — the same
        rule the planner's demand path uses. Off limits are the ids the
        worker reports *and* the ids other loads already claim: the replica
        suffix scheme is not unique across models (``planner-foo-2`` is
        replica 2 of ``foo`` and replica 1 of ``foo-2``), so two concurrent
        loads for different models can derive the same id from the same
        report. The pick is claimed against the provider-wide in-flight
        reservation before the first await, so the second of them takes the
        next suffix instead of dispatching over the lane the first is
        bringing up. A second click for the same model is a no-op while the
        first load is still in flight — its lane is not in the report yet,
        and handing out the next suffix would place a second copy of the
        very model the operator is already waiting for.

        Serialized on the per-lane lock, like every other path that loads or
        unloads a lane. The API answers 202 and leaves this running in the
        background, so everything is re-read under the lock: a load takes
        minutes, and the provider state this was admitted on is long stale
        by the time the lock is free. If the claimed id turned out to hold a
        lane of the same model after all (the report lagged the runtime),
        the load is a no-op; if another model's load holds it, the load
        takes the next suffix instead of giving up.
        """
        rejection = self.manual_load_rejection_reason(provider_id, model_name)
        if rejection is not None:
            logger.warning("Refusing manual load of %s on worker=%s: %s", model_name, provider_id, rejection)
            # Normally the endpoint already answered 409 with this text before
            # creating the task; record it anyway so a race between the two
            # checks leaves the UI with a failure, not a hanging "Loading".
            self.record_manual_load_outcome(provider_id, model_name, "failed", reason=rejection)
            return False

        # A load of this model already in flight on this worker. The
        # endpoint's admission check answers this case 409 before any task
        # exists, so what reaches this backstop is the planner starting the
        # same model between the admission and now. Its lane is not in the
        # report yet, so the pick below would hand out the next free suffix
        # and place a second copy of the very model the operator is already
        # waiting for.
        in_flight = self._inflight_load_models(provider_id)
        same_model_lane = next(
            (lane_id for lane_id, model in in_flight.items() if model.lower() == model_name.lower()), None
        )
        if same_model_lane is not None:
            # Ride the in-flight load's lane: it owns the outcome, and the
            # executor settles the "running" entry for whatever load of this
            # model that lane is bringing up — a planner failure included,
            # which otherwise never reached the operator's poll. Re-asserting
            # the entry over an identical one (a manual first copy) changes
            # nothing the UI sees; over a stale terminal it restarts the
            # waiting note the new click belongs to.
            logger.info(
                "Manual load of %s on worker=%s is a no-op: a load of the model is already in flight",
                model_name,
                provider_id,
            )
            self.record_manual_load_outcome(provider_id, model_name, "running", lane_id=same_model_lane)
            return False

        excluded: set[str] = set()
        lane_id = ""
        try:
            for _attempt in range(3):
                # Pick against the reported lanes and the ids in-flight loads
                # already claim, then claim the result — no await in between,
                # so the pick-then-claim is atomic on the event loop.
                lane_id = self._next_lane_id_for_model(
                    provider_id,
                    model_name,
                    None,
                    reserved_ids=self._claimed_load_lane_ids(provider_id) | excluded,
                )
                if not self._claim_load_lane_id(provider_id, lane_id, model_name):
                    # Lost a claim race: re-read the reservation and pick again.
                    continue
                async with self._lane_lock(provider_id, lane_id):
                    # Everything below is re-read under the lock: a load takes
                    # minutes, so the provider state this was admitted on is
                    # long stale by the time the lock is free.
                    if self._lane_exists_in_runtime(provider_id, lane_id):
                        self._release_load_lane_id(provider_id, lane_id)
                        existing_model = self._runtime_lane_model(provider_id, lane_id)
                        if existing_model is None or existing_model.lower() == model_name.lower():
                            logger.info(
                                "Manual load of %s on worker=%s is a no-op: lane %s already exists",
                                model_name,
                                provider_id,
                                lane_id,
                            )
                            # The model is loaded — the operator's goal is met,
                            # so the UI note resolves as success. The hold-back
                            # is a "running" entry that *names a lane*: it
                            # belongs to a dispatch still executing, and that
                            # dispatch's executor settles it. The exception is
                            # the endpoint's lane-less "running" placeholder:
                            # it is this attempt's own, and this attempt is
                            # about to return without dispatching, so no
                            # executor will ever settle it — leaving it would
                            # pin the note at "Loading" for the outcome TTL
                            # although the lane is already serving.
                            current = self.get_manual_load_outcome(provider_id, model_name)
                            held_by_dispatch = (
                                bool(current) and current.get("status") == "running" and "lane_id" in current
                            )
                            if not held_by_dispatch:
                                self.record_manual_load_outcome(provider_id, model_name, "succeeded", lane_id=lane_id)
                            return False
                        logger.info(
                            "Manual load of %s on worker=%s: lane %s is held by %s; taking the next suffix",
                            model_name,
                            provider_id,
                            lane_id,
                            existing_model,
                        )
                        excluded.add(lane_id)
                        continue

                    rejection = self.manual_load_rejection_reason(provider_id, model_name)
                    if rejection is not None:
                        logger.warning(
                            "Refusing manual load of %s on worker=%s after waiting for the lane lock: %s",
                            model_name,
                            provider_id,
                            rejection,
                        )
                        self.record_manual_load_outcome(provider_id, model_name, "failed", reason=rejection)
                        return False

                    capacity = self._safe_get_capacity(provider_id)
                    if capacity is None:
                        logger.warning(
                            "Refusing manual load of %s on worker=%s: capacity snapshot went away before dispatch",
                            model_name,
                            provider_id,
                        )
                        self.record_manual_load_outcome(
                            provider_id,
                            model_name,
                            "failed",
                            lane_id=lane_id,
                            reason="the worker stopped reporting its capacity before the load could start",
                        )
                        return False

                    profile = self._safe_get_profiles(provider_id).get(model_name)
                    params = self._build_load_params(model_name, lane_id, profile, capacity, provider_id)
                    if kv_cache_mib is not None:
                        context = self.manual_kv_context(provider_id, model_name, kv_cache_mib)
                        if context is None or "vllm_config" not in params:
                            self.record_manual_load_outcome(
                                provider_id,
                                model_name,
                                "failed",
                                lane_id=lane_id,
                                reason="The selected KV cache is no longer calibrated for this worker.",
                            )
                            return False
                        params["vllm_config"].update(
                            kv_cache_memory_bytes=self._format_bytes_human(kv_cache_mib * 1024**2),
                            max_model_len=context,
                        )
                    action = CapacityPlanAction(
                        action="load",
                        provider_id=provider_id,
                        lane_id=lane_id,
                        model_name=model_name,
                        params=params,
                        reason="Manual load requested by an operator",
                        operator_initiated=True,
                        manual_kv_cache_mib=kv_cache_mib,
                    )
                    self.clear_lane_action_failure(provider_id, lane_id)
                    self.record_manual_load_outcome(provider_id, model_name, "running", lane_id=lane_id)
                    confirmed = await self._execute_action_with_confirmation(
                        action, timeout_seconds=self.LANE_LOAD_COMMAND_TIMEOUT_S
                    )
                    # The executor's wrapper already settled the outcome for a
                    # real run; this call is what settles it when the executor
                    # was stood in for (the tests) and keeps the manual path
                    # self-contained. Idempotent: settled entries are not
                    # "running" anymore.
                    self._settle_manual_load_outcome(provider_id, model_name, lane_id, confirmed)
                    return confirmed
            logger.warning(
                "Manual load of %s on worker=%s: no free lane id after re-reading the runtime",
                model_name,
                provider_id,
            )
            self.record_manual_load_outcome(
                provider_id,
                model_name,
                "failed",
                reason="no free lane id was available on the worker",
            )
            return False
        finally:
            # The dispatch releases its (re)claim in its own finally; the
            # owner check makes this a no-op when the claim is already gone.
            if lane_id:
                self._release_load_lane_id(provider_id, lane_id)

    def _peek_lane(self, snapshot: Optional[Dict[str, Any]], lane_id: str) -> Optional[Dict[str, Any]]:
        """The lane's entry in ``snapshot``, or None when the snapshot is
        missing or does not contain the lane.

        Callers that must tell the two apart (the manual drain must not call a
        worker disconnect an unload) check the snapshot's availability first
        and pass it in.
        """
        lanes = ((snapshot or {}).get("runtime") or {}).get("lanes") or []
        return next(
            (item for item in lanes if isinstance(item, dict) and str(item.get("lane_id") or "") == str(lane_id)),
            None,
        )

    def _step_budget(self, deadline: Optional[float], default_seconds: float) -> float:
        """A step's time budget: ``default_seconds``, capped by the time left
        until the shared ``deadline`` (an absolute monotonic clock reading)
        when one was carried in.

        The manual drain hands its endpoint budget to the confirmed executor
        as a deadline, so the executor's own drain, command and confirmation
        spend the time left on the call instead of stacking their individual
        budgets on top of the drain that already ran. Without a deadline the
        default is returned untouched, so every existing caller behaves as
        before.
        """
        if deadline is None:
            return default_seconds
        return max(0.0, min(default_seconds, deadline - time.monotonic()))

    async def drain_lane_manually(self, provider_id: int, lane_id: str) -> Dict[str, Any]:
        """Operator-initiated drain of a busy lane ("Drain" in the statistics UI).

        The manual sleep endpoint is withheld from a lane that is still
        serving — a click there would block for the whole drain, and the
        worker's wait-mode drain is best-effort to boot: once its 30 s budget
        runs out it proceeds and drops whatever is still in flight. A busy
        lane an operator wants taken offline needs the strict version, which
        is what this runs:

        1. mark the lane cold so ``select_lane_for_model`` stops offering it —
           no new requests are routed to it from here on;
        2. wait (``DRAIN_TIMEOUT_SECONDS``) for the in-flight ones to finish,
           aborting without touching the lane when they do not;
        3. once drained, hand the terminal step to the confirmed executor — a
           ``sleep_l1`` (level 1 keeps the weights resident for a fast wake),
           or a ``stop`` when the host cannot afford a resident sleeper or the
           lane's backend has no sleep mode at all. Routing it through the
           executor is what keeps the manual path consistent with a planned
           one: the executor syncs the desired-lane set (an additive remove,
           or ``apply_lanes`` with the lane dropped when additive loads are
           off), keeps the VRAM ledger current, and waits for the worker to
           actually confirm the state — so this never reports ``slept`` or
           ``unloaded`` on the strength of a command that was merely sent.
           The lane is drained and cold-marked by step 2, so the executor's
           own drain usually returns at once — it still runs, because a
           request dispatched before the cold mark can land on the worker a
           beat after step 2's zero check, and that second wait is what keeps
           such a request from being killed by the sleep;
        4. clear the cold mark on every exit, so a lane the drain could not
           finish keeps serving exactly as before. The executor's reclaim
           sleeps keep their mark until a wake clears it, but the manual wake
           endpoint dispatches the command directly and never goes through
           the executor — a mark left behind there would strand a manually
           woken lane outside the rotation, so the manual paths always clear
           it themselves.

        The whole run holds the per-lane lock the executor's own stop/sleep
        actions take, so a planned reclaim of this lane cannot interleave a
        second terminal command under the drain. Without it, ``_drain_lane``
        would read a lane the executor removed mid-drain as "already drained"
        and dispatch a terminal command at a lane that is gone.

        The terminal status is read from the lane itself, not from the
        executor's flag: its host-RAM recheck can escalate a ``sleep_l1`` to a
        ``stop`` a beat after step 3 decided, and a lane the drain ends with
        gone is an ``unloaded``, not an error.

        The whole run is budgeted by ``DRAIN_ENDPOINT_BUDGET_SECONDS``: the
        clock starts before the lane lock, so even waiting for it (a planned
        reclaim still working on this lane) spends the same budget, and the
        strict wait takes only what is left of its ``DRAIN_TIMEOUT_SECONDS``.
        The remainder is handed to the executor as a shared deadline (see
        ``_step_budget``), so the terminal step's drain, command and
        confirmation spend the time left on the call instead of stacking
        their individual budgets on top of the first wait. That is what keeps
        the answer within the webservice's read timeout on this call: when
        the budget runs out, whatever step is running is the one that times
        out — an exhausted budget at the strict wait reads as "not drained"
        and the lane keeps serving, mid-terminal-drain the sleep is refused
        before its command is sent, mid-confirmation the terminal-state
        re-read below decides the answer — and a budget run-out is always an
        actionable error (the operator retries), never a dropped request.

        Returns a result dict; the endpoint maps it onto a status code.
        """
        # The budget starts before the lane lock: a planned reclaim holding
        # it can wait out a large share of the endpoint's time, and that wait
        # must count against the webservice's read timeout, not on top of it.
        started = time.monotonic()
        deadline = started + self.DRAIN_ENDPOINT_BUDGET_SECONDS
        async with self._lane_lock(provider_id, lane_id):
            self._hold_lane_cold(provider_id, lane_id)
            try:
                drained = await self._drain_lane(
                    provider_id, lane_id, timeout_seconds=self._step_budget(deadline, self.DRAIN_TIMEOUT_SECONDS)
                )
                if not drained:
                    return {
                        "status": "drain_timeout",
                        "lane_id": lane_id,
                        "error": (
                            f"Lane {lane_id} did not drain within {int(self.DRAIN_TIMEOUT_SECONDS)}s; "
                            "its requests keep running and the lane keeps serving."
                        ),
                    }

                # Re-read the lane under the lock, right before the terminal
                # decision: the snapshot the endpoint validated can be a beat
                # stale, and both the sleep decision and the profile lookup
                # need the current view.
                snap = self._registry.peek_runtime_snapshot(provider_id)
                if snap is None:
                    # The worker dropped mid-drain. A missing snapshot is not
                    # proof the lane is offline — do not claim it is.
                    return {
                        "status": "error",
                        "lane_id": lane_id,
                        "error": (
                            f"The worker disconnected while the drain of lane {lane_id} was "
                            "finishing; its final state is unknown."
                        ),
                    }
                lane = self._peek_lane(snap, lane_id)
                if lane is None:
                    # A valid snapshot without the lane: a direct admin unload
                    # (which bypasses this lock) removed it mid-drain, and the
                    # operator's goal — the lane offline — is already met.
                    return {
                        "status": "unloaded",
                        "lane_id": lane_id,
                        "reason": "the lane was removed while the drain was in flight",
                    }
                sleep_state = str(lane.get("sleep_state") or "").strip().lower()
                model = str(lane.get("model") or "")
                profile = self._safe_get_profiles(provider_id).get(model) if model else None

                sleep_supported = sleep_state != "unsupported"
                host_ram_ok, eff_avail, required_mb = False, 0.0, 0.0
                if sleep_supported:
                    host_ram_ok, eff_avail, required_mb = self._check_host_ram_headroom_for_sleep(
                        provider_id, 1, profile
                    )

                unload_reason: Optional[str] = None
                if sleep_supported and host_ram_ok:
                    terminal = CapacityPlanAction(
                        action="sleep_l1",
                        provider_id=provider_id,
                        lane_id=lane_id,
                        model_name=model,
                        reason="manual drain: the operator took a busy lane offline",
                        operator_initiated=True,
                    )
                else:
                    unload_reason = (
                        "the lane's backend does not support sleep mode"
                        if not sleep_supported
                        else f"host RAM headroom too low ({eff_avail:.0f}MB available < {required_mb:.0f}MB required)"
                    )
                    logger.warning(
                        "Manual drain of lane %s on worker=%s escalates to an unload: %s",
                        lane_id,
                        self._facade.get_provider_name(provider_id) or provider_id,
                        unload_reason,
                    )
                    terminal = CapacityPlanAction(
                        action="stop",
                        provider_id=provider_id,
                        lane_id=lane_id,
                        model_name=model,
                        reason=f"manual drain unload: {unload_reason}",
                        operator_initiated=True,
                    )

                # The executor owns the desired-lane sync, the VRAM ledger, and
                # the confirmation wait for this step (see the docstring). The
                # deadline carries the endpoint budget in: the strict wait
                # above already spent its share, so the executor's own drain,
                # command and confirmation get only what is left.
                await self._execute_action_with_confirmation(
                    terminal,
                    timeout_seconds=30.0,
                    deadline=deadline,
                )

                # Read the terminal state from the lane itself: the executor's
                # host-RAM recheck can escalate a sleep to a stop, in which
                # case the lane is gone and that is an unload, not a failure.
                snap_after = self._registry.peek_runtime_snapshot(provider_id)
                if snap_after is None:
                    # The worker dropped after the terminal command: the state
                    # is unknown, so do not report a success.
                    return {
                        "status": "error",
                        "lane_id": lane_id,
                        "error": (
                            f"The worker disconnected before the drain of lane {lane_id} could be "
                            "confirmed; its final state is unknown."
                        ),
                    }
                lane_after = self._peek_lane(snap_after, lane_id)
                if lane_after is not None and str(lane_after.get("sleep_state") or "").strip().lower() == "sleeping":
                    logger.info(
                        "Manual drain of lane %s on worker=%s ended in a sleep",
                        lane_id,
                        self._facade.get_provider_name(provider_id) or provider_id,
                    )
                    return {"status": "slept", "lane_id": lane_id}
                if lane_after is None:
                    return {
                        "status": "unloaded",
                        "lane_id": lane_id,
                        "reason": unload_reason
                        or "the executor escalated the sleep to a full unload (host RAM headroom)",
                    }
                # Still awake: the terminal command did not take effect (worker
                # refused, lost, or still settling). The finally below clears
                # the mark, so the lane keeps serving exactly as before.
                return {
                    "status": "error",
                    "lane_id": lane_id,
                    "error": (
                        f"The worker did not complete the drain's terminal step on lane {lane_id}; "
                        "it is still awake and serving. See the orchestrator logs for the underlying error."
                    ),
                }
            finally:
                self._release_lane_cold(provider_id, lane_id)

    def _build_load_params(
        self,
        model_name: str,
        lane_id: str,
        profile: Optional[ModelProfile],
        capacity=None,
        provider_id: Optional[int] = None,
        *,
        preview: bool = False,
    ) -> Dict[str, Any]:
        params: Dict[str, Any] = {
            "lane_id": lane_id,
            "model": model_name,
        }
        if profile is None or profile.engine != "vllm":
            return params
        params["vllm"] = True
        vllm_config: Dict[str, Any] = {
            "enable_sleep_mode": True,
        }
        # Send TP if profile has an observed value, or infer from model size vs GPU VRAM.
        tp = 1
        if profile.tensor_parallel_size and int(profile.tensor_parallel_size) > 1:
            tp = int(profile.tensor_parallel_size)
            vllm_config["tensor_parallel_size"] = tp
        elif capacity is not None and provider_id is not None:
            inferred_tp = self._infer_tensor_parallel(profile, capacity, provider_id)
            if inferred_tp and inferred_tp > 1:
                tp = inferred_tp
                vllm_config["tensor_parallel_size"] = tp
        # TP>1 defaults to enforce_eager=True — CUDA graph capture crashes the
        # Marlin MoE kernel on Turing GPUs (cudaErrorLaunchFailure in
        # fused_marlin_moe during compile_or_warm_up_model).
        #
        # Unless calibration already disproved it for this exact model on this
        # provider. Calibration captures graphs when it runs with
        # enforce_eager=False, so a profile recording that mode is a profile
        # whose graph capture succeeded on those GPUs at that tensor-parallel
        # size — the crash this guard exists for cannot happen there. Keeping
        # the guard anyway is expensive: on RTX 6000 Ada (sm89) with
        # Qwen3.8-27B at tp=2, eager mode costs ~45% of decode throughput
        # (15.2 vs 26.7 output tok/s single-stream, 60.4 vs 32.6 ms per token).
        #
        # An operator can still pin either value per model via
        # engines.vllm.model_overrides on the worker, which wins over this.
        graphs_proven = (
            profile.enforce_eager_at_calibration is False
            and profile.tensor_parallel_size is not None
            and int(profile.tensor_parallel_size) == tp
        )
        if tp > 1 and not graphs_proven:
            vllm_config["enforce_eager"] = True
            # Say so. This value appears in no config file, so a lane running
            # eager without an operator asking for it is otherwise invisible —
            # and it is expensive enough to be worth naming.
            if not preview:
                logger.info(
                    "%s: forcing enforce_eager for the tp=%d lane (calibration did not record a "
                    "successful graph capture at that tensor-parallel size). Set enforce_eager "
                    "under engines.vllm.model_overrides on the worker to override.",
                    model_name,
                    tp,
                )
        available_for_kv_mb = self._estimate_available_for_kv_mb(profile, capacity, provider_id, tp)
        min_context = self._min_context_tokens(profile)
        kv_mb, selected_max_model_len = self._select_kv_mb_max_model_len_pair(
            profile, available_for_kv_mb, min_context_tokens=min_context
        )
        if kv_mb is None and min_context > 0:
            # Nothing that fits reaches the operator's context floor. A load
            # reaching this point is one the gate did not screen (request-time
            # cold load, or a contention path): a request is already waiting, so
            # place it — but at the WIDEST pair that fits rather than the
            # narrowest, since the floor says context is what matters for this
            # model. Say so, because the lane will advertise less than the
            # operator asked for until it is replaced.
            kv_mb, selected_max_model_len = self._select_kv_mb_max_model_len_pair(profile, available_for_kv_mb)
            if kv_mb is not None and not preview:
                logger.warning(
                    "%s: placing a lane at max_model_len=%s, below the configured floor of %d "
                    "context tokens — no wider calibrated point fits the available KV headroom",
                    model_name,
                    selected_max_model_len,
                    min_context,
                )
        if kv_mb is None:
            # No calibrated pair fits the estimated KV headroom. If the profile
            # HAS a pair curve, fall back to the SMALLEST calibrated pair as a
            # consistent (kv, max_model_len) unit — never a floor KV left with
            # the worker's full-context max_model_len fallback, which produces a
            # "kv=1G + max_model_len=<full context>" split-brain vLLM rejects
            # outright. (Planner-initiated loads are already gated by
            # _passes_minimum_load_feasibility, which refuses to propose a load
            # when not even the smallest pair fits; this branch is the safety
            # net for paths that bypass that gate, e.g. request-time cold load.)
            parsed_pairs = self._parse_kv_max_model_len_pairs(profile)
            viable_pairs = [(pkv, pmml) for pkv, pmml in parsed_pairs if pmml and pmml > 0]
            if viable_pairs:
                kv_mb, selected_max_model_len = min(viable_pairs, key=lambda p: p[0])
                kv = self._format_bytes_human(int(kv_mb * 1024 * 1024))
            else:
                kv = self._compute_kv_cache_bytes(profile, available_for_kv_mb=available_for_kv_mb, tp=tp)
        else:
            kv = self._format_bytes_human(int(kv_mb * 1024 * 1024))
        if kv:
            # When we have an explicit KV budget, send only the KV cache size.
            # Do not also force gpu_memory_utilization: vLLM still treats that
            # as a startup guard, which can block an otherwise valid load.
            vllm_config["kv_cache_memory_bytes"] = kv
        if selected_max_model_len is not None and selected_max_model_len > 0:
            vllm_config["max_model_len"] = int(selected_max_model_len)
        # Qwen3/3.5 chat models default to thinking mode which puts tokens in
        # reasoning_content instead of content — invisible to most clients.
        # Disable by default; users can override per-request.
        if self._model_defaults_to_thinking(model_name):
            vllm_config["chat_template_kwargs"] = {"enable_thinking": False}
        params["vllm_config"] = vllm_config
        return params

    @staticmethod
    def _model_defaults_to_thinking(model_name: str) -> bool:
        """Check if a model uses thinking mode by default (Qwen3/3.5 chat models)."""
        low = model_name.lower()
        if "qwen3" not in low:
            return False
        # Coder models benefit from thinking; embedding models don't chat
        if any(s in low for s in ("coder", "embedding", "embed")):
            return False
        return True

    def _infer_tensor_parallel(
        self,
        profile: ModelProfile,
        capacity,
        provider_id: int,
    ) -> Optional[int]:
        """Infer tensor_parallel_size from model size vs per-GPU VRAM.

        Only infers TP > 1 when the model clearly won't fit on a single GPU.
        Returns None if inference is not possible or TP=1 is sufficient.

        Calibrated profiles are the exception: their tensor_parallel_size is
        the single source of truth (the calibrator probed this hardware and
        the profile's residency/KV data were measured under that TP), so it
        is returned as-is — even TP=1, which all callers treat as "no
        escalation" via their ``> 1`` checks. This matters for a calibrated
        TP=1: inferring off the calibrated base_residency (the full awake
        footprint, often most of a GPU) would escalate it to a higher TP and
        overwrite the calibrated verdict with data measured at a different
        parallelism.
        """
        import math

        if profile.residency_source == "calibrated" and profile.tensor_parallel_size is not None:
            return int(profile.tensor_parallel_size)

        base_mb = profile.estimate_base_residency_mb()
        if base_mb is None or base_mb <= 0:
            return None

        total_vram = float(getattr(capacity, "total_vram_mb", 0))
        if total_vram <= 0:
            return None

        # Get device count from runtime snapshot
        snap = self._registry.peek_runtime_snapshot(provider_id) if self._registry else None
        if snap is None:
            return None
        devices_info = (snap.get("runtime") or {}).get("devices") or {}
        device_list = devices_info.get("devices") or []
        gpu_count = len(device_list) if isinstance(device_list, list) else 0
        if gpu_count <= 1:
            return None

        per_gpu_vram = total_vram / gpu_count
        # Model needs TP if base residency exceeds 85% of single GPU
        if base_mb <= per_gpu_vram * 0.85:
            return None

        tp = math.ceil(base_mb / (per_gpu_vram * 0.85))
        # Clamp to available GPU count and round to power of 2
        tp = min(tp, gpu_count)
        # Round up to nearest power of 2 (vLLM requirement)
        tp = 1 << (tp - 1).bit_length()
        return min(tp, gpu_count)

    # KV cache estimation
    KV_CACHE_HEADROOM_RATIO = 0.35  # last-resort fallback for models without HF config
    DEFAULT_CONTEXT_CAP = 8192  # conservative initial context window
    DEFAULT_CONCURRENCY = 4  # target concurrent sequences

    def _compute_kv_cache_bytes(
        self,
        profile: Optional[ModelProfile],
        available_for_kv_mb: Optional[float] = None,
        tp: int = 1,
    ) -> Optional[str]:
        """Compute the --kv-cache-memory-bytes string to pass to vLLM on startup.

        When ``profile`` carries a calibrated KV envelope (both
        ``min_kv_cache_mb`` and ``max_kv_cache_mb`` set), the chosen value is
        ``clamp(available_for_kv_mb, min, max)`` so the lane spawns as large as
        the current VRAM allows but always inside what calibration confirmed
        works on this hardware. ``available_for_kv_mb=None`` (no live VRAM
        snapshot available) means "use max" — the caller is expected to have
        already passed a feasibility check.

        Falls back to ``_estimate_kv_mb`` for legacy profiles written before
        the envelope existed — ``tp`` (the selected tensor-parallel size)
        must be passed through to it so a whole-model estimate is sharded
        down to the per-rank budget this function's return value is spent
        as. Returns None only when neither path produces a positive value.
        """
        if profile is None:
            return None
        kv_mb = self._select_kv_mb_from_envelope(profile, available_for_kv_mb)
        if kv_mb is None:
            kv_mb = self._estimate_kv_mb(profile, tp)
        if kv_mb <= 0:
            return None
        return self._format_bytes_human(int(kv_mb * 1024 * 1024))

    @staticmethod
    def _min_context_tokens(profile: Optional[ModelProfile]) -> int:
        """Narrowest window a lane may offer; 0 if the worker sets no floor."""
        if profile is None:
            return 0
        return minimum_context_tokens(
            profile.min_context_fraction, profile.max_context_length, profile.kv_cache_to_max_model_len_pairs
        )

    @staticmethod
    def _parse_kv_max_model_len_pairs(profile: ModelProfile) -> List[tuple[float, int]]:
        return parse_kv_context_pairs(profile.kv_cache_to_max_model_len_pairs)

    # Minimum achievable concurrency (parallelity factor = kv_cache_tokens /
    # max_model_len) we try to give a lane when GPU memory allows. Serving a
    # single in-flight request (parallelity ~1) starves a model under any real
    # load, so we size the KV cache for >=2 concurrent full-context requests
    # when a fitting calibrated point provides it; otherwise we fall back to the
    # smallest fitting KV. Replaces the old blunt 0.5 gpu_memory_utilization
    # placement floor (see logos_worker_node.lane_manager).
    _MIN_TARGET_PARALLELITY = 2.0

    @staticmethod
    def _parse_kv_parallelity_pairs(
        profile: ModelProfile,
    ) -> List[tuple[float, int, Optional[float]]]:
        """Parse ``kv_cache_to_max_model_len_pairs`` as (kv_mb, max_model_len, parallelity).

        ``parallelity`` is the calibrated achievable concurrency for that KV
        point, or None for legacy profiles that predate parallelity capture.
        """
        raw_pairs = profile.kv_cache_to_max_model_len_pairs or []
        parsed: List[tuple[float, int, Optional[float]]] = []
        for item in raw_pairs:
            if not isinstance(item, dict):
                continue
            try:
                kv_mb = float(item.get("kv_mb"))
                max_model_len = int(item.get("max_model_len"))
            except (TypeError, ValueError):
                continue
            if kv_mb <= 0 or max_model_len <= 0:
                continue
            par: Optional[float]
            try:
                raw_par = item.get("parallelity")
                par = float(raw_par) if raw_par is not None else None
            except (TypeError, ValueError):
                par = None
            if par is not None and par <= 0:
                par = None
            parsed.append((kv_mb, max_model_len, par))
        parsed.sort(key=lambda t: t[0])
        return parsed

    @classmethod
    def _select_kv_mb_max_model_len_pair(
        cls,
        profile: Optional[ModelProfile],
        available_for_kv_mb: Optional[float],
        min_context_tokens: int = 0,
    ) -> tuple[Optional[float], Optional[int]]:
        """Select (kv_mb, max_model_len) using the calibrated pair curve.

        Rule:
        1. keep fitting pairs (kv <= free) that serve at least
           ``min_context_tokens`` — the operator's floor for this model, so a
           lane is never *chosen* below it even on a load path that bypasses
           ``_passes_minimum_load_feasibility`` (contention, eviction-backed
           cold load, request-time cold load)
        2. pick highest max_model_len among those (never sacrifice context)
        3. among pairs serving that context, prefer the SMALLEST kv whose
           calibrated parallelity >= _MIN_TARGET_PARALLELITY so the lane can
           serve >=2 concurrent full-context requests; if none reach the target
           within budget, take the fitting pair with the HIGHEST parallelity;
           if parallelity is unknown (legacy profile), fall back to smallest kv.

        Returns (None, None) when nothing qualifies, including when only
        below-floor pairs would fit — the caller decides whether to defer or to
        place anyway.
        """
        if profile is None:
            return None, None
        parsed_pairs = cls._parse_kv_parallelity_pairs(profile)
        if not parsed_pairs:
            return None, None
        if available_for_kv_mb is None:
            fitting = parsed_pairs
        else:
            fitting = [t for t in parsed_pairs if t[0] <= float(available_for_kv_mb)]
        if min_context_tokens > 0:
            fitting = [t for t in fitting if t[1] >= min_context_tokens]
        if not fitting:
            return None, None
        best_max_model_len = max(mml for _, mml, _ in fitting)
        candidates = [t for t in fitting if t[1] == best_max_model_len]
        # Points serving the chosen context, smallest KV first.
        candidates.sort(key=lambda t: t[0])
        # Prefer the smallest KV that meets the parallelity target.
        for kv_mb, _mml, par in candidates:
            if par is not None and par >= cls._MIN_TARGET_PARALLELITY:
                return kv_mb, best_max_model_len
        # No fitting point reaches the target. If any point carries parallelity
        # info, take the one with the highest achievable concurrency; otherwise
        # (legacy / unknown) fall back to the smallest KV (memory-minimal).
        with_par = [t for t in candidates if t[2] is not None]
        if with_par:
            best = max(with_par, key=lambda t: t[2])
            return best[0], best_max_model_len
        return candidates[0][0], best_max_model_len

    @staticmethod
    def _select_kv_mb_from_envelope(
        profile: ModelProfile,
        available_for_kv_mb: Optional[float],
    ) -> Optional[float]:
        """Pick a kv_cache_memory_bytes value inside the calibrated envelope.

        Returns None when the profile has no envelope (caller falls back to
        the legacy path). When ``available_for_kv_mb`` is None the function
        returns ``max_kv_cache_mb`` directly — the planner only calls
        ``_build_load_params`` after a feasibility check, so "use the max we
        calibrated" is the right default. When it IS provided, the value gets
        clamped: above ``max`` is wasteful, below ``min`` is the floor at
        which the model was confirmed to load and serve, so we never pass a
        value smaller than min even if available is even tighter (the caller
        must abandon the load instead).
        """
        min_mb = profile.min_kv_cache_mb
        max_mb = profile.max_kv_cache_mb
        if min_mb is None or max_mb is None or max_mb <= 0:
            return None
        if available_for_kv_mb is None:
            return float(max_mb)
        chosen = min(float(max_mb), float(available_for_kv_mb))
        chosen = max(float(min_mb), chosen)
        return chosen

    @staticmethod
    def _format_bytes_human(n: int) -> str:
        """Format byte count as human-readable string for vLLM CLI."""
        if n >= 1024 * 1024 * 1024 and n % (1024 * 1024 * 1024) == 0:
            return f"{n // (1024 * 1024 * 1024)}G"
        if n >= 1024 * 1024 and n % (1024 * 1024) == 0:
            return f"{n // (1024 * 1024)}M"
        return str(n)

    @staticmethod
    def _parse_kv_cache_to_mb(value: str) -> float:
        """Parse kv_cache_memory_bytes string to MB. E.g. '4G' → 4096.0."""
        if not value:
            return 0.0
        v = value.strip().upper()
        if v.endswith("G"):
            return float(v[:-1]) * 1024
        if v.endswith("M"):
            return float(v[:-1])
        if v.endswith("K"):
            return float(v[:-1]) / 1024
        return float(v) / (1024 * 1024)

    def _estimate_available_for_kv_mb(
        self,
        profile: ModelProfile,
        capacity,
        provider_id: Optional[int],
        tp: int,
    ) -> Optional[float]:
        """Estimate per-GPU VRAM available for the KV cache once the lane has loaded.

        ``kv_cache_memory_bytes`` is a per-rank budget — for TP=N the value
        gets applied on each of the N GPUs the lane occupies. The estimate
        returned here is in those same per-GPU units, so it can be compared
        directly against ``min_kv_cache_mb`` / ``max_kv_cache_mb`` on the
        profile.

        Returns None when there isn't enough information to compute a
        meaningful number (no capacity snapshot, missing base residency,
        zero TP). In that case the caller treats it as "use max" — which is
        also what the legacy code path did, so worst case behaviour matches
        the pre-envelope planner.
        """
        if capacity is None or provider_id is None or tp <= 0:
            return None
        base_total = profile.estimate_base_residency_mb() if profile is not None else None
        if not base_total or base_total <= 0:
            return None
        # Calibrated base_residency_mb already INCLUDES the KV pool it was
        # measured with (kv_budget_mb / max_kv_cache_mb). The KV budget we are
        # about to pick from the pair curve REPLACES that baked-in pool rather
        # than stacking on top of it, so the figure that actually competes for
        # VRAM is the weights-only footprint. Subtracting the baked-in KV is
        # essential: without it, available-for-KV is under-counted by a whole
        # kv_budget (e.g. a 35B lane reports ~0.5 GiB free when ~10 GiB is
        # really available), every calibrated pair is rejected, and the planner
        # falls back to a floor KV with the worker's full-context max_model_len
        # — a split-brain launch vLLM rejects outright.
        #
        # Mind the units: kv_budget_mb / max_kv_cache_mb are PER-RANK budgets
        # (same units as kv_cache_memory_bytes and the pair curve's kv_mb),
        # whereas base_residency_mb is the TOTAL footprint across all TP GPUs.
        # So the KV baked into base spans every rank — subtract budget * tp, not
        # a single rank's budget (which would still undercount KV for TP>1 and
        # leave the weights estimate too high).
        weights_total = float(base_total)
        if profile is not None and profile.residency_source == "calibrated":
            baked_kv_per_rank_mb = float(profile.kv_budget_mb or profile.max_kv_cache_mb or 0.0)
            weights_total = max(float(base_total) - baked_kv_per_rank_mb * float(tp), 0.0)
        # Node-ownership basis. The calibrated KV pairs were measured with the
        # model effectively OWNING its GPU(s), and the planner reclaims idle
        # co-resident lanes to place a cold load. So budget KV against the room
        # the lane will own AFTER placement (total VRAM minus its own weights),
        # NOT the transient pre-reclaim free VRAM. Using current-free starves a
        # large model — whose weights need most of the node — to a floor KV
        # whenever another warmup/idle lane is briefly co-resident, even though
        # that lane gets evicted before this one serves. The worker's add_lane
        # placement check still rejects a budget that genuinely cannot fit, and
        # the calibrated min_kv floor bounds the low end, so node-ownership is
        # safe; the per-pair "smallest KV for the affordable context" selection
        # keeps small models from over-grabbing.
        total_vram_total = float(getattr(capacity, "total_vram_mb", 0) or 0)
        if total_vram_total <= 0:
            # No total reported — fall back to the (reclaim-reduced) current free.
            raw_available_total = float(getattr(capacity, "available_vram_mb", 0) or 0)
            if raw_available_total <= 0:
                return None
            total_vram_total = self._vram_ledger.get_effective_available_mb(provider_id, raw_available_total)
        # Spread evenly across the TP GPUs as a first approximation. The actual
        # placement may end up tighter on one GPU than another, but the worker's
        # add_lane code already rejects placements that don't fit.
        per_gpu_total = total_vram_total / float(tp)
        per_gpu_base = weights_total / float(tp)
        # Leave ~1 GiB of per-GPU headroom for activation buffers and the
        # compile cache that vLLM holds outside of the KV pool.
        headroom_per_gpu_mb = 1024.0
        per_gpu_for_kv = per_gpu_total - per_gpu_base - headroom_per_gpu_mb
        return max(per_gpu_for_kv, 0.0)

    def _estimate_kv_mb(self, profile: ModelProfile, tp: int = 1) -> float:
        """KV cache allocation in MB — a PER-RANK budget (the same units
        kv_cache_memory_bytes / kv_budget_mb are spent in, applied on each
        of the ``tp`` GPUs a lane occupies) — using the same priority chain
        as _compute_kv_cache_bytes.

        1. Observed kv_budget_mb from a previous load on this provider —
           already per-rank, it's the exact kv_cache_memory_bytes that lane
           ran with.
        2. Architecture-exact: kv_per_token_bytes × context_cap × concurrency
           is the WHOLE-MODEL footprint (every KV head), sharded down to one
           rank's share via the same rule vLLM/the worker's precheck use —
           heads_per_rank = max(1, num_key_value_heads // tp). Skipping this
           at tp=4 hands each of the 4 ranks ~4x the intended budget, since
           the un-sharded figure gets applied on every rank. Left un-sharded
           when num_key_value_heads is unknown (profile predates the field)
           — no geometry to shard by.
        3. Last-resort fallback: base_residency × KV_CACHE_HEADROOM_RATIO,
           divided by tp — base_residency is a whole-lane total split evenly
           across ranks here as a rough approximation (used only when the HF
           model config has not been fetched yet).
        """
        if profile.kv_budget_mb and profile.kv_budget_mb > 0:
            return float(profile.kv_budget_mb)
        if profile.kv_per_token_bytes and profile.kv_per_token_bytes > 0:
            ctx = min(
                profile.max_context_length or self.DEFAULT_CONTEXT_CAP,
                self.DEFAULT_CONTEXT_CAP,
            )
            whole_model_kv_mb = (profile.kv_per_token_bytes * ctx * self.DEFAULT_CONCURRENCY) / (1024 * 1024)
            heads = profile.num_key_value_heads
            if heads and heads > 0 and tp > 1:
                heads_per_rank = max(1, heads // tp)
                return whole_model_kv_mb * heads_per_rank / heads
            return whole_model_kv_mb
        base = profile.estimate_base_residency_mb()
        if base and base > 0:
            return (base * self.KV_CACHE_HEADROOM_RATIO) / max(tp, 1)
        return 0.0

    def _estimate_model_loaded_vram(self, profile: ModelProfile) -> float:
        """Total GPU memory (MB) used by a model when fully loaded and awake.

        For calibrated vLLM profiles: prefer the live-observed
        loaded_vram_mb over base_residency_mb. Calibration measures
        base_residency from total nvidia-smi VRAM while vLLM holds its
        gpu_memory_utilization KV pool, so base_residency comes out ≈ a whole
        GPU for *every* model (a 4 B model calibrates to ~47 GB). Using that
        inflated number for placement makes the planner refuse to co-locate
        models and unable to fit node-sized ones (e.g. Qwen35B never gets a
        feasible GPU placement). loaded_vram_mb is EMA-updated from live
        telemetry to the real serving footprint (weights + the fixed
        kv_cache_memory_bytes the lane runs with), so it is the honest cost.
        We take min(base, observed) so the estimate can only shrink toward
        reality, never exceed the previous (inflated) value — it can help
        placement but never under-reserve below today's behaviour.

        For uncalibrated vLLM profiles: base_residency is weights only, so add
        the estimated KV pool and apply ESTIMATION_SLACK_RATIO to account for
        the disk-size → memory estimate spread.

        For other engines: use the directly measured loaded_vram_mb from the profile.
        """
        if profile.engine == "vllm":
            base = float(profile.estimate_base_residency_mb() or 0.0)
            if profile.residency_source == "calibrated":
                observed = float(profile.loaded_vram_mb or 0.0)
                if observed > 0.0:
                    return min(base, observed) if base > 0.0 else observed
                return base  # no live observation yet — fall back to calibrated value
            tp = self._profile_tp(profile)
            # _estimate_kv_mb is per-rank; multiply by tp for the whole-lane
            # total this function's callers compare against a node-wide
            # available_vram_mb (see _passes_minimum_load_feasibility).
            kv_total = self._estimate_kv_mb(profile, tp) * tp
            return (base + kv_total) * self.ESTIMATION_SLACK_RATIO
        return profile.estimate_vram_mb()

    @staticmethod
    def _profile_tp(profile: Optional[ModelProfile]) -> int:
        """The tensor-parallel size a profile's lane was calibrated/configured
        at, or 1 when unknown — the per-rank KV estimate needs this to shard
        a whole-model kv_per_token_bytes figure down correctly."""
        if profile is not None and profile.tensor_parallel_size and int(profile.tensor_parallel_size) > 1:
            return int(profile.tensor_parallel_size)
        return 1

    def _estimate_action_vram(
        self,
        action: CapacityPlanAction,
        profile: Optional[ModelProfile],
        capacity,
    ) -> float:
        """Incremental VRAM (MB) consumed by a load or wake action.

        load  → full model footprint (base + KV for vLLM).
        wake  → delta above the sleeping residual already in GPU memory
                (e.g. sleeping at 1.5 GB, full load 6 GB → wake costs 4.5 GB).

        For TP > 1 vLLM models adds TP_OVERHEAD_RATIO for NCCL buffers, duplicated
        embedding/output layers, and all-reduce scratch.
        """
        if profile is not None and profile.engine == "vllm":
            base_residency = float(profile.estimate_base_residency_mb() or 0.0)
            is_calibrated = profile.residency_source == "calibrated"

            if is_calibrated:
                # Prefer the live-observed footprint over the inflated calibrated
                # base_residency (which captures vLLM's full gpu_memory_utilization
                # KV pool ≈ a whole GPU). _estimate_model_loaded_vram takes
                # min(base, observed) so wake/load costs reflect what the lane
                # actually occupies. TP overhead is baked into both measurements.
                loaded_vram = self._estimate_model_loaded_vram(profile)
                if action.manual_kv_cache_mib is not None:
                    tp = self._profile_tp(profile)
                    # Never subtract an assumed KV size from a measured footprint.
                    # Legacy profiles without an allocation record stay conservative.
                    measured_kv = profile.calibrated_kv_mb or 0.0
                    non_kv = max(0.0, base_residency - measured_kv * tp)
                    loaded_vram = non_kv + action.manual_kv_cache_mib * tp
            else:
                # Uncalibrated: base_residency is weights only — add KV estimate
                # and apply ESTIMATION_SLACK_RATIO for disk → memory spread.
                params = action.params or {}
                vllm_config = params.get("vllm_config") if isinstance(params.get("vllm_config"), dict) else {}
                tp = int(vllm_config.get("tensor_parallel_size", 0) or 0)
                if tp <= 0:
                    tp = self._profile_tp(profile)
                kv_str = vllm_config.get("kv_cache_memory_bytes", "")
                kv_mb = self._parse_kv_cache_to_mb(kv_str) if kv_str else 0.0
                if kv_mb <= 0:
                    kv_mb = self._estimate_kv_mb(profile, tp)
                # kv_mb is per-rank; multiply by tp for the whole-lane total.
                kv_total_mb = kv_mb * tp
                loaded_vram = (base_residency + kv_total_mb) * self.ESTIMATION_SLACK_RATIO

                if tp > 1:
                    loaded_vram *= 1.0 + self.TP_OVERHEAD_RATIO

            sleeping_residual = float(profile.sleeping_residual_mb or 0.0)

            if action.action == "wake":
                return max(0.0, loaded_vram - sleeping_residual)
            if action.action == "load":
                return loaded_vram
            return 0.0

        if profile is not None:
            loaded_vram = self._estimate_model_loaded_vram(profile)
            sleeping_residual = float(profile.sleeping_residual_mb or 0.0)
        else:
            loaded_vram = 4096.0  # conservative fallback
            sleeping_residual = 0.0

        if action.action == "wake":
            return max(0.0, loaded_vram - sleeping_residual)
        if action.action == "load":
            return loaded_vram
        return 0.0

    def _estimate_freed_vram(
        self,
        action: CapacityPlanAction,
        profile: Optional[ModelProfile],
    ) -> float:
        """VRAM (MB) returned to the pool by a sleep or stop action.

        stop     → full loaded footprint (base + KV) is freed.
        sleep_l1/l2 → only the KV pool is freed; base weights remain as the
                      sleeping residual (e.g. 6 GB loaded, 1.5 GB residual → 4.5 GB freed).
        """
        if profile is None:
            return 0.0
        loaded_vram = self._estimate_model_loaded_vram(profile)
        sleeping_residual = float(profile.sleeping_residual_mb or 0.0)
        if action.action == "stop":
            return loaded_vram
        if action.action in ("sleep_l1", "sleep_l2"):
            return max(0.0, loaded_vram - sleeping_residual)
        return 0.0

    # ------------------------------------------------------------------
    # Execution with confirmation
    # ------------------------------------------------------------------

    def _lane_is_idle_now(self, provider_id: int, lane_id: str) -> bool:
        """Final non-waiting check after excluding the lane from new routing."""
        snapshot = self._registry.peek_runtime_snapshot(provider_id)
        if snapshot is None:
            return False
        lane = next(
            (
                lane
                for lane in (snapshot.get("runtime") or {}).get("lanes", [])
                if isinstance(lane, dict) and lane.get("lane_id") == lane_id
            ),
            None,
        )
        if lane is None:
            return False
        metrics = lane.get("backend_metrics") or {}
        return all(
            (lane_metric_float(value) or 0) == 0
            for value in (
                lane.get("active_requests"),
                metrics.get("requests_running"),
                metrics.get("queue_waiting"),
            )
        )

    async def _drain_lane(self, provider_id: int, lane_id: str, timeout_seconds: float = 30.0) -> bool:
        """Wait for a lane's active requests to drain before a destructive action.

        Returns True if drained (active_requests == 0 AND vLLM internal
        queue_waiting == 0), False on timeout.  With concurrency
        oversubscription, vLLM may hold requests in its internal queue
        that haven't started processing yet — we must wait for those too.
        """
        deadline = time.time() + timeout_seconds
        poll_interval = 2.0
        while time.time() < deadline:
            snap = self._registry.peek_runtime_snapshot(provider_id)
            if snap is None:
                return True  # no snapshot = no active requests visible
            lanes = (snap.get("runtime") or {}).get("lanes") or []
            lane = next(
                (lane for lane in lanes if isinstance(lane, dict) and lane.get("lane_id") == lane_id),
                None,
            )
            if lane is None:
                return True  # lane already gone
            active = int(lane.get("active_requests") or 0)
            backend = lane.get("backend_metrics") if isinstance(lane.get("backend_metrics"), dict) else {}
            vllm_queue = int(float(backend.get("queue_waiting") or 0))
            vllm_running = int(float(backend.get("requests_running") or 0))
            if active == 0 and vllm_queue == 0 and vllm_running == 0:
                return True
            logger.info(
                "Waiting for lane %s to drain (%d active, %d vllm_running, " "%d vllm_queued, %.0fs remaining)",
                lane_id,
                active,
                vllm_running,
                vllm_queue,
                deadline - time.time(),
            )
            await asyncio.sleep(poll_interval)
        logger.warning(
            "Drain timeout for lane %s on worker=%s after %.0fs",
            lane_id,
            self._facade.get_provider_name(provider_id) or provider_id,
            timeout_seconds,
        )
        return False

    def _build_desired_lane_set(
        self,
        provider_id: int,
        *,
        add_lane: Optional[Dict[str, Any]] = None,
        remove_lane_id: Optional[str] = None,
    ) -> list[dict[str, Any]]:
        """Build the full desired lane set by merging current state with a change.

        Reads current lanes from the registry's desired_lanes (seeded from
        the worker's first status report), then overlays any inflight mutations
        (adds/removes that have been sent but not yet confirmed) to prevent
        rapid sequential applies from overwriting each other.
        """
        current = self._registry.get_desired_lane_set(provider_id)
        desired: dict[str, dict[str, Any]] = {}
        for lc in current:
            lid = str(lc.get("lane_id") or lc.get("model", ""))
            if lid:
                desired[lid] = copy.deepcopy(lc)

        # Overlay inflight additions (sent but not yet confirmed/committed)
        inflight_adds = self._inflight_desired.get(provider_id, {})
        for lid, lc_dict in inflight_adds.items():
            desired[lid] = copy.deepcopy(lc_dict)

        # Apply inflight removals
        inflight_removes = self._inflight_removals.get(provider_id, set())
        for lid in inflight_removes:
            desired.pop(lid, None)

        # Apply the current mutation on top
        if remove_lane_id:
            desired.pop(remove_lane_id, None)

        if add_lane:
            lid = str(add_lane.get("lane_id") or add_lane.get("model", ""))
            if lid:
                desired[lid] = copy.deepcopy(add_lane)

        return list(desired.values())

    # ------------------------------------------------------------------
    # Inflight desired-state tracking helpers
    # ------------------------------------------------------------------

    def _record_inflight_add(
        self,
        provider_id: int,
        lane_id: str,
        lane_config: dict[str, Any],
    ) -> None:
        """Record an inflight lane addition so subsequent builds include it."""
        if provider_id not in self._inflight_desired:
            self._inflight_desired[provider_id] = {}
        self._inflight_desired[provider_id][lane_id] = copy.deepcopy(lane_config)
        # If this lane was previously marked for removal, cancel that
        inflight_rm = self._inflight_removals.get(provider_id)
        if inflight_rm:
            inflight_rm.discard(lane_id)

    def _clear_inflight_add(self, provider_id: int, lane_id: str) -> None:
        """Clear inflight addition after registry commit or failure."""
        inflight = self._inflight_desired.get(provider_id)
        if inflight:
            inflight.pop(lane_id, None)

    def _record_inflight_removal(self, provider_id: int, lane_id: str) -> None:
        """Record an inflight lane removal so subsequent builds exclude it."""
        if provider_id not in self._inflight_removals:
            self._inflight_removals[provider_id] = set()
        self._inflight_removals[provider_id].add(lane_id)
        # If this lane was previously marked for addition, cancel that
        inflight_add = self._inflight_desired.get(provider_id)
        if inflight_add:
            inflight_add.pop(lane_id, None)

    def _clear_inflight_removal(self, provider_id: int, lane_id: str) -> None:
        """Clear inflight removal after registry commit or failure."""
        inflight = self._inflight_removals.get(provider_id)
        if inflight:
            inflight.discard(lane_id)

    # ------------------------------------------------------------------
    # Per-lane action lock helpers
    # ------------------------------------------------------------------

    def _lane_lock(self, provider_id: int, lane_id: str) -> asyncio.Lock:
        """Get or create a per-lane lock for serializing operations."""
        key = (provider_id, lane_id)
        lock = self._lane_action_locks.get(key)
        if lock is None:
            lock = asyncio.Lock()
            self._lane_action_locks[key] = lock
        return lock

    # ------------------------------------------------------------------
    # Cold lane marking helpers
    # ------------------------------------------------------------------

    def _mark_lane_cold(self, provider_id: int, lane_id: str) -> None:
        """Pre-mark lane as cold so scheduler stops routing new requests."""
        self._marked_cold_lanes.add((provider_id, lane_id))
        self._registry.mark_lane_cold(provider_id, lane_id)
        logger.info(
            "Marked lane %s on worker=%s as cold (scheduler will exclude)",
            lane_id,
            self._facade.get_provider_name(provider_id) or provider_id,
        )

    def _unmark_lane_cold(self, provider_id: int, lane_id: str) -> None:
        """Restore lane to normal scheduling after aborted stop.

        A no-op while a sleep or stop still holds the mark (see
        _cold_mark_holds): the last one to let go clears it.
        """
        if self._cold_mark_holds.get((provider_id, lane_id)):
            return
        self._marked_cold_lanes.discard((provider_id, lane_id))
        self._registry.unmark_lane_cold(provider_id, lane_id)
        logger.info(
            "Unmarked lane %s on worker=%s as cold (scheduler routing restored)",
            lane_id,
            self._facade.get_provider_name(provider_id) or provider_id,
        )

    # Only for a worker that stays connected and never answers a command.
    COLD_MARK_SETTLE_TIMEOUT_S = 900.0
    # A worker pushes its status as soon as a sleep or stop has changed it; an
    # unchanged status is not pushed again, so this bounds the wait for one.
    COLD_MARK_STATUS_WAIT_S = 30.0
    COLD_MARK_STATUS_POLL_S = 0.5

    def _hold_lane_cold(self, provider_id: int, lane_id: str) -> None:
        """Mark a lane cold for a scope that clears it with _release_lane_cold.

        Every scope that takes a lane out of the rotation on its own (a manual
        drain, a benchmark reconfiguration, a KV cache reconfiguration) holds
        the mark, so a sleep or stop that ends meanwhile cannot clear it.
        """
        self._hold_cold_mark((provider_id, lane_id))
        self._mark_lane_cold(provider_id, lane_id)

    def _release_lane_cold(self, provider_id: int, lane_id: str) -> None:
        self._drop_cold_mark_hold((provider_id, lane_id))

    def _hold_cold_mark(self, key: tuple[int, str]) -> None:
        self._cold_mark_holds[key] = self._cold_mark_holds.get(key, 0) + 1

    def _drop_cold_mark_hold(self, key: tuple[int, str]) -> None:
        remaining = self._cold_mark_holds.get(key, 0) - 1
        if remaining > 0:
            self._cold_mark_holds[key] = remaining
            return
        self._cold_mark_holds.pop(key, None)
        self._unmark_lane_cold(*key)

    @staticmethod
    def _answer_refused(answer: Optional[asyncio.Future]) -> bool:
        """Whether the worker answered a lifecycle command with a refusal or a rollback."""
        if answer is None or not answer.done() or answer.cancelled() or answer.exception() is not None:
            return False  # no answer yet, or the session ended: the outcome is unknown
        message = answer.result()
        if not isinstance(message, dict):
            return False
        result = message.get("result")
        if not message.get("success", False):
            return True
        # A refusal can also travel in the payload of a delivered command.
        return isinstance(result, dict) and (result.get("ok") is False or bool(result.get("rolled_back")))

    async def settle_unload_attempt(
        self, provider_id: int, lane_id: str, attempt: float, answer: Optional[asyncio.Future]
    ) -> None:
        """Settle an unload attempt that did not end confirmed.

        Never sent (no answer to wait for): the lane stays, so record it
        again. Sent: the answer decides, also one that comes later.
        """
        if answer is None:
            await self.unload_refused(provider_id, lane_id, attempt)
        else:
            await self.settle_unload(provider_id, lane_id, attempt, answer)

    async def settle_unload(
        self, provider_id: int, lane_id: str, attempt: float, answer: Optional[asyncio.Future]
    ) -> None:
        """Record the lane again once the worker's answer shows the unload was refused.

        The answer may come long after the caller stopped waiting: until then
        the lane stays out of the records. An answer that never comes (the
        session ended) settles nothing; the lane leaves the records once gone.
        """
        if answer is None:
            return
        if answer.done():
            if self._answer_refused(answer):
                await self.unload_refused(provider_id, lane_id, attempt)
            return

        async def settle() -> None:
            try:
                await asyncio.shield(answer)
            except Exception:  # noqa: BLE001 — the outcome is unknown
                return
            if self._answer_refused(answer):
                await self.unload_refused(provider_id, lane_id, attempt)

        task = asyncio.get_running_loop().create_task(settle())
        settlers = self.__dict__.setdefault("_unload_settlers", set())
        settlers.add(task)
        task.add_done_callback(settlers.discard)

    def _track_lifecycle_command(self, provider_id: int, lane_id: str) -> Callable[[asyncio.Future], None]:
        def on_dispatched(answer: asyncio.Future) -> None:
            self._lifecycle_commands_sent[(provider_id, lane_id)] = answer

        return on_dispatched

    def _settle_cold_mark_in_background(self, key: tuple[int, str], answer: asyncio.Future) -> asyncio.Task:
        task = asyncio.get_running_loop().create_task(self._settle_cold_mark(key, answer))
        self._cold_mark_settlers.add(task)
        task.add_done_callback(self._cold_mark_settlers.discard)
        return task

    def release_lane_after_command(
        self, provider_id: int, lane_id: str, answer: Optional[asyncio.Future]
    ) -> Optional[asyncio.Task]:
        """Give back a hold of ``_hold_lane_cold`` once the lane's state shows what a command did.

        With the command sent, the hold stays until the worker's answer and a runtime status that reflects it
        have arrived (see ``_settle_cold_mark``): the worker sends the answer apart from its status, so a lane a
        failed restart removed would still be advertised the moment the answer came. Returns the task that
        releases the hold, or None when it was released at once because nothing was sent.
        """
        if answer is None:
            self._release_lane_cold(provider_id, lane_id)
            return None
        return self._settle_cold_mark_in_background((provider_id, lane_id), answer)

    async def _settle_cold_mark(self, key: tuple[int, str], answer: asyncio.Future) -> None:
        """Let go of a sleep's or stop's hold on the cold mark once its outcome is known.

        Runs for an action that ended without seeing its outcome confirmed:
        it was cancelled, its command timed out, or the confirmation poll gave
        up. The worker carries the command through regardless, and it may not
        even have started it yet, because it runs commands one at a time.
        Until the worker answers, or the session ends and takes the command
        with it, the lane may be about to sleep or go away.

        The answer alone is not enough either: the worker sends it separately
        from its status, and even a status that arrives after the answer can
        hold lanes sampled before the command. The hold lasts until a status
        that reflects the command (see LogosNodeRuntimeRegistry.reflects_command)
        or one that already shows the lane asleep or gone. From then on the
        worker's own state decides whether the lane is routable.
        """
        provider_id, lane_id = key
        try:
            try:
                reply = await asyncio.wait_for(asyncio.shield(answer), timeout=self.COLD_MARK_SETTLE_TIMEOUT_S)
            except asyncio.TimeoutError:
                logger.error(
                    "Worker %s never answered the command for lane %s in %.0fs; restoring routing",
                    self._facade.get_provider_name(provider_id) or provider_id,
                    lane_id,
                    self.COLD_MARK_SETTLE_TIMEOUT_S,
                )
                return
            except Exception:  # noqa: BLE001 — the session ended, and the command with it
                return
            answered_at = time.monotonic()
            while time.monotonic() - answered_at < self.COLD_MARK_STATUS_WAIT_S:
                if self._registry.reflects_command(provider_id, reply):
                    return
                snapshot = self._registry.peek_runtime_snapshot(provider_id) or {}
                lanes = (snapshot.get("runtime") or {}).get("lanes") or []
                lane = next((item for item in lanes if isinstance(item, dict) and item.get("lane_id") == lane_id), None)
                if lane is None or lane.get("runtime_state") == "sleeping":
                    return
                await asyncio.sleep(self.COLD_MARK_STATUS_POLL_S)
        finally:
            self._drop_cold_mark_hold(key)

    def is_lane_marked_cold(self, provider_id: int, lane_id: str) -> bool:
        """Check if a lane is pre-marked as cold (for scheduler exclusion)."""
        return (provider_id, lane_id) in self._marked_cold_lanes

    # ------------------------------------------------------------------
    # Demand-preemptive drain helpers
    # ------------------------------------------------------------------

    # Drain smoothing: minimum queue depth before a drain is considered.
    # The work comparison (target_work > busy_work) is the primary
    # anti-thrashing mechanism — active requests on the incumbent count
    # as work, providing natural inertia against premature displacement.
    DRAIN_MIN_TARGET_QUEUE = 2  # target needs ≥2 queued before drain

    def _should_initiate_drain(
        self,
        provider_id: int,
        busy_lane: LaneSchedulerSignals,
        target: LaneSchedulerSignals,
        profiles: dict[str, "ModelProfile"],
    ) -> bool:
        """Decide whether to drain a busy lane so another model can load.

        Three logical gates (all must pass):

        0. **Tenure**: if the busy lane loaded/woke recently (within
           LANE_MIN_TENURE_SECONDS), don't drain it — let it serve its
           queue first.  Without this, a freshly-woken model gets drained
           before processing a single request.

        1. **Queue minimum**: target must have ≥ DRAIN_MIN_TARGET_QUEUE
           requests waiting.  This prevents draining for a single stray
           request that would finish quickly once the model wakes anyway.

        2. **Work comparison**: target_work > busy_remaining_queue.  Only
           the incumbent's unserved queue competes — active requests are
           in-progress and will finish regardless.

        Plus one physical constraint:
        3. GPU overlap — must share at least one GPU.

        VRAM feasibility is NOT checked here — it would block multi-lane
        drain where no single lane frees enough by itself.  Coverage is
        handled by _best_reclaim_plan() in _next_request_reclaim_action.
        """
        if not self._drains_before_sleep():
            return False
        # 0. Tenure: recently loaded/woken lanes are protected
        lane_key = (provider_id, busy_lane.lane_id)
        # In-flight reservation means a wake/load is still completing
        if self._vram_ledger.has_active_reservation(provider_id, busy_lane.lane_id):
            logger.info(
                "Drain skip lane=%s: in-flight VRAM reservation",
                busy_lane.lane_id,
            )
            return False
        loaded_at = self._lane_loaded_at.get(lane_key)
        if loaded_at is not None:
            tenure_elapsed = time.time() - loaded_at
            min_tenure = self._get_effective_tenure(
                provider_id=provider_id,
                model_name=busy_lane.model_name,
            )
            if tenure_elapsed < min_tenure:
                logger.info(
                    "Drain skip lane=%s: tenure %.1f/%.1fs",
                    busy_lane.lane_id,
                    tenure_elapsed,
                    min_tenure,
                )
                return False

        # 1. Queue minimum: don't drain for trivial backlog
        all_lanes = self._safe_get_lanes(provider_id)
        target_work = self._get_queue_depth_for_model(
            provider_id,
            target.model_name,
            all_lanes,
        )
        if target_work < self.DRAIN_MIN_TARGET_QUEUE:
            logger.info(
                "Drain skip lane=%s: target_work=%d < min_queue=%d",
                busy_lane.lane_id,
                target_work,
                self.DRAIN_MIN_TARGET_QUEUE,
            )
            return False

        # 2. Work comparison: target queue must exceed busy lane's remaining
        #    queue to justify preempting active work.  Uses queue depth (current
        #    need) instead of _effective_demand to avoid DemandTracker score
        #    asymmetry (loaded models accumulate history, queued models can't).
        busy_remaining = max(
            0,
            self._get_queue_depth_for_model(
                provider_id,
                busy_lane.model_name,
                all_lanes,
            )
            - busy_lane.active_requests,
        )
        if target_work <= busy_remaining:
            logger.info(
                "Drain skip lane=%s: target %s (work=%d) <= busy %s (remaining=%d)",
                busy_lane.lane_id,
                target.model_name,
                target_work,
                busy_lane.model_name,
                busy_remaining,
            )
            return False

        # 3. GPU overlap: busy lane must share GPUs with target
        target_gpu_ids = self._parse_gpu_device_ids(target.gpu_devices)
        busy_gpu_ids = self._parse_gpu_device_ids(busy_lane.gpu_devices)
        if target_gpu_ids and busy_gpu_ids and not (set(target_gpu_ids) & set(busy_gpu_ids)):
            logger.info(
                "Drain skip lane=%s: no GPU overlap (busy=%s, target=%s)",
                busy_lane.lane_id,
                busy_gpu_ids,
                target_gpu_ids,
            )
            return False

        # Gate 5 (VRAM feasibility) removed: the per-lane check blocked
        # multi-lane busy drain when no single lane frees enough by itself.
        # Coverage is handled by _best_reclaim_plan() which finds the minimum
        # subset of candidates that satisfies the shortfall.

        logger.info(
            "Drain approved: busy_lane=%s model=%s (remaining=%d, active=%d) " "→ target=%s (work=%d)",
            busy_lane.lane_id,
            busy_lane.model_name,
            busy_remaining,
            busy_lane.active_requests,
            target.model_name,
            target_work,
        )
        # NOTE: drain timestamp is recorded AFTER successful execution in
        # _record_confirmed_action_state, not here.
        return True

    # ------------------------------------------------------------------
    # VRAM ledger helpers
    # ------------------------------------------------------------------

    def _reserve_vram(
        self,
        provider_id: int,
        lane_id: str,
        operation: str,
        vram_mb: float,
        gpu_devices: str | None = None,
    ) -> str:
        """Create a VRAM reservation in the ledger.  Returns reservation_id."""
        return self._vram_ledger.reserve(
            provider_id,
            lane_id,
            operation,
            vram_mb,
            gpu_devices,
        )

    def _try_reserve_vram_atomic(
        self,
        provider_id: int,
        lane_id: str,
        operation: str,
        vram_mb: float,
        raw_available_mb: float,
        gpu_devices: str | None = None,
        per_gpu_free: dict[int, float] | None = None,
    ) -> str | None:
        """Atomic check-and-reserve.  Returns reservation_id or None."""
        return self._vram_ledger.try_reserve_atomic(
            provider_id,
            lane_id,
            operation,
            vram_mb,
            raw_available_mb,
            safety_margin=self.VRAM_SAFETY_MARGIN,
            gpu_devices=gpu_devices,
            per_gpu_free=per_gpu_free,
        )

    def _release_vram(self, reservation_id: str | None) -> None:
        """Release a VRAM reservation by ID (no-op if None)."""
        if reservation_id:
            self._vram_ledger.release(reservation_id)

    def get_pending_vram_mb(self, provider_id: int) -> float:
        """Get total VRAM committed by in-flight operations on a provider."""
        return self._vram_ledger.get_committed_mb(provider_id)

    # ------------------------------------------------------------------
    # Host-RAM accounting (parallel to the VRAM helpers above)
    # ------------------------------------------------------------------

    def _get_host_ram_available_mb(self, provider_id: int) -> float | None:
        """Read host_memory.available_mb from the runtime snapshot.

        Returns None when the worker has not reported host memory (e.g.
        pre-upgrade workers, or hosts without /proc/meminfo). Callers MUST
        skip the host-RAM headroom check when this returns None — failing
        open avoids a regression for older workers.
        """
        if self._registry is None:
            return None
        snap = self._registry.peek_runtime_snapshot(provider_id)
        if snap is None:
            return None
        runtime = snap.get("runtime") or {}
        hm = runtime.get("host_memory")
        if not isinstance(hm, dict):
            return None
        if hm.get("source") != "proc-meminfo":
            return None
        available = hm.get("available_mb")
        try:
            return float(available)
        except (TypeError, ValueError):
            return None

    def _fits_host_ram(self, provider_id: int, model_name: str, profile: ModelProfile | None) -> bool:
        """Check measured demand before choosing a worker or evicting any lanes."""
        projected = self._estimate_lane_host_ram_mb(
            provider_id, "", model_name, profile, runtime_state="cold", allow_disk_estimate=False
        )
        return projected <= 0 or self._check_host_ram_headroom_for_cold_load(provider_id, model_name, projected)[0]

    def _load_host_ram_mb(self, action: CapacityPlanAction, profile: ModelProfile | None) -> float:
        """Recheck the footprint at the TP of the lane being started or restored."""
        params = action.params or {}
        tp = (params.get("vllm_config") or {}).get("tensor_parallel_size")
        if not tp and action.restore:
            tp = len(self._parse_gpu_device_ids(params.get("gpu_devices")))
        estimate = self._estimate_lane_host_ram_mb(
            action.provider_id,
            action.lane_id,
            action.model_name,
            profile,
            runtime_state="cold",
            allow_disk_estimate=False,
            tp=tp,
        )
        return max(estimate, action.projected_host_ram_mb)

    def _release_host_ram(self, reservation_id: str | None) -> None:
        """Release a host-RAM reservation by ID (no-op when None)."""
        if reservation_id:
            self._host_ram_ledger.release(reservation_id)

    def get_pending_host_ram_mb(self, provider_id: int) -> float:
        """Get total host RAM committed by in-flight operations on a provider."""
        return self._host_ram_ledger.get_committed_mb(provider_id)

    def _estimate_lane_host_ram_mb(
        self,
        provider_id: int,
        lane_id: str,
        model_name: str,
        profile: "ModelProfile | None",
        runtime_state: str | None = None,
        *,
        allow_disk_estimate: bool = True,
        tp: int | None = None,
    ) -> float:
        """Project a lane's host-RAM footprint for ledger reservations.

        Order of preference:
          1. The lane's last-measured host_ram_mb in the runtime snapshot
             (the worker reports PSS across the process tree).
          2. For cold loads: the high-water mark across live same-model lanes
             on this provider (sticky EngineCore shm grows with uptime and
             is not cleared by sleep→wake — a fresh replica of a heavy model
             should be gated against that ceiling, not only disk size).
          3. The model profile estimate, including the selected TP. Only
             callers that already use a disk-size fallback enable it.
          4. Zero — caller treats as "unknown" and skips the gate.

        *runtime_state* is used only for cold-load paths where the lane does
        not yet exist; ignored otherwise.
        """
        if runtime_state != "cold":
            measured = self._lane_host_ram_from_snapshot(provider_id, lane_id)
            if measured > 0:
                return measured

        profile_estimate = profile_host_ram_mb(profile, tp)
        if not profile_estimate and allow_disk_estimate:
            disk_size = getattr(profile, "disk_size_bytes", None)
            if disk_size and disk_size > 0:
                profile_estimate = float(disk_size) / (1024 * 1024)

        if runtime_state == "cold":
            live_ceiling = self._max_model_host_ram_from_snapshot(provider_id, model_name)
            return max(profile_estimate, live_ceiling)

        return profile_estimate

    def _max_model_host_ram_from_snapshot(
        self,
        provider_id: int,
        model_name: str,
    ) -> float:
        """Max awake host_ram_mb among lanes serving *model_name* on a provider.

        Sticky awake growth means two replicas of the same calibrated profile
        are not equal on the host axis; the heaviest awake sibling is the
        planning ceiling for another cold load of that model. Sleeping lanes
        are skipped: their PSS includes sleep_l1 weight backups that are not
        the awake sticky-shm ceiling a new cold load is expected to grow into.
        """
        if self._registry is None or not model_name:
            return 0.0
        snap = self._registry.peek_runtime_snapshot(provider_id)
        if snap is None:
            return 0.0
        lanes = (snap.get("runtime") or {}).get("lanes") or []
        if not isinstance(lanes, list):
            return 0.0
        ceiling = 0.0
        for lane in lanes:
            if not isinstance(lane, dict):
                continue
            if str(lane.get("model") or "") != model_name:
                continue
            if str(lane.get("sleep_state") or "") == "sleeping":
                continue
            if str(lane.get("runtime_state") or "") == "sleeping":
                continue
            try:
                measured = float(lane.get("host_ram_mb") or 0.0)
            except (TypeError, ValueError):
                continue
            if measured > ceiling:
                ceiling = measured
        return ceiling

    def _lane_host_ram_from_snapshot(
        self,
        provider_id: int,
        lane_id: str,
    ) -> float:
        """Look up an existing lane's measured host_ram_mb in the snapshot."""
        if self._registry is None:
            return 0.0
        snap = self._registry.peek_runtime_snapshot(provider_id)
        if snap is None:
            return 0.0
        lanes = (snap.get("runtime") or {}).get("lanes") or []
        if not isinstance(lanes, list):
            return 0.0
        for lane in lanes:
            if not isinstance(lane, dict):
                continue
            if lane.get("lane_id") != lane_id:
                continue
            try:
                return float(lane.get("host_ram_mb") or 0.0)
            except (TypeError, ValueError):
                return 0.0
        return 0.0

    def _get_per_gpu_free(self, provider_id: int) -> dict[int, float] | None:
        """Read per-GPU free memory from the runtime snapshot.

        Returns a dict mapping device_id (int) → free_mb, or None if the
        snapshot is unavailable.
        """
        if self._registry is None:
            return None
        snap = self._registry.peek_runtime_snapshot(provider_id)
        if snap is None:
            return None
        devices_info = (snap.get("runtime") or {}).get("devices") or {}
        device_list = devices_info.get("devices") or []
        if not isinstance(device_list, list) or not device_list:
            return None
        result: dict[int, float] = {}
        for dev in device_list:
            if not isinstance(dev, dict):
                continue
            # Prefer extra["index"] (integer GPU index set by the GPU collector).
            # device_id is the nvidia-smi UUID string (e.g. "GPU-abc123-..."),
            # not parseable as an integer, so we cannot use it directly.
            extra = dev.get("extra") or {}
            raw_id = extra.get("index")
            if raw_id is None:
                # Fallback: try device_id in case it's a plain integer string
                raw_id = dev.get("device_id", -1)
            try:
                dev_id = int(raw_id)
            except (ValueError, TypeError):
                continue
            if dev_id < 0:
                continue
            free_mb = float(dev.get("memory_free_mb", 0) or 0)
            if free_mb <= 0:
                total_mb = float(dev.get("memory_total_mb", 0) or 0)
                used_mb = float(dev.get("memory_used_mb", 0) or 0)
                if total_mb > 0 and used_mb >= 0:
                    free_mb = max(total_mb - used_mb, 0.0)
            free_mb = self._vram_ledger.get_gpu_consumable_available_mb(
                provider_id,
                dev_id,
                free_mb,
            )
            result[dev_id] = free_mb
        return result if result else None

    def _get_per_gpu_total(self, provider_id: int) -> dict[int, float] | None:
        """Read per-GPU total memory (MB) from the runtime snapshot.

        Mirrors _get_per_gpu_free's device parsing. Used to size the vLLM
        GMU-floor reservation (VLLM_GMU_FLOOR × total) per GPU during placement.
        """
        if self._registry is None:
            return None
        snap = self._registry.peek_runtime_snapshot(provider_id)
        if snap is None:
            return None
        device_list = ((snap.get("runtime") or {}).get("devices") or {}).get("devices") or []
        if not isinstance(device_list, list) or not device_list:
            return None
        result: dict[int, float] = {}
        for dev in device_list:
            if not isinstance(dev, dict):
                continue
            raw_id = (dev.get("extra") or {}).get("index")
            if raw_id is None:
                raw_id = dev.get("device_id", -1)
            try:
                dev_id = int(raw_id)
            except (ValueError, TypeError):
                continue
            if dev_id < 0:
                continue
            total_mb = float(dev.get("memory_total_mb", 0) or 0)
            if total_mb > 0:
                result[dev_id] = total_mb
        return result if result else None

    def _runtime_dict_for_provider(self, provider_id: int) -> dict:
        if self._registry is None:
            return {}
        snap = self._registry.peek_runtime_snapshot(provider_id)
        if not isinstance(snap, dict):
            return {}
        runtime = snap.get("runtime") if isinstance(snap.get("runtime"), dict) else snap
        return runtime if isinstance(runtime, dict) else {}

    def _startup_gmu_entry_for_model(self, provider_id: int, model_name: str) -> dict:
        """Worker-published ``startup_gmu_by_model`` entry, or {}."""
        by_model = self._runtime_dict_for_provider(provider_id).get("startup_gmu_by_model")
        if not isinstance(by_model, dict):
            return {}
        entry = by_model.get(model_name)
        return dict(entry) if isinstance(entry, dict) else {}

    def _configured_vllm_for_model(self, provider_id: int, model_name: str) -> dict:
        """Worker-published explicit vLLM knobs for ``model_name``, or {}."""
        by_model = self._runtime_dict_for_provider(provider_id).get("configured_vllm_by_model")
        if not isinstance(by_model, dict):
            return {}
        entry = by_model.get(model_name)
        return dict(entry) if isinstance(entry, dict) else {}

    def _live_lane_gmu(self, provider_id: int, model_name: str) -> Optional[float]:
        """GMU from an existing lane of ``model_name`` on this worker, if set."""
        runtime = self._runtime_dict_for_provider(provider_id)
        lanes = runtime.get("lanes")
        if not isinstance(lanes, list):
            return None
        for lane in lanes:
            if not isinstance(lane, dict) or lane.get("model") != model_name:
                continue
            cfg = lane.get("lane_config") or lane.get("vllm_config") or {}
            if isinstance(cfg, dict) and "vllm_config" in cfg:
                cfg = cfg.get("vllm_config") or {}
            if not isinstance(cfg, dict):
                continue
            raw = cfg.get("gpu_memory_utilization")
            if raw is None:
                continue
            try:
                value = float(raw)
            except (TypeError, ValueError):
                continue
            if value > 0:
                return value
        return None

    def _startup_gmu_for_model(
        self,
        provider_id: Optional[int],
        model_name: Optional[str],
        profile: Optional["ModelProfile"] = None,
    ) -> Optional[float]:
        """Admission GMU for a cold EngineCore request_memory check.

        Prefer worker-published ``startup_gmu_by_model`` (configured / derived /
        default — never mislabeled as observed). Fallbacks: explicit
        configured_vllm override, live lane config, profile observed/min
        fields. When nothing is known, admit against the worker's fallback
        (``FALLBACK_GMU`` = 0.9), which it passes to vLLM explicitly. An empty configured map does
        **not** imply the auto-derive floor 0.5.
        """
        if provider_id is not None and model_name:
            published = self._startup_gmu_entry_for_model(provider_id, model_name)
            raw = published.get("gpu_memory_utilization")
            if raw is not None:
                try:
                    value = float(raw)
                except (TypeError, ValueError):
                    value = None
                if value is not None and value > 0:
                    return value
            configured = self._configured_vllm_for_model(provider_id, model_name)
            raw = configured.get("gpu_memory_utilization")
            if raw is not None:
                try:
                    value = float(raw)
                except (TypeError, ValueError):
                    value = None
                if value is not None and value > 0:
                    return value
            live = self._live_lane_gmu(provider_id, model_name)
            if live is not None:
                return live

        if profile is not None:
            best: Optional[float] = None
            for attr in (
                "observed_gpu_memory_utilization",
                "min_gpu_memory_utilization_to_load",
                "gpu_memory_utilization",
            ):
                raw = getattr(profile, attr, None)
                if raw is None:
                    continue
                try:
                    value = float(raw)
                except (TypeError, ValueError):
                    continue
                if value > 0:
                    best = value if best is None else max(best, value)
            if best is not None:
                return best

        # No published/override/profile pin: the worker starts with its fallback.
        return float(self.FALLBACK_GMU)

    def _cold_start_per_gpu_need_mb(
        self,
        footprint_per_gpu_mb: float,
        gpu_total_mb: float,
        profile: Optional["ModelProfile"] = None,
        *,
        provider_id: Optional[int] = None,
        model_name: Optional[str] = None,
        gmu: Optional[float] = None,
    ) -> float:
        """Per-GPU free VRAM a cold vLLM start must see before spawn.

        Takes the max of the resident footprint (weights + explicit KV) and
        the startup GMU reservation, then adds cold-start headroom. The new
        CUDA context consumes memory before the engine checks its reservation. Wake paths must
        not call this — sleeping weights already hold the allocator pool and
        re-applying the GMU gate over-restricts wakes.
        """
        footprint_need = float(footprint_per_gpu_mb) + self.PER_GPU_COLD_START_MB
        if gpu_total_mb <= 0:
            return footprint_need
        if gmu is None:
            gmu = self._startup_gmu_for_model(provider_id, model_name, profile)
        if gmu is None or gmu <= 0:
            return footprint_need
        return max(float(footprint_per_gpu_mb), float(gmu) * float(gpu_total_mb)) + self.PER_GPU_COLD_START_MB

    def _select_cold_load_gpus(
        self,
        provider_id: int,
        profile: Optional["ModelProfile"],
        load_cost_mb: float,
        tp: int = 1,
        *,
        per_gpu_free: Optional[dict[int, float]] = None,
        required_gpus: Optional[tuple[int, ...]] = None,
        model_name: Optional[str] = None,
    ) -> Optional[tuple[int, ...]]:
        """Choose a feasible GPU set for a cold load, or None if none fits.

        When ``required_gpus`` is set (action params / sticky placement), that
        exact set is checked: wrong length vs TP, unknown ids, or any card
        below its own ``max(footprint, gmu×total)`` need → reject. When
        unspecified, every physical card is filtered by its own need, then a
        TP-sized feasible set is chosen (mixed-size nodes must not falsely
        reject a smaller card that clears its own GMU reservation). Missing
        per-GPU telemetry returns ``None`` (caller decides fall-open policy).
        """
        tp = max(int(tp or 1), 1)
        free_map = dict(per_gpu_free) if per_gpu_free is not None else self._get_per_gpu_free(provider_id)
        if not free_map:
            return None
        per_gpu_total = self._get_per_gpu_total(provider_id) or {}
        footprint_per_gpu = float(load_cost_mb) / float(tp)
        gmu = self._startup_gmu_for_model(
            provider_id,
            model_name or (getattr(profile, "model_name", None) if profile else None),
            profile,
        )

        def _need(gpu_id: int) -> float:
            return self._cold_start_per_gpu_need_mb(
                footprint_per_gpu,
                per_gpu_total.get(gpu_id, 0.0),
                profile,
                provider_id=provider_id,
                model_name=model_name,
                gmu=gmu,
            )

        if required_gpus is not None:
            if len(required_gpus) != tp:
                return None
            if any(gpu_id not in free_map for gpu_id in required_gpus):
                return None
            if any(free_map[gpu_id] < _need(gpu_id) for gpu_id in required_gpus):
                return None
            return tuple(required_gpus)

        feasible = [gpu_id for gpu_id, free_mb in free_map.items() if free_mb >= _need(gpu_id)]
        if len(feasible) < tp:
            return None
        # Prefer more free headroom above each card's own need.
        feasible.sort(key=lambda gpu_id: free_map[gpu_id] - _need(gpu_id), reverse=True)
        return tuple(sorted(feasible[:tp]))

    def _restore_gpu_candidates(self, action, previous, free):
        """Move a historical placement only within a worker-confirmed pool of equivalent cards."""
        config = (action.params or {}).get("vllm_config") or {}
        env = config.get("env_overrides") or {}
        # Visible-device overrides change physical numbering. Parallel layouts
        # beyond simple tensor parallelism need their own placement evidence.
        if (
            self._kept_asleep(action.provider_id)
            or "CUDA_VISIBLE_DEVICES" in env
            or env.get("CUDA_DEVICE_ORDER", "PCI_BUS_ID") != "PCI_BUS_ID"
            or any(config.get(key, 1) != 1 for key in ("pipeline_parallel_size", "data_parallel_size"))
            or config.get("tensor_parallel_size", len(previous)) != len(previous)
        ):
            return {}
        runtime = self._runtime_dict_for_provider(action.provider_id)
        pool = (runtime.get("restore_gpu_pool_by_model") or {}).get(action.model_name, [])
        names = {
            int(device["extra"]["index"]): device.get("name")
            for device in (runtime.get("devices") or {}).get("devices", [])
            if str((device.get("extra") or {}).get("index", "")).isdigit()
        }
        kinds = {names.get(gpu) for gpu in previous}
        if len(kinds) != 1 or not all(kinds):
            return {}
        return {gpu: free[gpu] for gpu in pool if gpu in free and names.get(gpu) in kinds}

    def _gpus_can_admit_cold_load(
        self,
        provider_id: int,
        profile: Optional["ModelProfile"],
        load_cost_mb: float,
        tp: int = 1,
        *,
        per_gpu_free: Optional[dict[int, float]] = None,
        required_gpus: Optional[tuple[int, ...]] = None,
        model_name: Optional[str] = None,
    ) -> bool:
        """True when a feasible GPU set exists for a cold load.

        Missing per-GPU telemetry falls open so single-GPU / Metal / legacy
        paths keep working — that is an explicit lack of physical placement
        data, not a silent invent of free VRAM.
        """
        free_map = per_gpu_free if per_gpu_free is not None else self._get_per_gpu_free(provider_id)
        if not free_map:
            return True
        return (
            self._select_cold_load_gpus(
                provider_id,
                profile,
                load_cost_mb,
                tp=tp,
                per_gpu_free=free_map,
                required_gpus=required_gpus,
                model_name=model_name,
            )
            is not None
        )

    def _lane_gpu_devices_str(
        self,
        provider_id: int,
        lane_id: str,
    ) -> str | None:
        """Get the gpu_devices string for an existing lane from the runtime snapshot."""
        lanes = self._safe_get_lanes(provider_id)
        for lane in lanes:
            if lane.lane_id == lane_id:
                return lane.gpu_devices
        return None

    async def _execute_action_with_confirmation(
        self,
        action: CapacityPlanAction,
        timeout_seconds: float = 60.0,
        deadline: Optional[float] = None,
    ) -> bool:
        """Execute action and wait for worker status to confirm expected state.

        Returns True if confirmed, False if timeout.

        ``deadline`` (an absolute monotonic clock reading) caps every step of
        the run — the reclaim drain, the command, the confirmation — by the
        time left until then, so a caller that already spent time on this
        action (the manual drain spends its endpoint budget on the strict
        wait first) cannot be outrun by the per-step budgets. Without one the
        per-step budgets apply unchanged.

        Every load outcome — a manual one, a planned one, a cold load —
        passes through this point, so this is also where a manual outcome
        riding on the lane (see _settle_manual_load_outcome) learns its
        terminal state: a failure of a planner-owned load of the model must
        reach the operator's poll as well.

        A sleep or stop marks its lane cold for as long as it runs and no
        longer, whatever its outcome. Once it has ended, the worker's own
        state keeps a sleeping or removed lane out of the rotation. A mark
        left behind would only be cleared by a confirmed planner wake, so a
        lane woken any other way (the panel's wake button, a wake confirmed
        after its poll gave up) would report itself loaded and idle while the
        scheduler never picks it.

        The exception is an action that sent its command but ends without
        the outcome confirmed: cancelled, its command timed out, or the
        confirmation poll gave up. The worker carries the command through
        regardless, so the mark stays until the outcome is known (see
        _settle_cold_mark). Every such command, and every sleep or stop still
        running, holds the mark; it is cleared when the last one lets go.
        """
        if (
            action.action in {"stop", "sleep_l1", "sleep_l2", "reconfigure_kv_cache"}
            and benchmark_reservations.owner(action.provider_id, action.model_name) is not None
        ):
            return False
        if action.restore and not self._restore_lock_holds(action):
            logger.info(
                "Skipping %s of lane %s on worker=%s: the lock that planned it changed",
                action.action,
                action.lane_id,
                self._facade.get_provider_name(action.provider_id) or action.provider_id,
            )
            return False
        if self.is_worker_locked(action.provider_id) and not (
            action.operator_initiated or action.restore or MAINTENANCE_RECOVERY.get()
        ):
            # Last line of defence for a locked worker, as below for a locked
            # lane: whatever planned this, nothing changes there on its own.
            logger.info(
                "Skipping %s of lane %s on worker=%s: the worker is locked",
                action.action,
                action.lane_id,
                self._facade.get_provider_name(action.provider_id) or action.provider_id,
            )
            return False
        unload_attempt: Optional[float] = None
        if action.action == "stop" and action.operator_initiated:
            try:
                unload_attempt = await self.forget_restored_lane(action.provider_id, action.lane_id)
            except RestoreRecordError as exc:
                logger.warning("Skipping stop of lane %s: %s", action.lane_id, exc)
                self.record_lane_action_failure(action.provider_id, action.lane_id, str(exc))
                return False
        key = (action.provider_id, action.lane_id)
        marks_cold = action.action in ("sleep_l1", "sleep_l2", "stop")
        if marks_cold and not action.operator_initiated and self.is_lane_locked(action.provider_id, action.lane_id):
            # Last line of defence: the planning passes skip locked lanes, but
            # a path that does not (or a lock taken after planning) must not
            # sleep or unload a lane an operator locked warm.
            logger.info(
                "Skipping %s of lane %s on worker=%s: the lane is locked warm",
                action.action,
                action.lane_id,
                self._facade.get_provider_name(action.provider_id) or action.provider_id,
            )
            return False
        confirmed = False
        if marks_cold:
            self._hold_cold_mark(key)
        try:
            confirmed = await self._execute_action_core(action, timeout_seconds=timeout_seconds, deadline=deadline)
            sent = key in self._lifecycle_commands_sent
            if action.restore and action.action == "sleep_l1" and (confirmed or sent):
                # The sleep went to the worker: the re-sleep is settled,
                # whatever its outcome. One that never went out stays due.
                await self._mark_resleep(action.provider_id, set_on=set(), set_off={action.lane_id})
        finally:
            if unload_attempt is not None and not confirmed:
                # Also when cancelled (during the drain, or waiting to send):
                # an attempt left unsettled would keep the live lane out of
                # the records for good. Shielded, so it completes regardless.
                await asyncio.shield(
                    self.settle_unload_attempt(
                        action.provider_id, action.lane_id, unload_attempt, self._lifecycle_commands_sent.get(key)
                    )
                )
            if marks_cold:
                answer = self._lifecycle_commands_sent.pop(key, None)
                if answer is not None and not confirmed:
                    self._settle_cold_mark_in_background(key, answer)  # takes this action's hold over
                else:
                    self._drop_cold_mark_hold(key)
        if action.action == "load":
            self._settle_manual_load_outcome(action.provider_id, action.model_name, action.lane_id, confirmed)
        return confirmed

    async def _execute_action_core(
        self,
        action: CapacityPlanAction,
        timeout_seconds: float = 60.0,
        deadline: Optional[float] = None,
    ) -> bool:
        """The executor proper; see _execute_action_with_confirmation.

        ``deadline`` is threaded to the steps that would otherwise stack a
        full budget of their own (the reclaim drain, the worker command, the
        confirmation poll); the manual drain carries its endpoint budget in
        as one.
        """
        logger.info(
            "Executing capacity action: %s on lane %s (model=%s, worker=%s) — %s",
            action.action,
            action.lane_id,
            action.model_name,
            self._facade.get_provider_name(action.provider_id) or action.provider_id,
            action.reason,
        )

        # KV cache reconfiguration: mark cold (stop routing), sleep, reconfigure, unmark
        if action.action == "reconfigure_kv_cache":
            # Mark lane cold BEFORE sleeping so the scheduler immediately stops
            # routing new requests (prevents TOCTOU where requests land on a
            # lane that's about to sleep for KV reconfiguration).
            self._hold_lane_cold(action.provider_id, action.lane_id)
            try:
                logger.info(
                    "Sleeping lane %s before KV cache reconfigure (warm restart)",
                    action.lane_id,
                )
                await self._registry.send_command(
                    action.provider_id,
                    "sleep_lane",
                    {"lane_id": action.lane_id, "level": 1, "mode": "wait"},
                    timeout_seconds=120,
                )
            except Exception:
                logger.warning(
                    "Sleep before reconfigure failed for lane %s, proceeding with cold restart",
                    action.lane_id,
                    exc_info=True,
                )
            try:
                await self._registry.send_command(
                    action.provider_id,
                    "reconfigure_lane",
                    {"lane_id": action.lane_id, **action.params},
                    timeout_seconds=int(min(timeout_seconds, 120)),
                )
            except Exception as exc:
                logger.error(
                    "Failed to send reconfigure_lane for worker=%s model=%s lane=%s: %s",
                    self._facade.get_provider_name(action.provider_id) or action.provider_id,
                    action.model_name,
                    action.lane_id,
                    exc,
                )
                self._release_lane_cold(action.provider_id, action.lane_id)
                return False

            confirmed = await self._poll_confirmation(action, timeout_seconds)
            # Unmark cold after reconfigure completes (lane will be loaded/running again)
            self._release_lane_cold(action.provider_id, action.lane_id)
            if not confirmed:
                logger.warning(
                    "Confirmation timeout for reconfigure_kv_cache on lane %s after %.0fs",
                    action.lane_id,
                    timeout_seconds,
                )
            return confirmed

        # ----------------------------------------------------------
        # Track the VRAM reservation for this action.  load/wake
        # consume VRAM; sleep/stop free it (negative reservation).
        # ----------------------------------------------------------
        _reservation_id: str | None = action.vram_reservation_id
        host_reservation_id: str | None = None
        _profiles = self._safe_get_profiles(action.provider_id)
        _profile = _profiles.get(action.model_name)
        _capacity = self._safe_get_capacity(action.provider_id)
        # Resolve GPU device placement for per-GPU reservation tracking
        _lane_gpus = self._lane_gpu_devices_str(action.provider_id, action.lane_id)
        # For loads, gpu_devices may come from the action params
        if _lane_gpus is None and action.params:
            _lane_gpus = action.params.get("gpu_devices")
        _per_gpu_free = self._get_per_gpu_free(action.provider_id)
        # For TP>1 loads with no explicit GPU assignment, infer the target GPU set
        # so the per-GPU ledger is updated and concurrent loads on the same GPUs
        # see the committed VRAM.  vLLM selects the top-tp GPUs by free memory,
        # so we mirror that selection here.
        if _lane_gpus is None and action.action == "load" and _per_gpu_free:
            _tp = 1
            if action.params:
                _vllm_cfg = action.params.get("vllm_config") or {}
                if isinstance(_vllm_cfg, dict):
                    _tp = int(_vllm_cfg.get("tensor_parallel_size") or 1)
            if _tp > 1 and len(_per_gpu_free) >= _tp:
                _sorted_gpus = sorted(_per_gpu_free, key=lambda g: _per_gpu_free[g], reverse=True)
                _lane_gpus = ",".join(str(g) for g in _sorted_gpus[:_tp])

        # Sleep/wake are lightweight individual commands.
        # Load/stop use declarative apply_lanes (unless additive loads enabled).
        #
        # IMPORTANT: The entire action+poll block is wrapped in try/finally to
        # guarantee VRAM reservation release even on asyncio.CancelledError
        # (which is BaseException, not Exception, in Python 3.9+).  Without
        # this, a task cancellation during send_command would bypass the
        # per-action `except Exception` handlers and leak the reservation.
        try:
            if action.action in ("sleep_l1", "sleep_l2"):
                # Host-RAM precheck: vLLM's sleep op needs transient anonymous
                # allocations. On a swap-saturated worker (deioma incident:
                # swap 100% used, anonymous pages can't be evicted) sleep
                # cancels mid-flight and kills EngineCore, leading to a
                # multi-minute lane restart loop. Escalate to a full stop
                # instead — stop releases host RAM entirely, breaking the
                # cycle. The lane will cold-load again on next demand.
                _sleep_level = 1 if action.action == "sleep_l1" else 2
                host_ram_ok, eff_avail, required_mb = self._check_host_ram_headroom_for_sleep(
                    action.provider_id,
                    _sleep_level,
                    _profile,
                    lane_id=action.lane_id,
                )
                if not host_ram_ok:
                    logger.warning(
                        "Escalating %s → stop for lane %s on worker=%s: "
                        "host RAM headroom too low (effective_available=%.0fMB, required=%.0fMB)",
                        action.action,
                        action.lane_id,
                        self._facade.get_provider_name(action.provider_id) or action.provider_id,
                        eff_avail,
                        required_mb,
                    )
                    stop_action = CapacityPlanAction(
                        action="stop",
                        provider_id=action.provider_id,
                        lane_id=action.lane_id,
                        model_name=action.model_name,
                        reason=(
                            f"Escalated from {action.action}: host RAM headroom too low "
                            f"({eff_avail:.0f}MB < {required_mb:.0f}MB)"
                        ),
                        # An operator's sleep of a locked lane stays an operator
                        # action when it escalates, or the lock guard refuses it.
                        operator_initiated=action.operator_initiated,
                        # Not a restore: a lane unloaded here would only be
                        # put back and slept again, every cycle.
                    )
                    # The escalated stop keeps the caller's shared deadline:
                    # it spends the same pot the sleep was spending.
                    return await self._execute_action_with_confirmation(stop_action, timeout_seconds, deadline=deadline)

                # For request-time reclaim sleeps, mark the lane cold and drain
                # active requests BEFORE sending the sleep command.  Without this,
                # new requests can be routed to the lane between the idle check in
                # _next_request_reclaim_action and the actual sleep — those in-flight
                # streams get killed when the lane is subsequently stopped.
                #
                # Originally this guard only fired for "Request-time reclaim"
                # reasons. That left "Evicted for ... wake/load" (cycle's contention
                # path) unprotected — those races with scheduler dispatch can kill a
                # freshly-queued request with "Lane not routable (state=sleeping)".
                # Apply drain to *all* sleep_l1/sleep_l2 actions — the cost is bounded
                # by drain timeout, the alternative is dropped requests.
                _is_reclaim_sleep = action.action in ("sleep_l1", "sleep_l2")
                if _is_reclaim_sleep:
                    self._mark_lane_cold(action.provider_id, action.lane_id)
                    # A shared deadline (the manual drain carries its endpoint
                    # budget in) caps this wait by the time left on the call;
                    # an exhausted budget reads as "not drained" and aborts
                    # the sleep before any command is sent.
                    if self._drains_before_sleep() or action.operator_initiated:
                        drained = await self._drain_lane(
                            action.provider_id,
                            action.lane_id,
                            timeout_seconds=self._step_budget(
                                deadline, float((action.params or {}).get("_drain_budget_s", 60.0))
                            ),
                        )
                    else:
                        drained = self._lane_is_idle_now(action.provider_id, action.lane_id)
                    if not drained:
                        logger.warning(
                            "Cannot sleep lane %s for reclaim: active requests exceeded the drain budget",
                            action.lane_id,
                        )
                        return False
                    target_model = (action.params or {}).get("_drain_target_model")
                    if (
                        target_model
                        and self._get_queue_depth_for_model(
                            action.provider_id, target_model, self._safe_get_lanes(action.provider_id)
                        )
                        <= 0
                    ):
                        return False
                    if await self._locked_since_planning(action):
                        return False
                    # The lane is out of the rotation now, but a request the
                    # scheduler reserved for the model before the cold mark
                    # landed may still be on its way to this lane. If no other
                    # awake lane of the model can take it, sleeping now strands
                    # it until something wakes the lane again.
                    if not action.operator_initiated and self._model_inflight_without_other_lane(
                        action.provider_id, action.model_name, action.lane_id
                    ):
                        logger.info(
                            "Aborting %s of lane %s on worker=%s: requests reserved for %s " "have no other awake lane",
                            action.action,
                            action.lane_id,
                            self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            action.model_name,
                        )
                        return False

                # Sleeping frees VRAM: record a negative reservation so concurrent
                # load checks see the freed space immediately.
                if _reservation_id is None and _profile is not None:
                    current_vram = self._estimate_model_loaded_vram(_profile)
                    residual = float(_profile.sleeping_residual_mb or 0.0)
                    freed = max(current_vram - residual, 0.0)
                    if freed > 0:
                        _reservation_id = self._reserve_vram(
                            action.provider_id,
                            action.lane_id,
                            f"reclaim_{action.action}",
                            -freed,
                            gpu_devices=_lane_gpus,
                        )

                command_map = {
                    "sleep_l1": ("sleep_lane", {"lane_id": action.lane_id, "level": 1}),
                    "sleep_l2": ("sleep_lane", {"lane_id": action.lane_id, "level": 2}),
                }
                command_action, command_params = command_map[action.action]
                try:
                    await self._registry.send_command(
                        action.provider_id,
                        command_action,
                        command_params,
                        on_dispatched=self._track_lifecycle_command(action.provider_id, action.lane_id),
                        timeout_seconds=int(min(timeout_seconds, 120.0, self._step_budget(deadline, timeout_seconds))),
                    )
                except Exception as exc:
                    logger.error(
                        "Failed to send %s command for lane %s: %s",
                        action.action,
                        action.lane_id,
                        exc,
                    )
                    return False

            elif action.action == "wake":
                # Wake consumes VRAM: reserve the delta above sleeping residual.
                # E.g. model sleeping at 1.5 GB, fully loaded = 6 GB → reserve 4.5 GB.
                if _reservation_id is None and _profile is not None and _capacity is not None:
                    current_vram = self._estimate_model_loaded_vram(_profile)
                    residual = float(_profile.sleeping_residual_mb or 0.0)
                    wake_delta = max(current_vram - residual, 0.0)
                    if wake_delta > 0:
                        raw_avail = float(_capacity.available_vram_mb)
                        _reservation_id = self._try_reserve_vram_atomic(
                            action.provider_id,
                            action.lane_id,
                            "wake",
                            wake_delta,
                            raw_avail,
                            gpu_devices=_lane_gpus,
                            per_gpu_free=_per_gpu_free,
                        )
                        if _reservation_id is None:
                            logger.warning(
                                "VRAM reservation denied for wake of %s on lane %s "
                                "(need=%.0fMB avail=%.0fMB committed=%.0fMB gpus=%s)",
                                action.model_name,
                                action.lane_id,
                                wake_delta,
                                raw_avail,
                                self.get_pending_vram_mb(action.provider_id),
                                _lane_gpus or "unknown",
                            )
                            return False

                # Set loaded_at BEFORE sending the command so concurrent
                # ensure_capacity calls see tenure protection immediately.
                # Without this, there's a race: the worker transitions the
                # lane to "loaded" (visible in the runtime snapshot) but
                # _poll_confirmation hasn't run yet → _lane_loaded_at is
                # stale → a concurrent coroutine sleeps the freshly-woken
                # lane because it thinks tenure already expired.
                _wake_key = self._lane_key(action.provider_id, action.lane_id)
                self._lane_loaded_at[_wake_key] = time.time()

                try:
                    await self._registry.send_command(
                        action.provider_id,
                        "wake_lane",
                        {"lane_id": action.lane_id},
                        timeout_seconds=int(timeout_seconds),
                    )
                except Exception as exc:
                    self._mark_wake_failure(
                        action.provider_id,
                        action.lane_id,
                        details=str(exc),
                    )
                    logger.error(
                        "Failed to send wake command for worker=%s model=%s lane=%s: %s",
                        self._facade.get_provider_name(action.provider_id) or action.provider_id,
                        action.model_name,
                        action.lane_id,
                        exc,
                    )
                    return False

            elif action.action == "load":
                # The provider-wide in-flight reservation: a concurrent load
                # — a manual one, or a planned load of another model that
                # derived the same id — may already hold this lane id. The
                # worker keys lanes by id alone, so dispatching over it would
                # overwrite the lane the other one is bringing up (the
                # apply_lanes desired set is last-write-wins).
                if not self._claim_load_lane_id(action.provider_id, action.lane_id, action.model_name):
                    logger.warning(
                        "Skipping load of %s on worker=%s: lane %s is claimed by an in-flight load",
                        action.model_name,
                        self._facade.get_provider_name(action.provider_id) or action.provider_id,
                        action.lane_id,
                    )
                    self.record_lane_action_failure(
                        action.provider_id, action.lane_id, "another load is already using this lane"
                    )
                    return False
                if self._lane_exists_in_runtime(action.provider_id, action.lane_id):
                    logger.warning(
                        "Skipping load of %s on worker=%s: lane %s already exists in the runtime",
                        action.model_name,
                        self._facade.get_provider_name(action.provider_id) or action.provider_id,
                        action.lane_id,
                    )
                    self._release_load_lane_id(action.provider_id, action.lane_id)
                    # A load skipped because its lane already exists is a load
                    # that already happened: for a manual outcome riding on
                    # this lane, the operator's goal is met — the same reading
                    # the manual path's own lane-exists no-op applies.
                    if (self._runtime_lane_model(action.provider_id, action.lane_id) or "").lower() == (
                        action.model_name or ""
                    ).lower():
                        self._settle_manual_load_outcome(action.provider_id, action.model_name, action.lane_id, True)
                    return False
                # Reclaim or another load may have consumed the headroom since
                # planning. Reserve once for every load path, up to confirmation.
                host_mb = self._load_host_ram_mb(action, _profile)
                available_mb = self._get_host_ram_available_mb(action.provider_id) if host_mb > 0 else None
                if available_mb is not None:
                    host_reservation_id = self._host_ram_ledger.try_reserve_atomic(
                        action.provider_id,
                        action.lane_id,
                        "load",
                        host_mb,
                        raw_available_mb=available_mb,
                        safety_margin_mb=self.HOST_RAM_SAFETY_MARGIN_MB,
                    )
                    if host_reservation_id is None:
                        effective = available_mb - self.get_pending_host_ram_mb(action.provider_id)
                        headroom = max(effective - self.HOST_RAM_SAFETY_MARGIN_MB, 0)
                        self.record_lane_action_failure(
                            action.provider_id,
                            action.lane_id,
                            f"Not enough host RAM to load the model: {host_mb:.0f} MiB required, "
                            f"{headroom:.0f} MiB available after reservations.",
                        )
                        return False
                # Estimate VRAM and atomically reserve
                _estimated_load_vram = self._estimate_action_vram(action, _profile, _capacity) if _capacity else 0.0
                if _reservation_id is None and _estimated_load_vram > 0 and _capacity is not None:
                    raw_avail = float(_capacity.available_vram_mb)
                    _reservation_id = self._try_reserve_vram_atomic(
                        action.provider_id,
                        action.lane_id,
                        "load",
                        _estimated_load_vram,
                        raw_avail,
                        gpu_devices=_lane_gpus,
                        per_gpu_free=_per_gpu_free,
                    )
                    if _reservation_id is None:
                        # The aggregate check above passed but the per-GPU one
                        # did not (or no per-GPU data exists) — say which GPUs
                        # fell short, or this line reads as a bug: need <
                        # avail, yet the reservation was denied.
                        # Report the gate's effective numbers, not the raw
                        # snapshot: at provider level the gate compares
                        # needed against raw free minus what in-flight
                        # operations already committed (raw free can look
                        # sufficient while the reservation is correctly
                        # denied). Per-GPU, _get_per_gpu_free already returns
                        # the ledger-adjusted free the gate reads — use it
                        # directly, subtracting commitments again would
                        # under-report.
                        _vram = self._vram_ledger
                        effective_avail = _vram.get_effective_available_mb(action.provider_id, raw_avail)
                        gpu_free_parts: list[str] = []
                        if _per_gpu_free:
                            gpu_free_parts = [f"GPU {dev}: {free:.0f}MB" for dev, free in sorted(_per_gpu_free.items())]
                        tp_size = len(self._parse_gpu_device_ids(_lane_gpus)) if _lane_gpus else 0
                        per_gpu_need = (
                            _estimated_load_vram / tp_size * self.VRAM_SAFETY_MARGIN
                            if tp_size
                            else _estimated_load_vram * self.VRAM_SAFETY_MARGIN
                        )
                        reason = (
                            f"not enough free VRAM for this model: it needs "
                            f"~{_estimated_load_vram / 1024.0:.1f} GB in total"
                        )
                        if tp_size:
                            reason += f" (~{per_gpu_need / 1024.0:.1f} GB on each of {tp_size} GPUs)"
                        reason += f", but only {effective_avail / 1024.0:.1f} GB are effectively free on the worker"
                        if gpu_free_parts:
                            reason += " (" + ", ".join(gpu_free_parts) + ")"
                        reason += "."
                        self.record_lane_action_failure(action.provider_id, action.lane_id, reason)
                        _per_gpu_free_str = ", ".join(gpu_free_parts) or "unknown"
                        _per_gpu_detail = (
                            f" need-per-GPU={per_gpu_need:.0f}MB per-GPU-effective=[{_per_gpu_free_str}]"
                            if _per_gpu_free
                            else ""
                        )
                        logger.warning(
                            "VRAM reservation denied for load of %s: "
                            "need=%.0fMB effective_avail=%.0fMB "
                            "(raw=%.0fMB committed=%.0fMB) gpus=%s%s",
                            action.model_name,
                            _estimated_load_vram,
                            effective_avail,
                            raw_avail,
                            self.get_pending_vram_mb(action.provider_id),
                            _lane_gpus or "unknown",
                            _per_gpu_detail,
                        )
                        return False
                elif _reservation_id is None and _estimated_load_vram > 0:
                    # No capacity info — unconditional reservation as fallback
                    _reservation_id = self._reserve_vram(
                        action.provider_id,
                        action.lane_id,
                        "load",
                        _estimated_load_vram,
                        gpu_devices=_lane_gpus,
                    )

                if self._use_additive_loads:
                    try:
                        await self._registry.send_command(
                            action.provider_id,
                            "add_lane",
                            action.params,
                            timeout_seconds=int(max(timeout_seconds, self.LANE_LOAD_COMMAND_TIMEOUT_S)),
                            stale_after_seconds=360,
                        )
                        self._registry.update_desired_lane_add(
                            action.provider_id,
                            action.params,
                        )
                    except LogosNodeCommandError as exc:
                        # Worker rejected the load (e.g. no feasible GPU subset).
                        # Suppress retries on this lane until the cooldown
                        # expires so the planner cycle isn't blocked by the
                        # same unplaceable lane every tick.
                        logger.error(
                            "Failed to send add_lane for worker=%s model=%s lane=%s: %s",
                            self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            action.model_name,
                            action.lane_id,
                            exc,
                        )
                        self._mark_load_failure(
                            action.provider_id,
                            action.lane_id,
                            details=str(exc),
                        )
                        self.record_lane_action_failure(
                            action.provider_id, action.lane_id, f"the worker rejected the load: {exc}"
                        )
                        return False
                    except Exception as exc:
                        logger.error(
                            "Failed to send add_lane for worker=%s model=%s lane=%s: %s",
                            self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            action.model_name,
                            action.lane_id,
                            exc,
                        )
                        self.record_lane_action_failure(
                            action.provider_id, action.lane_id, f"the load command could not be sent: {exc}"
                        )
                        return False
                else:
                    new_lane = {"lane_id": action.lane_id, "model": action.model_name}
                    if action.params:
                        new_lane.update(action.params)

                    # Record inflight addition before building desired set
                    self._record_inflight_add(action.provider_id, action.lane_id, new_lane)

                    desired = self._build_desired_lane_set(
                        action.provider_id,
                        add_lane=new_lane,
                    )
                    try:
                        result = await self._registry.send_command(
                            action.provider_id,
                            "apply_lanes",
                            {"lanes": desired},
                            timeout_seconds=int(max(timeout_seconds, self.LANE_LOAD_COMMAND_TIMEOUT_S)),
                            stale_after_seconds=360,
                        )
                        rolled_back = isinstance(result, dict) and result.get("rolled_back")
                        if rolled_back:
                            logger.warning(
                                "apply_lanes rolled back for load of %s on worker=%s",
                                action.model_name,
                                self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            )
                            self._clear_inflight_add(action.provider_id, action.lane_id)
                            self.record_lane_action_failure(
                                action.provider_id,
                                action.lane_id,
                                "the worker accepted the load but rolled the lane change back",
                            )
                            return False
                        self._registry.update_desired_lanes(action.provider_id, desired)
                        # Inflight entry now committed to registry — clear it
                        self._clear_inflight_add(action.provider_id, action.lane_id)
                    except Exception as exc:
                        logger.error(
                            "Failed to send apply_lanes for load on worker=%s model=%s lane=%s: %s",
                            self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            action.model_name,
                            action.lane_id,
                            exc,
                        )
                        self._clear_inflight_add(action.provider_id, action.lane_id)
                        self.record_lane_action_failure(
                            action.provider_id, action.lane_id, f"the load command could not be sent: {exc}"
                        )
                        return False

            elif action.action == "stop":
                # Stop frees VRAM: record a negative reservation so concurrent
                # load checks see the freed space immediately.
                if _reservation_id is None and _profile is not None:
                    freed = self._estimate_model_loaded_vram(_profile)
                    if freed > 0:
                        _reservation_id = self._reserve_vram(
                            action.provider_id,
                            action.lane_id,
                            "reclaim_stop",
                            -freed,
                            gpu_devices=_lane_gpus,
                        )

                # Phase 3a: Pre-mark lane as cold so scheduler stops routing to it
                self._mark_lane_cold(action.provider_id, action.lane_id)

                # Phase 3b: Drain active requests — abort if drain fails.
                # As in the sleep branch, a carried-in deadline caps this wait
                # by the time left on the call, and an exhausted budget reads
                # as "not drained" and aborts the stop before any command is
                # sent.
                if self._drains_before_sleep() or action.operator_initiated:
                    drained = await self._drain_lane(
                        action.provider_id,
                        action.lane_id,
                        timeout_seconds=self._step_budget(
                            deadline, float((action.params or {}).get("_drain_budget_s", 60.0))
                        ),
                    )
                else:
                    drained = self._lane_is_idle_now(action.provider_id, action.lane_id)
                if not drained:
                    logger.warning(
                        "Cannot stop lane %s: active requests did not drain within timeout",
                        action.lane_id,
                    )
                    return False
                target_model = (action.params or {}).get("_drain_target_model")
                if (
                    target_model
                    and self._get_queue_depth_for_model(
                        action.provider_id, target_model, self._safe_get_lanes(action.provider_id)
                    )
                    <= 0
                ):
                    return False
                if await self._locked_since_planning(action):
                    return False

                if self._use_additive_loads:
                    try:
                        await self._registry.send_command(
                            action.provider_id,
                            "delete_lane",
                            {"lane_id": action.lane_id},
                            on_dispatched=self._track_lifecycle_command(action.provider_id, action.lane_id),
                            timeout_seconds=int(
                                min(timeout_seconds, 30.0, self._step_budget(deadline, timeout_seconds))
                            ),
                        )
                        self._registry.update_desired_lane_remove(
                            action.provider_id,
                            action.lane_id,
                        )
                    except Exception as exc:
                        logger.error(
                            "Failed to send delete_lane for worker=%s model=%s lane=%s: %s",
                            self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            action.model_name,
                            action.lane_id,
                            exc,
                        )
                        return False
                else:
                    # Record inflight removal before building desired set
                    self._record_inflight_removal(action.provider_id, action.lane_id)

                    desired = self._build_desired_lane_set(
                        action.provider_id,
                        remove_lane_id=action.lane_id,
                    )
                    try:
                        result = await self._registry.send_command(
                            action.provider_id,
                            "apply_lanes",
                            {"lanes": desired},
                            on_dispatched=self._track_lifecycle_command(action.provider_id, action.lane_id),
                            timeout_seconds=int(
                                min(timeout_seconds, 30.0, self._step_budget(deadline, timeout_seconds))
                            ),
                        )
                        rolled_back = isinstance(result, dict) and result.get("rolled_back")
                        if rolled_back:
                            logger.warning(
                                "apply_lanes rolled back for stop of %s on worker=%s",
                                action.lane_id,
                                self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            )
                            self._clear_inflight_removal(action.provider_id, action.lane_id)
                            return False
                        self._registry.update_desired_lanes(action.provider_id, desired)
                        self._clear_inflight_removal(action.provider_id, action.lane_id)
                    except Exception as exc:
                        logger.error(
                            "Failed to send apply_lanes for stop on worker=%s model=%s lane=%s: %s",
                            self._facade.get_provider_name(action.provider_id) or action.provider_id,
                            action.model_name,
                            action.lane_id,
                            exc,
                        )
                        self._clear_inflight_removal(action.provider_id, action.lane_id)
                        return False
            else:
                logger.warning("Unknown capacity action: %s", action.action)
                return False

            # Poll for confirmation — under the shared deadline, only with
            # the time still left on the call.
            confirmed = await self._poll_confirmation(action, self._step_budget(deadline, timeout_seconds))
        finally:
            # Release the in-flight lane-id claim (load actions claim it at
            # the top of their branch) — runs even on CancelledError/BaseException,
            # so a cancelled dispatch never pins the id.
            if action.action == "load":
                self._release_load_lane_id(action.provider_id, action.lane_id)
                self._release_host_ram(host_reservation_id)
            # Release VRAM reservation — runs even on CancelledError/BaseException.
            # The worker's actual VRAM usage is reflected in the next capacity snapshot.
            self._release_vram(_reservation_id)

        if not confirmed:
            if action.action == "wake":
                self._mark_wake_failure(
                    action.provider_id,
                    action.lane_id,
                    details="confirmation timeout",
                )
            elif action.action == "load":
                # Symmetric with the wake case: the worker accepted the load
                # but the lane never reached the loaded state. Without this
                # mark the per-lane cooldown stays empty and the next cycle
                # allocates a fresh suffix for a model this worker cannot
                # load.
                self._mark_load_failure(
                    action.provider_id,
                    action.lane_id,
                    details="confirmation timeout",
                )
                self.record_lane_action_failure(
                    action.provider_id,
                    action.lane_id,
                    f"the worker accepted the load but the lane did not reach the loaded state "
                    f"within {int(timeout_seconds)} s",
                )
            logger.warning(
                "Confirmation timeout for %s on lane %s after %.0fs",
                action.action,
                action.lane_id,
                timeout_seconds,
            )
        elif action.action in ("load", "wake"):
            # A lane that has come up is routable: it never inherits a mark
            # from an earlier action on the same lane_id (planner lane IDs are
            # deterministic from the model name). A sleep or stop the worker
            # has not answered yet keeps its hold: it may still put the lane
            # down after this.
            self._unmark_lane_cold(action.provider_id, action.lane_id)

        if confirmed and action.action in ("load", "wake") and self._on_state_change is not None:
            # Notify scheduler to reevaluate queued requests for this model
            try:
                self._on_state_change(action.model_name)
            except Exception:
                logger.debug(
                    "on_state_change callback failed for model %s",
                    action.model_name,
                    exc_info=True,
                )

        # After any confirmed reclaim, retry pending capacity for models whose
        # earlier fire-and-forget trigger failed — freed VRAM may now suffice.
        if confirmed and action.action in ("sleep_l1", "sleep_l2", "stop"):
            self._retry_pending_capacity(action.provider_id)

        return confirmed

    async def _poll_confirmation(self, action: CapacityPlanAction, timeout_seconds: float) -> bool:
        """Poll runtime snapshot until lane reaches expected state."""
        deadline = time.time() + timeout_seconds
        poll_interval = 2.0

        while time.time() < deadline:
            await asyncio.sleep(poll_interval)

            snap = self._registry.peek_runtime_snapshot(action.provider_id)
            if snap is None:
                continue

            runtime = snap.get("runtime") or {}
            lanes = runtime.get("lanes") or []
            if not isinstance(lanes, list):
                continue

            lane_dict = next(
                (lane for lane in lanes if isinstance(lane, dict) and lane.get("lane_id") == action.lane_id),
                None,
            )

            if self._check_expected_state(action, lane_dict):
                self._record_confirmed_action_state(action, time.time())
                logger.info(
                    "Confirmed %s on lane %s (model=%s)",
                    action.action,
                    action.lane_id,
                    action.model_name,
                )
                return True

        return False

    def _check_expected_state(self, action: CapacityPlanAction, lane: Optional[Dict[str, Any]]) -> bool:
        """Check if lane state matches expectation for the action."""
        if action.action in ("sleep_l1", "sleep_l2"):
            return lane is not None and lane.get("sleep_state") == "sleeping"
        if action.action == "wake":
            return lane is not None and lane.get("runtime_state") in (
                "loaded",
                "running",
            )
        if action.action == "stop":
            return lane is None  # Lane should be gone
        if action.action == "load":
            # Look for any lane with the model name in loaded/running state
            return lane is not None and lane.get("runtime_state") in (
                "loaded",
                "running",
            )
        if action.action == "reconfigure_kv_cache":
            return True  # Reconfiguration confirmed by command success
        return False

    def would_require_eviction(self, provider_id: int, model_name: str) -> bool:
        """Check if loading a model on a provider would require evicting another lane.

        Returns True if estimated model VRAM exceeds available free VRAM (with safety margin).
        Used by the ETTFT estimator to add eviction cost to cold-start scoring.
        Accounts for TP overhead when the model requires tensor parallelism.
        """
        capacity = self._safe_get_capacity(provider_id)
        if capacity is None:
            return False  # Can't tell, assume no eviction needed

        profile = self._safe_get_profiles(provider_id).get(model_name)
        estimated_mb: float
        if profile is not None:
            estimated_mb = self._estimate_model_loaded_vram(profile)
        else:
            from logos.sdi.models import _base_residency_from_bytes, _estimated_disk_size_bytes_from_model_name

            disk = _estimated_disk_size_bytes_from_model_name(model_name)
            base = _base_residency_from_bytes(disk)
            estimated_mb = float(base) if base else 4096.0

        # Add TP overhead if model uses tensor parallelism
        tp = int(profile.tensor_parallel_size or 0) if profile else 0
        if tp <= 1 and profile is not None:
            inferred = self._infer_tensor_parallel(profile, capacity, provider_id)
            if inferred and inferred > 1:
                tp = inferred
        if tp > 1:
            estimated_mb *= 1.0 + self.TP_OVERHEAD_RATIO

        available = float(capacity.available_vram_mb)
        return available < estimated_mb * self.VRAM_SAFETY_MARGIN

    def get_stats(self) -> dict:
        """Return planner state for debugging."""
        return {
            "enabled": self._enabled,
            "cycle_count": self._cycle_count,
            "cycle_seconds": self._cycle_seconds,
            "idle_lanes": {f"{pid}:{lid}": time.time() - since for (pid, lid), since in self._lane_idle_since.items()},
            "sleeping_lanes": {
                f"{pid}:{lid}": {
                    "sleep_seconds": time.time() - since,
                    "sleep_level": self._lane_sleep_level.get((pid, lid), 0),
                }
                for (pid, lid), since in self._lane_sleep_since.items()
            },
            "demand": self._demand.get_stats(),
        }
