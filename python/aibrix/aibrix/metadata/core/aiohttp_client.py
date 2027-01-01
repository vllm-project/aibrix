# Copyright 2026 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
# 	http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.
from __future__ import annotations

import asyncio
import contextlib
import json
import ssl
from dataclasses import dataclass, field
from typing import Any, AsyncIterator, Mapping, Optional

import aiohttp
import httpx

from aibrix.metadata.core.http_client import HTTPClient

_DEFAULT_KEEPALIVE_TIMEOUT = 3.0


def _to_aiohttp_timeout(timeout: Any) -> Optional[aiohttp.ClientTimeout]:
    if timeout is None:
        return None
    if isinstance(timeout, aiohttp.ClientTimeout):
        return timeout
    if isinstance(timeout, tuple):
        timeout = httpx.Timeout(timeout)
    if isinstance(timeout, httpx.Timeout):
        # httpx separates pool-wait (pool), TCP connect (connect), and socket
        # read (read). aiohttp's `connect` covers pool-wait + connect,
        # `sock_connect` covers TCP handshake, and `sock_read` covers per-read.
        # Leave `total=None` so a long read timeout is not cut short by a
        # default 5-minute total timeout.
        pool_wait = timeout.pool
        sock_connect = timeout.connect
        connect_budget: Optional[float]
        if pool_wait is not None and sock_connect is not None:
            connect_budget = pool_wait + sock_connect
        else:
            connect_budget = pool_wait if pool_wait is not None else sock_connect
        return aiohttp.ClientTimeout(
            total=None,
            connect=connect_budget,
            sock_connect=sock_connect,
            sock_read=timeout.read,
        )
    if isinstance(timeout, (int, float)):
        return aiohttp.ClientTimeout(total=float(timeout))
    return None


def _is_task_being_cancelled() -> bool:
    task = asyncio.current_task()
    if task is None:
        return False
    cancelling = getattr(task, "cancelling", None)
    return bool(cancelling is not None and cancelling() > 0)


def _translate_exception(exc: BaseException, url: str) -> httpx.HTTPError:
    if isinstance(
        exc, (asyncio.TimeoutError, TimeoutError, aiohttp.ServerTimeoutError)
    ):
        return httpx.ReadTimeout(f"Request timed out for {url}: {exc!r}")
    if isinstance(exc, aiohttp.ClientConnectorError):
        return httpx.ConnectError(f"Connection failed for {url}: {exc!r}")
    if isinstance(exc, aiohttp.ServerDisconnectedError):
        return httpx.RemoteProtocolError(f"Server disconnected for {url}: {exc!r}")
    return httpx.TransportError(f"Transport error for {url}: {exc!r}")


@dataclass(slots=True)
class _AiohttpResponse:
    """Lightweight httpx.Response-compatible view over a buffered aiohttp reply."""

    status_code: int
    content: bytes
    headers: Mapping[str, str]
    _method: str
    _url: str
    _encoding: str = "utf-8"
    _text: Optional[str] = field(default=None, repr=False)

    @property
    def text(self) -> str:
        if self._text is None:
            self._text = self.content.decode(self._encoding, errors="replace")
        return self._text

    def json(self) -> Any:
        return json.loads(self.content)

    def raise_for_status(self) -> None:
        if self.status_code >= 400:
            request = httpx.Request(self._method, self._url)
            response = httpx.Response(
                self.status_code,
                content=self.content,
                headers=dict(self.headers),
                request=request,
            )
            raise httpx.HTTPStatusError(
                f"Client/server error '{self.status_code}' for url '{self._url}'",
                request=request,
                response=response,
            )


class _AiohttpStreamResponse:
    """Streaming adapter over aiohttp.ClientResponse matching httpx stream API."""

    def __init__(self, resp: aiohttp.ClientResponse, method: str, url: str) -> None:
        self._resp = resp
        self._method = method
        self._url = url
        self.status_code = resp.status
        self.headers = resp.headers

    async def aread(self) -> bytes:
        return await self._resp.read()

    async def aiter_bytes(self, chunk_size: int = 8192) -> AsyncIterator[bytes]:
        async for chunk in self._resp.content.iter_chunked(chunk_size):
            yield chunk

    async def aiter_lines(self) -> AsyncIterator[str]:
        encoding = self._resp.charset or "utf-8"
        async for raw_line in self._resp.content:
            yield raw_line.decode(encoding, errors="replace").rstrip("\r\n")

    def raise_for_status(self) -> None:
        if self.status_code >= 400:
            request = httpx.Request(self._method, self._url)
            response = httpx.Response(
                self.status_code,
                headers=dict(self.headers),
                request=request,
            )
            raise httpx.HTTPStatusError(
                f"Client/server error '{self.status_code}' for url '{self._url}'",
                request=request,
                response=response,
            )


