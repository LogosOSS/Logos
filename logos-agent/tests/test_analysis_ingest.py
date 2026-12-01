"""Ingest of /artifacts/analysis.json after a read-only analysis session."""

from __future__ import annotations

import json
import os
from dataclasses import replace
from pathlib import Path

import pytest
from app import analysis_ingest, db


class _Result:
    def __init__(self, value=None):
        self._value = value

    def scalar_one(self):
        return self._value

    def scalar_one_or_none(self):
        return self._value

    def mappings(self):
        return self

    def first(self):
        return self._value

    def all(self):
        return self._value or []


class _Conn:
    def __init__(
        self,
        *,
        link_slug: str = "acme/repo",
        previous=None,
        previous_workflows=None,
        analysed_commit=None,
        decisions=None,
    ):
        self.statements: list[tuple[str, dict]] = []
        self.previous = previous or []
        self.previous_workflows = previous_workflows or []
        # start_id -> decision row; by default a reviewed row is its own decision.
        self.decisions = decisions
        self.analysed_commit = analysed_commit
        self._next_analysis_id = 9
        self._next_workflow_id = 100
        self._next_step_id = 1000
        self.link_slug = link_slug

    async def __aenter__(self):
        return self

    async def __aexit__(self, *_):
        return False

    async def execute(self, sql, params=None):
        text_sql = " ".join(str(sql).split())
        params = params or {}
        self.statements.append((text_sql, params))
        if "WITH RECURSIVE chain" in text_sql:
            if self.decisions is not None:
                return _Result([{"start_id": k, **v} for k, v in self.decisions.items()])
            return _Result([{"start_id": p["id"], **p} for p in self.previous if p["review_status"] != "pending"])
        if "FROM ai_workflows w" in text_sql and "diagram_set_by_owner" in text_sql:
            return _Result([dict(p) for p in self.previous_workflows])
        if "FROM ai_llm_call_recommendations r" in text_sql:
            return _Result([dict(p) for p in self.previous])
        if "SELECT commit_sha FROM ai_workflow_analyses" in text_sql:
            return _Result(self.analysed_commit)
        if "FROM team_repositories" in text_sql and "SELECT" in text_sql:
            return _Result({"team_id": 7, "repo_slug": self.link_slug})
        if "SELECT id FROM ai_workflow_analyses" in text_sql:
            return _Result(None)
        if "INSERT INTO ai_workflow_analyses" in text_sql:
            aid = self._next_analysis_id
            self._next_analysis_id += 1
            return _Result(aid)
        if "INSERT INTO ai_workflows" in text_sql:
            wid = self._next_workflow_id
            self._next_workflow_id += 1
            return _Result(wid)
        if "INSERT INTO ai_workflow_steps" in text_sql:
            self._next_step_id += 1
            return _Result(self._next_step_id)
        return _Result(None)

    async def commit(self):
        return None

    async def rollback(self):
        return None


def _patch_artifact_root(monkeypatch, tmp_path: Path) -> None:
    monkeypatch.setattr(
        analysis_ingest,
        "settings",
        replace(analysis_ingest.settings, artifact_root=str(tmp_path)),
    )


async def test_ingest_session_marks_failed_when_file_missing(tmp_path, monkeypatch, caplog):
    _patch_artifact_root(monkeypatch, tmp_path)
    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    session = {"id": 3, "team_repository_id": 11}
    with caplog.at_level("INFO"):
        await analysis_ingest.ingest_session(session)
    assert "left no" in caplog.text or "missing" in caplog.text
    assert any(
        "UPDATE ai_workflow_analyses" in sql and params.get("session_id") == 3 for sql, params in conn.statements
    )


async def test_upsert_analysis_from_temp_json(tmp_path, monkeypatch):
    _patch_artifact_root(monkeypatch, tmp_path)
    session_dir = tmp_path / "5"
    session_dir.mkdir()
    payload = {
        "commit_sha": "abc123",
        "workflows": [
            {
                "name": "chat",
                "trigger_summary": "user message",
                "diagram_mermaid": "flowchart TD\n  A-->B",
                "sort_order": 0,
            }
        ],
        "recommendations": [
            {
                "workflow": "chat",
                "file_path": "src/llm.py",
                "start_line": 10,
                "end_line": 40,
                "recommended_slo": "ux-critical",
                "confidence": 0.9,
                "justification": "interactive",
                "traffic_flags": {"night_heavy": False},
            }
        ],
    }
    (session_dir / "analysis.json").write_text(json.dumps(payload), encoding="utf-8")

    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))

    analysis_id = await analysis_ingest.upsert_analysis(
        session_id=5,
        team_repository_id=11,
        payload=payload,
        session_repo_slug="acme/repo",
    )
    assert analysis_id == 9

    kinds = [sql for sql, _ in conn.statements]
    assert any("INSERT INTO ai_workflow_analyses" in sql for sql in kinds)
    assert any("INSERT INTO ai_workflows" in sql for sql in kinds)
    assert any("FOR UPDATE" in sql for sql in kinds)
    rec = next(p for sql, p in conn.statements if "INSERT INTO ai_llm_call_recommendations" in sql)
    assert rec["file_path"] == "src/llm.py"
    assert rec["slo"] == "ux-critical"
    assert rec["workflow_id"] == 100
    assert rec["team_id"] == 7
    assert json.loads(rec["flags"]) == {"night_heavy": False}
    assert json.loads(rec["priority"]) == ["latency", "quality", "price"]

    conn2 = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn2))
    await analysis_ingest.ingest_session({"id": 5, "team_repository_id": 11, "repo_slug": "acme/repo"})
    assert any("INSERT INTO ai_workflows" in sql for sql, _ in conn2.statements)


async def test_upsert_honours_the_legacy_sla_key_of_older_sessions(tmp_path, monkeypatch):
    # A session queued before the analysis task asked for recommended_slo
    # still writes recommended_sla; its tier must be kept, not defaulted.
    _patch_artifact_root(monkeypatch, tmp_path)
    session_dir = tmp_path / "6"
    session_dir.mkdir()
    payload = {
        "commit_sha": "abc123",
        "workflows": [],
        "recommendations": [
            {"file_path": "src/llm.py", "start_line": 10, "end_line": 40, "recommended_sla": "ux-critical"}
        ],
    }
    (session_dir / "analysis.json").write_text(json.dumps(payload), encoding="utf-8")

    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    await analysis_ingest.upsert_analysis(session_id=6, team_repository_id=11, payload=payload)
    rec = next(p for sql, p in conn.statements if "INSERT INTO ai_llm_call_recommendations" in sql)
    assert rec["slo"] == "ux-critical"
    assert json.loads(rec["priority"]) == ["latency", "quality", "price"]


