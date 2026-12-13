from __future__ import annotations

from unittest.mock import Mock

import pytest
from fastapi import HTTPException, Request

from logos import auth, refcache, role_auth
from logos.dbutils.dbmodules import LoggingLevel


def _api_key_row(key: str = "lg-test-abc") -> dict:
    return {
        "id": 5,
        "key_value": key,
        "name": "My Key",
        "key_type": "application",
        "team_id": 2,
        "user_id": 3,
        "environment": "prod",
        "log": "BILLING",
        "settings": None,
        "default_priority": 10,
    }


class _FakeDBManager:
    def __init__(self, row):
        self.row = row
        self.seen_key = None
        self.key_reads = 0

    def __enter__(self):
        return self

    def __exit__(self, exc_type, exc, tb):
        return False

    def get_api_key_by_value(self, key_value: str):
        self.seen_key = key_value
        self.key_reads += 1
        return self.row if self.row and self.row["key_value"] == key_value else None


def _patch_db(monkeypatch, row):
    fake_db = _FakeDBManager(row)
    monkeypatch.setattr(auth, "DBManager", lambda: fake_db)
    return fake_db


def test_authenticate_api_key_returns_auth_context(monkeypatch):
    fake_db = _patch_db(monkeypatch, _api_key_row("lg-test-abc"))

    ctx = auth.authenticate_api_key({"logos-key": "lg-test-abc"})

    assert fake_db.seen_key == "lg-test-abc"
    assert ctx.key_value == "lg-test-abc"
    assert ctx.api_key_id == 5
    assert ctx.api_key_name == "My Key"
    assert ctx.key_type == "application"
    assert ctx.team_id == 2
    assert ctx.user_id == 3
    assert ctx.environment == "prod"
    assert ctx.log_level == "BILLING"
    assert ctx.settings == {}
    assert ctx.default_priority == 10


def test_authenticate_api_key_invalid_key_raises_401(monkeypatch):
    fake_db = _patch_db(monkeypatch, None)

    with pytest.raises(HTTPException) as exc:
        auth.authenticate_api_key({"logos-key": "bad-key"})

    assert fake_db.seen_key == "bad-key"
    assert exc.value.status_code == 401


@pytest.fixture
def auth_clock(monkeypatch):
    clock = Mock(return_value=100.0)
    monkeypatch.setattr(refcache.time, "monotonic", clock)
    return clock


def test_warm_instances_share_positive_lookups_between_key_and_batch_auth(monkeypatch, auth_clock):
    key = "lg-test-regular-bearer"
    fake_db = _patch_db(monkeypatch, {**_api_key_row(key), "role": "app_admin"})
    headers = {"Authorization": f"Bearer {key}"}
    for instance in range(1, 3):
        cache = refcache.RefCache(ttl_s=60)
        monkeypatch.setattr(refcache, "_cache", cache)
        for authenticate in (auth.authenticate_api_key, auth.authenticate_batch_api_key, auth.authenticate_api_key):
            ctx = authenticate(headers)
            assert ctx.key_value == key
            assert ctx.role == ctx.user_role == "app_admin"
        assert fake_db.key_reads == instance
        assert key not in repr(cache._entries)


@pytest.mark.parametrize("authenticate", [auth.authenticate_api_key, auth.authenticate_batch_api_key])
def test_warm_instances_observe_rotation_and_deactivation_after_ttl(monkeypatch, auth_clock, authenticate):
    fake_db = _patch_db(monkeypatch, _api_key_row("old-key"))
    instances = [refcache.RefCache(ttl_s=3600), refcache.RefCache(ttl_s=3600)]
    for cache in instances:
        monkeypatch.setattr(refcache, "_cache", cache)
        assert authenticate({"logos-key": "old-key"}).api_key_id == 5

    fake_db.row = _api_key_row("new-key")
    auth_clock.return_value = 100.75
    for cache in instances:
        monkeypatch.setattr(refcache, "_cache", cache)
        assert authenticate({"logos-key": "old-key"}).api_key_id == 5
        assert authenticate({"logos-key": "new-key"}).key_value == "new-key"
    assert fake_db.key_reads == 4

    auth_clock.return_value = 101.0
    for cache in instances:
        monkeypatch.setattr(refcache, "_cache", cache)
        with pytest.raises(HTTPException) as exc:
            authenticate({"logos-key": "old-key"})
        assert exc.value.status_code == 401

    fake_db.row = None
    auth_clock.return_value = 101.75
    for cache in instances:
        monkeypatch.setattr(refcache, "_cache", cache)
        with pytest.raises(HTTPException) as exc:
            authenticate({"logos-key": "new-key"})
        assert exc.value.status_code == 401


