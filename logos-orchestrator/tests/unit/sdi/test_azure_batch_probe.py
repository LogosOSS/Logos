"""Probing Azure deployments for Batch support before any batch is submitted."""

import datetime
import json

import httpx
import pytest
from fastapi import HTTPException

from logos.sdi import azure_batch_probe
from logos.sdi.azure_batch_probe import needs_probe, probe_deployment, probe_line, probe_provider
from logos.sdi.azure_deployment_sync import plan_sync

PROVIDER = {
    "id": 8,
    "name": "azure",
    "base_url": "https://res.openai.azure.com/openai/deployments/",
    "cloud_provider_type": "azure",
    "api_key": "az-key",
}

SKU_REFUSAL = {
    "errors": {
        "data": [
            {
                "code": "invalid_deployment_type",
                "message": "The current deployment 'gpt-5.6-luna' is using the SKU 'GlobalStandard', which is not "
                "supported for batch jobs.",
            }
        ],
        "object": "list",
    }
}


@pytest.fixture(autouse=True)
def uncapped_provider(monkeypatch):
    # The probe transport tests never need a real ledger.
    async def uncapped(_provider_id):
        return None

    monkeypatch.setattr(azure_batch_probe.provider_spend, "check", uncapped)


def _client(handler, seen):
    def record(request):
        seen.append((request.method, request.url.path))
        return handler(request)

    return httpx.AsyncClient(transport=httpx.MockTransport(record))


def _upstream(creation):
    def handler(request):
        if request.method == "POST" and request.url.path.endswith("/files"):
            return httpx.Response(200, json={"id": "file-probe"})
        if request.method == "POST" and request.url.path.endswith("/batches"):
            return creation(request)
        return httpx.Response(200, json={})

    return handler


def test_the_probe_line_addresses_the_deployment_on_its_operation():
    line = json.loads(probe_line("gpt-41-batch", "chat/completions"))
    assert line["url"] == "/chat/completions"
    assert line["body"]["model"] == "gpt-41-batch"
    assert probe_line("audio", "audio/transcriptions") is None


async def test_a_standard_deployment_is_refused_and_the_upload_is_removed():
    seen = []
    async with _client(_upstream(lambda request: httpx.Response(400, json=SKU_REFUSAL)), seen) as client:
        answer, detail = await probe_deployment(PROVIDER, "gpt-5.6-luna", "responses", client)

    assert answer is False
    assert "GlobalStandard" in detail
    assert ("DELETE", "/openai/v1/files/file-probe") in seen
    assert not any(path.endswith("/cancel") for _, path in seen)


async def test_an_accepted_probe_batch_is_cancelled_at_once():
    seen = []
    accepted = _upstream(lambda request: httpx.Response(200, json={"id": "batch_probe", "status": "validating"}))
    async with _client(accepted, seen) as client:
        answer, _ = await probe_deployment(PROVIDER, "gpt-41-batch", "chat/completions", client)

    assert answer is True
    assert ("POST", "/openai/v1/batches/batch_probe/cancel") in seen
    assert ("DELETE", "/openai/v1/files/file-probe") in seen


async def test_an_unrelated_refusal_is_inconclusive():
    seen = []
    quota = _upstream(lambda request: httpx.Response(429, json={"error": {"message": "Token quota exceeded"}}))
    async with _client(quota, seen) as client:
        answer, detail = await probe_deployment(PROVIDER, "gpt-41", "chat/completions", client)

    assert answer is None
    assert "quota" in detail


@pytest.mark.parametrize("status", [402, 503])
async def test_admission_denial_skips_probe_before_any_upload_or_create(monkeypatch, status):
    checked = []

    async def reject(provider_id):
        checked.append(provider_id)
        raise HTTPException(status, "Provider spend admission refused")

    monkeypatch.setattr(azure_batch_probe.provider_spend, "check", reject)
    seen = []
    async with _client(lambda _request: httpx.Response(500), seen) as client:
        answer, detail = await probe_deployment(PROVIDER, "batch-deployment", "responses", client)

    assert answer is None
    assert f"HTTP {status}" in detail
    assert checked == [PROVIDER["id"]]
    assert seen == []


