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

"""HTTP transport for URLs that come from a client request."""

import asyncio
import ipaddress
import socket
from typing import List, Union

import httpx

from aibrix.openai_frontend.utils.utils import ClientError

_IPAddress = Union[ipaddress.IPv4Address, ipaddress.IPv6Address]

# IPv6 ranges that carry an IPv4 address in their low 32 bits.
_IPV4_IN_IPV6 = (
    ipaddress.ip_network("64:ff9b::/96"),
    ipaddress.ip_network("::/96"),
)


def _is_public(address: _IPAddress) -> bool:
    if isinstance(address, ipaddress.IPv6Address):
        embedded = address.ipv4_mapped or address.sixtofour
        if embedded is None and any(address in net for net in _IPV4_IN_IPV6):
            embedded = ipaddress.IPv4Address(int(address) & 0xFFFFFFFF)
        if embedded is not None:
            address = embedded
    return address.is_global and not address.is_multicast


async def _resolve(host: str, port: int) -> List[_IPAddress]:
    infos = await asyncio.get_running_loop().getaddrinfo(
        host, port, type=socket.SOCK_STREAM
    )
    return [ipaddress.ip_address(info[4][0]) for info in infos]


class PublicHTTPTransport(httpx.AsyncHTTPTransport):
    """Connects to public addresses only.

    httpx calls the transport for every redirect, so each hop is checked. The
    request goes to the address that was checked, so a DNS answer that changes
    afterwards has no effect. Proxy environment variables are not used, because
    a proxy would resolve the host itself.
    """

    def __init__(self) -> None:
        # Connections are pooled by address. Reusing one for another host name
        # would skip that host's certificate check.
        super().__init__(limits=httpx.Limits(max_keepalive_connections=0))

    async def handle_async_request(self, request: httpx.Request) -> httpx.Response:
        host = request.url.host
        port = request.url.port or (443 if request.url.scheme == "https" else 80)
        try:
            addresses = await _resolve(host, port)
        except (OSError, UnicodeError) as e:
            raise httpx.ConnectError(f"cannot resolve {host}", request=request) from e
        if not addresses or not all(_is_public(address) for address in addresses):
            raise ClientError(f"URL host {host!r} is not a public address")

        for i, address in enumerate(addresses):
            pinned = httpx.Request(
                request.method,
                request.url.copy_with(host=str(address)),
                headers=request.headers,
                stream=request.stream,
                extensions={**request.extensions, "sni_hostname": host},
            )
            try:
                return await super().handle_async_request(pinned)
            except (httpx.ConnectError, httpx.ConnectTimeout):
                if i == len(addresses) - 1:
                    raise
        raise AssertionError("unreachable")