@pytest.mark.parametrize("ttl", [0.0, 0.25])
def test_admin_check_observes_demotion_at_configured_ttl(monkeypatch, auth_clock, ttl):
    monkeypatch.setenv("LOGOS_REF_CACHE_TTL_S", str(ttl))
    monkeypatch.setattr(refcache, "_cache", None)
    fake_db = _patch_db(monkeypatch, {**_api_key_row(), "role": "logos_admin"})
    monkeypatch.setattr(role_auth, "authenticate_api_key", auth.authenticate_api_key)
    request = Request({"type": "http", "headers": [(b"logos-key", b"lg-test-abc")]})
    assert role_auth.require_logos_admin(request) == "lg-test-abc"

    fake_db.row = {**fake_db.row, "role": "app_developer"}
    if ttl:
        auth_clock.return_value += ttl / 2
        assert role_auth.require_logos_admin(request) == "lg-test-abc"
    auth_clock.return_value = 100.0 + ttl
    with pytest.raises(HTTPException) as exc:
        role_auth.require_logos_admin(request)
    assert exc.value.status_code == 403
    assert fake_db.key_reads == 2


def test_slow_positive_lookup_expires_from_its_start(monkeypatch, auth_clock):
    monkeypatch.setattr(refcache, "_cache", refcache.RefCache(ttl_s=60))
    fake_db = _patch_db(monkeypatch, _api_key_row())
    read = fake_db.get_api_key_by_value

    def slow_read(key):
        row = read(key)
        auth_clock.return_value += 0.75
        return row

    monkeypatch.setattr(fake_db, "get_api_key_by_value", slow_read)
    headers = {"logos-key": "lg-test-abc"}
    assert auth.authenticate_api_key(headers).api_key_id == 5
    fake_db.row = None
    auth_clock.return_value = 101.0
    with pytest.raises(HTTPException) as exc:
        auth.authenticate_api_key(headers)
    assert exc.value.status_code == 401
    assert fake_db.key_reads == 2


def test_invalidation_during_database_read_keeps_old_role_out_of_new_cache(monkeypatch, auth_clock):
    fake_db = _patch_db(monkeypatch, {**_api_key_row(), "role": "logos_admin"})
    read = fake_db.get_api_key_by_value

    def demote_while_reading(key):
        row = read(key)
        fake_db.row = {**row, "role": "app_developer"}
        refcache.invalidate_ref_cache()
        return row

    headers = {"logos-key": "lg-test-abc"}
    monkeypatch.setattr(fake_db, "get_api_key_by_value", demote_while_reading)
    assert auth.authenticate_api_key(headers).role == "logos_admin"
    monkeypatch.setattr(fake_db, "get_api_key_by_value", read)
    assert auth.authenticate_api_key(headers).role == "app_developer"
    assert fake_db.key_reads == 2


def test_unknown_key_can_be_activated_within_the_same_window(monkeypatch, auth_clock):
    monkeypatch.setattr(refcache, "_cache", refcache.RefCache(ttl_s=1))
    fake_db = _patch_db(monkeypatch, None)
    headers = {"logos-key": "lg-test-new-key"}
    for authenticate in (auth.authenticate_api_key, auth.authenticate_batch_api_key):
        with pytest.raises(HTTPException) as exc:
            authenticate(headers)
        assert exc.value.status_code == 401
    fake_db.row = _api_key_row("lg-test-new-key")
    assert auth.authenticate_api_key(headers).api_key_id == 5
    assert fake_db.key_reads == 3


def test_auth_context_is_independent_for_each_request(monkeypatch):
    _patch_db(monkeypatch, _api_key_row())
    first = auth.authenticate_api_key({"logos-key": "lg-test-abc"})
    second = auth.authenticate_api_key({"logos-key": "lg-test-abc"})
    first.cloud_rl = {"rpm": 1, "tpm": 2}
    assert second.cloud_rl is None


def test_authenticate_api_key_missing_key_raises_401(monkeypatch):
    _patch_db(monkeypatch, None)

    with pytest.raises(HTTPException) as exc:
        auth.authenticate_api_key({})

    assert exc.value.status_code == 401


def test_authenticate_api_key_preserves_zero_default_priority(monkeypatch):
    """A key without a configured priority stays 0 (falls back to policy in the pipeline)."""
    row = _api_key_row("lg-test-zero")
    row["default_priority"] = 0

    _patch_db(monkeypatch, row)

    ctx = auth.authenticate_api_key({"logos-key": "lg-test-zero"})

    assert ctx.default_priority == 0


def test_authenticate_api_key_missing_default_priority_defaults_to_zero(monkeypatch):
    row = _api_key_row("lg-test-noprio")
    del row["default_priority"]

    _patch_db(monkeypatch, row)

    ctx = auth.authenticate_api_key({"logos-key": "lg-test-noprio"})

    assert ctx.default_priority == 0


