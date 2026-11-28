"""Endpoint capacity shared by sync/async HTTP clients, independent of models.

Only transport attempts occupy capacity (including response consumption). SDK
retry/backoff remains outside it. No content, retry queue or engine patch lives
here. One policy owns one gate; multiple processes still require server-side
capacity protection.
"""
import asyncio, math, threading, time
from collections import deque
from concurrent.futures import Future, TimeoutError as FutureTimeout
from dataclasses import dataclass, field
from uuid import uuid4

import httpx

SINGLE_LLM_REQUEST_TIMEOUT = 600  # OpenAI/LiteLLM per-request timeout floor (seconds)
DEFAULT_CONCURRENCY_LIMIT = 4
DEFAULT_WAIT_TIMEOUT = 240  # Strictly < SINGLE_LLM_REQUEST_TIMEOUT; progress extends stall window


@dataclass(eq=False)
class _Ticket:
    ready: Future = field(default_factory=Future)
    granted: bool = False
    released: bool = False


class EndpointCapacity:
    def __init__(self, endpoint, limit=DEFAULT_CONCURRENCY_LIMIT, wait_timeout=DEFAULT_WAIT_TIMEOUT, *, backend_kind='unknown'):
        if type(limit) is not int or not 1 <= limit <= 256:
            raise ValueError('invalid_generation_capacity')
        if type(wait_timeout) not in (int, float) or not math.isfinite(wait_timeout) or wait_timeout <= 0:
            raise ValueError('invalid_generation_capacity_timeout')
        self.origin = httpx.URL(endpoint).copy_with(path='/', query=None, fragment=None) if endpoint else None
        self.limit, self.wait_timeout = limit, wait_timeout
        self.backend_kind = backend_kind
        self.active = self.peak = 0
        self._lock, self._waiting = threading.Lock(), deque()
        self._progress, self._last_progress = 0, time.monotonic()

    def matches(self, request):
        return request.url.copy_with(path='/', query=None, fragment=None) == self.origin

    def reconfigure(self, endpoint, limit, backend_kind):
        candidate = EndpointCapacity(endpoint, limit, self.wait_timeout, backend_kind=backend_kind)
        with self._lock:
            if self.active or self._waiting:
                raise RuntimeError('generation_capacity_busy')
            self.origin, self.limit, self.backend_kind = candidate.origin, candidate.limit, candidate.backend_kind

    def _reserve(self, request, matching_only):
        with self._lock:
            if matching_only and not self.matches(request):
                return None
            ticket = _Ticket()
            if self.active < self.limit:
                self.active += 1
                self.peak = max(self.peak, self.active)
                ticket.granted = True
                ticket.ready.set_result(None)
            else:
                self._waiting.append(ticket)
        return ticket

    def release(self, ticket, *, succeeded=True):
        with self._lock:
            if ticket.released:
                return
            ticket.released = True
            if not ticket.granted:
                self._waiting.remove(ticket)
                ticket.ready.cancel()
                return
            self.active -= 1
            if succeeded:
                self._progress += 1
                self._last_progress = time.monotonic()
            if self._waiting:
                successor = self._waiting.popleft()
                successor.granted = True
                self.active += 1
                successor.ready.set_result(None)

    def _next_wait(self, seen, deadline):
        now = time.monotonic()
        if deadline > now:
            return seen, deadline, deadline - now
        with self._lock:
            if self._progress != seen:
                nxt = self._last_progress + self.wait_timeout
                return self._progress, nxt, nxt - now
        return seen, 0.0, 0.0

    def _start_wait(self):
        with self._lock:
            return self._progress, time.monotonic() + self.wait_timeout

    async def acquire_async(self, request, *, matching_only=False):
        ticket = self._reserve(request, matching_only)
        if ticket is None or ticket.ready.done():
            return ticket
        wrapped, (seen, deadline) = asyncio.wrap_future(ticket.ready), self._start_wait()
        try:
            while True:
                seen, deadline, rem = self._next_wait(seen, deadline)
                if rem <= 0:
                    raise TimeoutError()
                try:
                    # Shield the cross-thread future: cancellation must relinquish a slot on race.
                    await asyncio.wait_for(asyncio.shield(wrapped), rem)
                    return ticket
                except TimeoutError:
                    if ticket.ready.done():
                        return ticket
                    deadline = 0.0
        except BaseException as error:
            self.release(ticket, succeeded=False)
            if isinstance(error, TimeoutError):
                raise httpx.PoolTimeout('generation_capacity_wait_timeout', request=request) from None
            raise

    def acquire(self, request, *, matching_only=False):
        ticket = self._reserve(request, matching_only)
        if ticket is None or ticket.ready.done():
            return ticket
        seen, deadline = self._start_wait()
        try:
            while True:
                seen, deadline, rem = self._next_wait(seen, deadline)
                if rem <= 0:
                    raise FutureTimeout()
                try:
                    ticket.ready.result(timeout=rem)
                    return ticket
                except FutureTimeout:
                    if ticket.ready.done():
                        return ticket
                    deadline = 0.0
        except BaseException as error:
            self.release(ticket, succeeded=False)
            if isinstance(error, FutureTimeout):
                raise httpx.PoolTimeout('generation_capacity_wait_timeout', request=request) from None
            raise