async def test_upsert_rejects_obsolete_slug_after_link_edit(tmp_path, monkeypatch, caplog):
    _patch_artifact_root(monkeypatch, tmp_path)
    session_dir = tmp_path / "42"
    session_dir.mkdir()
    payload = {
        "commit_sha": "oldrepo",
        "workflows": [
            {"name": "chat", "trigger_summary": "x", "diagram_mermaid": "flowchart TD\n  A", "sort_order": 0}
        ],
        "recommendations": [],
    }
    (session_dir / "analysis.json").write_text(json.dumps(payload), encoding="utf-8")

    conn = _Conn(link_slug="acme/new")
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    with caplog.at_level("INFO"):
        await analysis_ingest.ingest_session({"id": 42, "team_repository_id": 11, "repo_slug": "acme/old"})
    assert "obsolete" in caplog.text
    assert not any("INSERT INTO ai_workflow_analyses" in sql for sql, _ in conn.statements)
    assert not any("INSERT INTO ai_workflows" in sql for sql, _ in conn.statements)
    assert any(
        "UPDATE ai_workflow_analyses" in sql and params.get("session_id") == 42 for sql, params in conn.statements
    )


async def test_ingest_rejects_non_object_json(tmp_path, monkeypatch, caplog):
    _patch_artifact_root(monkeypatch, tmp_path)
    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    path = Path(tmp_path) / "8"
    path.mkdir()
    (path / "analysis.json").write_text("[1,2,3]", encoding="utf-8")
    with caplog.at_level("WARNING"):
        await analysis_ingest.ingest_session({"id": 8, "team_repository_id": 1})
    assert "not an object" in caplog.text
    assert any("UPDATE ai_workflow_analyses" in sql for sql, _ in conn.statements)


async def test_ingest_rejects_sibling_session_symlink(tmp_path, monkeypatch, caplog):
    _patch_artifact_root(monkeypatch, tmp_path)
    victim = tmp_path / "10"
    attacker = tmp_path / "11"
    victim.mkdir()
    attacker.mkdir()
    secret = {"commit_sha": "deadbeef", "workflows": [], "recommendations": []}
    (victim / "analysis.json").write_text(json.dumps(secret), encoding="utf-8")
    (attacker / "analysis.json").symlink_to(victim / "analysis.json")

    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    with caplog.at_level("WARNING"):
        await analysis_ingest.ingest_session({"id": 11, "team_repository_id": 99})
    assert "unsafe" in caplog.text or "symlink" in caplog.text.lower() or "analysis.json" in caplog.text
    assert not any("INSERT INTO ai_workflows" in sql for sql, _ in conn.statements)
    assert any("UPDATE ai_workflow_analyses" in sql for sql, _ in conn.statements)


async def test_ingest_rejects_oversized_artifact(tmp_path, monkeypatch, caplog):
    _patch_artifact_root(monkeypatch, tmp_path)
    session_dir = tmp_path / "12"
    session_dir.mkdir()
    huge = b"{" + b'"x":"' + (b"a" * (analysis_ingest.settings.artifact_max_bytes + 10)) + b'"}'
    (session_dir / "analysis.json").write_bytes(huge)
    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    with caplog.at_level("WARNING"):
        await analysis_ingest.ingest_session({"id": 12, "team_repository_id": 1})
    assert "unsafe" in caplog.text or "exceeds" in caplog.text
    assert any("UPDATE ai_workflow_analyses" in sql for sql, _ in conn.statements)


async def test_ingest_rejects_fifo_without_hanging(tmp_path, monkeypatch, caplog):
    _patch_artifact_root(monkeypatch, tmp_path)
    session_dir = tmp_path / "13"
    session_dir.mkdir()
    fifo = session_dir / "analysis.json"
    os.mkfifo(fifo)
    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    with caplog.at_level("WARNING"):
        await analysis_ingest.ingest_session({"id": 13, "team_repository_id": 1})
    assert "unsafe" in caplog.text or "regular file" in caplog.text
    assert any("UPDATE ai_workflow_analyses" in sql for sql, _ in conn.statements)


def _previous(**overrides):
    row = {
        "id": 501,
        "file_path": "src/llm.py",
        "start_line": 12,
        "workflow_name": "chat",
        "review_status": "accepted",
        "recommended_slo": "ux-critical",
        "objective_priority": json.dumps(["latency", "quality", "price"]),
        "confirmed_slo": "ux-critical",
        "confirmed_objective_priority": json.dumps(["latency", "quality", "price"]),
        "api_key_id": 33,
        "reviewed_by": 4,
        "reviewed_at": "2026-10-01T10:00:00Z",
        "detected_model": None,
        "model_set_by_owner": False,
    }
    row.update(overrides)
    return row


def _one_rec_payload(**rec):
    return {
        "commit_sha": "def456",
        "workflows": [
            {"name": "chat", "trigger_summary": "x", "diagram_mermaid": "flowchart TD\n  A", "sort_order": 0}
        ],
        "recommendations": [
            {
                "workflow": "chat",
                "file_path": "src/llm.py",
                "start_line": 10,
                "recommended_slo": "ux-critical",
                "detected_model": "gpt-guess",
                **rec,
            }
        ],
    }


async def _ingest_all(monkeypatch, previous, payload, decisions=None, previous_workflows=None):
    conn = _Conn(previous=previous, decisions=decisions, previous_workflows=previous_workflows)
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    await analysis_ingest.upsert_analysis(session_id=5, team_repository_id=11, payload=payload)
    return conn


async def _ingest_with_previous(monkeypatch, previous, payload, decisions=None, previous_workflows=None):
    conn = await _ingest_all(monkeypatch, previous, payload, decisions, previous_workflows)
    return [p for sql, p in conn.statements if "INSERT INTO ai_llm_call_recommendations" in sql][0]


async def test_reanalysis_keeps_an_unchanged_decision(monkeypatch):
    rec = await _ingest_with_previous(monkeypatch, [_previous()], _one_rec_payload())
    assert rec["review_status"] == "accepted"
    assert json.loads(rec["confirmed_priority"]) == ["latency", "quality", "price"]
    assert rec["api_key_id"] == 33
    assert rec["previous_id"] == 501
    assert rec["carried_over"] is True


async def test_reanalysis_proposes_a_change_instead_of_overwriting(monkeypatch):
    rec = await _ingest_with_previous(monkeypatch, [_previous()], _one_rec_payload(recommended_slo="ux-background"))
    assert rec["review_status"] == "pending"
    assert rec["confirmed_slo"] is None
    assert rec["api_key_id"] is None
    assert rec["previous_id"] == 501  # the UI shows the previous decision beside the proposal
    assert rec["carried_over"] is False


async def test_reanalysis_keeps_the_model_the_owner_picked(monkeypatch):
    previous = _previous(review_status="pending", detected_model="openai/gpt-oss-120b", model_set_by_owner=True)
    rec = await _ingest_with_previous(monkeypatch, [previous], _one_rec_payload())
    assert rec["detected_model"] == "openai/gpt-oss-120b"
    assert rec["model_set_by_owner"] is True
    assert rec["review_status"] == "pending"