async def test_admission_rechecks_before_create_and_allows_file_cleanup(monkeypatch):
    checked = []

    async def check(provider_id):
        checked.append(provider_id)
        if len(checked) > 1:
            raise HTTPException(402, "Provider monthly spend limit reached")

    monkeypatch.setattr(azure_batch_probe.provider_spend, "check", check)
    seen = []
    upstream = _upstream(lambda _request: pytest.fail("A denied probe must not create a batch"))
    async with _client(upstream, seen) as client:
        answer, detail = await probe_deployment(PROVIDER, "batch-deployment", "responses", client)

    assert answer is None
    assert "HTTP 402" in detail
    assert checked == [PROVIDER["id"], PROVIDER["id"]]
    assert seen == [("POST", "/openai/v1/files"), ("DELETE", "/openai/v1/files/file-probe")]


async def test_cancellation_and_cleanup_do_not_pass_through_spend_admission(monkeypatch, caplog):
    checked = []
    seen = []

    async def check(provider_id):
        checked.append(provider_id)
        if len(checked) > 2:
            pytest.fail("Stopping work or deleting the probe file must not be gated on the cap")

    def upstream(request):
        if request.url.path.endswith("/cancel"):
            return httpx.Response(409)
        return _upstream(lambda _request: httpx.Response(200, json={"id": "batch_probe"}))(request)

    monkeypatch.setattr(azure_batch_probe.provider_spend, "check", check)
    async with _client(upstream, seen) as client:
        answer, _ = await probe_deployment(PROVIDER, "batch-deployment", "responses", client)

    assert answer is True
    assert checked == [PROVIDER["id"], PROVIDER["id"]]
    assert ("POST", "/openai/v1/batches/batch_probe/cancel") in seen
    assert ("DELETE", "/openai/v1/files/file-probe") in seen
    assert "Could not cancel batch probe batch_probe" in caplog.text


async def test_an_operation_batch_does_not_run_is_not_batchable_without_a_request():
    seen = []
    async with _client(lambda request: httpx.Response(500), seen) as client:
        answer, _ = await probe_deployment(PROVIDER, "audio", "audio/transcriptions", client)

    assert answer is False
    assert seen == []


@pytest.mark.parametrize(
    "result,expected",
    [
        ({"status": "in_progress"}, True),
        ({"status": "validating"}, None),
        ({"status": "failed", "errors": {"data": [{"code": "unsupported_endpoint"}]}}, False),
        ({"status": "failed", "error": {"message": "A prompt is required."}}, None),
        ({"status": "completed", "request_counts": {"failed": 1}}, None),
        (None, None),
    ],
)
async def test_image_probe_checks_validation_without_submitting_a_prompt(result, expected):
    seen = []

    def handler(request):
        if request.method == "POST" and request.url.path.endswith("/files"):
            line = next(json.loads(line) for line in request.content.splitlines() if line.startswith(b"{"))
            assert line["url"] == "/images/generations"
            assert line["body"] == {"model": "image-candidate"}
            return httpx.Response(200, json={"id": "file-probe"})
        if request.url.path.endswith("/batches"):
            assert json.loads(request.content)["endpoint"] == "/images/generations"
            return httpx.Response(200, json={"id": "batch-probe", "status": "validating"})
        if request.method == "GET":
            if result is None:
                raise httpx.ReadTimeout("no status")
            return httpx.Response(200, json={"id": "batch-probe", **result})
        return httpx.Response(200, json={})

    async with _client(handler, seen) as client:
        answer, _ = await probe_deployment(PROVIDER, "image-candidate", "images/generations", client)

    assert answer is expected
    assert seen[-3:] == [
        ("GET", "/openai/v1/batches/batch-probe"),
        ("POST", "/openai/v1/batches/batch-probe/cancel"),
        ("DELETE", "/openai/v1/files/file-probe"),
    ]


