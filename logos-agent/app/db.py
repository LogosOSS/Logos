"""Database access for workspaces, sessions, and their event stream.

Raw SQL through SQLAlchemy's async engine, matching the orchestrator's style
(`text()` rather than the ORM query API). The tables are created by the
webservice's Liquibase changelog, not here; this module only reads and writes
them.
"""

from __future__ import annotations

import json
from contextvars import ContextVar
from datetime import datetime, timezone
from typing import Any, Sequence
from uuid import uuid4

from sqlalchemy import text
from sqlalchemy.ext.asyncio import AsyncEngine, async_sessionmaker, create_async_engine

from . import pulse, worker_rpc
from .analysis_cadence import MAX_TARGET_ATTEMPTS, commit_sha, link_scope
from .config import settings
from .schemas import ACTIVE_STATUSES, TERMINAL_STATUSES, EventKind, SessionStatus

# Worker requests use a savepoint for each store method. Its commit and the
# delivery receipt commit in the same outer transaction on the core.
worker_transaction: ContextVar[async_sessionmaker | None] = ContextVar("worker_transaction", default=None)
worker_identity: ContextVar[str | None] = ContextVar("worker_identity", default=None)

_engine: AsyncEngine | None = None
_sessionmaker: async_sessionmaker | None = None


def engine() -> AsyncEngine:
    global _engine, _sessionmaker
    if worker_rpc.enabled:
        raise RuntimeError("The dedicated worker uses HTTPS for all core operations")
    if _engine is None:
        _engine = create_async_engine(
            settings.database_url,
            pool_size=5,
            max_overflow=5,
            pool_pre_ping=True,
        )
        _sessionmaker = async_sessionmaker(_engine, expire_on_commit=False)
    return _engine


def sessionmaker() -> async_sessionmaker:
    if transaction := worker_transaction.get():
        return transaction
    engine()
    assert _sessionmaker is not None
    return _sessionmaker


async def dispose() -> None:
    global _engine, _sessionmaker
    if _engine is not None:
        await _engine.dispose()
        _engine = None
        _sessionmaker = None


def _now() -> datetime:
    return datetime.now(timezone.utc)


# --- the managed local-only agent identity -------------------------------


async def active_user_role(subject: str) -> str | None:
    """Read the current Logos role for a verified Keycloak subject."""
    async with sessionmaker()() as db:
        return (
            await db.execute(
                text("""
            SELECT role FROM users WHERE keycloak_id = CAST(:subject AS uuid) AND is_active
        """),
                {"subject": subject},
            )
        ).scalar_one_or_none()


async def _active_key(key_value: str) -> tuple[int, int | None] | None:
    async with sessionmaker()() as db:
        row = (
            await db.execute(
                text("SELECT id, team_id FROM api_keys WHERE key_value = :v AND is_active"),
                {"v": key_value},
            )
        ).first()
    return None if row is None else (int(row.id), row.team_id)


async def ingest_key_id(key_value: str, team_id: int) -> int | None:
    """Id of the active API key with this value when it belongs to ``team_id``, else None."""
    key = await _active_key(key_value)
    return key[0] if key is not None and key[1] == team_id else None


async def active_key_team(key_value: str) -> int | None:
    """Team of the active API key with this value; None when unknown, inactive or teamless.

    Lets the caller tell another team's key (forbidden) from an unknown one.
    """
    key = await _active_key(key_value)
    return None if key is None else key[1]


@worker_rpc.read
async def agent_key_id() -> int | None:
    """Stable accounting id; revocation is shared by runner and issuer."""
    async with sessionmaker()() as db:
        value = (
            await db.execute(text("SELECT id FROM api_keys WHERE internal_service = 'agent' AND is_active = true"))
        ).scalar_one_or_none()
    return int(value) if value is not None else None


@worker_rpc.read
async def reachable_deployments() -> list[dict[str, Any]]:
    """Same local-only scope as DBManager.get_deployments_for_api_key.

    Explicit user/team grants cannot extend this service identity to cloud.
    Only non-reserved local workers are available to the agent identity.
    """
    async with sessionmaker()() as db:
        rows = (await db.execute(text("""
            SELECT m.id AS model_id, m.name AS model_name,
                   p.id AS provider_id, p.provider_type,
                   (SELECT string_agg(a.alias, ',' ORDER BY a.alias)
                    FROM model_aliases a WHERE a.model_id = m.id) AS aliases
            FROM models m
            JOIN model_provider mp ON mp.model_id = m.id
            JOIN providers p ON p.id = mp.provider_id
            WHERE p.provider_type = 'logosnode' AND NOT p.reserved
              AND EXISTS (SELECT 1 FROM api_keys
                          WHERE internal_service = 'agent' AND is_active = true)
            ORDER BY m.name, p.id
        """))).mappings().all()
    return [dict(row) for row in rows]


_INFERENCE_SELECTION_SQL = """
    SELECT mode, model, provider_id, model_id, provider_base_url FROM agent_inference_settings WHERE id = 1
"""


async def agent_inference_selection() -> dict[str, Any]:
    async with sessionmaker()() as db:
        row = (await db.execute(text(_INFERENCE_SELECTION_SQL))).mappings().one_or_none()
    return dict(row) if row else {}


async def save_agent_inference_selection(
    mode: str,
    model: str | None,
    provider_id: int | None,
    model_id: int | None,
    author: str,
    *,
    provider_base_url: str | None,
) -> None:
    async with sessionmaker()() as db:
        await db.execute(
            text("""
                INSERT INTO agent_inference_settings
                    (id, mode, model, provider_id, model_id, provider_base_url, updated_by, updated_at)
                VALUES (1, :mode, :model, :provider, :model_id, :base_url, :author, now())
                ON CONFLICT (id) DO UPDATE SET mode = EXCLUDED.mode, model = EXCLUDED.model,
                    provider_id = EXCLUDED.provider_id, model_id = EXCLUDED.model_id,
                    provider_base_url = EXCLUDED.provider_base_url,
                    updated_by = EXCLUDED.updated_by, updated_at = EXCLUDED.updated_at
                """),
            {
                "mode": mode,
                "model": model,
                "provider": provider_id,
                "model_id": model_id,
                "base_url": provider_base_url,
                "author": author,
            },
        )
        await db.commit()


async def agent_cloud_deployments() -> list[dict[str, Any]]:
    """Read approved protocol candidates, never the provider credentials themselves."""
    async with sessionmaker()() as db:
        rows = (await db.execute(text("""
                SELECT p.id AS provider_id, p.name AS provider_name, m.id AS model_id, m.name AS model,
                       p.base_url
                FROM model_provider mp
                JOIN models m ON m.id = mp.model_id
                JOIN providers p ON p.id = mp.provider_id
                CROSS JOIN LATERAL (
                    SELECT COALESCE(NULLIF(mp.api_key, ''), p.api_key, '') AS raw_key
                ) credential
                WHERE p.provider_type = 'cloud' AND p.cloud_provider_type = 'logos'
                  AND length(credential.raw_key) BETWEEN 1 AND 512
                  AND credential.raw_key ~ '^[A-Za-z0-9._~+/=-]+$'
                  AND (
                      (COALESCE(btrim(p.auth_name), '') = '' AND COALESCE(p.auth_format, '') = '')
                      OR (
                          lower(COALESCE(btrim(p.auth_name), '')) IN ('', 'authorization')
                          AND p.auth_format = 'Bearer {}'
                      )
                  )
                ORDER BY p.name, m.name, p.id, m.id
                """))).mappings().all()
    return [dict(row) for row in rows]


async def agent_cloud_allowed_for_repository(
    provider_id: int,
    team_repository_id: int | None,
    repo_slug: str | None,
    *,
    workflow_analysis: bool = False,
    session_id: int | None = None,
    queue_automatic_analysis: bool = False,
) -> bool:
    """Apply live repository permissions for the session's actual purpose and team privacy."""
    if team_repository_id is None:
        return repo_slug is None and not (workflow_analysis or queue_automatic_analysis)
    if not repo_slug:
        return False

    async with sessionmaker()() as db:
        return bool(
            (
                await db.execute(
                    text("""
                SELECT EXISTS (
                    SELECT 1 FROM team_repositories tr
                    JOIN team_privacy_providers allowed
                      ON allowed.team_id = tr.team_id AND allowed.provider_id = :provider
                    WHERE tr.id = :repo_id AND lower(tr.repo_slug) = lower(:slug)
                      AND CASE WHEN :queue_analysis THEN tr.automatic_workflow_analysis
                          WHEN :analysis THEN EXISTS (
                            SELECT 1 FROM agent_sessions s
                            JOIN ai_workflow_analyses a ON a.agent_session_id = s.id
                            WHERE s.id = :session_id AND s.trigger_kind = 'analysis' AND s.no_push
                              AND s.team_repository_id = tr.id AND lower(s.repo_slug) = lower(tr.repo_slug)
                              AND a.team_repository_id = tr.id AND a.team_id = tr.team_id
                              AND (tr.automatic_workflow_analysis OR NOT (
                                  a.automatically_queued OR COALESCE(s.created_by = 'logos-agent (analysis)', FALSE)
                              ))
                          ) ELSE tr.agent_enabled END
                )
                """),
                    {
                        "provider": provider_id,
                        "repo_id": team_repository_id,
                        "slug": repo_slug,
                        "analysis": workflow_analysis,
                        "queue_analysis": queue_automatic_analysis,
                        "session_id": session_id,
                    },
                )
            ).scalar_one()
        )


@worker_rpc.write
async def set_agent_inference_grant(session_id: int, digest: str) -> bool:
    async with sessionmaker()() as db:
        changed = await db.execute(
            text("""
                UPDATE agent_sessions SET inference_grant_hash = :digest, inference_client_tag = NULL
                 WHERE id = :id AND status = 'starting' AND NOT starts_with(COALESCE(error, ''), 'cancel_requested:')
                   AND inference_provider_id IS NOT NULL AND inference_model_id IS NOT NULL
                   AND inference_base_url IS NOT NULL
                """),
            {"id": session_id, "digest": digest},
        )
        await db.commit()
    return bool(changed.rowcount)


@worker_rpc.write
async def clear_agent_inference_client_tag(session_id: int) -> None:
    async with sessionmaker()() as db:
        await db.execute(
            text("UPDATE agent_sessions SET inference_client_tag = NULL WHERE id = :id"),
            {"id": session_id},
        )
        await db.commit()


class Unchanged:
    """ "Leave this alone", as a value.

    Null already means something here — "clear the override" — so a half
    nobody touched cannot be expressed as null, and a default of null would
    quietly reset it.
    """

    __slots__ = ()


UNCHANGED = Unchanged()


@worker_rpc.read
async def get_instructions() -> dict[str, Any] | None:
    """The standing instructions, or None when the row is missing."""
    async with sessionmaker()() as db:
        row = (await db.execute(text("""
                        SELECT house_rules, environment_notes, updated_by, updated_at
                          FROM agent_instructions WHERE id = 1
                        """))).mappings().first()
    return dict(row) if row else None


