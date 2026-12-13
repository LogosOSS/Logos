"""Detach client cancellation from bounded upstream usage collection."""

import asyncio
import datetime
import logging
import os
from collections.abc import Callable
from contextlib import suppress

from starlette.responses import StreamingResponse

logger = logging.getLogger(__name__)
_background_drains: set[asyncio.Task] = set()


_STREAM_END = object()

# Upper bound on pulled-but-undelivered chunks buffered for a slow client. The
# pump decouples arrival capture from client delivery, but an unbounded buffer
# would let a pathologically slow client accumulate the whole provider response
# in memory. Once the buffer is full the pump waits (backpressure) instead of
# growing without limit; normal clients never fill it, so their arrivals stay
# captured off the client's pace.
_STREAM_BUFFER_MAX_CHUNKS = 512

# Attribute the arrival pump attaches to a source exception with the instant
# the failure was observed upstream, so a response stamp can use it without
# waiting for a slow client to drain buffered chunks.
STREAM_FAILURE_AT = "logos_stream_failure_at"


async def chunks_with_arrival(source):
    """Yield chunks with provider arrival times independently of downstream delivery.

    A bounded queue applies backpressure for slow clients. Close this iterator
    on disconnect to cancel the pump and release the upstream. Source errors
    carry the instant the pump observed them, before buffered delivery.
    """
    queue: asyncio.Queue = asyncio.Queue(maxsize=_STREAM_BUFFER_MAX_CHUNKS)

    async def _pump() -> None:
        try:
            async for chunk in source:
                await queue.put((chunk, datetime.datetime.now(datetime.timezone.utc)))
        except asyncio.CancelledError:
            # Client disconnect. The source may be closing already (cancelled
            # __anext__) or still open (the pump was waiting for buffer room),
            # so close it unless a concurrent close is in flight.
            with suppress(RuntimeError):
                await source.aclose()
            raise
        except BaseException as exc:  # noqa: BLE001 - re-raised by the consumer
            # Stamp the failure where it is observed, upstream, not when the
            # (possibly slow) client finishes draining buffered chunks.
            try:
                setattr(exc, STREAM_FAILURE_AT, datetime.datetime.now(datetime.timezone.utc))
            except AttributeError:
                pass  # exception type does not accept attributes
            with suppress(RuntimeError):
                await source.aclose()
            await queue.put(exc)
        await queue.put(_STREAM_END)

    pump = asyncio.get_running_loop().create_task(_pump())
    try:
        while True:
            item = await queue.get()
            if item is _STREAM_END:
                break
            if isinstance(item, BaseException):
                raise item
            yield item
    finally:
        pump.cancel()
        with suppress(asyncio.CancelledError):
            await pump


class UnconsumedStreamCleanup:
    """Release a prefetched iterator and scheduler slot if the body never starts."""

    __slots__ = ("_chunk_iter", "_release")

    def __init__(self, chunk_iter, release) -> None:
        self._chunk_iter = chunk_iter
        self._release = release

    def claim_for_streamer(self) -> None:
        """Transfer cleanup to the generator that started consuming the response."""
        self._chunk_iter = None
        self._release = None

    async def close(self) -> None:
        chunk_iter, release = self._chunk_iter, self._release
        self.claim_for_streamer()
        if chunk_iter is not None:
            with suppress(Exception):
                await chunk_iter.aclose()
        if release is not None:
            with suppress(Exception):
                release()


async def discard_response(response) -> None:
    """Close the unread body, then release any reservation the body never claimed."""
    iterator = getattr(response, "body_iterator", None)
    if iterator is not None:
        with suppress(Exception):
            await iterator.aclose()
    cleanup = getattr(response, "_logos_unconsumed_cleanup", None)
    if cleanup is not None:
        with suppress(Exception):
            await cleanup.close()
        with suppress(Exception):
            response._logos_unconsumed_cleanup = None


class UsageDrainIterator:
    """Keep a started provider iterator alive after its client leaves.

    Only one read is outstanding. Shielding it preserves the upstream's read
    context when ASGI cancels the client task, including between chunks.
    """

    def __init__(self, source, accumulator, timeout=None, claim_prefetched=None):
        self.claim_prefetched = claim_prefetched
        self.source = source
        self.accumulator = accumulator
        self.timeout = float(os.getenv("LOGOS_STREAM_DRAIN_TIMEOUT_SECONDS", "120")) if timeout is None else timeout
        self.pending = None
        self.drain_task = None
        self.finished = False
        self.started = False

    def __aiter__(self):
        return self

    async def __anext__(self):
        if self.finished or self.drain_task is not None:
            raise StopAsyncIteration
        self.started = True
        self.pending = asyncio.create_task(anext(self.source))
        try:
            result = await asyncio.shield(self.pending)
        except asyncio.CancelledError:
            await self.aclose()
            raise
        except BaseException:
            self.finished = True
            self.pending = None
            raise
        self.pending = None
        return result

    async def aclose(self):
        """Release the client immediately; a background task owns finalization."""
        if self.finished or self.drain_task is not None:
            return
        if not self.started and self.claim_prefetched is None:
            self.finished = True
            await self.source.aclose()
            return
        if self.claim_prefetched is not None:
            self.claim_prefetched()
        self.accumulator.client_disconnected = True
        self.drain_task = asyncio.create_task(self._drain())
        _background_drains.add(self.drain_task)
        self.drain_task.add_done_callback(_background_drains.discard)

    async def _drain(self):
        loop = asyncio.get_running_loop()
        deadline = loop.time() + max(0, self.timeout)
        # Mark the deadline before cancellation unwinds the source's billing
        # finally: silence at a timeout does not prove an empty provider response.
        marker = loop.call_at(deadline, setattr, self.accumulator, "drain_timed_out", True)
        try:
            async with asyncio.timeout_at(deadline):
                if self.pending is not None:
                    if (
                        self.accumulator.has_final_usage()
                        or self.accumulator.terminal_event_received
                        or self.accumulator.upstream_error
                    ):
                        self.pending.cancel()
                        with suppress(asyncio.CancelledError, StopAsyncIteration):
                            await self.pending
                    else:
                        await self.pending
                    self.pending = None
                while not (
                    self.accumulator.has_final_usage()
                    or self.accumulator.terminal_event_received
                    or self.accumulator.upstream_error
                ):
                    await anext(self.source)
        except (StopAsyncIteration, TimeoutError):
            pass
        except Exception:
            logger.exception("Upstream usage drain failed")
        finally:
            marker.cancel()
            if self.pending is not None and not self.pending.done():
                self.pending.cancel()
                with suppress(asyncio.CancelledError, Exception):
                    await self.pending
            await self.source.aclose()
            self.finished = True


class UsageDrainResponse(StreamingResponse):
    """Close the client iterator even when ASGI send fails between reads."""

    def __init__(self, *args, on_close: Callable[[], None] | None = None, **kwargs):
        super().__init__(*args, **kwargs)
        self._on_close = on_close

    async def __call__(self, scope, receive, send):
        try:
            await super().__call__(scope, receive, send)
        finally:
            try:
                await self.body_iterator.aclose()
            finally:
                if self._on_close is not None:
                    self._on_close()
