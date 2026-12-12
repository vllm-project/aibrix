# Copyright 2024 The Aibrix Team.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import httpx
import pytest

from aibrix.batch.client.channel import HttpChannel, create_batch_runtime_http_client
from aibrix.batch.client.sources.kubernetes import InClusterEndpointSource
from aibrix.batch.client.sources.static import (
    GatewayEndpointSource,
    StaticEndpointSource,
)


def _limits(client) -> httpx.Limits:
    return client._client_kwargs["limits"]


def test_batch_runtime_client_keeps_its_default_pool():
    """The shared factory default is unchanged; sources opt out explicitly."""
    client = create_batch_runtime_http_client("test-channel")

    assert _limits(client).max_connections == 100


def test_http_channel_keeps_its_default_pool():
    channel = HttpChannel("http://127.0.0.1:1", timeout=1.0)

    assert _limits(channel._ensure_client()).max_connections == 100


def test_http_channel_honours_an_explicit_uncapped_pool():
    channel = HttpChannel("http://127.0.0.1:1", timeout=1.0, max_connections=None)

    assert _limits(channel._ensure_client()).max_connections is None


def test_uncapped_pool_does_not_keep_the_small_keepalive_pool():
    """A 20-connection keep-alive pool under an uncapped pool churns connections."""
    channel = HttpChannel("http://127.0.0.1:1", timeout=1.0, max_connections=None)

    assert _limits(channel._ensure_client()).max_keepalive_connections is None


def test_capped_pool_keeps_its_keepalive_default():
    channel = HttpChannel("http://127.0.0.1:1", timeout=1.0)

    assert _limits(channel._ensure_client()).max_keepalive_connections == 20


def test_explicit_keepalive_limit_is_honoured():
    channel = HttpChannel(
        "http://127.0.0.1:1",
        timeout=1.0,
        max_connections=None,
        max_keepalive_connections=64,
    )

    assert _limits(channel._ensure_client()).max_keepalive_connections == 64


@pytest.mark.asyncio
async def test_static_endpoint_source_is_not_capped():
    source = StaticEndpointSource("http://engine:8000")

    channels = await source.channels()
    limits = _limits(channels[0]._ensure_client())
    assert limits.max_connections is None
    assert limits.max_keepalive_connections is None


@pytest.mark.asyncio
async def test_gateway_endpoint_source_is_not_capped():
    source = GatewayEndpointSource("http://gateway:8000")

    channels = await source.channels()
    assert _limits(channels[0]._ensure_client()).max_connections is None


@pytest.mark.asyncio
async def test_in_cluster_endpoint_source_is_not_capped():
    source = InClusterEndpointSource(["http://svc:8000"])

    channels = await source.channels()
    assert _limits(channels[0]._ensure_client()).max_connections is None