def test_authenticate_logos_key_shim_returns_key_and_api_key_id(monkeypatch):
    _patch_db(monkeypatch, _api_key_row("lg-test-abc"))

    ctx = auth.authenticate_api_key({"logos-key": "lg-test-abc"})

    assert ctx.key_value == "lg-test-abc"
    assert ctx.api_key_id == 5


class _CredentialDB:
    """A database in which the header value is a credential, not a key value."""

    def __init__(self, row):
        self.row = row
        self.seen_by_id = None

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        return False

    def get_api_key_by_value(self, key_value):
        return None  # it is a credential, so the plain lookup finds nothing

    def get_api_key_by_id(self, api_key_id):
        self.seen_by_id = api_key_id
        return self.row if self.row is not None and self.row["id"] == api_key_id else None


def _patch_credential_db(monkeypatch, row):
    from logos import batch_credential

    fake = _CredentialDB(row)
    monkeypatch.setattr(auth, "DBManager", lambda: fake)
    monkeypatch.setenv("LOGOS_INTERNAL_SECRET", "internal")
    credential, _ = batch_credential.issue_batch_credential(row["id"]) if row else (None, None)
    return fake, credential


def test_a_scoped_batch_credential_resolves_to_the_keys_own_row(monkeypatch):
    # The proxy presents the credential in place of the key value; the
    # context carries the key's own value, because the batch lines re-enter
    # the pipeline as the key.
    fake, credential = _patch_credential_db(monkeypatch, _api_key_row("lg-secret-value"))

    ctx = auth.authenticate_batch_api_key({"logos_key": credential})

    assert fake.seen_by_id == 5
    assert ctx.key_value == "lg-secret-value"
    assert ctx.api_key_id == 5


def test_the_batch_path_still_accepts_the_plain_key_value(monkeypatch):
    # Scripts call the Batch API with the key itself; the credential is an
    # addition for the internal proxy, not a replacement.
    _patch_db(monkeypatch, _api_key_row("lg-secret-value"))

    ctx = auth.authenticate_batch_api_key({"logos_key": "lg-secret-value"})

    assert ctx.key_value == "lg-secret-value"
    assert ctx.api_key_id == 5


def test_a_dead_or_tampered_credential_is_a_401_like_any_bad_key(monkeypatch):
    fake, credential = _patch_credential_db(monkeypatch, _api_key_row("lg-secret-value"))

    assert auth.authenticate_batch_api_key({"logos_key": credential}).api_key_id == 5
    fake.row = None
    with pytest.raises(HTTPException) as exc:
        auth.authenticate_batch_api_key({"logos_key": credential})
    assert exc.value.status_code == 401

    # A credential no one here signed: it never reaches the key lookup.
    fake.row = _api_key_row("lg-secret-value")
    fake.seen_by_id = None
    with pytest.raises(HTTPException) as exc:
        auth.authenticate_batch_api_key({"logos_key": credential + "x"})
    assert exc.value.status_code == 401
    assert fake.seen_by_id is None


def test_repeated_failed_auth_from_one_ip_is_rate_limited(monkeypatch):
    from logos import rate_limiter as rate_limiter_mod

    monkeypatch.setattr(rate_limiter_mod, "_rate_limiter", rate_limiter_mod.InMemoryRateLimiter())
    monkeypatch.setattr(rate_limiter_mod, "AUTH_FAILURE_RPM", 2)
    _patch_db(monkeypatch, None)

    for _ in range(2):
        with pytest.raises(HTTPException) as exc:
            auth.authenticate_api_key({"logos-key": "bad-key"}, client_ip="198.51.100.9")
        assert exc.value.status_code == 401

    with pytest.raises(HTTPException) as exc:
        auth.authenticate_api_key({"logos-key": "bad-key"}, client_ip="198.51.100.9")
    assert exc.value.status_code == 429

    # A different source address still has its own budget.
    with pytest.raises(HTTPException) as exc:
        auth.authenticate_api_key({"logos-key": "bad-key"}, client_ip="198.51.100.10")
    assert exc.value.status_code == 401


def test_successful_auth_never_spends_the_failure_budget(monkeypatch):
    from logos import rate_limiter as rate_limiter_mod

    monkeypatch.setattr(rate_limiter_mod, "_rate_limiter", rate_limiter_mod.InMemoryRateLimiter())
    monkeypatch.setattr(rate_limiter_mod, "AUTH_FAILURE_RPM", 1)
    _patch_db(monkeypatch, _api_key_row("lg-test-abc"))

    for _ in range(10):
        ctx = auth.authenticate_api_key({"logos-key": "lg-test-abc"}, client_ip="198.51.100.9")
        assert ctx.key_value == "lg-test-abc"