async def set_instructions(
    *,
    house_rules: str | None | Unchanged = UNCHANGED,
    environment_notes: str | None | Unchanged = UNCHANGED,
    updated_by: str,
) -> None:
    """Store the standing instructions.

    Three things can be meant about a half, and they are all different:
    text replaces it, null clears the override back to what the code ships
    with, and `UNCHANGED` leaves what is stored alone. The last one is why
    the write is per-half — resetting the house rules must not save
    whatever happens to be sitting in the other box on somebody's screen.
    """
    async with sessionmaker()() as db:
        await db.execute(
            text("""
                INSERT INTO agent_instructions (id, house_rules, environment_notes, updated_by, updated_at)
                VALUES (1, :house_rules, :environment_notes, :updated_by, :now)
                ON CONFLICT (id) DO UPDATE SET
                    house_rules = CASE WHEN :write_house
                        THEN :house_rules ELSE agent_instructions.house_rules END,
                    environment_notes = CASE WHEN :write_notes
                        THEN :environment_notes ELSE agent_instructions.environment_notes END,
                    updated_by = :updated_by,
                    updated_at = :now
                """),
            {
                # There is no row to keep on the insert path, so an untouched
                # half starts out as no override at all.
                "house_rules": None if isinstance(house_rules, Unchanged) else house_rules,
                "environment_notes": None if isinstance(environment_notes, Unchanged) else environment_notes,
                "write_house": not isinstance(house_rules, Unchanged),
                "write_notes": not isinstance(environment_notes, Unchanged),
                "updated_by": updated_by,
                "now": _now(),
            },
        )
        await db.commit()


# --- what an operator changed while the runner was running ----------------


@worker_rpc.read
async def get_controls() -> dict[str, Any] | None:
    """The one row of runtime controls, or None if it is missing."""
    async with sessionmaker()() as db:
        row = (await db.execute(text("""
                    SELECT mode, mode_reason, max_parallel, session_memory_mb, comments_scanned_at,
                           updated_by, updated_at
                      FROM agent_controls WHERE id = 1
                    """))).mappings().first()
    return dict(row) if row else None


async def set_controls(
    *,
    mode: str | None = None,
    mode_reason: str | None = None,
    max_parallel: int | None = None,
    clear_max_parallel: bool = False,
    session_memory_mb: int | None = None,
    clear_session_memory_mb: bool = False,
    updated_by: str,
) -> None:
    """Change the runtime controls, leaving untouched what was not named.

    ``clear_max_parallel`` is how the override goes back to "whatever the
    environment configured": null is a value here, not an absence, so it
    cannot be expressed by omitting the argument.
    """
    async with sessionmaker()() as db:
        await db.execute(
            text("""
                INSERT INTO agent_controls (id, mode, mode_reason, max_parallel, session_memory_mb,
                                            updated_by, updated_at)
                VALUES (1, COALESCE(:mode, 'running'), :mode_reason,
                        CASE WHEN CAST(:clear AS BOOLEAN) THEN NULL
                             ELSE CAST(:max_parallel AS INTEGER) END,
                        CASE WHEN CAST(:clear_memory AS BOOLEAN) THEN NULL
                             ELSE CAST(:session_memory_mb AS INTEGER) END,
                        :updated_by, :now)
                ON CONFLICT (id) DO UPDATE SET
                    mode = COALESCE(:mode, agent_controls.mode),
                    mode_reason = CASE
                        WHEN :mode IS NULL THEN agent_controls.mode_reason
                        ELSE :mode_reason
                    END,
                    -- The casts are not decoration: both branches of a CASE
                    -- over bare parameters are untyped, so PostgreSQL
                    -- resolves the whole expression to text and refuses to
                    -- write it into an integer column. Without them this
                    -- statement fails for every value, including the ones
                    -- that look obviously fine.
                    max_parallel = CASE
                        WHEN CAST(:clear AS BOOLEAN) THEN NULL
                        WHEN CAST(:max_parallel AS INTEGER) IS NULL THEN agent_controls.max_parallel
                        ELSE CAST(:max_parallel AS INTEGER)
                    END,
                    session_memory_mb = CASE
                        WHEN CAST(:clear_memory AS BOOLEAN) THEN NULL
                        WHEN CAST(:session_memory_mb AS INTEGER) IS NULL THEN agent_controls.session_memory_mb
                        ELSE CAST(:session_memory_mb AS INTEGER)
                    END,
                    updated_by = :updated_by,
                    updated_at = :now
                """),
            {
                "mode": mode,
                "mode_reason": mode_reason,
                "max_parallel": max_parallel,
                "clear": clear_max_parallel,
                "session_memory_mb": session_memory_mb,
                "clear_memory": clear_session_memory_mb,
                "updated_by": updated_by,
                "now": _now(),
            },
        )
        await db.commit()


# --- workspaces -----------------------------------------------------------


def cache_volume_for(workspace) -> str:
    """Resolve the matching cache for existing name-based and generated checkout volumes."""
    checkout = workspace.get("volume_name") or ""
    suffix = checkout.removeprefix("logos_agent_ws_") if checkout.startswith("logos_agent_ws_") else workspace["name"]
    return f"logos_agent_cache_{suffix}"


async def _queue_volume_cleanup(conn, workspace) -> None:
    await conn.execute(
        text("""INSERT INTO agent_worker_cleanup (volume_name, cache_name) VALUES (:volume, :cache)
                ON CONFLICT (volume_name) DO NOTHING"""),
        {"volume": workspace["volume_name"], "cache": cache_volume_for(workspace)},
    )


async def create_workspace(name: str, base_branch: str, created_by: str, *, ephemeral: bool = False) -> dict[str, Any]:
    volume = f"logos_agent_ws_{uuid4().hex}"
    async with sessionmaker()() as db:
        row = (
            (
                await db.execute(
                    text("""
                    INSERT INTO agent_workspaces
                        (name, base_branch, volume_name, created_by, ephemeral)
                    VALUES (:name, :base_branch, :volume, :created_by, :ephemeral)
                    -- An archived workspace of the same name is revived
                    -- rather than collided with: the name identifies the
                    -- work (an issue, a pull request), and its history is
                    -- worth keeping across the gap. A live one is left
                    -- alone, which is what makes the name unique.
                    ON CONFLICT (name) DO UPDATE
                       SET archived_at = NULL,
                           base_branch = EXCLUDED.base_branch,
                           ephemeral = EXCLUDED.ephemeral
                     WHERE agent_workspaces.archived_at IS NOT NULL
                    RETURNING id, name, base_branch, volume_name, created_by,
                              created_at, ephemeral
                    """),
                    {
                        "name": name,
                        "base_branch": base_branch,
                        "volume": volume,
                        "created_by": created_by,
                        "ephemeral": ephemeral,
                    },
                )
            )
            .mappings()
            .first()
        )
        await db.commit()
    if row is None:
        raise ValueError(f"workspace '{name}' already exists")
    return dict(row)


async def list_workspaces() -> list[dict[str, Any]]:
    async with sessionmaker()() as db:
        rows = (
            (
                await db.execute(
                    text("""
                    SELECT w.id, w.name, w.base_branch, w.volume_name, w.created_by,
                           w.created_at, w.ephemeral,
                           COUNT(s.id) FILTER (WHERE s.status = ANY(:active)) AS active_sessions
                      FROM agent_workspaces w
                      LEFT JOIN agent_sessions s ON s.workspace_id = w.id
                     WHERE w.archived_at IS NULL
                     GROUP BY w.id
                     ORDER BY w.created_at DESC
                    """),
                    {"active": [s.value for s in ACTIVE_STATUSES]},
                )
            )
            .mappings()
            .all()
        )
    return [dict(r) for r in rows]


async def workspace_capacity() -> tuple[int, int]:
    """How many workspaces exist, and how many are free right now.

    A session needs a workspace of its own — two sessions in one working
    copy would write over each other — so this is what decides whether the
    runner has to create another one before queued work can start.
    """
    async with sessionmaker()() as db:
        row = (
            (
                await db.execute(
                    text("""
                    SELECT COUNT(*) AS total,
                           COUNT(*) FILTER (
                               WHERE NOT EXISTS (
                                   SELECT 1 FROM agent_sessions s
                                    WHERE s.workspace_id = w.id
                                      AND s.status = ANY(:active)
                               )
                           ) AS free
                      FROM agent_workspaces w
                    """),
                    {"active": [s.value for s in ACTIVE_STATUSES]},
                )
            )
            .mappings()
            .first()
        )
    if row is None:
        return 0, 0
    return int(row["total"] or 0), int(row["free"] or 0)


@worker_rpc.write
async def set_workspace_base_branch(workspace_id: int, base_branch: str) -> None:
    """Point a workspace at another branch.

    The base branch is what the preparation phase resets the checkout to, so
    changing it on a workspace with no active session costs nothing but the
    next fetch. It is how a full pool can still serve a review session on a
    pull request's own branch.
    """
    async with sessionmaker()() as db:
        await db.execute(
            text("UPDATE agent_workspaces SET base_branch = :base WHERE id = :id"),
            {"id": workspace_id, "base": base_branch},
        )
        await db.commit()


@worker_rpc.write
async def rename_workspace(workspace_id: int, name: str) -> bool:
    """Give an idle workspace the name of the work now in it.

    A pooled workspace is reused by whatever the poller queues next, so its
    name is the last request that got it — which reads as though the session
    now running were that older one, in the workspace list and in the branch
    derived from the name. Renaming costs nothing while no session is active:
    the volume is keyed by ``volume_name``, not by the name.

    False when another workspace already carries the name, which leaves the
    workspace as it was rather than failing the session over a label.
    """
    async with sessionmaker()() as db:
        moved = await db.execute(
            text("""
                UPDATE agent_workspaces w SET name = :name
                 WHERE w.id = :id
                   AND w.name <> :name
                   AND NOT EXISTS (
                       SELECT 1 FROM agent_workspaces other
                        WHERE other.name = :name AND other.id <> :id)
                """),
            {"id": workspace_id, "name": name},
        )
        await db.commit()
    return bool(moved.rowcount)


@worker_rpc.read
async def get_workspace(workspace_id: int) -> dict[str, Any] | None:
    async with sessionmaker()() as db:
        row = (
            (
                await db.execute(
                    text("SELECT * FROM agent_workspaces WHERE id = :id"),
                    {"id": workspace_id},
                )
            )
            .mappings()
            .first()
        )
    return dict(row) if row else None


_CODING_REPOSITORY_COLUMNS = """
    id, team_id, repo_url, repo_slug, branch, agent_instructions, verification_command,
    agent_egress_hosts, agent_egress_unrestricted, agent_may_comment
"""


async def enabled_coding_repositories() -> list[dict[str, Any]]:
    """Linked repositories whose teams opted into coding work."""
    async with sessionmaker()() as db:
        rows = (
            await db.execute(
                text(
                    f"SELECT {_CODING_REPOSITORY_COLUMNS} FROM team_repositories WHERE agent_enabled = TRUE ORDER BY id"
                )
            )
        ).mappings()
        return [dict(row) for row in rows]


async def coding_repository(link_id: int) -> dict[str, Any] | None:
    """One linked repository with coding work enabled, or None."""
    async with sessionmaker()() as db:
        row = (
            (
                await db.execute(
                    text(
                        f"SELECT {_CODING_REPOSITORY_COLUMNS} FROM team_repositories "
                        "WHERE id = :id AND agent_enabled = TRUE"
                    ),
                    {"id": link_id},
                )
            )
            .mappings()
            .first()
        )
    return dict(row) if row else None


