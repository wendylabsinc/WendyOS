"""Carry the simulated Go2 app's Ollama chat requests to the host's loopback."""

import base64
import hashlib
import json
import select
import subprocess
import sys
from contextlib import contextmanager, suppress
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from threading import Thread
from urllib.error import HTTPError
from urllib.request import Request, urlopen

MAX_REQUEST = 2 * 1024 * 1024
CHAT = "http://127.0.0.1:11434/api/chat"


class GuestChat(BaseHTTPRequestHandler):
    def do_POST(self):
        if self.path != "/api/chat":
            return self.send_error(404)
        length = self.headers.get("Content-Length", "")
        if not length.isdigit() or not 0 < int(length) <= MAX_REQUEST:
            return self.send_error(413)
        try:
            payload = json.loads(self.rfile.read(int(length)))
            print(json.dumps(payload, allow_nan=False), flush=True)
            status, body = json.loads(sys.stdin.buffer.readline())
        except (OSError, ValueError) as exc:
            return self.send_error(502, type(exc).__name__)
        body = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, *args):
        pass


def forward(request, model):
    if request["model"] != model or request.get("stream") is not False:
        raise ValueError("expected a non-streaming request for the trial model")
    images = [image for message in request["messages"] for image in message.get("images", [])]
    if len(images) > 1:
        raise ValueError("expected at most one camera image per call")
    digest = hashlib.sha256(base64.b64decode(images[0], validate=True)).hexdigest() if images else None
    chat = Request(CHAT, data=json.dumps(request).encode(), headers={"Content-Type": "application/json"})
    try:
        with urlopen(chat, timeout=90) as response:
            result = json.load(response)
    except HTTPError as exc:
        detail = exc.read(2048).decode(errors="replace")
        raise RuntimeError(f"Ollama {model} returned HTTP {exc.code}: {detail}") from exc
    return result, digest


@contextmanager
def host_ollama(node, model):
    # Docker exec IO crosses the isolated scene network on Linux and macOS.
    # The listener is exclusive to this node. The host only forwards /api/chat.
    calls = []
    with subprocess.Popen(["docker", "exec", "-i", node, "python3", "-u", "-c",
                           Path(__file__).read_text()], stdin=subprocess.PIPE, stdout=subprocess.PIPE) as proc:
        def serve():
            for line in proc.stdout:
                try:
                    reply, digest = forward(json.loads(line), model)
                    calls.append({"frame_sha256": digest, "model": reply.get("model"),
                                  "done": reply.get("done"), "content": reply.get("message", {}).get("content")})
                    wire = [200, reply]
                except Exception as exc:
                    calls.append({"error": str(exc)})
                    wire = [502, {"error": str(exc)}]
                try:
                    proc.stdin.write(json.dumps(wire).encode() + b"\n")
                    proc.stdin.flush()
                except (OSError, ValueError):
                    return

        worker = Thread(target=serve, daemon=True)
        try:
            readable, _, _ = select.select([proc.stdout], [], [], 10)
            if not readable or proc.stdout.readline() != b"ready\n":
                raise RuntimeError("the Go2 Ollama listener did not start")
            worker.start()
            yield calls
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                proc.kill()
            if worker.is_alive():
                worker.join(timeout=2)
            # A lost guest can leave buffered response bytes in the exec pipe.
            # Closing it must preserve the error that interrupted the trial.
            with suppress(BrokenPipeError):
                proc.stdin.close()


if __name__ == "__main__":
    with HTTPServer(("127.0.0.1", 11434), GuestChat) as server:
        print("ready", flush=True)
        server.serve_forever()
