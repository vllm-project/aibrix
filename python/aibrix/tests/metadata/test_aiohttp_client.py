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
import asyncio
import json

import httpx
import pytest
from aiohttp import web

from aibrix import envs
from aibrix.batch.client.channel import (
    HttpChannel,
    InferenceRequest,
    create_batch_runtime_http_client,
)
from aibrix.batch.client.errors import InferenceError, InferenceErrorCode
from aibrix.metadata.core import HTTPClient
from aibrix.metadata.core.aiohttp_client import AIOHTTPClientWrapper


async def _start_test_server(handler):
    app = web.Application()
    app.router.add_post("/v1/chat/completions", handler)
    app.router.add_get("/healthz", handler)
    runner = web.AppRunner(app, access_log=None)
    await runner.setup()
    site = web.TCPSite(runner, "127.0.0.1", 0)
    await site.start()
    port = site._server.sockets[0].getsockname()[1]
    return runner, f"http://127.0.0.1:{port}"


def test_http_client_factory_can_select_aiohttp_backend(monkeypatch):
    monkeypatch.setattr(envs, "BATCH_RUNTIME_HTTP_CLIENT", "aiohttp_client")

    wrapper = HTTPClient(client_id="test-aiohttp-backend")

    assert type(wrapper) is AIOHTTPClientWrapper
    assert wrapper.client_label == "aiohttp-client"


@pytest.mark.asyncio
async def test_aiohttp_wrapper_post_json_and_telemetry():
    async def handle(request):
        body = await request.json()
        return web.json_response({"echo": body["model"]})

    runner, base_url = await _start_test_server(handle)
    wrapper = AIOHTTPClientWrapper(
        client_id="test-aiohttp-telemetry",
        telemetry_enabled=True,
        telemetry_interval_seconds=0,
        aiohttp_limit_per_host=16,
        limits=httpx.Limits(max_connections=32, keepalive_expiry=3.0),
    )
    try:
        resp = await wrapper.post(
            f"{base_url}/v1/chat/completions",
            json={"model": "qwen3-8b"},
            timeout=httpx.Timeout(connect=5.0, read=10.0, write=10.0, pool=5.0),
            telemetry_call_site="tests.metadata.test_aiohttp_client.post",
        )
        assert resp.status_code == 200
        assert resp.json() == {"echo": "qwen3-8b"}
        assert json.loads(resp.text) == {"echo": "qwen3-8b"}
        assert wrapper._telemetry_stats.started == 1
        assert wrapper._telemetry_stats.completed == 1
        assert wrapper._telemetry_stats.failed == 0
        assert wrapper._telemetry_stats.inflight == 0
        assert wrapper.async_client is not None
        connector = wrapper.async_client.connector
        assert connector is not None
        assert connector.limit == 32
        assert connector.limit_per_host == 16
    finally:
        await wrapper.stop()
        await runner.cleanup()


@pytest.mark.asyncio
async def test_aiohttp_wrapper_maps_timeout_and_http_error_for_http_channel(
    monkeypatch,
):
    monkeypatch.setattr(envs, "BATCH_RUNTIME_HTTP_CLIENT", "aiohttp_client")

    async def handle(request):
        body = await request.json()
        if body.get("mode") == "slow":
            await asyncio.sleep(0.3)
            return web.json_response({"ok": True})
        if body.get("mode") == "error":
            return web.json_response({"error": "overloaded"}, status=503)
        return web.json_response({"id": "cmpl-1"})

    runner, base_url = await _start_test_server(handle)
    client = create_batch_runtime_http_client("test-channel-aiohttp")
    assert type(client) is AIOHTTPClientWrapper
    channel = HttpChannel(base_url, timeout=5.0, client=client)
    try:
        # 1. Success path
        res = await channel.send(
            InferenceRequest(path="/v1/chat/completions", payload={"mode": "ok"})
        )
        assert res == {"id": "cmpl-1"}

        # 2. Timeout maps to retryable TRANSPORT_ERROR (httpx.TimeoutException)
        with pytest.raises(InferenceError) as timeout_exc:
            await channel.send(
                InferenceRequest(
                    path="/v1/chat/completions",
                    payload={"mode": "slow"},
                    read_timeout=0.05,
                )
            )
        assert timeout_exc.value.code == InferenceErrorCode.TRANSPORT_ERROR
        assert timeout_exc.value.retryable is True

        # 3. 503 maps to retryable HTTP_ERROR with parsed body
        with pytest.raises(InferenceError) as http_exc:
            await channel.send(
                InferenceRequest(path="/v1/chat/completions", payload={"mode": "error"})
            )
        assert http_exc.value.code == InferenceErrorCode.HTTP_ERROR
        assert http_exc.value.status_code == 503
        assert http_exc.value.retryable is True
        assert http_exc.value.response_body == {"error": "overloaded"}
    finally:
        await client.aclose()
        await runner.cleanup()