async def test_a_new_call_site_starts_pending_without_a_predecessor(monkeypatch):
    rec = await _ingest_with_previous(monkeypatch, [_previous(file_path="src/other.py")], _one_rec_payload())
    assert rec["review_status"] == "pending"
    assert rec["previous_id"] is None
    assert rec["detected_model"] == "gpt-guess"


async def _ingest_unchanged(tmp_path, monkeypatch, *, claimed, analysed):
    _patch_artifact_root(monkeypatch, tmp_path)
    session_dir = tmp_path / "77"
    session_dir.mkdir()
    (session_dir / "analysis.json").write_text(json.dumps({"unchanged": True, "commit_sha": claimed}), encoding="utf-8")
    conn = _Conn(analysed_commit=analysed)
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    await analysis_ingest.ingest_session({"id": 77, "team_repository_id": 11, "repo_slug": "acme/repo"})
    return conn


async def test_unchanged_session_is_recorded_as_skipped(tmp_path, monkeypatch):
    conn = await _ingest_unchanged(tmp_path, monkeypatch, claimed="a" * 40, analysed="a" * 40)
    skip = next(sql for sql, _ in conn.statements if "SET status = 'skipped'" in sql)
    # A row recovery already settled (e.g. cancelled mid-finalize) stays as it is.
    assert "AND status IN ('queued', 'running')" in skip
    assert not any("INSERT INTO ai_workflows" in sql for sql, _ in conn.statements)


async def test_unchanged_claim_at_another_commit_is_a_failure(tmp_path, monkeypatch):
    conn = await _ingest_unchanged(tmp_path, monkeypatch, claimed="b" * 40, analysed="a" * 40)
    assert not any("SET status = 'skipped'" in sql for sql, _ in conn.statements)
    assert any("SET status = 'failed'" in sql for sql, _ in conn.statements)


async def test_an_added_call_site_in_the_same_file_does_not_take_the_existing_review(monkeypatch):
    payload = _one_rec_payload()
    payload["workflows"].append({"name": "summary", "diagram_mermaid": "flowchart TD\n  A", "sort_order": 1})
    # The new workflow is listed first and sits nearer the old line.
    payload["recommendations"].insert(
        0, {"workflow": "summary", "file_path": "src/llm.py", "start_line": 12, "recommended_slo": "ux-critical"}
    )
    conn = await _ingest_all(monkeypatch, [_previous()], payload)
    summary, chat = [p for sql, p in conn.statements if "INSERT INTO ai_llm_call_recommendations" in sql]
    assert chat["review_status"] == "accepted" and chat["previous_id"] == 501
    assert summary["review_status"] == "pending" and summary["previous_id"] is None


async def test_ambiguous_rows_in_one_file_stay_pending(monkeypatch):
    payload = _one_rec_payload(workflow="")
    payload["recommendations"].append({"file_path": "src/llm.py", "start_line": 90, "recommended_slo": "ux-critical"})
    previous = [_previous(workflow_name=None), _previous(id=502, start_line=95, workflow_name=None)]
    conn = await _ingest_all(monkeypatch, previous, payload)
    recs = [p for sql, p in conn.statements if "INSERT INTO ai_llm_call_recommendations" in sql]
    assert [r["previous_id"] for r in recs] == [None, None]
    assert all(r["review_status"] == "pending" for r in recs)


async def test_the_decision_before_an_unreviewed_proposal_still_counts(monkeypatch):
    # A accepted ux-critical; B proposed ux-background and is still pending; the new
    # analysis proposes ux-critical again -> A's review comes back.
    b_row = _previous(id=601, review_status="pending", confirmed_slo=None, confirmed_objective_priority=None)
    a_decision = {k: v for k, v in _previous(id=600).items() if k not in ("file_path", "start_line", "workflow_name")}
    rec = await _ingest_with_previous(monkeypatch, [b_row], _one_rec_payload(), decisions={601: a_decision})
    assert rec["previous_id"] == 601
    assert rec["review_status"] == "accepted"
    assert rec["api_key_id"] == 33
    assert rec["carried_over"] is True


async def test_reanalysis_keeps_an_owner_edited_diagram_and_stores_a_proposal(monkeypatch):
    previous_wf = {
        "name": "chat",
        "diagram_mermaid": "flowchart TD\n  Owner-->Edit",
        "diagram_set_by_owner": True,
        "proposed_diagram_mermaid": None,
    }
    payload = _one_rec_payload()
    payload["workflows"][0]["diagram_mermaid"] = "flowchart TD\n  Agent-->New"
    conn = await _ingest_all(monkeypatch, [_previous()], payload, previous_workflows=[previous_wf])
    wf = next(p for sql, p in conn.statements if "INSERT INTO ai_workflows" in sql)
    assert wf["diagram"] == "flowchart TD\n  Owner-->Edit"
    assert wf["diagram_set_by_owner"] is True
    assert wf["proposed"] == "flowchart TD\n  Agent-->New"


async def test_reanalysis_takes_the_agent_diagram_when_the_owner_did_not_edit(monkeypatch):
    previous_wf = {
        "name": "chat",
        "diagram_mermaid": "flowchart TD\n  Old-->Flow",
        "diagram_set_by_owner": False,
        "proposed_diagram_mermaid": None,
    }
    payload = _one_rec_payload()
    payload["workflows"][0]["diagram_mermaid"] = "flowchart TD\n  Agent-->New"
    conn = await _ingest_all(monkeypatch, [_previous()], payload, previous_workflows=[previous_wf])
    wf = next(p for sql, p in conn.statements if "INSERT INTO ai_workflows" in sql)
    assert wf["diagram"] == "flowchart TD\n  Agent-->New"
    assert wf["diagram_set_by_owner"] is False
    assert wf["proposed"] is None


async def test_reanalysis_clears_a_proposal_when_the_agent_matches_the_owner(monkeypatch):
    previous_wf = {
        "name": "chat",
        "diagram_mermaid": "flowchart TD\n  Owner-->Edit",
        "diagram_set_by_owner": True,
        "proposed_diagram_mermaid": "flowchart TD\n  Stale-->Proposal",
    }
    payload = _one_rec_payload()
    payload["workflows"][0]["diagram_mermaid"] = "flowchart TD\n  Owner-->Edit\n"
    conn = await _ingest_all(monkeypatch, [_previous()], payload, previous_workflows=[previous_wf])
    wf = next(p for sql, p in conn.statements if "INSERT INTO ai_workflows" in sql)
    assert wf["diagram"] == "flowchart TD\n  Owner-->Edit"
    assert wf["diagram_set_by_owner"] is True
    assert wf["proposed"] is None


