"""SSRF guard for caller-supplied download URLs and service endpoints."""

import ipaddress
import socket
from urllib.parse import urlparse


class BlockedURLError(ValueError):
    """A caller-supplied URL targets a non-public (SSRF-reachable) address."""


_HTTP_SCHEMES = {"http", "https"}


# IPv6 prefixes that carry an embedded IPv4 target whose own is_global tells us
# nothing: the wrapper can be globally assigned while the embedded v4 is
# internal. .ipv4_mapped (::ffff:0:0/96) and .sixtofour (2002::/16) are stdlib
# properties; the NAT64 well-known prefix and the deprecated IPv4-compatible
# range are decoded from the low 32 bits here.
_NAT64_WELL_KNOWN = ipaddress.ip_network("64:ff9b::/96")  # RFC 6052
_IPV4_COMPATIBLE = ipaddress.ip_network("::/96")  # deprecated, RFC 4291


def _embedded_ipv4(addr):
    """Return the IPv4 address embedded in an IPv6 translation/transition
    address, or None if there is none.

    A caller can hide an internal IPv4 target inside an IPv6 wrapper
    (IPv4-mapped, 6to4, NAT64, IPv4-compatible). On a host that performs the
    translation the request reaches that embedded v4, so it -- not the wrapper
    -- is what must be classified.
    """
    if addr.version != 6:
        return None
    if addr.ipv4_mapped is not None:  # ::ffff:0:0/96
        return addr.ipv4_mapped
    if addr.sixtofour is not None:  # 2002::/16
        return addr.sixtofour
    if addr in _NAT64_WELL_KNOWN or addr in _IPV4_COMPATIBLE:
        return ipaddress.ip_address(int(addr) & 0xFFFFFFFF)
    return None


def _addr_blocked(addr):
    # Decode any embedded IPv4 target first: an internal address must not pass
    # just because its IPv6 translation wrapper is itself globally assigned
    # (e.g. the NAT64 well-known prefix 64:ff9b::/96, whose is_global is True on
    # every CPython, encoding 169.254.169.254).
    embedded = _embedded_ipv4(addr)
    if embedded is not None:
        addr = embedded
    # Allow only globally-routable public addresses. is_global rejects loopback,
    # link-local (incl. 169.254.169.254 cloud metadata), private (RFC1918 / IPv6
    # ULA), shared CGNAT (RFC6598 100.64.0.0/10), reserved, multicast and
    # unspecified. is_global does NOT cover every non-public range on older
    # interpreter patch levels (pre CPython gh-113171), which is why the
    # translation prefixes above are decoded explicitly rather than trusted.
    return not addr.is_global


def assert_public_url(url, *, resolver=None):
    """Reject an http(s) URL that is, or resolves to, a non-public address.

    Non-http(s) schemes pass through unchecked: the HTTP downloader only ever
    passes http(s) URLs here, and other schemes are owned by their own
    downloaders. Use :func:`assert_public_endpoint` for caller-supplied service
    endpoints, which may be given without a scheme.
    """
    if resolver is None:
        resolver = socket.getaddrinfo
    parsed = urlparse(url)
    if parsed.scheme not in _HTTP_SCHEMES:
        return
    host = parsed.hostname
    if not host:
        raise BlockedURLError(f"URL has no host: {url!r}")
    try:
        literal = ipaddress.ip_address(host)
    except ValueError:
        literal = None
    if literal is not None:
        if _addr_blocked(literal):
            raise BlockedURLError(f"refusing to fetch non-public address: {host}")
        return
    port = parsed.port or (443 if parsed.scheme == "https" else 80)
    try:
        infos = resolver(host, port, type=socket.SOCK_STREAM)
    except (socket.gaierror, UnicodeError) as e:
        # Fail closed: an unresolvable or malformed host is refused, not fetched.
        raise BlockedURLError(f"cannot resolve host {host!r}: {e}")
    if not infos:
        raise BlockedURLError(f"host {host!r} did not resolve")
    for info in infos:
        ip = info[4][0]
        if _addr_blocked(ipaddress.ip_address(ip)):
            raise BlockedURLError(f"host {host!r} resolves to non-public address {ip}")


def assert_public_endpoint(endpoint, *, resolver=None):
    """Validate a caller-supplied service endpoint (S3 / HF / TOS / Azure).

    An empty or ``None`` endpoint means "no caller override" and is accepted
    (callers only pass a truthy value, but guarding here keeps the function safe
    to call directly). Endpoints are sometimes given without a scheme
    (e.g. ``minio.internal:9000``); a scheme-less value is normalised to
    ``http://`` so its host is still checked, closing the gap where a bare
    ``host:port`` would skip the http(s) scheme gate.
    """
    if not endpoint:
        return
    if "://" not in endpoint:
        endpoint = "http://" + endpoint
    assert_public_url(endpoint, resolver=resolver)


def assert_public_connection_string(conn_str, *, resolver=None):
    """Validate any explicit endpoint embedded in an Azure-style connection string.

    A caller connection string can carry ``BlobEndpoint=http://169.254.169.254/...``
    (or another ``*Endpoint`` key) pointing at an internal host. With no explicit
    endpoint the SDK derives a public ``<account>.blob.core.windows.net`` host from
    the account name, which needs no check.
    """
    if not conn_str:
        return
    for part in conn_str.split(";"):
        key, sep, value = part.partition("=")
        if sep and key.strip().lower().endswith("endpoint") and value.strip():
            assert_public_endpoint(value.strip(), resolver=resolver)
