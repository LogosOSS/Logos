# src/logos/pipeline/correcting_scheduler.py
"""
Classification-correcting scheduler that re-ranks candidates using ETTFT.

Two ranking modes (existing ``ettft_enabled`` switch; no extra feature flag):

- **Named-model peers** — the classified candidate list names exactly one
  model_id (caller-named / proxy traffic, or a single classified model).
  Same-model deployments are ordered by ascending true ``expected_wait_s``.
  GPU-weighted (or uniform) randomness breaks only true wait ties. Prefix
  affinity must not promote a higher-wait peer over a lower-wait one.
  Ready local peers may instead optimize completion of non-streaming calls.
- **Multi-model RESOURCE** — two or more distinct model_ids. Ranking uses
  ``corrected_score = classification_weight - range_scaled_penalty(wait)``
  with the existing prefix-affinity bonus on warm sticky workers.

When ``ettft_enabled=False``, both modes fall back to pure classification
weights (ablation baseline).

Invariant: never promotes models not in the classification candidate list.
Multi-provider: expands all deployments per model_id so the same model on
logosnode + Azure (or two logosnode providers) produces separate scored candidates.
"""

import asyncio
import dataclasses
import json
import logging
import math
import os
import random
import time
from collections import defaultdict
from statistics import median
from typing import Callable, Dict, Iterable, List, Optional, Tuple

from logos import perf_trace
from logos.benchmarks.reservations import benchmark_reservations
from logos.context_budget import estimate_prompt_tokens, required_context_tokens
from logos.monitoring import prometheus_metrics as prom
from logos.queue.priority_queue import Priority
from logos.request_content import is_multipart_payload
from logos.residency_policy import DEFAULT_RESIDENCY_POLICY, configured_residency_policy
from logos.sdi.models import LaneSchedulerSignals, ModelSchedulerView
from logos.terminal_logging import style_model, style_provider
from logos.timeouts import global_timeout_s

from .base_scheduler import BaseScheduler
from .ettft_estimator import (
    CORRECTION_STRENGTH,
    DEFAULT_GENERATION_TIME_S,
    OVERHEAD_COLD_S,
    EttftEstimate,
    ReadinessTier,
    compute_corrected_score,
    compute_weight_span,
    estimate_ettft_azure,
    estimate_ettft_cloud,
    estimate_ettft_local,
)
from .latency_store import LatencyStore
from .prefix_affinity import PrefixAffinityRouter
from .scheduler_interface import QueueTimeoutError, SchedulingRequest, SchedulingResult

logger = logging.getLogger(__name__)

# How much a prefix-cache hit is worth, as a fraction of the maximum ETTFT
# penalty (weight_span × CORRECTION_STRENGTH).  0.25 makes stickiness worth
# roughly 15s of expected wait: the familiar worker keeps the stream unless
# a peer is meaningfully faster, which is the "if cheaply possible" the
# routing is supposed to honour.  A policy weight in the same family as
# CORRECTION_STRENGTH, and treated the same way — a constant, not a knob.
PREFIX_AFFINITY_BONUS_FRACTION = 0.25


