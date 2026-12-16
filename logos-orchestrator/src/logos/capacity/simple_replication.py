"""Measure contention on ready lanes and compare it with replica startup time."""

from collections import Counter
from dataclasses import dataclass, field
from datetime import datetime
from math import isfinite

from logos.logosnode_snapshot import _LOGOSNODE_STATS_STALE_AFTER_SECONDS, _histogram_quantile_seconds
from logos.pipeline.ettft_estimator import ReadinessTier
from logos.pipeline.latency_store import LatencyStore
from logos.runtime_latency import HistogramDelta
from logos.sdi.models import LaneSchedulerSignals, ModelProfile

# Workers the scheduler allowed for an arrival, and its requested context.
Workload = tuple[frozenset[int], int]


def observed_at(runtime: dict, now: float) -> float | None:
    """Only a fresh engine sample counts. Counter updates can advance the runtime revision."""
    try:
        stamp = datetime.fromisoformat(runtime.get("timestamp"))
        if stamp.tzinfo is not None and abs(now - stamp.timestamp()) <= _LOGOSNODE_STATS_STALE_AFTER_SECONDS:
            return stamp.timestamp()
    except (ValueError, TypeError, OverflowError):
        pass
    return None


@dataclass(frozen=True)
class LaneLoad:
    worker: int
    lane: LaneSchedulerSignals
    window: int
    bookings: list[Workload]
    tpot: dict | None
    dispatch: int

    def slowdown(self, history: HistogramDelta) -> float:
        """Estimate the share of decode time above this engine's historical median."""
        typical = _histogram_quantile_seconds(history.previous, 0.5)
        previous = history.previous
        delta = history.observe(self.tpot)
        if not typical or not delta or set(delta) != set(previous) or history.previous["+Inf"] < previous["+Inf"]:
            return 0.0
        recent = _histogram_quantile_seconds(delta, 0.5)
        if not recent or not isfinite(recent) or recent <= typical:
            return 0.0
        return 1 - typical / recent


def pressure_by_worker(
    lanes: list[LaneLoad], queued: list[Workload], histories: dict
) -> tuple[Counter[int], dict[int, int]]:
    """Charge only eligible destinations. A clear peer can absorb work from a backed-up engine."""
    rates = Counter()
    contexts = {}
    clear = [load for load in lanes if not load.lane.queue_waiting]
    spare = []
    slow = []
    busy = Counter()
    for load in lanes:
        lane = load.lane
        # The dispatch step is additional headroom, not the engine's maximum concurrency.
        busy[load.worker] += max(lane.requests_running, lane.active_requests, len(load.bookings))
        factor = load.slowdown(histories.setdefault((load.worker, lane.lane_id), HistogramDelta()))
        if lane.queue_waiting:
            continue
        if factor and lane.requests_running > 1:
            slow.append((load, factor))
        elif load.dispatch > 0 or not lane.active_requests and not lane.requests_running:
            spare.append(load)

    def add(work: Workload, weight: float, peers: list[LaneLoad]) -> None:
        workers, context = work
        if any(peer.worker in workers and (not peer.window or peer.window >= context) for peer in peers):
            return
        for worker in workers:
            rates[worker] += weight
            contexts[worker] = max(context, contexts.get(worker, 0))

    # Each scheduler entry appears once, even when multiple workers could serve it.
    for work in queued:
        add(work, 1.0, [])

    def share(load, pressure, peers):
        # Without a booking there is no evidence for placing a copy on a different worker.
        bookings = load.bookings or [(frozenset({load.worker}), 0)]
        for work in bookings:
            add(work, pressure / len(bookings), peers)

    for load in lanes:
        if load.lane.queue_waiting:
            share(load, load.lane.queue_waiting, clear)
    for load, factor in slow:
        # Saturation can slow decoding before anyone queues. Discount this weaker
        # signal by current dispatch headroom. A single stream cannot be split.
        occupancy = busy[load.worker] / (busy[load.worker] + load.dispatch)
        share(load, (load.lane.requests_running - 1) * factor * occupancy, spare)
    return rates, contexts


@dataclass
class PressureWindow:
    """Integrate observed contention in request-seconds between fresh worker reports."""

    topology: frozenset = frozenset()
    timestamps: dict[int, float] = field(default_factory=dict)
    histories: dict[tuple[int, str], HistogramDelta] = field(default_factory=dict)
    rates: Counter[int] = field(default_factory=Counter)
    contexts: dict[int, int] = field(default_factory=dict)
    seconds: dict[int, float] = field(default_factory=dict)

    def observe(
        self, reports: dict[int, tuple[str, float]], lanes: list[LaneLoad], queued: list[Workload]
    ) -> dict[int, float]:
        topology = frozenset((load.worker, reports[load.worker][0], load.lane.lane_id) for load in lanes)
        stamps = {pid: ts for pid, (_, ts) in reports.items()}
        same = topology == self.topology
        if same:
            intervals = [ts - self.timestamps[pid] for pid, ts in stamps.items()]
            elapsed = min(intervals)
            if elapsed <= 0:
                return {}
            if max(intervals) > _LOGOSNODE_STATS_STALE_AFTER_SECONDS:
                same = False
        if not same:
            self.histories.clear()
            elapsed = 0.0
        rates, self.contexts = pressure_by_worker(lanes, queued, self.histories)
        # Only credit load present at both ends of this interval. A new lane
        # changes the capacity, so observe its effect before spending any more.
        self.seconds = {
            pid: self.seconds[pid] + elapsed * min(rate, self.rates[pid]) if same and pid in self.seconds else 0.0
            for pid, rate in rates.items()
        }
        self.topology, self.timestamps, self.rates = topology, stamps, rates
        return {pid: seconds for pid, seconds in self.seconds.items() if seconds > 0}


def activation_seconds(store: LatencyStore, model: str, pid: int, profile: ModelProfile, wake: bool) -> float:
    """Prefer observed worker timings, then calibration, then the scheduler's startup prior."""
    tier = ReadinessTier.SLEEPING if wake else ReadinessTier.COLD
    calibrated = profile.wake_from_sleep_time_s if wake else profile.cold_load_time_s
    if calibrated and 0 < calibrated < float("inf") and not store.get_observation_count(model, pid, tier):
        return calibrated
    return store.get_overhead_s(
        model, pid, tier, model_vram_mb=profile.estimate_vram_mb(), tp_size=profile.tensor_parallel_size or 1
    )
