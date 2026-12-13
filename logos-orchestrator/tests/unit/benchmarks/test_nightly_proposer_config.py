import json
from types import SimpleNamespace
from unittest.mock import MagicMock

import httpx
import pytest

from logos.benchmarks import nightly_proposer_config as config


@pytest.mark.parametrize(
    ("row", "expected"),
    [
        (None, config.ProposerModel("local", config.DEFAULT_LOCAL_MODEL)),
        (SimpleNamespace(mode="local", model=None), config.ProposerModel("local", config.DEFAULT_LOCAL_MODEL)),
        (SimpleNamespace(mode="local", model="m/local"), config.ProposerModel("local", "m/local")),
        (SimpleNamespace(mode="cloud", model="m/remote"), config.ProposerModel("cloud", "m/remote")),
    ],
)
def test_reads_the_shared_agent_selection(monkeypatch, row, expected):
    manager = MagicMock()
    db = manager.return_value.__enter__.return_value
    db.session.execute.return_value.one_or_none.return_value = row
    monkeypatch.setattr(config, "DBManager", manager)
    monkeypatch.setattr(config, "text", lambda sql: sql)

    assert config.selection() == expected
    query = str(db.session.execute.call_args.args[0])
    assert "FROM agent_inference_settings WHERE id = 1" in query


async def test_cloud_proposal_uses_internal_gateway_and_reads_only_text(monkeypatch):
    monkeypatch.setenv("LOGOS_INFERENCE_GATEWAY_URL", "http://gateway:8081/")
    monkeypatch.setenv("LOGOS_INTERNAL_SECRET", "test-secret")
    client = httpx.AsyncClient

    def serve(request):
        assert str(request.url) == "http://gateway:8081/internal/nightly-proposal"
        assert request.headers["authorization"] == "Bearer test-secret"
        assert json.loads(request.read()) == {"model": "m/remote", "instructions": "choose", "context": "metrics"}
        return httpx.Response(
            200,
            json={"content": [{"type": "thinking", "thinking": "ignored"}, {"type": "text", "text": "answer"}]},
        )

    monkeypatch.setattr(
        config.httpx, "AsyncClient", lambda **kwargs: client(transport=httpx.MockTransport(serve), **kwargs)
    )
    body = {"model": "m/remote", "messages": [{"content": "choose"}, {"content": "metrics"}]}
    assert await config.cloud_proposal(body, timeout=1) == "answer"


async def test_missing_internal_configuration_skips_cloud_proposal(monkeypatch):
    monkeypatch.delenv("LOGOS_INTERNAL_SECRET", raising=False)
    assert await config.cloud_proposal({}, timeout=1) is None
