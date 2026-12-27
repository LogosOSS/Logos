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
    """Journaled lanes, with whether their next attempt is due by the database clock."""
    with DBManager() as db:
        result = db.session.execute(
            text(
                "SELECT d.*, "
                "COALESCE(d.next_attempt_at <= now(), true) AS due "
                "FROM lane_displacements d "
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


def forget_model(model_name: str) -> list[tuple[int, str]]:
    """Drop every journaled lane of a model that left the catalog; returns the (worker, lane) pairs."""
    with DBManager() as db:
        result = db.session.execute(
            text(
                "DELETE FROM lane_displacements WHERE model_name = :model OR lane_config->>'model' = :model "
                "RETURNING provider_id, lane_id"
            ),
            {"model": model_name},
        )
        gone = [(int(row.provider_id), str(row.lane_id)) for row in result]
        db.session.commit()
        return gone


def mark_failed(provider_id: int, lane_id: str, delay_s: float) -> None:
    """Count a failed attempt; the next is due after ``delay_s``."""
    with DBManager() as db:
        db.session.execute(
            text(
                "UPDATE lane_displacements SET attempts = attempts + 1, "
                "next_attempt_at = now() + make_interval(secs => :delay) "
                "WHERE provider_id = :pid AND lane_id = :lane"
            ),
            {
                "pid": provider_id,
                "lane": lane_id,
                "delay": float(delay_s),
            },
        )
        db.session.commit()