async def test_reanalysis_does_not_repropose_a_dismissed_diagram(monkeypatch):
    previous_wf = {
        "name": "chat",
        "diagram_mermaid": "flowchart TD\n  Owner-->Edit",
        "diagram_set_by_owner": True,
        "proposed_diagram_mermaid": None,
        "dismissed_diagram_mermaid": "flowchart TD\n  Agent-->New",
    }
    payload = _one_rec_payload()
    payload["workflows"][0]["diagram_mermaid"] = "flowchart TD\n  Agent-->New  \n"
    conn = await _ingest_all(monkeypatch, [_previous()], payload, previous_workflows=[previous_wf])
    wf = next(p for sql, p in conn.statements if "INSERT INTO ai_workflows" in sql)
    assert wf["diagram"] == "flowchart TD\n  Owner-->Edit"
    assert wf["proposed"] is None
    assert wf["dismissed"] == "flowchart TD\n  Agent-->New"


async def test_reanalysis_proposes_a_new_diagram_after_a_dismissal(monkeypatch):
    previous_wf = {
        "name": "chat",
        "diagram_mermaid": "flowchart TD\n  Owner-->Edit",
        "diagram_set_by_owner": True,
        "proposed_diagram_mermaid": None,
        "dismissed_diagram_mermaid": "flowchart TD\n  Agent-->New",
    }
    payload = _one_rec_payload()
    payload["workflows"][0]["diagram_mermaid"] = "flowchart TD\n  Agent-->Newer"
    conn = await _ingest_all(monkeypatch, [_previous()], payload, previous_workflows=[previous_wf])
    wf = next(p for sql, p in conn.statements if "INSERT INTO ai_workflows" in sql)
    assert wf["proposed"] == "flowchart TD\n  Agent-->Newer"


def _owner_wf(name="chat", diagram="flowchart TD\n  Owner-->Edit"):
    return {
        "name": name,
        "diagram_mermaid": diagram,
        "diagram_set_by_owner": True,
        "proposed_diagram_mermaid": None,
        "dismissed_diagram_mermaid": None,
    }


async def test_reanalysis_keeps_an_owner_edit_when_the_workflow_name_changes_case(monkeypatch):
    payload = _one_rec_payload(workflow="Chat")
    payload["workflows"][0]["name"] = "Chat"
    payload["workflows"][0]["diagram_mermaid"] = "flowchart TD\n  Agent-->New"
    conn = await _ingest_all(monkeypatch, [_previous()], payload, previous_workflows=[_owner_wf()])
    wf = next(p for sql, p in conn.statements if "INSERT INTO ai_workflows" in sql)
    assert wf["name"] == "Chat"
    assert wf["diagram"] == "flowchart TD\n  Owner-->Edit"
    assert wf["diagram_set_by_owner"] is True
    assert wf["proposed"] == "flowchart TD\n  Agent-->New"


async def test_reanalysis_follows_a_renamed_workflow_by_its_call_sites(monkeypatch):
    payload = _one_rec_payload(workflow="Support conversation")
    payload["workflows"][0]["name"] = "Support conversation"
    conn = await _ingest_all(monkeypatch, [_previous()], payload, previous_workflows=[_owner_wf()])
    wf = next(p for sql, p in conn.statements if "INSERT INTO ai_workflows" in sql)
    assert wf["diagram"] == "flowchart TD\n  Owner-->Edit"
    assert wf["diagram_set_by_owner"] is True


def test_match_workflows_skips_an_ambiguous_call_site_overlap():
    previous_recs = [{"workflow_name": "chat", "file_path": "src/llm.py"}]
    workflows = [{"name": "Support"}, {"name": "Tutor"}]
    recommendations = [
        {"workflow": "Support", "file_path": "src/llm.py"},
        {"workflow": "Tutor", "file_path": "src/llm.py"},
    ]
    assert analysis_ingest.match_workflows([_owner_wf()], previous_recs, workflows, recommendations) == {}


_CHAT_SUMMARY_RECS = [
    {"workflow_name": "chat", "file_path": "src/llm.py"},
    {"workflow_name": "summary", "file_path": "src/llm.py"},
    {"workflow_name": "summary", "file_path": "src/summary.py"},
]


@pytest.mark.parametrize("order", [("chat", "summary"), ("summary", "chat")])
def test_match_workflows_pairs_renamed_workflows_regardless_of_order(order):
    previous = [_owner_wf(name, f"flowchart TD\n  {name}") for name in order]
    workflows = [{"name": "Conversation"}, {"name": "Digest"}]
    recommendations = [
        {"workflow": "Conversation", "file_path": "src/llm.py"},
        {"workflow": "Digest", "file_path": "src/llm.py"},
        {"workflow": "Digest", "file_path": "src/summary.py"},
    ]
    matched = analysis_ingest.match_workflows(previous, _CHAT_SUMMARY_RECS, workflows, recommendations)
    assert matched[0]["name"] == "chat" and matched[1]["name"] == "summary"


@pytest.mark.parametrize("order", [("chat", "summary"), ("summary", "chat")])
def test_match_workflows_does_not_give_a_removed_workflows_diagram_to_a_stronger_match(order):
    previous = [_owner_wf(name, f"flowchart TD\n  {name}") for name in order]
    workflows = [{"name": "Digest"}]
    recommendations = [
        {"workflow": "Digest", "file_path": "src/llm.py"},
        {"workflow": "Digest", "file_path": "src/summary.py"},
    ]
    matched = analysis_ingest.match_workflows(previous, _CHAT_SUMMARY_RECS, workflows, recommendations)
    assert matched[0]["name"] == "summary"


def test_match_workflows_prefers_a_name_match_over_call_sites():
    previous = [_owner_wf("chat"), _owner_wf("summary", "flowchart TD\n  S")]
    previous_recs = [{"workflow_name": "summary", "file_path": "src/llm.py"}]
    workflows = [{"name": "Summary"}, {"name": "chat"}]
    recommendations = [{"workflow": "chat", "file_path": "src/llm.py"}]
    matched = analysis_ingest.match_workflows(previous, previous_recs, workflows, recommendations)
    assert matched[0]["name"] == "summary" and matched[1]["name"] == "chat"


def test_match_recommendations_prefers_the_same_workflow_then_the_nearest_line():
    previous = [
        {"id": 1, "file_path": "a.py", "workflow_name": "chat", "start_line": 10},
        {"id": 2, "file_path": "a.py", "workflow_name": "chat", "start_line": 50},
    ]
    current = [
        {"file_path": "a.py", "workflow_name": "chat", "start_line": 48},
        {"file_path": "a.py", "workflow_name": "chat", "start_line": 12},
    ]
    matched = analysis_ingest.match_recommendations(previous, current)
    assert {i: m["id"] for i, m in matched.items()} == {0: 2, 1: 1}


def test_an_oversized_group_stays_unmatched_instead_of_building_every_pair(monkeypatch):
    monkeypatch.setattr(analysis_ingest, "MAX_MATCH_PAIRS_PER_GROUP", 4)
    rows = [{"file_path": "a.py", "workflow_name": "chat", "start_line": i} for i in range(3)]
    previous = [{"id": i, **r} for i, r in enumerate(rows)]
    assert analysis_ingest.match_recommendations(previous, rows) == {}  # 3 x 3 > 4: left pending
    assert len(analysis_ingest.match_recommendations(previous[:2], rows[:2])) == 2


