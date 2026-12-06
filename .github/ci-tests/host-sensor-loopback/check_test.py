"""Exercise host checks and harness verdicts without loading local kernel modules."""

import json
import importlib.util
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest
from unittest import mock


FIXTURE = Path(__file__).resolve().parent
REPO = FIXTURE.parents[2]


class HarnessVerdictTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.harness = self.root / "go/scripts/test-ci.sh"
        self.harness.parent.mkdir(parents=True)
        shutil.copyfile(REPO / "go/scripts/test-ci.sh", self.harness)
        fixture = self.root / ".github/ci-tests/host-sensor-loopback"
        fixture.mkdir(parents=True)
        shutil.copyfile(FIXTURE / "check.sh", fixture / "check.sh")
        shutil.copyfile(FIXTURE / "run_host_check.py", fixture / "run_host_check.py")
        self.wendy = self.root / "wendy"
        self.wendy.write_text(f"#!{sys.executable}\n" + '''
import json, os, pathlib, sys
args = sys.argv[1:]
if args[:2] == ["device", "info"]:
    print(json.dumps({"os": os.environ.get("DEVICE_OS", "wendyos"),
                      "deviceType": os.environ.get("DEVICE_TYPE", "dragonwing-iq-9075")}))
elif args[:2] == ["device", "shell"]:
    pathlib.Path(os.environ["SHELL_CALL"]).write_text(json.dumps(args))
    scope = args[-1]
    if os.environ.get("SHELL_VERDICT", "pass") == "pass":
        print("PASS: host sensor loopback support (" + scope + ")\\r")
    sys.exit(int(os.environ.get("SHELL_EXIT", "0")))
else:
    raise AssertionError(args)
''')
        self.wendy.chmod(0o755)
        self.shell_call = self.root / "shell-call.json"

    def run_harness(self, **env):
        return subprocess.run(["bash", str(self.harness), "-w", str(self.wendy),
                               "-h", "fixture.local", "-t", "host-sensor-loopback"],
                              env=dict(os.environ, SHELL_CALL=str(self.shell_call), **env),
                              text=True, capture_output=True, timeout=15)

    def test_iq9_requires_video_and_audio_on_host(self):
        result = self.run_harness()
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        command = json.loads(self.shell_call.read_text())
        self.assertEqual(command[:7], ["device", "shell", "--device", "fixture.local", "--", "sh", "-c"])
        self.assertEqual(command[-2:], ["--", "video-audio"])

    def test_nonzero_shell_exit_cannot_pass_despite_pass_text(self):
        result = self.run_harness(SHELL_EXIT="7")
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("1 failed", result.stdout)

    def test_missing_verdict_cannot_pass_despite_cli_success(self):
        result = self.run_harness(SHELL_VERDICT="none")
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("without a successful loopback verdict", result.stdout)

    def test_unknown_wendyos_identity_fails_without_shell(self):
        for device_type in ("", "future-board"):
            with self.subTest(device_type=device_type):
                result = self.run_harness(DEVICE_TYPE=device_type)
                self.assertNotEqual(result.returncode, 0, result.stdout)
                self.assertFalse(self.shell_call.exists())

    def test_missing_os_identity_fails_without_shell(self):
        result = self.run_harness(DEVICE_OS="")
        self.assertNotEqual(result.returncode, 0, result.stdout)
        self.assertIn("Cannot identify device OS", result.stdout)
        self.assertFalse(self.shell_call.exists())

    def test_declared_scope_for_other_supported_boards(self):
        for device_type, scope in (("dragonwing-iq-8275", "video-audio"),
                                   ("arduino-uno-q", "video-audio"),
                                   ("orange-pi-5-pro", "video-audio"),
                                   ("jetson-agx-thor", "video"),
                                   ("jetson-agx-orin", "video")):
            with self.subTest(device_type=device_type):
                result = self.run_harness(DEVICE_TYPE=device_type)
                self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
                self.assertEqual(json.loads(self.shell_call.read_text())[-1], scope)

    def test_known_unsupported_platforms_skip_without_shell(self):
        for env in ({"DEVICE_OS": "linux"}, {"DEVICE_OS": "darwin"}, {"DEVICE_OS": "ubuntu"},
                    {"DEVICE_TYPE": "raspberry-pi-5"}):
            with self.subTest(env=env):
                result = self.run_harness(**env)
                self.assertEqual(result.returncode, 0, result.stdout)
                self.assertIn("1 skipped", result.stdout)
                self.assertFalse(self.shell_call.exists())


class HostShellDeadlineTests(unittest.TestCase):
    def test_hung_device_shell_fails_after_bounded_deadline(self):
        spec = importlib.util.spec_from_file_location("run_host_check", FIXTURE / "run_host_check.py")
        runner = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(runner)
        with mock.patch.object(runner.subprocess, "run", side_effect=subprocess.TimeoutExpired("wendy", 60)) as run:
            with mock.patch("builtins.print"):
                self.assertEqual(runner.main(["wendy", "fixture.local", "video-audio"]), 1)
        self.assertEqual(run.call_args.kwargs["timeout"], 60)


if __name__ == "__main__":
    unittest.main()