@worker_rpc.read
async def sandbox_permissions(link_id: int | None, repo_slug: str | None) -> dict[str, Any]:
    """What sessions of a linked repository may do beyond the default sandbox.

    Read live rather than copied onto the session: a permission an
    administrator withdraws must stop applying to work that is already
    queued or running. Bound to the repository the session works on as well
    as to the link: a link moved to another repository grants nothing to the
    sessions of the one it pointed at before.
    """
    none: dict[str, Any] = {"agent_egress_hosts": [], "agent_egress_unrestricted": False, "agent_may_comment": False}
    if link_id is None or not repo_slug:
        return none
    async with sessionmaker()() as db:
        row = (
            (
                await db.execute(
                    text("""
                    SELECT agent_egress_hosts, agent_egress_unrestricted, agent_may_comment
                      FROM team_repositories
                     WHERE id = :id AND agent_enabled = TRUE AND lower(repo_slug) = lower(:slug)
                       AND (CAST(:worker AS text) IS NULL OR EXISTS (
                           SELECT 1 FROM agent_sessions s
                           WHERE s.team_repository_id = :id AND lower(s.repo_slug) = lower(:slug)
                             AND s.worker_id = :worker AND s.status IN ('starting', 'running', 'paused', 'finalizing')))
                    """),
                    {"id": link_id, "slug": repo_slug, "worker": worker_identity.get()},
                )
            )
            .mappings()
            .first()
        )
    if row is None:
        return none
    hosts = row["agent_egress_hosts"]
    if isinstance(hosts, str):
        hosts = json.loads(hosts)
    return {
        "agent_egress_hosts": [str(host) for host in hosts or []],
        "agent_egress_unrestricted": bool(row["agent_egress_unrestricted"]),
        "agent_may_comment": bool(row["agent_may_comment"]),
    }


@worker_rpc.read
async def egress_grant(session_id: int) -> dict[str, Any] | None:
    """What the egress proxy needs to decide about one session's connection."""
    async with sessionmaker()() as db:
        row = (
            (
                await db.execute(
                    text("""
                    SELECT s.status, s.egress_token_hash, tr.agent_egress_hosts, tr.agent_egress_unrestricted
                      FROM agent_sessions s
                      LEFT JOIN team_repositories tr
                        ON tr.id = s.team_repository_id
                       AND tr.agent_enabled = TRUE
                       -- A link moved to another repository grants nothing
                       -- to the sessions of the previous one.
                       AND lower(tr.repo_slug) = lower(s.repo_slug)
                     WHERE s.id = :id
                    """),
                    {"id": session_id},
                )
            )
            .mappings()
            .first()
        )
    if row is None:
        return None
    hosts = row["agent_egress_hosts"] or []
    if isinstance(hosts, str):
        hosts = json.loads(hosts)
    return {
        "status": row["status"],
        "token_hash": row["egress_token_hash"],
        "hosts": [str(h) for h in hosts],
        "unrestricted": bool(row["agent_egress_unrestricted"]),
    }


async def repository_comments_scanned_at(repository_id: int) -> datetime | None:
    async with sessionmaker()() as db:
        return (
            await db.execute(
                text("""
            SELECT agent_comments_scanned_at FROM team_repositories WHERE id = :id
        """),
                {"id": repository_id},
            )
        ).scalar_one_or_none()


async def mark_repository_comments_scanned(repository_id: int, moment: datetime) -> None:
    async with sessionmaker()() as db:
        await db.execute(
            text("""
            UPDATE team_repositories SET agent_comments_scanned_at = :moment WHERE id = :id
        """),
            {"id": repository_id, "moment": moment},
        )
        await db.commit()


async def comments_scanned_at() -> datetime | None:
    """How far the comment scan has got, across restarts."""
    async with sessionmaker()() as db:
        return (
            await db.execute(text("SELECT comments_scanned_at FROM agent_controls WHERE id = 1"))
        ).scalar_one_or_none()


async def mark_comments_scanned(moment: datetime) -> None:
    """Remember that comments up to this point have been dealt with."""
    async with sessionmaker()() as db:
        await db.execute(
            text("""
                INSERT INTO agent_controls (id, comments_scanned_at, updated_at)
                VALUES (1, :moment, :now)
                ON CONFLICT (id) DO UPDATE SET comments_scanned_at = :moment
                """),
            {"moment": moment, "now": _now()},
        )
        await db.commit()


@worker_rpc.read
async def disposable_workspaces(idle_before: datetime) -> list[dict[str, Any]]:
    """Ephemeral workspaces whose work is done and whose volume can go.

    A workspace the runner made for one piece of triggered work has no
    meaning once that work has finished, and left behind they fill the
    parallel ceiling with checkouts nobody is using. An operator's
    workspace is never in this list: they made it, they keep it.

    Idle is measured from when the last session in it *finished*, not from
    when the workspace was created — a workspace made an hour ago whose
    session ended a minute ago is not idle. A workspace that never ran
    anything falls back to its creation time, which also covers the gap
    between a session being queued into a fresh workspace and being
    claimed: neither is active yet, and sweeping then would delete the
    working copy out from under the session it was made for.
    """
    async with sessionmaker()() as db:
        rows = (
            (
                await db.execute(
                    text("""
                    SELECT w.id, w.name, w.volume_name, w.base_branch,
                           (SELECT s.repo_slug FROM agent_sessions s WHERE s.workspace_id = w.id
                            ORDER BY s.id DESC LIMIT 1) AS repo_slug,
                           (SELECT s.push_repo_slug FROM agent_sessions s WHERE s.workspace_id = w.id
                            ORDER BY s.id DESC LIMIT 1) AS push_repo_slug
                      FROM agent_workspaces w
                     WHERE w.ephemeral = TRUE
                       AND (CAST(:worker AS text) IS NULL OR EXISTS (SELECT 1 FROM agent_sessions owned
                            WHERE owned.workspace_id = w.id AND owned.worker_id = :worker))
                       AND w.archived_at IS NULL
                       AND NOT EXISTS (
                             SELECT 1 FROM agent_sessions s
                              WHERE s.workspace_id = w.id
                                AND s.status = ANY(:active)
                           )
                       AND COALESCE(
                             (SELECT MAX(s.finished_at) FROM agent_sessions s
                               WHERE s.workspace_id = w.id),
                             w.created_at
                           ) < :idle_before
                     ORDER BY w.id
                    """),
                    {
                        "worker": worker_identity.get(),
                        "idle_before": idle_before,
                        "active": [s.value for s in ACTIVE_STATUSES],
                    },
                )
            )
            .mappings()
            .all()
        )
    return [dict(row) for row in rows]


@worker_rpc.write
async def archive_workspace(workspace_id: int, expected_volume: str | None = None) -> bool:
    """Retire a workspace without deleting anything that happened in it.

    The row stays: `agent_sessions.workspace_id` cascades, so deleting it
    would take every finished session in it — their events, their trigger
    references, their pending replies — and with the references gone, work
    that is still assigned would be queued all over again. Archiving keeps
    the history and the name while giving back the only thing worth
    reclaiming, which is the volume.

    Refuses while the workspace is occupied, under the same row lock
    :func:`create_session` takes, so a session accepted a moment ago is
    never archived out from under itself.
    """
    async with sessionmaker()() as db:
        existing = (
            (
                await db.execute(
                    text(
                        "SELECT id, name, volume_name FROM agent_workspaces WHERE id = :id AND archived_at IS NULL "
                        "AND (CAST(:expected AS text) IS NULL OR volume_name = :expected) "
                        "AND (CAST(:worker AS text) IS NULL OR ephemeral) FOR UPDATE"
                    ),
                    {"id": workspace_id, "worker": worker_identity.get(), "expected": expected_volume},
                )
            )
            .mappings()
            .one_or_none()
        )
        if existing is None:
            await db.rollback()
            return False
        active = (
            await db.execute(
                text("""
                    SELECT COUNT(*) FROM agent_sessions
                     WHERE workspace_id = :id AND status = ANY(:active)
                    """),
                {"id": workspace_id, "active": [s.value for s in ACTIVE_STATUSES]},
            )
        ).scalar_one()
        if active:
            await db.rollback()
            return False
        next_volume = existing["volume_name"]
        if worker_identity.get():
            await _queue_volume_cleanup(db, existing)
            # A new claim or revival can create this checkout immediately,
            # even if removal of the archived checkout is delayed offline.
            next_volume = f"logos_agent_ws_{uuid4().hex}"
        await db.execute(
            text("UPDATE agent_workspaces SET archived_at = :now, volume_name = :volume WHERE id = :id"),
            {"id": workspace_id, "now": _now(), "volume": next_volume},
        )
        await db.commit()
    return True


async def delete_workspace(workspace_id: int, *, cleanup: bool = False) -> bool:
    """Delete a workspace. Refuses while it still has non-terminal sessions.

    The workspace row is locked before the active count is taken, and
    :func:`create_session` takes the same lock before it inserts: the two
    are serialized on that row, so a session accepted after the count ran
    can never be cascade-deleted by it, and a delete that runs first makes
    the create fail cleanly instead.
    """
    async with sessionmaker()() as db:
        existing = (
            (
                await db.execute(
                    text("SELECT id, name, volume_name FROM agent_workspaces WHERE id = :id FOR UPDATE"),
                    {"id": workspace_id},
                )
            )
            .mappings()
            .one_or_none()
        )
        if existing is None:
            await db.rollback()
            return False
        active = (
            await db.execute(
                text("""
                    SELECT COUNT(*) FROM agent_sessions
                     WHERE workspace_id = :id AND status = ANY(:active)
                    """),
                {"id": workspace_id, "active": [s.value for s in ACTIVE_STATUSES]},
            )
        ).scalar_one()
        if active:
            raise ValueError(f"workspace has {active} active session(s)")
        if cleanup:
            await _queue_volume_cleanup(db, existing)
        result = await db.execute(text("DELETE FROM agent_workspaces WHERE id = :id"), {"id": workspace_id})
        await db.commit()
    return result.rowcount > 0


# --- sessions -------------------------------------------------------------


class WorkspaceBusy(ValueError):
    """A workspace is still working on another repository."""


# Old poller-created sessions predate the per-analysis flag. Its reserved
# identity is also the discriminator used by the provenance migration.
_ANALYSIS_IS_AUTOMATIC = """
    (s.created_by = 'logos-agent (analysis)' OR EXISTS (
        SELECT 1 FROM ai_workflow_analyses a
         WHERE a.agent_session_id = s.id AND a.team_repository_id = s.team_repository_id AND a.automatically_queued))
"""