class ClassificationCorrectingScheduler(BaseScheduler):
    """
    Re-ranks classification candidates using ETTFT.

    When ettft_enabled=True (default):
        - One distinct model_id → rank deployments by expected wait, then
          use completion forecasts for eligible non-streaming local peers.
        - Multiple model_ids → corrected = weight - (wait/horizon × span × strength).
    When ettft_enabled=False:
        corrected = weight (pure classification ordering, ablation baseline).
    """

    @staticmethod
    def _named_model_peer_ranking(candidates: List[Tuple[int, float, int]], ettft_enabled: bool) -> bool:
        """Whether to rank same-model deployments by ascending expected_wait_s.

        Triggered when ETTFT correction is on and the candidate list contains
        exactly one distinct model_id — the proxy / named-model case and the
        single-candidate classification case. Multi-model RESOURCE lists keep
        classification-weighted scoring.
        """
        if not ettft_enabled or not candidates:
            return False
        return len({model_id for model_id, _, _ in candidates}) == 1

    def __init__(
        self,
        queue_manager,
        logosnode_facade,
        azure_facade,
        model_registry=None,
        ettft_enabled: bool = True,
        on_capacity_needed=None,
        prefix_router: Optional[PrefixAffinityRouter] = None,
        latency_store: Optional[LatencyStore] = None,
    ):
        super().__init__(
            queue_manager,
            logosnode_facade,
            azure_facade,
            model_registry,
            on_capacity_needed,
        )
        self._ettft_enabled = ettft_enabled
        self._residency_policy = configured_residency_policy()
        # Whether an operator locked a worker (set by main once the capacity
        # planner exists). Nothing wakes or loads a lane there on its own, so
        # only a lane already awake can serve a request.
        self._worker_locked: Callable[[int], bool] = lambda _provider_id: False
        # Whether locked lanes leave no room for a model on a worker (also set
        # by main). The planner never evicts a locked lane, so no lane of the
        # model can be loaded or woken there.
        self._locked_lanes_block_model: Callable[[int, str], bool] = lambda _provider_id, _model_name: False
        self._prefix_router = prefix_router if prefix_router is not None else PrefixAffinityRouter()
        self._latency_store = latency_store

        # Decision logging (JSON-lines): set ECCS_DECISION_LOG=/path/to/log.jsonl
        self._decision_log_path = os.environ.get("ECCS_DECISION_LOG")

        # Weight override for ablation benchmarks: ECCS_WEIGHT_OVERRIDE={"model_id": weight}
        self._weight_overrides: dict[int, float] = {}
        _override_raw = os.environ.get("ECCS_WEIGHT_OVERRIDE")
        if _override_raw:
            try:
                parsed = json.loads(_override_raw)
                self._weight_overrides = {int(k): float(v) for k, v in parsed.items()}
                logger.info("ECCS weight overrides: %s", self._weight_overrides)
            except (json.JSONDecodeError, ValueError, TypeError):
                logger.warning("Invalid ECCS_WEIGHT_OVERRIDE, ignoring: %s", _override_raw)

    def _uses_ettft_routing(self) -> bool:
        return getattr(self, "_residency_policy", DEFAULT_RESIDENCY_POLICY) != "simple"

    @staticmethod
    def _simple_candidate_key(candidate: tuple) -> tuple:
        model_id, provider_id, _ptype, score, _priority, estimate = candidate
        return (-score, estimate.tier not in {ReadinessTier.WARM, ReadinessTier.BUSY}, provider_id, model_id)

    @staticmethod
    def _completion_diagnostics(estimate: EttftEstimate) -> dict:
        if getattr(estimate, "expected_finish_s", None) is None:
            return {}
        return {
            "expected_finish_s": estimate.expected_finish_s if math.isfinite(estimate.expected_finish_s) else None,
            "peer_has_idle_lane": estimate.peer_has_idle_lane,
            "peer_active_requests": estimate.peer_active_requests,
        }

    def _log_decision(
        self,
        request_id: str,
        scored: list,
        original_candidates: list,
        selected: Optional[tuple],
        was_queued: bool,
    ) -> None:
        """Write one JSON-lines entry per scheduling decision (if ECCS_DECISION_LOG is set)."""
        if not self._decision_log_path:
            return

        cls_weights = {mid: w for mid, w, _ in original_candidates}
        cls_top = max(original_candidates, key=lambda x: x[1])[0] if original_candidates else None

        candidates_log = []
        for model_id, provider_id, provider_type, corrected, _prio, ettft in scored:
            cls_w = cls_weights.get(model_id, 0.0)
            eff_w = self._weight_overrides.get(model_id, cls_w) if self._weight_overrides else cls_w
            candidates_log.append(
                {
                    "model_id": model_id,
                    "provider_id": provider_id,
                    "provider_type": provider_type,
                    "classification_weight": round(cls_w, 4),
                    "effective_weight": round(eff_w, 4),
                    "corrected_score": round(corrected, 4),
                    "tier": ettft.tier.value,
                    "expected_wait_s": round(ettft.expected_wait_s, 2),
                    **self._completion_diagnostics(ettft),
                }
            )

        sel_model = selected[0] if selected else None
        sel_provider = selected[1] if selected else None

        record = {
            "ts": time.time(),
            "request_id": request_id,
            "ettft_enabled": self._ettft_enabled,
            "weight_overrides_active": bool(self._weight_overrides),
            "candidates": candidates_log,
            "selected_model_id": sel_model,
            "selected_provider_id": sel_provider,
            "classification_top_model_id": cls_top,
            "correction_changed": sel_model is not None and sel_model != cls_top,
            "was_queued": was_queued,
        }

        try:
            with open(self._decision_log_path, "a") as f:
                f.write(json.dumps(record, separators=(",", ":")) + "\n")
        except OSError:
            logger.debug("Failed to write ECCS decision log", exc_info=True)

    def _snapshot_candidates(self, scored: list) -> list[dict]:
        """Copy decision-time observations without changing candidate order or scores."""
        return [
            {
                "model_id": model_id,
                "provider_id": provider_id,
                "provider_type": provider_type,
                "state": estimate.tier.value,
                # The scheduler queue is shared by all deployments of a model.
                "queue_depth": (
                    self._queue_mgr.get_total_depth_by_model(model_id) if provider_type == "logosnode" else None
                ),
                "expected_wait_s": (estimate.expected_wait_s if math.isfinite(estimate.expected_wait_s) else None),
                **self._completion_diagnostics(estimate),
            }
            for model_id, provider_id, provider_type, _score, _priority, estimate in scored
        ]

    async def schedule(self, request: SchedulingRequest) -> Optional[SchedulingResult]:
        """
        Select a model from candidates based on ETTFT ranking.

        1. For each candidate × each deployment, compute EttftEstimate
        2. Rank same-model deployments by wait, then eligible warm local peers
           by completion time. Multi-model candidates use corrected scores.
        3. Try try_reserve_capacity on each logosnode candidate in order
        4. Azure candidates: accept if not UNAVAILABLE
        5. If none immediately available: queue on best logosnode candidate
        """
        with perf_trace.phase(request.request_id, "schedule.affinity"):
            affinity = self._resolve_affinity(request)
        deployments = request.deployments
        if request.required_provider_id is not None:
            deployments = [
                deployment for deployment in deployments if deployment["provider_id"] == request.required_provider_id
            ]

        with perf_trace.phase(request.request_id, "schedule.tokens"):
            input_tokens = estimate_prompt_tokens(request.payload)
            context_tokens = self._simple_context_tokens(request, input_tokens)
        classified = request.classified_models or []
        named_model_peers = self._named_model_peer_ranking(classified, self._ettft_enabled)
        completion_peers = (
            named_model_peers
            and len(deployments) > 1
            and self._uses_ettft_routing()
            and request.required_provider_id is None
            and not request.payload.get("stream", False)
            and not is_multipart_payload(request.payload)
        )
        with perf_trace.phase(request.request_id, "schedule.score"):
            scored = self._compute_candidate_scores(
                classified,
                deployments,
                affinity,
                input_tokens=input_tokens,
                request_id=request.request_id,
                completion_peers=completion_peers,
            )
            peer_order = self._order_ready_local_peers(scored) if completion_peers else None
        attempt_order = peer_order if peer_order is not None else scored
        routing_candidates = self._snapshot_candidates(attempt_order)

        # Try immediate selection
        with perf_trace.phase(request.request_id, "schedule.reserve"):
            if peer_order is None:
                best = self._try_immediate_select(scored, request.request_id, affinity, context_tokens)
            else:
                best = self._try_immediate_select(
                    scored, request.request_id, affinity, context_tokens, peer_order=peer_order
                )
        if best is not None:
            model_id, provider_id, provider_type, score, priority_int, ettft = best
            self._record_affinity(request, model_id, provider_id, provider_type, affinity)
            self._log_decision(request.request_id, attempt_order, classified, best, False)
            with perf_trace.phase(request.request_id, "schedule.metrics"):
                self._record_scheduling_metrics(model_id, provider_id, ettft)
            result = self._create_result(
                model_id,
                provider_id,
                provider_type,
                priority_int,
                request.request_id,
                was_queued=False,
                api_key_id=request.api_key_id,
            )
            result.ettft_estimate_ms = ettft.ettft_ms
            result.ettft_tier = ettft.tier.value
            result.ettft_provider_id = provider_id
            result.warmth_state = ettft.warmth_state
            result.routing_candidates = routing_candidates
            return result

        # No immediate candidate — queue on the best logosnode candidate.
        # Cloud providers don't queue (accept or reject immediately).
        if not scored:
            self._log_decision(request.request_id, [], classified, None, False)
            return None

        logosnode_candidates = [s for s in scored if s[2] == "logosnode"]
        if not logosnode_candidates:
            self._log_decision(request.request_id, scored, classified, None, False)
            return None  # All cloud, none accepted → caller returns 503

        # Diagnostic only: the candidate's provider_id is no longer a binding
        # under model-only queue — any provider serving the model can pull
        # this request when its lane releases. The picked candidate is just
        # the representative used to record ETTFT tier and originating
        # provider in metadata.
        #
        # Named-model peer ranking already ordered by ascending true wait, so
        # the head (and any true wait-tie group) is the right representative.
        # Multi-model keeps corrected_score ties. Random among the tied head
        # matches the pre-existing equal-score queue pick.
        top_score = logosnode_candidates[0][3]
        tied = [s for s in logosnode_candidates if self._ranking_scores_tie(s[3], top_score)]
        logosnode_candidate = random.choice(tied)  # NOSONAR - load-spreading tie-break, not a security decision
        if len(tied) > 1:
            tied_desc = ", ".join(
                f"model={m} worker={self._logosnode.get_provider_name(p) or p} "
                f"tier={e.tier.value} wait={e.expected_wait_s:.1f}s"
                for m, p, _, _, _, e in tied
            )
            logger.info(
                "Tied logosnode candidates for request %s (top score=%.2f, count=%d, "
                "named_model_peers=%s): %s — picked worker=%s randomly; "
                "model-only queue: any of these workers may dispatch.",
                request.request_id,
                top_score,
                len(tied),
                named_model_peers,
                tied_desc,
                self._logosnode.get_provider_name(logosnode_candidate[1]) or logosnode_candidate[1],
            )

        self._log_decision(
            request.request_id,
            attempt_order,
            classified,
            logosnode_candidate,
            True,
        )
        lc_model_id, lc_provider_id, _, _, _, lc_ettft = logosnode_candidate
        self._record_scheduling_metrics(lc_model_id, lc_provider_id, lc_ettft)
        result = await self._queue_and_wait(logosnode_candidate, request, context_tokens)
        if result is not None:
            result.routing_candidates = routing_candidates
            self._record_affinity(request, result.model_id, result.provider_id, result.provider_type, affinity)
        return result

    def try_reroute(
        self,
        request: SchedulingRequest,
        model_id: int,
        exclude_provider_id: int,
    ) -> Optional[SchedulingResult]:
        """Place a request whose reserved lane is not ready on a deployment that can serve now.

        The scheduler can reserve a lane that goes to sleep before the request
        reaches it. That request then waits for a wake, even when another
        deployment of the same model is warm. This looks for such a deployment
        on another provider and reserves it. It only takes a deployment that
        is ready now: it never queues and never picks a sleeping or cold lane,
        so the caller keeps its current reservation when nothing better
        exists.

        The new slot is reserved before the old one is released, so a ready
        deployment that fills up between the check and the reservation leaves
        the caller exactly where it was: still holding its reservation on
        ``exclude_provider_id``, and ``None`` returned. Capacity is reserved
        per provider, so the two reservations never collide. On success the
        old reservation (and the request tracking that points at it) is
        released before the result for the new deployment re-registers the
        request.
        """
        if request.required_provider_id is not None:
            return None
        deployments = [
            d
            for d in request.deployments
            if d.get("model_id") == model_id and d.get("provider_id") != exclude_provider_id
        ]
        if not deployments:
            return None
        candidates = [c for c in (request.classified_models or []) if c[0] == model_id]
        if not candidates:
            return None
        input_tokens = estimate_prompt_tokens(request.payload)
        scored = self._compute_candidate_scores(
            candidates,
            deployments,
            None,
            input_tokens=input_tokens,
            request_id=request.request_id,
        )
        ready = [
            s
            for s in scored
            if s[5].tier != ReadinessTier.UNAVAILABLE
            and not (s[2] == "logosnode" and s[5].tier in self._NOT_READY_TIERS)
        ]
        if not ready:
            return None
        routing_candidates = self._snapshot_candidates(scored)
        best = self._try_immediate_select(
            ready, request.request_id, context_tokens=self._simple_context_tokens(request, input_tokens)
        )
        if best is None:
            logger.info(
                "Reroute of request %s found no free slot on another deployment; " "keeps its reservation on worker=%s",
                request.request_id,
                self._logosnode.get_provider_name(exclude_provider_id) or exclude_provider_id,
            )
            return None
        self.release(model_id, exclude_provider_id, "logosnode", request.request_id)
        chosen_model_id, provider_id, provider_type, _score, priority_int, ettft = best
        logger.info(
            "Rerouted request %s for model=%s from worker=%s to worker=%s (tier=%s): "
            "the reserved lane was not ready",
            request.request_id,
            self._logosnode.get_model_name(chosen_model_id, provider_id) or chosen_model_id,
            self._logosnode.get_provider_name(exclude_provider_id) or exclude_provider_id,
            self._logosnode.get_provider_name(provider_id) or provider_id,
            ettft.tier.value,
        )
        result = self._create_result(
            chosen_model_id,
            provider_id,
            provider_type,
            priority_int,
            request.request_id,
            was_queued=False,
            api_key_id=request.api_key_id,
        )
        result.ettft_estimate_ms = ettft.ettft_ms
        result.ettft_tier = ettft.tier.value
        result.ettft_provider_id = provider_id
        result.warmth_state = ettft.warmth_state
        result.routing_candidates = routing_candidates
        return result

    # ------------------------------------------------------------------
    # Prefix-cache-aware placement
    # ------------------------------------------------------------------

    def _resolve_affinity(self, request: SchedulingRequest) -> Dict[int, int]:
        """Map each candidate model to the worker that last served this stream.

        One lookup per candidate model, keyed on the request's prefix blocks.
        An empty map means the request is either unrecognised or affinity is
        disabled — scoring then behaves exactly as before.
        """
        keys = request.affinity_keys
        if not keys or not self._prefix_router.enabled:
            return {}

        affinity: Dict[int, int] = {}
        for model_id in {mid for mid, _w, _p in request.classified_models or []}:
            provider_id = self._prefix_router.lookup(model_id, keys)
            if provider_id is not None:
                affinity[model_id] = provider_id

        prom.PREFIX_AFFINITY_TOTAL.labels(result="hit" if affinity else "miss").inc()
        return affinity

    def _record_affinity(
        self,
        request: SchedulingRequest,
        model_id: Optional[int],
        provider_id: Optional[int],
        provider_type: Optional[str],
        affinity: Dict[int, int],
    ) -> None:
        """Remember where this stream was served so the next turn can follow.

        Only logosnode placements are recorded: cloud upstreams do their own
        routing, so pinning them buys nothing.
        """
        keys = request.affinity_keys
        if not keys or provider_type != "logosnode" or model_id is None or provider_id is None:
            return

        previous = affinity.get(model_id)
        if previous is not None:
            prom.PREFIX_AFFINITY_TOTAL.labels(result="honored" if previous == provider_id else "diverted").inc()
            if previous != provider_id:
                logger.info(
                    "Prefix affinity diverted for request %s: stream was on worker=%s, "
                    "served by worker=%s (peer scored better even with the affinity bonus)",
                    request.request_id,
                    self._logosnode.get_provider_name(previous) or previous,
                    self._logosnode.get_provider_name(provider_id) or provider_id,
                )
        self._prefix_router.record(model_id, keys, provider_id)

    def set_worker_lock_check(self, worker_locked: Callable[[int], bool]) -> None:
        """Tell the scheduler which workers an operator locked (see _compute_candidate_scores)."""
        self._worker_locked = worker_locked

    def set_locked_lane_block_check(self, locked_lanes_block_model: Callable[[int, str], bool]) -> None:
        """Tell the scheduler where locked lanes leave a model no room (see _compute_candidate_scores)."""
        self._locked_lanes_block_model = locked_lanes_block_model

    def _ranking_score(
        self,
        weight: float,
        expected_wait_s: float,
        weight_span: float,
        *,
        named_model_peers: bool,
    ) -> float:
        """Ranking key stored in scored tuples (higher is better).

        Named-model peers use ``-expected_wait_s`` so descending sort is
        ascending true wait, and only exact wait ties share a key (GPU /
        random break those). Multi-model RESOURCE keeps the range-scaled
        corrected score. With ETTFT off, both paths reduce to ``weight``.
        """
        if not self._ettft_enabled or not self._uses_ettft_routing():
            return weight
        if named_model_peers:
            return -expected_wait_s
        return compute_corrected_score(weight, expected_wait_s, weight_span)

    def _compute_candidate_scores(
        self,
        candidates: List[Tuple[int, float, int]],
        deployments: list,
        affinity: Optional[Dict[int, int]] = None,
        input_tokens: int = 0,
        request_id: Optional[str] = None,
        *,
        completion_peers: bool = False,
    ) -> list:
        """Build scored list with ETTFT annotations.

        Expands each (model_id, weight) across ALL matching deployments,
        producing one scored entry per (model_id, provider_id) pair.

        ``affinity`` maps model_id → the worker that last served this
        request's prefix. In multi-model RESOURCE mode a warm candidate on
        that worker gets a bounded bonus so the stream stays put when peers
        are comparable. Named-model peer ranking ignores the bonus so a
        higher true wait cannot win via stickiness.

        Returns list of (model_id, provider_id, provider_type,
                         ranking_score, priority_int, ettft)
        sorted by ranking_score descending (named-model: lower wait first;
        multi-model: higher corrected_score first).
        """
        scored = []
        unavailable_fallbacks = []
        affinity = affinity or {}

        # Apply weight overrides for controlled ablation experiments
        if self._weight_overrides:
            candidates = [(mid, self._weight_overrides.get(mid, w), pint) for mid, w, pint in candidates]

        named_model_peers = self._named_model_peer_ranking(candidates, self._ettft_enabled)

        # Compute weight span across all (possibly overridden) weights
        all_weights = [weight for _, weight, _ in candidates]
        weight_span = compute_weight_span(all_weights)
        affinity_bonus = weight_span * CORRECTION_STRENGTH * PREFIX_AFFINITY_BONUS_FRACTION

        for model_id, weight, priority_int in candidates:
            # Multi-provider expansion: find ALL deployments for this model
            matching_deployments = [d for d in deployments if d["model_id"] == model_id]
            if not matching_deployments:
                continue

            for deployment in matching_deployments:
                provider_type = deployment["type"]
                provider_id = deployment["provider_id"]

                # Hot path: never score or fall back to a logosnode provider whose
                # worker session is gone — context resolution would raise
                # LogosNodeOfflineError("No active logosnode worker session"),
                # which the unavailable-fallback path can't recover from
                # (there's no worker to cold-load on). Cloud providers don't
                # have a session and are always considered online here.
                if provider_type == "logosnode" and not self._logosnode.is_provider_online(provider_id):
                    logger.info(
                        "Skipping offline worker: model=%s worker=%s — no active session",
                        self._logosnode.get_model_name(model_id, provider_id) or model_id,
                        self._logosnode.get_provider_name(provider_id) or provider_id,
                    )
                    continue

                # A worker whose container is being replaced takes no new work.
                # A peer that can serve the model wins on score; when none can,
                # the request waits in the model's queue for this worker to come
                # back (the fallback below) instead of failing outright.
                if provider_type == "logosnode" and self._logosnode.is_provider_cordoned(provider_id):
                    logger.debug(
                        "Model=%s worker=%s is cordoned: queueing only if no peer can serve it",
                        self._logosnode.get_model_name(model_id, provider_id) or model_id,
                        self._logosnode.get_provider_name(provider_id) or provider_id,
                    )
                    unavailable_fallbacks.append(
                        self._queue_fallback(
                            model_id,
                            provider_id,
                            provider_type,
                            weight,
                            priority_int,
                            weight_span,
                            "the worker is being replaced",
                            named_model_peers=named_model_peers,
                        )
                    )
                    continue

                ettft = self._estimate_ettft(
                    model_id,
                    provider_id,
                    provider_type,
                    input_tokens=input_tokens,
                    request_id=request_id,
                    completion_peers=completion_peers,
                )

                if (
                    provider_type == "logosnode"
                    and ettft.tier not in (ReadinessTier.WARM, ReadinessTier.BUSY)
                    and self._worker_locked(provider_id)
                ):
                    logger.debug(
                        "Skipping model=%s worker=%s: the worker is locked and no lane of the model is awake",
                        self._logosnode.get_model_name(model_id, provider_id) or model_id,
                        self._logosnode.get_provider_name(provider_id) or provider_id,
                    )
                    continue

                # Same dead end one level down: the worker would have to load
                # or wake a lane, and the VRAM for it is held by locked lanes.
                # Queueing here waits for a lane that cannot appear, so the
                # worker is no candidate, not even as a queue fallback.
                if provider_type == "logosnode" and ettft.tier not in (ReadinessTier.WARM, ReadinessTier.BUSY):
                    model_name = self._logosnode.get_model_name(model_id, provider_id)
                    if model_name and self._locked_lanes_block_model(provider_id, model_name):
                        logger.debug(
                            "Skipping model=%s worker=%s: locked lanes leave no room to load or wake it",
                            model_name,
                            self._logosnode.get_provider_name(provider_id) or provider_id,
                        )
                        continue

                if ettft.tier == ReadinessTier.UNAVAILABLE:
                    logger.debug(
                        "Model=%s worker=%s unavailable: %s",
                        self._logosnode.get_model_name(model_id, provider_id) or model_id,
                        self._logosnode.get_provider_name(provider_id) or provider_id,
                        ettft.reasoning,
                    )
                    prom.SCHEDULING_UNAVAILABLE_TOTAL.labels(
                        model=self._logosnode.get_model_name(model_id, provider_id) or str(model_id),
                        provider=self._logosnode.get_provider_name(provider_id) or str(provider_id),
                    ).inc()
                    # Only logosnode gets fallback queueing — model may be
                    # transitioning (sleep→wake) and will become available.
                    # Cloud unavailable means truly rate-limited → skip.
                    if provider_type == "logosnode":
                        unavailable_fallbacks.append(
                            self._queue_fallback(
                                model_id,
                                provider_id,
                                provider_type,
                                weight,
                                priority_int,
                                weight_span,
                                ettft.reasoning,
                                named_model_peers=named_model_peers,
                                estimated_wait_s=ettft.expected_wait_s,
                            )
                        )
                    continue

                ranking = self._ranking_score(
                    weight,
                    ettft.expected_wait_s,
                    weight_span,
                    named_model_peers=named_model_peers,
                )

                # Prefix-cache stickiness (multi-model RESOURCE only): warm
                # lane on the worker that already holds this stream's KV.
                # Named-model peer ranking omits the bonus so stickiness
                # cannot outrank a strictly lower true expected_wait_s.
                if (
                    self._uses_ettft_routing()
                    and not named_model_peers
                    and affinity.get(model_id) == provider_id
                    and ettft.tier == ReadinessTier.WARM
                ):
                    ranking += affinity_bonus
                    logger.debug(
                        "Prefix affinity bonus %.2f for model=%s worker=%s",
                        affinity_bonus,
                        self._logosnode.get_model_name(model_id, provider_id) or model_id,
                        self._logosnode.get_provider_name(provider_id) or provider_id,
                    )

                scored.append(
                    (
                        model_id,
                        provider_id,
                        provider_type,
                        ranking,
                        priority_int,
                        ettft,
                    )
                )

        scored.sort(key=lambda x: x[3], reverse=True)

        # If all candidates were UNAVAILABLE, use logosnode fallbacks so we
        # queue instead of returning 503. Same ranking key as the live path
        # (named-model: ascending true wait; multi-model: corrected_score).
        if not scored and unavailable_fallbacks:
            unavailable_fallbacks.sort(key=lambda x: x[3], reverse=True)
            scored = unavailable_fallbacks
            logger.info(
                "All candidates unavailable — using %d fallback(s) for queueing",
                len(scored),
            )

        if scored and self._ettft_enabled and self._uses_ettft_routing():
            mode = "named-model-wait" if named_model_peers else "multi-model-corrected"
            logger.info(
                "ETTFT scores (%s): %s",
                mode,
                ", ".join(
                    f"model={self._logosnode.get_model_name(m, p) or m} "
                    f"worker={self._logosnode.get_provider_name(p) or p} "
                    f"score={s:.2f} tier={e.tier.value} wait={e.expected_wait_s:.1f}s"
                    for m, p, _, s, _, e in scored[:5]
                ),
            )

        if not self._uses_ettft_routing():
            scored.sort(key=self._simple_candidate_key)
        return scored

    def _queue_fallback(
        self,
        model_id: int,
        provider_id: int,
        provider_type: str,
        weight: float,
        priority_int: int,
        weight_span: float,
        reason: str,
        *,
        named_model_peers: bool,
        estimated_wait_s: float = 0.0,
    ) -> tuple:
        """A scored entry for a worker that cannot take the request right now.

        It is used only when no other candidate is available: the request is
        then queued, scored as a cold start, instead of being refused.

        Multi-model RESOURCE (and ETTFT-off) keep the historical cold-load
        stand-in. Named-model peers alone may keep a finite estimator wait so
        unavailable representatives still strict-rank by true expected_wait_s.
        """
        if named_model_peers and math.isfinite(estimated_wait_s) and estimated_wait_s > 0:
            fallback_wait = estimated_wait_s
            state_overhead_s = min(fallback_wait, OVERHEAD_COLD_S)
        else:
            fallback_wait = OVERHEAD_COLD_S
            state_overhead_s = OVERHEAD_COLD_S
        fallback_ettft = EttftEstimate(
            expected_wait_s=fallback_wait,
            tier=ReadinessTier.COLD,
            reasoning=f"Fallback: {reason} — queueing as cold",
            state_overhead_s=state_overhead_s,
            warmth_state=-1,
        )
        ranking = self._ranking_score(
            weight,
            fallback_ettft.expected_wait_s,
            weight_span,
            named_model_peers=named_model_peers,
        )
        return (model_id, provider_id, provider_type, ranking, priority_int, fallback_ettft)

    def _record_scheduling_metrics(self, model_id: int, provider_id: int, ettft: "EttftEstimate") -> None:
        """Record per-decision scheduling metrics for the selected candidate."""
        model = self._logosnode.get_model_name(model_id, provider_id) or str(model_id)
        provider = self._logosnode.get_provider_name(provider_id) or str(provider_id)
        tier = ettft.tier.value
        prom.SCHEDULING_TIER_TOTAL.labels(model=model, provider=provider, tier=tier).inc()
        # learned_ttft is the residual after subtracting the four explicitly
        # tracked components from the total estimate.
        learned_ttft_s = max(
            0.0,
            ettft.expected_wait_s
            - ettft.state_overhead_s
            - ettft.queue_wait_s
            - ettft.prefill_s
            - ettft.reclaim_overhead_s,
        )
        prom.record_ettft_components(
            model=model,
            provider=provider,
            tier=tier,
            state_overhead_s=ettft.state_overhead_s,
            queue_wait_s=ettft.queue_wait_s,
            prefill_s=ettft.prefill_s,
            learned_ttft_s=learned_ttft_s,
            reclaim_overhead_s=ettft.reclaim_overhead_s,
        )

    def _estimate_ettft(
        self,
        model_id: int,
        provider_id: int,
        provider_type: str,
        input_tokens: int = 0,
        request_id: Optional[str] = None,
        *,
        completion_peers: bool = False,
    ) -> EttftEstimate:
        """Get ETTFT estimate for a model using the appropriate provider facade."""
        if provider_type == "logosnode":
            with perf_trace.phase(request_id, "schedule.view"):
                try:
                    view = self._logosnode.get_model_scheduler_view(model_id, provider_id)
                except KeyError:
                    view = None
                except Exception:
                    logger.warning(
                        "Unexpected error getting scheduler view for model=%s worker=%s",
                        self._logosnode.get_model_name(model_id, provider_id) or model_id,
                        self._logosnode.get_provider_name(provider_id) or provider_id,
                        exc_info=True,
                    )
                    view = None

            no_visible_lane = view is None
            if no_visible_lane:
                # A declared deployment can be cold-loaded, but it must pay the
                # same queue and VRAM-reclaim costs as a visible cold lane.
                view = ModelSchedulerView(
                    model_id=model_id,
                    model_name=self._logosnode.get_model_name(model_id, provider_id) or str(model_id),
                    provider_id=provider_id,
                    is_loaded=False,
                    best_lane_state="cold",
                    best_sleep_state="unknown",
                    aggregate_active_requests=0,
                    aggregate_queue_waiting=0.0,
                    warmest_ttft_p95_seconds=0.0,
                    warmest_e2e_latency_p50_seconds=0.0,
                    gpu_cache_pressure_max=None,
                )

            with perf_trace.phase(request_id, "schedule.infra"):
                # Gather infrastructure data for VRAM-aware estimation
                with perf_trace.phase(request_id, "schedule.capacity"):
                    with perf_trace.phase(request_id, "schedule.capacity.par"):
                        # Queue wait needs service concurrency, not the loose
                        # in-flight ledger ceiling. Honor observed running
                        # concurrency when short requests exceed the full-
                        # context guarantee. Active requests include work the
                        # engine has not started, so cannot raise this divisor.
                        # Admission still uses live KV/queue signals and the
                        # per-report budget independently.
                        effective_parallel = self._service_concurrency(
                            lane for lane in view.lanes if lane.runtime_state in ("loaded", "running")
                        )

                    available_vram_mb = float("inf")
                    try:
                        with perf_trace.phase(request_id, "schedule.capacity.info"):
                            cap = self._logosnode.get_capacity_info(provider_id)
                            available_vram_mb = float(cap.available_vram_mb)
                    except (KeyError, Exception):
                        pass

                with perf_trace.phase(request_id, "schedule.profiles"):
                    model_vram_mb = 0.0
                    kv_budget_mb = 0.0
                    tp_size = 1
                    try:
                        with perf_trace.phase(request_id, "schedule.profiles.name"):
                            model_name = self._logosnode.get_model_name(model_id, provider_id)
                        if model_name:
                            with perf_trace.phase(request_id, "schedule.profiles.fetch"):
                                profiles = self._logosnode.get_model_profiles(provider_id)
                            if model_name in profiles:
                                profile = profiles[model_name]
                                model_vram_mb = profile.estimate_vram_mb()
                                kv_budget_mb = float(profile.kv_budget_mb or 0)
                                tp_size = int(profile.tensor_parallel_size or 1)
                    except (KeyError, Exception):
                        pass

                with perf_trace.phase(request_id, "schedule.signals"):
                    scheduler_queue_depth = self._queue_mgr.get_total_depth_by_deployment(
                        model_id,
                        provider_id,
                    )

                    # Observed e2e latency p50 for queue wait estimation
                    observed_e2e_p50_s = view.warmest_e2e_latency_p50_seconds

                    # All lanes on this provider for reclaim context
                    all_provider_lanes = None
                    try:
                        all_provider_lanes = self._logosnode.get_all_provider_lane_signals(provider_id)
                    except (KeyError, Exception):
                        pass

            # Build per-tier overhead overrides from the latency store when
            # available. COLD and SLEEPING always get an override (prior or
            # learned). COLD_RECLAIM and SLEEPING_RECLAIM are only included
            # when real observations exist: without learned data the estimator's
            # context-aware _estimate_reclaim_overhead_s() is more accurate than
            # a static prior.
            overhead_overrides: dict[ReadinessTier, float] | None = None
            learned_e2e: Optional[float] = None
            learned_ttft: Optional[float] = None
            estimated_prefill_s: Optional[float] = None
            with perf_trace.phase(request_id, "schedule.latency"):
                if self._latency_store is not None:
                    model_name_for_store = view.model_name or ""
                    _store_kwargs = dict(
                        model_vram_mb=model_vram_mb,
                        tp_size=tp_size,
                    )
                    overhead_overrides = {
                        tier: self._latency_store.get_overhead_s(
                            model_name_for_store, provider_id, tier, **_store_kwargs
                        )
                        for tier in (ReadinessTier.COLD, ReadinessTier.SLEEPING)
                    }
                    for tier in (ReadinessTier.COLD_RECLAIM, ReadinessTier.SLEEPING_RECLAIM):
                        if self._latency_store.get_observation_count(model_name_for_store, provider_id, tier) > 0:
                            overhead_overrides[tier] = self._latency_store.get_overhead_s(
                                model_name_for_store, provider_id, tier, **_store_kwargs
                            )
                    # The store learns new histogram increments rather than
                    # lifetime medians, so it follows workload changes.
                    learned_e2e = self._latency_store.get_e2e_latency_s(model_name_for_store, provider_id)
                    if learned_e2e is not None:
                        observed_e2e_p50_s = learned_e2e
                    # Reclaim depends on the victims' work, not the target's
                    # service time. Apply recent observations to each victim.
                    updated_lanes = []
                    for lane in all_provider_lanes or []:
                        service_s = self._latency_store.get_e2e_latency_s(lane.model_name, provider_id)
                        if service_s is not None and math.isfinite(service_s) and service_s > 0:
                            lane = dataclasses.replace(lane, e2e_latency_p50_seconds=service_s)
                        updated_lanes.append(lane)
                    all_provider_lanes = updated_lanes
                    # Learned TTFT (decode-only first-token time) for this provider —
                    # added once for this request (queue_wait already embeds TTFT of
                    # preceding requests via e2e_p50 as service time, no double-counting).
                    learned_ttft = self._latency_store.get_ttft_s(model_name_for_store, provider_id)
                    # Estimated prefill: context-length-dependent prompt-ingestion cost.
                    # learned_ttft intentionally excludes prefill; this is the separate
                    # component that scales with input_tokens.
                    if input_tokens > 0:
                        estimated_prefill_s = self._latency_store.get_prefill_s(
                            model_name_for_store, provider_id, input_tokens
                        )

            with perf_trace.phase(request_id, "schedule.ettft"):
                estimate = estimate_ettft_local(
                    view,
                    effective_parallel=effective_parallel,
                    generation_time_s=DEFAULT_GENERATION_TIME_S,
                    available_vram_mb=available_vram_mb,
                    model_vram_mb=model_vram_mb,
                    kv_budget_mb=kv_budget_mb,
                    scheduler_queue_depth=scheduler_queue_depth,
                    observed_e2e_p50_s=observed_e2e_p50_s,
                    all_provider_lanes=all_provider_lanes,
                    overhead_overrides=overhead_overrides,
                    allow_cold_start=no_visible_lane,
                )
            if (learned_ttft is not None or estimated_prefill_s is not None) and (
                estimate.tier != ReadinessTier.UNAVAILABLE
            ):
                added = (learned_ttft or 0.0) + (estimated_prefill_s or 0.0)
                parts: list[str] = []
                if learned_ttft is not None:
                    parts.append(f"TTFT {learned_ttft:.2f}s")
                if estimated_prefill_s is not None:
                    parts.append(f"prefill {estimated_prefill_s:.2f}s ({input_tokens} tok)")
                estimate = dataclasses.replace(
                    estimate,
                    expected_wait_s=estimate.expected_wait_s + added,
                    prefill_s=estimated_prefill_s or 0.0,
                    reasoning=f"{estimate.reasoning} + {' + '.join(parts)}",
                )
            if completion_peers and estimate.tier in {ReadinessTier.WARM, ReadinessTier.BUSY}:
                estimate = self._with_peer_inputs(estimate, view, learned_e2e, scheduler_queue_depth)
            return estimate

        if provider_type == "azure":
            try:
                capacity = self._azure.get_model_capacity(model_id, provider_id)
            except (ValueError, KeyError):
                capacity = None
            return estimate_ettft_azure(capacity)

        if provider_type == "cloud":
            return estimate_ettft_cloud()

        return EttftEstimate(
            expected_wait_s=float("inf"),
            tier=ReadinessTier.UNAVAILABLE,
            reasoning=f"Unknown provider type: {provider_type}",
        )

    # Tiers where the model lane is NOT loaded/running — try_reserve_capacity
    # will always fail for these because _is_model_lane_ready() requires
    # "loaded" or "running".  When ECCS is enabled and the best-scored
    # candidate is in one of these tiers, we should queue for it (let the
    # capacity planner wake/load it) rather than falling through to a
    # lower-scored warm model.
    _NOT_READY_TIERS = frozenset(
        {
            ReadinessTier.SLEEPING,
            ReadinessTier.SLEEPING_RECLAIM,
            ReadinessTier.COLD,
            ReadinessTier.COLD_RECLAIM,
        }
    )

    # Subset that represents an actual cold-load (no usable lane: never
    # spawned, stopped, or evicted). Wake-from-sleep is *not* a cold start
    # — the lane process is alive, only the model weights are paged out,
    # so the wake is fast and shouldn't be reported to users as "cold".
    _COLD_LOAD_TIERS = frozenset(
        {
            ReadinessTier.COLD,
            ReadinessTier.COLD_RECLAIM,
        }
    )

    # Tolerance for "scores tie" comparisons. corrected_score is computed
    # with float math, so two warm workers serving the same model can
    # differ in the last few ULPs without being meaningfully different.
    _TIE_EPSILON = 1e-9

    @classmethod
    def _ranking_scores_tie(cls, a: float, b: float, epsilon: Optional[float] = None) -> bool:
        """Whether two ranking keys should share a tie zone.

        Exact equality is checked first so matching infinities (``-inf`` vs
        ``-inf``, or ``+inf`` vs ``+inf``) count as ties. Opposite-signed
        infinities do not. Finite values keep the historical abs-epsilon
        comparison; non-finite mismatches are never epsilon-tied.
        """
        if a == b:
            return True
        if not math.isfinite(a) or not math.isfinite(b):
            return False
        tol = cls._TIE_EPSILON if epsilon is None else epsilon
        return abs(a - b) < tol

    def _candidate_weight(self, candidate: tuple) -> float:
        """Weight for weighted-RR tie-break. logosnode candidates use the
        worker's declared `gpu_performance_score` (default 100). Azure /
        cloud candidates default to 100 — they don't compete with
        logosnode in the same tied group in practice (state_overhead and
        rate-limit penalties differ), so the value is mostly nominal."""
        _, provider_id, provider_type, _, _, _ = candidate
        if provider_type == "logosnode":
            try:
                return float(self._logosnode.get_gpu_performance_score(provider_id))
            except Exception:
                return 100.0
        return 100.0

    def _weighted_shuffle_tied(self, scored: list) -> list:
        """Reorder `scored` so that within each tied-score zone candidates
        appear in weighted-random order. Across zones the original
        score-descending order is preserved.

        Implements the operator's heterogeneous-GPU policy: when two warm
        workers serve the same model and tie on corrected_score, traffic
        is split in proportion to each worker's gpu_performance_score
        (e.g. 20 vs 40 → 1/3 vs 2/3 of requests). Homogeneous clusters
        (all default 100) degenerate to uniform random — fixing the
        sticky-first-registered bias.
        """
        if len(scored) <= 1:
            return list(scored)
        result: list = []
        i = 0
        n = len(scored)
        while i < n:
            anchor = scored[i][3]
            j = i + 1
            while j < n and self._ranking_scores_tie(scored[j][3], anchor):
                j += 1
            zone = scored[i:j]
            if len(zone) > 1:
                zone = self._weighted_random_order(zone)
            result.extend(zone)
            i = j
        return result

    def _weighted_random_order(self, zone: list) -> list:
        """Weighted-random sequencing without replacement. The first picked
        candidate has probability proportional to its weight; if its
        try_reserve fails, the second is picked from the remaining
        candidates with their weights renormalised, and so on."""
        remaining = list(zone)
        order: list = []
        while remaining:
            weights = [self._candidate_weight(item) for item in remaining]
            total = sum(weights)
            if total <= 0:
                # Pathological (all zero/negative); fall through to original order.
                order.extend(remaining)
                break
            r = random.random() * total  # NOSONAR - weighted scheduling order, not a security decision
            cum = 0.0
            picked = len(remaining) - 1  # default to last (covers float-edge cases)
            for idx, w in enumerate(weights):
                cum += w
                if r <= cum:
                    picked = idx
                    break
            order.append(remaining.pop(picked))
        return order

    def _simple_context_tokens(self, request: SchedulingRequest, input_tokens: int) -> int:
        if self._uses_ettft_routing() or is_multipart_payload(request.payload):
            return 0
        return required_context_tokens(request.payload, prompt_tokens=input_tokens) or 0

    def _order_simple_peers(self, scored: list, affinity: dict[int, int], context_tokens: int) -> list:
        ordered = sorted(scored, key=self._simple_candidate_key)
        # Only exchange positions occupied by ready replicas of the same scored
        # model. Classification, cloud ordering and cold placement stay intact.
        groups = defaultdict(list)
        for index, (mid, _pid, ptype, score, _priority, estimate) in enumerate(ordered):
            if ptype == "logosnode" and estimate.tier in {ReadinessTier.WARM, ReadinessTier.BUSY}:
                groups[mid, score].append(index)
        for (mid, _score), indices in groups.items():
            if len(indices) < 2:
                continue
            peers = sorted(
                (ordered[i] for i in indices),
                key=lambda peer: (
                    self._warm_lane_rank(mid, peer[1], context_tokens),
                    affinity.get(mid) != peer[1],
                    peer[1],
                ),
            )
            for i, peer in zip(indices, peers):
                ordered[i] = peer
        return ordered

    @staticmethod
    def _service_concurrency(lanes: Iterable[LaneSchedulerSignals]) -> int:
        return max(
            1,
            sum(
                max(1, lane.num_parallel, int(lane.requests_running) if math.isfinite(lane.requests_running) else 0)
                for lane in lanes
            ),
        )

    def _with_peer_inputs(
        self, estimate: EttftEstimate, view: ModelSchedulerView, learned_e2e: float | None, queue_depth: int
    ) -> EttftEstimate:
        ready = self._logosnode.get_ready_peer_lanes(view)
        if not ready:
            return estimate
        occupied = [
            max(
                lane.active_requests,
                (int(lane.requests_running) if math.isfinite(lane.requests_running) else 0)
                + (int(lane.queue_waiting) if math.isfinite(lane.queue_waiting) else 0),
            )
            for lane in ready
        ]
        service = learned_e2e
        if service is None or not 0 < service < math.inf:
            samples = (lane.e2e_latency_p50_seconds for lane in ready)
            service = min((sample for sample in samples if sample is not None and 0 < sample < math.inf), default=None)
        return dataclasses.replace(
            estimate,
            peer_service_s=service,
            peer_ready_lanes=len(ready),
            peer_orchestrator_queue_rounds=queue_depth / self._service_concurrency(ready),
            peer_has_idle_lane=0 in occupied,
            peer_active_requests=sum(occupied),
        )

    _PEER_CLOSE_TIME_FRACTION = 0.10

    def _order_ready_local_peers(self, scored: list) -> list | None:
        """Rank the leading ready local deployments for a synchronous request."""
        peers = []
        for item in scored:
            model, _pid, ptype, _, _, estimate = item
            if model != scored[0][0] or ptype != "logosnode" or not estimate.peer_ready_lanes:
                break
            peers.append(item)
        if len(peers) < 2:
            return None

        observed = [item[5].peer_service_s for item in peers if item[5].peer_service_s is not None]
        fallback = median(observed) if observed else DEFAULT_GENERATION_TIME_S
        forecasts = []
        for model, pid, ptype, score, priority, estimate in peers:
            reported = estimate.peer_active_requests
            try:
                active, fresh = self._logosnode.get_peer_occupancy(model, pid, reported)
            except KeyError:
                return None  # Provider removed during scoring. Admission handles the disappearance.
            # E2E already includes TTFT and contention in the measured workload.
            # The orchestrator queue is outside the worker measurement. Add
            # that backlog and net work admitted since the report. ETTFT
            # is a lower bound when the current prompt or engine queue is large.
            service = estimate.peer_service_s or fallback
            added = max(0, active - reported)
            concurrency = max(estimate.peer_ready_lanes, reported)
            work = 1 + estimate.peer_orchestrator_queue_rounds + added / concurrency
            finish = max(estimate.expected_wait_s, service * work)
            # Placement uses this snapshot until the next report. A fresh
            # booking may already occupy the observed idle lane.
            idle = estimate.peer_has_idle_lane and fresh == 0 and added == 0
            forecast = dataclasses.replace(
                estimate, expected_finish_s=finish, peer_has_idle_lane=idle, peer_active_requests=active
            )
            forecasts.append((model, pid, ptype, score, priority, forecast))

        forecasts.sort(key=lambda item: item[5].expected_finish_s)
        order = []
        start = 0
        while start < len(forecasts):
            limit = forecasts[start][5].expected_finish_s * (1 + self._PEER_CLOSE_TIME_FRACTION)
            end = start + 1
            while end < len(forecasts) and forecasts[end][5].expected_finish_s <= limit:
                end += 1
            # Only comparable forecasts can exchange places. Within the band,
            # prefer a known idle lane, then apply the operator's GPU weights.
            band = forecasts[start:end]
            for idle in (True, False):
                group = [item for item in band if item[5].peer_has_idle_lane == idle]
                order.extend(self._weighted_random_order(group) if len(group) > 1 else group)
            start = end
        if logger.isEnabledFor(logging.DEBUG):
            logger.debug(
                "Warm peer reservation order for model=%s: %s",
                scored[0][0],
                [(pid, self._completion_diagnostics(estimate)) for _, pid, _, _, _, estimate in order],
            )
        return order + self._weighted_shuffle_tied(scored[len(peers) :])

    def _try_immediate_select(
        self,
        scored: list,
        request_id: str,
        affinity: dict[int, int] | None = None,
        context_tokens: int = 0,
        *,
        peer_order: list | None = None,
    ):
        """Try to reserve capacity on the best available candidate.

        Returns the winning tuple or None if no candidate can be reserved
        immediately.

        When ECCS is enabled and the highest-scored candidate is sleeping or
        cold, returns None so the caller queues for that candidate — the
        corrected score already accounts for the wake/load cost, so the
        capacity planner should handle it rather than silently downgrading
        to a lower-scored warm model.
        """
        # Apply weighted-random tie-break within each tied-score zone
        # before walking the list. Same-score warm logosnode workers
        # are weighted by gpu_performance_score so the faster GPU
        # absorbs proportionally more traffic.
        if peer_order is not None:
            scored = peer_order
        elif self._uses_ettft_routing():
            scored = self._weighted_shuffle_tied(scored)
        else:
            scored = self._order_simple_peers(scored, affinity or {}, context_tokens)
        for idx, (
            model_id,
            provider_id,
            provider_type,
            score,
            priority_int,
            ettft,
        ) in enumerate(scored):
            if provider_type == "logosnode":
                # If the top-scored candidate is not ready (sleeping/cold),
                # queue for it rather than falling through to a lower-scored
                # warm model.  This applies regardless of ETTFT — the scoring
                # system already determined this is the best model; its
                # sleeping state is temporary and the capacity planner will
                # wake it.
                if ettft.tier in self._NOT_READY_TIERS and idx == 0:
                    logger.info(
                        "Queue-for-best: top candidate model=%s worker=%s "
                        "is %s (score=%.2f, wait=%.1fs) — deferring to queue path "
                        "instead of downgrading to a lower-scored warm model",
                        self._logosnode.get_model_name(model_id, provider_id) or model_id,
                        self._logosnode.get_provider_name(provider_id) or provider_id,
                        ettft.tier.value,
                        score,
                        ettft.expected_wait_s,
                    )
                    return None

                if (
                    not self._uses_ettft_routing()
                    and context_tokens
                    and context_tokens > self._logosnode.unqueued_context_limit(model_id, provider_id)
                ):
                    continue
                try:
                    reserved = self._logosnode.try_reserve_capacity(model_id, provider_id, request_id)
                except (KeyError, Exception):
                    logger.debug(
                        "Worker=%s unavailable for model=%s, skipping",
                        self._logosnode.get_provider_name(provider_id) or provider_id,
                        self._logosnode.get_model_name(model_id, provider_id) or model_id,
                    )
                    continue
                if reserved:
                    if not self._uses_ettft_routing():
                        # Only peers that survived request filtering could serve a similar arrival.
                        eligible = frozenset(
                            pid for mid, pid, kind, *_ in scored if mid == model_id and kind == "logosnode"
                        )
                        self._logosnode.book_warm_lane(model_id, provider_id, request_id, context_tokens, eligible)
                    logger.info(
                        "Reserved logosnode model=%s worker=%s " "(score=%.2f, tier=%s, wait=%.1fs)",
                        style_model(self._logosnode.get_model_name(model_id, provider_id) or model_id),
                        style_provider(self._logosnode.get_provider_name(provider_id) or provider_id),
                        score,
                        ettft.tier.value,
                        ettft.expected_wait_s,
                    )
                    return (
                        model_id,
                        provider_id,
                        provider_type,
                        score,
                        priority_int,
                        ettft,
                    )
                logger.debug(
                    "Failed to reserve logosnode model=%s, trying next",
                    self._logosnode.get_model_name(model_id, provider_id) or model_id,
                )
            elif provider_type == "azure":
                logger.info(
                    "Selected Azure model=%s provider_id=%s " "(score=%.2f, tier=%s, wait=%.1fs)",
                    style_model(self._logosnode.get_model_name(model_id, provider_id) or model_id),
                    style_provider(provider_id),
                    score,
                    ettft.tier.value,
                    ettft.expected_wait_s,
                )
                return (
                    model_id,
                    provider_id,
                    provider_type,
                    score,
                    priority_int,
                    ettft,
                )
            elif provider_type == "cloud":
                # Cloud upstream accepts immediately — we don't track its
                # capacity locally, so there's no slot to reserve and no
                # queue to wait in.
                logger.info(
                    "Selected cloud upstream model_id=%s provider_id=%s " "(score=%.2f, tier=%s, wait=%.1fs)",
                    model_id,
                    provider_id,
                    score,
                    ettft.tier.value,
                    ettft.expected_wait_s,
                )
                return (
                    model_id,
                    provider_id,
                    provider_type,
                    score,
                    priority_int,
                    ettft,
                )

        return None

    def _request_capacity(self, model_name: str, provider_id: int) -> None:
        """Ask the capacity planner to wake or load a model, without waiting for it.

        The task is held until it finishes: the event loop keeps only a weak
        reference, so an untracked request could be collected mid-run.
        """
        task = asyncio.create_task(
            self._on_capacity_needed(model_name, provider_id),
            name=f"capacity-needed-{model_name}",
        )
        pending = self.__dict__.setdefault("_capacity_needed_tasks", set())
        pending.add(task)
        task.add_done_callback(pending.discard)

    async def _queue_and_wait(
        self, best_scored: tuple, request: SchedulingRequest, context_tokens: int = 0
    ) -> Optional[SchedulingResult]:
        """Queue on the best-scored candidate and wait for release."""
        model_id, provider_id, provider_type, score, priority_int, ettft = best_scored
        priority = Priority.from_int(priority_int)

        loop = asyncio.get_running_loop()
        future = loop.create_future()

        # Capture cold-state at queue entry. When the dispatcher later
        # wakes this future the lane will already be loaded, so the
        # only chance to know "this request triggered a cold load" is
        # right now, while we have the candidate's ETTFT tier in hand.
        # Only true cold tiers count — sleeping lanes are *not* cold:
        # wake is a process resume, not a fresh load.
        is_cold_at_queue = ettft.tier in self._COLD_LOAD_TIERS
        entry_id = self._queue_mgr.enqueue(
            future,
            model_id,
            provider_id,
            priority,
            is_cold_at_queue=is_cold_at_queue,
            provider_affinity=request.required_provider_id,
            context_tokens=context_tokens,
            allowed_provider_ids=frozenset(d["provider_id"] for d in request.deployments if d["model_id"] == model_id),
            raw_priority=priority_int,
            environment_rank=request.environment_rank,
            team_priority=request.team_priority,
            api_key_id=request.api_key_id,
            request_id=request.request_id,
        )
        # Start the hold timer immediately after enqueue so that logging,
        # queue-depth reads, and the capacity-task setup are included in the
        # reported duration — they are part of the request's queue residence.
        _hold_start = time.monotonic()
        queue_depth = self._queue_mgr.get_total_depth_by_deployment(model_id, provider_id)
        logger.info(
            "Request %s queued for model=%s worker=%s " "(corrected_score=%.2f, tier=%s, depth=%s)",
            request.request_id,
            style_model(self._logosnode.get_model_name(model_id, provider_id) or model_id),
            style_provider(self._logosnode.get_provider_name(provider_id) or provider_id),
            score,
            ettft.tier.value,
            queue_depth,
        )

        # Fire-and-forget: signal capacity planner to wake/load the model
        # on whichever provider it deems best. With model-only queue we no
        # longer pin the capacity decision to one provider — the planner
        # picks via lane_comparator across the cluster.
        if self._on_capacity_needed and provider_type == "logosnode":
            model_name = self._logosnode.get_model_name(model_id, provider_id)
            if model_name:
                self._request_capacity(model_name, provider_id)

        try:
            timeout = (
                request.timeout_s if request.timeout_s else global_timeout_s(1200)
            )  # 20 min queue wait (or LOGOS_TIMEOUT_S)
            result = await asyncio.wait_for(future, timeout=timeout)
            prom.ADMISSION_HOLD_DURATION_SECONDS.observe(time.monotonic() - _hold_start)

            # Attach ETTFT info to the dequeued result (decision-time values:
            # the estimate and warmth as seen when the request was enqueued)
            result.ettft_estimate_ms = ettft.ettft_ms
            result.ettft_tier = ettft.tier.value
            result.ettft_provider_id = provider_id
            result.warmth_state = ettft.warmth_state

            if provider_type == "logosnode":
                # Phase 2 (model-only queue): the provider we enqueued against
                # may not be the one that ultimately dispatched the request —
                # any provider serving this model can pop from the shared
                # queue. Attribute SDI accounting to the *dispatched* provider
                # (result.provider_id) rather than the candidate, otherwise
                # active-request counts drift away from what's actually
                # running on each worker.
                dispatched_pid = result.provider_id
                try:
                    if result.was_queued:
                        self._logosnode.on_request_start(
                            request.request_id,
                            model_id=result.model_id,
                            provider_id=dispatched_pid,
                            priority=priority.name.lower(),
                            api_key_id=request.api_key_id,
                        )
                    # Every dispatch out of the queue is a fresh one now that
                    # a completing request no longer hands its slot to a
                    # specific waiter, so the active count always grows here.
                    self._logosnode.on_request_begin_processing(
                        request.request_id,
                        increment_active=True,
                        provider_id=dispatched_pid,
                    )
                except KeyError:
                    pass

            return result
        except asyncio.TimeoutError:
            if not self._uses_ettft_routing():
                self._logosnode.cancel_warm_booking(request.request_id)
            benchmark_reservations.finish_request(request.request_id)
            self._queue_mgr.remove(entry_id)
            raise QueueTimeoutError(
                request_id=request.request_id,
                model_id=model_id,
                provider_id=provider_id,
                timeout_s=timeout,
            )
        except asyncio.CancelledError:
            if not self._uses_ettft_routing():
                self._logosnode.cancel_warm_booking(request.request_id)
            benchmark_reservations.finish_request(request.request_id)
            self._queue_mgr.remove(entry_id)
            raise
