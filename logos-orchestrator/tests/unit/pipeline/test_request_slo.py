"""Unit tests for the SLO tier and environment rank helpers."""

import pytest

from logos.pipeline.request_slo import (
    BACKGROUND_RESOLUTION,
    BATCH_ENVIRONMENT_RANK,
    SloResolution,
    SloTier,
    environment_rank,
    parse_workflow_tag_header,
    resolve_slo_tier,
    tier_for_slo,
)


def test_header_parsing():
    assert parse_workflow_tag_header({"X-Logos-Workflow-Tag": " iris-answer "}) == "iris-answer"
    assert parse_workflow_tag_header({"logos-workflow-tag": "iris-answer"}) == "iris-answer"
    assert parse_workflow_tag_header({}) is None
    assert parse_workflow_tag_header(None) is None
    assert parse_workflow_tag_header({"X-Logos-Workflow-Tag": "   "}) is None


def test_x_prefixed_header_wins_when_both_spellings_are_present_in_any_order():
    first = {"X-Logos-Workflow-Tag": "from-x", "Logos-Workflow-Tag": "from-plain"}
    second = {"Logos-Workflow-Tag": "from-plain", "X-Logos-Workflow-Tag": "from-x"}
    assert parse_workflow_tag_header(first) == "from-x"
    assert parse_workflow_tag_header(second) == "from-x"
    # An unusable X- value falls back to the other spelling.
    assert parse_workflow_tag_header({"X-Logos-Workflow-Tag": "bad tag", "Logos-Workflow-Tag": "from-plain"}) == (
        "from-plain"
    )


def test_header_rejects_unsafe_tags():
    for bad in ["a" * 129, "has space", "new\nline", "quo'te"]:
        assert parse_workflow_tag_header({"X-Logos-Workflow-Tag": bad}) is None
    ok = ("aZ09._:-" * 16)[:128]
    assert len(ok) == 128
    assert parse_workflow_tag_header({"X-Logos-Workflow-Tag": ok}) == ok


def test_tier_for_slo():
    assert tier_for_slo("ux-critical") is SloTier.CRITICAL
    assert tier_for_slo("ux-high-prio") is SloTier.NORMAL
    assert tier_for_slo("ux-background") is SloTier.BACKGROUND
    assert tier_for_slo(None) is SloTier.BACKGROUND
    assert tier_for_slo("bogus") is SloTier.BACKGROUND


@pytest.mark.parametrize("value", ["production", "Production", "PROD", " prod "])
def test_production_type_ranks_7(value):
    assert environment_rank(value, None) == 7


@pytest.mark.parametrize("value", [" test ", "testing", "TEST"])
def test_test_type_ranks_6(value):
    assert environment_rank(value, None) == 6


@pytest.mark.parametrize("value", ["production", "Production", "PROD", " prod "])
def test_production_text_without_a_type_ranks_7(value):
    assert environment_rank(None, value) == 7


@pytest.mark.parametrize("value", [" test ", "testing", "TEST"])
def test_test_text_without_a_type_ranks_6(value):
    assert environment_rank(None, value) == 6
    assert environment_rank("", value) == 6


@pytest.mark.parametrize(
    "role, rank",
    [("logos_admin", 5), ("app_admin", 4), ("app_developer", 3), (None, 1), ("", 1), ("unknown_role", 1)],
)
def test_other_environments_rank_by_owner_role(role, rank):
    for environment in (None, "", "staging", "development"):
        assert environment_rank(None, environment, role) == rank


@pytest.mark.parametrize(
    "role, rank", [("logos_admin", 5), ("app_admin", 4), ("app_developer", 3), (None, 1), ("unknown_role", 1)]
)
def test_development_and_other_types_rank_by_owner_role(role, rank):
    for environment_type in ("development", "other", "Development"):
        assert environment_rank(environment_type, None, role) == rank


def test_type_wins_over_a_contradicting_environment_text():
    assert environment_rank("development", "production", "app_admin") == 4
    assert environment_rank("other", "prod", "app_developer") == 3
    assert environment_rank("production", "test", "app_developer") == 7
    assert environment_rank("test", "production", "logos_admin") == 6


def test_missing_type_falls_back_to_the_environment_text():
    assert environment_rank(None, "production", "app_developer") == 7
    assert environment_rank("  ", "testing", "app_developer") == 6
    assert environment_rank(None, "staging", "app_developer") == 3


@pytest.mark.parametrize("role", ["logos_admin", "app_admin", "app_developer", None])
def test_production_and_test_types_outrank_every_role(role):
    assert environment_rank("production", None, role) == 7
    assert environment_rank("test", None, role) == 6


def test_batch_rank_is_below_every_interactive_rank():
    assert BATCH_ENVIRONMENT_RANK == -1
    assert BATCH_ENVIRONMENT_RANK < environment_rank(None, None, None)