@pytest.mark.parametrize(
    "status,body,expected",
    [
        (400, SKU_REFUSAL, False),
        (400, {"error": {"code": "unsupported_batch_endpoint"}}, False),
        (400, {"error": {"message": "Endpoint /images/generations is not supported."}}, False),
        (400, {"error": {"message": "The endpoint '/v1/images/generations' is not supported."}}, False),
        (400, {"error": {"message": "Size is not supported for /images/generations."}}, None),
        (400, {"error": {"message": "Size is not supported for /images/generations in batch mode."}}, None),
        (400, {"error": {"message": "Endpoint /images/generations: quality is not supported."}}, None),
        (400, {"error": {"message": "A prompt is required."}}, None),
        (429, {"error": {"message": "Quota exceeded."}}, None),
    ],
)
async def test_image_probe_distinguishes_refusal_from_inconclusive_creation(status, body, expected):
    seen = []
    async with _client(_upstream(lambda request: httpx.Response(status, json=body)), seen) as client:
        answer, _ = await probe_deployment(PROVIDER, "image-candidate", "images/generations", client)
    assert answer is expected
    assert seen[-1] == ("DELETE", "/openai/v1/files/file-probe")


async def test_image_probe_recognizes_an_unsupported_endpoint_during_upload():
    seen = []
    async with _client(lambda _: httpx.Response(400, json={"error": {"code": "unsupported_endpoint"}}), seen) as client:
        answer, _ = await probe_deployment(PROVIDER, "image-candidate", "images/generations", client)
    assert answer is False
    assert seen == [("POST", "/openai/v1/files")]


def test_a_model_is_probed_again_when_its_deployment_changed_or_the_answer_is_old():
    now = datetime.datetime(2026, 11, 13, tzinfo=datetime.timezone.utc)
    fresh = {"source": "probe", "checked_at": now - datetime.timedelta(days=1)}
    deployment = {"updated_at": (now - datetime.timedelta(days=2)).timestamp()}

    assert needs_probe(None, [deployment], now)
    assert needs_probe({"source": "refusal", "checked_at": now}, [deployment], now)
    assert not needs_probe(fresh, [deployment], now)
    assert needs_probe(fresh, [{"updated_at": now.timestamp()}], now)
    assert needs_probe({"source": "probe", "checked_at": now - datetime.timedelta(days=30)}, [deployment], now)


def test_a_batch_deployment_is_not_chosen_for_interactive_traffic():
    deployments = [
        {"id": "gpt-4.1", "model": "gpt-4.1", "status": "succeeded"},
        {"id": "gpt-4.1-std", "model": "gpt-4.1", "status": "succeeded"},
    ]
    planned = plan_sync("https://res.openai.azure.com", deployments, {"gpt-4.1"})
    assert "/deployments/gpt-4.1-std/" in planned[0]["endpoint"]
    # Without the probe's knowledge the name match wins, as before.
    assert "/deployments/gpt-4.1/" in plan_sync("https://res.openai.azure.com", deployments)[0]["endpoint"]


class _ProbeDB:
    def __init__(self):
        self.records = []
        self.ids = []

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def get_provider_model_deployments(self, provider_id):
        return [{"model_id": 25, "model_name": "gpt-4.1"}, {"model_id": 92, "model_name": "gpt-5.6-luna"}]

    def get_batch_model_support(self, provider_id):
        return {}

    def record_model_batch_probe(
        self,
        provider_id,
        model_id,
        eligible,
        batch_deployment=None,
        detail="",
        batch_deployment_ids=None,
        checked_at=None,
    ):
        self.records.append((provider_id, model_id, eligible, batch_deployment))
        self.ids.append(list(batch_deployment_ids or []))


