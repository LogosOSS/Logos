"""The fleet's configuration repository: deployment configuration that fleet sessions may read.

It is the repository linked on the security ingest team, used only when that team links exactly one
repository and the link has an active read-only deploy key. Fleet sessions without a repository of
their own check it out with that key, as workflow analyses do; the key is never decrypted here.
"""

from __future__ import annotations

from sqlalchemy import text

from . import db
from .config import settings

NO_INGEST_TEAM = "no_ingest_team"
NO_LINK = "no_link"
SEVERAL_LINKS = "several_links"
NO_KEY = "no_key"


async def configuration_link(conn) -> dict:
    """`{"link": {id, repo_slug, repo_url, branch} | None, "reason": str | None}`; one of the two is set."""
    team = settings.security_ingest_team_id
    if team is None:
        return {"link": None, "reason": NO_INGEST_TEAM}
    rows = (
        (
            await conn.execute(
                text("""SELECT tr.id, tr.repo_slug, tr.repo_url, tr.branch, EXISTS (
                            SELECT 1 FROM team_repository_credentials c
                            WHERE c.team_repository_id = tr.id AND c.revoked_at IS NULL
                              AND c.encrypted_private_key IS NOT NULL AND c.encrypted_private_key <> ''
                        ) AS keyed
                        FROM team_repositories tr WHERE tr.team_id = :team ORDER BY tr.id LIMIT 2"""),
                {"team": team},
            )
        )
        .mappings()
        .all()
    )
    if not rows:
        return {"link": None, "reason": NO_LINK}
    if len(rows) > 1:
        return {"link": None, "reason": SEVERAL_LINKS}
    if not rows[0]["keyed"]:
        return {"link": None, "reason": NO_KEY}
    return {"link": {key: rows[0][key] for key in ("id", "repo_slug", "repo_url", "branch")}, "reason": None}


async def current_link() -> dict | None:
    """The configuration link as it is now, read in a session of its own."""
    async with db.sessionmaker()() as conn:
        return (await configuration_link(conn))["link"]
