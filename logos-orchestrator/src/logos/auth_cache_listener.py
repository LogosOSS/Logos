"""Invalidate this worker's authorization data after committed PostgreSQL changes."""

import asyncio
import logging
import selectors
import socket
import threading
import time
from contextlib import asynccontextmanager, closing

import psycopg2
from psycopg2.extensions import POLL_OK, POLL_READ, POLL_WRITE

from logos import refcache
from logos.dbutils.dbmanager import open_notification_connection

logger = logging.getLogger(__name__)


class _Stopping(Exception):
    pass


def _wait(selector, connection, event, timeout=None):
    selector.register(connection, event)
    try:
        ready = selector.select(timeout)
    finally:
        selector.unregister(connection)
    if not ready:
        raise TimeoutError("PostgreSQL listener handshake timed out")
    if any(key.fileobj is not connection for key, _ in ready):
        raise _Stopping()


def _poll_until_ready(selector, connection):
    deadline = time.monotonic() + 5.0
    while (state := connection.poll()) != POLL_OK:
        if state not in (POLL_READ, POLL_WRITE):
            raise psycopg2.OperationalError("Unexpected PostgreSQL polling state")
        event = selectors.EVENT_READ if state == POLL_READ else selectors.EVENT_WRITE
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise TimeoutError("PostgreSQL listener handshake timed out")
        _wait(selector, connection, event, remaining)


def _listen(shutdown):
    with selectors.DefaultSelector() as selector:
        selector.register(shutdown, selectors.EVENT_READ)
        retry = 1
        while True:
            try:
                # Async-mode psycopg2 autocommits LISTEN. Its socket can be
                # interrupted on shutdown even during connection or subscription.
                with closing(open_notification_connection()) as connection:
                    _poll_until_ready(selector, connection)
                    with connection.cursor() as cursor:
                        cursor.execute("LISTEN logos_auth_cache_changed")
                        _poll_until_ready(selector, connection)
                    refcache.invalidate_ref_cache()  # Changes may have committed between subscriptions.
                    retry = 1
                    while True:
                        if connection.notifies:
                            connection.notifies.clear()
                            refcache.invalidate_ref_cache()
                        _wait(selector, connection, selectors.EVENT_READ)
                        connection.poll()
            except _Stopping:
                return
            except (OSError, psycopg2.Error):
                refcache.invalidate_ref_cache()
                logger.warning("Lost auth cache subscription; retrying in %s s", retry)
                if selector.select(retry):
                    return
                retry = min(30, 2 * retry)


@asynccontextmanager
async def listen():
    """Keep one unpooled LISTEN session per serving process while caching is enabled."""
    if refcache.get_ref_cache().ttl_s <= 0:
        yield
        return
    reader, writer = socket.socketpair()
    with reader, writer:
        thread = threading.Thread(target=_listen, args=(reader,), name="auth-cache-listener", daemon=True)
        thread.start()
        try:
            yield
        finally:
            writer.shutdown(socket.SHUT_WR)
            await asyncio.to_thread(thread.join)