async def test_image_sync_replaces_a_local_exclusion_with_a_confirmed_batch_deployment(monkeypatch):
    db = _ProbeDB()
    db.get_provider_model_deployments = lambda _: [{"model_id": 25, "model_name": "sample-image"}]
    db.get_batch_model_support = lambda _: {
        25: {
            "source": "probe",
            "eligible": False,
            "checked_at": datetime.datetime.now(datetime.timezone.utc),
            "detail": "image-standard: The Batch API does not run images/generations requests.",
        }
    }
    monkeypatch.setitem(probe_provider.__globals__, "DBManager", lambda: db)
    raw = [{"id": name, "model": "sample-image"} for name in ("image-standard", "image-batch")]
    creations = iter(
        [httpx.Response(200, json={"id": "job", "status": "in_progress"}), httpx.Response(400, json=SKU_REFUSAL)]
    )
    async with _client(_upstream(lambda _: next(creations)), []) as client:
        assert await probe_provider(PROVIDER, raw, client) == 1
    assert db.records == [(8, 25, True, "image-batch")]
    assert db.ids == [["image-batch"]]
    planned = plan_sync(PROVIDER["base_url"], raw, set(db.ids[0]))
    assert "/deployments/image-standard/images/generations" in planned[0]["endpoint"]


async def test_a_model_is_batchable_through_whichever_deployment_accepted(monkeypatch):
    db = _ProbeDB()
    monkeypatch.setitem(probe_provider.__globals__, "DBManager", lambda: db)

    def creation(request):
        model = json.loads(_uploaded["content"])["body"]["model"]
        if model == "gpt-41-batch":
            return httpx.Response(200, json={"id": "batch_probe"})
        return httpx.Response(400, json=SKU_REFUSAL)

    _uploaded = {}

    def handler(request):
        if request.method == "POST" and request.url.path.endswith("/files"):
            body = request.content.decode()
            _uploaded["content"] = next(line for line in body.splitlines() if line.startswith("{"))
            return httpx.Response(200, json={"id": "file-probe"})
        if request.method == "POST" and request.url.path.endswith("/batches"):
            return creation(request)
        return httpx.Response(200, json={})

    raw = [
        {"id": "gpt-41", "model": "gpt-4.1", "status": "succeeded"},
        {"id": "gpt-41-batch", "model": "gpt-4.1", "status": "succeeded"},
        {"id": "gpt-5.6-luna", "model": "gpt-5.6-luna", "status": "succeeded"},
    ]
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        probed = await probe_provider(PROVIDER, raw, client)

    assert probed == 2
    assert sorted(db.records) == [(8, 25, True, "gpt-41-batch"), (8, 92, False, None)]
    assert azure_batch_probe.PROBE_CUSTOM_ID in _uploaded["content"]


def test_a_positive_answer_expires_when_its_batch_deployment_is_gone():
    now = datetime.datetime(2026, 11, 13, tzinfo=datetime.timezone.utc)
    known = {
        "source": "probe",
        "eligible": True,
        "batch_deployment": "gpt-41-batch",
        "batch_deployment_ids": ["gpt-41-batch"],
        "checked_at": now - datetime.timedelta(hours=1),
    }
    old = (now - datetime.timedelta(days=2)).timestamp()

    assert not needs_probe(known, [{"id": "gpt-41", "updated_at": old}, {"id": "gpt-41-batch", "updated_at": old}], now)
    assert needs_probe(known, [{"id": "gpt-41", "updated_at": old}], now)


