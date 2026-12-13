import asyncio
import queue
import socket
import threading
from unittest.mock import MagicMock, Mock

import pytest

from logos import auth_cache_listener as listener
from logos import refcache


class NotificationConnection:
    def __init__(self):
        self.socket, self.peer = socket.socketpair()
        self.socket.setblocking(False)
        self.notifies = []
        self.cursor = MagicMock()

    def fileno(self):
        return self.socket.fileno()

    def poll(self):
        try:
            data = self.socket.recv(4096)
        except BlockingIOError:
            return listener.POLL_OK
        if not data:
            raise ConnectionError("disconnected")
        self.notifies.append("")
        return listener.POLL_OK

    def close(self):
        self.socket.close()
        self.peer.close()


async def test_auth_listener_flushes_on_subscription_commit_disconnect_and_reconnect(monkeypatch):
    first, second = NotificationConnection(), NotificationConnection()
    reconnect = threading.Event()
    sessions = iter([first, second])

    def open_session():
        session = next(sessions)
        if session is second:
            assert reconnect.wait(5)
        return session

    connect = Mock(side_effect=open_session)
    monkeypatch.setattr(listener, "open_notification_connection", connect)
    monkeypatch.setattr(refcache, "_cache", refcache.RefCache(ttl_s=60))
    snapshots = queue.Queue()
    invalidate = refcache.invalidate_ref_cache

    def observe():
        invalidate()
        snapshots.put(refcache.get_ref_cache())

    monkeypatch.setattr(refcache, "invalidate_ref_cache", observe)
    entries = [("api_key", "fingerprint"), ("deployments", 5), ("team", 7)]

    def warm():
        current = refcache.get_ref_cache()
        for key in entries:
            current.set(key, "old")
        return current

    async def flushed(old):
        new = await asyncio.to_thread(snapshots.get, True, 5)
        assert new is not old
        assert all(new.get(key) is refcache._MISSING for key in entries)
        return new

    initial = warm()
    async with listener.listen():
        await flushed(initial)
        first.cursor.return_value.__enter__.return_value.execute.assert_called_once_with(
            "LISTEN logos_auth_cache_changed"
        )
        current = warm()
        first.peer.sendall(b"notify")
        await flushed(current)
        current = warm()
        first.peer.close()
        await flushed(current)
        current = warm()
        reconnect.set()
        await flushed(current)
        second.cursor.return_value.__enter__.return_value.execute.assert_called_once_with(
            "LISTEN logos_auth_cache_changed"
        )
        current = warm()
        second.peer.sendall(b"notify")
        await flushed(current)
    assert connect.call_count == 2
    assert first.fileno() == second.fileno() == -1


async def test_disabled_cache_never_connects(monkeypatch):
    connect = Mock()
    monkeypatch.setattr(listener, "open_notification_connection", connect)
    monkeypatch.setattr(refcache, "_cache", refcache.RefCache(ttl_s=0))
    async with listener.listen():
        pass
    connect.assert_not_called()


async def test_shutdown_interrupts_a_stalled_database_handshake(monkeypatch):
    connection = NotificationConnection()
    waiting = threading.Event()

    def incomplete():
        waiting.set()
        return listener.POLL_READ

    monkeypatch.setattr(connection, "poll", incomplete)
    monkeypatch.setattr(listener, "open_notification_connection", lambda: connection)
    async with listener.listen():
        assert await asyncio.to_thread(waiting.wait, 5)
    assert connection.fileno() == -1
    connection.cursor.assert_not_called()


def test_unreachable_database_handshake_times_out_and_releases_descriptor():
    selector = Mock()
    selector.select.return_value = []
    connection = Mock()
    connection.poll.return_value = listener.POLL_WRITE
    with pytest.raises(TimeoutError):
        listener._poll_until_ready(selector, connection)
    selector.register.assert_called_once_with(connection, listener.selectors.EVENT_WRITE)
    selector.unregister.assert_called_once_with(connection)