_STEP = {"step_id": 5, "workflow_id": 3, "confirmed_slo": "ux-critical"}
_BACKGROUND = SloResolution(SloTier.BACKGROUND, None, None, None, None)


def test_resolve_known_tag():
    calls = []

    def lookup(team_id, tag):
        calls.append((team_id, tag))
        return dict(_STEP)

    headers = {"X-Logos-Workflow-Tag": "iris-answer"}
    assert resolve_slo_tier(headers, 7, lookup) == SloResolution(SloTier.CRITICAL, "iris-answer", 3, 5, "ux-critical")
    assert calls == [(7, "iris-answer")]


def test_resolve_falls_back_to_background():
    calls = []

    def lookup(team_id, tag):
        calls.append((team_id, tag))
        return None

    def boom(team_id, tag):
        raise RuntimeError("db down")

    headers = {"X-Logos-Workflow-Tag": "iris-answer"}
    assert resolve_slo_tier({}, 7, lookup) == _BACKGROUND
    assert resolve_slo_tier({"X-Logos-Workflow-Tag": "has space"}, 7, lookup) == _BACKGROUND
    assert resolve_slo_tier(headers, None, lookup) == _BACKGROUND
    assert calls == []
    assert resolve_slo_tier(headers, 7, lookup) == _BACKGROUND
    assert calls == [(7, "iris-answer")]
    assert resolve_slo_tier(headers, 7, boom) == _BACKGROUND
    assert BACKGROUND_RESOLUTION == _BACKGROUND


@pytest.fixture
def log_clock(monkeypatch):
    """Isolated tag log state and a controllable clock."""
    from logos.pipeline import request_slo

    now = [1000.0]
    monkeypatch.setattr(request_slo, "_log_state", {})
    monkeypatch.setattr(request_slo.time, "monotonic", lambda: now[0])
    return now


def _reports(caplog, text):
    return [r.getMessage() for r in caplog.records if text in r.getMessage()]


def test_unmatched_tags_are_logged_once_per_team_and_interval(caplog, log_clock):
    def unmatched(headers, team_id):
        return resolve_slo_tier(headers, team_id, lambda _team_id, _tag: None)

    with caplog.at_level("INFO", logger="logos.pipeline.request_slo"):
        # Made-up tags of one team share one report instead of one line each.
        for n in range(3):
            assert unmatched({"X-Logos-Workflow-Tag": f"stale-{n}"}, 7) == _BACKGROUND
        assert len(_reports(caplog, "matches no confirmed workflow step")) == 1
        # Another team is reported on its own.
        assert unmatched({"X-Logos-Workflow-Tag": "stale-0"}, 8) == _BACKGROUND
        assert len(_reports(caplog, "matches no confirmed workflow step")) == 2
        # After the interval the team is reported again, with the requests demoted in between.
        log_clock[0] += 61
        assert unmatched({"X-Logos-Workflow-Tag": "stale-0"}, 7) == _BACKGROUND
    reports = _reports(caplog, "matches no confirmed workflow step")
    assert len(reports) == 3
    assert "(2 more such requests" in reports[-1]
    # An expected state, not a warning.
    assert all(r.levelname == "INFO" for r in caplog.records if "matches no confirmed" in r.getMessage())


def test_failed_lookups_are_logged_once_per_team_and_interval(caplog, log_clock):
    def boom(_team_id, _tag):
        raise RuntimeError("db down")

    with caplog.at_level("INFO", logger="logos.pipeline.request_slo"):
        for _ in range(4):
            assert resolve_slo_tier({"X-Logos-Workflow-Tag": "chat"}, 7, boom) == _BACKGROUND
        assert len(_reports(caplog, "lookup failed")) == 1
        log_clock[0] += 61
        assert resolve_slo_tier({"X-Logos-Workflow-Tag": "chat"}, 7, boom) == _BACKGROUND
    reports = _reports(caplog, "lookup failed")
    assert len(reports) == 2
    assert "(3 more such requests" in reports[-1]
    assert all(r.levelname == "WARNING" and r.exc_info for r in caplog.records if "lookup failed" in r.getMessage())


def test_suppressed_count_of_a_silent_team_is_reported_by_a_later_report(caplog, log_clock):
    def unmatched(team_id):
        return resolve_slo_tier({"X-Logos-Workflow-Tag": "stale"}, team_id, lambda _team_id, _tag: None)

    with caplog.at_level("INFO", logger="logos.pipeline.request_slo"):
        for _ in range(3):
            unmatched(7)
        log_clock[0] += 61
        unmatched(8)  # team 7 stopped sending
    assert any("Team 7: 2 more workflow tag requests" in m for m in _reports(caplog, "more workflow tag requests"))