async def test_every_batch_deployment_of_a_model_is_recorded(monkeypatch):
    db = _ProbeDB()
    db.get_provider_model_deployments = lambda provider_id: [{"model_id": 25, "model_name": "gpt-4.1"}]
    monkeypatch.setitem(probe_provider.__globals__, "DBManager", lambda: db)
    calls = []
    original = probe_provider.__globals__["probe_deployment"]

    async def fake_probe(provider, deployment_id, operation, client):
        calls.append(deployment_id)
        return (deployment_id != "gpt-41-std"), "probe"

    monkeypatch.setitem(probe_provider.__globals__, "probe_deployment", fake_probe)
    raw = [
        {"id": "a-batch", "model": "gpt-4.1", "status": "succeeded"},
        {"id": "gpt-4.1", "model": "gpt-4.1", "status": "succeeded"},
        {"id": "gpt-41-std", "model": "gpt-4.1", "status": "succeeded"},
    ]
    async with httpx.AsyncClient() as client:
        await probe_provider(PROVIDER, raw, client)

    assert sorted(calls) == ["a-batch", "gpt-4.1", "gpt-41-std"]
    assert db.records == [(8, 25, True, "a-batch")]
    assert db.ids == [["a-batch", "gpt-4.1"]]
    # Both batch deployments stay out of interactive routing.
    planned = plan_sync("https://res.openai.azure.com", raw, set(db.ids[0]))
    assert "/deployments/gpt-41-std/" in planned[0]["endpoint"]
    assert original is not fake_probe


class _SyncDB:
    def __init__(self):
        self.support = {}
        self.upserts = []

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def get_batch_model_support(self, provider_id):
        return self.support

    def sync_azure_deployments(self, provider_id, planned, *, provider_base_url):
        self.upserts.append(planned)
        return {"changed": True, "new_models": []}


async def test_a_batch_deployment_found_by_the_probe_leaves_interactive_routing_in_the_same_pass():
    from logos.sdi.azure_deployment_sync import AzureDeploymentSyncService

    db = _SyncDB()
    raw = [
        {"id": "gpt-4.1", "model": "gpt-4.1", "status": "succeeded"},
        {"id": "gpt-41-std", "model": "gpt-4.1", "status": "succeeded"},
    ]

    async def fetch(host, api_key, client):
        return raw

    async def probe(provider, deployments, client):
        db.support = {25: {"eligible": True, "batch_deployment": "gpt-4.1", "batch_deployment_ids": ["gpt-4.1"]}}
        return 1

    async def no_notifications(db):
        return None

    sync = AzureDeploymentSyncService(enabled=False)
    namespace = AzureDeploymentSyncService._sync_provider.__globals__
    patches = {
        "fetch_azure_deployments": fetch,
        "probe_provider": probe,
        "deliver_discovery_notifications": no_notifications,
        "DBManager": lambda: db,
        "BATCH_PROBE_ENABLED": True,
    }
    saved = {name: namespace[name] for name in patches}
    namespace.update(patches)
    try:
        async with httpx.AsyncClient() as client:
            changed, _ = await sync._sync_provider({**PROVIDER, "id": 8}, client)
    finally:
        namespace.update(saved)

    assert changed
    assert len(db.upserts) == 2
    assert "/deployments/gpt-4.1/" in db.upserts[0][0]["endpoint"]
    assert "/deployments/gpt-41-std/" in db.upserts[1][0]["endpoint"]


async def test_a_provider_row_as_the_sync_reads_it_is_probed_on_the_azure_batch_surface(monkeypatch):
    # get_azure_providers rows: the probe must address the resource-level
    # Azure Batch API with the api-key header, whatever else the row carries.
    db = _ProbeDB()
    db.get_provider_model_deployments = lambda provider_id: [{"model_id": 25, "model_name": "gpt-4.1"}]
    monkeypatch.setitem(probe_provider.__globals__, "DBManager", lambda: db)
    seen = []

    def handler(request):
        seen.append((str(request.url), request.headers.get("api-key"), request.headers.get("authorization")))
        if request.url.path.endswith("/files"):
            return httpx.Response(200, json={"id": "file-probe"})
        if request.url.path.endswith("/batches"):
            return httpx.Response(400, json=SKU_REFUSAL)
        return httpx.Response(200, json={})

    row = {"id": 8, "name": "azure", "base_url": PROVIDER["base_url"], "api_key": "az-key"}
    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as client:
        await probe_provider(row, [{"id": "gpt-41", "model": "gpt-4.1", "status": "succeeded"}], client)

    assert seen[0] == ("https://res.openai.azure.com/openai/v1/files", "az-key", None)
    assert db.records == [(8, 25, False, None)]