def test_the_global_key_auth_refuses_a_batch_credential(monkeypatch):
    # The credential is a batch-only bearer: every other route authenticates
    # with key values alone, so it must 401 there — otherwise it would open
    # ordinary inference (and, for an admin-owned key, the role-gated routes)
    # for its whole TTL.
    fake, credential = _patch_credential_db(monkeypatch, _api_key_row("lg-secret-value"))

    with pytest.raises(HTTPException) as exc:
        auth.authenticate_api_key({"logos_key": credential})

    assert exc.value.status_code == 401
    # It is not even resolved: the global path does not know about it.
    assert fake.seen_by_id is None


# ---------------------------------------------------------------------------
# resolve_log_level — per-request logging opt-in via the logos-logging header
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("header_value", "key_level", "expected"),
    [
        # No header: the key's own level is used unchanged (old behavior).
        (None, "BILLING", "BILLING"),
        (None, "FULL", "FULL"),
        # Header present: it overrides the key in both directions.
        ("BILLING", "BILLING", "BILLING"),
        ("FULL", "BILLING", "FULL"),
        ("BILLING", "FULL", "BILLING"),
        ("FULL", "FULL", "FULL"),
        # Plain yes/no words (issue #1170 vocabulary).
        ("yes", "BILLING", "FULL"),
        ("no", "FULL", "BILLING"),
        ("yes", "FULL", "FULL"),
        ("no", "BILLING", "BILLING"),
    ],
    ids=[
        "no-header-billing",
        "no-header-full",
        "billing-billing",
        "full-on-billing",
        "billing-on-full",
        "full-full",
        "yes-on-billing",
        "no-on-full",
        "yes-on-full",
        "no-on-billing",
    ],
)
def test_resolve_log_level_precedence_table(header_value, key_level, expected):
    headers = {} if header_value is None else {"logos-logging": header_value}
    assert auth.resolve_log_level(headers, key_level) == expected


@pytest.mark.parametrize("name", [auth.LOG_LEVEL_HEADER, "logos_logging"])
@pytest.mark.parametrize(
    "case",
    ["full", "Full", "FULL", "billing", "Billing", "BILLING", "yes", "YES", " no ", "No"],
)
def test_resolve_log_level_is_case_insensitive(name, case):
    # Both the header name and the value match case-insensitively.
    normalised = case.strip().lower()
    expected = "FULL" if normalised in ("full", "yes") else "BILLING"
    assert auth.resolve_log_level({name: case}, "BILLING") == expected


def test_resolve_log_level_empty_header_falls_back_to_key():
    # A present-but-empty value is not a consent signal; it is the same as
    # no header at all.
    assert auth.resolve_log_level({"logos-logging": "   "}, "FULL") == "FULL"
    assert auth.resolve_log_level({"logos-logging": ""}, "BILLING") == "BILLING"


def test_resolve_log_level_none_headers_fall_back_to_key():
    assert auth.resolve_log_level(None, "FULL") == "FULL"
    assert auth.resolve_log_level(None, "BILLING") == "BILLING"


def test_resolve_log_level_invalid_value_fails_closed_to_billing():
    # An unrecognized value must not be read as consent to FULL logging: it
    # resolves to the minimum-logging level regardless of the key's default.
    assert auth.resolve_log_level({"logos-logging": "VERBOSE"}, "FULL") == "BILLING"
    assert auth.resolve_log_level({"logos-logging": "maybe"}, "FULL") == "BILLING"
    assert auth.resolve_log_level({"logos-logging": "full "}, "BILLING") == "FULL"


def test_resolve_log_level_normalizes_enum_key_level():
    # The key level may arrive as the LoggingLevel enum (not just a str); the
    # effective value is always returned as a plain string.
    assert auth.resolve_log_level({}, LoggingLevel.FULL) == "FULL"
    assert auth.resolve_log_level({"logos-logging": "BILLING"}, LoggingLevel.FULL) == "BILLING"


@pytest.mark.parametrize(
    ("headers", "expected"),
    [
        (None, None),
        ({}, None),
        ({"logos-logging": ""}, None),
        ({"logos-logging": "   "}, None),
        ({"logos-logging": "FULL"}, "FULL"),
        ({"logos-logging": "yes"}, "FULL"),
        ({"logos_logging": "no"}, "BILLING"),
        ({"logos-logging": "VERBOSE"}, "BILLING"),
    ],
    ids=["none", "empty", "blank", "whitespace", "full", "yes", "no", "unrecognised"],
)
def test_explicit_log_level(headers, expected):
    assert auth.explicit_log_level(headers) == expected
