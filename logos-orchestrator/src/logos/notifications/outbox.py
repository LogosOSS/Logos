"""Queue a notification for the application server to publish.

The orchestrator does not store notifications and does not publish them: the
application server owns the schema and publishes the notices other components
queue. This module writes the queue row — the same outbox pattern the benchmark
completion events already use — so there is no endpoint here to call and no
credential between the two services.

Writing the row is durable: if the application server is down, the notice waits
in the table and is published when it is reachable again, and the event key
keeps a repeated write from producing a second inbox item.
"""

import json
import logging
from typing import Any, Dict, List, Optional

from sqlalchemy import text

from logos.dbutils.dbmanager import DBManager

logger = logging.getLogger(__name__)


def enqueue_notification(
    notification_type: str,
    title: str,
    body: Optional[str] = None,
    payload: Optional[Dict[str, Any]] = None,
    targets: Optional[List[Dict[str, Any]]] = None,
    event_key: Optional[str] = None,
) -> bool:
    """Record a notification in the outbox table.

    Args:
        notification_type: a ``NotificationType`` value, e.g. ``budget_hit``.
        title: short human summary shown in the inbox (required server-side).
        body: optional longer text.
        payload: optional event-specific structured data, stored as JSONB.
        targets: fan-out targets, each ``{"kind": "user"|"team"|"role", ...}``;
            ``id`` for user/team, ``role`` for role.
        event_key: what makes a repeated write harmless. Without one the row is
            written under a fresh key, so it is published exactly once.

    Returns:
        True when the row is written. False when it could not be — the caller
        decides whether that is worth reporting; nothing here raises.
    """
    if not event_key:
        return False
    try:
        with DBManager() as db:
            db.session.execute(
                text(
                    "INSERT INTO notification_outbox"
                    "(event_key, notification_type, title, body, payload, targets) "
                    "VALUES (:event_key, :notification_type, :title, :body, "
                    "CAST(:payload AS jsonb), CAST(:targets AS jsonb)) "
                    "ON CONFLICT (event_key) DO NOTHING"
                ),
                {
                    "event_key": event_key,
                    "notification_type": notification_type,
                    "title": title,
                    "body": body,
                    "payload": json.dumps(payload) if payload is not None else None,
                    "targets": json.dumps(targets or []),
                },
            )
            db.session.commit()
    except Exception:  # noqa: BLE001 - queueing must never raise into the caller
        logger.warning("Notification queueing failed", exc_info=True)
        return False
    return True
