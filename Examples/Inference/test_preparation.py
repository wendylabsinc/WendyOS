"""Local-only custody, health and blocked-integration behavior checks."""
import hashlib
import json
import os
from pathlib import Path
import socket
import subprocess
import sys
import tempfile
import threading
import unittest
from unittest.mock import patch
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

import custody
import healthcheck
import import_model
import validate


class PreparationTests(unittest.TestCase):
    def test_import_copies_only_verified_file_and_preserves_source_and_partial(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            source = root / "cached.gguf"
            source.write_bytes(b"right")
            pin = {"file": "model.gguf", "bytes": 5, "sha256": hashlib.sha256(b"right").hexdigest()}
            target = import_model.copy_model(source, root / "owned", pin)
            self.assertEqual(target.read_bytes(), b"right")
            self.assertEqual(source.read_bytes(), b"right")
            broken = root / "broken"
            broken.mkdir()
            partial = broken / "model.gguf.importing"
            partial.write_bytes(b"another import")
            with self.assertRaises(FileExistsError):
                import_model.copy_model(source, broken, pin)
            self.assertEqual(partial.read_bytes(), b"another import")
            source.write_bytes(b"wrong")
            with self.assertRaisesRegex(ValueError, "SHA-256 mismatch"):
                import_model.copy_model(source, root / "rejected", pin)
            self.assertFalse((root / "rejected" / "model.gguf").exists())

    def test_empty_or_mismatched_host_shell_receipt_cannot_pass(self):
        for text in ["", "CLI exited zero", json.dumps({"status": "imported_or_verified", "sha256": "wrong"})]:
            with self.subTest(text=text), self.assertRaises(ValueError):
                custody.receipt(text)
        row = {"status": "imported_or_verified", "path": custody.DESTINATION,
               "sha256": custody.PINS["model"]["sha256"], "bytes": custody.PINS["model"]["bytes"]}
        self.assertEqual(custody.receipt(json.dumps(row) + "\r\n"), row)

    def test_host_shell_timeout_retains_partial_output_and_failure_receipt(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            cli = root / "wendy"
            cli.write_text(f"#!{sys.executable}\nimport sys,time\nsys.stdout.buffer.write(b'partial stdout\\r\\n');sys.stdout.flush()\nsys.stderr.buffer.write(b'partial stderr\\n');sys.stderr.flush()\ntime.sleep(5)\n")
            cli.chmod(0o755)
            output = root / "evidence"
            with patch.dict(os.environ, {"PATH": str(root) + os.pathsep + os.environ.get("PATH", "")}):
                code = custody.main(["--live-import", "--clearance-reference", "synthetic local subprocess only",
                                     "--output", str(output)], timeout=0.5)
            self.assertEqual(code, 1)
            self.assertEqual((output / "host-shell.stdout.txt").read_bytes(), b"partial stdout\r\n")
            self.assertEqual((output / "host-shell.stderr.txt").read_bytes(), b"partial stderr\n")
            failure = json.loads((output / "result.json").read_text())
            self.assertEqual(failure["status"], "failed")
            self.assertEqual(failure["remote_outcome"], "unknown")
            self.assertIn("timed out", failure["error"])
            self.assertFalse((output / "receipt.json").exists())

    def test_health_requires_loaded_status_and_matching_model(self):
        state = {"healthy": False, "model": validate.MODEL}

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *args):
                pass

            def do_GET(self):
                if self.path == "/health":
                    body = {"status": "ok" if state["healthy"] else "loading model"}
                    self.send_response(200 if state["healthy"] else 503)
                else:
                    body = {"data": [{"id": state["model"]}]}
                    self.send_response(200)
                self.end_headers()
                self.wfile.write(json.dumps(body).encode())

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        thread = threading.Thread(target=server.serve_forever, daemon=True)
        thread.start()
        base = f"http://127.0.0.1:{server.server_port}"
        try:
            with self.assertRaisesRegex(ValueError, "HTTP 503"):
                healthcheck.check(base, "a" * 32)
            state["healthy"] = True
            self.assertEqual(healthcheck.check(base, "a" * 32)["status"], "ready")
            state["model"] = "different-model"
            with self.assertRaisesRegex(ValueError, "differs"):
                healthcheck.check(base, "a" * 32)
        finally:
            server.shutdown()
            server.server_close()
            thread.join()

    def test_e2e_refuses_before_network_even_with_cloud_boolean(self):
        # The listening endpoint would accept a connection if the suite tried it.
        with socket.socket() as listener, tempfile.TemporaryDirectory() as directory:
            listener.bind(("127.0.0.1", 0))
            listener.listen()
            listener.settimeout(0.2)
            url = f"http://127.0.0.1:{listener.getsockname()[1]}"
            output = Path(directory) / "evidence"
            result = subprocess.run([sys.executable, str(validate.ROOT / "e2e.py"), "--cloud-url", url,
                "--openwebui-url", url, "--pi", "unused", "--output", str(output)],
                env=dict(os.environ, CLOUD_VERIFIED="true"), capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 2, result.stdout + result.stderr)
            report = json.loads((output / "result.json").read_text())
            self.assertEqual(report["checks"], "not run")
            self.assertEqual(set(report["blockers"]), {"WENDY_AUTH_SSO", "WENDY_CLOUD_SERVICE_IDENTITY", "WENDY_CLOUD_ENDPOINT_MTLS"})
            with self.assertRaises(TimeoutError):
                listener.accept()


if __name__ == "__main__":
    unittest.main()
