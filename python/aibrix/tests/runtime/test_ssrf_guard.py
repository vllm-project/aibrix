import socket

import pytest

from aibrix.ssrf_guard import (
    BlockedURLError,
    assert_public_connection_string,
    assert_public_endpoint,
    assert_public_url,
)


def _resolver(mapping):
    def resolve(host, port, *args, **kwargs):
        if host not in mapping:
            raise socket.gaierror(f"no record for {host}")
        return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", (mapping[host], port))]

    return resolve


_RESOLVER = _resolver(
    {
        "localhost": "127.0.0.1",
        "metadata.internal": "169.254.169.254",
        "minio.internal": "10.0.0.5",
        "example.com": "93.184.216.34",
        "storage.example.com": "93.184.216.34",
    }
)


@pytest.mark.parametrize(
    "url",
    [
        "http://169.254.169.254/latest/meta-data/",  # cloud metadata
        "http://127.0.0.1:8080/v1/lora_adapter/load",  # loopback
        "http://localhost/",  # resolves to loopback
        "http://10.1.2.3/x",
        "http://192.168.0.5/x",
        "http://172.16.9.9/x",
        "http://100.64.1.1/x",  # CGNAT (RFC 6598), common internal in k8s/cloud
        "http://0.0.0.0/",
        "https://[::1]/",
        "http://[fd00::1]/",
        "http://[::ffff:169.254.169.254]/",  # IPv4-mapped metadata
        "http://[::ffff:10.0.0.1]/",  # IPv4-mapped private
        "http://[64:ff9b::169.254.169.254]/",  # NAT64 well-known -> metadata
        "http://[64:ff9b::10.0.0.1]/",  # NAT64 well-known -> RFC1918
        "http://[2002:a9fe:a9fe::1]/",  # 6to4 -> 169.254.169.254
        "http://[2002:7f00:1::]/",  # 6to4 -> 127.0.0.1 loopback
        "http://[::169.254.169.254]/",  # IPv4-compatible (deprecated) -> metadata
        "http://metadata.internal/",  # resolves to link-local
    ],
)
def test_rejects_non_public_targets(url):
    with pytest.raises(BlockedURLError):
        assert_public_url(url, resolver=_RESOLVER)


@pytest.mark.parametrize(
    "url",
    [
        "http://93.184.216.34/file.bin",
        "https://example.com/model.safetensors",
        "http://[64:ff9b::8.8.8.8]/file.bin",  # NAT64 well-known -> public 8.8.8.8
        "http://[2002:5db8:d822::1]/x",  # 6to4 -> public 93.184.216.34
        "s3://bucket/key",  # non-http scheme: handled by its own downloader
        "hf://org/model",
    ],
)
def test_allows_public_and_non_http(url):
    assert_public_url(url, resolver=_RESOLVER)


@pytest.mark.parametrize(
    "endpoint",
    [
        "169.254.169.254:9000",  # scheme-less host:port must still be checked
        "http://169.254.169.254",
        "10.0.0.5:9000",
        "minio.internal",  # resolves to a private address
        "https://127.0.0.1:443",
    ],
)
def test_endpoint_rejects_non_public(endpoint):
    with pytest.raises(BlockedURLError):
        assert_public_endpoint(endpoint, resolver=_RESOLVER)


@pytest.mark.parametrize(
    "endpoint",
    [
        "93.184.216.34:9000",  # scheme-less public host:port
        "storage.example.com",  # resolves to a public address
        "https://93.184.216.34",
    ],
)
def test_endpoint_allows_public(endpoint):
    assert_public_endpoint(endpoint, resolver=_RESOLVER)


@pytest.mark.parametrize(
    "conn_str",
    [
        "DefaultEndpointsProtocol=http;AccountName=x;AccountKey=k;"
        "BlobEndpoint=http://169.254.169.254/x;",
        "AccountName=x;BlobEndpoint=http://10.0.0.5:9000/x;",
    ],
)
def test_connection_string_rejects_internal_endpoint(conn_str):
    with pytest.raises(BlockedURLError):
        assert_public_connection_string(conn_str, resolver=_RESOLVER)


@pytest.mark.parametrize(
    "conn_str",
    [
        "",  # no connection string
        "DefaultEndpointsProtocol=https;AccountName=x;AccountKey=k;",  # no explicit endpoint
        "AccountName=x;BlobEndpoint=https://93.184.216.34/x;",  # public endpoint
    ],
)
def test_connection_string_allows_absent_or_public_endpoint(conn_str):
    assert_public_connection_string(conn_str, resolver=_RESOLVER)


@pytest.mark.parametrize("endpoint", ["", None])
def test_endpoint_accepts_empty_or_none(endpoint):
    # An empty/None endpoint means "no caller override" — accepted, not an error.
    assert_public_endpoint(endpoint, resolver=_RESOLVER)