def test_matching_ten_thousand_rows_in_one_group_is_cheap():
    rows = [{"file_path": "a.py", "workflow_name": "chat", "start_line": i} for i in range(10_000)]
    previous = [{"id": i, **r} for i, r in enumerate(rows)]
    assert analysis_ingest.match_recommendations(previous, rows) == {}


# ---------------------------------------------------------------------------
# Workflow steps: tags, links and carry-over
# ---------------------------------------------------------------------------


class _StepStore:
    """In-memory ai_workflows / ai_workflow_steps shared by the connections of one test."""

    def __init__(self):
        self.workflows: dict[int, dict] = {}
        self.steps: list[dict] = []
        self.next_workflow_id = 100
        self.next_step_id = 1000

    def add_workflow(self, analysis_id, name, team_id=7):
        wid = self.next_workflow_id
        self.next_workflow_id += 1
        self.workflows[wid] = {"id": wid, "analysis_id": analysis_id, "name": name, "team_id": team_id}
        return wid

    def add_step(self, workflow_id, name, *, tag=None, confirmed_slo=None, team_id=7, slo="ux-high-prio"):
        sid = self.next_step_id
        self.next_step_id += 1
        self.steps.append(
            {
                "id": sid,
                "workflow_id": workflow_id,
                "team_id": team_id,
                "name": name,
                "sort_order": len(self.steps),
                "tag": tag,
                "recommended_slo": slo,
                "confirmed_slo": confirmed_slo,
            }
        )
        return sid

    def step(self, sid):
        return next(s for s in self.steps if s["id"] == sid)

    def of_analysis(self, analysis_id):
        ids = {w for w, row in self.workflows.items() if row["analysis_id"] == analysis_id}
        return [s for s in self.steps if s["workflow_id"] in ids]


class _StepConn(_Conn):
    """A connection that answers the step statements from a shared store."""

    def __init__(
        self, store, *, analysis_id, previous_analysis_id=None, existing_analysis_id=None, team_id=7, **kwargs
    ):
        super().__init__(**kwargs)
        self.store = store
        self.team_id = team_id
        self._next_analysis_id = analysis_id
        self.previous_analysis_id = previous_analysis_id
        self.existing_analysis_id = existing_analysis_id

    async def execute(self, sql, params=None):
        text_sql = " ".join(str(sql).split())
        params = params or {}
        store = self.store
        if "FROM team_repositories" in text_sql and "SELECT" in text_sql:
            self.statements.append((text_sql, params))
            return _Result({"team_id": self.team_id, "repo_slug": self.link_slug})
        if "pg_advisory_xact_lock" in text_sql:
            self.statements.append((text_sql, params))
            return _Result(None)
        if "SELECT tag FROM ai_workflow_steps" in text_sql:
            self.statements.append((text_sql, params))
            return _Result([{"tag": s["tag"]} for s in store.steps if s["team_id"] == params["team_id"] and s["tag"]])
        if "SELECT id FROM ai_workflow_analyses" in text_sql:
            self.statements.append((text_sql, params))
            return _Result(self.existing_analysis_id)
        if "DELETE FROM ai_workflows" in text_sql:
            self.statements.append((text_sql, params))
            gone = {w for w, row in store.workflows.items() if row["analysis_id"] == params["id"]}
            store.steps = [s for s in store.steps if s["workflow_id"] not in gone]
            store.workflows = {w: row for w, row in store.workflows.items() if w not in gone}
            return _Result(None)
        if "INSERT INTO ai_workflows" in text_sql:
            self.statements.append((text_sql, params))
            return _Result(store.add_workflow(params["analysis_id"], params["name"], self.team_id))
        if "FROM ai_workflows w" in text_sql and "diagram_set_by_owner" in text_sql:
            self.statements.append((text_sql, params))
            rows = [
                {"id": w["id"], "name": w["name"], "diagram_mermaid": "", "diagram_set_by_owner": False}
                for w in store.workflows.values()
                if w["analysis_id"] == self.previous_analysis_id
            ]
            return _Result(rows)
        if "SELECT w.name AS workflow_name" in text_sql:
            self.statements.append((text_sql, params))
            return _Result(
                [
                    {
                        "workflow_name": store.workflows[s["workflow_id"]]["name"],
                        "name": s["name"],
                        "tag": s["tag"],
                        "confirmed_slo": s["confirmed_slo"],
                    }
                    for s in store.of_analysis(params["id"])
                ]
            )
        if "FROM ai_workflow_steps s" in text_sql:
            self.statements.append((text_sql, params))
            rows = [dict(s) for s in store.steps if s["workflow_id"] in params["ids"]]
            return _Result(rows)
        if "UPDATE ai_workflow_steps SET tag = NULL" in text_sql:
            self.statements.append((text_sql, params))
            store.step(params["id"])["tag"] = None
            return _Result(None)
        if "INSERT INTO ai_workflow_steps" in text_sql:
            self.statements.append((text_sql, params))
            tag = params["tag"]
            if tag is not None and any(s["team_id"] == params["team_id"] and s["tag"] == tag for s in store.steps):
                raise AssertionError(f"unique (team_id, tag) violated for {tag!r}")
            sid = store.add_step(
                params["workflow_id"],
                params["name"],
                tag=tag,
                confirmed_slo=params["confirmed_slo"],
                team_id=params["team_id"],
                slo=params["recommended_slo"],
            )
            store.step(sid)["sort_order"] = params["sort_order"]
            return _Result(sid)
        return await super().execute(sql, params)


def _steps_payload(*recs, workflow="chat"):
    return {
        "commit_sha": "def456",
        "workflows": [{"name": workflow, "diagram_mermaid": "flowchart TD\n  A", "sort_order": 0}],
        "recommendations": [{"workflow": workflow, "file_path": "src/llm.py", **rec} for rec in recs],
    }


async def _ingest_steps(
    monkeypatch, store, payload, *, analysis_id, team_repository_id=11, session_id=5, **conn_kwargs
):
    conn = _StepConn(store, analysis_id=analysis_id, **conn_kwargs)
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    await analysis_ingest.upsert_analysis(session_id=session_id, team_repository_id=team_repository_id, payload=payload)
    return conn


def _rec_inserts(conn):
    return [p for sql, p in conn.statements if "INSERT INTO ai_llm_call_recommendations" in sql]


def test_normalize_workflow_tag():
    normalize = analysis_ingest.normalize_workflow_tag
    assert normalize("Summarise Ticket") == "summarise-ticket"
    assert normalize("  Summarise_ticket!! (v2)  ") == "summarise-ticket-v2"
    assert normalize("a -- b___c") == "a-b-c"
    assert normalize("--Edge--") == "edge"
    assert normalize("Über naïve") == "ber-nave"
    assert normalize("'; DROP TABLE x;--") == "drop-table-x"
    assert normalize("") is None
    assert normalize("   ") is None
    assert normalize("!!!") is None
    assert normalize(None) is None
    long = normalize("a" * 200)
    assert long == "a" * 80
    assert normalize("a" * 79 + " b") == "a" * 79


