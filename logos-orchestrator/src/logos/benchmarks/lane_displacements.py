"""Journal of lanes a maintenance run may stop, kept until each serves again."""

import json

from sqlalchemy import text

from logos.dbutils.dbmanager import DBManager


def record(provider_id: int, lanes: dict[str, dict], reason: str) -> None:
    """Journal lanes by id; a lane already journaled keeps its entry."""
    if not lanes:
        return
    with DBManager() as db:
        for lane_id, entry in lanes.items():
            db.session.execute(
                text(
                    "INSERT INTO lane_displacements (provider_id, lane_id, model_name, lane_config, sleeping, reason) "
                    "VALUES (:pid, :lane, :model, CAST(:config AS jsonb), :sleeping, :reason) "
                    "ON CONFLICT (provider_id, lane_id) DO NOTHING"
                ),
                {
                    "pid": provider_id,
                    "lane": lane_id,
                    "model": str(entry["lane_config"]["model"]),
                    "config": json.dumps(entry["lane_config"]),
                    "sleeping": bool(entry.get("sleeping")),
                    "reason": reason,
                },
            )
        db.session.commit()


def rows(provider_id: int | None = None) -> list[dict]:
    """Journaled lanes with their age by the database clock."""
    with DBManager() as db:
        result = db.session.execute(
            text(
                "SELECT d.*, p.name AS provider_name, "
                "EXTRACT(EPOCH FROM now() - d.displaced_at) AS age_s, "
                "COALESCE(d.next_attempt_at <= now(), true) AS due "
                "FROM lane_displacements d LEFT JOIN providers p ON p.id = d.provider_id "
                "WHERE (CAST(:pid AS integer) IS NULL OR d.provider_id = :pid) "
                "ORDER BY d.provider_id, d.displaced_at, d.lane_id"
            ),
            {"pid": provider_id},
        ).mappings()
        return [dict(row) for row in result]


def get(provider_id: int, lane_id: str) -> dict | None:
    """The journaled lane as it is now, or None once it has gone."""
    found = [row for row in rows(provider_id) if row["lane_id"] == lane_id]
    return found[0] if found else None


def mark_restored(provider_id: int, lane_id: str) -> None:
    """The lane is loaded again; only its recorded sleep is left."""
    with DBManager() as db:
        db.session.execute(
            text("UPDATE lane_displacements SET restored = true WHERE provider_id = :pid AND lane_id = :lane"),
            {"pid": provider_id, "lane": lane_id},
        )
        db.session.commit()


def forget(provider_id: int, lane_id: str | None = None) -> int:
    """Drop one journaled lane, or all of a worker's; returns the count."""
    with DBManager() as db:
        result = db.session.execute(
            text(
                "DELETE FROM lane_displacements "
                "WHERE provider_id = :pid AND (CAST(:lane AS text) IS NULL OR lane_id = :lane)"
            ),
            {"pid": provider_id, "lane": lane_id},
        )
        db.session.commit()
        return result.rowcount


def mark_failed(provider_id: int, lane_id: str, error: str, delay_s: float, *, gave_up: bool) -> None:
    """Count a failed attempt; the next is due after ``delay_s``."""
    with DBManager() as db:
        db.session.execute(
            text(
                "UPDATE lane_displacements SET attempts = attempts + 1, last_error = :error, "
                "status = CASE WHEN :gave_up THEN 'failed' ELSE 'pending' END, "
                "next_attempt_at = CASE WHEN :gave_up THEN NULL ELSE now() + make_interval(secs => :delay) END "
                "WHERE provider_id = :pid AND lane_id = :lane"
            ),
            {
                "pid": provider_id,
                "lane": lane_id,
                "error": error[:1000],
                "delay": float(delay_s),
                "gave_up": gave_up,
            },
        )
        db.session.commit()


def mark_notified(provider_id: int, lane_id: str) -> None:
    with DBManager() as db:
        db.session.execute(
            text("UPDATE lane_displacements SET notified_at = now() WHERE provider_id = :pid AND lane_id = :lane"),
            {"pid": provider_id, "lane": lane_id},
        )
        db.session.commit()


def retry(provider_id: int, lane_id: str) -> bool:
    """Make a lane due again with a fresh count; False when it is gone."""
    with DBManager() as db:
        result = db.session.execute(
            text(
                "UPDATE lane_displacements SET status = 'pending', attempts = 0, next_attempt_at = NULL, "
                "notified_at = NULL WHERE provider_id = :pid AND lane_id = :lane"
            ),
            {"pid": provider_id, "lane": lane_id},
        )
        db.session.commit()
        return result.rowcount == 1