async def create_session(
    *,
    workspace_id: int,
    task: str,
    model: str | None,
    created_by: str,
    open_pull_request: bool,
    deploy_to_dev: bool,
    screenshot_paths: Sequence[str],
    memory_override_mb: int | None = None,
    no_push: bool = False,
    trigger_kind: str | None = None,
    trigger_ref: str | None = None,
    trigger_title: str | None = None,
    branch: str | None = None,
    reply_target: str | None = None,
    reaction_target: str | None = None,
    priority: int = 50,
    priority_reason: str | None = None,
    repo_url: str | None = None,
    repo_slug: str | None = None,
    team_repository_id: int | None = None,
    verification_command: str | None = None,
    repo_base_branch: str | None = None,
    point_workspace_at: str | None = None,
    automatic_analysis: bool | None = None,
    retry_analysis_session_id: int | None = None,
    workflow_analysis_target: dict[str, str] | None = None,
    retry_inference_session_id: int | None = None,
    expected_inference: dict[str, Any] | None = None,
) -> int:
    """Queue a session. Returns its id.

    A workspace holds one repository's checkout at a time. A session for
    another repository than the workspace last worked on is refused while
    the workspace has work in flight (``WorkspaceBusy``), and
    ``point_workspace_at``, when given, is the base branch an idle workspace
    moves to. The check and the move happen under the workspace lock that
    also covers the insert, so concurrent requests cannot both find the
    workspace idle — whichever path inserts the session.
    """
    if workflow_analysis_target is not None and (
        trigger_kind != "analysis"
        or not no_push
        or not commit_sha(workflow_analysis_target.get("sha"))
        or workflow_analysis_target.get("kind") not in (None, "branch")
        or not workflow_analysis_target.get("cycle")
        or (automatic_analysis is None and retry_analysis_session_id is None)
    ):
        raise ValueError("a pinned target belongs to a read-only linked analysis")
    if workflow_analysis_target:
        # Preserve the immutable checkout and per-target retry identity in
        # the existing internal trigger reference; no additional schema.
        target = workflow_analysis_target
        kind = target.get("kind") or "release"
        trigger_ref = (
            f"workflow-analysis:{team_repository_id}:{target['scope']}:{target['sha']}:{kind}:{target['cycle']}"
        )
    async with sessionmaker()() as db:
        if automatic_analysis is not None or retry_analysis_session_id is not None:
            # Every producer takes the link before the workspace or in-flight slot.
            link = (
                (
                    await db.execute(
                        text(
                            "SELECT team_id, automatic_workflow_analysis, repo_slug, branch, paths "
                            "FROM team_repositories "
                            "WHERE id = :id FOR UPDATE"
                        ),
                        {"id": team_repository_id},
                    )
                )
                .mappings()
                .one_or_none()
            )
            if link is None:
                raise ValueError("the repository link was removed")
            if automatic_analysis is None:
                automatic_analysis = await db.scalar(
                    text(
                        f"SELECT {_ANALYSIS_IS_AUTOMATIC} FROM agent_sessions s "
                        "WHERE s.id = :parent AND s.team_repository_id = :repo AND s.trigger_kind = 'analysis'"
                    ),
                    {"parent": retry_analysis_session_id, "repo": team_repository_id},
                )
                if automatic_analysis is None:
                    raise ValueError("the parent analysis session does not belong to this repository")
            if automatic_analysis and not link["automatic_workflow_analysis"]:
                raise ValueError("automatic workflow analysis is disabled")
            if workflow_analysis_target is not None:
                if workflow_analysis_target.get("scope") != link_scope(link):
                    raise ValueError("the workflow analysis scope changed")
                if automatic_analysis:
                    sha = workflow_analysis_target["sha"]
                    observed = workflow_analysis_target["cycle"]
                    branch_refresh = workflow_analysis_target.get("kind") == "branch"
                    params = {"repo": team_repository_id, "sha": sha, "scope": workflow_analysis_target["scope"]}
                    # The poller resolves GitHub ancestry outside the link
                    # lock. Reject stale work, including automatic retries,
                    # if another analysis succeeded before we acquired it.
                    latest = (
                        (
                            await db.execute(
                                text("""
                                SELECT id::text AS cycle, commit_sha,
                                       finished_at <= now() - make_interval(days => :days) AS refresh_due
                                  FROM ai_workflow_analyses
                                 WHERE team_repository_id = :repo AND status = 'succeeded'
                                 ORDER BY finished_at DESC NULLS LAST, id DESC LIMIT 1
                                """),
                                {"repo": team_repository_id, "days": settings.analysis_refresh_days},
                            )
                        )
                        .mappings()
                        .first()
                    )
                    if latest is None or latest["cycle"] != observed:
                        raise ValueError("the latest successful workflow analysis changed")
                    if branch_refresh:
                        eligible = (
                            latest["commit_sha"] is not None and latest["commit_sha"] != sha and latest["refresh_due"]
                        )
                    else:
                        eligible = not await db.scalar(
                            text("""
                                SELECT EXISTS (SELECT 1 FROM ai_workflow_analyses
                                               WHERE team_repository_id = :repo AND status = 'succeeded'
                                                 AND commit_sha = :sha)
                                """),
                            params,
                        )
                    # Release protection remains historical. Branch work
                    # has its own budget after each later successful scan.
                    attempts = await db.scalar(
                        text("""
                            SELECT COUNT(*) FROM ai_workflow_analyses a
                              JOIN agent_sessions s ON s.id = a.agent_session_id
                             WHERE a.team_repository_id = :repo AND a.automatically_queued
                               AND s.trigger_ref LIKE 'workflow-analysis:%'
                               AND split_part(s.trigger_ref, ':', 4) = :sha
                               AND split_part(s.trigger_ref, ':', 3) = :scope
                               AND (CAST(:cycle AS text) IS NULL OR
                                    (split_part(s.trigger_ref, ':', 5) = 'branch'
                                     AND split_part(s.trigger_ref, ':', 6) = CAST(:cycle AS text)))
                            """),
                        {**params, "cycle": observed if branch_refresh else None},
                    )
                    if not eligible or attempts >= MAX_TARGET_ATTEMPTS:
                        raise ValueError(
                            "this workflow analysis target is already covered, not due, or out of attempts"
                        )
            if retry_analysis_session_id is not None:
                await db.execute(
                    text("""
                        UPDATE ai_workflow_analyses a SET status = 'failed', finished_at = now(),
                               error = COALESCE(a.error, 'agent session ended without ingest')
                          FROM agent_sessions s WHERE s.id = :parent
                           AND s.status IN ('failed', 'cancelled', 'succeeded')
                           AND a.agent_session_id = s.id AND a.team_repository_id = :repo
                           AND a.status IN ('queued', 'running')
                        """),
                    {"parent": retry_analysis_session_id, "repo": team_repository_id},
                )
        # Lock the workspace row before inserting. delete_workspace takes
        # the same lock before it counts active sessions and deletes, so
        # the two transactions are serialized on the row: either the delete
        # runs first (the lock select finds no row and this fails cleanly)
        # or this commit runs first (the delete's count sees the queued
        # session and refuses). A session that is accepted can never be
        # cascade-deleted by a count that ran before it existed.
        workspace = (
            await db.execute(
                text("SELECT id FROM agent_workspaces WHERE id = :workspace_id FOR UPDATE"),
                {"workspace_id": workspace_id},
            )
        ).scalar_one_or_none()
        if workspace is None:
            await db.rollback()
            raise ValueError(f"workspace {workspace_id} does not exist")
        state = (
            (
                await db.execute(
                    text("""
                    SELECT (SELECT s.repo_slug FROM agent_sessions s WHERE s.workspace_id = :id
                             ORDER BY s.id DESC LIMIT 1) AS repo_slug,
                           EXISTS (SELECT 1 FROM agent_sessions s WHERE s.workspace_id = :id
                                    AND s.status IN ('queued', 'starting', 'running', 'paused', 'finalizing'))
                             AS busy
                    """),
                    {"id": workspace_id},
                )
            )
            .mappings()
            .one()
        )
        if (state["repo_slug"] or "").lower() != (repo_slug or "").lower():
            if state["busy"]:
                await db.rollback()
                raise WorkspaceBusy(
                    "This workspace has work in flight for another repository; " "choose or create another workspace"
                )
            if point_workspace_at is not None:
                await db.execute(
                    text("UPDATE agent_workspaces SET base_branch = :base WHERE id = :id"),
                    {"id": workspace_id, "base": point_workspace_at},
                )
        provider_pin = model_pin = base_url_pin = None
        if retry_inference_session_id is not None:
            original = (
                (
                    await db.execute(
                        text("""
                        SELECT model, inference_provider_id, inference_model_id, inference_base_url
                        FROM agent_sessions WHERE id = :id AND workspace_id = :workspace
                        """),
                        {"id": retry_inference_session_id, "workspace": workspace_id},
                    )
                )
                .mappings()
                .one_or_none()
            )
            if original is None:
                raise ValueError("the session being retried no longer exists in this workspace")
            model = original["model"]
            provider_pin = original["inference_provider_id"]
            model_pin = original["inference_model_id"]
            base_url_pin = original["inference_base_url"]
        else:
            selection = (await db.execute(text(_INFERENCE_SELECTION_SQL))).mappings().one_or_none()
            if expected_inference is not None and dict(selection or {}) != expected_inference:
                raise ValueError("The Agent inference selection changed; retry with the new settings")
            if selection:
                if selection["mode"] == "cloud":
                    model = selection["model"]
                    provider_pin, model_pin = selection["provider_id"], selection["model_id"]
                    base_url_pin = selection["provider_base_url"]
                elif selection["model"] is not None:
                    model = selection["model"]
        session_id = (
            await db.execute(
                text("""
                    INSERT INTO agent_sessions
                        (workspace_id, task, model, status, created_by,
                         open_pull_request, deploy_to_dev, screenshot_paths,
                         no_push, trigger_kind, trigger_ref, trigger_title, branch_name,
                         reply_target, reaction_target, priority, priority_reason,
                         repo_url, repo_slug, team_repository_id, verification_command,
                         repo_base_branch, memory_override_mb,
                         inference_provider_id, inference_model_id, inference_base_url)
                    VALUES
                        (:workspace_id, :task, :model, 'queued', :created_by,
                         :open_pr, :deploy, CAST(:paths AS jsonb),
                         :no_push, :trigger_kind, :trigger_ref, :trigger_title, :branch,
                         :reply_target,
                         :reaction_target,
                         :priority, :priority_reason,
                         :repo_url, :repo_slug, :team_repository_id, :verification_command,
                         :repo_base_branch, :memory_override_mb, :provider_pin, :model_pin, :base_url_pin)
                    RETURNING id
                    """),
                {
                    "workspace_id": workspace_id,
                    "task": task,
                    "model": model,
                    "created_by": created_by,
                    "open_pr": open_pull_request,
                    "deploy": deploy_to_dev,
                    "paths": json.dumps(list(screenshot_paths)),
                    # Set only for the sessions that answer from a checkout
                    # they may not write to: the finalizer is told by the
                    # row, not by the task text, to leave the remote alone.
                    "no_push": no_push,
                    "trigger_kind": trigger_kind,
                    "trigger_ref": trigger_ref,
                    # The title of the request, read from the repository when
                    # the session was queued: the Agents page shows what the
                    # session answers rather than the workspace it landed in.
                    "trigger_title": trigger_title,
                    # Set only when the work belongs on a branch that already
                    # exists — a review session updating the pull request it
                    # answers. Otherwise the launch derives the branch from
                    # the session id.
                    "branch": branch,
                    "reply_target": reply_target,
                    "reaction_target": reaction_target,
                    "priority": priority,
                    "priority_reason": priority_reason,
                    # Per-session repository target (Liquibase 043). NULL keeps
                    # the runner's global LOGOS_AGENT_REPO_* settings.
                    "repo_url": repo_url,
                    "repo_slug": repo_slug,
                    "team_repository_id": team_repository_id,
                    "verification_command": verification_command,
                    "repo_base_branch": repo_base_branch,
                    "memory_override_mb": memory_override_mb,
                    "provider_pin": provider_pin,
                    "model_pin": model_pin,
                    "base_url_pin": base_url_pin,
                },
            )
        ).scalar_one()
        if automatic_analysis is not None:
            attached = await db.scalar(
                text("""
                    INSERT INTO ai_workflow_analyses
                        (team_id, team_repository_id, status, source, started_at,
                         automatically_queued, agent_session_id)
                    VALUES (:team, :repo, 'queued', 'agent', now(), :automatic, :session)
                    ON CONFLICT (team_repository_id) WHERE status IN ('queued', 'running') DO NOTHING RETURNING id
                    """),
                {
                    "team": link["team_id"],
                    "repo": team_repository_id,
                    "session": session_id,
                    "automatic": automatic_analysis,
                },
            )
            if attached is None:
                raise ValueError("workflow analysis is already in flight")
        await db.commit()
    return int(session_id)


# How often a trigger may be taken up again after a session that never got
# as far as running. Enough to survive a host that is missing an image or a
# Docker daemon that was restarting; few enough that a request which cannot
# be launched at all stops being retried and is left to a person.
LAUNCH_ATTEMPTS = 3


