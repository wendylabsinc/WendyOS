"""HTTP file service and clients for the disconnected bridge scenarios."""
import contextlib
import hashlib
import http.client
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import socket
from socketserver import TCPServer
import subprocess
import sys
import time
import uuid


def digest(path):
    return hashlib.sha256(path.read_bytes()).hexdigest()


def serve(directory, address):
    directory.mkdir(mode=0o700)  # Exclusive lifetime for the file and request journal.
    payload = directory / "payload.bin"
    payload.write_bytes(os.urandom(65537))

    class Server(HTTPServer):
        def server_bind(self):
            TCPServer.server_bind(self)
            self.server_name, self.server_port = self.server_address

    class Handler(BaseHTTPRequestHandler):
        def do_GET(self):
            if self.path != "/payload.bin":
                self.send_error(404)
                return
            nonce = str(uuid.UUID(self.headers["X-Nonce"]))
            body = payload.read_bytes()
            with (directory / "requests.jsonl").open("a") as log:
                print(json.dumps(dict(nonce=nonce, peer=self.client_address[0],
                                      bytes=len(body), sha256=hashlib.sha256(body).hexdigest())), file=log)
            self.send_response(200)
            self.send_header("Content-Length", str(len(body)))
            self.send_header("X-Nonce", nonce)
            self.end_headers()
            self.wfile.write(body)

    with Server((address, 8080), Handler) as server:
        (directory / "pid").write_text(str(os.getpid()))
        server.serve_forever()


def verify_download(path, status, echoed, nonce, expected):
    if (status, echoed, path.stat().st_size, digest(path)) != (200, nonce, 65537, expected):
        raise RuntimeError("HTTP status, nonce, length or file digest mismatch")


def fetch(address, port, nonce, expected, local):
    with contextlib.closing(http.client.HTTPConnection(address, port, timeout=4)) as conn:
        conn.connect()
        source, destination = conn.sock.getsockname()[0], conn.sock.getpeername()[0]
        if (source, destination) != (local, address):
            raise RuntimeError(f"unexpected HTTP path {source} -> {destination}")
        conn.request("GET", "/payload.bin", headers={"X-Nonce": nonce})
        response = conn.getresponse()
        path = Path("/tmp") / ("download-" + str(uuid.UUID(nonce)))
        with path.open("xb") as file:
            body = response.read(65538)
            file.write(body)
        try:
            verify_download(path, response.status, response.getheader("X-Nonce"), nonce, expected)
        finally:
            path.unlink()
        print(json.dumps(dict(nonce=nonce, source=source, destination=destination, bytes=len(body), sha256=expected)))


@contextlib.contextmanager
def publish(name):
    with subprocess.Popen(["avahi-publish-service", name, "_http._tcp", "8080", "id=" + name]) as publisher:
        try:
            yield publisher
        finally:
            publisher.terminate()
            try:
                publisher.wait(timeout=3)
            except subprocess.TimeoutExpired:
                publisher.kill()
                publisher.wait(timeout=3)


def browse_rows(listing, target, witness, ip):
    resolved = {}
    for line in listing.splitlines():
        fields = line.split(";", 9)
        if fields[:3] != ["=", "eth0", "IPv4"] or len(fields) < 4 or fields[3] not in (target, witness):
            continue
        name = fields[3]
        if (len(fields) != 10 or fields[4:6] != ["_http._tcp", "local"] or fields[7:9] != [ip, "8080"]
                or fields[9] != '"id=' + name + '"'):
            raise RuntimeError("unexpected resolved service: " + line)
        resolved[name] = (fields[7], int(fields[8]))
    # An unresolved sighting of the withdrawn service is still a sighting.
    target_seen = any(len(f) >= 5 and f[0] in ("+", "=") and f[3] == target
                      for f in (line.split(";") for line in listing.splitlines()))
    return resolved, target_seen


def resolve(target, witness, ip, withdrawn):
    deadline = time.monotonic() + 16
    while time.monotonic() < deadline:
        listing = subprocess.check_output(["avahi-browse", "-prkt", "_http._tcp"], text=True, timeout=6)
        resolved, target_seen = browse_rows(listing, target, witness, ip)
        if witness in resolved and (not target_seen if withdrawn else target in resolved):
            print(listing, flush=True)
            return resolved
        time.sleep(0.15)
    raise RuntimeError(f"Avahi service inventory did not converge (withdrawn={withdrawn}): {listing}")


def avahi(ip, nonce, expected):
    if os.environ.get("DBUS_SYSTEM_BUS_ADDRESS") != "unix:path=/var/run/dbus/system_bus_socket":
        raise RuntimeError("app has no product-assigned private Avahi bus")
    target, witness = "file-" + nonce, "live-" + nonce
    with publish(witness) as control:
        with publish(target) as service:
            addr, port = resolve(target, witness, ip, False)[target]
            if service.poll() is not None or control.poll() is not None:
                raise RuntimeError("publisher exited before retrieval")
            fetch(addr, port, nonce, expected, ip)
        resolve(target, witness, ip, True)
        if control.poll() is not None:
            raise RuntimeError("control registration exited during withdrawal")
        # Withdrawal removed only the registration. The same HTTP process still serves.
        fetch(addr, port, str(uuid.uuid5(uuid.UUID(nonce), "after withdrawal")), expected, ip)


if __name__ == "__main__":
    action, *args = sys.argv[1:]
    if action == "serve":
        serve(Path(args[0]), args[1])
    elif action == "fetch":
        address, port, nonce, expected, local = args
        fetch(address, int(port), nonce, expected, local)
    elif action == "avahi":
        avahi(*args)
    else:
        raise ValueError(action)