def test_unique_workflow_tag_adds_numeric_suffix_and_respects_80_chars():
    unique = analysis_ingest.unique_workflow_tag
    taken: set[str] = {"summarise"}
    assert unique("summarise", taken) == "summarise-2"
    assert unique("summarise", taken) == "summarise-3"
    assert unique("fresh", taken) == "fresh"
    assert taken == {"summarise", "summarise-2", "summarise-3", "fresh"}
    assert unique(None, taken) is None

    base = "a" * 80
    taken = {base}
    second = unique(base, taken)
    assert second == "a" * 78 + "-2" and len(second) == 80
    third = unique(base, taken)
    assert third == "a" * 78 + "-3" and len(third) == 80
    assert taken == {base, second, third}

    many = {f"t-{i}" for i in range(2, 12)} | {"t"}
    assert unique("t", many) == "t-12"
    # A base cut for the suffix never leaves a dangling hyphen.
    dashed = "a" * 77 + "-" + "bb"
    assert unique(dashed, {dashed}) == "a" * 77 + "-2" and len(unique(dashed, {dashed})) == 79
    ten = {"b" * 80} | {"b" * 78 + f"-{i}" for i in range(2, 10)}
    result = unique("b" * 80, ten)
    assert result == "b" * 77 + "-10" and len(result) == 80


async def test_ingest_creates_one_step_per_call_and_links_recommendations(monkeypatch):
    store = _StepStore()
    payload = _steps_payload(
        {"start_line": 30, "step": "Summarise", "recommended_slo": "ux-background"},
        {"start_line": 10, "step": "Classify", "recommended_slo": "ux-critical"},
        {"start_line": 5, "step": " Summarise ", "recommended_slo": "ux-critical"},
    )
    conn = await _ingest_steps(monkeypatch, store, payload, analysis_id=9)
    steps = store.of_analysis(9)
    # Steps follow line order; the second call of the same name is disambiguated.
    assert [(s["name"], s["sort_order"], s["tag"]) for s in steps] == [
        ("Summarise", 0, "summarise"),
        ("Classify", 1, "classify"),
        ("Summarise (2)", 2, "summarise-2"),
    ]
    assert [s["recommended_slo"] for s in steps] == ["ux-critical", "ux-critical", "ux-background"]
    assert all(s["confirmed_slo"] is None and s["team_id"] == 7 for s in steps)
    recs = _rec_inserts(conn)
    by_line = {r["start_line"]: r["step_id"] for r in recs}
    assert by_line[5] == steps[0]["id"]
    assert by_line[10] == steps[1]["id"]
    assert by_line[30] == steps[2]["id"]
    assert len(set(by_line.values())) == 3
    # Tags reach SQL only as bound parameters, and the team lock comes first.
    statements = [sql for sql, _ in conn.statements]
    lock = next(
        i for i, sql in enumerate(statements) if "pg_advisory_xact_lock(hashtext('ai-workflow-tags'), :team_id)" in sql
    )
    first_insert = next(i for i, sql in enumerate(statements) if "INSERT INTO ai_workflow_steps" in sql)
    assert lock < first_insert
    step_sql = next(sql for sql in statements if "INSERT INTO ai_workflow_steps" in sql)
    assert ":tag" in step_sql and "summarise" not in step_sql


async def test_node_id_of_a_call_reaches_its_step_and_a_malformed_one_does_not(monkeypatch):
    store = _StepStore()
    payload = _steps_payload(
        {"start_line": 1, "step": "Generate", "node": "B", "recommended_slo": "ux-critical"},
        {"start_line": 2, "step": "Rewrite", "node": "C d", "recommended_slo": "ux-critical"},
        {"start_line": 3, "step": "Refine", "recommended_slo": "ux-critical"},
    )
    conn = await _ingest_steps(monkeypatch, store, payload, analysis_id=9)
    inserts = [params for sql, params in conn.statements if "INSERT INTO ai_workflow_steps" in sql]
    assert [(p["name"], p["node_id"]) for p in inserts] == [("Generate", "B"), ("Rewrite", None), ("Refine", None)]
    assert "node_id" in next(sql for sql, _ in conn.statements if "INSERT INTO ai_workflow_steps" in sql)


async def test_missing_step_name_falls_back_to_numbered_step(monkeypatch):
    store = _StepStore()
    payload = _steps_payload(
        {"start_line": 1},
        {"start_line": 2, "step_name": "Legacy name"},
        {"start_line": 3, "step": "  "},
    )
    conn = await _ingest_steps(monkeypatch, store, payload, analysis_id=9)
    assert [s["name"] for s in store.of_analysis(9)] == ["Step 1", "Legacy name", "Step 2"]
    assert [s["tag"] for s in store.of_analysis(9)] == ["step-1", "legacy-name", "step-2"]
    assert [r["step_id"] for r in _rec_inserts(conn)] == [s["id"] for s in store.of_analysis(9)]


def _previous_with_step(store, name="Summarise", *, tag="summarise", confirmed="ux-critical"):
    wid = store.add_workflow(5, "chat")
    return store.add_step(wid, name, tag=tag, confirmed_slo=confirmed)


async def test_reanalysis_carries_tag_and_confirmed_slo_to_the_matching_step(monkeypatch):
    store = _StepStore()
    _previous_with_step(store, tag="summarise-2")
    payload = _steps_payload({"start_line": 1, "step": "Summarise", "recommended_slo": "ux-background"})
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9, previous_analysis_id=5)
    (step,) = store.of_analysis(9)
    assert step["tag"] == "summarise-2"
    assert step["confirmed_slo"] == "ux-critical"
    assert step["recommended_slo"] == "ux-background"


async def test_carry_over_clears_the_previous_steps_tag(monkeypatch):
    store = _StepStore()
    old = _previous_with_step(store)
    payload = _steps_payload({"start_line": 1, "step": "Summarise"})
    conn = await _ingest_steps(monkeypatch, store, payload, analysis_id=9, previous_analysis_id=5)
    assert store.step(old)["tag"] is None
    assert store.step(old)["confirmed_slo"] == "ux-critical"
    statements = [sql for sql, _ in conn.statements]
    clear = next(i for i, sql in enumerate(statements) if "UPDATE ai_workflow_steps SET tag = NULL" in sql)
    insert = next(i for i, sql in enumerate(statements) if "INSERT INTO ai_workflow_steps" in sql)
    assert clear < insert