class _BodyBase:
    def __init__(self, body, gate, ticket, ok_status=True):
        self.body, self.gate, self.ticket, self.ok_status = body, gate, ticket, ok_status
        self.closed = self.failed = self.completed = False

    def _release(self, close_failed=False):
        self.gate.release(self.ticket, succeeded=self.ok_status and self.completed and not self.failed and not close_failed)


class _AsyncBody(_BodyBase, httpx.AsyncByteStream):
    async def __aiter__(self):
        try:
            async for chunk in self.body:
                yield chunk
            self.completed = True
        except BaseException:
            self.failed = True
            raise
        finally:
            await self.aclose()

    async def aclose(self):
        if self.closed:
            return
        self.closed, close_failed = True, False
        try:
            await self.body.aclose()
        except BaseException:
            close_failed = True
            raise
        finally:
            self._release(close_failed)


class _Body(_BodyBase, httpx.SyncByteStream):
    def __iter__(self):
        try:
            yield from self.body
            self.completed = True
        except BaseException:
            self.failed = True
            raise
        finally:
            self.close()

    def close(self):
        if self.closed:
            return
        self.closed, close_failed = True, False
        try:
            self.body.close()
        except BaseException:
            close_failed = True
            raise
        finally:
            self._release(close_failed)


class _TransportBase:
    def __init__(self, gate, transport, request_rewriter):
        self.gate, self.transport, self.request_rewriter = gate, transport, request_rewriter

    def _finish_response(self, response, ticket, body_cls):
        ok = response.status_code < 500
        if response.is_stream_consumed:
            self.gate.release(ticket, succeeded=ok)
        else:
            response.stream = body_cls(response.stream, self.gate, ticket, ok_status=ok)
        return response


class CapacityAsyncTransport(_TransportBase, httpx.AsyncBaseTransport):
    def __init__(self, gate, transport=None, *, request_rewriter=None):
        super().__init__(gate, transport or httpx.AsyncHTTPTransport(), request_rewriter)

    async def handle_async_request(self, request):
        if self.request_rewriter is not None:
            request = self.request_rewriter(request)
        ticket = await self.gate.acquire_async(request, matching_only=True) if self.gate else None
        if ticket is None:
            return await self.transport.handle_async_request(request)
        try:
            request.headers.setdefault('x-memlane-request-id', uuid4().hex)
            return self._finish_response(await self.transport.handle_async_request(request), ticket, _AsyncBody)
        except BaseException:
            self.gate.release(ticket, succeeded=False)
            raise

    async def aclose(self):
        await self.transport.aclose()


class CapacityTransport(_TransportBase, httpx.BaseTransport):
    def __init__(self, gate, transport=None, *, request_rewriter=None):
        super().__init__(gate, transport or httpx.HTTPTransport(), request_rewriter)

    def handle_request(self, request):
        if self.request_rewriter is not None:
            request = self.request_rewriter(request)
        ticket = self.gate.acquire(request, matching_only=True) if self.gate else None
        if ticket is None:
            return self.transport.handle_request(request)
        try:
            request.headers.setdefault('x-memlane-request-id', uuid4().hex)
            return self._finish_response(self.transport.handle_request(request), ticket, _Body)
        except BaseException:
            self.gate.release(ticket, succeeded=False)
            raise

    def close(self):
        self.transport.close()
