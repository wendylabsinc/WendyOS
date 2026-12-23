"""DNS-SD discovery and bounded HTTP exchange over Wendy Net app networking."""

import fcntl
import ipaddress
import socket
import struct
import threading
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener
import uuid

from .contracts import MAX_DOCUMENT, SCHEMA, canonical, digest, parse_json


SERVICE_TYPE = "_wendy-learning._tcp.local."


def interface_ipv4(interface="eth0"):
    if not interface or len(interface.encode()) > 15:
        raise ValueError("invalid network interface")
    with socket.socket(socket.AF_INET, socket.SOCK_DGRAM) as sock:
        result = fcntl.ioctl(sock.fileno(), 0x8915, struct.pack("256s", interface.encode()))
    return socket.inet_ntoa(result[20:24])


class Announcement:
    def __init__(self, address, port, device):
        from zeroconf import IPVersion, ServiceInfo, Zeroconf
        ipaddress.IPv4Address(address)
        identity = uuid.uuid4().hex[:12]
        self.zc = Zeroconf(interfaces=[address], ip_version=IPVersion.V4Only)
        self.info = ServiceInfo(SERVICE_TYPE, f"Wendy learning {identity}.{SERVICE_TYPE}",
                                addresses=[socket.inet_aton(address)], port=port,
                                properties={"schema": SCHEMA, "device": device},
                                server=f"learning-{identity}.local.")
        try:
            self.zc.register_service(self.info, allow_name_change=True)
        except BaseException:
            self.zc.close()
            raise

    def close(self):
        self.zc.unregister_service(self.info)
        self.zc.close()


def discover(seconds=3., address=None):
    from zeroconf import IPVersion, ServiceBrowser, Zeroconf
    if not .1 <= seconds <= 10.:
        raise ValueError("discovery duration must be 0.1..10 seconds")
    results, lock = {}, threading.Lock()
    class Listener:
        def add_service(self, zc, type_, name):
            self.update_service(zc, type_, name)

        def update_service(self, zc, type_, name):
            info = zc.get_service_info(type_, name, timeout=1000)
            if not info or info.properties.get(b"schema") != SCHEMA.encode():
                return
            addresses = info.parsed_addresses()
            if not addresses:
                return
            with lock:
                # The resolved address/port is projected by Wendy Net. TXT addresses are not used.
                if len(results) < 64 or name in results:
                    results[name] = {"name": name, "url": f"http://{addresses[0]}:{info.port}",
                                     "device_hint": info.properties.get(b"device", b"").decode(errors="replace")[:256],
                                     "verified": False}

        def remove_service(self, zc, type_, name):
            with lock:
                results.pop(name, None)
    zc = Zeroconf(**({"interfaces": [address]} if address else {}), ip_version=IPVersion.V4Only)
    browser = ServiceBrowser(zc, SERVICE_TYPE, Listener())
    try:
        threading.Event().wait(seconds)
        with lock:
            return sorted(results.values(), key=lambda value: value["name"])
    finally:
        browser.cancel()
        zc.close()


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, request, response, code, message, headers, url):
        raise ValueError("learning service redirects are not accepted")


def trainer_selector(device, token, interface="eth0"):
    if not device:
        return None
    if not isinstance(token, str) or len(token) < 32:
        raise ValueError("a configured trainer requires LEARNING_PEER_TOKEN")
    def select():
        matches = [peer for peer in discover(5., interface_ipv4(interface)) if peer["device_hint"] == device]
        if not matches:
            return None  # The local CPU remains available when this configured peer is absent.
        if len(matches) != 1:
            raise ValueError("configured trainer discovery is ambiguous")
        client = Client(matches[0]["url"], token, timeout=15.)
        if client.request("/v1/capabilities")["device"] != device:
            raise ValueError("trainer capability identity differs from its discovery hint")
        return client
    return select


class Client:
    def __init__(self, url, token, timeout=15.):
        parsed = urlsplit(url)
        if (parsed.scheme not in ("http", "https") or not parsed.hostname or parsed.username or parsed.password
                or parsed.path not in ("", "/") or parsed.query or parsed.fragment):
            raise ValueError("learning endpoint must be an explicit HTTP service origin")
        if not isinstance(token, str) or len(token) < 32:
            raise ValueError("learning service token is missing or too short")
        self.url, self.token, self.timeout = url.rstrip("/"), token, timeout
        self.opener = build_opener(ProxyHandler({}), NoRedirect())

    def request(self, path, value=None, *, raw=None, headers=None):
        if not path.startswith("/v1/") and path != "/healthz":
            raise ValueError("unknown learning API prefix")
        body = canonical(value) if value is not None else raw
        if body is not None and len(body) > MAX_DOCUMENT:
            raise ValueError("request exceeds byte budget")
        request = Request(self.url + path, data=body,
                          headers={"Authorization": "Bearer " + self.token, "Content-Type": "application/json", **(headers or {})})
        try:
            with self.opener.open(request, timeout=self.timeout) as response:
                result = response.read(MAX_DOCUMENT + 1)
        except HTTPError as error:
            message = error.read(2048).decode(errors="replace")
            raise ValueError(f"learning service returned HTTP {error.code}: {message}") from None
        return parse_json(result)

    def artifact(self, kind, sha256):
        value = self.request(f"/v1/artifacts/{kind}/{sha256}")
        if digest(value) != sha256:
            raise ValueError("transferred artifact checksum mismatch")
        return value
