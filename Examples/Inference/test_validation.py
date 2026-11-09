"""Local-only checks: real Pi against a synthetic HTTP peer, not model evidence."""
import hashlib
import io
import json
import os
import socket
import socketserver
import subprocess
import sys
from pathlib import Path
import tempfile
import threading
import unittest
import urllib.error

import healthcheck
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import serve
import validate


class ValidationTests(unittest.TestCase):
    def test_sse_rejects_errors_and_truncation(self):
        for raw in (b'data: {"error":{"message":"out of memory"}}\n\n',
                    b'data: {"choices":[]}\n\n', b'data: invalid\n\n', b'not-sse\n\n'):
            with self.subTest(raw=raw), self.assertRaises((ValueError, AssertionError)):
                list(validate.events(io.BytesIO(raw)))
        self.assertEqual(list(validate.events(io.BytesIO(
            b': keepalive\r\ndata: {"choices":\r\ndata: []}\r\n\r\ndata: [DONE]\r\n\r\n'))), [{"choices": []}])

    def test_authenticated_requests_reject_redirects_without_contacting_other_origin(self):
        received = []

        class Destination(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                received.append(self.headers.get("Authorization"))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(b'{"status":"ok"}')

            do_POST = do_GET

        destination = ThreadingHTTPServer(("127.0.0.1", 0), Destination)

        class Redirect(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                self.send_response(self.server.redirect_status)
                self.send_header("Location", f"http://127.0.0.1:{destination.server_port}/stolen")
                self.end_headers()

            do_POST = do_GET

        origin = ThreadingHTTPServer(("127.0.0.1", 0), Redirect)
        threads = [threading.Thread(target=server.serve_forever, daemon=True) for server in (origin, destination)]
        for thread in threads:
            thread.start()
        try:
            with tempfile.TemporaryDirectory() as directory:
                base = f"http://127.0.0.1:{origin.server_port}"
                client = validate.Client(base, "a" * 32, Path(directory))
                for status in [301, 302, 303, 307, 308]:
                    origin.redirect_status = status
                    for body in [None, {"model": validate.MODEL}]:
                        with self.subTest(status=status, method="GET" if body is None else "POST"):
                            with self.assertRaises(urllib.error.HTTPError) as error:
                                client.open("/health", body)
                            self.assertEqual(error.exception.code, status)
                            error.exception.close()
                origin.redirect_status = 302
                with self.assertRaisesRegex(ValueError, "HTTP 302"):
                    healthcheck.check(base, "a" * 32)
                result = subprocess.run([sys.executable, str(validate.ROOT / "validate.py"), "api",
                    "--url", base, "--output", str(Path(directory) / "cli")],
                    env=dict(os.environ, INFERENCE_API_KEY="a" * 32), capture_output=True, text=True, timeout=5)
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                self.assertEqual(json.loads((Path(directory) / "cli/result.json").read_text())["status"], "failed")
                self.assertEqual(received, [])  # No request or key reached the other origin.
        finally:
            for server in (origin, destination):
                server.shutdown()
                server.server_close()
            for thread in threads:
                thread.join()

    def test_corrupt_model_cache_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            path = Path(directory) / "model.gguf"
            path.write_bytes(b"wrong")
            pin = {"file": path.name, "bytes": 5, "sha256": hashlib.sha256(b"right").hexdigest()}
            with self.assertRaisesRegex(ValueError, "SHA-256 mismatch"):
                serve.model(Path(directory), pin)
            path.write_bytes(b"right")
            self.assertEqual(serve.model(Path(directory), pin), path)

    def test_stopped_requires_no_http_listener(self):
        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                self.send_error(503, "Model unavailable")

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        with tempfile.TemporaryDirectory() as directory:
            client = validate.Client(f"http://127.0.0.1:{server.server_port}", "a" * 32, Path(directory))
            try:
                with self.assertRaisesRegex(AssertionError, "HTTP listener"):
                    validate.stopped(client)
            finally:
                server.shutdown()
                server.server_close()
                thread.join()
            validate.stopped(client)

    def test_stopped_rejects_accepting_then_closing_listener(self):
        class CloseRequest(socketserver.BaseRequestHandler):
            def handle(self):
                if self.request.recv(4096):
                    self.request.shutdown(socket.SHUT_RDWR)

        server = socketserver.TCPServer(("127.0.0.1", 0), CloseRequest)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            with tempfile.TemporaryDirectory() as directory:
                client = validate.Client(f"http://127.0.0.1:{server.server_address[1]}", "a" * 32, Path(directory))
                output = Path(directory) / "evidence"
                result = subprocess.run([sys.executable, str(validate.ROOT / "validate.py"), "stopped",
                    "--url", client.base, "--output", str(output)],
                    env=dict(os.environ, INFERENCE_API_KEY="a" * 32), capture_output=True, text=True, timeout=10)
                self.assertEqual(result.returncode, 1, result.stdout + result.stderr)
                evidence = json.loads((output / "result.json").read_text())
                self.assertEqual(evidence["status"], "failed")
                self.assertIn("RemoteDisconnected", evidence["error"])
                with socket.create_connection(server.server_address, timeout=1) as connection:
                    connection.sendall(b"still-listening")
                    self.assertEqual(connection.recv(1), b"")
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

    @unittest.skipUnless(os.environ.get("PILOT_TEST_PI"), "Set PILOT_TEST_PI to pinned Pi executable")
    def test_actual_pi_streaming_and_tool_result_replay(self):
        self.pi_peer("/v1")

    @unittest.skipUnless(os.environ.get("PILOT_TEST_PI"), "Set PILOT_TEST_PI to pinned Pi executable")
    def test_actual_pi_openwebui_api_boundary(self):
        self.pi_peer("/api")

    def pi_peer(self, prefix):
        # Captures real Pi HTTP requests and exercises its SSE/tool parser. The
        # synthetic peer supplies chunks; no quality or GPU claim follows.
        requests = []
        failures = []

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_POST(self):
                try:
                    body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                    requests.append(body)
                    validate.require(self.path == prefix + "/chat/completions", self.path)
                    validate.require(body["stream"] is True, "Pi did not stream")
                    if len(requests) == 1:
                        validate.require([x["function"]["name"] for x in body["tools"]] == ["pilot_inventory"],
                                         "Unexpected tool permissions")
                        chunks = [
                            ({"role": "assistant", "tool_calls": [{"index": 0, "id": "pilot-1", "type": "function",
                              "function": {"name": "pilot_inventory", "arguments": '{"item":'}}]}, None),
                            ({"tool_calls": [{"index": 0, "function": {"arguments": '"widget"}'}}]}, None),
                            ({}, "tool_calls"),
                        ]
                    else:
                        validate.require(len(requests) == 2, "Unexpected extra model roundtrip: " + json.dumps(body["messages"]))
                        result = body["messages"][-1]
                        validate.require(result["role"] == "tool" and result["tool_call_id"] == "pilot-1", "Missing tool result replay")
                        text = result["content"]
                        if isinstance(text, list):
                            text = "".join(c["text"] for c in text)
                        validate.require(json.loads(text)["count"] == 17, "Incorrect actual tool output")
                        chunks = [({"role": "assistant", "content": text[:20]}, None),
                                  ({"content": text[20:]}, None), ({}, "stop")]
                    self.send_response(200)
                    self.send_header("Content-Type", "text/event-stream")
                    self.end_headers()
                    for delta, finish in chunks:
                        row = {"id": "synthetic-pi-parser", "object": "chat.completion.chunk", "created": 1,
                               "model": validate.MODEL, "choices": [{"index": 0, "delta": delta, "finish_reason": finish}]}
                        self.wfile.write(("data: " + json.dumps(row) + "\n\n").encode())
                        self.wfile.flush()
                    self.wfile.write(b"data: [DONE]\n\n")
                except Exception as error:
                    failures.append(str(error))
                    self.send_error(500, str(error))

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        try:
            with tempfile.TemporaryDirectory() as directory:
                client = validate.Client(f"http://127.0.0.1:{server.server_port}", "a" * 32, Path(directory), api_prefix=prefix)
                validate.pi(client, os.environ["PILOT_TEST_PI"])
            self.assertEqual(failures, [])
            self.assertEqual(len(requests), 2)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()


if __name__ == "__main__":
    unittest.main()