async def test_duplicate_step_name_is_not_carried(monkeypatch):
    store = _StepStore()
    wid = store.add_workflow(5, "chat")
    first = store.add_step(wid, "Summarise", tag="summarise", confirmed_slo="ux-critical")
    second = store.add_step(wid, "Summarise", tag="summarise-x", confirmed_slo="ux-critical")
    payload = _steps_payload({"start_line": 1, "step": "Summarise"})
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9, previous_analysis_id=5)
    (step,) = store.of_analysis(9)
    assert step["confirmed_slo"] is None
    assert step["tag"] == "summarise-2"
    assert store.step(first)["tag"] == "summarise" and store.step(second)["tag"] == "summarise-x"


async def test_renamed_step_gets_a_fresh_tag(monkeypatch):
    store = _StepStore()
    old = _previous_with_step(store)
    payload = _steps_payload({"start_line": 1, "step": "Summarise tickets"})
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9, previous_analysis_id=5)
    (step,) = store.of_analysis(9)
    assert step["tag"] == "summarise-tickets"
    assert step["confirmed_slo"] is None
    assert store.step(old)["tag"] == "summarise"


async def test_tags_are_unique_per_team_across_repositories(monkeypatch):
    store = _StepStore()
    payload = _steps_payload({"start_line": 1, "step": "Summarise"})
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9, team_repository_id=11, session_id=5)
    await _ingest_steps(monkeypatch, store, payload, analysis_id=10, team_repository_id=12, session_id=6)
    other_team = await _ingest_steps(
        monkeypatch, store, payload, analysis_id=11, team_repository_id=13, session_id=7, team_id=8
    )
    assert [s["tag"] for s in store.of_analysis(9)] == ["summarise"]
    assert [s["tag"] for s in store.of_analysis(10)] == ["summarise-2"]
    assert [s["tag"] for s in store.of_analysis(11)] == ["summarise"]
    assert any("pg_advisory_xact_lock" in sql for sql, _ in other_team.statements)


async def test_reingest_of_same_session_keeps_a_suffixed_tag_and_its_confirmed_slo(monkeypatch):
    store = _StepStore()
    # Another repository of the same team already holds `summarise`.
    other = store.add_workflow(3, "other")
    store.add_step(other, "Summarise", tag="summarise")
    _previous_with_step(store, tag="summarise-3")
    payload = _steps_payload({"start_line": 1, "step": "Summarise"})
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9, previous_analysis_id=5)
    (first,) = store.of_analysis(9)
    assert first["tag"] == "summarise-3"

    # The same session ingests again: its own workflows (and steps) are replaced.
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9, previous_analysis_id=5, existing_analysis_id=9)
    (again,) = store.of_analysis(9)
    assert again["id"] != first["id"]
    assert again["tag"] == "summarise-3"
    assert again["confirmed_slo"] == "ux-critical"
    assert len([s for s in store.steps if s["tag"] == "summarise-3"]) == 1


async def test_reingest_that_renames_the_step_does_not_carry_the_old_tag(monkeypatch):
    store = _StepStore()
    other = store.add_workflow(3, "other")
    store.add_step(other, "Summarise", tag="summarise")
    _previous_with_step(store, tag="summarise-3")
    payload = _steps_payload({"start_line": 1, "step": "Summarise"})
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9, previous_analysis_id=5)

    renamed = _steps_payload({"start_line": 1, "step": "Condense"})
    await _ingest_steps(monkeypatch, store, renamed, analysis_id=9, previous_analysis_id=5, existing_analysis_id=9)
    (step,) = store.of_analysis(9)
    assert step["name"] == "Condense"
    assert step["tag"] == "condense"
    assert step["confirmed_slo"] is None
    assert not any(s["tag"] == "summarise-3" for s in store.steps)


async def test_fallback_step_numbers_count_only_unnamed_calls_in_line_order(monkeypatch):
    store = _StepStore()
    payload = _steps_payload(
        {"start_line": 30},
        {"start_line": 20, "step": "Named"},
        {"start_line": 10},
    )
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9)
    assert {s["name"] for s in store.of_analysis(9)} == {"Step 1", "Step 2", "Named"}
    # Naming one call or reordering the output does not shift the other fallbacks.
    store2 = _StepStore()
    reordered = _steps_payload(
        {"start_line": 10},
        {"start_line": 30},
        {"start_line": 20, "step": "Named"},
    )
    conn = await _ingest_steps(monkeypatch, store2, reordered, analysis_id=9)
    by_line = {r["start_line"]: r["step_id"] for r in _rec_inserts(conn)}
    names = {s["id"]: s["name"] for s in store2.of_analysis(9)}
    assert names[by_line[10]] == "Step 1"
    assert names[by_line[30]] == "Step 2"


async def test_step_name_without_ascii_letters_still_gets_a_tag(monkeypatch):
    store = _StepStore()
    payload = _steps_payload(
        {"start_line": 1, "step": "要約"},
        {"start_line": 2, "step": "!!!"},
    )
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9)
    assert [(s["name"], s["tag"]) for s in store.of_analysis(9)] == [("要約", "step"), ("!!!", "step-2")]


async def test_step_name_is_cut_to_200_characters(monkeypatch):
    store = _StepStore()
    long_name = "x" * 500
    payload = _steps_payload({"start_line": 1, "step": long_name}, {"start_line": 2, "step": "x" * 300})
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9)
    first, second = store.of_analysis(9)
    assert first["name"] == "x" * 200
    assert second["name"] == "x" * 196 + " (2)" and len(second["name"]) == 200


async def test_reingest_keeps_a_tag_when_a_new_step_normalizing_to_it_comes_first(monkeypatch):
    store = _StepStore()
    first = _steps_payload({"start_line": 1, "step": "Summarise"})
    await _ingest_steps(monkeypatch, store, first, analysis_id=9)
    assert [s["tag"] for s in store.of_analysis(9)] == ["summarise"]

    again = _steps_payload({"start_line": 1, "step": "summarise."}, {"start_line": 2, "step": "Summarise"})
    await _ingest_steps(monkeypatch, store, again, analysis_id=9, existing_analysis_id=9)
    assert {s["name"]: s["tag"] for s in store.of_analysis(9)} == {
        "summarise.": "summarise-2",
        "Summarise": "summarise",
    }


# Steps of call sites that were already decided start confirmed.


def _decided_payload():
    return _steps_payload({"start_line": 10, "step": "Summarise", "recommended_slo": "ux-critical"})


async def _ingest_decided(monkeypatch, store, previous, **kwargs):
    conn = _StepConn(store, analysis_id=9, previous=[previous], **kwargs)
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    await analysis_ingest.upsert_analysis(session_id=5, team_repository_id=11, payload=_decided_payload())
    return store.of_analysis(9)


async def test_step_is_seeded_from_an_accepted_first_call(monkeypatch):
    (step,) = await _ingest_decided(monkeypatch, _StepStore(), _previous())
    assert step["confirmed_slo"] == "ux-critical"


