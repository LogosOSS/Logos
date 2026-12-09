"""Removing a lane that exists but does not serve, before it is added again."""

import asyncio

import pytest

from logos.benchmarks.lane_restorer import LaneRestorer
from logos.logosnode_registry import LogosNodeCommandError

PROVIDER = 3


class _Registry:
    def __init__(self, error=None, lanes=()):
        self.error = error
        self.lanes = list(lanes)
        self.sent = []

    async def send_command(self, provider_id, action, params=None, timeout_seconds=20, on_dispatched=None):
        if on_dispatched is not None:
            # Right before the frame is written, as the real registry does.
            reply = asyncio.get_running_loop().create_future()
            reply.set_result({"ok": True})
            on_dispatched(reply)
        self.sent.append((provider_id, action, params))
        if self.error is not None:
            raise self.error
        self.lanes = [lane for lane in self.lanes if lane["lane_id"] != params["lane_id"]]
        return {}

    def is_provider_online(self, provider_id):  # noqa: ARG002
        return True

    def reflects_command(self, provider_id, answer):  # noqa: ARG002
        return True

    def peek_runtime_snapshot(self, provider_id):  # noqa: ARG002
        return {"runtime": {"lanes": self.lanes}}


def test_a_lane_is_deleted_and_the_restore_waits_until_it_is_gone():
    registry = _Registry(lanes=[{"lane_id": "a"}])

    asyncio.run(LaneRestorer(registry).remove_lane(PROVIDER, "a"))

    assert registry.sent == [(PROVIDER, "delete_lane", {"lane_id": "a"})]
    assert registry.lanes == []


def test_a_lane_the_worker_no_longer_has_is_not_an_error():
    registry = _Registry(error=LogosNodeCommandError(str(KeyError("Lane 'a' not found"))))

    asyncio.run(LaneRestorer(registry).remove_lane(PROVIDER, "a"))


def test_any_other_refusal_is_raised():
    registry = _Registry(error=LogosNodeCommandError("worker busy"))

    with pytest.raises(LogosNodeCommandError):
        asyncio.run(LaneRestorer(registry).remove_lane(PROVIDER, "a"))


@pytest.mark.parametrize("step", ["add_lane", "sleep_lane", "remove_lane"])
def test_a_veto_before_the_dispatch_keeps_the_command_from_going_out(step):
    registry = _Registry(lanes=[{"lane_id": "a"}])

    def refuse():
        raise RuntimeError("dismissed")

    restorer = LaneRestorer(registry, before_dispatch=refuse)
    call = {
        "add_lane": lambda: restorer.add_lane(PROVIDER, {"lane_id": "a", "model": "m"}),
        "sleep_lane": lambda: restorer.sleep_lane(PROVIDER, {"lane_id": "a", "model": "m"}),
        "remove_lane": lambda: restorer.remove_lane(PROVIDER, "a"),
    }[step]

    with pytest.raises(RuntimeError):
        asyncio.run(call())

    assert registry.sent == []
