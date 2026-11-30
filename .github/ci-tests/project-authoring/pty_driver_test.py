"""Process/terminal failure controls; these children do not simulate the CLI."""
import json
import os
import pathlib
import select
import signal
import subprocess
import sys
import tempfile
import unittest

from pty_driver import Terminal


class TerminalControls(unittest.TestCase):
    def terminal(self, directory, source, timeout=2):
        return Terminal([sys.executable, "-u", "-c", source], directory,
                        pathlib.Path(directory) / "receipt.json", timeout=timeout)

    def assert_reaped(self, terminal):
        receipt = json.loads(terminal.receipt.read_text())
        self.assertTrue(receipt["reaped"])
        with self.assertRaises(ProcessLookupError):
            os.kill(terminal.pid, 0)
        return receipt

    def test_nonzero_exit_is_not_a_timeout(self):
        with tempfile.TemporaryDirectory() as directory:
            terminal = self.terminal(directory, "print('started'); raise SystemExit(7)")
            try:
                terminal.expect("started")
                terminal.finish()
            finally:
                terminal.close()
            receipt = self.assert_reaped(terminal)
            self.assertEqual(receipt["exit"], 7)
            self.assertFalse(receipt["timedOut"])

    def test_missing_prompt_after_exit_zero_fails(self):
        with tempfile.TemporaryDirectory() as directory:
            terminal = self.terminal(directory, "pass")
            try:
                with self.assertRaisesRegex(RuntimeError, "exited 0 before prompt"):
                    terminal.expect("missing")
            finally:
                terminal.close()
            self.assertFalse(self.assert_reaped(terminal)["timedOut"])

    def test_prompt_deadline_terminates_and_reaps(self):
        with tempfile.TemporaryDirectory() as directory:
            terminal = self.terminal(directory, "import time; print('started'); time.sleep(120)")
            try:
                terminal.expect("started")
                with self.assertRaises(TimeoutError):
                    terminal.expect("missing", seconds=0.1)
            finally:
                terminal.close()
            receipt = self.assert_reaped(terminal)
            self.assertTrue(receipt["timedOut"])
            self.assertEqual(receipt["exit"], -signal.SIGTERM)

    def test_driver_cancellation_reaps_its_child(self):
        with tempfile.TemporaryDirectory() as directory:
            receipt = pathlib.Path(directory) / "receipt.json"
            plan = pathlib.Path(directory) / "plan.json"
            plan.write_text(json.dumps({
                "argv": [sys.executable, "-u", "-c", "import time; print('started'); time.sleep(120)"],
                "cwd": directory, "receipt": str(receipt),
                "steps": [{"expect": "missing"}],
            }))
            driver = subprocess.Popen([sys.executable, str(pathlib.Path(__file__).with_name("pty_driver.py")),
                                       "drive", str(plan)], stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            try:
                self.assertTrue(select.select([driver.stdout], [], [], 3)[0], "child never started")
                self.assertIn(b"started", driver.stdout.readline())
                driver.terminate()
                _, error = driver.communicate(timeout=5)
                self.assertNotEqual(driver.returncode, 0)
                self.assertIn(b"PTY driver received signal", error)
                data = json.loads(receipt.read_text())
                self.assertTrue(data["reaped"])
                self.assertFalse(data["timedOut"])
                with self.assertRaises(ProcessLookupError):
                    os.kill(data["pid"], 0)
            finally:
                if driver.poll() is None:
                    driver.kill()
                driver.wait(timeout=3)
                driver.stdout.close()
                driver.stderr.close()


if __name__ == "__main__":
    unittest.main()
