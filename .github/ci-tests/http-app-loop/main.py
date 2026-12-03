"""Small real service for the command-reference app lifecycle specs."""
import base64
import json
import os
import sys
import uuid
from pathlib import Path
from http.server import BaseHTTPRequestHandler, HTTPServer

INSTANCE = str(uuid.uuid4())
VERSION = os.environ.get("E2E_HTTP_VERSION", "1.0.0")
REQUESTS = 0
# Fixed slots only. A second consumer reaches the same files at a different mount.
RECORDS = {
    "/record": ("/data", "e2e-record"),
    "/reply": ("/data", "e2e-reply"),
    "/shared/record": ("/mnt/shared", "e2e-record"),
    "/shared/reply": ("/mnt/shared", "e2e-reply"),
}


class Handler(BaseHTTPRequestHandler):
    def record(self, *, write=False):
        # This endpoint exists only on the fixture's declared mount. Never take
        # a filename from a request or fall back to the container filesystem.
        slot = RECORDS.get(self.path)
        if slot is None or not any(
            line.split()[4] == slot[0] for line in Path("/proc/self/mountinfo").read_text().splitlines()
        ):
            self.send_error(404)
            return
        mount, filename = slot
        path = Path(f"{mount}/{filename}")
        if write:
            if self.headers.get("If-Match") != INSTANCE:
                self.send_error(412)
                return
            length = self.headers.get("Content-Length", "")
            if not (length.isascii() and length.isdigit() and len(length) <= 3 and 1 <= int(length) <= 256):
                self.send_error(400)
                return
            self.connection.settimeout(2)
            data = self.rfile.read(int(length))
            if len(data) != int(length):
                self.send_error(400)
                return
            try:
                with path.open("xb") as record:
                    record.write(data)
            except FileExistsError:
                self.send_error(409)
                return
        try:
            with path.open("rb") as record:
                raw = record.read(257)
        except FileNotFoundError:
            raw = None
        if raw is not None and len(raw) > 256:
            self.send_error(500)
            return
        self.json_response({
            "app": os.environ["WENDY_APP_ID"], "instance": INSTANCE, "version": VERSION,
            "present": raw is not None,
            "bytes": base64.b64encode(raw).decode("ascii") if raw is not None else None,
        })

    def do_PUT(self):
        self.record(write=True)

    def do_GET(self):
        global REQUESTS
        if self.path.startswith("/challenge/"):
            nonce = self.path.removeprefix("/challenge/")
            # A bounded, canonical UUID prevents arbitrary reflection/log injection.
            try:
                valid = str(uuid.UUID(nonce)) == nonce
            except ValueError:
                valid = False
            if not valid:
                self.send_error(400)
                return
            REQUESTS += 1
            self.json_response({
                "app": os.environ["WENDY_APP_ID"], "instance": INSTANCE,
                "version": VERSION, "requests": REQUESTS, "nonce": nonce,
                "source": "http-app-loop/challenge-v1",
            })
            return
        if self.path in RECORDS:
            self.record()
            return
        if self.path not in ("/ready", "/burst"):
            self.send_error(404)
            return
        REQUESTS += 1
        identity = (f"app={os.environ['WENDY_APP_ID']} instance={INSTANCE} "
                    f"version={VERSION} request={REQUESTS}")
        print(f"INFO e2e stdout {identity}", flush=True)
        print(f"ERROR e2e stderr {identity}", file=sys.stderr, flush=True)
        burst_bytes = 0
        if self.path == "/burst":
            # Bounded output exceeds a normal Linux pipe's capacity. Respond
            # only after both streams have accepted every byte.
            chunk = "x" * 32767 + "\n"
            for _ in range(64):
                sys.stdout.write(chunk)
                sys.stdout.flush()
                sys.stderr.write(chunk)
                sys.stderr.flush()
                burst_bytes += len(chunk)
        self.json_response({
            "app": os.environ["WENDY_APP_ID"],
            "instance": INSTANCE,
            "version": VERSION,
            "requests": REQUESTS,
            "burstBytesPerStream": burst_bytes,
        })

    def json_response(self, value):
        body = json.dumps(value).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *_):
        # Only the deliberate request markers enter the app's stderr stream.
        pass


server = HTTPServer(("0.0.0.0", int(os.environ["E2E_HTTP_PORT"])), Handler)
print(f"serving {os.environ['WENDY_APP_ID']} instance={INSTANCE}", flush=True)
server.serve_forever()
