"""Keep native GPU wire examples used by Go in sync with the Python reference."""

import json
from pathlib import Path

import pytest

from logos.anthropic_compat.common import strip_billing_header_from_payload
from logos.live_stream import _StreamingLogAccumulator

VECTORS = json.loads((Path(__file__).resolve().parents[2] / "go/protocols/testdata/native.json").read_text())


@pytest.mark.parametrize("case", VECTORS["requests"])
def test_native_request_reference(case):
    assert strip_billing_header_from_payload(case["input"]) == case["expected"]


@pytest.mark.parametrize("case", VECTORS["streams"], ids=lambda case: case["name"])
def test_native_stream_reference(case):
    tracker = _StreamingLogAccumulator()
    encoded = case["wire"].encode()
    for i in range(0, len(encoded), 3):
        tracker.feed(encoded[i : i + 3])
    tracker.finish()
    assert tracker.full_text == case["text"]
    assert bool(tracker.upstream_error) == case["failed"]
    assert tracker.terminal_event_received == case["terminal"]
    assert tracker.usage() == case["usage"]
    assert tracker.response_payload() == case["response"]