async def test_a_timed_out_reprobe_keeps_a_confirmed_batch_deployment(monkeypatch):
    db = _ProbeDB()
    db.get_provider_model_deployments = lambda provider_id: [{"model_id": 25, "model_name": "gpt-4.1"}]
    db.get_batch_model_support = lambda provider_id: {
        25: {
            "eligible": True,
            "batch_deployment": "a-batch",
            "batch_deployment_ids": ["a-batch", "gpt-4.1"],
            "source": "probe",
            "checked_at": datetime.datetime(2026, 1, 1, tzinfo=datetime.timezone.utc),
        }
    }
    checked = []
    original_record = db.record_model_batch_probe

    def record(*args, checked_at=None, **kwargs):
        checked.append(checked_at)
        return original_record(*args, **kwargs)

    db.record_model_batch_probe = record
    monkeypatch.setitem(probe_provider.__globals__, "DBManager", lambda: db)

    async def fake_probe(provider, deployment_id, operation, client):
        return {"a-batch": (True, "accepted"), "gpt-4.1": (None, "timeout"), "gpt-41-std": (False, "sku")}[
            deployment_id
        ]

    monkeypatch.setitem(probe_provider.__globals__, "probe_deployment", fake_probe)
    raw = [
        {"id": "a-batch", "model": "gpt-4.1", "status": "succeeded"},
        {"id": "gpt-4.1", "model": "gpt-4.1", "status": "succeeded"},
        {"id": "gpt-41-std", "model": "gpt-4.1", "status": "succeeded"},
    ]
    async with httpx.AsyncClient() as client:
        await probe_provider(PROVIDER, raw, client)

    assert db.records == [(8, 25, True, "a-batch")]
    assert db.ids == [["a-batch", "gpt-4.1"]]
    # Still due for the next sync because one deployment gave no answer.
    assert checked[0] is not None
    assert needs_probe(
        {"source": "probe", "eligible": True, "batch_deployment_ids": db.ids[0], "checked_at": checked[0]},
        raw,
        datetime.datetime.now(datetime.timezone.utc),
    )
    planned = plan_sync("https://res.openai.azure.com", raw, set(db.ids[0]))
    assert "/deployments/gpt-41-std/" in planned[0]["endpoint"]


async def test_a_deleted_batch_deployment_is_dropped_even_when_the_reprobe_is_inconclusive(monkeypatch):
    db = _ProbeDB()
    db.get_provider_model_deployments = lambda provider_id: [{"model_id": 25, "model_name": "gpt-4.1"}]
    db.get_batch_model_support = lambda provider_id: {
        25: {
            "eligible": True,
            "batch_deployment": "gpt-41-batch",
            "batch_deployment_ids": ["gpt-41-batch"],
            "source": "probe",
            "checked_at": datetime.datetime.now(datetime.timezone.utc),
        }
    }
    checked = []
    original_record = db.record_model_batch_probe

    def record(*args, checked_at=None, **kwargs):
        checked.append(checked_at)
        return original_record(*args, **kwargs)

    db.record_model_batch_probe = record
    monkeypatch.setitem(probe_provider.__globals__, "DBManager", lambda: db)

    async def rate_limited(provider, deployment_id, operation, client):
        return None, "HTTP 429"

    monkeypatch.setitem(probe_provider.__globals__, "probe_deployment", rate_limited)
    raw = [{"id": "gpt-41", "model": "gpt-4.1", "status": "succeeded"}]  # gpt-41-batch was deleted
    async with httpx.AsyncClient() as client:
        await probe_provider(PROVIDER, raw, client)

    assert db.records == [(8, 25, False, None)]
    assert db.ids == [[]]
    assert checked[0] is not None  # still due for the next sync
