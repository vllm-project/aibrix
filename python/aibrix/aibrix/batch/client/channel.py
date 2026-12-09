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
"""Transport: how a single request goes out over one reachable channel.

A ``Channel`` is the leaf I/O unit. It knows nothing about endpoint selection,
concurrency, retry, or batching -- those live in the dispatch engine. The only
variation here is the wire protocol (plain HTTP vs. echo/dry-run).
"""

from __future__ import annotations

import asyncio
from dataclasses import dataclass
from typing import Any, Dict, Optional, Protocol, runtime_checkable
from urllib.parse import urljoin

import httpx

from aibrix.batch.client.errors import InferenceError, InferenceErrorCode
from aibrix.logger import init_logger
from aibrix.metadata.core.http_client import HTTPClient
from aibrix.metadata.core.json_profiler import JsonProfiler

logger = init_logger(__name__)

Response = Dict[str, Any]
_MAX_ERROR_BODY_CHARS = 4096
JSON_PROFILER = JsonProfiler(purpose="batch_json")

# Idle connections must be discarded before the server's own keep-alive timeout,
# not at the same moment. httpx defaults to 5s and so does uvicorn: under
# sustained load the client periodically reuses a connection the server is
# closing in the same instant, which surfaces as RemoteProtocolError("Server
# disconnected without sending a response."). Expiring earlier keeps the
# decision on the client side, where a closed connection costs nothing.
_KEEPALIVE_EXPIRY_SECONDS = 3.0

# The configured request timeout means "how long the model may take to answer",
# so it belongs on read alone. Passed as a scalar it also covers connecting,
# sending and waiting for a free pool slot -- turning a refused connection or a
# saturated pool into an hour of silence indistinguishable from a slow request.
_CONNECT_TIMEOUT_SECONDS = 10.0
_WRITE_TIMEOUT_SECONDS = 60.0
_POOL_TIMEOUT_SECONDS = 30.0
_MAX_KEEPALIVE_CONNECTIONS = 20

# Default connection pool for a batch runtime channel. Sources that can carry
# more in-flight requests than this pass max_connections=None instead: dispatch
# concurrency already bounds them, and a fixed pool only turns the extra
# concurrency into PoolTimeouts.
_DEFAULT_MAX_CONNECTIONS = 100


def _build_timeout(read_timeout: float) -> httpx.Timeout:
    return httpx.Timeout(
        connect=_CONNECT_TIMEOUT_SECONDS,
        read=read_timeout,
        write=_WRITE_TIMEOUT_SECONDS,
        pool=_POOL_TIMEOUT_SECONDS,
    )


@dataclass(slots=True)
class InferenceRequest:
    """One inference call.

    ``path`` is the engine route (e.g. ``/v1/chat/completions``); ``payload`` is
    the request body. ``ref`` is an opaque caller handle (e.g. a batch request
    id) echoed back via ``on_result`` so the caller can correlate outcomes.
    """

    path: str
    payload: Dict[str, Any]
    ref: Any = None
    # HTTP read timeout in seconds for this call; None keeps the channel's own.
    # Channels that do not make HTTP calls ignore it.
    read_timeout: Optional[float] = None


@runtime_checkable
class Channel(Protocol):
    """One reachable destination able to serve a request."""

    @property
    def id(self) -> str: ...

    async def send(self, request: InferenceRequest) -> Response: ...

    async def aclose(self) -> None: ...


