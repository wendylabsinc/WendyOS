"""Publish the entity's MuJoCo inputs to its apps and the Agent's OTLP receiver."""

import hashlib
import http.client
import json
import struct
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

INPUTS = Path("/run/wendy-sim")
MEDIA_TYPES = {"/observation.json": "application/json", "/frame.jpg": "image/jpeg"}


class InputHandler(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path not in MEDIA_TYPES:
            self.send_error(404)
            return
        # A host rename can reach the Docker bind mount in the middle of
        # a read. The receipt written by the publisher identifies the frame.
        for _ in range(10):
            try:
                raw = (INPUTS / "observation.json").read_bytes()
                observation = json.loads(raw)
                if self.path == "/observation.json":
                    value = raw
                    break
                value = (INPUTS / "frame.jpg").read_bytes()
                if hashlib.sha256(value).hexdigest() == observation.get("frame_sha256"):
                    break
            except (FileNotFoundError, ValueError):
                pass
            time.sleep(.005)
        else:
            self.send_error(503, "Waiting for a complete scene observation")
            return
        self.send_response(200)
        self.send_header("Content-Type", MEDIA_TYPES[self.path])
        self.send_header("Content-Length", str(len(value)))
        self.send_header("Cache-Control", "no-store")
        self.end_headers()
        self.wfile.write(value)


def varint(number):
    value = bytearray()
    while number >= 128:
        value.append(128 | (number & 127))
        number >>= 7
    value.append(number)
    return bytes(value)


def field(number, data):
    return varint((number << 3) | 2) + varint(len(data)) + data


def forward(previous):
    try:
        raw = (INPUTS / "observation.json").read_bytes()
    except FileNotFoundError:
        return previous
    current = hashlib.sha256(raw).hexdigest()
    if current == previous:
        return previous
    # Keep simulation time in the observation. OTLP event time is UTC Unix time.
    body = json.dumps(json.loads(raw), separators=(",", ":"), allow_nan=False).encode()
    attribute = field(1, b"service.name") + field(2, field(1, b"mujoco-scene"))
    resource = field(1, field(1, attribute))
    # OTLP LogRecord time_unix_nano (fixed64), INFO severity (9), text and body.
    record = b"\x09" + struct.pack("<Q", time.time_ns()) + b"\x10\x09" + field(3, b"INFO") + field(5, field(1, body))
    payload = field(1, resource + field(2, field(2, record)))
    conn = http.client.HTTPConnection("127.0.0.1", 4318, timeout=2)
    try:
        conn.request("POST", "/v1/logs", payload, {"Content-Type": "application/x-protobuf"})
        response = conn.getresponse()
        if response.status != 200 or response.read(128):
            raise RuntimeError(f"Wendy Agent OTLP receiver rejected the observation (HTTP {response.status})")
    finally:
        conn.close()
    return current


if __name__ == "__main__":
    if sys.argv[1:] == ["--serve-inputs"]:
        with ThreadingHTTPServer(("127.0.0.1", 18080), InputHandler) as server:
            server.serve_forever()
    elif len(sys.argv) == 1:
        # The management listener and telemetry receiver start independently.
        for attempt in range(10):
            try:
                print(forward(""))
                break
            except OSError:
                if attempt == 9:
                    raise
                time.sleep(.2)
    else:
        previous = sys.argv[1]
        while True:
            try:
                previous = forward(previous)
            except (OSError, http.client.HTTPException, RuntimeError, ValueError):
                pass  # Retry the latest complete observation on the next poll.
            time.sleep(.2)