async def handled_trigger_refs(refs: Sequence[str]) -> set[str]:
    """Which of these GitHub events are dealt with — ever.

    Deliberately without a time window. A reference names one thing that
    happened once: an issue was assigned, a review was submitted, somebody
    asked a question. Answering it a second time a week later would be a
    duplicate pull request or a duplicate answer, not a retry — and an issue
    that simply stays assigned would produce one every week.

    With one exception, learned in production: a session that failed *before
    its agent ever started* did no work and answered nothing, and must not
    consume the request. A host missing the session image failed sixteen
    launches in as many seconds, and every one of those assignments and
    questions was then permanently invisible to the poller — the only way
    back was editing the database by hand. Such a request is taken up again,
    at most ``LAUNCH_ATTEMPTS`` times, so a launch that can never work stops
    rather than loops.
    """
    if not refs:
        return set()
    async with sessionmaker()() as db:
        rows = (
            await db.execute(
                text("""
                    SELECT trigger_ref
                      FROM agent_sessions
                     WHERE trigger_ref = ANY(:refs)
                     GROUP BY trigger_ref
                    HAVING bool_or(status <> 'failed' OR started_at IS NOT NULL)
                        OR count(*) >= CAST(:attempts AS INTEGER)
                    """),
                {"refs": list(refs), "attempts": LAUNCH_ATTEMPTS},
            )
        ).all()
    return {row[0] for row in rows}


@worker_rpc.read
async def session_is_starting(session_id: int) -> bool:
    """Whether the row is still the 'starting' one a launch claimed.

    Narrower than reading the whole session: this is asked on the launch's
    hot path, immediately before a container is given a credential, and the
    only thing that matters there is whether the row is still ours.
    """
    async with sessionmaker()() as db:
        status = (
            await db.execute(text("SELECT status FROM agent_sessions WHERE id = :id"), {"id": session_id})
        ).scalar_one_or_none()
    return status == SessionStatus.STARTING.value


@worker_rpc.read
async def sessions_owing_a_reply(max_attempts: int) -> list[dict[str, Any]]:
    """Finished sessions whose answer has not reached GitHub yet.

    The reply is attempted once when a session settles; a timeout or a 5xx
    at that moment would otherwise lose it, because the trigger reference
    counts as handled and nothing looks at it again. This is what a later
    pass retries.
    """
    async with sessionmaker()() as db:
        rows = (
            (
                await db.execute(
                    text("""
                    SELECT id, reply_target, reply_attempts
                      FROM agent_sessions
                     WHERE reply_target IS NOT NULL
                       AND (CAST(:worker AS text) IS NULL OR worker_id = :worker)
                       AND reply_posted_at IS NULL
                       AND reply_attempts < :max_attempts
                       AND status = ANY(:terminal)
                     ORDER BY id
                     LIMIT 20
                    """),
                    {
                        "worker": worker_identity.get(),
                        "max_attempts": max_attempts,
                        "terminal": [s.value for s in TERMINAL_STATUSES],
                    },
                )
            )
            .mappings()
            .all()
        )
    return [dict(row) for row in rows]


@worker_rpc.write
async def record_reply_attempt(session_id: int, *, delivered: bool) -> None:
    """Count an attempt, and stamp the delivery when it worked."""
    async with sessionmaker()() as db:
        await db.execute(
            text("""
                UPDATE agent_sessions
                   SET reply_attempts = reply_attempts + 1,
                       reply_posted_at = CASE WHEN :delivered THEN :now ELSE reply_posted_at END
                 WHERE id = :id
                """),
            {"id": session_id, "delivered": delivered, "now": _now()},
        )
        await db.commit()


@worker_rpc.read
async def last_session_branch(workspace_id: int, *, before_session_id: int) -> str | None:
    """The branch the previous session in this workspace worked on.

    What decides whether the next session continues that conversation or
    starts a new one: the same branch is the same piece of work — an issue
    that became a pull request, and every review round after it.
    """
    async with sessionmaker()() as db:
        return (
            await db.execute(
                text("""
                    SELECT branch_name
                      FROM agent_sessions
                     WHERE workspace_id = :workspace_id
                       AND id < :session_id
                       AND branch_name IS NOT NULL
                     ORDER BY id DESC
                     LIMIT 1
                    """),
                {"workspace_id": workspace_id, "session_id": before_session_id},
            )
        ).scalar_one_or_none()


@worker_rpc.read
async def published_checkout_fork(
    workspace_id: int, repo_slug: str, branch: str, *, has_publication_receipt: bool = False
) -> str | None:
    """Find the fork of the workspace's published base, not its latest session."""
    async with sessionmaker()() as db:
        return (
            await db.execute(
                text("""
                    SELECT push_repo_slug
                      FROM agent_sessions
                     WHERE workspace_id = :workspace_id
                       AND lower(repo_slug) = lower(:repo_slug)
                       AND branch_name = :branch
                       AND no_push IS FALSE
                       AND (status = 'succeeded' OR (:has_receipt AND status = 'failed'))
                     ORDER BY finished_at DESC NULLS LAST, id DESC
                     LIMIT 1
                    """),
                {
                    "workspace_id": workspace_id,
                    "repo_slug": repo_slug,
                    "branch": branch,
                    "has_receipt": has_publication_receipt,
                },
            )
        ).scalar_one_or_none()


@worker_rpc.write
async def update_session_usage(session_id: int, *, tokens_in: int, tokens_out: int) -> None:
    """Record what a running session has spent so far.

    Only ever upwards: the counters are a running total, and a batch of
    output that arrives out of order must not make the number go backwards.
    Settlement overwrites both with the authoritative totals from the
    result file.
    """
    async with sessionmaker()() as db:
        await db.execute(
            text("""
                UPDATE agent_sessions
                   SET tokens_in = GREATEST(COALESCE(tokens_in, 0), CAST(:tokens_in AS INTEGER)),
                       tokens_out = GREATEST(COALESCE(tokens_out, 0), CAST(:tokens_out AS INTEGER))
                 WHERE id = :id
                """),
            {"id": session_id, "tokens_in": tokens_in, "tokens_out": tokens_out},
        )
        await db.commit()


@worker_rpc.write
async def abandon_reply(session_id: int, *, attempts: int) -> None:
    """Stop owing an answer that can never be written.

    A settled session's artefacts are final: if it wrote no answer, no later
    pass will find one. Without this the sweep asks again every few seconds
    for the life of the deployment. The target stays on the row for the
    record; only the sweep lets go.
    """
    async with sessionmaker()() as db:
        await db.execute(
            text("UPDATE agent_sessions SET reply_attempts = GREATEST(reply_attempts, :attempts) WHERE id = :id"),
            {"id": session_id, "attempts": attempts},
        )
        await db.commit()


async def count_active_trigger_sessions() -> int:
    """Self-queued sessions that are occupying capacity right now.

    Queued ones are deliberately not counted. The ceiling this feeds is
    about how much of the platform the automation may be *using*, and a
    queued session uses nothing — it is a piece of work waiting its turn,
    which is what a queue is for and what the page shows. Counting the
    queue against the ceiling meant the runner refused to write down work
    it had already found, so nothing was ever waiting: the backlog lived in
    the repository, invisible.
    """
    async with sessionmaker()() as db:
        count = (
            await db.execute(
                text("""
                    SELECT COUNT(*) FROM agent_sessions
                     WHERE trigger_ref IS NOT NULL AND status = ANY(:active)
                    """),
                {"active": [s.value for s in ACTIVE_STATUSES if s is not SessionStatus.QUEUED]},
            )
        ).scalar_one()
    return int(count or 0)


_ANALYSIS_TARGET_FROM_REF = """
    CASE WHEN s.trigger_kind = 'analysis' AND s.no_push
              AND s.trigger_ref ~ '^workflow-analysis:[0-9]+:[0-9a-f]{64}:[0-9a-f]{40}:(release|branch):[0-9]+$'
         THEN jsonb_strip_nulls(jsonb_build_object(
              'scope', split_part(s.trigger_ref, ':', 3),
              'sha', split_part(s.trigger_ref, ':', 4),
              'kind', NULLIF(split_part(s.trigger_ref, ':', 5), 'release'),
              'cycle', split_part(s.trigger_ref, ':', 6)))
    END
"""

_SESSION_SELECT = f"""
    SELECT s.id, s.workspace_id, w.name AS workspace_name, s.task, s.status, s.worker_id,
           s.model, s.inference_provider_id, s.inference_model_id, s.inference_base_url,
           s.branch_name, s.pr_url, s.created_by, s.created_at,
           s.started_at, s.finished_at, s.exit_code, s.error,
           s.container_id, s.open_pull_request, s.deploy_to_dev,
           s.screenshot_paths, s.no_push, s.trigger_kind, s.trigger_ref, s.trigger_title,
           s.reply_target, s.reaction_target,
           s.priority, s.priority_reason, s.environment_notes,
           s.repo_url, s.repo_slug, s.team_repository_id, s.verification_command, s.repo_base_branch,
           {_ANALYSIS_TARGET_FROM_REF} AS workflow_analysis_target,
           s.push_repo_slug, s.memory_mb, s.memory_override_mb, s.memory_peak_bytes,
           s.subagent_count, s.progress_percent,
           s.progress_active_s, s.progress_reported_at, s.active_seconds, s.active_since,
           t.name AS team_name,
           COALESCE(s.tokens_in, 0) AS tokens_in,
           COALESCE(s.tokens_out, 0) AS tokens_out,
           COALESCE(s.cost_usd, 0) AS cost_usd,
           (SELECT COUNT(*) FROM agent_events e
             WHERE e.session_id = s.id AND e.kind = 'screenshot') AS screenshot_count
      FROM agent_sessions s
      JOIN agent_workspaces w ON w.id = s.workspace_id
      LEFT JOIN team_repositories tr ON tr.id = s.team_repository_id
      LEFT JOIN teams t ON t.id = tr.team_id
"""


def _session_select_with_pauses(selected: str) -> str:
    """Only read recorded lifecycle transitions for the bounded result set."""
    return f"""
        WITH selected AS MATERIALIZED ({selected}),
        boundaries AS (
            SELECT e.session_id, e.ts, e.payload->>'decision' AS decision,
                   LEAD(e.ts) OVER transitions AS next_ts,
                   LEAD(e.payload->>'decision') OVER transitions AS next_decision
              FROM agent_events e
             WHERE e.session_id = ANY(ARRAY(SELECT id FROM selected))
               AND e.kind = 'capacity'
               AND e.payload->>'decision' IN ('pause', 'resume', 'pause_end')
            WINDOW transitions AS (PARTITION BY e.session_id ORDER BY e.id)
        ), timings AS (
            SELECT session_id,
                   SUM(GREATEST(0, EXTRACT(EPOCH FROM next_ts - ts)))
                       FILTER (WHERE decision = 'pause' AND next_decision IN ('resume', 'pause_end'))
                       AS paused_seconds,
                   MAX(ts) FILTER (WHERE decision = 'pause' AND next_decision IS NULL) AS paused_since
              FROM boundaries
             GROUP BY session_id
        )
        SELECT s.*, COALESCE(timings.paused_seconds, 0) AS paused_seconds,
               CASE WHEN s.status = 'paused' THEN timings.paused_since END AS paused_since
          FROM selected s LEFT JOIN timings ON timings.session_id = s.id
    """


@worker_rpc.read
async def get_session(session_id: int, *, include_pauses: bool = False) -> dict[str, Any] | None:
    async with sessionmaker()() as db:
        selected = _SESSION_SELECT + " WHERE s.id = :id"
        query = _session_select_with_pauses(selected) if include_pauses else selected
        row = (await db.execute(text(query), {"id": session_id})).mappings().first()
    return dict(row) if row else None


