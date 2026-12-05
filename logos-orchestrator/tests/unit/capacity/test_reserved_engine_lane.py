from dataclasses import replace
from unittest.mock import Mock

import pytest

from logos.capacity.capacity_planner import CapacityPlanner
from logos.sdi.models import CapacityPlanAction, LaneSchedulerSignals, ModelProfile, WorkerCapacity


@pytest.fixture
def reserved_lane():
    lane = LaneSchedulerSignals(
        lane_id="engine",
        model_name="example/model",
        runtime_state="sleeping",
        sleep_state="sleeping",
        active_requests=0,
        queue_waiting=0,
        requests_running=0,
        gpu_cache_usage_percent=None,
        effective_vram_mb=0,
        num_parallel=1,
        ttft_p95_seconds=None,
        e2e_latency_p50_seconds=None,
    )
    profile = ModelProfile(model_name=lane.model_name, residency_source="calibrated", base_residency_mb=4000)
    capacity = WorkerCapacity(
        available_vram_mb=0, total_vram_mb=0, loaded_models=[], reserved_engine_lane_id=lane.lane_id
    )
    facade = Mock()
    facade.get_capacity_info.return_value = capacity
    facade.get_all_provider_lane_signals.return_value = [lane]
    facade.get_model_profiles.return_value = {lane.model_name: profile}
    planner = CapacityPlanner(facade, Mock(), Mock())
    return lane, profile, capacity, planner


async def test_request_can_wake_only_its_reserved_lane(reserved_lane):
    lane, profile, capacity, planner = reserved_lane

    async def allowed(target, measured):
        return await planner._ensure_request_capacity(provider_id=4, target=target, profile=measured, timeout_seconds=2)

    assert await allowed(lane, profile)
    assert not await allowed(replace(lane, lane_id="other"), profile)
    assert not await allowed(replace(lane, runtime_state="cold"), profile)
    for invalid in (
        replace(profile, calibration_stale=True),
        replace(profile, base_residency_mb=0),
        replace(profile, model_name="example/different"),
        replace(profile, calibration_unsupported=True),
    ):
        assert not await allowed(lane, invalid)
        assert (
            planner._estimate_demand_action_cost(4, lane.model_name, [lane], {lane.model_name: invalid}, capacity)
            is None
        )
    assert planner._estimate_demand_action_cost(4, lane.model_name, [lane], {lane.model_name: profile}, capacity) == (
        planner.TARGET_ACTION_COST_S["wake"],
        0,
    )


def test_batch_validates_sleeping_identity_and_profile_before_waiving_vram(reserved_lane):
    lane, profile, _, planner = reserved_lane
    wake = CapacityPlanAction("wake", 4, lane.lane_id, lane.model_name)
    assert planner._validate_vram_budget([wake, replace(wake, action="load"), replace(wake, lane_id="other")]) == [wake]
    planner._facade.get_all_provider_lane_signals.return_value = [replace(lane, model_name="other")]
    assert not planner._validate_vram_budget([wake])
    planner._facade.get_all_provider_lane_signals.return_value = [lane]
    profile.calibration_stale = True
    assert not planner._validate_vram_budget([wake])
