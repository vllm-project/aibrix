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
import ipaddress
import threading
from http.server import BaseHTTPRequestHandler, HTTPServer

import httpx
import pytest

from aibrix.openai_frontend.engine.vipe_engine import ViPEEngine
from aibrix.openai_frontend.utils import public_http
from aibrix.openai_frontend.utils.utils import ClientError


@pytest.fixture
def server():
    """A loopback server that records the Host header of each request."""
    hosts = []

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            hosts.append(self.headers["Host"])
            if self.path.startswith("/redirect/"):
                self.send_response(302)
                self.send_header("Location", "http://" + self.path[10:])
                self.end_headers()
                return
            self.send_response(200)
            self.end_headers()
            self.wfile.write(b"video")

        def log_message(self, *args):
            pass

    httpd = HTTPServer(("127.0.0.1", 0), Handler)
    thread = threading.Thread(target=httpd.serve_forever)
    thread.start()
    yield httpd.server_port, hosts
    httpd.shutdown()
    thread.join()
    httpd.server_close()


@pytest.fixture
def fake_public_host(monkeypatch):
    """Treat public.test as public, although it resolves to loopback."""
    resolve = public_http._resolve

    async def fake_resolve(host, port):
        if host == "public.test":
            return [ipaddress.ip_address("127.0.0.1")]
        if host == "private.test":
            return [ipaddress.ip_address("10.0.0.1")]
        return await resolve(host, port)

    monkeypatch.setattr(public_http, "_resolve", fake_resolve)
    monkeypatch.setattr(
        public_http, "_is_public", lambda address: str(address) == "127.0.0.1"
    )


def _download(url, tmp_path, **engine_args):
    target = tmp_path / "input.mp4"
    asyncio.run(ViPEEngine(**engine_args)._download_video(url, target))
    return target.read_bytes()


@pytest.mark.parametrize("host", ["127.0.0.1", "localhost", "[::ffff:127.0.0.1]"])
def test_private_url_is_refused(server, tmp_path, host):
    port, hosts = server
    with pytest.raises(ClientError, match="not a public address"):
        _download(f"http://{host}:{port}/video", tmp_path)
    assert hosts == []


def test_private_url_is_allowed_when_enabled(server, tmp_path):
    port, _ = server
    url = f"http://127.0.0.1:{port}/video"
    assert _download(url, tmp_path, allow_private_video_urls=True) == b"video"


def test_public_redirect_is_followed(server, tmp_path, fake_public_host):
    port, hosts = server
    url = f"http://public.test:{port}/redirect/public.test:{port}/video"
    assert _download(url, tmp_path) == b"video"
    # The server still sees the host name, not the address.
    assert hosts == [f"public.test:{port}"] * 2


def test_redirect_to_private_address_is_refused(server, tmp_path, fake_public_host):
    port, hosts = server
    with pytest.raises(ClientError, match="private.test"):
        _download(f"http://public.test:{port}/redirect/private.test/video", tmp_path)
    assert hosts == [f"public.test:{port}"]


def test_host_with_one_private_address_is_refused(monkeypatch):
    async def resolve(host, port):
        return [ipaddress.ip_address("8.8.8.8"), ipaddress.ip_address("10.0.0.1")]

    monkeypatch.setattr(public_http, "_resolve", resolve)

    async def get():
        async with httpx.AsyncClient(
            transport=public_http.PublicHTTPTransport()
        ) as client:
            await client.get("http://mixed.test/")

    with pytest.raises(ClientError):
        asyncio.run(get())


@pytest.mark.parametrize(
    "address, public",
    [
        ("8.8.8.8", True),
        ("2001:4860:4860::8888", True),
        ("64:ff9b::8.8.8.8", True),
        ("127.0.0.1", False),
        ("10.0.0.1", False),
        ("100.64.0.1", False),
        ("169.254.169.254", False),
        ("224.0.0.1", False),
        ("0.0.0.0", False),
        ("::1", False),
        ("fd00::1", False),
        ("::ffff:10.0.0.1", False),
        ("64:ff9b::169.254.169.254", False),
        ("2002:a00:1::", False),
    ],
)
def test_is_public(address, public):
    assert public_http._is_public(ipaddress.ip_address(address)) is public
