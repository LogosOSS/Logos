"""Notifications the orchestrator asks the application server to publish.

The orchestrator does not own the notification store and does not publish
notifications: the application server does, from the ``notification_outbox``
rows written here. There is no endpoint to call and no credential to hold.
"""

from .outbox import enqueue_notification

__all__ = [
    "enqueue_notification",
]
