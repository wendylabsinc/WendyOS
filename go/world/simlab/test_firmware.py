"""Lifecycle contracts use generated controller programs, not vendor firmware."""
import hashlib
import json
from pathlib import Path
import sys
import subprocess
import tempfile
import unittest
from urllib.request import urlopen

import firmware


class FirmwareTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.root = Path(self.tmp.name)
        self.lab = firmware.Lab(self.root / "lab")

    def model(self, kind, version):
        return {"schema": firmware.SCHEMA, "device_kind": kind, "version": version,
                "backend": "model", "reason": "Vendor firmware is not executable in this test",
                "capabilities": ["camera"]}

    def process(self, version, code=None):
        source = self.root / f"controller-{version}.py"
        source.write_text(code or f"print('ready build={version}', flush=True)\n")
        return {"schema": firmware.SCHEMA, "device_kind": "go2", "version": version,
                "backend": "process", "files": {"controller": {
                    "path": str(source), "sha256": hashlib.sha256(source.read_bytes()).hexdigest()}},
                "boot": {"argv": [sys.executable, "{controller}"],
                         "ready_text": f"ready build={version}", "timeout_seconds": 2}}

    def test_each_device_updates_and_rolls_back_without_firmware_execution_claim(self):
        for kind in ("go2", "ip-camera", "esp32-sensorlink"):
            with self.subTest(kind=kind):
                a = self.lab.update(kind, self.model(kind, "1"))
                self.assertEqual(a["active"]["version"], "1")
                self.assertEqual(a["last_attempt"]["evidence"], "modeled")
                b = self.lab.update(kind, self.model(kind, "2"))
                self.assertEqual(b["active"]["version"], "2")
                self.assertEqual(b["previous"]["version"], "1")
                restarted = firmware.Lab(self.root / "lab")
                self.assertEqual(restarted.status(kind)["active"]["version"], "2")
                self.assertEqual(restarted.rollback(kind)["active"]["version"], "1")
                self.assertEqual(restarted.status(kind)["generation"], 3)

    def test_supplied_build_changes_executed_behavior_and_rollback_owns_copy(self):
        first = self.process("1")
        self.lab.update("robot", first)
        Path(first["files"]["controller"]["path"]).unlink()
        self.lab.update("robot", self.process("2"))
        with self.lab.boot("robot") as session:
            self.assertIn("ready build=2", session.log.read_text())
            self.assertEqual(session.evidence, "supplied-build")
        state = self.lab.rollback("robot")
        self.assertEqual(state["active"]["version"], "1")
        self.assertEqual(state["last_attempt"]["evidence"], "supplied-build")
        with self.lab.boot("robot") as session:
            self.assertIn("ready build=1", session.log.read_text())

    def test_failure_never_promotes_candidate_or_silently_uses_model(self):
        self.lab.update("robot", self.process("1"))
        for fault in ("interrupted-transfer", "failed-boot"):
            with self.subTest(fault=fault):
                with self.assertRaises(firmware.UpdateError):
                    self.lab.update("robot", self.process("2"), fault=fault)
                state = self.lab.status("robot")
                self.assertEqual(state["active"]["version"], "1")
                self.assertEqual(state["generation"], 1)
                self.assertEqual(state["last_attempt"]["status"], "failed")
        for code in ("raise SystemExit(7)", "print('not ready')", "import time; time.sleep(10)"):
            with self.subTest(code=code):
                bad = self.process("broken", code)
                bad["boot"]["timeout_seconds"] = .1
                with self.assertRaises(firmware.UpdateError):
                    self.lab.update("robot", bad)
                self.assertEqual(self.lab.status("robot")["active"]["version"], "1")
                self.assertEqual(self.lab.status("robot")["last_attempt"]["evidence"], "supplied-build")

    def test_digest_and_device_kind_are_checked_before_boot(self):
        self.lab.update("camera", self.model("ip-camera", "1"))
        with self.assertRaises(firmware.UpdateError):
            self.lab.update("camera", self.process("2"))
        image = self.process("3")
        Path(image["files"]["controller"]["path"]).write_text("raise Exception('must not execute')")
        with self.assertRaises(firmware.UpdateError):
            self.lab.update("robot", image)
        self.assertIsNone(self.lab.status("robot")["active"])

    def test_running_build_is_reaped_and_immutable_artifacts_survive_flash_writes(self):
        build = self.process("1", "from pathlib import Path\nimport time\n"
                             "Path(__file__).write_text('changed flash')\n"
                             "print('ready build=1', flush=True)\ntime.sleep(20)\n")
        state = self.lab.update("robot", build)
        with self.lab.boot("robot") as session:
            process = session.process
            self.assertIsNone(process.poll())
            with self.assertRaises(firmware.UpdateError):
                self.lab.update("robot", self.process("2"))
        self.assertIsNotNone(process.poll())
        # A second boot must copy verified build inputs, not the modified run copy.
        with self.lab.boot("robot") as session:
            self.assertIn("ready build=1", session.log.read_text())
        self.assertEqual(state["active"]["version"], "1")

    def test_same_version_with_new_bytes_is_a_distinct_build(self):
        self.lab.update("robot", self.process("1"))
        changed = self.process("1", "print('ready build=1'); print('new controller')")
        state = self.lab.update("robot", changed)
        self.assertNotEqual(state["active"]["build_id"], state["previous"]["build_id"])

    def test_live_protocol_changes_after_update_for_each_device(self):
        # A supplied program exposes a new capability only in build 2. The test
        # reads its live output rather than trusting manifest declarations.
        code = '''import json, os
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
class Handler(BaseHTTPRequestHandler):
    def do_GET(self):
        version = os.environ['WENDY_SIM_BUILD_VERSION']
        value = dict(version=version, boot=os.environ['WENDY_SIM_BOOT_ID'],
                     capabilities=['observe', 'depth'] if version == '2' else ['observe'])
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps(value).encode())
server = HTTPServer(('127.0.0.1', 0), Handler)
Path('endpoint').write_text('http://127.0.0.1:' + str(server.server_port))
print('ready build=' + os.environ['WENDY_SIM_BUILD_VERSION'], flush=True)
server.serve_forever()
'''
        for kind in ("go2", "ip-camera", "esp32-sensorlink"):
            boots = set()
            for version in ("1", "2"):
                build = self.process(version, code)
                build["device_kind"] = kind
                self.lab.update(kind, build)
                with self.lab.boot(kind) as session:
                    with urlopen((session.directory / "endpoint").read_text(), timeout=2) as response:
                        state = json.load(response)
                    self.assertEqual(state["version"], version)
                    self.assertEqual("depth" in state["capabilities"], version == "2")
                    self.assertNotIn(state["boot"], boots)
                    boots.add(state["boot"])

    def test_corrupted_rollback_is_rejected(self):
        self.lab.update("robot", self.process("1"))
        state = self.lab.update("robot", self.process("2"))
        artifact = self.lab.root / "devices/robot/builds" / state["previous"]["build_id"] / "files/controller"
        artifact.write_text("corrupted")
        with self.assertRaises(firmware.UpdateError):
            self.lab.rollback("robot")
        self.assertEqual(self.lab.status("robot")["active"]["version"], "2")

    def test_invalid_manifests_and_device_paths_are_rejected(self):
        for device in ("../escape", "", "/tmp/outside"):
            with self.assertRaises(ValueError):
                self.lab.update(device, self.model("go2", "1"))
        bad = self.model("go2", "1")
        del bad["reason"]
        with self.assertRaises(firmware.UpdateError):
            self.lab.update("robot", bad)
        bad = self.process("1")
        bad["boot"]["argv"] = [sys.executable, "{missing}"]
        with self.assertRaises(firmware.UpdateError):
            self.lab.update("robot", bad)

    def test_cli_update_status_boot_and_rollback(self):
        command = [sys.executable, str(Path(firmware.__file__)), "--state", str(self.lab.root),
                   "--device", "camera"]
        manifest = self.root / "build.json"
        for version in ("1", "2"):
            manifest.write_text(json.dumps(self.model("ip-camera", version)))
            result = subprocess.run(command + ["update", str(manifest)], capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(json.loads(result.stdout)["active"]["version"], version)
        result = subprocess.run(command + ["boot", "--seconds", ".01"], capture_output=True, text=True, timeout=5)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        self.assertEqual(json.loads(result.stdout)["evidence"], "modeled")
        for operation in ("rollback", "status"):
            result = subprocess.run(command + [operation], capture_output=True, text=True, timeout=5)
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(json.loads(result.stdout)["active"]["version"], "1")


if __name__ == "__main__":
    unittest.main()