async def list_sessions(
    *, status: str | None = None, workspace_id: int | None = None, limit: int = 100
) -> list[dict[str, Any]]:
    clauses, params = [], {"limit": limit}
    if status:
        clauses.append("s.status = :status")
        params["status"] = status
    if workspace_id is not None:
        clauses.append("s.workspace_id = :workspace_id")
        params["workspace_id"] = workspace_id
    where = (" WHERE " + " AND ".join(clauses)) if clauses else ""
    async with sessionmaker()() as db:
        rows = (
            (
                await db.execute(
                    text(
                        _session_select_with_pauses(
                            _SESSION_SELECT + where + " ORDER BY s.created_at DESC LIMIT :limit"
                        )
                        + " ORDER BY s.created_at DESC"
                    ),
                    params,
                )
            )
            .mappings()
            .all()
        )
    return [dict(r) for r in rows]


# How long a queue can still be put in an exact order using the priority
# column alone. Beyond it two rows must share a number, and the tie falls to
# age — which is what a move overrules, so the move would not hold.
_ORDERABLE = 100


def _renumbered(order: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """Priorities that put this list in exactly this order.

    Spread across the range the column allows rather than nudged by one:
    a queue whose top row is already at the maximum has no room above it,
    and a move that cannot change the order is a move that did not happen.
    Only rows whose number actually changes are written.
    """
    count = len(order)
    if count == 0:
        return []
    if count > _ORDERABLE:
        # More rows than the column has distinct values: two of them would
        # share a number and the tie would fall to age, which is the very
        # thing a move is trying to overrule. The caller refuses instead of
        # pretending.
        raise ValueError(f"a queue of {count} cannot be ordered by priority alone")
    step = max(1, 100 // (count + 1))
    for index, row in enumerate(order):
        row["priority"] = max(0, min(100, 100 - (index + 1) * step))
    return order


async def _one_session(session_id: int) -> dict[str, Any] | None:
    async with sessionmaker()() as db:
        row = (await db.execute(text(_SESSION_SELECT + " WHERE s.id = :id"), {"id": session_id})).mappings().first()
    return dict(row) if row else None


async def move_in_queue(session_id: int, move: str, *, by: str) -> dict[str, Any] | None:
    """Put a queued session somewhere else in the queue.

    The order is `priority DESC, created_at` — what the runner works on
    while the platform is busy — and an operator watching a backlog knows
    things the priority rules cannot: that this review is holding up a
    release, that this issue can wait. So they can say so.

    Expressed as a move rather than as a number, because a number invites
    guessing what the neighbours are. Moving past a session of equal
    priority means going one above it: ties are broken by age, and nothing
    here can make a session older.

    Returns the session as it now stands, or None if it is not queued.
    """
    if move not in ("up", "down", "first"):
        raise ValueError(f"unknown move '{move}' (expected up, down or first)")
    async with sessionmaker()() as db:
        rows = (await db.execute(text("""
                    SELECT id, priority FROM agent_sessions
                     WHERE status = 'queued'
                     ORDER BY priority DESC, created_at, id
                     FOR UPDATE
                    """))).mappings().all()
        order = [dict(row) for row in rows]
        at = next((index for index, row in enumerate(order) if row["id"] == session_id), None)
        if at is None:
            await db.rollback()
            return None
        # The move expressed as a position, so the boundaries cannot swallow
        # it: at 100 there is no "one above", and clamping would leave the
        # order exactly as it was while telling the operator it had moved.
        wanted = {"first": 0, "up": max(at - 1, 0), "down": min(at + 1, len(order) - 1)}[move]
        if wanted == at:
            await db.rollback()
            return await _one_session(session_id)
        moved = order.pop(at)
        order.insert(wanted, moved)
        try:
            order = _renumbered(order)
        except ValueError:
            await db.rollback()
            raise
        reason = f"moved in the queue by {by}"
        for position, row in enumerate(order):
            await db.execute(
                text("""
                    UPDATE agent_sessions
                       SET priority = :priority,
                           priority_reason = CASE WHEN id = :moved THEN :reason ELSE priority_reason END
                     WHERE id = :id AND status = 'queued'
                    """),
                {"id": row["id"], "priority": row["priority"], "moved": session_id, "reason": reason},
            )
            del position
        row = (await db.execute(text(_SESSION_SELECT + " WHERE s.id = :id"), {"id": session_id})).mappings().first()
        await db.commit()
    return dict(row) if row else None


@worker_rpc.read
async def attempts_for_trigger(ref: str) -> int:
    """How many sessions this one request has already had."""
    if not ref:
        return 0
    async with sessionmaker()() as db:
        count = (
            await db.execute(
                text("SELECT COUNT(*) FROM agent_sessions WHERE trigger_ref = :ref"),
                {"ref": ref},
            )
        ).scalar_one()
    return int(count or 0)


@worker_rpc.read
async def has_waiting_remote_sessions() -> bool:
    """Only read remote admission state when a pinned session actually needs it."""
    async with sessionmaker()() as db:
        return bool(await db.scalar(text("""
            SELECT EXISTS (
                SELECT 1 FROM agent_sessions
                WHERE status IN ('queued', 'paused') AND inference_provider_id IS NOT NULL
            )
            """)))


_REPOSITORY = """
    ((s.team_repository_id IS NULL AND s.repo_url IS NULL AND s.repo_slug IS NULL)
     OR (s.team_repository_id IS NOT NULL AND s.repo_slug IS NOT NULL))
"""
_MANUAL = f"""s.trigger_kind IS NULL AND s.trigger_ref IS NULL
    AND s.reply_target IS NULL AND s.reaction_target IS NULL AND {_REPOSITORY}"""
_ADVISORY_JOB = """(s.team_repository_id IS NULL AND NULLIF(s.trigger_ref,'') IS NOT NULL AND s.reply_target IS NULL
    AND s.reaction_target IS NULL AND NOT coalesce(s.deploy_to_dev,false)
    AND coalesce(s.screenshot_paths,'[]'::jsonb)='[]'::jsonb
    AND ((s.trigger_kind IN ('security-fleet','security-analysis') AND s.no_push IS TRUE
          AND NOT coalesce(s.open_pull_request,false))
         OR (s.trigger_kind='security-fix' AND s.no_push IS FALSE AND s.open_pull_request IS TRUE))
    AND ((s.repo_slug ~ '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$'
          AND split_part(s.repo_slug,'/',1) NOT IN ('.','..') AND split_part(s.repo_slug,'/',2) NOT IN ('.','..')
          AND lower(s.repo_url)=lower('https://github.com/' || s.repo_slug || '.git')) OR
         (s.trigger_kind='security-fleet' AND NULLIF(s.repo_slug,'') IS NULL AND NULLIF(s.repo_url,'') IS NULL)))"""
_REPOSITORY_JOBS = f"""({_MANUAL}) OR {_ADVISORY_JOB} OR (
    s.trigger_kind='analysis' AND s.no_push IS TRUE AND s.reply_target IS NULL AND s.reaction_target IS NULL) OR (
    s.trigger_kind IN ('issue','comment','review','review-request','takeover')
    AND NULLIF(s.trigger_ref, '') IS NOT NULL AND {_REPOSITORY})"""


@worker_rpc.read
async def next_queued_session(
    *,
    include_triggered: bool = True,
    remote: bool = False,
    manual_jobs_only: bool = False,
    repository_jobs_only: bool = False,
) -> dict[str, Any] | None:
    """The session a claim would take next, without taking it.

    Admission decides against a capacity reading, and the reading has to be
    of the lane *this* session would be served by: a queued session on a
    saturated model must not be let in on an idle model's figure. Read under
    the same lock the claim runs in, and in the same order, so what is
    measured is what is then claimed.
    """
    async with sessionmaker()() as db:
        row = (
            (
                await db.execute(
                    text(f"""
                    SELECT s.id, s.model, s.workspace_id, s.memory_override_mb,
                           s.inference_provider_id, s.inference_model_id
                      FROM agent_sessions s
                     WHERE s.status = 'queued'
                       AND (NOT :manual_jobs_only OR ({_MANUAL}))
                       AND (NOT :repository_jobs_only OR ({_REPOSITORY_JOBS}))
                       AND (s.inference_provider_id IS NOT NULL OR s.inference_model_id IS NOT NULL) = :remote
                       AND (:include_triggered OR s.trigger_ref IS NULL)
                       AND NOT EXISTS (
                             SELECT 1 FROM agent_sessions busy
                              WHERE busy.workspace_id = s.workspace_id
                                AND busy.status = ANY(:occupying)
                           )
                       -- Nor while another session holds the same branch.
                       -- Two triggers on one pull request — a review and a
                       -- question, minutes apart — are two requests about
                       -- one piece of work, and two sessions in different
                       -- workspaces would each commit to that branch from a
                       -- checkout taken before the other one pushed. One
                       -- waits; its checkout then contains the other's work.
                       AND NOT EXISTS (
                             SELECT 1 FROM agent_sessions same
                              WHERE same.branch_name IS NOT NULL
                                AND same.branch_name = s.branch_name
                                AND same.id <> s.id
                                AND same.status = ANY(:occupying)
                           )
                     ORDER BY (s.trigger_ref IS NOT NULL), s.priority DESC, s.created_at
                     LIMIT 1
                    """),
                    {
                        "include_triggered": include_triggered,
                        "manual_jobs_only": manual_jobs_only,
                        "repository_jobs_only": repository_jobs_only,
                        "remote": remote,
                        "occupying": [
                            SessionStatus.STARTING.value,
                            SessionStatus.RUNNING.value,
                            SessionStatus.PAUSED.value,
                            SessionStatus.FINALIZING.value,
                        ],
                    },
                )
            )
            .mappings()
            .first()
        )
    return dict(row) if row else None


@worker_rpc.write
async def claim_session(
    session_id: int,
    *,
    max_active: int | None = None,
    memory_mb: int | None = None,
    memory_budget_mb: int | None = None,
    legacy_default_mb: int | None = None,
    manual_jobs_only: bool = False,
    repository_jobs_only: bool = False,
) -> dict[str, Any] | None:
    """Take this exact queued session, or nothing.

    Admission measures the lane of the session it intends to start, and the
    peek and the claim are separate statements: in between, that row can be
    cancelled, or a more urgent one on another model can be queued. Claiming
    "the next one" would then start a session whose lane nobody measured.

    ``max_active`` is the shared session ceiling. Count every occupying
    session inside the serialized claim. An automated candidate also yields
    if a claimable manual session arrived after the lane was measured.

    A session with a branch holds that branch's advisory lock while it
    claims: the row lock alone cannot keep two claims on one branch apart —
    each locks only its own row, and the branch check sees the other still
    queued. The branch is written at insert and never changed, so the peek
    names exactly the branch the claim checks; the lock is held to the
    end of this transaction, and the check below re-reads the branch only
    after the previous holder has committed.

    ``memory_mb`` is written in the same transaction: from the moment the
    row is ``starting`` the memory budget counts what the session's
    containers will actually get. If a budget is known, lock admission and
    compare against all occupying rows, with a fallback for older sessions.
    """
    if memory_budget_mb is not None and not (memory_mb and legacy_default_mb):
        raise ValueError("a memory budget requires a session limit and a legacy fallback")
    async with sessionmaker()() as db:
        if max_active is not None or memory_budget_mb is not None:
            # Serialize claims across replicas so two schedulers cannot
            # both count the same last free slot. Held through the claim.
            await db.execute(text("SELECT pg_advisory_xact_lock(hashtext('logos-agent-admission'))"))
        branch = (
            await db.execute(
                text("SELECT s.branch_name FROM agent_sessions s WHERE s.id = :session_id"),
                {"session_id": session_id},
            )
        ).scalar_one_or_none()
        if branch is not None:
            await db.execute(
                text("SELECT pg_advisory_xact_lock(hashtext('logos-agent-branch:' || :branch))"),
                {"branch": branch},
            )
        claimed = (
            await db.execute(
                text(f"""
                    SELECT s.id FROM agent_sessions s
                     WHERE s.id = :session_id
                       AND s.status = 'queued'
                       AND (NOT :manual_jobs_only OR ({_MANUAL}))
                       AND (NOT :repository_jobs_only OR ({_REPOSITORY_JOBS}))
                       AND NOT EXISTS (
                             SELECT 1 FROM agent_sessions busy
                              WHERE busy.workspace_id = s.workspace_id
                                AND busy.status = ANY(:occupying)
                           )
                       -- Nor while another session holds the same branch.
                       -- Two triggers on one pull request — a review and a
                       -- question, minutes apart — are two requests about
                       -- one piece of work, and two sessions in different
                       -- workspaces would each commit to that branch from a
                       -- checkout taken before the other one pushed. One
                       -- waits; its checkout then contains the other's work.
                       AND NOT EXISTS (
                             SELECT 1 FROM agent_sessions same
                              WHERE same.branch_name IS NOT NULL
                                AND same.branch_name = s.branch_name
                                AND same.id <> s.id
                                AND same.status = ANY(:occupying)
                           )
                       AND (
                             CAST(:max_active AS INTEGER) IS NULL
                             OR (SELECT COUNT(*) FROM agent_sessions active
                                  WHERE active.status = ANY(:occupying)) < CAST(:max_active AS INTEGER)
                           )
                       AND (
                             CAST(:memory_budget_mb AS BIGINT) IS NULL
                             OR COALESCE((
                                 SELECT SUM(COALESCE(active.memory_mb, CAST(:legacy_default_mb AS INTEGER)))
                                   FROM agent_sessions active
                                  WHERE active.status = ANY(:occupying)
                             ), 0) + CAST(:memory_mb AS INTEGER) <= CAST(:memory_budget_mb AS BIGINT)
                           )
                       AND (
                             s.trigger_ref IS NULL
                             OR NOT EXISTS (
                                 SELECT 1 FROM agent_sessions manual
                                  WHERE manual.status = 'queued'
                                    AND manual.trigger_ref IS NULL
                                    AND (manual.inference_provider_id IS NOT NULL
                                         OR manual.inference_model_id IS NOT NULL)
                                        = (s.inference_provider_id IS NOT NULL OR s.inference_model_id IS NOT NULL)
                                    AND NOT EXISTS (
                                        SELECT 1 FROM agent_sessions busy
                                         WHERE busy.status = ANY(:occupying)
                                           AND (busy.workspace_id = manual.workspace_id
                                                OR busy.branch_name = manual.branch_name)
                                    )
                             )
                           )
                     FOR UPDATE OF s SKIP LOCKED
                    """),
                {
                    "session_id": session_id,
                    "max_active": max_active,
                    "memory_mb": memory_mb,
                    "memory_budget_mb": memory_budget_mb,
                    "legacy_default_mb": legacy_default_mb,
                    "manual_jobs_only": manual_jobs_only,
                    "repository_jobs_only": repository_jobs_only,
                    "occupying": [
                        SessionStatus.STARTING.value,
                        SessionStatus.RUNNING.value,
                        SessionStatus.PAUSED.value,
                        SessionStatus.FINALIZING.value,
                    ],
                },
            )
        ).scalar_one_or_none()
        if claimed is None:
            await db.rollback()
            return None
        await db.execute(
            text(
                "UPDATE agent_sessions SET status = 'starting', worker_id = :worker, "
                "memory_mb = COALESCE(CAST(:memory_mb AS INTEGER), memory_mb) WHERE id = :session_id"
            ),
            {"session_id": session_id, "memory_mb": memory_mb, "worker": worker_identity.get()},
        )
        if worker_id := worker_identity.get():
            await db.execute(
                text("""
                    INSERT INTO agent_events (session_id, kind, payload)
                    SELECT :sid, 'log', jsonb_build_object('lines', jsonb_build_array(
                        format('Assigned to worker %s. Last contact %s UTC.', worker_id,
                               to_char(last_contact AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS'))))
                      FROM agent_worker_registry WHERE worker_id = :worker
                """),
                {"sid": session_id, "worker": worker_id},
            )
        row = (
            (await db.execute(text(_SESSION_SELECT + " WHERE s.id = :session_id"), {"session_id": session_id}))
            .mappings()
            .first()
        )
        await db.commit()
    return dict(row) if row else None


# The conditions under which a queued session may be claimed, shared by the
# branch peek and the claim below so the two cannot drift apart. A session
# is startable only when no other session is already occupying its workspace
# — the workspace is one working copy on one volume, so two concurrent
# sessions in it would write over each other — and when no other session
# occupies its branch, for the same reason one level up: two workspaces
# committing to one branch from checkouts taken before the other pushed.
# Parallelism comes from running several *workspaces*, not several sessions
# per workspace or per branch.
_CLAIMABLE = """
    s.status = 'queued'
      -- Manual-only callers may exclude background work.
      AND (:include_triggered OR s.trigger_ref IS NULL)
      AND NOT EXISTS (
            SELECT 1 FROM agent_sessions busy
             WHERE busy.workspace_id = s.workspace_id
               AND busy.status = ANY(:occupying)
           )
      -- Nor while another session holds the same branch.
      -- Two triggers on one pull request — a review and a
      -- question, minutes apart — are two requests about
      -- one piece of work, and two sessions in different
      -- workspaces would each commit to that branch from a
      -- checkout taken before the other one pushed. One
      -- waits; its checkout then contains the other's work.
      AND NOT EXISTS (
            SELECT 1 FROM agent_sessions same
             WHERE same.branch_name IS NOT NULL
               AND same.branch_name = s.branch_name
               AND same.id <> s.id
               AND same.status = ANY(:occupying)
           )
      -- One candidate per workspace, so a workspace cannot
      -- take several slots in a pass and then collide with
      -- itself — and it is that workspace's most urgent
      -- queued session, oldest among equals. Picking the
      -- oldest outright would hide a security fix behind a
      -- typo that happened to be queued into the same
      -- checkout first, and the global order below could
      -- never correct it.
      AND s.id = (
            SELECT peer.id FROM agent_sessions peer
             WHERE peer.workspace_id = s.workspace_id
               AND peer.status = 'queued'
               -- The same trigger rule as the outer predicate: a pass that
               -- may not take triggered rows must not let a triggered row
               -- stand in as the workspace's best candidate either, or
               -- every manual row behind it fails this comparison and the
               -- workspace goes unclaimed while the quota is full.
               AND (:include_triggered OR peer.trigger_ref IS NULL)
             ORDER BY peer.priority DESC, peer.created_at, peer.id
             LIMIT 1
           )
"""


async def claim_queued_sessions(limit: int, *, include_triggered: bool = True) -> list[dict[str, Any]]:
    """Take up to `limit` startable queued sessions and mark them starting.

    ``FOR UPDATE SKIP LOCKED`` makes this safe to call from more than one
    replica: two schedulers never claim the same session.

    Branches are the second axis the row locks cannot cover: one statement
    can select several sessions that commit to one branch, and two replicas
    can each select one. The peek therefore names every branch the pass
    may touch, and those advisory locks are taken — sorted, so two passes
    locking different sets cannot deadlock — before the claim re-checks
    everything under the row locks.

    The claim is bound to the branch set the peek named: it re-evaluates the
    predicate on fresh data, and a row that becomes claimable *after* the peek
    can name a branch this transaction never locked. Letting it through would
    admit two sessions to one branch, so the claim only takes null branches
    and the branches it already locked; a branch that appeared in the gap is
    left to the next pass.

    The claim selects *every* such candidate, not `limit`: dedup happens
    before the limit, so a second session of one branch spends no slot the
    platform would never admit it to, and null branches keep every slot they
    earn.
    """
    if limit <= 0:
        return []
    async with sessionmaker()() as db:
        params = {
            "include_triggered": include_triggered,
            "occupying": [
                SessionStatus.STARTING.value,
                SessionStatus.RUNNING.value,
                SessionStatus.PAUSED.value,
                # The finalizer runs git in the working copy on
                # the same volume: a new session admitted during
                # finalization would write over it.
                SessionStatus.FINALIZING.value,
            ],
        }
        candidates = (
            (
                await db.execute(
                    text(
                        "SELECT s.id, s.branch_name FROM agent_sessions s WHERE "
                        + _CLAIMABLE
                        # Most urgent first, oldest among equals: sessions
                        # are admitted one per capacity reading, so this
                        # order is what the platform works on while it is
                        # busy. The id tie-break keeps the order below
                        # deterministic when two sessions share a moment.
                        + " ORDER BY s.priority DESC, s.created_at, s.id"
                    ),
                    params,
                )
            )
            .mappings()
            .all()
        )
        # Every branch the pass may touch, named by the peek and locked before
        # the claim re-checks. The peek is a snapshot: under READ COMMITTED a
        # row can become claimable after it runs, so the set locked here is the
        # set the claim below is allowed to reach.
        locked_branches = sorted({c["branch_name"] for c in candidates if c["branch_name"] is not None})
        for branch in locked_branches:
            await db.execute(
                text("SELECT pg_advisory_xact_lock(hashtext('logos-agent-branch:' || :branch))"),
                {"branch": branch},
            )
        claimed = (
            (
                await db.execute(
                    text(
                        "SELECT s.id, s.branch_name FROM agent_sessions s WHERE "
                        + _CLAIMABLE
                        # Only branches this transaction locked, or none. The
                        # claim re-evaluates the predicate on fresh data, and a
                        # row that became claimable after the peek can name a
                        # branch nobody in this pass locked — admitting it would
                        # put two sessions on one branch. Such a row is left to
                        # the next pass, not claimed beside a concurrent claimant.
                        # The CAST, not a `::` cast: asyncpg mis-parses a
                        # parameter directly followed by `::`, and the set is
                        # empty on the common branch-free pass, so the type
                        # must be given.
                        + " AND (s.branch_name IS NULL OR s.branch_name = ANY(CAST(:locked_branches AS text[])))"
                        + " ORDER BY s.priority DESC, s.created_at, s.id"
                        + " FOR UPDATE OF s SKIP LOCKED"
                    ),
                    {**params, "locked_branches": locked_branches},
                )
            )
            .mappings()
            .all()
        )
        taken: list[int] = []
        seen_branches: set[str] = set()
        for candidate in claimed:
            if len(taken) >= limit:
                break
            branch = candidate["branch_name"]
            if branch is not None:
                if branch in seen_branches:
                    continue
                seen_branches.add(branch)
            taken.append(candidate["id"])
        if not taken:
            await db.rollback()
            return []
        await db.execute(
            text("UPDATE agent_sessions SET status = 'starting' WHERE id = ANY(:ids)"),
            {"ids": list(taken)},
        )
        rows = (
            (await db.execute(text(_SESSION_SELECT + " WHERE s.id = ANY(:ids)"), {"ids": list(taken)})).mappings().all()
        )
        await db.commit()
    return [dict(r) for r in rows]


@worker_rpc.read
async def sessions_awaiting_checks() -> list[dict[str, Any]]:
    """Finished sessions whose pushed commit nobody has judged yet.

    The follow-up on a red build outlives the process that started it: a
    redeploy in the couple of minutes between pushing and CI concluding
    used to drop it silently. Asked on startup and on every scheduler pass,
    and almost always empty.
    """
    async with sessionmaker()() as db:
        rows = (
            await db.execute(
                text("""
                    SELECT id, workspace_id, task, model, branch_name, checks_sha, pr_url,
                           trigger_kind, trigger_ref, reply_target, reaction_target,
                           priority, priority_reason, open_pull_request, finished_at,
                           repo_url, repo_slug, team_repository_id, verification_command, repo_base_branch, no_push
                      FROM agent_sessions
                     WHERE checks_watch = 'pending'
                       AND (CAST(:worker AS text) IS NULL OR worker_id = :worker)
                     ORDER BY id
                    """),
                {"worker": worker_identity.get()},
            )
        ).mappings()
        return [dict(row) for row in rows]


@worker_rpc.read
async def sessions_owing_a_replacement(*, max_attempts: int, since: datetime) -> list[dict[str, Any]]:
    """Failed requests that were never taken up again, and still could be.

    Derived rather than flagged, and deliberately so. A row already says
    everything needed to know whether a replacement is owed — it failed, it
    came from a request, nothing newer has been tried for that request, and
    the request has attempts left — so there is no intent to write, nothing
    to keep in step with the rows it describes, and no way for the intent
    and the fact to disagree. It also covers the sessions that failed
    before any of this existed, which a flag written at settlement never
    could.

    ``id > s.id`` is what makes "nothing newer" cheap and exact: a
    replacement that is queued, running or itself failed is a later row
    with the same reference, and any of the three means this row is no
    longer the one that owes anything.
    """
    async with sessionmaker()() as db:
        rows = (
            await db.execute(
                text(f"""
                    SELECT s.id, s.workspace_id, s.task, s.model, s.branch_name,
                           s.trigger_kind, s.trigger_ref, s.reply_target, s.reaction_target,
                           s.priority, s.priority_reason, s.open_pull_request, s.error,
                           s.finished_at, s.repo_url, s.repo_slug, s.team_repository_id,
                           s.verification_command, s.repo_base_branch, s.no_push,
                           {_ANALYSIS_TARGET_FROM_REF} AS workflow_analysis_target
                      FROM agent_sessions s
                     WHERE s.status = 'failed'
                       AND (CAST(:worker AS text) IS NULL OR s.worker_id = :worker)
                       AND COALESCE(s.trigger_ref, '') <> ''
                       AND COALESCE(s.trigger_kind, '') NOT IN ('security-analysis', 'security-fix', 'security-fleet')
                       AND (s.trigger_kind IS DISTINCT FROM 'analysis' OR EXISTS (
                             SELECT 1 FROM team_repositories tr
                              WHERE tr.id = s.team_repository_id
                                AND (tr.automatic_workflow_analysis OR NOT ({_ANALYSIS_IS_AUTOMATIC}))))
                       AND s.finished_at IS NOT NULL
                       AND s.finished_at > :since
                       AND NOT EXISTS (
                             SELECT 1 FROM agent_sessions newer
                              WHERE newer.trigger_ref = s.trigger_ref
                                AND newer.id > s.id
                           )
                       AND (
                             SELECT COUNT(*) FROM agent_sessions tried
                              WHERE tried.trigger_ref = s.trigger_ref
                           ) < :max_attempts
                     ORDER BY s.id
                    """),
                {"worker": worker_identity.get(), "since": since, "max_attempts": max_attempts},
            )
        ).mappings()
        return [dict(row) for row in rows]


@worker_rpc.write
async def update_session(session_id: int, **fields: Any) -> None:
    """Patch a session row. Callers pass only the columns they mean to change."""
    if not fields:
        return
    allowed = {
        "status",
        "container_id",
        "branch_name",
        "pr_url",
        "started_at",
        "finished_at",
        "exit_code",
        "error",
        "tokens_in",
        "tokens_out",
        "cost_usd",
        "deployed_at",
        # The text this session was handed, as opposed to the text sessions
        # are handed now — the instructions are editable.
        "environment_notes",
        # The model the session is driven by, once the launch has resolved
        # "no model named" to the actual default.
        "model",
        # The hash of the token the session's egress proxy credentials carry.
        "egress_token_hash",
        # The memory limit its containers get, reserved from the host's
        # memory budget while the session runs or is paused.
        "memory_mb",
        # Where the session's branch is pushed when the agent account cannot
        # push to the repository itself: its own fork.
        "push_repo_slug",
        # The commit whose checks somebody still has to look at, and whether
        # anybody still owes that.
        "checks_sha",
        "checks_watch",
    }
    unknown = set(fields) - allowed
    if unknown:
        raise ValueError(f"cannot update unknown session columns: {sorted(unknown)}")
    assignments = ", ".join(f"{k} = :{k}" for k in fields)
    params: dict[str, Any] = {**fields, "id": session_id}
    async with sessionmaker()() as db:
        await db.execute(text(f"UPDATE agent_sessions SET {assignments} WHERE id = :id"), params)
        await db.commit()


@worker_rpc.write
async def transition_session(
    session_id: int,
    target: SessionStatus,
    *,
    expected_status: SessionStatus | None = None,
    capacity_reason: str | None = None,
    **fields: Any,
) -> bool:
    """Move a session to `target`, but only from a state that allows it.

    Returns False when the row was already in another state — the caller then
    knows a competing actor (a cancel, a crashed container) got there first.
    """
    from .schemas import can_transition  # local import keeps schemas dependency-free

    async with sessionmaker()() as db:
        current = (
            await db.execute(
                text("SELECT status FROM agent_sessions WHERE id = :id FOR UPDATE"),
                {"id": session_id},
            )
        ).scalar_one_or_none()
        if current is None or (expected_status is not None and current != expected_status.value):
            await db.rollback()
            return False
        if not can_transition(SessionStatus(current), target):
            await db.rollback()
            return False
        payload: dict[str, Any] = {**fields, "status": target.value, "id": session_id}
        assignments = ", ".join(f"{k} = :{k}" for k in payload if k != "id")
        if target == SessionStatus.RUNNING:
            assignments += ", active_since = clock_timestamp()"
        elif current == SessionStatus.RUNNING.value:
            assignments += (
                ", active_seconds = active_seconds + COALESCE(GREATEST(0, "
                "EXTRACT(EPOCH FROM clock_timestamp() - active_since)), 0), active_since = NULL"
            )
        await db.execute(text(f"UPDATE agent_sessions SET {assignments} WHERE id = :id"), payload)
        decision = None
        if target is SessionStatus.PAUSED:
            decision = "pause"
        elif current == SessionStatus.PAUSED.value:
            decision = "resume" if target is SessionStatus.RUNNING else "pause_end"
        if decision:
            # The timing boundary must survive a runner exit between changing
            # the row and recording the event. Commit the two together.
            reason = capacity_reason or (
                "session ended while paused" if decision == "pause_end" else "runner recovered the container state"
            )
            await db.execute(
                text("""
                    INSERT INTO agent_events (session_id, ts, kind, payload)
                    VALUES (:id, clock_timestamp(), 'capacity', CAST(:payload AS jsonb))
                    """),
                {"id": session_id, "payload": json.dumps({"decision": decision, "reason": reason})},
            )
        await db.commit()
    if decision:
        pulse.ring(session_id)
    return True


async def count_sessions_by_status() -> dict[str, int]:
    async with sessionmaker()() as db:
        rows = (
            (await db.execute(text("SELECT status, COUNT(*) AS n FROM agent_sessions GROUP BY status")))
            .mappings()
            .all()
        )
    return {r["status"]: int(r["n"]) for r in rows}


@worker_rpc.write
async def record_session_activity(
    session_id: int, count: int | None, percent: int | None, elapsed: int | None, reported: datetime | None
) -> None:
    async with sessionmaker()() as conn:
        if count is not None:
            await conn.execute(
                text(
                    "UPDATE agent_sessions SET subagent_count = :count WHERE id = :id "
                    "AND (subagent_count IS NULL OR subagent_count < :count)"
                ),
                {"count": count, "id": session_id},
            )
        if reported is not None:
            await conn.execute(
                text(
                    "UPDATE agent_sessions SET progress_percent = :percent, progress_active_s = :elapsed, "
                    "progress_reported_at = :reported WHERE id = :id AND "
                    "(progress_reported_at IS NULL OR progress_reported_at < :reported)"
                ),
                {"id": session_id, "percent": percent, "elapsed": elapsed, "reported": reported},
            )
        await conn.commit()


@worker_rpc.write
async def record_memory_peaks(samples: dict[int, int]) -> None:
    """Only a higher observed total writes the row, even across runner restarts."""
    async with sessionmaker()() as conn:
        await conn.execute(
            text("""
                UPDATE agent_sessions SET memory_peak_bytes = :usage
                 WHERE id = :id AND (CAST(:worker AS text) IS NULL OR worker_id = :worker)
                   AND (memory_peak_bytes IS NULL OR memory_peak_bytes < :usage)
                """),
            [
                {"id": session_id, "usage": usage, "worker": worker_identity.get()}
                for session_id, usage in samples.items()
            ],
        )
        await conn.commit()


@worker_rpc.read
async def session_memory_mb(session_id: int) -> int | None:
    """The memory limit a session was started with, or None when it recorded none."""
    async with sessionmaker()() as db:
        value = (
            await db.execute(text("SELECT memory_mb FROM agent_sessions WHERE id = :id"), {"id": session_id})
        ).scalar_one_or_none()
    return int(value) if value else None


@worker_rpc.read
async def reserved_memory_mb(default_mb: int) -> int:
    """The memory the sessions that hold a container, or are about to, have reserved.

    A session reserves its memory from its claim until it is finished: the
    preparation and finalization helpers run in its place, and a paused
    container keeps its memory. A row without a recorded figure counts with
    ``default_mb``.
    """
    async with sessionmaker()() as db:
        value = (
            await db.execute(
                text("""
                SELECT COALESCE(SUM(COALESCE(memory_mb, :default_mb)), 0)
                  FROM agent_sessions
                 WHERE status IN ('starting', 'running', 'paused', 'finalizing')
                """),
                {"default_mb": default_mb},
            )
        ).scalar()
    return int(value or 0)


@worker_rpc.read
async def sessions_in_status(status: SessionStatus) -> list[dict[str, Any]]:
    async with sessionmaker()() as db:
        rows = (
            (
                await db.execute(
                    text(
                        _SESSION_SELECT + " WHERE s.status = :status AND "
                        "(CAST(:worker AS text) IS NULL OR s.worker_id = :worker) ORDER BY s.started_at"
                    ),
                    {"status": status.value, "worker": worker_identity.get()},
                )
            )
            .mappings()
            .all()
        )
    return [dict(r) for r in rows]


# --- events ---------------------------------------------------------------


@worker_rpc.write
async def add_event(session_id: int, kind: EventKind, payload: dict[str, Any]) -> None:
    async with sessionmaker()() as db:
        await db.execute(
            text("""
                INSERT INTO agent_events (session_id, kind, payload)
                VALUES (:sid, :kind, CAST(:payload AS jsonb))
                """),
            {"sid": session_id, "kind": kind.value, "payload": json.dumps(payload)},
        )
        await db.commit()
    # Committed first, then announced: a watcher woken by this reads the
    # event it was woken for, not the transaction that has not landed yet.
    pulse.ring(session_id)


async def list_events(session_id: int, *, after_id: int = 0, limit: int = 500) -> list[dict[str, Any]]:
    async with sessionmaker()() as db:
        rows = (
            (
                await db.execute(
                    text("""
                    SELECT id, session_id, ts, kind, payload
                      FROM agent_events
                     WHERE session_id = :sid AND id > :after
                     ORDER BY id
                     LIMIT :limit
                    """),
                    {"sid": session_id, "after": after_id, "limit": limit},
                )
            )
            .mappings()
            .all()
        )
    return [dict(r) for r in rows]


async def ping() -> bool:
    try:
        async with sessionmaker()() as db:
            await db.execute(text("SELECT 1"))
        return True
    except Exception:
        return False