async def test_step_is_seeded_from_an_overridden_first_call(monkeypatch):
    previous = _previous(
        review_status="overridden",
        recommended_slo="ux-background",
        confirmed_slo="ux-critical",
        objective_priority=json.dumps(["price", "quality", "latency"]),
    )
    (step,) = await _ingest_decided(monkeypatch, _StepStore(), previous)
    assert step["confirmed_slo"] == "ux-critical"


async def test_step_of_a_pending_first_call_stays_unconfirmed(monkeypatch):
    # The decision was accepted at another SLO, so the new proposal is pending.
    previous = _previous(confirmed_slo="ux-background", confirmed_objective_priority=None, objective_priority=None)
    (step,) = await _ingest_decided(monkeypatch, _StepStore(), previous)
    assert step["confirmed_slo"] is None
    previous = _previous(review_status="pending")
    (step,) = await _ingest_decided(monkeypatch, _StepStore(), previous)
    assert step["confirmed_slo"] is None


async def test_step_without_any_prior_decision_stays_unconfirmed(monkeypatch):
    store = _StepStore()
    await _ingest_steps(monkeypatch, store, _decided_payload(), analysis_id=9)
    (step,) = store.of_analysis(9)
    assert step["confirmed_slo"] is None


async def test_previous_step_carry_takes_precedence_over_the_seed(monkeypatch):
    store = _StepStore()
    _previous_with_step(store, tag="summarise", confirmed="ux-background")
    (step,) = await _ingest_decided(monkeypatch, store, _previous(), previous_analysis_id=5)
    assert step["confirmed_slo"] == "ux-background"


async def test_own_step_carry_takes_precedence_over_the_seed(monkeypatch):
    store = _StepStore()
    wid = store.add_workflow(9, "chat")
    store.add_step(wid, "Summarise", tag="summarise", confirmed_slo="ux-background")
    (step,) = await _ingest_decided(monkeypatch, store, _previous(), existing_analysis_id=9)
    assert step["confirmed_slo"] == "ux-background"


async def test_each_call_of_a_shared_name_is_seeded_from_its_own_decision(monkeypatch):
    previous = _previous(start_line=10)
    payload = _steps_payload(
        {"start_line": 50, "step": "Summarise", "recommended_slo": "ux-background"},
        {"start_line": 10, "step": "Summarise", "recommended_slo": "ux-critical"},
    )
    store = _StepStore()
    conn = _StepConn(store, analysis_id=9, previous=[previous])
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    await analysis_ingest.upsert_analysis(session_id=5, team_repository_id=11, payload=payload)
    first, second = store.of_analysis(9)
    assert (first["name"], first["confirmed_slo"]) == ("Summarise", "ux-critical")
    assert (second["name"], second["confirmed_slo"]) == ("Summarise (2)", None)


async def test_duplicate_names_carry_by_the_disambiguated_name(monkeypatch):
    store = _StepStore()
    wid = store.add_workflow(5, "chat")
    store.add_step(wid, "Summarise", tag="summarise", confirmed_slo="ux-critical")
    store.add_step(wid, "Summarise (2)", tag="summarise-2", confirmed_slo="ux-background")
    payload = _steps_payload({"start_line": 1, "step": "Summarise"}, {"start_line": 2, "step": "Summarise"})
    await _ingest_steps(monkeypatch, store, payload, analysis_id=9, previous_analysis_id=5)
    first, second = store.of_analysis(9)
    assert (first["name"], first["tag"], first["confirmed_slo"]) == ("Summarise", "summarise", "ux-critical")
    assert (second["name"], second["tag"], second["confirmed_slo"]) == ("Summarise (2)", "summarise-2", "ux-background")


async def test_existing_unconfirmed_previous_step_is_not_seeded(monkeypatch):
    store = _StepStore()
    wid = store.add_workflow(5, "chat")
    store.add_step(wid, "Summarise", tag="summarise", confirmed_slo=None)
    conn = _StepConn(store, analysis_id=9, previous=[_previous()])
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    await analysis_ingest.upsert_analysis(
        session_id=5, team_repository_id=11, payload=_steps_payload({"start_line": 1, "step": "Summarise"})
    )
    (step,) = store.of_analysis(9)
    assert step["confirmed_slo"] is None


async def test_clearing_a_carried_tag_is_limited_to_the_team(monkeypatch):
    store = _StepStore()
    _previous_with_step(store)
    conn = await _ingest_steps(
        monkeypatch,
        store,
        _steps_payload({"start_line": 1, "step": "Summarise"}),
        analysis_id=9,
        previous_analysis_id=5,
    )
    sql, params = next((s, p) for s, p in conn.statements if "UPDATE ai_workflow_steps SET tag = NULL" in s)
    assert "team_id = :team_id" in sql and params["team_id"] == 7


@pytest.mark.parametrize("proof,mislabeled,unchanged", [("b", False, False), ("a", True, False), ("a", False, True)])
async def test_pinned_ingest_rejects_inconsistent_or_skipped_artifacts(
    tmp_path, monkeypatch, proof, mislabeled, unchanged
):
    from app.analysis_cadence import link_scope

    _patch_artifact_root(monkeypatch, tmp_path)
    folder = tmp_path / "5"
    folder.mkdir()
    target = {"sha": "a" * 40, "scope": link_scope({"repo_slug": "acme/repo"})}
    (folder / "analysis.json").write_text(
        json.dumps({"commit_sha": ("b" * 40) if mislabeled else target["sha"], "unchanged": unchanged})
    )
    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))

    await analysis_ingest.ingest_session(
        {"id": 5, "team_repository_id": 11, "workflow_analysis_target": target}, trusted_sha=proof * 40
    )

    assert any("status = 'failed'" in sql for sql, _ in conn.statements)
    assert not any("INSERT INTO ai_workflows" in sql for sql, _ in conn.statements)


async def test_pinned_ingest_stores_proven_commit_and_rejects_changed_scope(tmp_path, monkeypatch):
    from app.analysis_cadence import link_scope

    _patch_artifact_root(monkeypatch, tmp_path)
    folder = tmp_path / "5"
    folder.mkdir()
    target = {"sha": "a" * 40, "scope": link_scope({"repo_slug": "acme/repo"})}
    (folder / "analysis.json").write_text(json.dumps({"commit_sha": target["sha"]}))

    conn = _Conn()
    monkeypatch.setattr(db, "sessionmaker", lambda: (lambda: conn))
    session = {"id": 5, "team_repository_id": 11, "workflow_analysis_target": target}
    await analysis_ingest.ingest_session(session, trusted_sha=target["sha"])
    assert any(
        "INSERT INTO ai_workflow_analyses" in sql and params.get("commit_sha") == target["sha"]
        for sql, params in conn.statements
    )

    conn.statements.clear()
    target["scope"] = link_scope({"repo_slug": "acme/repo", "paths": ["changed"]})
    await analysis_ingest.ingest_session(session, trusted_sha=target["sha"])
    assert any("status = 'failed'" in sql for sql, _ in conn.statements)
    assert not any("INSERT INTO ai_workflow_analyses" in sql for sql, _ in conn.statements)