class AIOHTTPClientWrapper(HTTPClient):
    async_client: Optional[aiohttp.ClientSession] = None
    client_label = "aiohttp-client"
    instantiated_log_message = "aiohttp.ClientSession instantiated."
    closed_log_message = "aiohttp.ClientSession closed"

    def __init__(self, **client_kwargs: Any) -> None:
        self._aiohttp_limit_per_host: Optional[int] = client_kwargs.get(
            "aiohttp_limit_per_host", client_kwargs.get("limit_per_host")
        )
        self._limits: Optional[httpx.Limits] = client_kwargs.get("limits")
        self._default_timeout = _to_aiohttp_timeout(client_kwargs.get("timeout"))
        self._verify: Any = client_kwargs.get("verify")
        self._base_url: Optional[str] = client_kwargs.get("base_url")
        self._headers: Optional[Mapping[str, str]] = client_kwargs.get("headers")
        super().__init__(**client_kwargs)

    @property
    def is_closed(self) -> bool:
        return self.async_client.closed if self.async_client is not None else True

    def _create_async_client(self) -> aiohttp.ClientSession:
        limit = 0
        keepalive_timeout = _DEFAULT_KEEPALIVE_TIMEOUT
        if self._limits is not None:
            if self._limits.max_connections is not None:
                limit = self._limits.max_connections
            if self._limits.keepalive_expiry is not None:
                keepalive_timeout = float(self._limits.keepalive_expiry)

        limit_per_host = (
            self._aiohttp_limit_per_host
            if self._aiohttp_limit_per_host is not None
            else 0
        )
        connector_kwargs: dict[str, Any] = {
            "limit": limit,
            "limit_per_host": limit_per_host,
            "keepalive_timeout": keepalive_timeout,
            "enable_cleanup_closed": True,
        }
        if self._verify is False:
            connector_kwargs["ssl"] = False
        elif isinstance(self._verify, str):
            connector_kwargs["ssl"] = ssl.create_default_context(cafile=self._verify)
        elif isinstance(self._verify, ssl.SSLContext):
            connector_kwargs["ssl"] = self._verify

        connector = aiohttp.TCPConnector(**connector_kwargs)
        session_kwargs: dict[str, Any] = {
            "connector": connector,
            "auto_decompress": True,
        }
        if self._default_timeout is not None:
            session_kwargs["timeout"] = self._default_timeout
        if self._base_url is not None:
            session_kwargs["base_url"] = self._base_url
        if self._headers is not None:
            session_kwargs["headers"] = self._headers
        return aiohttp.ClientSession(**session_kwargs)

    async def _close_async_client(self) -> None:
        assert self.async_client is not None
        await self.async_client.close()

    def _prepare_request_kwargs(self, kwargs: dict[str, Any]) -> dict[str, Any]:
        req_kwargs = dict(kwargs)
        if "timeout" in req_kwargs:
            converted = _to_aiohttp_timeout(req_kwargs["timeout"])
            if converted is None:
                req_kwargs.pop("timeout")
            else:
                req_kwargs["timeout"] = converted
        # httpx accepts `content=` for raw bytes/str; aiohttp calls it `data=`.
        if "content" in req_kwargs and "data" not in req_kwargs:
            req_kwargs["data"] = req_kwargs.pop("content")
        # httpx accepts `follow_redirects=`; aiohttp calls it `allow_redirects=`.
        if "follow_redirects" in req_kwargs and "allow_redirects" not in req_kwargs:
            req_kwargs["allow_redirects"] = req_kwargs.pop("follow_redirects")
        return req_kwargs

    async def _request(
        self,
        method: str,
        url: str,
        **kwargs: Any,
    ) -> Any:
        assert self.async_client is not None
        req_kwargs = self._prepare_request_kwargs(kwargs)
        try:
            async with self.async_client.request(method, url, **req_kwargs) as resp:
                body = await resp.read()
                encoding = resp.charset or "utf-8"
                return _AiohttpResponse(
                    status_code=resp.status,
                    content=body,
                    headers=resp.headers,
                    _method=method,
                    _url=str(resp.url),
                    _encoding=encoding,
                )
        except asyncio.CancelledError as exc:
            # aiohttp.BaseConnector.close() cancels every waiter Future queued
            # behind `limit` / `limit_per_host`, raising CancelledError even
            # though the calling task was not cancelled. Translate that into a
            # retryable TransportError so upper dispatch layers don't mistake
            # client retirement for job cancellation.
            if (self._stopped or self.is_closed) and not _is_task_being_cancelled():
                raise httpx.TransportError(
                    f"HTTP client closed while requesting {url}"
                ) from exc
            raise
        except (aiohttp.ClientError, asyncio.TimeoutError, TimeoutError) as exc:
            raise _translate_exception(exc, url) from exc

    @contextlib.asynccontextmanager
    async def _stream(
        self,
        method: str,
        url: str,
        **kwargs: Any,
    ):
        assert self.async_client is not None
        req_kwargs = self._prepare_request_kwargs(kwargs)
        try:
            async with self.async_client.request(method, url, **req_kwargs) as resp:
                yield _AiohttpStreamResponse(resp, method=method, url=str(resp.url))
        except asyncio.CancelledError as exc:
            if (self._stopped or self.is_closed) and not _is_task_being_cancelled():
                raise httpx.TransportError(
                    f"HTTP client closed while streaming {url}"
                ) from exc
            raise
        except (aiohttp.ClientError, asyncio.TimeoutError, TimeoutError) as exc:
            raise _translate_exception(exc, url) from exc
