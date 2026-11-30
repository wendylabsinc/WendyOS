"""Local process controls for the shared E2E deadline. No Wendy device is used."""
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import time
import unittest

import E2ETestTimeout as runner


class DeadlineTests(unittest.TestCase):
    def wrapper(self, receipt, seconds, body, *args):
        return subprocess.run([
            sys.executable, runner.__file__, str(seconds), str(receipt),
            sys.executable, "-c", body, *args,
        ], capture_output=True, text=True, timeout=42)

    def test_normal_status_and_receipt(self):
        with tempfile.TemporaryDirectory() as directory:
            receipt = Path(directory) / "timeout.json"
            for seconds, status in [(0, 0), (4, 37)]:
                result = self.wrapper(receipt, seconds, f"raise SystemExit({status})")
                self.assertEqual(result.returncode, status, result.stderr)
                self.assertFalse(receipt.exists())

    def test_fork_during_termination_and_unrelated_sentinel(self):
        # The intermediate process exits spontaneously. The TERM handler then
        # creates another session and exits before the next ps sample.
        program = """
import os, signal, sys, time
from pathlib import Path
directory = Path(sys.argv[1])
def record(name):
    (directory / name).write_text(str(os.getpid()))
def terminate(*_):
    if not os.fork():
        os.setsid()
        signal.signal(signal.SIGTERM, signal.SIG_DFL)
        record("late")
        os.close(1)
        os.close(2)
        os.execve("/bin/sleep", ["sleep", "12"], {})
    os._exit(0)
if os.fork() == 0:
    record("spontaneous")
    if os.fork() == 0:
        os.setsid()
        record("early")
        os.close(1)
        os.close(2)
        time.sleep(12)
    os._exit(0)
os.wait()
signal.signal(signal.SIGTERM, terminate)
record("driver")
time.sleep(10)
"""
        with tempfile.TemporaryDirectory() as directory, subprocess.Popen(
            ["/bin/sleep", "45"], start_new_session=True
        ) as sentinel:
            try:
                root = Path(directory)
                receipt = root / "timeout.json"
                started = time.monotonic()
                result = self.wrapper(receipt, 1, program, directory)
                self.assertLess(time.monotonic() - started, 8, result.stderr)
                self.assertEqual(result.returncode, 124, result.stderr)
                self.assertNotIn("cleanupError", json.loads(receipt.read_text()))
                self.assertEqual(json.loads(receipt.read_text())["signal"], "SIGTERM")
                self.assertIsNone(sentinel.poll())
                for name in ("driver", "spontaneous", "early", "late"):
                    pid = int((root / name).read_text())
                    with self.assertRaises(ProcessLookupError, msg=f"{name} PID {pid} survived"):
                        os.kill(pid, 0)
            finally:
                sentinel.terminate()

    def test_kernel_rejects_stale_signal_identity(self):
        with subprocess.Popen(["/bin/sleep", "15"]) as sentinel:
            try:
                if sys.platform == "darwin":
                    token = list(runner.identity(sentinel.pid))
                    token[-1] ^= 1  # same PID, incorrect audit pidversion
                    runner.send(token, signal.SIGTERM)
                else:
                    with subprocess.Popen(["/bin/sleep", "15"]) as original:
                        handle = runner.identity(original.pid)
                        try:
                            original.terminate()
                            original.wait()
                            self.assertFalse(runner.matches(sentinel.pid, handle))
                            runner.send(handle, signal.SIGTERM)
                        finally:
                            os.close(handle)
                with self.assertRaises(subprocess.TimeoutExpired):
                    sentinel.wait(timeout=.1)
            finally:
                sentinel.terminate()


if __name__ == "__main__":
    unittest.main()