class HttpChannel:
    """POST over HTTP to a fixed base_url."""

    def __init__(
        self,
        base_url: str,
        *,
        timeout: float = 30.0,
        client: Optional[HTTPClient] = None,
        max_connections: Optional[int] = _DEFAULT_MAX_CONNECTIONS,
        max_keepalive_connections: Optional[int] = None,
    ) -> None:
        self._base_url = base_url
        self._timeout = timeout
        self._timeout_config = _build_timeout(timeout)
        self._client = client
        self._owns_client = client is None
        self._max_connections = max_connections
        self._max_keepalive_connections = max_keepalive_connections

    @property
    def id(self) -> str:
        return self._base_url

    async def send(self, request: InferenceRequest) -> Response:
        client = self._ensure_client()
        url = urljoin(self._base_url, request.path)
        logger.debug(
            "requesting inference", url=url, model=request.payload.get("model")
        )  # type: ignore[call-arg]
        try:
            timeout_config = (
                self._timeout_config
                if request.read_timeout is None
                else _build_timeout(request.read_timeout)
            )
            post_kwargs = {
                "json": request.payload,
                "timeout": timeout_config,
                "telemetry_call_site": "batch.client.channel.HttpChannel.send",
            }
            response = await client.post(url, **post_kwargs)  # type: ignore[arg-type]
        except httpx.TimeoutException as ex:
            # repr, not str: httpx timeout exceptions often stringify to an
            # empty message, which would leave the log with a bare URL.
            raise InferenceError(
                InferenceErrorCode.TRANSPORT_ERROR,
                f"{self._base_url}: {ex!r}",
                retryable=True,
            ) from ex
        except httpx.TransportError as ex:
            detail = f"{ex!r}" + (
                f" (caused by {ex.__cause__!r})" if ex.__cause__ else ""
            )
            raise InferenceError(
                InferenceErrorCode.TRANSPORT_ERROR,
                f"{self._base_url}: {detail}",
                retryable=True,
            ) from ex

        if response.status_code >= 400:
            body = _response_body(response)
            raise InferenceError(
                InferenceErrorCode.HTTP_ERROR,
                f"{self._base_url}: HTTP {response.status_code}",
                status_code=response.status_code,
                response_body=body,
                retryable=_is_retryable_status(response.status_code),
            )

        try:
            return JSON_PROFILER.profile(
                "batch.runtime.response_json",
                response.json,
            )
        except ValueError as ex:
            raise InferenceError(
                InferenceErrorCode.RESPONSE_ERROR,
                f"{self._base_url}: invalid JSON response",
                status_code=response.status_code,
                response_body=_truncate_text(response.text),
                retryable=False,
            ) from ex

    def _ensure_client(self) -> HTTPClient:
        if self._client is None:
            self._client = create_batch_runtime_http_client(
                f"http-channel-{self._base_url}",
                max_connections=self._max_connections,
                max_keepalive_connections=self._max_keepalive_connections,
            )
        return self._client

    async def aclose(self) -> None:
        if self._owns_client and self._client is not None:
            await self._client.aclose()
            self._client = None


def create_batch_runtime_http_client(
    client_id: str,
    *,
    max_connections: Optional[int] = _DEFAULT_MAX_CONNECTIONS,
    max_keepalive_connections: Optional[int] = None,
    limit_per_host: int = 100,
) -> HTTPClient:
    # An uncapped pool with a small keep-alive pool churns connections: past 20
    # idle keep-alives every released connection is closed and reopened, which
    # is the cost an uncapped source was trying to avoid. Keep the old 20 only
    # while the connection pool itself is capped.
    if max_keepalive_connections is None and max_connections is not None:
        max_keepalive_connections = _MAX_KEEPALIVE_CONNECTIONS
    return HTTPClient(
        client_id=client_id,
        purpose="batch_runtime_http",
        aiohttp_limit_per_host=limit_per_host,
        limits=httpx.Limits(
            max_connections=max_connections,
            max_keepalive_connections=max_keepalive_connections,
            keepalive_expiry=_KEEPALIVE_EXPIRY_SECONDS,
        ),
    )


class EchoChannel:
    """Returns the request payload verbatim. For --dry-run only; no real engine.

    Models the case where the actual send happens elsewhere (e.g. a sidecar) and
    this process must not hit a backend.
    """

    def __init__(self, *, delay: float = 0.0, id: str = "echo") -> None:
        self._delay = delay
        self._id = id

    @property
    def id(self) -> str:
        return self._id

    async def send(self, request: InferenceRequest) -> Response:
        if self._delay:
            await asyncio.sleep(self._delay)
        return request.payload

    async def aclose(self) -> None:
        return None


def _is_retryable_status(status_code: int) -> bool:
    return status_code in {408, 429, 500, 502, 503, 504}


def _response_body(response: httpx.Response) -> Any:
    text = _truncate_text(response.text)
    if text != response.text:
        return text
    try:
        return response.json()
    except ValueError:
        return text


def _truncate_text(text: str) -> str:
    if len(text) <= _MAX_ERROR_BODY_CHARS:
        return text
    return text[:_MAX_ERROR_BODY_CHARS] + "...<truncated>"