@pytest.mark.asyncio
async def test_aiohttp_wrapper_raise_for_status_raises_httpx_http_status_error():
    async def handle(_request):
        return web.json_response({"error": "not found"}, status=404)

    runner, base_url = await _start_test_server(handle)
    wrapper = AIOHTTPClientWrapper(client_id="test-aiohttp-404")
    try:
        resp = await wrapper.get(f"{base_url}/healthz")
        assert resp.status_code == 404
        with pytest.raises(httpx.HTTPStatusError) as exc:
            resp.raise_for_status()
        assert exc.value.response.status_code == 404
    finally:
        await wrapper.stop()
        await runner.cleanup()


@pytest.mark.asyncio
async def test_aiohttp_wrapper_close_translates_waiter_cancellation_to_transport_error():
    gate = asyncio.Event()
    entered = asyncio.Event()

    async def handle(_request):
        entered.set()
        await gate.wait()
        return web.json_response({"ok": True})

    runner, base_url = await _start_test_server(handle)
    wrapper = AIOHTTPClientWrapper(
        client_id="test-aiohttp-close-waiter",
        aiohttp_limit_per_host=1,
        timeout=httpx.Timeout(1.0),
    )
    try:
        t1 = asyncio.create_task(wrapper.get(f"{base_url}/healthz"))
        await asyncio.wait_for(entered.wait(), timeout=2.0)
        # Second request queues in aiohttp TCPConnector._waiters behind limit_per_host=1.
        t2 = asyncio.create_task(wrapper.get(f"{base_url}/healthz"))
        await asyncio.sleep(0.05)

        # Closing the wrapper cancels connector waiters; it must become a
        # retryable httpx.TransportError, never leak asyncio.CancelledError.
        await wrapper.stop()
        with pytest.raises(httpx.TransportError):
            await t2
        gate.set()
        with pytest.raises(httpx.HTTPError):
            await t1
    finally:
        gate.set()
        await wrapper.stop()
        await runner.cleanup()


@pytest.mark.asyncio
async def test_aiohttp_wrapper_preserves_caller_task_cancellation():
    entered = asyncio.Event()
    gate = asyncio.Event()

    async def handle(_request):
        entered.set()
        await gate.wait()
        return web.json_response({"ok": True})

    runner, base_url = await _start_test_server(handle)
    wrapper = AIOHTTPClientWrapper(
        client_id="test-aiohttp-task-cancel",
        timeout=httpx.Timeout(5.0),
    )
    try:
        task = asyncio.create_task(wrapper.get(f"{base_url}/healthz"))
        await asyncio.wait_for(entered.wait(), timeout=2.0)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
    finally:
        gate.set()
        await wrapper.stop()
        await runner.cleanup()


def test_to_aiohttp_timeout_supports_tuple():
    from aibrix.metadata.core.aiohttp_client import _to_aiohttp_timeout

    two_tuple = _to_aiohttp_timeout((5.0, 10.0))
    assert two_tuple is not None
    assert two_tuple.sock_connect == 5.0
    assert two_tuple.sock_read == 10.0
    assert two_tuple.total is None

    four_tuple = _to_aiohttp_timeout((5.0, 10.0, 3.0, 2.0))
    assert four_tuple is not None
    assert four_tuple.sock_connect == 5.0
    assert four_tuple.connect == 7.0
    assert four_tuple.sock_read == 10.0


@pytest.mark.asyncio
async def test_aiohttp_wrapper_limit_per_host_and_ssl_verify(monkeypatch):
    import ssl

    wrapper = AIOHTTPClientWrapper(
        client_id="test-aiohttp-limit-fallback",
        limit_per_host=12,
    )
    wrapper.start()
    try:
        assert wrapper.async_client is not None
        connector = wrapper.async_client.connector
        assert connector is not None
        assert connector.limit_per_host == 12
    finally:
        await wrapper.stop()

    custom_ctx = ssl.create_default_context()
    wrapper_ctx = AIOHTTPClientWrapper(
        client_id="test-aiohttp-ssl-ctx",
        verify=custom_ctx,
    )
    wrapper_ctx.start()
    try:
        assert wrapper_ctx.async_client is not None
        connector = wrapper_ctx.async_client.connector
        assert connector is not None
        assert getattr(connector, "_ssl", None) is custom_ctx
    finally:
        await wrapper_ctx.stop()

    sentinel_ctx = ssl.create_default_context()
    captured_cafile: list[str] = []

    def fake_create_default_context(*, cafile=None, **kwargs):
        captured_cafile.append(cafile)
        return sentinel_ctx

    monkeypatch.setattr(ssl, "create_default_context", fake_create_default_context)
    wrapper_path = AIOHTTPClientWrapper(
        client_id="test-aiohttp-ssl-path",
        verify="/etc/ssl/custom-ca.pem",
    )
    wrapper_path.start()
    try:
        assert captured_cafile == ["/etc/ssl/custom-ca.pem"]
        assert wrapper_path.async_client is not None
        connector = wrapper_path.async_client.connector
        assert connector is not None
        assert getattr(connector, "_ssl", None) is sentinel_ctx
    finally:
        await wrapper_path.stop()
